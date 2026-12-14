package activity_test

import (
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
)

func marshalLedger(l activity.ReviewWindowLedger) db.NullableJSONDocument {
	raw, err := json.Marshal(l)
	Expect(err).NotTo(HaveOccurred())
	return db.NullableJSONDocument(raw)
}

var _ = Describe("EvaluateResume", func() {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	baseSummary := func(state string) *activity.Summary {
		return &activity.Summary{
			Available:       true,
			SourceVersion:   "src-v1",
			MediaGeneration: "42",
			ReviewVersion:   activity.Version,
			ReviewState:     state,
		}
	}

	baseLedger := func() activity.ReviewWindowLedger {
		queuedAt := now.Add(-10 * time.Second)
		return activity.ReviewWindowLedger{
			SourceVersion:   "src-v1",
			MediaGeneration: 42,
			ReviewVersion:   activity.Version,
			RunSeq:          1,
			EnqueueStatus:   activity.ReviewEnqueueDispatched,
			QueuedAt:        &queuedAt,
			Windows: []activity.ReviewWindowSlot{
				{Key: "w1", State: "pending", ReservedAttempts: 0},
			},
		}
	}

	It("disallows resume when unavailable, completed, disabled, or archived", func() {
		Expect(activity.EvaluateResume(nil, nil, false, now)).To(BeFalse())

		unavail := baseSummary("queued")
		unavail.Available = false
		can, reason := activity.EvaluateResume(unavail, nil, false, now)
		Expect(can).To(BeFalse())
		Expect(reason).To(BeEmpty())

		for _, state := range []string{"completed", "disabled", "unavailable"} {
			can, reason = activity.EvaluateResume(baseSummary(state), nil, false, now)
			Expect(can).To(BeFalse())
			Expect(reason).To(BeEmpty())
		}

		can, reason = activity.EvaluateResume(baseSummary("failed"), nil, true, now)
		Expect(can).To(BeFalse())
		Expect(reason).To(BeEmpty())
	})

	It("disallows provisional before merge media generation and allows provisional with media generation", func() {
		provNoGen := &activity.Summary{
			Available:     true,
			SourceVersion: "src-v1",
			ReviewVersion: activity.Version,
			ReviewState:   "provisional",
		}
		can, _ := activity.EvaluateResume(provNoGen, nil, false, now)
		Expect(can).To(BeFalse())

		can, reason := activity.EvaluateResume(baseSummary("provisional"), nil, false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonEnqueueFailed))
	})

	It("distinguishes enqueue failure from execution failure and suppresses resume when all windows are exhausted or completed", func() {
		failedEnqueue := baseLedger()
		failedEnqueue.EnqueueStatus = activity.ReviewEnqueueFailed
		failedEnqueue.StartedAt = nil

		// Both review_state=failed and queued+enqueue_status=failed report enqueue_failed when StartedAt is nil.
		can, reason := activity.EvaluateResume(baseSummary("failed"), marshalLedger(failedEnqueue), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonEnqueueFailed))

		can, reason = activity.EvaluateResume(baseSummary("queued"), marshalLedger(failedEnqueue), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonEnqueueFailed))

		// Execution failed after worker started.
		started := now.Add(-30 * time.Second)
		failedExec := baseLedger()
		failedExec.StartedAt = &started
		can, reason = activity.EvaluateResume(baseSummary("failed"), marshalLedger(failedExec), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonExecutionFailed))

		// Exhausted / completed windows never reset budget or allow resume.
		exhausted := baseLedger()
		exhausted.Planned = true
		exhausted.Windows = []activity.ReviewWindowSlot{
			{Key: "w1", State: "completed"},
			{Key: "w2", State: "pending", ReservedAttempts: activity.ReviewMaxWindowAttempts},
		}
		can, reason = activity.EvaluateResume(baseSummary("partial"), marshalLedger(exhausted), false, now)
		Expect(can).To(BeFalse())
		Expect(reason).To(BeEmpty())

		// Planned run with zero pending windows (all auto-skipped/completed) is not resumable,
		// whereas an un-planned reservation ledger with failed enqueue IS resumable.
		plannedEmpty := baseLedger()
		plannedEmpty.Planned = true
		plannedEmpty.Windows = nil
		can, _ = activity.EvaluateResume(baseSummary("partial"), marshalLedger(plannedEmpty), false, now)
		Expect(can).To(BeFalse())
	})

	lastAttemptExpiry := now.Add(time.Minute)
	DescribeTable("can resume an interrupted finalization after its lease or stale threshold", func(slot activity.ReviewWindowSlot) {
		ledger := baseLedger()
		ledger.Planned = true
		ledger.Windows = []activity.ReviewWindowSlot{slot}
		start := now
		ledger.StartedAt = &start
		can, _ := activity.EvaluateResume(baseSummary("running"), marshalLedger(ledger), false, now)
		Expect(can).To(BeFalse())

		stale := start.Add(activity.ReviewRunningStaleAfter)
		can, reason := activity.EvaluateResume(baseSummary("running"), marshalLedger(ledger), false, stale)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonExecutionStalled))

		// A crash between reserving this finalization and dispatching it leaves a queued run.
		ledger.QueuedAt = &stale
		ledger.StartedAt = nil
		can, _ = activity.EvaluateResume(baseSummary("queued"), marshalLedger(ledger), false, stale)
		Expect(can).To(BeFalse())
		can, reason = activity.EvaluateResume(baseSummary("queued"), marshalLedger(ledger), false, stale.Add(activity.ReviewQueuedStaleAfter))
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonQueueTimeout))
	},
		Entry("all results saved", activity.ReviewWindowSlot{State: "completed"}),
		Entry("last window failed", activity.ReviewWindowSlot{State: "failed"}),
		Entry("last attempt reserved", activity.ReviewWindowSlot{State: "pending", ReservedAttempts: activity.ReviewMaxWindowAttempts, LeaseToken: "owner", LeaseExpiresAt: &lastAttemptExpiry}),
	)

	It("honors uncertain poll deadlines and active leases on previously failed summaries", func() {
		ledger := baseLedger()
		ledger.PollEnqueueStatus = activity.ReviewEnqueueUncertain
		nextPoll := now
		ledger.NextPollAt = &nextPoll
		ledger.BatchJobs = []activity.ReviewBatchJob{{JobName: "batches/1"}}
		summary := baseSummary("failed")
		afterGrace := nextPoll.Add(activity.ReviewPollGraceAfter)
		can, _ := activity.EvaluateResume(summary, marshalLedger(ledger), false, afterGrace.Add(-time.Second))
		Expect(can).To(BeFalse())
		can, reason := activity.EvaluateResume(summary, marshalLedger(ledger), false, afterGrace)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonPollStalled))

		expiry := afterGrace.Add(time.Minute)
		ledger.Windows[0].LeaseToken = "consumer"
		ledger.Windows[0].LeaseExpiresAt = &expiry
		can, _ = activity.EvaluateResume(summary, marshalLedger(ledger), false, afterGrace)
		Expect(can).To(BeFalse())
	})

	It("handles queued fresh, uncertain grace, legacy no-ledger, and queue timeout thresholds", func() {
		freshQueued := baseLedger()
		freshTime := now.Add(-119 * time.Second)
		freshQueued.QueuedAt = &freshTime
		can, reason := activity.EvaluateResume(baseSummary("queued"), marshalLedger(freshQueued), false, now)
		Expect(can).To(BeFalse())
		Expect(reason).To(BeEmpty())

		uncertainFresh := freshQueued
		uncertainFresh.EnqueueStatus = activity.ReviewEnqueueUncertain
		can, _ = activity.EvaluateResume(baseSummary("queued"), marshalLedger(uncertainFresh), false, now)
		Expect(can).To(BeFalse())

		staleQueued := baseLedger()
		staleTime := now.Add(-activity.ReviewQueuedStaleAfter)
		staleQueued.QueuedAt = &staleTime
		can, reason = activity.EvaluateResume(baseSummary("queued"), marshalLedger(staleQueued), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonQueueTimeout))

		// Legacy queued session without ledger can be resumed.
		can, reason = activity.EvaluateResume(baseSummary("queued"), nil, false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonQueueTimeout))

		legacy := baseLedger()
		legacy.QueuedAt = nil
		can, reason = activity.EvaluateResume(baseSummary("queued"), marshalLedger(legacy), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonQueueTimeout))
	})

	It("uses the queue time while an older legacy worker has not written a start or lease", func() {
		ledger := baseLedger()
		ledger.QueuedAt = &now
		ledger.Windows = nil
		summary := baseSummary("running")
		can, reason := activity.EvaluateResume(summary, marshalLedger(ledger), false, now.Add(time.Second))
		Expect(can).To(BeFalse())
		Expect(reason).To(BeEmpty())

		can, reason = activity.EvaluateResume(summary, marshalLedger(ledger), false, now.Add(activity.ReviewTaskTimeout))
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonExecutionStalled))
	})

	It("waits for a running legacy task's deadline and still recovers unmarked historical runs", func() {
		ledger := baseLedger()
		start := now.Add(-5 * time.Minute)
		deadline := start.Add(activity.ReviewTaskTimeout)
		ledger.StartedAt = &start
		ledger.LegacyLeaseExpiresAt = &deadline
		// Rollback can inherit a prior window plan with a stale poll.
		ledger.BatchJobs = []activity.ReviewBatchJob{{JobName: "batches/old"}}
		can, _ := activity.EvaluateResume(baseSummary("running"), marshalLedger(ledger), false, deadline.Add(-time.Second))
		Expect(can).To(BeFalse())
		can, _ = activity.EvaluateResume(baseSummary("running"), marshalLedger(ledger), false, deadline)
		Expect(can).To(BeTrue())

		ledger.BatchJobs = nil
		shortDeadline := start.Add(time.Minute)
		ledger.LegacyLeaseExpiresAt = &shortDeadline
		can, reason := activity.EvaluateResume(baseSummary("running"), marshalLedger(ledger), false, shortDeadline)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonExecutionStalled))

		historical := baseLedger()
		historical.Windows = nil
		historical.QueuedAt = nil
		can, reason = activity.EvaluateResume(baseSummary("running"), marshalLedger(historical), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonExecutionStalled))
	})

	It("evaluates running sessions across poll enqueue failure, active lease, poll grace, backoff, and stall", func() {
		startedFresh := now.Add(-30 * time.Second)

		// Poll enqueue rejected -> immediate resume.
		pollFailed := baseLedger()
		pollFailed.PollEnqueueStatus = activity.ReviewEnqueueFailed
		can, reason := activity.EvaluateResume(baseSummary("running"), marshalLedger(pollFailed), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonPollEnqueueFailed))

		// Active lease blocks resume even when StartedAt is old.
		activeLease := baseLedger()
		startedOld := now.Add(-10 * time.Minute)
		leaseFuture := now.Add(30 * time.Second)
		activeLease.StartedAt = &startedOld
		activeLease.Windows = []activity.ReviewWindowSlot{
			{Key: "w1", State: "pending", LeaseToken: "tok", LeaseExpiresAt: &leaseFuture},
		}
		can, _ = activity.EvaluateResume(baseSummary("running"), marshalLedger(activeLease), false, now)
		Expect(can).To(BeFalse())

		// Scheduled batch poll within grace blocks resume; beyond grace enables poll_stalled.
		nextPollSoon := now.Add(-activity.ReviewPollGraceAfter + time.Second)
		pollGrace := baseLedger()
		pollGrace.StartedAt = &startedFresh
		pollGrace.NextPollAt = &nextPollSoon
		pollGrace.BatchJobs = []activity.ReviewBatchJob{{JobName: "batches/1"}}
		can, _ = activity.EvaluateResume(baseSummary("running"), marshalLedger(pollGrace), false, now)
		Expect(can).To(BeFalse())

		nextPollPast := now.Add(-activity.ReviewPollGraceAfter)
		pollStalled := pollGrace
		pollStalled.NextPollAt = &nextPollPast
		can, reason = activity.EvaluateResume(baseSummary("running"), marshalLedger(pollStalled), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonPollStalled))

		// Future window backoff within running stale window blocks resume.
		backoffFuture := now.Add(10 * time.Second)
		backoffLedger := baseLedger()
		backoffLedger.StartedAt = &startedFresh
		backoffLedger.Windows = []activity.ReviewWindowSlot{
			{Key: "w1", State: "pending", NextAttemptAt: &backoffFuture},
		}
		can, _ = activity.EvaluateResume(baseSummary("running"), marshalLedger(backoffLedger), false, now)
		Expect(can).To(BeFalse())

		// Expired lease or stale StartedAt without active backoff triggers execution_stalled.
		expiredLease := now.Add(-time.Second)
		stalledLease := baseLedger()
		stalledLease.StartedAt = &startedFresh
		stalledLease.Windows = []activity.ReviewWindowSlot{
			{Key: "w1", State: "pending", LeaseToken: "tok", LeaseExpiresAt: &expiredLease},
		}
		can, reason = activity.EvaluateResume(baseSummary("running"), marshalLedger(stalledLease), false, now)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonExecutionStalled))

		summary := baseSummary("partial")
		activity.AttachResumeStatus(summary, marshalLedger(baseLedger()), false, now)
		Expect(summary.CanResume).To(BeTrue())
		Expect(summary.ResumeReason).To(Equal(activity.ResumeReasonIncompleteWindows))
	})
})
