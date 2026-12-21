package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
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
