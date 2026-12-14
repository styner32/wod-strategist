package worker

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/wod-strategist/api/internal/workfence"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("buildActivityReviewWindowSlots", func() {
	rows := []db.ChunkAnalysisResult{{ID: 10}, {ID: 20}, {ID: 30}}
	p := activityReviewPayload{SourceVersion: "source", Generation: 2}

	It("preserves context and core bounds and copies the planned chunk order", func() {
		batch := activityReviewBatch{
			Indices:   []int{1, 2},
			WinStart:  5,
			WinEnd:    35,
			CoreStart: 10,
			CoreEnd:   30,
			Valid:     true,
		}
		key := formatActivityReviewWindowKey(p, batch, rows)
		slots := buildActivityReviewWindowSlots(p, rows, []activityReviewBatch{batch}, 0)
		batch.Indices[0] = 0
		Expect(slots).To(Equal([]activityReviewWindowSlot{{
			Key:       key,
			ChunkIDs:  []uint{20, 30},
			Indices:   []int{1, 2},
			WinStart:  5,
			WinEnd:    35,
			CoreStart: 10,
			CoreEnd:   30,
			Valid:     true,
			State:     "pending",
		}}))
	})

	DescribeTable("retains the attempt budget and failure reason",
		func(valid bool, attempts int, state, stage string) {
			batches := []activityReviewBatch{{
				Indices: []int{0},
				WinEnd:  10,
				CoreEnd: 10,
				Valid:   valid,
			}}
			slot := buildActivityReviewWindowSlots(p, rows, batches, attempts)[0]
			Expect(slot.ReservedAttempts).To(Equal(attempts))
			Expect(slot.State).To(Equal(state))
			Expect(slot.LastStage).To(Equal(stage))
			if state == "failed" {
				Expect(slot.ChunkReviews).To(Equal([]activity.ReviewedChunk{{ChunkID: 10, State: "failed"}}))
			}
		},
		Entry("one attempt left", true, activityReviewMaxWindowAttempts-1, "pending", ""),
		Entry("attempts exhausted", true, activityReviewMaxWindowAttempts, "failed", ""),
		Entry("invalid initial window", false, 0, "failed", "invalid_clock"),
		Entry("invalid exhausted window", false, activityReviewMaxWindowAttempts, "failed", "invalid_clock"),
	)
})

var _ = Describe("activityReviewPoll.recordReservation", func() {
	DescribeTable("keeps the previous reservation if the next transaction fails",
		func(candidate int) {
			previous := activityReviewPoll{seq: 3, at: time.Now().UTC().Add(time.Minute)}
			poll := previous
			txErr := errors.New("transaction aborted")
			Expect(poll.recordReservation(candidate, previous.at.Add(-time.Second), txErr)).To(MatchError(txErr))
			Expect(poll).To(Equal(previous))
		},
		Entry("before changing the ledger", 0),
		Entry("after incrementing the sequence but before commit", 4),
	)

	It("uses the new sequence and deadline together after commit", func() {
		poll := activityReviewPoll{seq: 3, at: time.Now().UTC().Add(time.Minute)}
		earlier := poll.at.Add(-time.Second)
		Expect(poll.recordReservation(4, earlier, nil)).To(Succeed())
		Expect(poll).To(Equal(activityReviewPoll{seq: 4, at: earlier}))
	})
})

