package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/wod-strategist/api/internal/cost"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

var _ = Describe("agenticHighlightPrompt", func() {
	It("uses absolute numeric seconds for fractional and minute-crossing focus ranges", func() {
		item := AgenticHighlight{Highlight: HighlightSegment{
			Start: "0:19.7", End: "1:01.2",
			Observations: []HighlightObservation{
				{Start: "0:20", End: "0:22.6"},
				{Start: "0:59.9", End: "1:00.1"},
				{Start: "unknown", End: "1:01"},
			},
		}}
		prompt := agenticHighlightPrompt(AgenticHighlights{Duration: 300}, item)
		Expect(prompt).To(ContainSubstring("[[20,22.6],[59.9,60.1]]"))
		Expect(prompt).NotTo(ContainSubstring("0:22.6"))
	})
})

var _ = Describe("validateAgenticObservation", func() {
	item := AgenticHighlight{Highlight: HighlightSegment{Start: "0:02.1", End: "0:07.1"}}
	const observation = `{
		"target_status":"confirmed", "activity":"exercise", "movement":"Clean & Jerk",
		"direct_observation":"바벨 캐치", "continuity":"연속적",
		"evidence":[{"start":%s, "end":4.5, "observation":"바벨을 받음"}]
	}`
	It("accepts the exact fractional context boundary shown in the prompt", func() {
		_, err := validateAgenticObservation(fmt.Sprintf(observation, "0.1"), AgenticHighlights{Duration: 300}, item)
		Expect(err).NotTo(HaveOccurred())
	})
	DescribeTable("returns a fixed diagnostic without including generated content",
		func(raw, code string) {
			_, err := validateAgenticObservation(raw, AgenticHighlights{Duration: 300}, item)
			Expect(err).To(MatchError(code))
		},
		Entry("syntax", "private text", "invalid_json"),
		Entry("wrong field type", `{"continuity":["private text"]}`, "invalid_field_type"),
		Entry("clock string", fmt.Sprintf(observation, `"0:02.4"`), "invalid_evidence_time_type"),
		Entry("outside context", fmt.Sprintf(observation, "0.099"), "invalid_evidence_range"),
	)
})

var _ = Describe("nextHighlight", func() {
	DescribeTable("limits concurrent claims", func(dispatch *agenticCloudDispatch, running, want int) {
		b := AgenticHighlights{CloudDispatch: dispatch}
		for range running {
			b.Items = append(b.Items, AgenticHighlight{Status: "running"})
		}
		b.Items = append(b.Items, AgenticHighlight{Status: "pending"})
		next, finished := b.nextHighlight()
		Expect(next).To(Equal(want))
		Expect(finished).To(BeFalse())
	},
		Entry("waits for Redis", nil, 1, -1),
		Entry("drains runs prepared before item-scoped saves", &agenticCloudDispatch{}, 1, -1),
		Entry("offers a second Cloud Task", &agenticCloudDispatch{ItemScoped: true}, 1, 1),
		Entry("holds back the third Cloud Task", &agenticCloudDispatch{ItemScoped: true}, 2, -1),
	)
})

