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

var _ = Describe("recoverRecordingVideoAnalysis (Cloud Tasks video:pass2_poll)", Ordered, ContinueOnFailure, func() {
	const (
		queuePath = "projects/test/locations/as/queues/pass2-poll"
		jobName   = "batches/recording-pass2"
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
		// Producer routing is disabled after rollback. The existing poll still belongs to Cloud Tasks.
		router := NewRoutingQueueClient(redis, service, CloudTasksConfig{
			Pass2PollQueuePath: queuePath,
			TargetURL:          "https://worker.run.app/tasks",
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

	mockLookup := func(status int) {
		id := recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion)
		transport.New("https://cloudtasks.googleapis.com").
			Get("/v2/" + queuePath + "/tasks/" + sanitizeCloudTaskID(id)).
			Reply(status).BodyString("{}")
	}
	loadRun := func() db.RecordingMediaRun {
		GinkgoHelper()
		var current db.RecordingMediaRun
		Expect(w.DB.First(&current, run.ID).Error).To(Succeed())
		return current
	}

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

	DescribeTable("defers further checks without changing poll ownership", func(status int) {
		mockLookup(status)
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
		mockLookup(http.StatusNotFound)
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
})