var _ = Describe("activityReviewPoll.shouldRecover", func() {
	DescribeTable("only dispatches an unattempted reservation without a pending task retry",
		func(retries, maxRetries int, taskErr error, want bool) {
			ctx := WithRetryCount(WithMaxRetry(context.Background(), maxRetries), retries)
			poll := activityReviewPoll{seq: 1}
			Expect(poll.shouldRecover(ctx, taskErr)).To(Equal(want))
		},
		Entry("first Redis delivery", 0, 2, context.DeadlineExceeded, false),
		Entry("remaining Redis retry", 1, 2, context.DeadlineExceeded, false),
		Entry("last Redis delivery", 2, 2, context.DeadlineExceeded, true),
		Entry("no retries configured", 0, 0, context.DeadlineExceeded, true),
		Entry("skipped automatic retries", 0, 2, fmt.Errorf("terminal: %w", asynq.SkipRetry), true),
		Entry("cancelled session", 0, 0, fmt.Errorf("guard: %w", db.ErrSessionWorkCancelled), false),
		Entry("superseded source", 0, 0, errActivitySourceSuperseded, false),
		Entry("successful task", 0, 0, nil, false),
	)

	It("does not recover a cancelled session when the task reports only context cancellation", func() {
		ctx, cancel := context.WithCancelCause(WithMaxRetry(context.Background(), 0))
		cancel(db.ErrSessionWorkCancelled)
		poll := activityReviewPoll{seq: 1}
		Expect(poll.shouldRecover(ctx, ctx.Err())).To(BeFalse())
	})
})

var _ = Describe("dispatchActivityReviewPoll", Ordered, ContinueOnFailure, func() {
	var w *Worker
	BeforeAll(func() {
		// A definitive queue rejection exercises Enqueue without any network calls.
		w = &Worker{QueueClient: NewRoutingQueueClient(nil, nil, CloudTasksConfig{
			EnabledTypes: []string{TypeActivityReview},
		})}
	})

	It("allows recovery when the task deadline passes before the queue call", func() {
		ctx, cancel := context.WithDeadline(WithMaxRetry(context.Background(), 0), time.Now().Add(-time.Second))
		defer cancel()
		poll := activityReviewPoll{seq: 1}
		err := w.dispatchActivityReviewPoll(ctx, activityReviewPayload{}, &poll)
		Expect(err).To(MatchError(context.DeadlineExceeded))
		Expect(poll.shouldRecover(ctx, err)).To(BeTrue())
	})

	It("never retries an actual enqueue rejection through recovery", func() {
		ctx := WithMaxRetry(context.Background(), 0)
		poll := activityReviewPoll{seq: 1}
		err := w.dispatchActivityReviewPoll(ctx, activityReviewPayload{}, &poll)
		Expect(err).To(MatchError(ErrCloudTasksConfigIncomplete))
		Expect(poll.shouldRecover(ctx, err)).To(BeFalse())
	})

	It("honors the session fence even on a detached recovery context", func() {
		ctx := workfence.WithGuard(context.Background(), func(context.Context) error {
			return db.ErrSessionWorkCancelled
		})
		poll := activityReviewPoll{seq: 1}
		err := w.dispatchActivityReviewPoll(context.WithoutCancel(ctx), activityReviewPayload{}, &poll)
		Expect(errors.Is(err, db.ErrSessionWorkCancelled)).To(BeTrue())
		Expect(poll.attempted).To(BeFalse())
	})
})

var _ = Describe("activityReviewFallbackIndices", func() {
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
})

var _ = Describe("reserveActivityReviewPoll", func() {
	It("never reserves a deadline in the past after preparing other jobs", func() {
		now := time.Now().UTC()
		ledger := activityReviewWindowLedger{}
		Expect(reserveActivityReviewPoll(&ledger, now.Add(-time.Minute))).To(Equal(1))
		Expect(ledger.PollEnqueueStatus).To(Equal(activity.ReviewEnqueueReserved))
		Expect(ledger.NextPollAt).To(HaveValue(BeTemporally(">=", now)))
	})
})

