package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

var _ = Describe("POST /internal/recover", Ordered, ContinueOnFailure, func() {
	const (
		api             = "https://cloudtasks.googleapis.com"
		sensorQueue     = "projects/test/locations/as/queues/sensor"
		summaryQueue    = "projects/test/locations/as/queues/summary"
		hardSubQueue    = "projects/test/locations/as/queues/hardsub"
		coordQueue      = "projects/test/locations/as/queues/media-coordinate"
		injuryQueue     = "projects/test/locations/as/queues/injury-analysis"
		derivedHost     = "worker-http.run.app"
		derivedTasksURL = "https://" + derivedHost + "/tasks"
	)

	var (
		w         *Worker
		transport *testhelpers.MockTransport
		service   *cloudtasks.Service
		router    *RoutingQueueClient
		profileID uint
	)

	newRouter := func(targetURL string) *RoutingQueueClient {
		return NewRoutingQueueClient(nil, service, CloudTasksConfig{
			EnabledTypes: []string{TypeCoordinateRecordingMedia},
			QueuePaths: map[string]string{
				TypeSensorTelemetry:          sensorQueue,
				TypeAnalysisSummary:          summaryQueue,
				TypeGenerateHardSub:          hardSubQueue,
				TypeCoordinateRecordingMedia: coordQueue,
				TypeInjuryAnalysis:           injuryQueue,
			},
			TargetURL: targetURL,
		})
	}

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
		var err error
		service, err = cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		w = &Worker{DB: ensureWorkerTestDB(), logger: zap.NewNop()}
	})

	BeforeEach(func() {
		transport.Reset()
		router = newRouter("")
		w.QueueClient = router
		w.QueueInspector = nil
		testhelpers.CleanupDB(w.DB)
		profileID = testhelpers.CreateProfile(w.DB, &db.Profile{}).ID
	})

	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
	})

	postRecoverWithContext := func(ctx context.Context, handler http.Handler) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/recover", nil)
		req.Host = derivedHost
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	postRecover := func(handler http.Handler) *httptest.ResponseRecorder {
		return postRecoverWithContext(context.Background(), handler)
	}

	It("rejects non-POST methods", func() {
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/recover", nil))
		Expect(rec.Code).To(Equal(http.StatusMethodNotAllowed))
	})

	It("reconciles the Cloud domains without Redis or QueueInspector and derives TargetURL", func() {
		past := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)

		// 1. Both a missing Cloud task and a retired Redis task are retryable failures.
		sensorRow := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0SENSORCLOUD000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			SensorVersion: 2, SensorState: db.SensorStatePending, SensorNextAttemptAt: &past,
			SensorProcessing: db.JSONDocument(`{"cloud_task_id":"sensor-lost-1","request_id":"req-1"}`),
		})
		legacySensor := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0SENSORREDIS000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			SensorVersion: 1, SensorState: db.SensorStatePending, SensorNextAttemptAt: &past,
			SensorProcessing: db.JSONDocument(`{"request_id":"req-legacy"}`),
		})
		transport.New(api).Get("/v2/" + sensorQueue + "/tasks/" + sanitizeCloudTaskID("sensor-lost-1")).
			Reply(http.StatusNotFound).BodyString("{}")

		// 2. Recording media: dirty coordinate run dispatches to derived TargetURL.
		run := testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0COORD00000000000",
			Version: db.RecordingMediaVersion, State: "WAITING_PREPARATION",
			CoordinateUseCloudTasks: true, CoordinateDirty: true, CoordinateSeq: 0,
		})
		var capturedCoordReq cloudtasks.CreateTaskRequest
		transport.New(api).Post("/v2/" + coordQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")

		// 3. Enrichment: overdue Cloud summary check -> 404 -> failed.
		enrichmentRow := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0ENRICH0000000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
		})
		summaryCheck, err := json.Marshal(AnalysisSummary{
			RunID: "sum-lost-1", Status: "pending", Fingerprint: summaryFingerprint(enrichmentRow),
			CloudTaskID: "summary-lost-1", CloudTaskCheckAt: &past,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(w.DB.Model(&enrichmentRow).UpdateColumn("analysis_summary", db.JSONDocument(summaryCheck)).Error).To(Succeed())
		transport.New(api).Get("/v2/" + summaryQueue + "/tasks/" + sanitizeCloudTaskID("summary-lost-1")).
			Reply(http.StatusNotFound).BodyString("{}")

		// 4. HardSub: overdue pending Cloud Tasks row -> 404 -> failed / DELIVERY_MISSING.
		hardSubRaw, err := json.Marshal(HardSubProcessing{
			RunID: "hardsub-lost-1", Status: "pending", QueueBackend: "cloud_tasks", NextCheckAt: &past,
		})
		Expect(err).NotTo(HaveOccurred())
		hardSubRow := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0HARDSUB000000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			HardSubProcessing: db.JSONDocument(hardSubRaw),
		})
		transport.New(api).Get("/v2/" + hardSubQueue + "/tasks/" + sanitizeCloudTaskID("hardsub-lost-1")).
			Reply(http.StatusNotFound).BodyString("{}")

		// 5. Injury: overdue running row -> failed / INJURY_ANALYSIS_TIMEOUT.
		injuryRaw, err := json.Marshal(InjuryProcessing{
			RunID: "injury-timeout-1", Status: "running", QueueBackend: "cloud_tasks",
			ExecutionBackend: "cloud_tasks", FilePath: "gs://bucket/v.mp4", Injuries: []string{"Knee"},
			NextCheckAt: &past,
		})
		Expect(err).NotTo(HaveOccurred())
		injuryRow := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0INJURY0000000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			InjuryProcessing: db.JSONDocument(injuryRaw),
		})

		rec := postRecover(w.NewHTTPTaskHandler())
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		var resp RecoverySweepResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.Status).To(Equal("ok"))
		Expect(resp.FailedDomains).To(BeEmpty())
		Expect(router.getTargetURL()).To(Equal(derivedTasksURL))

		// Sensor assertions
		var gotSensor, gotLegacy db.AnalysisResult
		Expect(w.DB.First(&gotSensor, sensorRow.ID).Error).To(Succeed())
		Expect(gotSensor.SensorState).To(Equal(db.SensorStateFailed))
		Expect(string(gotSensor.SensorProcessing)).To(ContainSubstring("CLOUD_TASK_NOT_FOUND"))
		Expect(w.DB.First(&gotLegacy, legacySensor.ID).Error).To(Succeed())
		Expect(gotLegacy.SensorState).To(Equal(db.SensorStateFailed))
		Expect(string(gotLegacy.SensorProcessing)).To(ContainSubstring(RedisQueueDisabledCode))

		// Recording coordinate assertion (derived TargetURL used on cold start)
		var coordCreateFound bool
		for _, req := range transport.Requests() {
			if req.Method == http.MethodPost {
				Expect(json.Unmarshal(req.Body, &capturedCoordReq)).To(Succeed())
				Expect(capturedCoordReq.Task.HttpRequest.Url).To(Equal(derivedTasksURL))
				coordCreateFound = true
			}
		}
		Expect(coordCreateFound).To(BeTrue())
		var gotRun db.RecordingMediaRun
		Expect(w.DB.First(&gotRun, run.ID).Error).To(Succeed())
		Expect(gotRun.CoordinateSeq).To(Equal(int64(1)))

		// Enrichment assertion
		var gotEnrich db.AnalysisResult
		Expect(w.DB.First(&gotEnrich, enrichmentRow.ID).Error).To(Succeed())
		var gotSummary AnalysisSummary
		Expect(json.Unmarshal(gotEnrich.AnalysisSummary, &gotSummary)).To(Succeed())
		Expect(gotSummary.Status).To(Equal("failed"))

		// HardSub assertion
		var gotHardSub db.AnalysisResult
		Expect(w.DB.First(&gotHardSub, hardSubRow.ID).Error).To(Succeed())
		var hs HardSubProcessing
		Expect(json.Unmarshal(gotHardSub.HardSubProcessing, &hs)).To(Succeed())
		Expect(hs.Status).To(Equal("failed"))
		Expect(hs.SafeError).To(Equal("DELIVERY_MISSING"))

		// Injury assertion
		var gotInjury db.AnalysisResult
		Expect(w.DB.First(&gotInjury, injuryRow.ID).Error).To(Succeed())
		var inj InjuryProcessing
		Expect(json.Unmarshal(gotInjury.InjuryProcessing, &inj)).To(Succeed())
		Expect(inj.Status).To(Equal("failed"))
		Expect(inj.SafeError).To(Equal("INJURY_ANALYSIS_TIMEOUT"))
	})

	createMergedRun := func() db.RecordingMediaRun {
		GinkgoHelper()
		return testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			ProfileID: profileID, Version: db.RecordingMediaVersion,
			State: "MERGED", MergedGeneration: 12, MergeBackend: db.MergeBackendCloudRunJobs,
			CoordinateUseCloudTasks: true, CoordinateDirty: true,
		})
	}

	It("publishes a completed merge past a full page of older waiting runs", func() {
		future := time.Now().UTC().Add(time.Hour)
		for range 50 {
			testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
				ProfileID: profileID, Version: db.RecordingMediaVersion,
				State: "MERGING", MergeBackend: db.MergeBackendCloudRunJobs,
				CoordinateUseCloudTasks: true, NextAttemptAt: &future,
			})
			// These runs still qualify for scanning even after filtering out
			// the reserved merge Jobs. The completed merge is on page two.
			testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
				ProfileID: profileID, Version: db.RecordingMediaVersion,
				State: "WAITING_PREPARATION", CoordinateUseCloudTasks: true,
				CoordinateCheckAt: &future,
			})
		}
		merged := createMergedRun()
		transport.New(api).Post("/v2/" + coordQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
		handler := w.NewHTTPTaskHandler()
		for range 2 {
			rec := postRecover(handler)
			Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		}
		var current db.RecordingMediaRun
		Expect(w.DB.First(&current, merged.ID).Error).To(Succeed())
		Expect(current.CoordinateSeq).To(Equal(int64(1)))
		Expect(current.CoordinateCheckAt).NotTo(BeNil())
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("reports rejected coordinate publication and still dispatches the next merge", func() {
		first, second := createMergedRun(), createMergedRun()
		transport.New(api).Post("/v2/" + coordQueue + "/tasks").Reply(http.StatusForbidden).
			BodyString(`{"error":{"code":403,"message":"forbidden"}}`)
		transport.New(api).Post("/v2/" + coordQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
		handler := w.NewHTTPTaskHandler()
		rec := postRecover(handler)
		Expect(rec.Code).To(Equal(http.StatusInternalServerError), rec.Body.String())
		var result RecoverySweepResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
		Expect(result.Status).To(Equal("failed"))
		Expect(result.FailedDomains).To(Equal([]string{"recording_media"}))

		var rejected, accepted db.RecordingMediaRun
		Expect(w.DB.First(&rejected, first.ID).Error).To(Succeed())
		Expect(rejected.CoordinateSeq).To(Equal(int64(1)))
		Expect(rejected.CoordinateDirty).To(BeTrue())
		Expect(rejected.CoordinateCheckAt).To(BeNil())
		Expect(w.DB.First(&accepted, second.ID).Error).To(Succeed())
		Expect(accepted.CoordinateCheckAt).NotTo(BeNil())

		transport.New(api).Post("/v2/" + coordQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
		rec = postRecover(handler)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(transport.Requests()).To(HaveLen(3))
		Expect(w.DB.First(&rejected, first.ID).Error).To(Succeed())
		Expect(rejected.CoordinateSeq).To(Equal(int64(2)))
		Expect(rejected.CoordinateCheckAt).NotTo(BeNil())
	})

	It("keeps the recovery deadline when releasing a rejected coordinate reservation", func() {
		createMergedRun()
		transport.New(api).Post("/v2/" + coordQueue + "/tasks").Reply(http.StatusForbidden).BodyString("{}")
		const hook = "test:coordinate_release_deadline"
		var releaseDeadline time.Time
		Expect(w.DB.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
			if tx.Statement.Table == "recording_media_runs" {
				releaseDeadline, _ = tx.Statement.Context.Deadline()
			}
		})).To(Succeed())
		DeferCleanup(func() { Expect(w.DB.Callback().Update().Remove(hook)).To(Succeed()) })

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		rec := postRecoverWithContext(ctx, w.NewHTTPTaskHandler())
		Expect(rec.Code).To(Equal(http.StatusInternalServerError), rec.Body.String())
		Expect(releaseDeadline.IsZero()).To(BeFalse())
		Expect(releaseDeadline).To(BeTemporally("<=", deadline))
	})

	DescribeTable("fails Redis-owned analysis and fences stale deliveries when the queue is disabled", func(state string) {
		run := testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0SEGMENTS00000000",
			Version: db.RecordingMediaVersion, State: state,
			MergedGeneration: 10, CoordinateUseCloudTasks: true, AnalysisAttempts: 1,
		})
		testhelpers.CreateAnalysisVideoPreparation(w.DB, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceGeneration: 10, PresetVersion: RecordingAnalysisPreset, State: "READY",
		})
		rec := postRecover(w.NewHTTPTaskHandler())
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		var current db.RecordingMediaRun
		Expect(w.DB.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal("FAILED"))
		Expect(current.FailedStage).To(Equal("redis"))
		Expect(current.DispatchVersion).To(Equal(run.DispatchVersion + 1))
		Expect(transport.Requests()).To(BeEmpty())
	},
		Entry("segments", recordingSegmentsState),
		Entry("an expired Redis attempt waiting for redispatch", "READY_FOR_ANALYSIS"),
	)

	It("reports a forbidden hardsub lookup while retaining the pending delivery", func() {
		due := time.Now().UTC().Add(-time.Minute)
		row := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, Status: "COMPLETED",
			HardSubProcessing: enrichmentJSON(HardSubProcessing{
				RunID: "blocked", Status: "pending", QueueBackend: "cloud_tasks", NextCheckAt: &due,
			}),
		})
		transport.New(api).Get("/v2/" + hardSubQueue + "/tasks/" + sanitizeCloudTaskID("blocked")).
			Reply(http.StatusForbidden).BodyString(`{"error":{"code":403,"message":"denied"}}`)
		rec := postRecover(w.NewHTTPTaskHandler())
		Expect(rec.Code).To(Equal(http.StatusInternalServerError), rec.Body.String())
		var resp RecoverySweepResult
		Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.FailedDomains).To(Equal([]string{"hardsub"}))
		var got db.AnalysisResult
		Expect(w.DB.First(&got, row.ID).Error).To(Succeed())
		var hs HardSubProcessing
		Expect(json.Unmarshal(got.HardSubProcessing, &hs)).To(Succeed())
		Expect(hs.Status).To(Equal("pending"))
		Expect(hs.NextCheckAt).To(HaveValue(BeTemporally(">", time.Now())))
	})

	It("fails Redis hardsub, injury, and recording rows once without starting replacements", func() {
		past := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)

		redisHardSubRaw, err := json.Marshal(HardSubProcessing{
			RunID: "hardsub-redis-1", Status: "pending", QueueBackend: "redis", NextCheckAt: &past,
		})
		Expect(err).NotTo(HaveOccurred())
		redisHardSub := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0HSREDIS00000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			HardSubProcessing: db.JSONDocument(redisHardSubRaw),
		})
		runningHardSubRaw, err := json.Marshal(HardSubProcessing{
			RunID: "hardsub-redis-running", Status: "running", QueueBackend: "redis", NextCheckAt: &past,
		})
		Expect(err).NotTo(HaveOccurred())
		runningHardSub := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0HSRUN0000000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			HardSubProcessing: db.JSONDocument(runningHardSubRaw),
		})
		redisInjuryRaw, err := json.Marshal(InjuryProcessing{
			RunID: "injury-redis-1", Status: "pending", QueueBackend: "redis", NextCheckAt: &past,
		})
		Expect(err).NotTo(HaveOccurred())
		redisInjury := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0INJREDIS0000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			InjuryProcessing: db.JSONDocument(redisInjuryRaw),
		})
		legacyRun := testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0LEGACYRUN000000",
			Version: db.RecordingMediaVersion, State: "WAITING_PREPARATION",
			CoordinateUseCloudTasks: false, NextAttemptAt: &past,
		})
		prep := testhelpers.CreateChunkMediaPreparation(w.DB, &db.ChunkMediaPreparation{
			RunID: legacyRun.ID, State: "PENDING", UseCloudTasks: false, NextAttemptAt: &past,
		})

		rec := postRecover(w.NewHTTPTaskHandler())
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())

		var gotHS, gotHSRun, gotInj db.AnalysisResult
		Expect(w.DB.First(&gotHS, redisHardSub.ID).Error).To(Succeed())
		var hsState, hsRunState HardSubProcessing
		Expect(json.Unmarshal(gotHS.HardSubProcessing, &hsState)).To(Succeed())
		Expect(hsState.Status).To(Equal("failed"))
		Expect(hsState.SafeError).To(Equal(RedisQueueDisabledCode))
		Expect(w.DB.First(&gotHSRun, runningHardSub.ID).Error).To(Succeed())
		Expect(json.Unmarshal(gotHSRun.HardSubProcessing, &hsRunState)).To(Succeed())
		Expect(hsRunState.SafeError).To(Equal(RedisQueueDisabledCode))
		Expect(w.DB.First(&gotInj, redisInjury.ID).Error).To(Succeed())
		var injState InjuryProcessing
		Expect(json.Unmarshal(gotInj.InjuryProcessing, &injState)).To(Succeed())
		Expect(injState.Status).To(Equal("failed"))
		Expect(injState.SafeError).To(Equal(RedisQueueDisabledCode))
		Expect(postRecover(w.NewHTTPTaskHandler()).Code).To(Equal(http.StatusOK))
		var retired db.RecordingMediaRun
		Expect(w.DB.First(&retired, legacyRun.ID).Error).To(Succeed())
		Expect(retired.State).To(Equal("FAILED"))
		Expect(retired.DispatchVersion).To(Equal(legacyRun.DispatchVersion + 1))
		var failedPrep db.ChunkMediaPreparation
		Expect(w.DB.First(&failedPrep, prep.ID).Error).To(Succeed())
		Expect(failedPrep.State).To(Equal("FAILED"))
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("persists definite enrichment rejection saves outside a sweep even after caller cancellation", func() {
		canceledCtx, cancel := context.WithCancel(context.Background())
		var summaryRow db.AnalysisResult
		summaryRow = testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0SUMCANCEL000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
		})
		summary := AnalysisSummary{
			RunID: "sum-reject-1", Status: "pending", Fingerprint: summaryFingerprint(summaryRow),
			CloudTaskID: "summary-reject-1",
		}
		Expect(w.DB.Model(&summaryRow).UpdateColumn("analysis_summary", enrichmentJSON(summary)).Error).To(Succeed())

		agenticRow := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0AGTCANCEL000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
		})
		agentic := AgenticHighlights{
			RunID: "agt-reject-1", Status: "pending",
			CloudDispatch: &agenticCloudDispatch{TaskID: "enrichment-agt-reject-1-prepare-0"},
		}
		Expect(w.DB.Model(&agenticRow).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(agentic)).Error).To(Succeed())

		agenticQueue := "projects/test/locations/as/queues/enrichment"
		svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				cancel()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusForbidden)
				_, _ = rec.WriteString(`{"error":{"code":403,"message":"forbidden"}}`)
				return rec.Result(), nil
			}),
		}))
		Expect(err).NotTo(HaveOccurred())
		w.QueueClient = NewRoutingQueueClient(nil, svc, CloudTasksConfig{
			QueuePaths: map[string]string{
				TypeAnalysisSummary:    summaryQueue,
				TypeAnalysisEnrichment: agenticQueue,
			},
			TargetURL: derivedTasksURL,
		})

		_ = w.publishCloudSummary(canceledCtx, summaryRow.SessionID, summary)
		cancel()
		var gotSummary db.AnalysisResult
		Expect(w.DB.First(&gotSummary, summaryRow.ID).Error).To(Succeed())
		var sumState AnalysisSummary
		Expect(json.Unmarshal(gotSummary.AnalysisSummary, &sumState)).To(Succeed())
		Expect(sumState.Status).To(Equal("failed"))

		canceledCtx, cancel = context.WithCancel(context.Background())
		defer cancel()
		_ = w.publishCloudAgentic(canceledCtx, agenticDelivery{
			task: enrichmentTask{SessionID: agenticRow.SessionID, RunID: agentic.RunID, Phase: "prepare"},
		})
		var gotAgentic db.AnalysisResult
		Expect(w.DB.First(&gotAgentic, agenticRow.ID).Error).To(Succeed())
		var agtState AgenticHighlights
		Expect(json.Unmarshal(gotAgentic.AgenticHighlightAnalysis, &agtState)).To(Succeed())
		Expect(agtState.Status).To(Equal("failed"))
	})

	Context("when a sensor lookup stalls", func() {
		var cancelRequest context.CancelFunc

		BeforeEach(func() {
			cancelRequest = nil
			past := time.Now().UTC().Add(-time.Minute)
			testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
				SessionID: "WOD-20261223-01JREC0SENSORSLOW0000000", ProfileID: profileID, Status: "COMPLETED",
				SensorState: db.SensorStatePending, SensorNextAttemptAt: &past,
				SensorProcessing: db.JSONDocument(`{"cloud_task_id":"sensor-slow"}`),
			})
			svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if cancelRequest != nil {
						cancelRequest()
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				}),
			}))
			Expect(err).NotTo(HaveOccurred())
			w.QueueClient = NewRoutingQueueClient(nil, svc, CloudTasksConfig{
				QueuePaths: map[string]string{TypeSensorTelemetry: sensorQueue},
			})
		})

		It("keeps time for later domains after the sensor budget is exhausted", func() {
			past := time.Now().UTC().Add(-time.Minute)
			injury, err := json.Marshal(InjuryProcessing{
				RunID: "injury-expired", Status: "running", QueueBackend: "cloud_tasks", NextCheckAt: &past,
			})
			Expect(err).NotTo(HaveOccurred())
			row := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
				SessionID: "WOD-20261223-01JREC0INJURYDUE00000000", ProfileID: profileID,
				Status: "COMPLETED", InjuryProcessing: db.JSONDocument(injury),
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			rec := postRecoverWithContext(ctx, w.NewHTTPTaskHandler())
			Expect(rec.Code).To(Equal(http.StatusInternalServerError), rec.Body.String())
			var result RecoverySweepResult
			Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
			Expect(result.FailedDomains).To(Equal([]string{"sensor"}))
			var current db.AnalysisResult
			Expect(w.DB.First(&current, row.ID).Error).To(Succeed())
			Expect(string(current.InjuryProcessing)).To(ContainSubstring("INJURY_ANALYSIS_TIMEOUT"))
		})

		It("reports every unprocessed domain when the whole request is cancelled", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cancelRequest = cancel
			rec := postRecoverWithContext(ctx, w.NewHTTPTaskHandler())
			Expect(rec.Code).To(Equal(http.StatusInternalServerError), rec.Body.String())
			var result RecoverySweepResult
			Expect(json.Unmarshal(rec.Body.Bytes(), &result)).To(Succeed())
			Expect(result.FailedDomains).To(Equal([]string{"sensor", "recording_media", "enrichment", "hardsub", "injury", "chunk_debug_reanalysis", "legacy_redis"}))
		})
	})

	It("returns already_running for overlapping recovery requests", func() {
		past := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
		hardSubRaw, err := json.Marshal(HardSubProcessing{
			RunID: "hardsub-slow-1", Status: "pending", QueueBackend: "cloud_tasks", NextCheckAt: &past,
		})
		Expect(err).NotTo(HaveOccurred())
		testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: "WOD-20261223-01JREC0OVERLAP000000000",
			Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			HardSubProcessing: db.JSONDocument(hardSubRaw),
		})

		started := make(chan struct{})
		release := make(chan struct{})
		slowSvc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				<-release
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.WriteString("{}")
				return rec.Result(), nil
			}),
		}))
		Expect(err).NotTo(HaveOccurred())
		w.QueueClient = NewRoutingQueueClient(nil, slowSvc, CloudTasksConfig{
			QueuePaths: map[string]string{TypeGenerateHardSub: hardSubQueue},
		})
		handler := w.NewHTTPTaskHandler()

		var wg sync.WaitGroup
		var firstRec *httptest.ResponseRecorder
		wg.Go(func() {
			firstRec = postRecover(handler)
		})
		<-started
		secondRec := postRecover(handler)
		Expect(secondRec.Code).To(Equal(http.StatusOK))
		Expect(secondRec.Body.String()).To(MatchJSON(`{"status":"already_running"}`))

		close(release)
		wg.Wait()
		Expect(firstRec.Code).To(Equal(http.StatusOK))
		Expect(firstRec.Body.String()).To(ContainSubstring(`"status":"ok"`))
	})

	It("returns 503 db_busy when both DB pool connections are checked out", func() {
		pool, err := w.DB.DB()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.SetMaxOpenConns, pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(2)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for range 2 {
			conn, err := pool.Conn(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer conn.Close()
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/recover", nil)
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(rec.Header().Get("Retry-After")).To(Equal("30"))
		Expect(rec.Body.String()).To(MatchJSON(`{"status":"db_busy"}`))
	})
})