var _ = Describe("Analysis enrichment lifecycle", Ordered, ContinueOnFailure, func() {
	var conn *gorm.DB
	var w *Worker
	var client *gemini.Client
	var transport *testhelpers.MockTransport
	var queue *asynq.Client
	var inspector *asynq.Inspector
	var a db.AnalysisResult
	const base = "https://generativelanguage.googleapis.com"
	const sid = "WOD-20260928-01JENRICHMENTTEST000000000"
	load := func() (AnalysisSummary, AgenticHighlights) {
		var row db.AnalysisResult
		Expect(conn.First(&row, a.ID).Error).To(Succeed())
		return decodeEnrichment(row)
	}
	task := func(run, phase string, index int) {
		raw, _ := json.Marshal(enrichmentTask{SessionID: sid, RunID: run, Phase: phase, Index: index})
		Expect(w.HandleAnalysisEnrichmentTask(context.Background(), asynq.NewTask(TypeAnalysisEnrichment, raw))).To(Succeed())
	}
	summary := func(text string) {
		transport.New(base).Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").Reply(200).JSON(map[string]any{"usageMetadata": map[string]int{"promptTokenCount": 20, "candidatesTokenCount": 5, "thoughtsTokenCount": 10, "totalTokenCount": 35}, "candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": text}}}}}})
	}
	stream := func(model, text string) {
		body, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{map[string]any{"toolCall": map[string]string{"toolType": "MEDIA_PROCESSING"}}, map[string]any{"toolResponse": map[string]string{"toolType": "MEDIA_PROCESSING"}}, map[string]string{"text": text}}}}}, "usageMetadata": map[string]int{"promptTokenCount": 10, "candidatesTokenCount": 5, "thoughtsTokenCount": 20, "toolUsePromptTokenCount": 65, "totalTokenCount": 100}})
		transport.New(base).Post("/v1beta/models/"+model+":streamGenerateContent?alt=sse").
			MatchBodyContains(`"thinkingLevel":"MEDIUM"`).
			MatchBodyContains(`"maxOutputTokens":12288`).
			MatchBodyContains(`"mediaResolution":"MEDIA_RESOLUTION_LOW"`).
			MatchBodyContains(`"mediaProcessing":"AGENTIC"`).
			MatchBodyContains(`"fileUri":"https://example.test/shared"`).
			Reply(200).Header("Content-Type", "text/event-stream").Body([]byte("data: " + string(body) + "\n\n"))
	}

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		queue = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		DeferCleanup(queue.Close)
		DeferCleanup(inspector.Close)
		transport = testhelpers.NewMockTransport()
		var err error
		client, err = gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:        "test",
			HTTPClient:    &http.Client{Transport: transport},
			ThinkingLevel: "LOW",
		})
		Expect(err).NotTo(HaveOccurred())
		storage, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		w = NewWorker(conn, storage, "test-bucket", client, queue, zap.NewNop())
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		testhelpers.FlushRedis()
		transport.Reset()
		DeferCleanup(transport.Verify)
		w.QueueClient = queue
		w.GeminiClient = client
		w.AgenticHighlightsEnabled = true
		p := testhelpers.CreateProfile(conn, &db.Profile{})
		testhelpers.CreateSession(conn, &db.Session{SessionID: sid, ProfileID: p.ID, WorkoutType: "wod"})
		expiry := time.Now().Add(time.Hour)
		a = testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{SessionID: sid, ProfileID: p.ID, Status: "COMPLETED", Output: "original evidence", HighlightSegments: `[{"start":"00:10","end":"00:15","type":"best_form","movement":"DoNotInject","reason":"DoNotInject","observations":[{"start":"00:11","end":"00:12","type":"positive_form","reason":"DoNotInject"}]},{"start":"00:20","end":"00:25","type":"worst_form"}]`, GeminiFileURI: "https://example.test/shared", GeminiFileName: "files/shared", GeminiMIMEType: "video/mp4", GeminiFileExpiresAt: &expiry})
	})
	const cloudAPI = "https://cloudtasks.googleapis.com"
	const summaryPath = "projects/test/locations/as/queues/summary"
	const agenticPath = "projects/test/locations/as/queues/enrichment"
	setRouting := func(types ...string) {
		service, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		w.QueueClient = NewRoutingQueueClient(queue, service, CloudTasksConfig{
			EnabledTypes: types,
			QueuePaths: map[string]string{
				TypeAnalysisSummary:    summaryPath,
				TypeAnalysisEnrichment: agenticPath,
			},
			TargetURL: "https://worker.run.app/tasks",
		})
	}

	Context("Cloud Tasks summary", func() {
		const path = summaryPath
		const endpoint = "/v2/" + path + "/tasks"
		ctx := context.Background()
		BeforeEach(func() { setRouting(TypeAnalysisSummary) })

		It("routes only the summary to HTTP, accepts one delivery after rollback and leaves highlights on Redis", func() {
			transport.New(cloudAPI).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
			_, err := w.scopedSessionWorker(ctx).ScheduleAnalysisEnrichment(ctx, sid, true, false)
			Expect(err).NotTo(HaveOccurred())
			w.recoverEnrichments(ctx)
			s, b := load()
			Expect(s.CloudTaskID).To(Equal("summary-" + s.RunID))
			Expect(s.CloudTaskCheckAt).NotTo(BeNil())
			Expect(transport.Requests()).To(HaveLen(1))
			var create cloudtasks.CreateTaskRequest
			Expect(json.Unmarshal(transport.Requests()[0].Body, &create)).To(Succeed())
			Expect(create.Task.Name).To(Equal(path + "/tasks/" + sanitizeCloudTaskID(s.CloudTaskID)))
			Expect(create.Task.DispatchDeadline).To(Equal("720s"))
			body, err := base64.StdEncoding.DecodeString(create.Task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			var env CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &env)).To(Succeed())
			Expect(env.Type).To(Equal(TypeAnalysisSummary))
			Expect(env.MaxRetry).To(BeZero())
			Expect(env.TimeoutSeconds).To(Equal(int64(720)))
			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(1))
			Expect(pending[0].Type).To(Equal(TypeAnalysisEnrichment))
			var prepare enrichmentTask
			Expect(json.Unmarshal(pending[0].Payload, &prepare)).To(Succeed())
			Expect(prepare).To(Equal(enrichmentTask{SessionID: sid, RunID: b.RunID, Phase: "prepare"}))

			setRouting()
			task(s.RunID, "summary", 0)
			s, _ = load()
			Expect(s.Status).To(Equal("pending"))
			summary(`{"overview":"completed via HTTP"}`)
			for range 2 {
				rec := httptest.NewRecorder()
				w.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
				Expect(rec.Code).To(Equal(http.StatusOK))
			}
			s, _ = load()
			Expect(s.Status).To(Equal("completed"))
			Expect(s.ExecutionBackend).To(Equal("cloud_tasks"))
			Expect(s.Result.Overview).To(Equal("completed via HTTP"))
			Expect(s.CloudTaskCheckAt).To(BeNil())
			Expect(transport.Requests()).To(HaveLen(2))
		})

		It("acknowledges a recorded summary failure without repeating the paid call on redelivery", func() {
			transport.New(cloudAPI).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
			run, err := w.ScheduleAnalysisEnrichment(ctx, sid, false, false)
			Expect(err).NotTo(HaveOccurred())
			summary("not json")

			pool, err := conn.DB()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.SetMaxOpenConns, pool.Stats().MaxOpenConnections)
			pool.SetMaxOpenConns(1)
			body := enrichmentJSON(CloudTasksTaskEnvelope{
				Type: TypeAnalysisSummary,
				Payload: json.RawMessage(enrichmentJSON(enrichmentTask{
					SessionID: sid,
					RunID:     run,
					Phase:     "summary",
				})),
			})
			requestCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			for _, attempt := range []string{"1", "2"} {
				req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/tasks", bytes.NewReader(body))
				req.Header.Set(cloudTasksRetryHeader, attempt)
				rec := httptest.NewRecorder()
				w.NewHTTPTaskHandler().ServeHTTP(rec, req)
				Expect(rec.Code).To(Equal(http.StatusOK))
				Expect(rec.Header().Get("Retry-After")).To(BeEmpty())
			}
			s, _ := load()
			Expect(s.Status).To(Equal("failed"))
			Expect(s.RunID).To(Equal(run))
			Expect(s.CloudTaskCheckAt).To(BeNil())
			Expect(transport.Requests()).To(HaveLen(2))
		})

		It("keeps legacy Redis outbox entries on Redis when Cloud Tasks becomes enabled", func() {
			setRouting()
			w.PrepareEnrichmentOutbox(ctx, conn, sid)
			setRouting(TypeAnalysisSummary, TypeAnalysisEnrichment)
			w.recoverEnrichments(ctx)
			s, _ := load()
			Expect(s.CloudTaskID).To(BeEmpty())
			Expect(transport.Requests()).To(BeEmpty())
			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(2))
			summary(`{"overview":"legacy"}`)
			task(s.RunID, "summary", 0)
			s, _ = load()
			Expect(s.ExecutionBackend).To(Equal("redis"))
			Expect(s.Status).To(Equal("completed"))
		})

		DescribeTable("checks uncertain dispatches without resubmitting or switching queues",
			func(createStatus, lookupStatus int, expected string) {
				transport.New(cloudAPI).Post(endpoint).Reply(createStatus).BodyString("{}")
				_, err := w.ScheduleAnalysisEnrichment(ctx, sid, false, false)
				Expect(err).NotTo(HaveOccurred())
				s, _ := load()
				Expect(s.Status).To(Equal("pending"))
				past := time.Now().Add(-time.Second)
				s.CloudTaskCheckAt = &past
				Expect(conn.Model(&a).UpdateColumn("analysis_summary", enrichmentJSON(s)).Error).To(Succeed())
				setRouting()
				transport.New(cloudAPI).Get(endpoint + "/" + sanitizeCloudTaskID(s.CloudTaskID)).
					Reply(lookupStatus).BodyString("{}")
				w.recoverEnrichments(ctx)
				w.recoverEnrichments(ctx)
				after, _ := load()
				Expect(after.Status).To(Equal(expected))
				Expect(after.RunID).To(Equal(s.RunID))
				Expect(transport.Requests()).To(HaveLen(2))
				pending, err := inspector.ListPendingTasks("default")
				Expect(err).NotTo(HaveOccurred())
				Expect(pending).To(BeEmpty())
			},
			Entry("task still queued", http.StatusConflict, http.StatusOK, "pending"),
			Entry("lookup permission denied", http.StatusGatewayTimeout, http.StatusForbidden, "pending"),
			Entry("lost delivery", http.StatusGatewayTimeout, http.StatusNotFound, "failed"),
		)

		It("exposes a rejection for manual regeneration and ignores a previous run's late delivery", func() {
			transport.New(cloudAPI).Post(endpoint).Reply(http.StatusForbidden).BodyString("{}")
			oldID, err := w.ScheduleAnalysisEnrichment(ctx, sid, false, false)
			Expect(err).NotTo(HaveOccurred())
			s, _ := load()
			Expect(s.Status).To(Equal("failed"))
			Expect(s.Error).NotTo(BeEmpty())
			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
			transport.New(cloudAPI).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
			run, err := w.ScheduleAnalysisEnrichment(ctx, sid, false, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(run).NotTo(Equal(oldID))
			late := enrichmentTask{SessionID: sid, RunID: oldID, Phase: "summary"}
			Expect(w.HandleAnalysisEnrichmentTask(ctx, asynq.NewTask(TypeAnalysisSummary, enrichmentJSON(late)))).To(Succeed())
			s, _ = load()
			Expect(s.Status).To(Equal("pending"))
			Expect(s.CloudTaskID).To(Equal("summary-" + run))
			Expect(transport.Requests()).To(HaveLen(2))
		})

		It("retains the failed base run when highlights finish and uses their results on manual regeneration", func() {
			transport.New(cloudAPI).Post(endpoint).Reply(http.StatusForbidden).BodyString("{}")
			_, err := w.ScheduleAnalysisEnrichment(ctx, sid, true, false)
			Expect(err).NotTo(HaveOccurred())
			failed, b := load()
			b.Status = "running"
			for i := range b.Items {
				b.Items[i].Status = "completed"
			}
			Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
			w.recoverEnrichments(ctx)
			s, _ := load()
			Expect(s.Status).To(Equal("failed"))
			Expect(s.RunID).To(Equal(failed.RunID))
			Expect(transport.Requests()).To(HaveLen(1))

			transport.New(cloudAPI).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
			run, err := w.ScheduleAnalysisEnrichment(ctx, sid, false, true)
			Expect(err).NotTo(HaveOccurred())
			s, _ = load()
			Expect(s.Stage).To(Equal("agentic"))
			Expect(s.AgenticRunID).To(Equal(b.RunID))
			Expect(s.CloudTaskID).To(Equal("summary-" + run))
		})

		It("keeps the current result when the worker claims the run during a missing-task lookup", func() {
			transport.New(cloudAPI).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
			_, err := w.ScheduleAnalysisEnrichment(ctx, sid, false, false)
			Expect(err).NotTo(HaveOccurred())
			reservation, _ := load()
			summary(`{"overview":"done"}`)
			delivery := enrichmentTask{SessionID: sid, RunID: reservation.RunID, Phase: "summary"}
			Expect(w.HandleAnalysisEnrichmentTask(ctx, asynq.NewTask(TypeAnalysisSummary, enrichmentJSON(delivery)))).To(Succeed())

			transport.New(cloudAPI).Get(endpoint + "/" + sanitizeCloudTaskID(reservation.CloudTaskID)).
				Reply(http.StatusNotFound).BodyString("{}")
			w.publishCloudSummary(ctx, sid, reservation)
			s, _ := load()
			Expect(s.Status).To(Equal("completed"))
			Expect(s.Result.Overview).To(Equal("done"))
		})

		It("rejects non-summary phases on the HTTP route before running their handlers", func() {
			payload := enrichmentTask{SessionID: sid, RunID: "old", Phase: "cleanup"}
			err := w.HandleAnalysisEnrichmentTask(ctx, asynq.NewTask(TypeAnalysisSummary, enrichmentJSON(payload)))
			Expect(err).To(MatchError(asynq.SkipRetry))
		})
	})
	Context("Cloud Tasks Agentic enrichment", func() {
		const endpoint = "/v2/" + agenticPath + "/tasks"
		ctx := context.Background()
		BeforeEach(func() { setRouting(TypeAnalysisEnrichment, TypeAnalysisSummary) })
		create := func(status int) {
			transport.New(cloudAPI).Post(endpoint).Reply(status).BodyString("{}")
		}
		start := func() string {
			transport.New(cloudAPI).Post("/v2/" + summaryPath + "/tasks").Reply(http.StatusOK).BodyString("{}")
			run, err := w.scopedSessionWorker(ctx).ScheduleAnalysisEnrichment(ctx, sid, true, false)
			Expect(err).NotTo(HaveOccurred())
			return run
		}
		deliver := func(kind, run, phase string, index int) {
			payload := enrichmentTask{SessionID: sid, RunID: run, Phase: phase, Index: index}
			body := enrichmentJSON(CloudTasksTaskEnvelope{Type: kind, Payload: json.RawMessage(enrichmentJSON(payload))})
			rec := httptest.NewRecorder()
			w.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
			Expect(rec.Code).To(Equal(http.StatusOK))
		}
		lastCreate := func() *cloudtasks.Task {
			reqs := transport.Requests()
			req := reqs[len(reqs)-1]
			Expect(req.URL).To(ContainSubstring(endpoint))
			var create cloudtasks.CreateTaskRequest
			Expect(json.Unmarshal(req.Body, &create)).To(Succeed())
			return create.Task
		}
		expectNoRedis := func() {
			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
			scheduled, err := inspector.ListScheduledTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled).To(BeEmpty())
		}
		It("retires a Redis run before a manual retry and transfers only owned upload cleanup to Cloud Tasks", func() {
			w.QueueClient.(*RoutingQueueClient).fallback = nil
			now := time.Now().UTC()
			legacy := AgenticHighlights{
				RunID: "redis-run", Status: "running", UpdatedAt: now, ExecutionBackend: "redis",
				Fingerprint: agenticFingerprint(a), FileName: "files/owned", OwnedUpload: true,
				Items: []AgenticHighlight{{Status: "completed"}, {Status: "running", StartedAt: &now}},
			}
			Expect(conn.Model(&a).UpdateColumns(map[string]any{
				"analysis_summary": enrichmentJSON(AnalysisSummary{
					RunID: "redis-summary", Status: "running", Fingerprint: summaryFingerprint(a, "wod"),
				}),
				"agentic_highlight_analysis": enrichmentJSON(legacy),
			}).Error).To(Succeed())
			create(http.StatusOK)
			_, err := w.ScheduleAnalysisEnrichment(ctx, sid, true, true)
			Expect(err).To(MatchError(ErrEnrichmentCleanupPending))
			s, b := load()
			Expect(s.Status).To(Equal("failed"))
			Expect(b.Status).To(Equal("failed"))
			Expect(b.Items[0].Status).To(Equal("completed"))
			Expect(b.Items[1].Status).To(Equal("failed"))
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-redis-run-cleanup-0"))
			saved, err := w.saveAgenticState(ctx, a, legacy, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(saved).To(BeFalse())
			transport.New(base).Delete("/v1beta/files/owned").Reply(http.StatusOK).BodyString("{}")
			deliver(TypeAnalysisEnrichment, legacy.RunID, "cleanup", 0)
			_, b = load()
			Expect(b.CleanupPending).To(BeFalse())
			Expect(b.OwnedUpload).To(BeFalse())
			create(http.StatusOK)
			retry, err := w.ScheduleAnalysisEnrichment(ctx, sid, true, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(retry).NotTo(Equal(legacy.RunID))
			s, b = load()
			Expect(s.Status).To(Equal("failed"))
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + retry + "-prepare-0"))
			expectNoRedis()
		})
		It("pins the run across rollback and delivers each reserved phase once before the final summary", func() {
			create(http.StatusOK)
			run := start()
			s, b := load()
			Expect(b.ExecutionBackend).To(BeEmpty())
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-prepare-0"))
			created := lastCreate()
			Expect(created.Name).To(Equal(agenticPath + "/tasks/" + sanitizeCloudTaskID(b.CloudDispatch.TaskID)))
			Expect(created.DispatchDeadline).To(Equal("720s"))
			body, err := base64.StdEncoding.DecodeString(created.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			var env CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &env)).To(Succeed())
			Expect(env.Type).To(Equal(TypeAnalysisEnrichment))
			Expect(env.MaxRetry).To(BeZero())
			Expect(env.TimeoutSeconds).To(Equal(int64(720)))

			setRouting(TypeAnalysisSummary)
			task(run, "prepare", 0)
			deliver(TypeAnalysisEnrichment, run, "highlight", 0)
			deliver(TypeAnalysisEnrichment, s.RunID, "summary", 0)
			w.recoverEnrichments(ctx)
			Expect(transport.Requests()).To(HaveLen(2))
			summary(`{"overview":"base"}`)
			deliver(TypeAnalysisSummary, s.RunID, "summary", 0)
			transport.New(base).Get("/v1beta/files/shared").Reply(200).BodyString(`{
				"name":"files/shared","state":"ACTIVE","videoMetadata":{"videoDuration":"60s"}
			}`)
			create(http.StatusOK)
			rec := httptest.NewRecorder()
			w.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
			Expect(rec.Code).To(Equal(http.StatusOK))
			deliver(TypeAnalysisEnrichment, run, "prepare", 0)
			deliver(TypeAnalysisEnrichment, run, "highlight", 1)
			_, b = load()
			Expect(b.ExecutionBackend).To(Equal("cloud_tasks"))
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-highlight-0"))
			stream(gemini.ModelHelium, `{"target_status":"confirmed","activity":"exercise","movement":"Snatch","direct_observation":"catch","evidence":[{"start":11,"end":12,"observation":"stable"}],"continuity":"continuous"}`)
			create(http.StatusOK)
			deliver(TypeAnalysisEnrichment, run, "highlight", 0)
			deliver(TypeAnalysisEnrichment, run, "highlight", 0)
			_, b = load()
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-highlight-1"))
			stream(gemini.ModelHelium, `{"target_status":"confirmed","activity":"exercise","movement":"Snatch","direct_observation":"catch","evidence":[{"start":21,"end":22,"observation":"stable"}],"continuity":"continuous"}`)
			transport.New(cloudAPI).Post("/v2/" + summaryPath + "/tasks").Reply(http.StatusOK).BodyString("{}")
			deliver(TypeAnalysisEnrichment, run, "highlight", 1)
			s, b = load()
			Expect(b.Status).To(Equal("completed"))
			Expect(s.AgenticRunID).To(Equal(run))
			Expect(s.Stage).To(Equal("agentic"))
			summary(`{"overview":"final"}`)
			deliver(TypeAnalysisSummary, s.RunID, "summary", 0)
			s, _ = load()
			Expect(s.ExecutionBackend).To(Equal("cloud_tasks"))
			Expect(s.Status).To(Equal("completed"))
			expectNoRedis()
		})
		It("keeps two highlight tasks in flight and merges out-of-order results before the final summary", func() {
			Expect(conn.Model(&a).UpdateColumn("highlight_segments", `[
				{"start":"00:10","end":"00:15","type":"best_form"},
				{"start":"00:20","end":"00:25","type":"worst_form"},
				{"start":"00:30","end":"00:35","type":"best_form"}
			]`).Error).To(Succeed())
			create(http.StatusOK)
			run := start()
			s, _ := load()
			summary(`{"overview":"base"}`)
			deliver(TypeAnalysisSummary, s.RunID, "summary", 0)
			transport.New(base).Get("/v1beta/files/shared").Reply(200).BodyString(`{
				"name":"files/shared","state":"ACTIVE","videoMetadata":{"videoDuration":"60s"}
			}`)
			create(http.StatusOK)
			deliver(TypeAnalysisEnrichment, run, "prepare", 0)

			// Hold the first response while the other worker finishes two items.
			first := *w
			requested := make(chan struct{})
			release, resume := context.WithCancel(ctx)
			first.GeminiClient = newTestGeminiClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				response, err := transport.RoundTrip(req)
				close(requested)
				<-release.Done()
				return response, err
			}))
			const valid = `{
				"target_status":"confirmed","activity":"none",
				"direct_observation":"standing","continuity":"continuous"
			}`
			create(http.StatusOK) // reserve item 1 as item 0 starts
			stream(gemini.ModelHelium, valid)
			done := make(chan error, 1)
			go func() {
				defer GinkgoRecover()
				defer close(done)
				done <- first.handleAnalysisEnrichmentTask(ctx, enrichmentTask{
					SessionID: sid, RunID: run, Phase: "highlight", Index: 0,
				}, true)
			}()
			defer func() {
				resume()
				Eventually(done, 5*time.Second).Should(BeClosed())
			}()
			Eventually(requested, 5*time.Second).Should(BeClosed())
			_, b := load()
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-highlight-1"))
			deliver(TypeAnalysisEnrichment, run, "highlight", 0) // duplicate
			stream(gemini.ModelHelium, `{}`)
			create(http.StatusOK)
			deliver(TypeAnalysisEnrichment, run, "highlight", 1)
			_, b = load()
			Expect(b.Items[0].Status).To(Equal("running"))
			Expect(b.Items[1].Status).To(Equal("failed"))
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-highlight-2"))
			stream(gemini.ModelHelium, valid)
			deliver(TypeAnalysisEnrichment, run, "highlight", 2)
			s, b = load()
			Expect(s.Stage).To(Equal("base"))
			Expect(b.Status).To(Equal("running"))
			Expect(b.Items[2].Status).To(Equal("completed"))

			transport.New(cloudAPI).Post("/v2/" + summaryPath + "/tasks").Reply(http.StatusOK).BodyString("{}")
			resume()
			Eventually(done, 5*time.Second).Should(Receive(BeNil()))
			w.recoverEnrichments(ctx)
			s, b = load()
			Expect(b.Status).To(Equal("partial"))
			Expect(b.Items[0].Result).NotTo(BeNil())
			Expect(b.Items[1].Status).To(Equal("failed"))
			Expect(b.Items[2].Result).NotTo(BeNil())
			Expect(s.Stage).To(Equal("agentic"))
			Expect(s.Succeeded).To(Equal(2))
			Expect(s.Failed).To(Equal(1))
			expectNoRedis()
		})
		It("drains both readers of a superseded source before scheduling shared file cleanup", func() {
			run, err := w.scheduleEnrichment(ctx, sid, true, false)
			Expect(err).NotTo(HaveOccurred())
			s, b := load()
			s.Status = "completed"
			b.Status, b.CloudDispatch.ItemScoped = "running", true
			b.FileName, b.OwnedUpload = "files/owned", true
			now := time.Now().UTC()
			for i := range b.Items {
				b.Items[i].Status = "running"
				b.Items[i].StartedAt = &now
			}
			Expect(conn.Model(&a).UpdateColumns(map[string]any{
				"analysis_summary":           enrichmentJSON(s),
				"agentic_highlight_analysis": enrichmentJSON(b),
				"highlight_segments":         "[]",
			}).Error).To(Succeed())
			finish := func(index int) AgenticHighlights {
				item := b.Items[index]
				item.Status, item.Result = "completed", &AgenticObservation{Activity: "none"}
				Expect(w.saveAgenticHighlight(ctx, a.ID, run, index, item)).To(Succeed())
				Expect(w.reconcileEnrichment(ctx, sid)).To(Succeed())
				_, latest := load()
				return latest
			}
			first := finish(0)
			Expect(first.Items[0].Result).To(BeNil())
			Expect(first.Items[1].Status).To(Equal("running"))
			Expect(first.CleanupPending).To(BeFalse())
			Expect(transport.Requests()).To(BeEmpty())
			create(http.StatusOK)
			last := finish(1)
			Expect(last.Items[1].Result).To(BeNil())
			Expect(last.Status).To(Equal("stale"))
			Expect(last.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-cleanup-0"))
		})
		It("keeps disabled summaries on Redis and allows a manual rerun after prepare is rejected", func() {
			setRouting(TypeAnalysisEnrichment)
			create(http.StatusForbidden)
			run, err := w.ScheduleAnalysisEnrichment(ctx, sid, true, false)
			Expect(err).NotTo(HaveOccurred())
			s, b := load()
			Expect(b.Status).To(Equal("failed"))
			for _, item := range b.Items {
				Expect(item.Status).To(Equal("failed"))
			}
			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(1))
			var payload enrichmentTask
			Expect(json.Unmarshal(pending[0].Payload, &payload)).To(Succeed())
			Expect(payload.Phase).To(Equal("summary"))
			Expect(payload.RunID).To(Equal(s.RunID))
			create(http.StatusOK)
			next, err := w.ScheduleAnalysisEnrichment(ctx, sid, true, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(next).NotTo(Equal(run))
			deliver(TypeAnalysisEnrichment, run, "prepare", 0)
			_, b = load()
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + next + "-prepare-0"))
		})
		DescribeTable("looks up ambiguous deliveries without recreating or falling back",
			func(code int, status string) {
				create(http.StatusGatewayTimeout)
				start()
				_, b := load()
				w.recoverEnrichments(ctx)
				b.CloudDispatch.CheckAt = time.Now().Add(-time.Second)
				Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
				setRouting()
				transport.New(cloudAPI).Get(endpoint + "/" + sanitizeCloudTaskID(b.CloudDispatch.TaskID)).Reply(code).BodyString("{}")
				w.recoverEnrichments(ctx)
				w.recoverEnrichments(ctx)
				_, after := load()
				Expect(after.Status).To(Equal(status))
				Expect(transport.Requests()).To(HaveLen(3))
				expectNoRedis()
			},
			Entry("still queued", http.StatusOK, "pending"),
			Entry("lookup denied", http.StatusForbidden, "pending"),
			Entry("delivery lost", http.StatusNotFound, "failed"),
		)
		It("delays cleanup after a rejected dispatch and drains archived uploads after rollback", func() {
			create(http.StatusOK)
			run := start()
			_, b := load()
			b.Status = "interrupted"
			b.FileName, b.OwnedUpload, b.CleanupPending = "files/owned", true, true
			Expect(conn.Model(&a).UpdateColumns(map[string]any{
				"agentic_highlight_analysis": enrichmentJSON(b), "archived_at": time.Now(),
			}).Error).To(Succeed())
			setRouting()
			w.AgenticHighlightsEnabled = false
			create(http.StatusForbidden)
			w.recoverEnrichments(ctx)
			create(http.StatusOK)
			before := time.Now()
			w.recoverEnrichments(ctx)
			created := lastCreate()
			scheduled, err := time.Parse(time.RFC3339Nano, created.ScheduleTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled).To(BeTemporally(">=", before.Add(time.Minute)))
			_, b = load()
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-cleanup-1"))
			Expect(b.CloudDispatch.CheckAt).To(BeTemporally(">", scheduled.Add(time.Minute)))
			deliver(TypeAnalysisEnrichment, run, "cleanup", 0)
			transport.New(base).Delete("/v1beta/files/owned").Reply(http.StatusOK).BodyString("{}")
			deliver(TypeAnalysisEnrichment, run, "cleanup", 1)
			deliver(TypeAnalysisEnrichment, run, "cleanup", 1)
			_, b = load()
			Expect(b.CleanupPending).To(BeFalse())
			Expect(b.CleanupFailed).To(BeFalse())
			Expect(b.FileName).To(BeEmpty())
			expectNoRedis()
		})
		It("reports a cleanup publication error and skips the claimed deletion on redelivery", func() {
			p := enrichmentTask{SessionID: sid, RunID: "cleanup-run", Phase: "cleanup"}
			b := AgenticHighlights{
				RunID: p.RunID, Status: "interrupted", FileName: "files/owned",
				OwnedUpload: true, CleanupPending: true,
				CloudDispatch: &agenticCloudDispatch{TaskID: p.cloudTaskID()},
			}
			Expect(conn.Model(&a).UpdateColumns(map[string]any{
				"agentic_highlight_analysis": enrichmentJSON(b), "archived_at": time.Now(),
			}).Error).To(Succeed())
			transport.New(base).Delete("/v1beta/files/owned").Reply(http.StatusOK).BodyString("{}")

			// The claim checks out its own connection. Only the worker's subsequent
			// publication uses this read-only transaction.
			readOnly := *w
			readOnly.DB = conn.Begin(&sql.TxOptions{ReadOnly: true})
			Expect(readOnly.DB.Error).NotTo(HaveOccurred())
			defer readOnly.DB.Rollback()
			body := enrichmentJSON(CloudTasksTaskEnvelope{
				Type: TypeAnalysisEnrichment, Payload: json.RawMessage(enrichmentJSON(p)),
			})
			rec := httptest.NewRecorder()
			readOnly.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
			Expect(rec.Code).To(Equal(http.StatusInternalServerError))
			Expect(rec.Header().Get("Retry-After")).To(BeEmpty())
			deliver(TypeAnalysisEnrichment, p.RunID, p.Phase, p.Index)
			Expect(transport.Requests()).To(HaveLen(1))
			_, current := load()
			Expect(current.CleanupAttempts).To(Equal(1))
			Expect(current.CleanupStartedAt).NotTo(BeNil())
		})
		It("ignores a stale lookup result after prepare has claimed and reserved the first highlight", func() {
			create(http.StatusOK)
			run := start()
			_, before := load()
			transport.New(base).Get("/v1beta/files/shared").Reply(200).BodyString(`{
				"name":"files/shared","state":"ACTIVE","videoMetadata":{"videoDuration":"60s"}
			}`)
			create(http.StatusOK)
			deliver(TypeAnalysisEnrichment, run, "prepare", 0)
			transport.New(cloudAPI).Get(endpoint + "/" + sanitizeCloudTaskID(before.CloudDispatch.TaskID)).
				Reply(http.StatusNotFound).BodyString("{}")
			w.publishCloudAgentic(ctx, agenticDelivery{
				task: enrichmentTask{SessionID: sid, RunID: run, Phase: "prepare"}, lookup: true,
			})
			_, b := load()
			Expect(b.Status).To(Equal("running"))
			Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + run + "-highlight-0"))
		})
		It("does not overlap a claimed cleanup and releases a crashed final attempt for manual rerun", func() {
			create(http.StatusOK)
			run := start()
			_, b := load()
			now := time.Now()
			b.Status, b.OwnedUpload, b.CleanupPending = "failed", true, true
			b.CloudDispatch = &agenticCloudDispatch{}
			b.CleanupAttempts = maxEnrichmentCleanupAttempts
			b.CleanupStartedAt = &now
			Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
			w.recoverEnrichments(ctx)
			_, b = load()
			Expect(b.CleanupPending).To(BeTrue())
			earlier := now.Add(-3 * time.Minute)
			b.CleanupStartedAt = &earlier
			Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
			w.recoverEnrichments(ctx)
			_, b = load()
			Expect(b.CleanupPending).To(BeFalse())
			Expect(b.CleanupFailed).To(BeTrue())
			create(http.StatusOK)
			next, err := w.ScheduleAnalysisEnrichment(ctx, sid, true, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(next).NotTo(Equal(run))
			expectNoRedis()
		})
	})
	DescribeTable("keeps in-flight Hydrogen highlights on Hydrogen across deployment", func(stored string) {
		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		_, b := load()
		b.Model, b.Thinking, b.Status = stored, "HIGH", "running"
		b.FileURI, b.MIMEType, b.Duration = "https://example.test/shared", "video/mp4", 60
		Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())

		stream(gemini.ModelHydrogen4, `{
			"target_status":"confirmed","activity":"exercise","movement":"Snatch",
			"direct_observation":"catch","continuity":"continuous",
			"evidence":[{"start":11,"end":12,"observation":"stable"}]
		}`)
		task(id, "highlight", 0)

		_, b = load()
		Expect(b.RunID).To(Equal(id))
		Expect(b.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(b.Thinking).To(Equal("MEDIUM"))
		Expect(b.Items[0].Status).To(Equal("completed"))
		var usage db.TokenUsage
		Expect(conn.Where("session_id = ? AND task_type = ?", sid, "highlight:agentic").First(&usage).Error).To(Succeed())
		Expect(usage.Model).To(Equal(b.Model))
	},
		Entry("stored Hydrogen", gemini.ModelHydrogen4),
		Entry("legacy missing model", ""),
	)
	It("shares one file, independently streams each highlight, preserves success through failure, and enriches the base summary once", func() {
		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		again, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(id))
		s, b := load()
		Expect(b.Model).To(Equal(gemini.ModelHelium))
		Expect(b.Thinking).To(Equal("MEDIUM"))
		Expect(b.Resolution).To(Equal("LOW"))
		Expect(b.Items).To(HaveLen(2))
		Expect(agenticHighlightPrompt(b, b.Items[0])).NotTo(ContainSubstring("DoNotInject"))
		summary(`{"overview":"기존 요약","strengths":["강점"],"improvements":[],"limitations":[]}`)
		task(s.RunID, "summary", 0)
		transport.New(base).Get("/v1beta/files/shared").Reply(200).JSON(map[string]any{"name": "files/shared", "state": "ACTIVE", "videoMetadata": map[string]string{"videoDuration": "60s"}})
		task(id, "prepare", 0)
		stream(gemini.ModelHelium, `{"target_status":"confirmed","activity":"exercise","movement":"Snatch","direct_observation":"바벨 캐치","evidence":[{"start":11,"end":12,"observation":"안정적"}],"continuity":"continuous","noteworthy":["좋은 자세"],"limitations":[]}`)
		task(id, "highlight", 0)
		task(id, "highlight", 0) // duplicate delivery must not generate
		stream(gemini.ModelHelium, `{"target_status":"confirmed","activity":"exercise","movement":"Snatch","direct_observation":"wrong clock","evidence":[{"start":80,"end":90,"observation":"invalid"}],"continuity":"continuous"}`)
		task(id, "highlight", 1)
		s, b = load()
		Expect(b.Status).To(Equal("partial"))
		Expect(b.Items[0].LastSuccess).NotTo(BeNil())
		Expect(b.Items[0].ValidationCode).To(BeEmpty())
		Expect(b.Items[1].Status).To(Equal("failed"))
		Expect(b.Items[1].ValidationCode).To(Equal("invalid_evidence_range"))
		Expect(s.Stage).To(Equal("agentic"))
		Expect(s.Result.Overview).To(Equal("기존 요약"))
		Expect(s.Failed).To(Equal(1))
		summary(`{"overview":"추가 관찰 반영","strengths":[],"improvements":[],"limitations":["일부 구간 실패"]}`)
		task(s.RunID, "summary", 0)
		var row db.AnalysisResult
		Expect(conn.First(&row, a.ID).Error).To(Succeed())
		Expect(row.Output).To(Equal(a.Output))
		Expect(row.HighlightSegments).To(Equal(a.HighlightSegments))
		Expect(row.Verified).To(BeNil())
		var usages []db.TokenUsage
		Expect(conn.Where("session_id = ?", sid).Order("id").Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(4)) // two summaries, success + invalid highlight, no duplicate
		Expect(usages[1].Model).To(Equal(b.Model))
		Expect(usages[2].Model).To(Equal(b.Model))
		totals := cost.CalculateSessionCost(sid, usages)
		Expect(totals.TotalTokens).To(Equal(int64(270)))
		Expect(totals.ThinkingTokens).To(Equal(int64(60)))
		Expect(totals.ToolUseTokens).To(Equal(int64(130)))
		Expect(totals.UnmeasuredCalls).To(BeZero())

		next, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(next).To(Equal(id))
		next, err = w.ScheduleAnalysisEnrichment(context.Background(), sid, true, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(next).NotTo(Equal(id))
		_, b = load()
		Expect(b.Items[0].LastSuccess).NotTo(BeNil())
		// A real rerun is a new billable request even with the same source/key.
		b.FileURI = "https://example.test/shared"
		b.MIMEType = "video/mp4"
		stream(gemini.ModelHelium, `{}`)
		w.generateAgenticHighlight(context.Background(), a, b, 0)
		Expect(conn.Where("session_id = ?", sid).Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(5))
	})
	It("records usage even when a completed response is stale and preserves missing metrics", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		_, b := load()
		Expect(conn.Model(&a).UpdateColumn("highlight_segments", `[]`).Error).To(Succeed())
		b.FileURI = "https://example.test/shared"
		b.MIMEType = "video/mp4"
		stream(gemini.ModelHelium, `{}`)
		w.generateAgenticHighlight(context.Background(), a, b, 0)
		var usages []db.TokenUsage
		Expect(conn.Where("session_id = ?", sid).Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(1))
		Expect(usages[0].TotalTokens).To(Equal(int64(100)))
		// Retrying the persistence step must not double-count a generated request.
		w.saveTokenUsageForRequest(sid, a.ProfileID, "highlight:agentic", *usages[0].RequestKey, gemini.UsageFromComparisonWithThoughts(nil, b.Model, ""))
		Expect(conn.Where("session_id = ?", sid).Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(1))
	})
	It("backfills only retained Agentic metrics without duplicating prior records", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		_, b := load()
		total := int64(5000000000)
		b.Items[0].Metrics = &gemini.VideoModeResult{StartedAt: time.Now(), Usage: &gemini.ComparisonUsage{Total: &total}}
		Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
		sql, err := os.ReadFile("../../scripts/backfill-agentic-token-usages.sql")
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Exec(string(sql)).Error).To(Succeed())
		Expect(conn.Exec(string(sql)).Error).To(Succeed())
		var usages []db.TokenUsage
		Expect(conn.Where("session_id = ?", sid).Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(1))
		Expect(usages[0].TotalTokens).To(Equal(total))
		Expect(cost.CalculateSessionCost(sid, usages).UnmeasuredCalls).To(Equal(int64(1)))
	})

	It("journals a newly uploaded file before polling and cleans only that upload on preparation failure", func() {
		Expect(conn.Model(&a).Updates(map[string]any{"gemini_file_uri": "", "gemini_file_name": ""}).Error).To(Succeed())
		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", a.ProfileID, sid)
		testhelpers.MockGCSListObjects(transport, "test-bucket", object, []string{object})
		testhelpers.MockGCSDownload(transport, "gs://test-bucket/"+object)
		transport.New(base).Post("/upload/v1beta/files").Reply(200).Header("X-Goog-Upload-Url", base+"/upload-session").JSON(map[string]any{})
		transport.New(base).Post("/upload-session").Reply(200).Header("X-Goog-Upload-Status", "final").JSON(map[string]any{"file": map[string]any{"name": "files/owned", "uri": "https://example.test/owned", "mimeType": "video/mp4"}})
		transport.New(base).Get("/v1beta/files/owned").Reply(200).JSON(map[string]any{"name": "files/owned", "state": "FAILED"})
		task(id, "prepare", 0)
		s, b := load()
		Expect(b.Status).To(Equal("failed"))
		Expect(b.OwnedUpload).To(BeTrue())
		Expect(b.CleanupPending).To(BeTrue())
		Expect(s.Failed).To(Equal(2))
		transport.New(base).Delete("/v1beta/files/owned").Reply(200).JSON(map[string]any{})
		task(id, "cleanup", 0)
		_, b = load()
		Expect(b.CleanupPending).To(BeFalse())
		Expect(b.OwnedUpload).To(BeFalse())
	})
	It("keeps all failed highlights terminal without queuing an enriched summary", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		s, b := load()
		s.Status = "completed"
		s.Result = &SummaryContent{Overview: "base"}
		s.LastSuccess = s.Result
		b.Status = "running"
		for i := range b.Items {
			b.Items[i].Status = "failed"
		}
		Expect(conn.Model(&a).Updates(map[string]any{"analysis_summary": enrichmentJSON(s), "agentic_highlight_analysis": enrichmentJSON(b)}).Error).To(Succeed())
		w.reconcileEnrichment(context.Background(), sid)
		s, b = load()
		Expect(b.Status).To(Equal("failed"))
		Expect(s.Stage).To(Equal("base"))
		Expect(s.Status).To(Equal("completed"))
		Expect(s.Result.Overview).To(Equal("base"))
		Expect(s.Failed).To(Equal(2))
	})
	It("recovers a claimed interrupted generation without calling it again and proceeds with the next window", func() {
		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		s, b := load()
		old := time.Now().Add(-14 * time.Minute)
		b.Status = "running"
		b.Items[0].Status = "running"
		b.Items[0].StartedAt = &old
		s.Status = "completed"
		Expect(conn.Model(&a).Updates(map[string]any{"agentic_highlight_analysis": enrichmentJSON(b), "analysis_summary": enrichmentJSON(s)}).Error).To(Succeed())
		w.reconcileEnrichment(context.Background(), sid)
		_, b = load()
		Expect(b.Items[0].Status).To(Equal("interrupted"))
		Expect(b.Items[1].Status).To(Equal("pending"))
		task(id, "highlight", 0)
	})
	It("rejects stale output and does not link previous successes to new highlights", func() {
		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		_, b := load()
		b.Items[0].LastSuccess = &AgenticObservation{Movement: "old"}
		Expect(conn.Model(&a).Update("highlight_segments", `[{"start":"00:30","end":"00:35","type":"best_form"}]`).Error).To(Succeed())
		Expect(w.saveAgenticState(context.Background(), a, b, true)).To(BeFalse())
		w.reconcileEnrichment(context.Background(), sid)
		_, b = load()
		Expect(b.RunID).NotTo(Equal(id))
		Expect(b.Items).To(HaveLen(1))
		Expect(b.Items[0].LastSuccess).To(BeNil())
		task(id, "highlight", 0)
	})
	It("preserves the last successful summary when text generation fails", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, false, false)
		Expect(err).NotTo(HaveOccurred())
		s, _ := load()
		s.Result = &SummaryContent{Overview: "keep"}
		s.LastSuccess = s.Result
		Expect(conn.Model(&a).Update("analysis_summary", enrichmentJSON(s)).Error).To(Succeed())
		summary("not json")
		task(s.RunID, "summary", 0)
		s, _ = load()
		Expect(s.Status).To(Equal("failed"))
		Expect(s.Result.Overview).To(Equal("keep"))
		var usages []db.TokenUsage
		Expect(conn.Where("task_type = ?", "analysis:summary").Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(1))
		Expect(usages[0].TotalTokens).To(Equal(int64(35)))

	})
	It("rolls back enrichment state with its parent write and recovers committed unpublished work", func() {
		err := conn.Transaction(func(tx *gorm.DB) error {
			w.PrepareEnrichmentOutbox(context.Background(), tx, sid)
			return fmt.Errorf("rollback")
		})
		Expect(err).To(HaveOccurred())
		s, b := load()
		Expect(s.RunID).To(BeEmpty())
		Expect(b.RunID).To(BeEmpty())
		Expect(conn.Transaction(func(tx *gorm.DB) error {
			w.PrepareEnrichmentOutbox(context.Background(), tx, sid)
			return nil
		})).To(Succeed())
		s, b = load()
		Expect(s.Status).To(Equal("pending"))
		Expect(b.Status).To(Equal("pending"))
		w.recoverEnrichments(context.Background())
		w.recoverEnrichments(context.Background()) // repeated passes must not duplicate queued work
		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(2))
	})
	It("never rolls back the parent write when the optional outbox fails", func() {
		Expect(conn.Model(&a).UpdateColumn("status", "PENDING").Error).To(Succeed())
		Expect(conn.Transaction(func(tx *gorm.DB) error {
			w.PrepareEnrichmentOutbox(context.Background(), tx, sid) // no COMPLETED row: schedule fails
			return tx.Model(&db.AnalysisResult{}).Where("id = ?", a.ID).Update("status", "COMPLETED").Error
		})).To(Succeed())
		var row db.AnalysisResult
		Expect(conn.First(&row, a.ID).Error).To(Succeed())
		Expect(row.Status).To(Equal("COMPLETED"))
	})
	It("restarts stale state whose source reverted instead of recursing", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		s, b := load()
		oldSummary, oldAgentic := s.RunID, b.RunID
		// Marked stale by a source change that was later reverted: fingerprints match again.
		s.Status, b.Status = "stale", "stale"
		Expect(conn.Model(&a).UpdateColumns(map[string]any{"analysis_summary": enrichmentJSON(s), "agentic_highlight_analysis": enrichmentJSON(b)}).Error).To(Succeed())
		w.reconcileEnrichment(context.Background(), sid)
		s, b = load()
		Expect(s.Status).To(Equal("pending"))
		Expect(s.RunID).NotTo(Equal(oldSummary))
		Expect(b.Status).To(Equal("pending"))
		Expect(b.RunID).NotTo(Equal(oldAgentic))
	})
	It("marks a preparation failure stale when the source changed, so the new source restarts", func() {
		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		_, b := load()
		b.Status = "preparing"
		Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
		Expect(conn.Model(&a).UpdateColumn("highlight_segments", `[{"start":"00:30","end":"00:35","type":"best_form"}]`).Error).To(Succeed())
		transport.New(base).Get("/v1beta/files/shared").Reply(400).JSON(map[string]any{"error": map[string]any{"code": 400, "message": "bad", "status": "INVALID_ARGUMENT"}})
		w.prepareAgenticHighlights(context.Background(), a, b)
		_, b = load()
		Expect(b.Status).To(Equal("stale"))
		w.reconcileEnrichment(context.Background(), sid)
		_, b = load()
		Expect(b.RunID).NotTo(Equal(id))
		Expect(b.Status).To(Equal("pending"))
		Expect(b.Items).To(HaveLen(1))
	})
	It("keeps past results current when only the profile appearance changes", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		before := w.buildTargetPersonContext(a.ProfileID, sid)
		Expect(conn.Model(&db.Profile{}).Where("id = ?", a.ProfileID).UpdateColumn("appearance", db.JSONDocument(`{"appearance":"red shirt"}`)).Error).To(Succeed())
		Expect(w.buildTargetPersonContext(a.ProfileID, sid)).NotTo(Equal(before))
		var row db.AnalysisResult
		Expect(conn.First(&row, a.ID).Error).To(Succeed())
		Expect(w.AgenticSourceCurrent(row)).To(BeTrue())
	})
	It("does not regenerate the summary when only highlights change", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		s, b := load()
		s.Status = "completed"
		s.Result = &SummaryContent{Overview: "base"}
		Expect(conn.Model(&a).UpdateColumn("analysis_summary", enrichmentJSON(s)).Error).To(Succeed())
		Expect(conn.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&db.AnalysisResult{}).Where("id = ?", a.ID).Update("highlight_segments", `[{"start":"00:30","end":"00:35","type":"best_form"}]`).Error; err != nil {
				return err
			}
			w.PrepareEnrichmentOutbox(context.Background(), tx, sid)
			return nil
		})).To(Succeed())
		w.PublishEnrichmentOutbox(context.Background(), sid)
		after, agentic := load()
		Expect(after.RunID).To(Equal(s.RunID))
		Expect(after.Status).To(Equal("completed"))
		Expect(agentic.RunID).NotTo(Equal(b.RunID))
		Expect(agentic.Status).To(Equal("pending"))
	})
	It("accepts fenced JSON from text generation", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, false, false)
		Expect(err).NotTo(HaveOccurred())
		s, _ := load()
		summary("```json\n{\"overview\":\"fenced\",\"strengths\":[],\"improvements\":[],\"limitations\":[]}\n```")
		task(s.RunID, "summary", 0)
		s, _ = load()
		Expect(s.Status).To(Equal("completed"))
		Expect(s.Result.Overview).To(Equal("fenced"))
	})
	It("summarizes legacy analysis that has no sessions row", func() {
		Expect(conn.Where("session_id = ?", sid).Delete(&db.Session{}).Error).To(Succeed())
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, false, false)
		Expect(err).NotTo(HaveOccurred())
		s, _ := load()
		summary(`{"overview":"legacy summary","strengths":[],"improvements":[],"limitations":[]}`)
		task(s.RunID, "summary", 0)
		s, _ = load()
		Expect(s.Status).To(Equal("completed"))
		Expect(s.Result.Overview).To(Equal("legacy summary"))
	})
	It("uses authoritative workout type and progress and invalidates an unchanged analysis summary", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, false, false)
		Expect(err).NotTo(HaveOccurred())
		s, _ := load()
		summary(`{"overview":"original summary","strengths":[],"improvements":[],"limitations":[]}`)
		task(s.RunID, "summary", 0)
		s, _ = load()
		oldRun := s.RunID
		Expect(conn.Model(&db.Session{}).Where("session_id = ? AND profile_id = ?", sid, a.ProfileID).UpdateColumn("workout_type", "warmup").Error).To(Succeed())
		progress := db.NullableJSONDocument(`{"version":1,"clock":"media","source_version":"current-observations","intervals":[{"id":"set1","start_secs":10,"end_secs":20,"activity":"exercise","movement":"Power Clean","load":null,"observation_refs":["current-segment"],"rep_events":[],"form_observations":[{"start_secs":10,"end_secs":12,"evidence":"early catch"}],"rom_observations":[],"pace_observations":[]}],"unassessed":[]}`)
		Expect(conn.Model(&a).UpdateColumn("workout_progress", progress).Error).To(Succeed())
		_, err = w.ScheduleAnalysisEnrichment(context.Background(), sid, false, false)
		Expect(err).NotTo(HaveOccurred())
		s, _ = load()
		Expect(s.RunID).NotTo(Equal(oldRun))
		transport.New(base).Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").MatchBodyContains("workout_progress").MatchBodyContains("warmup").MatchBodyContains("early catch").Reply(200).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"overview":"current progress","strengths":[],"improvements":[],"limitations":[]}`}}}}}})
		task(s.RunID, "summary", 0)
		s, _ = load()
		Expect(s.Status).To(Equal("completed"))
		var current db.AnalysisResult
		Expect(conn.First(&current, a.ID).Error).To(Succeed())
		Expect(current.Output).To(Equal(a.Output))
		Expect([]byte(current.WorkoutProgress)).To(MatchJSON(string(progress)))
	})
	It("retains media identity for assessment-only reanalysis of the exact owned Files source", func() {
		intervals := []workoutprogress.Interval{{ID: "rest", Start: 0, End: 10, Activity: "rest", ObservationRefs: []string{"segment-0"}}}
		prior := workoutprogress.Build(intervals, nil, "media-sha256:original-bytes")
		data, err := json.Marshal(prior)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Model(&a).UpdateColumn("workout_progress", db.NullableJSONDocument(data)).Error).To(Succeed())
		p := VideoAnalysisPayload{SessionID: sid, ProfileID: a.ProfileID, WorkoutType: WorkoutTypeWOD}
		unchanged := w.buildWorkoutProgress(context.Background(), p, a.GeminiFileURI, intervals, nil, 10, "")
		Expect(unchanged.SourceVersion).To(Equal(prior.SourceVersion))
		changed := w.buildWorkoutProgress(context.Background(), p, "https://example.test/changed-source", intervals, nil, 10, "")
		Expect(changed.SourceVersion).NotTo(Equal(prior.SourceVersion))
	})
	It("treats a missing file as cleaned up and rejects forced reruns until then", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		_, b := load()
		b.Status = "failed"
		b.FileName = "files/owned"
		b.OwnedUpload = true
		b.CleanupPending = true
		Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
		_, err = w.ScheduleAnalysisEnrichment(context.Background(), sid, true, true)
		Expect(err).To(MatchError(ErrEnrichmentCleanupPending))
		transport.New(base).Delete("/v1beta/files/owned").Reply(403).JSON(map[string]any{"error": map[string]any{"code": 403, "message": "You do not have permission to access the File owned or it may not exist.", "status": "PERMISSION_DENIED"}})
		task(b.RunID, "cleanup", 0)
		_, b = load()
		Expect(b.CleanupPending).To(BeFalse())
		next, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(next).NotTo(Equal(b.RunID))
	})
	It("retries a failed cleanup with backoff and abandons it after the attempt limit", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		_, b := load()
		b.Status = "failed"
		b.FileName = "files/owned"
		b.OwnedUpload = true
		b.CleanupPending = true
		Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
		denied := map[string]any{"error": map[string]any{"code": 400, "message": "bad", "status": "FAILED_PRECONDITION"}}
		transport.New(base).Delete("/v1beta/files/owned").Reply(400).JSON(denied)
		task(b.RunID, "cleanup", 0)
		task(b.RunID, "cleanup", 0) // the same attempt is claimed once
		_, b = load()
		Expect(b.CleanupPending).To(BeTrue())
		Expect(b.CleanupAttempts).To(Equal(1))
		scheduled, err := inspector.ListScheduledTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(scheduled).To(HaveLen(1))
		b.CleanupAttempts = maxEnrichmentCleanupAttempts - 1
		Expect(conn.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error).To(Succeed())
		transport.New(base).Delete("/v1beta/files/owned").Reply(400).JSON(denied)
		task(b.RunID, "cleanup", maxEnrichmentCleanupAttempts-1)
		_, b = load()
		Expect(b.CleanupPending).To(BeFalse())
	})

	It("leaves stale state that cannot restart untouched during recovery", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		testhelpers.CleanupQueueWithInspector(inspector)

		s, b := load()
		s.Status = "stale"
		b.Status = "stale"
		Expect(conn.Model(&a).UpdateColumns(map[string]any{"status": "FAILED", "analysis_summary": enrichmentJSON(s), "agentic_highlight_analysis": enrichmentJSON(b)}).Error).To(Succeed())
		var before db.AnalysisResult
		Expect(conn.First(&before, a.ID).Error).To(Succeed())
		w.recoverEnrichments(context.Background())
		var after db.AnalysisResult
		Expect(conn.First(&after, a.ID).Error).To(Succeed())
		Expect(string(after.AnalysisSummary)).To(Equal(string(before.AnalysisSummary)))
		Expect(string(after.AgenticHighlightAnalysis)).To(Equal(string(before.AgenticHighlightAnalysis)))
		Expect(after.UpdatedAt).To(Equal(before.UpdatedAt))
		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty())
	})
	It("terminates pending Agentic work when disabled without generating", func() {
		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		w.AgenticHighlightsEnabled = false
		w.reconcileEnrichment(context.Background(), sid)
		_, b := load()
		Expect(b.Status).To(Equal("interrupted"))
		Expect(b.Items[0].Status).To(Equal("interrupted"))
	})
	It("does not expose raw responses or thought text in persisted metrics", func() {
		b := AgenticHighlights{Items: []AgenticHighlight{{Metrics: &gemini.VideoModeResult{Text: "secret thought", ThoughtSummary: "secret thought summary", Request: []byte("api-key"), Response: []byte("raw SSE")}}}}
		raw := string(enrichmentJSON(b))
		Expect(strings.Contains(raw, "secret thought")).To(BeFalse())
		Expect(raw).NotTo(ContainSubstring("secret thought summary"))
		Expect(raw).NotTo(ContainSubstring("api-key"))
		Expect(raw).NotTo(ContainSubstring("raw SSE"))
	})
	It("persists thought summaries in gemini_thought_logs while keeping token_usages and agentic_highlight_analysis clean", func() {
		thoughtClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:          "test",
			HTTPClient:      &http.Client{Transport: transport},
			ThinkingLevel:   "LOW",
			IncludeThoughts: true,
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = thoughtClient

		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		transport.New(base).Get("/v1beta/files/shared").Reply(200).JSON(map[string]any{
			"name": "files/shared", "state": "ACTIVE", "videoMetadata": map[string]string{"videoDuration": "60s"},
		})
		task(id, "prepare", 0)

		sseBody, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"finishReason": "STOP",
				"content": map[string]any{"parts": []any{
					map[string]any{"thought": true, "text": "private agentic reasoning step"},
					map[string]any{"toolCall": map[string]string{"toolType": "MEDIA_PROCESSING"}},
					map[string]any{"toolResponse": map[string]string{"toolType": "MEDIA_PROCESSING"}},
					map[string]string{"text": `{"target_status":"confirmed","activity":"exercise","movement":"Snatch","direct_observation":"바벨 캐치","evidence":[{"start":11,"end":12,"observation":"안정적"}],"continuity":"continuous","noteworthy":["좋은 자세"],"limitations":[]}`},
				}},
			}},
			"usageMetadata": map[string]int{"promptTokenCount": 10, "candidatesTokenCount": 5, "thoughtsTokenCount": 42, "toolUsePromptTokenCount": 65, "totalTokenCount": 122},
		})
		transport.New(base).
			Post("/v1beta/models/"+gemini.ModelHelium+":streamGenerateContent?alt=sse").
			MatchBodyContains(`"includeThoughts":true`).
			Reply(200).
			Header("Content-Type", "text/event-stream").
			Body([]byte("data: " + string(sseBody) + "\n\n"))

		task(id, "highlight", 0)

		var row db.AnalysisResult
		Expect(conn.First(&row, a.ID).Error).To(Succeed())
		Expect(string(row.AgenticHighlightAnalysis)).NotTo(ContainSubstring("private agentic reasoning step"))

		var usages []db.TokenUsage
		Expect(conn.Where("session_id = ?", sid).Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(1))
		Expect(string(usages[0].UsageMetadata)).NotTo(ContainSubstring("private agentic reasoning step"))

		var thoughts []db.GeminiThoughtLog
		Expect(conn.Where("session_id = ?", sid).Find(&thoughts).Error).To(Succeed())
		Expect(thoughts).To(HaveLen(1))
		Expect(thoughts[0].TokenUsageID).NotTo(BeNil())
		Expect(*thoughts[0].TokenUsageID).To(Equal(usages[0].ID))
		Expect(thoughts[0].TaskType).To(Equal("highlight:agentic"))
		Expect(thoughts[0].Model).To(Equal(gemini.ModelHelium))
		Expect(thoughts[0].ThinkingTokens).To(Equal(int64(42)))
		Expect(thoughts[0].ThoughtSummary).To(Equal("private agentic reasoning step"))
	})
	It("marks highlight failed without retry and persists usage on MAX_TOKENS", func() {
		id, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, false)
		Expect(err).NotTo(HaveOccurred())
		transport.New(base).Get("/v1beta/files/shared").Reply(200).JSON(map[string]any{
			"name": "files/shared", "state": "ACTIVE", "videoMetadata": map[string]string{"videoDuration": "60s"},
		})
		task(id, "prepare", 0)

		sseBody, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"finishReason": "MAX_TOKENS",
				"content": map[string]any{"parts": []any{
					map[string]any{"toolCall": map[string]string{"toolType": "MEDIA_PROCESSING"}},
					map[string]any{"toolResponse": map[string]string{"toolType": "MEDIA_PROCESSING"}},
					map[string]string{"text": `{"target_status":"confirmed"`},
				}},
			}},
			"usageMetadata": map[string]int{"promptTokenCount": 10, "candidatesTokenCount": 200, "thoughtsTokenCount": 12088, "toolUsePromptTokenCount": 65, "totalTokenCount": 12363},
		})
		transport.New(base).
			Post("/v1beta/models/"+gemini.ModelHelium+":streamGenerateContent?alt=sse").
			MatchBodyContains(`"thinkingLevel":"MEDIUM"`).
			MatchBodyContains(`"maxOutputTokens":12288`).
			Reply(200).
			Header("Content-Type", "text/event-stream").
			Body([]byte("data: " + string(sseBody) + "\n\n"))

		task(id, "highlight", 0)

		_, b := load()
		Expect(b.Items[0].Status).To(Equal("failed"))
		Expect(b.Items[0].Error).To(Equal("응답 토큰 한도에 도달했습니다. 자동 재호출하지 않습니다."))
		Expect(b.Items[0].ValidationCode).To(BeEmpty())

		var usages []db.TokenUsage
		Expect(conn.Where("session_id = ?", sid).Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(1))
		Expect(usages[0].Model).To(Equal(gemini.ModelHelium))
		Expect(usages[0].TotalTokens).To(Equal(int64(12363)))
	})
	It("snapshots canonical session_movements from normalized_workout and movement_hints without Pass-2 labels or counts", func() {
		Expect(conn.Model(&db.Session{}).Where("session_id = ? AND profile_id = ?", sid, a.ProfileID).UpdateColumn(
			"movement_hints", db.JSONDocument(`["Rowing", "Wall Ball Shot (20 lb)", "19 Wallball Shots"]`),
		).Error).To(Succeed())
		Expect(conn.Model(&a).UpdateColumns(map[string]any{
			"wod_description":    "AMRAP 15: 19 Wallball Shots (20/14) / 19-cal Row",
			"normalized_workout": `[{"movement":"wallball shot","reps":"19","weight_raw":"20lb"},{"movement":"row","reps":"19 cal"}]`,
		}).Error).To(Succeed())

		_, err := w.ScheduleAnalysisEnrichment(context.Background(), sid, true, true)
		Expect(err).NotTo(HaveOccurred())

		_, b := load()
		Expect(b.PromptVersion).To(Equal("highlight-observation-v4"))
		Expect(b.SessionMovements).To(Equal([]string{"Wallball Shot", "Row"}))

		promptText := agenticHighlightPrompt(b, b.Items[0])
		Expect(promptText).To(ContainSubstring("Wallball Shot, Row"))
		Expect(promptText).NotTo(ContainSubstring("DoNotInject"))
		Expect(promptText).NotTo(ContainSubstring("19 cal"))
		Expect(promptText).NotTo(ContainSubstring("20lb"))
	})
})
