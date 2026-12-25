package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/option"
	"google.golang.org/api/run/v2"
	"gorm.io/gorm"
)

const (
	testMergeJobName = "projects/test/locations/asia-northeast3/jobs/media-merge"
	testMergeJobPath = "/v2/" + testMergeJobName + ":run"
)

func newMergeJobService(transport http.RoundTripper) *run.Service {
	service, err := run.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
	Expect(err).NotTo(HaveOccurred())
	return service
}

func createPendingMerge(conn *gorm.DB) db.RecordingMediaRun {
	return testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
		Version: db.RecordingMediaVersion, State: "MERGING", DispatchVersion: 3,
		MergeBackend: db.MergeBackendCloudRunJobs, ManifestHash: "sealed",
		Manifest: recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: 1, SourceGeneration: 1}}),
		Payload:  recordingJSON(VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}),
	})
}

var _ = Describe("dispatchMergeJob", Ordered, ContinueOnFailure, func() {
	var conn *gorm.DB
	var w *Worker
	var inspector *asynq.Inspector
	var transport *testhelpers.MockTransport
	var onLaunch func(*http.Request)
	ctx := context.Background()

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		queue := testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		DeferCleanup(queue.Close)
		DeferCleanup(inspector.Close)
		transport = testhelpers.NewMockTransport()
		w = NewWorker(conn, nil, "test-bucket", nil, queue, zap.NewNop())
		w.QueueInspector = inspector
		w.MergeJobName = testMergeJobName
		w.MergeJobClient = newMergeJobService(roundTripInspector{
			base: transport,
			onRequest: func(req *http.Request) {
				if onLaunch != nil {
					onLaunch(req)
				}
			},
		})
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		testhelpers.FlushRedis()
		transport.Reset()
		onLaunch = nil
	})

	accepted := func() {
		transport.New("https://run.googleapis.com").Post(testMergeJobPath).
			Reply(http.StatusOK).JSON(map[string]string{"name": "operations/merge"})
	}
	expectFailed := func(recording db.RecordingMediaRun) {
		var current db.RecordingMediaRun
		Expect(conn.First(&current, recording.ID).Error).To(Succeed())
		Expect(current.State).To(Equal("FAILED"))
		Expect(current.FailedStage).To(Equal("merge"))
		Expect(current.MergeJobSlot).To(BeZero())
		Expect(current.LeaseToken).To(BeEmpty())
		Expect(current.DispatchVersion).To(Equal(recording.DispatchVersion + 1))
		var analysis db.AnalysisResult
		Expect(conn.Where("session_id = ?", recording.SessionID).First(&analysis).Error).To(Succeed())
		Expect(analysis.Status).To(Equal("FAILED"))
	}

	It("commits one slot before launching and drains assigned work after producer rollback", func() {
		recording := createPendingMerge(conn)
		accepted()
		onLaunch = func(req *http.Request) {
			var current db.RecordingMediaRun
			Expect(conn.WithContext(req.Context()).First(&current, recording.ID).Error).To(Succeed())
			Expect(current.MergeJobSlot).To(Equal(1))
			Expect(current.NextAttemptAt).To(HaveValue(BeTemporally(">", time.Now())))
			Expect(conn.WithContext(req.Context()).Exec("SELECT id FROM profiles WHERE id = ? FOR UPDATE NOWAIT", recording.ProfileID).Error).To(Succeed())
		}
		Expect(w.MergeJobEnabled).To(BeFalse())
		w.recoverRecordingMedia(ctx)
		Expect(w.dispatchMergeJob(ctx, recording)).To(Succeed())
		w.recoverRecordingMedia(ctx)
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(transport.Requests()[0].Body).To(MatchJSON(fmt.Sprintf(`{
			"overrides": {"containerOverrides": [{"name": "merge", "env": [
				{"name": "MERGE_RUN_ID", "value": "%d"},
				{"name": "MERGE_DISPATCH_VERSION", "value": "3"}
			]}]}
		}`, recording.ID)))
	})

	It("leaves a fifth recording pending until a slot is released", func() {
		first := createPendingMerge(conn)
		second := createPendingMerge(conn)
		third := createPendingMerge(conn)
		fourth := createPendingMerge(conn)
		fifth := createPendingMerge(conn)
		for range 5 {
			accepted()
		}
		w.recoverRecordingMedia(ctx)
		Expect(transport.Requests()).To(HaveLen(4))
		Expect(conn.First(&first, first.ID).Error).To(Succeed())
		Expect(conn.First(&second, second.ID).Error).To(Succeed())
		Expect(conn.First(&third, third.ID).Error).To(Succeed())
		Expect(conn.First(&fourth, fourth.ID).Error).To(Succeed())
		Expect([]int{first.MergeJobSlot, second.MergeJobSlot, third.MergeJobSlot, fourth.MergeJobSlot}).To(ConsistOf(1, 2, 3, 4))
		Expect(conn.First(&fifth, fifth.ID).Error).To(Succeed())
		Expect(fifth.MergeJobSlot).To(BeZero())
		Expect(fifth.Attempts).To(BeZero())
		Expect(conn.Model(&first).Update("state", "CANCELLED").Error).To(Succeed())
		w.recoverRecordingMedia(ctx)
		Expect(transport.Verify()).To(Succeed())
		Expect(conn.First(&fifth, fifth.ID).Error).To(Succeed())
		Expect(fifth.MergeJobSlot).To(Equal(1))
	})

	It("admits both profiles exactly once when coordinators and recovery race", func() {
		first := createPendingMerge(conn)
		second := createPendingMerge(conn)
		accepted()
		accepted()
		start := make(chan struct{})
		results := make(chan error, 4)
		for _, recording := range []db.RecordingMediaRun{first, second, first, second} {
			go func() {
				<-start
				results <- w.dispatchMergeJob(ctx, recording)
			}()
		}
		close(start)
		var failures []error
		for range 4 {
			if err := <-results; err != nil {
				failures = append(failures, err)
			}
		}
		Expect(failures).To(BeEmpty())
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(2))
		Expect(conn.First(&first, first.ID).Error).To(Succeed())
		Expect(conn.First(&second, second.ID).Error).To(Succeed())
		Expect([]int{first.MergeJobSlot, second.MergeJobSlot}).To(ConsistOf(1, 2))
	})

	It("records a definite launcher rejection for manual retry without queue fallback", func() {
		recording := createPendingMerge(conn)
		transport.New("https://run.googleapis.com").Post(testMergeJobPath).
			Reply(http.StatusForbidden).JSON(map[string]any{"error": map[string]any{"code": 403, "message": "denied"}})
		Expect(w.dispatchMergeJob(ctx, recording)).To(Succeed())
		w.recoverRecordingMedia(ctx)
		expectFailed(recording)
		Expect(transport.Requests()).To(HaveLen(1))
		queues, err := inspector.Queues()
		Expect(err).NotTo(HaveOccurred())
		for _, name := range queues {
			pending, err := inspector.ListPendingTasks(name)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
		}
	})

	It("waits for an ambiguous launch and fences a late container after timeout", func() {
		recording := createPendingMerge(conn)
		transport.New("https://run.googleapis.com").Post(testMergeJobPath).
			Reply(http.StatusBadGateway).JSON(map[string]any{"error": map[string]any{"code": 502}})
		Expect(w.dispatchMergeJob(ctx, recording)).To(Succeed())
		w.recoverRecordingMedia(ctx)
		Expect(conn.First(&recording, recording.ID).Error).To(Succeed())
		Expect(recording.State).To(Equal("MERGING"))
		Expect(recording.MergeJobSlot).To(Equal(1))
		Expect(conn.Model(&recording).Update("next_attempt_at", time.Now().Add(-time.Second)).Error).To(Succeed())
		Expect(w.RunMergeJob(ctx, recording.ID, recording.DispatchVersion)).To(Succeed())
		w.recoverRecordingMedia(ctx)
		expectFailed(recording)
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("keeps the manual retry visible if the Job was deprovisioned", func() {
		recording := createPendingMerge(conn)
		disabled := *w
		disabled.MergeJobClient = nil
		Expect(disabled.dispatchMergeJob(ctx, recording)).To(Succeed())
		expectFailed(recording)
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("ignores late launch failures and stale expiry checks until the claimed lease expires", func() {
		recording := createPendingMerge(conn)
		accepted()
		Expect(w.dispatchMergeJob(ctx, recording)).To(Succeed())
		Expect(conn.First(&recording, recording.ID).Error).To(Succeed())
		token, err := w.claimRecordingMedia(ctx, recording, "recording_media_runs", recording.ID, recording.DispatchVersion, "MERGING")
		Expect(err).NotTo(HaveOccurred())
		Expect(w.failPendingMergeJob(ctx, recording, "late rejection")).To(Succeed())
		Expect(w.failRecordingMedia(ctx, recording, "recording_media_runs", recording.ID, token, "merge", errRecordingLeaseExpired)).To(Succeed())
		Expect(conn.First(&recording, recording.ID).Error).To(Succeed())
		Expect(recording.LeaseToken).To(Equal(token))
		Expect(recording.MergeJobSlot).To(Equal(1))
		Expect(conn.Model(&recording).Update("lease_expires_at", time.Now().Add(-time.Second)).Error).To(Succeed())
		w.recoverRecordingMedia(ctx)
		expectFailed(recording)
		Expect(transport.Requests()).To(HaveLen(1))
	})
})

var _ = Describe("RunMergeJob", Ordered, ContinueOnFailure, func() {
	var conn *gorm.DB
	var job *Worker
	var transport *testhelpers.MockTransport
	ctx := context.Background()
	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		storage, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		job = NewWorker(conn, storage, "test-bucket", nil, nil, zap.NewNop())
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		transport.Reset()
	})

	It("fences Redis, unreserved, stale and misrouted deliveries before any media I/O", func() {
		recording := createPendingMerge(conn)
		task := asynq.NewTask(TypeMergeRecordingMedia, recordingJSON(recordingMediaTask{RunID: recording.ID, DispatchVersion: recording.DispatchVersion}))
		Expect(job.HandleMergeRecordingMediaTask(ctx, task)).To(Succeed())
		Expect(job.RunMergeJob(ctx, recording.ID, recording.DispatchVersion)).To(Succeed())
		Expect(conn.Model(&recording).Updates(map[string]any{"merge_job_slot": 1, "next_attempt_at": time.Now().Add(time.Minute)}).Error).To(Succeed())
		Expect(job.RunMergeJob(ctx, recording.ID, recording.DispatchVersion-1)).To(Succeed())
		Expect(conn.Model(&recording).Updates(map[string]any{"merge_backend": "", "merge_job_slot": 0, "next_attempt_at": nil}).Error).To(Succeed())
		Expect(job.RunMergeJob(ctx, recording.ID, recording.DispatchVersion)).To(Succeed())
		Expect(conn.First(&recording, recording.ID).Error).To(Succeed())
		Expect(recording.Attempts).To(BeZero())
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("retains staging and fails the execution once when conditional publication fails", func() {
		recording := createPendingMerge(conn)
		prefix := fmt.Sprintf("videos/%d/%s/", recording.ProfileID, recording.SessionID)
		staging := prefix + "derived/merge/verified.mp4"
		Expect(conn.Model(&recording).Updates(map[string]any{
			"merge_job_slot": 1, "next_attempt_at": time.Now().Add(time.Minute),
			"merged_staging_object": staging, "merged_staging_generation": 17,
		}).Error).To(Succeed())
		transport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + url.PathEscape(prefix+"merged.mp4")).
			Reply(http.StatusForbidden).JSON(map[string]any{"error": map[string]any{"code": 403, "message": "denied"}})
		Expect(job.RunMergeJob(ctx, recording.ID, recording.DispatchVersion)).To(HaveOccurred())
		Expect(job.RunMergeJob(ctx, recording.ID, recording.DispatchVersion)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(conn.First(&recording, recording.ID).Error).To(Succeed())
		Expect(recording.State).To(Equal("FAILED"))
		Expect(recording.FailedStage).To(Equal("merge"))
		Expect(recording.MergeExecutionBackend).To(Equal(db.MergeBackendCloudRunJobs))
		Expect(recording.MergeJobSlot).To(BeZero())
		Expect(recording.MergedStagingGeneration).To(Equal(int64(17)))
		Expect(recording.Attempts).To(Equal(1))
	})
})
