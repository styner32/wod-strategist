package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

var _ = Describe("recoverRecordingVideoAnalysis (Pass 2 segments)", Ordered, ContinueOnFailure, func() {
	var (
		conn      *gorm.DB
		transport *testhelpers.MockTransport
		inspector *asynq.Inspector
		w         *Worker
		run       db.RecordingMediaRun
		prep      db.AnalysisVideoPreparation
		plan      pass2BatchState
		payload   VideoAnalysisPayload
	)
	ctx := context.Background()

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		queue := testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		DeferCleanup(queue.Close)
		DeferCleanup(inspector.Close)
		w = NewWorker(conn, nil, "test-bucket", newTestGeminiClient(transport), queue, zap.NewNop())
		w.QueueInspector = inspector
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		testhelpers.FlushRedis()
		transport.Reset()
		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		const sid = "WARMUP-20261222-01JRECORDINGPASS2SEGMENTS0"
		payload = VideoAnalysisPayload{MediaDispatchVersion: 3, SessionID: sid, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup}
		prefix := fmt.Sprintf("videos/%d/%s/", profile.ID, sid)
		run = testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
			ProfileID: profile.ID, SessionID: sid, Version: db.RecordingMediaVersion,
			State: recordingSegmentsState, DispatchVersion: 3, Payload: recordingJSON(payload),
			AnalysisDispatched: true, AnalysisAttempts: 1,
			MergedObject: prefix + "merged.mp4", MergedGeneration: 51, MergedBytes: 1024,
		})
		prep = testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, State: "READY", PresetVersion: RecordingAnalysisPreset,
			SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			OutputObject: prefix + "derived/analysis/1/prepared.mp4", OutputGeneration: 52, OutputBytes: 512,
		})
		payload.MediaRunID, payload.AnalysisPreparationID = run.ID, prep.ID
		payload.FilePath, payload.SourceGeneration = "gs://test-bucket/"+prep.OutputObject, prep.OutputGeneration
		plan = pass2BatchState{
			Started: time.Now(), WorkoutType: payload.WorkoutType, Sync: []int{0, 1}, MergedAvailable: true,
			Upload: &gemini.UploadResult{FileURI: testGeminiBaseURL + "/files/segments", MIMEType: "video/mp4"},
			Windows: []pass2Window{
				{Seg: Segment{Start: "0:00", End: "0:10", Type: "Squat"}, ClipEnd: 10 * time.Second, CoreEnd: 10},
				{
					Seg:       Segment{Start: "0:10", End: "0:20", Type: "Burpee"},
					ClipStart: 10 * time.Second, ClipEnd: 20 * time.Second, CoreStart: 10, CoreEnd: 20,
				},
			},
		}
		items, err := w.preparePass2Windows(ctx, payload, plan.Upload, plan.Windows, plan.NewWOD)
		Expect(err).NotTo(HaveOccurred())
		plan.Keys = []string{items[0].checkpointKey, items[1].checkpointKey}
	})
	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(len(transport.Expectations)))
	})

	recoverPlan := func() {
		GinkgoHelper()
		Expect(conn.Model(&prep).Update("pass2_batch", recordingJSON(plan)).Error).To(Succeed())
		Expect(w.recoverRecordingVideoAnalysis(ctx, run)).To(Succeed())
	}

	Context("Cloud Tasks window reservations", func() {
		const queuePath = "projects/test/locations/as/queues/pass2-segment"
		const endpoint = "https://cloudtasks.googleapis.com"
		const tasks = "/v2/" + queuePath + "/tasks"
		BeforeEach(func() {
			service, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{Transport: transport}))
			Expect(err).NotTo(HaveOccurred())
			original := w
			DeferCleanup(func() { w = original })
			// Existing cloud plans must drain with routing disabled and no Redis inspector.
			router := NewRoutingQueueClient(w.QueueClient, service, CloudTasksConfig{
				QueuePaths: map[string]string{TypeRecordingPass2Segment: queuePath},
				TargetURL:  "https://worker.run.app/tasks",
			})
			w = NewWorker(conn, nil, "test-bucket", newTestGeminiClient(transport), router, zap.NewNop())
			run.State = recordingCloudSegmentsState
			Expect(conn.Model(&run).Update("state", run.State).Error).To(Succeed())
		})
		taskName := func(index int) string {
			return sanitizeCloudTaskID(segmentTaskID(recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion), index))
		}
		loadPlan := func() *pass2BatchState {
			GinkgoHelper()
			var saved db.AnalysisVideoPreparation
			Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
			current, err := loadRecordingPass2(saved)
			Expect(err).NotTo(HaveOccurred())
			return current
		}

		It("reserves each window once across concurrent recovery and an uncertain CreateTask response", func() {
			Expect(conn.Model(&prep).Update("pass2_batch", recordingJSON(plan)).Error).To(Succeed())
			for index, status := range []int{http.StatusGatewayTimeout, http.StatusOK} {
				transport.New(endpoint).Post(tasks).MatchBodyContains(taskName(index)).Reply(status).BodyString("{}")
			}
			done := make(chan error, 2)
			for range 2 {
				go func() { done <- w.recoverRecordingVideoAnalysis(ctx, run) }()
			}
			for range 2 {
				Eventually(done, 5*time.Second).Should(Receive(BeNil()))
			}
			Expect(w.recoverRecordingVideoAnalysis(ctx, run)).To(Succeed())
			current := loadPlan()
			Expect(current.SegmentCheckAt).To(HaveLen(2))
			Expect(current.StartedSegments).To(BeEmpty())
			for index := range 2 {
				Expect(current.SegmentCheckAt[index]).To(BeTemporally(">", time.Now()))
			}
		})

		It("defers checks for existing and uncertain deliveries and ignores a stale negative lookup", func() {
			past := time.Now().UTC().Add(-time.Minute)
			plan.SegmentCheckAt = map[int]time.Time{0: past, 1: past}
			for index, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
				transport.New(endpoint).Get(tasks + "/" + taskName(index)).Reply(status).BodyString("{}")
			}
			recoverPlan()
			current := loadPlan()
			for index := range 2 {
				Expect(current.SegmentCheckAt[index]).To(BeTemporally(">", time.Now()))
			}
			_, err := w.updateSegmentCheck(ctx, run, prep.ID, 0, past, time.Time{})
			Expect(err).NotTo(HaveOccurred())
			Expect(loadPlan().SegmentCheckAt).To(Equal(current.SegmentCheckAt))
		})

		It("refills only the freed slot and ignores a late missing response after claim", func() {
			// More pending windows than fit in a single wave.
			for index := len(plan.Windows); index <= maxConcurrentSegmentAnalyses; index++ {
				plan.Windows = append(plan.Windows, pass2Window{
					Seg: Segment{Type: "Squat"}, ClipStart: time.Duration(index) * time.Second,
					ClipEnd: time.Duration(index+1) * time.Second,
				})
				plan.Keys = append(plan.Keys, fmt.Sprintf("window-%d", index))
				plan.Sync = append(plan.Sync, index)
			}
			for index := range maxConcurrentSegmentAnalyses {
				transport.New(endpoint).Post(tasks).MatchBodyContains(taskName(index)).Reply(http.StatusOK).BodyString("{}")
			}
			recoverPlan()
			reserved := loadPlan()
			Expect(reserved.SegmentCheckAt).To(HaveLen(maxConcurrentSegmentAnalyses))
			payload.Pass2WindowIndex = ptr(1)
			Expect(db.WithSessionAutomaticWork(ctx, conn, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
				var latest db.AnalysisVideoPreparation
				if err := tx.First(&latest, prep.ID).Error; err != nil {
					return err
				}
				return claimRecordingSegment(tx, payload, run, &latest)
			})).To(Succeed())
			_, err := w.updateSegmentCheck(ctx, run, prep.ID, 1, reserved.SegmentCheckAt[1], time.Time{})
			Expect(err).NotTo(HaveOccurred())
			Expect(loadPlan().StopSegments).To(BeFalse())
			transport.New(endpoint).Post(tasks).MatchBodyContains(taskName(maxConcurrentSegmentAnalyses)).Reply(http.StatusOK).BodyString("{}")
			Expect(w.completeRecordingSegment(ctx, payload, gemini.BatchSegmentResult{Analysis: "second"}, nil)).To(Succeed())
			refilled := loadPlan()
			Expect(refilled.SegmentCheckAt).To(HaveLen(maxConcurrentSegmentAnalyses))
			Expect(refilled.SegmentCheckAt).NotTo(HaveKey(1))
			Expect(refilled.SegmentCheckAt).To(HaveKey(maxConcurrentSegmentAnalyses))
			Expect(refilled.SegmentCheckAt[0]).To(Equal(reserved.SegmentCheckAt[0]))
		})

		It("blocks new claims for a missing delivery while a sibling finishes and keeps its checkpoint", func() {
			plan.SegmentCheckAt = map[int]time.Time{0: time.Now().UTC().Add(-time.Minute)}
			plan.StartedSegments = map[int]time.Time{1: time.Now().UTC()}
			transport.New(endpoint).Get(tasks + "/" + taskName(0)).Reply(http.StatusNotFound).BodyString("{}")
			recoverPlan()
			Expect(loadPlan().StopSegments).To(BeTrue())
			payload.Pass2WindowIndex = ptr(0)
			Expect(w.handleCloudRecordingAnalysis(ctx, asynq.NewTask(TypeRecordingPass2Segment, recordingJSON(payload)))).To(Succeed())
			payload.Pass2WindowIndex = ptr(1)
			Expect(w.completeRecordingSegment(ctx, payload, gemini.BatchSegmentResult{Analysis: "kept"}, nil)).To(Succeed())
			var failed db.RecordingMediaRun
			Expect(conn.First(&failed, run.ID).Error).To(Succeed())
			Expect(failed.State).To(Equal("FAILED"))
			var saved db.AnalysisVideoPreparation
			Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
			Expect(saved.Pass2Batch).To(BeEmpty())
			texts, err := pass2CheckpointTexts(saved.Pass2Checkpoint)
			Expect(err).NotTo(HaveOccurred())
			Expect(texts).To(HaveKeyWithValue(plan.Keys[1], "kept"))
		})

		It("rejects an unreserved window and stops after a definitive dispatch error", func() {
			Expect(conn.Model(&prep).Update("pass2_batch", recordingJSON(plan)).Error).To(Succeed())
			payload.Pass2WindowIndex = ptr(0)
			Expect(w.handleCloudRecordingAnalysis(ctx, asynq.NewTask(TypeRecordingPass2Segment, recordingJSON(payload)))).To(Succeed())
			Expect(loadPlan().StartedSegments).To(BeEmpty())
			transport.New(endpoint).Post(tasks).MatchBodyContains(taskName(0)).Reply(http.StatusForbidden).BodyString("{}")
			Expect(w.recoverRecordingVideoAnalysis(ctx, run)).To(Succeed())
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal("FAILED"))
			Expect(current.Pass2SegmentExecutionBackend).To(BeEmpty())
		})
	})

	It("recovers lost deliveries and queues one finalizer after out-of-order and duplicate results", func() {
		recoverPlan()
		Expect(w.recoverRecordingVideoAnalysis(ctx, run)).To(Succeed())
		pending, err := inspector.ListPendingTasks(RecordingPass2QueueName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(2))
		tasks := make(map[int]*asynq.TaskInfo)
		for _, info := range pending {
			Expect(info.Type).To(Equal(TypeRecordingPass2Segment))
			Expect(info.Timeout).To(Equal(10 * time.Minute))
			var payload VideoAnalysisPayload
			Expect(json.Unmarshal(info.Payload, &payload)).To(Succeed())
			Expect(payload.Pass2WindowIndex).NotTo(BeNil())
			tasks[*payload.Pass2WindowIndex] = info
		}
		deliverTwice := func(index int, text string) {
			GinkgoHelper()
			info := tasks[index]
			Expect(info).NotTo(BeNil())
			Expect(inspector.DeleteTask(RecordingPass2QueueName, info.ID)).To(Succeed())
			mockGeminiTextSuccess(transport, text)
			for range 2 {
				Expect(w.HandleVideoAnalysisTask(ctx, asynq.NewTask(info.Type, info.Payload))).To(Succeed())
			}
		}
		deliverTwice(1, "second")
		var current db.RecordingMediaRun
		Expect(conn.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal(recordingSegmentsState))
		deliverTwice(0, "first")

		Expect(conn.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal(recordingFinalizeState))
		Expect(current.AnalysisAttempts).To(Equal(1))
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		texts, err := pass2CheckpointTexts(saved.Pass2Checkpoint)
		Expect(err).NotTo(HaveOccurred())
		Expect(texts).To(Equal(map[string]string{plan.Keys[0]: "first", plan.Keys[1]: "second"}))
		var remaining pass2BatchState
		Expect(json.Unmarshal(saved.Pass2Batch, &remaining)).To(Succeed())
		Expect(remaining.Sync).To(BeEmpty())
		Expect(remaining.StartedSegments).To(BeEmpty())
		pending, err = inspector.ListPendingTasks(RecordingPass2QueueName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(1))
		Expect(pending[0].Type).To(Equal(TypeRecordingFinalize))
		Expect(pending[0].Timeout).To(Equal(15 * time.Minute))
	})

	It("waits for an active sibling and saves its result before enabling manual recovery", func() {
		plan.StartedSegments = map[int]time.Time{0: time.Now().Add(-12 * time.Minute), 1: time.Now()}
		recoverPlan()
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		stopping, err := loadRecordingPass2(saved)
		Expect(err).NotTo(HaveOccurred())
		Expect(stopping.StopSegments).To(BeTrue())
		Expect(saved.Pass2Cleanup).To(BeEmpty())
		payload.Pass2WindowIndex = ptr(1)
		result := gemini.BatchSegmentResult{Analysis: "late but successful"}
		Expect(w.completeRecordingSegment(ctx, payload, result, nil)).To(Succeed())
		var current db.RecordingMediaRun
		Expect(conn.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal("FAILED"))
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		texts, err := pass2CheckpointTexts(saved.Pass2Checkpoint)
		Expect(err).NotTo(HaveOccurred())
		Expect(texts).To(HaveKeyWithValue(plan.Keys[1], result.Analysis))
		Expect(saved.Pass2Cleanup).NotTo(BeEmpty())
	})

	It("merges simultaneous completions under the session lock and queues a single finalizer", func() {
		plan.StartedSegments = map[int]time.Time{0: time.Now(), 1: time.Now()}
		recoverPlan()
		done := make(chan error, 2)
		for index := range 2 {
			go func() {
				p := payload
				p.Pass2WindowIndex = &index
				result := gemini.BatchSegmentResult{Analysis: fmt.Sprintf("window %d", index)}
				done <- w.completeRecordingSegment(ctx, p, result, nil)
			}()
		}
		for range 2 {
			Eventually(done, 5*time.Second).Should(Receive(BeNil()))
		}
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		texts, err := pass2CheckpointTexts(saved.Pass2Checkpoint)
		Expect(err).NotTo(HaveOccurred())
		Expect(texts).To(Equal(map[string]string{plan.Keys[0]: "window 0", plan.Keys[1]: "window 1"}))
		pending, err := inspector.ListPendingTasks(RecordingPass2QueueName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(1))
		Expect(pending[0].Type).To(Equal(TypeRecordingFinalize))
	})

	It("leaves an expired paid claim for manual retry without another Gemini call", func() {
		plan.Sync = []int{0}
		plan.StartedSegments = map[int]time.Time{0: time.Now().Add(-12 * time.Minute)}
		checkpoint := recordingJSON(map[string]string{plan.Keys[1]: "second"})
		Expect(conn.Model(&prep).Update("pass2_checkpoint", checkpoint).Error).To(Succeed())
		recoverPlan()
		var failed db.RecordingMediaRun
		Expect(conn.First(&failed, run.ID).Error).To(Succeed())
		Expect(failed.State).To(Equal("FAILED"))
		Expect(failed.FailedStage).To(Equal("analysis"))
		var result db.AnalysisResult
		Expect(conn.Where("session_id = ?", run.SessionID).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("FAILED"))
		Expect(transport.Requests()).To(BeEmpty())
	})
})
