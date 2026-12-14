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
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("Activity review batch replay", func() {
	DescribeTable("queues only owned, still-bound windows for synchronous fallback once",
		func(wholeJobFailed bool, want []int) {
			job := activityReviewBatchJob{
				JobName: "batches/old", WindowKeys: []string{"detached", "foreign", "moved", "done", "retry", "retry", "other"},
			}
			windows := []activityReviewWindowSlot{
				{Key: "detached", State: "pending", LeaseToken: "ours", SyncOnly: true},
				{Key: "foreign", State: "pending", LeaseToken: "theirs", BatchJobName: job.JobName},
				{Key: "moved", State: "pending", LeaseToken: "ours", BatchJobName: "batches/new"},
				{Key: "done", State: "completed", LeaseToken: "ours", BatchJobName: job.JobName},
				{Key: "retry", State: "pending", LeaseToken: "ours", BatchJobName: job.JobName},
				{Key: "other", State: "pending", LeaseToken: "ours", BatchJobName: job.JobName},
			}
			unchanged := append([]activityReviewWindowSlot(nil), windows[:4]...)
			var retryAt map[string]time.Time
			if !wholeJobFailed {
				now := time.Now().UTC()
				retryAt = map[string]time.Time{"detached": now, "foreign": now, "moved": now, "done": now, "retry": now}
			}
			Expect(activityReviewFallbackIndices(windows, job, "ours", retryAt)).To(Equal(want))
			Expect(windows[:4]).To(Equal(unchanged))
			Expect(windows[4].SyncOnly).To(BeTrue())
			Expect(windows[4].BatchJobName).To(BeEmpty())
			if !wholeJobFailed {
				Expect(windows[4].NextAttemptAt).To(HaveValue(Equal(retryAt["retry"])))
			}
			Expect(activityReviewFallbackIndices(windows, job, "ours", retryAt)).To(BeEmpty())
		},
		Entry("after a batch failure", true, []int{4, 5}),
		Entry("after a successful poll with one retryable item", false, []int{4}),
	)

	It("never reserves a deadline in the past after preparing other jobs", func() {
		now := time.Now().UTC()
		ledger := activityReviewWindowLedger{}
		Expect(reserveActivityReviewPoll(&ledger, now.Add(-time.Minute))).To(Equal(1))
		Expect(ledger.PollEnqueueStatus).To(Equal(activity.ReviewEnqueueReserved))
		Expect(ledger.NextPollAt).To(HaveValue(BeTemporally(">=", now)))
	})

	It("honors a later queue timestamp without shortening a future deadline", func() {
		now := time.Now().UTC()
		requested := now.Add(time.Minute)
		later := requested.Add(time.Minute)
		Expect(activityReviewPollDispatchTime(requested, nil)).To(Equal(requested))
		Expect(activityReviewPollDispatchTime(requested, &asynq.TaskInfo{})).To(Equal(requested))
		Expect(activityReviewPollDispatchTime(requested, &asynq.TaskInfo{NextProcessAt: now})).To(Equal(requested))
		Expect(activityReviewPollDispatchTime(requested, &asynq.TaskInfo{NextProcessAt: later})).To(Equal(later))
	})
})