var _ = Describe("activityReviewPollDispatchTime", func() {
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

var _ = Describe("handleActivityReviewTaskWindowRetry batch replay scheduling", Ordered, ContinueOnFailure, func() {
	const base = "https://generativelanguage.googleapis.com"
	var (
		conn                        *gorm.DB
		queue                       *asynq.Client
		inspector                   *asynq.Inspector
		w                           *Worker
		transport, storageTransport *testhelpers.MockTransport
		onStorageRead               func() error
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
		transport = testhelpers.NewMockTransport()
		storageTransport = testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			BaseURL:    base,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())
		storage, err := testhelpers.NewStorageClient("test-bucket", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if onStorageRead != nil {
				if err := onStorageRead(); err != nil {
					return nil, err
				}
			}
			return storageTransport.RoundTrip(r)
		}))
		Expect(err).NotTo(HaveOccurred())
		w = NewWorker(conn, storage, "test-bucket", client, queue, zap.NewNop())
		w.ActivityCountingEnabled = true
		w.GeminiBatchEnabled = true
		w.GeminiBatchTimeout = 5 * time.Minute
		w.activityReviewBatchPollDelay = func(int) time.Duration { return 30 * time.Second }
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		testhelpers.FlushRedis()
		transport.Reset()
		storageTransport.Reset()
		onStorageRead = nil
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

		transport.New(base).Get("/v1beta/batches/current").Reply(http.StatusOK).
			JSON(map[string]any{"name": "batches/current", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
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

	prepareFailedDownload := func() (ActivityReviewPayload, db.Session) {
		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		session := testhelpers.CreateSession(conn, &db.Session{
			SessionID:   "WOD-20261201-01JACTRESERVEDPOLL00000000",
			ProfileID:   profile.ID,
			WorkoutType: WorkoutTypeWOD,
		})

		var rows []db.ChunkAnalysisResult
		for _, start := range []float64{0, 10} {
			row := liveTestRow(0, start, start+10)
			row.ProfileID = profile.ID
			row.SessionID = session.SessionID
			row.FilePath = fmt.Sprintf(
				"gs://test-bucket/videos/%d/%s/chunk_%g.mp4",
				profile.ID,
				session.SessionID,
				start,
			)
			rows = append(rows, testhelpers.CreateChunkAnalysisResult(conn, &row))
		}

		p := ActivityReviewPayload{
			ProfileID:     profile.ID,
			SessionID:     session.SessionID,
			SourceVersion: activity.SourceVersion(rows),
			Generation:    1,
			RunSeq:        1,
			Object:        fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID),
		}
		submittedAt := time.Now().UTC()
		ledger := activityReviewWindowLedger{
			Planned:         true,
			SourceVersion:   p.SourceVersion,
			MediaGeneration: p.Generation,
			ReviewVersion:   activity.Version,
			RunSeq:          p.RunSeq,
			Windows: []activityReviewWindowSlot{
				{
					Key:              "batch-a",
					State:            "pending",
					ChunkIDs:         []uint{rows[0].ID},
					Indices:          []int{0},
					WinStart:         0,
					WinEnd:           10,
					CoreStart:        0,
					CoreEnd:          10,
					Valid:            true,
					ReservedAttempts: 1,
					BatchJobName:     "batches/running-a",
				},
				{
					Key:              "batch-b",
					State:            "pending",
					ChunkIDs:         []uint{rows[1].ID},
					Indices:          []int{1},
					WinStart:         10,
					WinEnd:           20,
					CoreStart:        10,
					CoreEnd:          20,
					Valid:            true,
					ReservedAttempts: 1,
					BatchJobName:     "batches/failed-b",
				},
			},
			BatchJobs: []activityReviewBatchJob{
				{
					JobName:     "batches/running-a",
					Model:       gemini.ModelHydrogen4,
					WindowKeys:  []string{"batch-a"},
					AttemptNums: []int{1},
					SubmittedAt: submittedAt,
				},
				{
					JobName:     "batches/failed-b",
					Model:       gemini.ModelHydrogen4,
					WindowKeys:  []string{"batch-b"},
					AttemptNums: []int{1},
					SubmittedAt: submittedAt,
				},
			},
		}
		Expect(conn.Model(&session).Update("activity_review_attempts", recordingJSON(ledger)).Error).To(Succeed())

		transport.New(base).
			Get("/v1beta/batches/running-a").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/running-a",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})
		transport.New(base).
			Get("/v1beta/batches/failed-b").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/failed-b",
				"metadata": map[string]any{
					"state": "JOB_STATE_FAILED",
				},
				"error": map[string]any{
					"code":    500,
					"message": "batch failed",
				},
			})
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/" + p.Object).
			Reply(http.StatusForbidden).
			BodyString("gcs read denied")
		return p, session
	}

	It("leaves recovery to the next Redis delivery when retries remain", func() {
		p, _ := prepareFailedDownload()
		task, err := NewActivityReviewTask(p, 2)
		Expect(err).NotTo(HaveOccurred())
		ctx := WithRetryCount(WithMaxRetry(context.Background(), 2), 1)
		Expect(w.HandleActivityReviewTask(ctx, task)).To(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())
		Expect(storageTransport.Verify()).To(Succeed())
		scheduled, err := inspector.ListScheduledTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(scheduled).To(BeEmpty())
	})

	It("cancels the remote job when the recovery guard discovers a stopped session", func() {
		p, session := prepareFailedDownload()
		analysis := testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			SessionID: session.SessionID,
			ProfileID: session.ProfileID,
			Status:    "COMPLETED",
		})
		onStorageRead = func() error {
			return conn.Model(&analysis).Update("automatic_processing_cancelled_at", time.Now().UTC()).Error
		}
		transport.New(base).Post("/v1beta/batches/running-a:cancel").Reply(http.StatusOK).JSON(map[string]any{})
		task, err := NewActivityReviewTask(p, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.HandleActivityReviewTask(WithMaxRetry(context.Background(), 0), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		Expect(storageTransport.Verify()).To(Succeed())
		scheduled, err := inspector.ListScheduledTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(scheduled).To(BeEmpty())
	})

	It("dispatches the reserved poll for a running batch job when media download fails for a sibling sync retry", func() {
		p, session := prepareFailedDownload()
		task, err := NewActivityReviewTask(p, 0)
		Expect(err).NotTo(HaveOccurred())

		err = w.HandleActivityReviewTask(WithMaxRetry(context.Background(), 0), task)
		Expect(err).To(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())
		Expect(storageTransport.Verify()).To(Succeed())

		scheduled, err := inspector.ListScheduledTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(scheduled).To(HaveLen(1))

		var updated db.Session
		Expect(conn.First(&updated, session.ID).Error).To(Succeed())

		var after activityReviewWindowLedger
		Expect(json.Unmarshal(updated.ActivityReviewAttempts, &after)).To(Succeed())
		Expect(after.BatchPollSeq).To(Equal(1))
		Expect(after.PollEnqueueStatus).To(Equal(activity.ReviewEnqueueDispatched))
		Expect(after.NextPollAt).To(HaveValue(BeTemporally("~", scheduled[0].NextProcessAt, time.Second)))
		Expect(after.BatchJobs).To(HaveLen(1))
		Expect(after.BatchJobs[0].JobName).To(Equal("batches/running-a"))
		Expect(after.Windows[1].LeaseToken).To(BeEmpty())

		var summary activity.Summary
		Expect(json.Unmarshal(updated.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("running"))
	})

	It("does not treat a reserved poll as active when the session run has been superseded by a newer RunSeq", func() {
		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		session := testhelpers.CreateSession(conn, &db.Session{
			SessionID:   "WOD-20261201-01JACTRUNSEQSUPERSEDED00",
			ProfileID:   profile.ID,
			WorkoutType: WorkoutTypeWOD,
		})

		ledger := activityReviewWindowLedger{
			Planned:           true,
			SourceVersion:     "src-v1",
			MediaGeneration:   1,
			ReviewVersion:     activity.Version,
			RunSeq:            2,
			BatchPollSeq:      1,
			PollEnqueueStatus: activity.ReviewEnqueueReserved,
		}
		Expect(conn.Model(&session).Update("activity_review_attempts", recordingJSON(ledger)).Error).To(Succeed())

		superseded := activityReviewPayload{
			ProfileID:     profile.ID,
			SessionID:     session.SessionID,
			SourceVersion: "src-v1",
			Generation:    1,
			RunSeq:        1,
		}
		current := superseded
		current.RunSeq = 2

		Expect(w.hasActiveReservedActivityReviewPoll(context.Background(), superseded, 1)).To(BeFalse())
		Expect(w.hasActiveReservedActivityReviewPoll(context.Background(), current, 1)).To(BeTrue())
	})
})
