package worker

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

var _ = Describe("recoverRecordingVideoAnalysis (Cloud Tasks video:analysis, video:pass2_poll and video:finalize)", Ordered, ContinueOnFailure, func() {
	const (
		analysisQueuePath = "projects/test/locations/as/queues/video-analysis"
		queuePath         = "projects/test/locations/as/queues/pass2-poll"
		finalizeQueuePath = "projects/test/locations/as/queues/finalize"
		jobName           = "batches/recording-pass2"
	)
	ctx := context.Background()
	var w *Worker
	var transport *testhelpers.MockTransport
	var run db.RecordingMediaRun
	var prep db.AnalysisVideoPreparation

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
		service, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		redis := testhelpers.NewQueueClient()
		DeferCleanup(redis.Close)
		// Producer routing is disabled after rollback. Existing deliveries still belong to Cloud Tasks.
		router := NewRoutingQueueClient(redis, service, CloudTasksConfig{
			QueuePaths: map[string]string{
				TypeVideoAnalysis:      analysisQueuePath,
				TypeRecordingPass2Poll: queuePath,
				TypeRecordingFinalize:  finalizeQueuePath,
			},
			TargetURL: "https://worker.run.app/tasks",
		})
		w = NewWorker(ensureWorkerTestDB(), nil, "test-bucket", newTestGeminiClient(transport), router, zap.NewNop())
		w.QueueInspector = testhelpers.NewQueueInspector()
		DeferCleanup(w.QueueInspector.Close)
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(w.DB)
		testhelpers.FlushRedis()
		transport.Reset()
		profile := testhelpers.CreateProfile(w.DB, &db.Profile{})
		const sid = "WOD-20261222-01JRECORDINGPASS2CLOUDPOLL0"
		prefix := fmt.Sprintf("videos/%d/%s/", profile.ID, sid)
		now := time.Now().UTC()
		run = testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			ProfileID: profile.ID, SessionID: sid, Version: db.RecordingMediaVersion,
			State: recordingCloudPollState, DispatchVersion: 4,
			AnalysisDispatched: true, AnalysisAttempts: 1,
			MergedObject: prefix + "merged.mp4", MergedGeneration: 51, MergedBytes: 1024,
			NextAttemptAt: ptr(now.Add(-3 * time.Minute)), Pass2PollCheckAt: ptr(now.Add(-time.Minute)),
			Payload: recordingJSON(VideoAnalysisPayload{SessionID: sid, ProfileID: profile.ID, WorkoutType: WorkoutTypeWOD}),
		})
		plan := pass2BatchState{
			Started: now.Add(-4 * time.Minute), WorkoutType: WorkoutTypeWOD, MergedAvailable: true,
			Upload: &gemini.UploadResult{FileURI: testGeminiBaseURL + "/files/pass2", FileName: "files/pass2", MIMEType: "video/mp4"},
			Windows: []pass2Window{
				{Seg: Segment{Start: "0:00", End: "0:10", Type: "Squat"}, ClipEnd: 10 * time.Second, CoreEnd: 10},
			},
			Keys: []string{"window-0"},
			Jobs: []pass2Job{
				{Model: gemini.ModelHelium, Indices: []int{0}, Name: jobName, Deadline: now.Add(time.Minute)},
			},
		}
		prep = testhelpers.CreateAnalysisVideoPreparation(w.DB, &db.AnalysisVideoPreparation{
			RunID: run.ID, State: "READY", PresetVersion: RecordingAnalysisPreset,
			SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			OutputObject: prefix + "derived/analysis/1/prepared.mp4", OutputGeneration: 52, OutputBytes: 512,
			Pass2Batch: db.NullableJSONDocument(recordingJSON(plan)),
		})
	})

	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(len(transport.Expectations)))
		queues, err := w.QueueInspector.Queues()
		Expect(err).NotTo(HaveOccurred())
		for _, name := range queues {
			info, err := w.QueueInspector.GetQueueInfo(name)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Size).To(BeZero(), "unexpected Redis delivery on %s", name)
		}
	})

	mockLookup := func(queue string, status int) {
		id := recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion)
		transport.New("https://cloudtasks.googleapis.com").
			Get("/v2/" + queue + "/tasks/" + sanitizeCloudTaskID(id)).
			Reply(status).BodyString("{}")
	}
	loadRun := func() db.RecordingMediaRun {
		GinkgoHelper()
		var current db.RecordingMediaRun
		Expect(w.DB.First(&current, run.ID).Error).To(Succeed())
		return current
	}

	Context("initial video:analysis before any batch is saved", func() {
		BeforeEach(func() {
			Expect(w.DB.Model(&prep).UpdateColumn("pass2_batch", nil).Error).To(Succeed())
			Expect(w.DB.Model(&run).Updates(map[string]any{
				"state": recordingCloudAnalysisState, "analysis_attempts": 0, "next_attempt_at": nil,
				"pass2_poll_check_at": nil, "video_analysis_check_at": time.Now().Add(-time.Minute),
			}).Error).To(Succeed())
		})

		claim := func(expires time.Time) {
			GinkgoHelper()
			Expect(w.DB.Model(&run).Updates(map[string]any{
				"lease_token": "initial-analysis", "lease_expires_at": expires,
				"analysis_attempts": 1, "video_analysis_execution_backend": "cloud_tasks",
			}).Error).To(Succeed())
		}

		It("skips lookup while the initial analysis lease is active", func() {
			claim(time.Now().Add(time.Minute))
			active := loadRun()
			Expect(w.recoverRecordingVideoAnalysis(ctx, active)).To(Succeed())
			current := loadRun()
			Expect(current.State).To(Equal(recordingCloudAnalysisState))
			Expect(current.LeaseToken).To(Equal(active.LeaseToken))
			Expect(current.VideoAnalysisCheckAt).To(Equal(active.VideoAnalysisCheckAt))
		})

		DescribeTable("requires manual retry without restarting initial analysis", func(expired bool) {
			if expired {
				claim(time.Now().Add(-time.Minute))
				Expect(w.DB.Model(&run).Update("video_analysis_check_at", time.Now().Add(time.Minute)).Error).To(Succeed())
			} else {
				mockLookup(analysisQueuePath, http.StatusNotFound)
			}
			before := loadRun()
			Expect(w.recoverRecordingVideoAnalysis(ctx, before)).To(Succeed())
			current := loadRun()
			Expect(current.State).To(Equal("FAILED"))
			Expect(current.FailedStage).To(Equal("analysis"))
			Expect(current.LeaseToken).To(BeEmpty())
			Expect(current.LeaseExpiresAt).To(BeNil())
			Expect(current.VideoAnalysisCheckAt).To(BeNil())
			Expect(current.VideoAnalysisExecutionBackend).To(Equal(before.VideoAnalysisExecutionBackend))
			Expect(current.AnalysisAttempts).To(Equal(before.AnalysisAttempts))
			Expect(current.DispatchVersion).To(Equal(before.DispatchVersion))
			var history db.AnalysisResult
			Expect(w.DB.Where("profile_id = ? AND session_id = ?", run.ProfileID, run.SessionID).First(&history).Error).To(Succeed())
			Expect(history.Status).To(Equal("FAILED"))
		},
			Entry("after a claimed lease expires before the next check", true),
			Entry("after an unclaimed task disappears", false),
		)

		DescribeTable("defers the next initial delivery lookup for two minutes", func(status int) {
			mockLookup(analysisQueuePath, status)
			earliest := time.Now().Truncate(time.Microsecond).Add(2 * time.Minute)
			Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
			current := loadRun()
			Expect(current.State).To(Equal(recordingCloudAnalysisState))
			Expect(current.DispatchVersion).To(Equal(run.DispatchVersion))
			Expect(current.AnalysisAttempts).To(BeZero())
			Expect(current.VideoAnalysisExecutionBackend).To(BeEmpty())
			Expect(current.VideoAnalysisCheckAt).To(HaveValue(BeTemporally(">=", earliest)))
			Expect(current.VideoAnalysisCheckAt).To(HaveValue(BeTemporally("<=", time.Now().Add(2*time.Minute))))
			Expect(w.recoverRecordingVideoAnalysis(ctx, current)).To(Succeed())
			Expect(loadRun().VideoAnalysisCheckAt).To(Equal(current.VideoAnalysisCheckAt))
		},
			Entry("while delivery is pending", http.StatusOK),
			Entry("when lookup is temporarily unavailable", http.StatusServiceUnavailable),
		)
	})

	It("skips lookup until the delivery check is due", func() {
		Expect(w.DB.Model(&run).Update("pass2_poll_check_at", time.Now().Add(time.Minute)).Error).To(Succeed())
		Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
		Expect(loadRun().State).To(Equal(recordingCloudPollState))
	})

	It("leaves an active poll lease alone even when the delivery check is due", func() {
		Expect(w.DB.Model(&run).Updates(map[string]any{
			"lease_token": "active-poll", "lease_expires_at": time.Now().Add(time.Minute),
		}).Error).To(Succeed())
		Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
		Expect(loadRun().LeaseToken).To(Equal("active-poll"))
	})

	It("honors the lookup delay after the poll lease expires", func() {
		Expect(w.DB.Model(&run).Updates(map[string]any{
			"lease_token": "expired-poll", "lease_expires_at": time.Now().Add(-time.Minute),
		}).Error).To(Succeed())
		mockLookup(queuePath, http.StatusServiceUnavailable)
		Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
		current := loadRun()
		Expect(current.Pass2PollCheckAt).To(HaveValue(BeTemporally(">", time.Now())))
		Expect(w.recoverRecordingVideoAnalysis(ctx, current)).To(Succeed())
		Expect(loadRun().Pass2PollCheckAt).To(Equal(current.Pass2PollCheckAt))
	})

	DescribeTable("defers further checks without changing poll ownership", func(status int) {
		mockLookup(queuePath, status)
		Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
		current := loadRun()
		Expect(current.State).To(Equal(recordingCloudPollState))
		Expect(current.DispatchVersion).To(Equal(run.DispatchVersion))
		Expect(current.AnalysisAttempts).To(Equal(run.AnalysisAttempts))
		Expect(current.Pass2PollExecutionBackend).To(BeEmpty())
		Expect(current.Pass2PollCheckAt).To(HaveValue(BeTemporally(">", time.Now())))
		Expect(w.recoverRecordingVideoAnalysis(ctx, current)).To(Succeed())
	},
		Entry("task still exists", http.StatusOK),
		Entry("lookup temporarily unavailable", http.StatusServiceUnavailable),
	)

	It("keeps the remote batch for cleanup and exposes a missing delivery for manual retry", func() {
		mockLookup(queuePath, http.StatusNotFound)
		Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
		current := loadRun()
		Expect(current.State).To(Equal("FAILED"))
		Expect(current.FailedStage).To(Equal("analysis"))
		Expect(current.Pass2PollCheckAt).To(BeNil())
		Expect(current.Pass2PollExecutionBackend).To(BeEmpty())
		var stopped db.AnalysisVideoPreparation
		Expect(w.DB.First(&stopped, prep.ID).Error).To(Succeed())
		Expect(stopped.Pass2Batch).To(BeEmpty())
		Expect(string(stopped.Pass2Cleanup)).To(ContainSubstring(jobName))
		var history db.AnalysisResult
		Expect(w.DB.Where("profile_id = ? AND session_id = ?", run.ProfileID, run.SessionID).First(&history).Error).To(Succeed())
		Expect(history.Status).To(Equal("FAILED"))
		Expect(history.AvailableVideos).To(ContainElement("merged"))
	})

	Context("video:finalize", func() {
		BeforeEach(func() {
			Expect(w.DB.Model(&run).Updates(map[string]any{
				"state": recordingCloudFinalizeState, "next_attempt_at": nil,
				"pass2_poll_check_at": nil, "finalize_check_at": time.Now().Add(-time.Minute),
			}).Error).To(Succeed())
			plan, err := loadRecordingPass2(prep)
			Expect(err).NotTo(HaveOccurred())
			plan.Jobs = nil
			Expect(w.DB.Model(&prep).UpdateColumns(map[string]any{
				"pass2_batch":      recordingJSON(plan),
				"pass2_checkpoint": recordingJSON(map[string]string{plan.Keys[0]: "completed observation"}),
			}).Error).To(Succeed())
		})

		claim := func(expires time.Time) {
			GinkgoHelper()
			Expect(w.DB.Model(&run).Updates(map[string]any{
				"lease_token": "finalizer", "lease_expires_at": expires,
				"finalize_execution_backend": "cloud_tasks",
			}).Error).To(Succeed())
		}

		It("leaves a live finalizer alone even after its delivery check is due", func() {
			claim(time.Now().Add(time.Minute))
			Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
			current := loadRun()
			Expect(current.State).To(Equal(recordingCloudFinalizeState))
			Expect(current.LeaseToken).To(Equal("finalizer"))
			Expect(current.FinalizeExecutionBackend).To(Equal("cloud_tasks"))
		})

		DescribeTable("recovers a lost finalizer without repeating synthesis", func(expired, published bool) {
			if expired {
				claim(time.Now().Add(-time.Minute))
			} else {
				mockLookup(finalizeQueuePath, http.StatusNotFound)
			}
			if published {
				testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
					SessionID: run.SessionID, ProfileID: run.ProfileID,
					Status: "COMPLETED", Output: "already synthesized",
				})
				Expect(w.DB.Model(&prep).UpdateColumns(map[string]any{
					"pass2_batch": nil, "pass2_checkpoint": recordingJSON(map[string]string{}),
				}).Error).To(Succeed())
			}

			Expect(w.recoverRecordingVideoAnalysis(ctx, loadRun())).To(Succeed())
			current := loadRun()
			Expect(current.LeaseToken).To(BeEmpty())
			Expect(current.LeaseExpiresAt).To(BeNil())
			Expect(current.FinalizeCheckAt).To(BeNil())
			Expect(current.DispatchVersion).To(Equal(run.DispatchVersion))
			if expired {
				Expect(current.FinalizeExecutionBackend).To(Equal("cloud_tasks"))
			} else {
				Expect(current.FinalizeExecutionBackend).To(BeEmpty())
			}
			var history db.AnalysisResult
			Expect(w.DB.Where("profile_id = ? AND session_id = ?", run.ProfileID, run.SessionID).First(&history).Error).To(Succeed())
			if published {
				Expect(current.State).To(Equal("COMPLETED"))
				Expect(history.Status).To(Equal("COMPLETED"))
				Expect(history.Output).To(Equal("already synthesized"))
				return
			}
			Expect(current.State).To(Equal("FAILED"))
			Expect(current.FailedStage).To(Equal("analysis"))
			Expect(history.Status).To(Equal("FAILED"))
			var stopped db.AnalysisVideoPreparation
			Expect(w.DB.First(&stopped, prep.ID).Error).To(Succeed())
			Expect(stopped.Pass2Batch).To(BeEmpty())
			Expect(string(stopped.Pass2Cleanup)).To(ContainSubstring("files/pass2"))
			texts, err := pass2CheckpointTexts(stopped.Pass2Checkpoint)
			Expect(err).NotTo(HaveOccurred())
			Expect(texts).To(HaveKeyWithValue("window-0", "completed observation"))
		},
			Entry("repairs a published result after lease expiry", true, true),
			Entry("repairs a published result after a missing task", false, true),
			Entry("requires manual retry after an expired paid claim", true, false),
			Entry("requires manual retry for a missing unclaimed task", false, false),
		)
	})
})