var _ = Describe("Activity review batch replay scheduling", Ordered, ContinueOnFailure, func() {
	var (
		conn      *gorm.DB
		queue     *asynq.Client
		inspector *asynq.Inspector
	)

	BeforeAll(func() {
		var err error
		conn, err = testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
		sqlDB, err := conn.DB()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(sqlDB.Close)
		queue = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		DeferCleanup(queue.Close)
		DeferCleanup(inspector.Close)
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		testhelpers.FlushRedis()
	})

	It("schedules one poll for a running job while a detached retry is in flight", func() {
		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		session := testhelpers.CreateSession(conn, &db.Session{
			SessionID: "WOD-20261201-01JACTREPLAYTEST0000000000", ProfileID: profile.ID, WorkoutType: WorkoutTypeWOD,
		})
		var rows []db.ChunkAnalysisResult
		for _, start := range []float64{0, 10} {
			row := liveTestRow(0, start, start+10)
			row.ProfileID, row.SessionID = profile.ID, session.SessionID
			row.FilePath = fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_%g.mp4", profile.ID, session.SessionID, start)
			rows = append(rows, testhelpers.CreateChunkAnalysisResult(conn, &row))
		}
		p := ActivityReviewPayload{
			ProfileID: profile.ID, SessionID: session.SessionID, SourceVersion: activity.SourceVersion(rows), Generation: 1, RunSeq: 1,
			Object: fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID),
		}
		expires := time.Now().UTC().Add(3 * time.Minute)
		ledger := activityReviewWindowLedger{
			Planned: true, SourceVersion: p.SourceVersion, MediaGeneration: p.Generation, ReviewVersion: activity.Version, RunSeq: p.RunSeq,
			Windows: []activityReviewWindowSlot{
				{Key: "sync", State: "pending", ChunkIDs: []uint{rows[0].ID}, Indices: []int{0}, WinEnd: 10, CoreEnd: 10, Valid: true,
					SyncOnly: true, ReservedAttempts: activityReviewMaxWindowAttempts, LeaseToken: "fallback", LeaseExpiresAt: &expires},
				{Key: "batch", State: "pending", ChunkIDs: []uint{rows[1].ID}, Indices: []int{1}, WinStart: 10, WinEnd: 20, CoreStart: 10, CoreEnd: 20, Valid: true,
					ReservedAttempts: 1, BatchJobName: "batches/current"},
			},
			BatchJobs: []activityReviewBatchJob{{
				JobName: "batches/current", Model: gemini.ModelHydrogen4, WindowKeys: []string{"sync", "batch"},
				AttemptNums: []int{1, 1}, SubmittedAt: time.Now().UTC(),
			}},
		}
		Expect(conn.Model(&session).Update("activity_review_attempts", recordingJSON(ledger)).Error).To(Succeed())

		const base = "https://generativelanguage.googleapis.com"
		transport := testhelpers.NewMockTransport()
		transport.New(base).Get("/v1beta/batches/current").Reply(http.StatusOK).
			JSON(map[string]any{"name": "batches/current", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey: "test", BaseURL: base, HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())
		storageTransport := testhelpers.NewMockTransport()
		storage, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())
		w := NewWorker(conn, storage, "test-bucket", client, queue, zap.NewNop())
		w.ActivityCountingEnabled = true
		w.GeminiBatchEnabled = true
		w.GeminiBatchTimeout = 5 * time.Minute
		w.activityReviewBatchPollDelay = func(int) time.Duration { return 30 * time.Second }
		task, err := NewActivityReviewTask(p, 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.HandleActivityReviewTask(context.Background(), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		Expect(storageTransport.Requests()).To(BeEmpty())

		scheduled, err := inspector.ListScheduledTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(scheduled).To(HaveLen(1))
		var updated db.Session
		Expect(conn.First(&updated, session.ID).Error).To(Succeed())
		var after activityReviewWindowLedger
		Expect(json.Unmarshal(updated.ActivityReviewAttempts, &after)).To(Succeed())
		Expect(after.Windows[0].State).To(Equal("pending"))
		Expect(after.Windows[0].LeaseToken).To(Equal("fallback"))
		Expect(after.PollEnqueueStatus).To(Equal(activity.ReviewEnqueueDispatched))
		Expect(after.NextPollAt).To(HaveValue(BeTemporally("~", scheduled[0].NextProcessAt, time.Second)))
		Expect(after.NextPollAt).To(HaveValue(BeTemporally("<", expires)))
		var summary activity.Summary
		Expect(json.Unmarshal(updated.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("running"))

		// The synchronous worker may abort after this poll is in the queue.
		Expect(w.recordActivityReviewExecutionFailure(context.Background(), p, "fallback", "worker stopped")).To(Succeed())
		Expect(conn.First(&updated, session.ID).Error).To(Succeed())
		Expect(json.Unmarshal(updated.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("running"))
		canResume, _ := activity.EvaluateResume(&summary, updated.ActivityReviewAttempts, false, scheduled[0].NextProcessAt)
		Expect(canResume).To(BeFalse())
	})
})
