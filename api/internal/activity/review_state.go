package activity

import (
	"encoding/json"
	"strconv"
	"time"

	"github.com/wod-strategist/api/internal/db"
)

const (
	ReviewMaxWindowAttempts = 3
	ReviewTaskTimeout       = 20 * time.Minute
	ReviewQueuedStaleAfter  = 2 * time.Minute
	ReviewPollGraceAfter    = 90 * time.Second
	ReviewRunningStaleAfter = 4 * time.Minute

	ReviewEnqueueReserved   = "reserved"
	ReviewEnqueueDispatched = "dispatched"
	ReviewEnqueueUncertain  = "uncertain"
	ReviewEnqueueFailed     = "failed"

	ResumeReasonEnqueueFailed     = "enqueue_failed"
	ResumeReasonExecutionFailed   = "execution_failed"
	ResumeReasonPollEnqueueFailed = "poll_enqueue_failed"
	ResumeReasonQueueTimeout      = "queue_timeout"
	ResumeReasonPollStalled       = "poll_stalled"
	ResumeReasonExecutionStalled  = "execution_stalled"
	ResumeReasonIncompleteWindows = "incomplete_windows"
)

type ReviewBatchJob struct {
	JobName      string     `json:"job_name"`
	Model        string     `json:"model"`
	WindowKeys   []string   `json:"window_keys"`
	AttemptNums  []int      `json:"attempt_nums"`
	SubmittedAt  time.Time  `json:"submitted_at"`
	PollCount    int        `json:"poll_count"`
	LastPolledAt *time.Time `json:"last_polled_at,omitempty"`
}

type ReviewWindowSlot struct {
	Key              string          `json:"key"`
	ChunkIDs         []uint          `json:"chunk_ids"`
	Indices          []int           `json:"indices"`
	WinStart         float64         `json:"win_start"`
	WinEnd           float64         `json:"win_end"`
	CoreStart        float64         `json:"core_start"`
	CoreEnd          float64         `json:"core_end"`
	Valid            bool            `json:"valid"`
	State            string          `json:"state"` // pending, completed, failed
	ReservedAttempts int             `json:"reserved_attempts"`
	NextAttemptAt    *time.Time      `json:"next_attempt_at,omitempty"`
	LeaseToken       string          `json:"lease_token,omitempty"`
	LeaseExpiresAt   *time.Time      `json:"lease_expires_at,omitempty"`
	BatchJobName     string          `json:"batch_job_name,omitempty"`
	SyncOnly         bool            `json:"sync_only,omitempty"`
	LastStage        string          `json:"last_stage,omitempty"`
	LastError        string          `json:"last_error,omitempty"`
	ChunkReviews     []ReviewedChunk `json:"chunk_reviews,omitempty"`
}

type ReviewWindowLedger struct {
	SourceVersion     string             `json:"source_version"`
	MediaGeneration   int64              `json:"media_generation"`
	ReviewVersion     int                `json:"review_version"`
	Planned           bool               `json:"planned,omitempty"`
	Object            string             `json:"object,omitempty"`
	RunSeq            int                `json:"run_seq,omitempty"`
	EnqueueStatus     string             `json:"enqueue_status,omitempty"`
	QueuedAt          *time.Time         `json:"queued_at,omitempty"`
	StartedAt         *time.Time         `json:"started_at,omitempty"`
	NextPollAt        *time.Time         `json:"next_poll_at,omitempty"`
	PollEnqueueStatus string             `json:"poll_enqueue_status,omitempty"`
	LastEnqueueError  string             `json:"last_enqueue_error,omitempty"`
	AutoReviews       []ReviewedChunk    `json:"auto_reviews,omitempty"`
	Windows           []ReviewWindowSlot `json:"windows"`
	BatchJobs         []ReviewBatchJob   `json:"batch_jobs,omitempty"`
	PendingCancelJobs []string           `json:"pending_cancel_jobs,omitempty"`
	BatchPollSeq      int                `json:"batch_poll_seq,omitempty"`

	// The legacy worker has one task deadline and no per-window leases.
	LegacyLeaseExpiresAt *time.Time `json:"legacy_lease_expires_at,omitempty"`
}

// ParseReviewLedger decodes sessions.activity_review_attempts JSONB.
func ParseReviewLedger(raw db.NullableJSONDocument) (ReviewWindowLedger, bool) {
	if len(raw) == 0 {
		return ReviewWindowLedger{}, false
	}
	var ledger ReviewWindowLedger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		return ReviewWindowLedger{}, false
	}
	return ledger, true
}

func hasResumableWork(ledger ReviewWindowLedger, hasMatching bool) bool {
	if !hasMatching || (!ledger.Planned && len(ledger.Windows) == 0 && len(ledger.AutoReviews) == 0) {
		return true
	}
	if len(ledger.BatchJobs) > 0 {
		return true
	}
	for _, win := range ledger.Windows {
		if win.State == "pending" && (win.ReservedAttempts < ReviewMaxWindowAttempts || win.BatchJobName != "") {
			return true
		}
	}
	return false
}

// EvaluateResume reports whether a session's activity review can be manually
// resumed from its summary and persisted attempt ledger at now.
func EvaluateResume(summary *Summary, rawAttempts db.NullableJSONDocument, isArchived bool, now time.Time) (bool, string) {
	if summary == nil || !summary.Available || isArchived {
		return false, ""
	}
	switch summary.ReviewState {
	case "completed", "disabled", "unavailable":
		return false, ""
	}

	parsed, parsedOK := ParseReviewLedger(rawAttempts)
	matchingLedger := parsedOK &&
		parsed.SourceVersion == summary.SourceVersion &&
		parsed.ReviewVersion == Version &&
		(summary.MediaGeneration == "" || strconv.FormatInt(parsed.MediaGeneration, 10) == summary.MediaGeneration)

	if summary.ReviewState == "provisional" && summary.MediaGeneration == "" && (!matchingLedger || parsed.MediaGeneration <= 0) {
		return false, ""
	}

	// A queued or interrupted run still needs to publish its final summary even
	// when every window is complete or has exhausted its attempt budget.
	if (summary.ReviewState == "partial" || summary.ReviewState == "provisional") && !hasResumableWork(parsed, matchingLedger) {
		return false, ""
	}

	state := summary.ReviewState
	if state == "failed" && matchingLedger && parsed.PollEnqueueStatus == ReviewEnqueueUncertain && parsed.NextPollAt != nil {
		// Older workers marked an uncertain poll dispatch as an execution failure.
		// It may still arrive, so use the running run's lease and poll deadline.
		state = "running"
	}
	if state == "failed" || (matchingLedger && parsed.EnqueueStatus == ReviewEnqueueFailed) {
		if matchingLedger && parsed.EnqueueStatus == ReviewEnqueueFailed && parsed.StartedAt == nil {
			return true, ResumeReasonEnqueueFailed
		}
		return true, ResumeReasonExecutionFailed
	}

	if summary.ReviewState == "queued" {
		if !matchingLedger || parsed.QueuedAt == nil || !now.Before(parsed.QueuedAt.Add(ReviewQueuedStaleAfter)) {
			return true, ResumeReasonQueueTimeout
		}
		return false, ""
	}

	if state == "running" {
		if matchingLedger && parsed.LegacyLeaseExpiresAt != nil && now.Before(*parsed.LegacyLeaseExpiresAt) {
			return false, ""
		}
		if matchingLedger && parsed.PollEnqueueStatus == ReviewEnqueueFailed {
			return true, ResumeReasonPollEnqueueFailed
		}
		if matchingLedger {
			// An explicit task deadline can be shorter than the general stall timeout.
			hasExpiredLease := parsed.LegacyLeaseExpiresAt != nil
			hasFutureBackoff := false
			for _, win := range parsed.Windows {
				if win.State != "pending" {
					continue
				}
				if win.LeaseToken != "" && win.LeaseExpiresAt != nil {
					if win.LeaseExpiresAt.After(now) {
						return false, ""
					}
					hasExpiredLease = true
				}
				if win.NextAttemptAt != nil && win.NextAttemptAt.After(now) {
					hasFutureBackoff = true
				}
			}
			if parsed.NextPollAt != nil && now.Before(parsed.NextPollAt.Add(ReviewPollGraceAfter)) {
				return false, ""
			}
			if len(parsed.BatchJobs) > 0 {
				return true, ResumeReasonPollStalled
			}
			// During rollout an older legacy worker can publish "running"
			// with only the initial reservation as evidence of when it began.
			if parsed.StartedAt == nil && parsed.LegacyLeaseExpiresAt == nil && parsed.QueuedAt != nil &&
				!parsed.Planned && len(parsed.Windows) == 0 && parsed.NextPollAt == nil && parsed.PollEnqueueStatus == "" &&
				now.Before(parsed.QueuedAt.Add(ReviewTaskTimeout)) {
				return false, ""
			}
			if hasFutureBackoff && parsed.StartedAt != nil && now.Before(parsed.StartedAt.Add(ReviewRunningStaleAfter)) {
				return false, ""
			}
			if parsed.StartedAt == nil || !now.Before(parsed.StartedAt.Add(ReviewRunningStaleAfter)) || hasExpiredLease {
				return true, ResumeReasonExecutionStalled
			}
			return false, ""
		}
		return true, ResumeReasonExecutionStalled
	}

	if summary.ReviewState == "partial" {
		return true, ResumeReasonIncompleteWindows
	}
	if summary.ReviewState == "provisional" {
		return true, ResumeReasonEnqueueFailed
	}
	return false, ""
}

// AttachResumeStatus populates transient CanResume and ResumeReason fields on summary.
func AttachResumeStatus(summary *Summary, rawAttempts db.NullableJSONDocument, isArchived bool, now time.Time) {
	if summary == nil {
		return
	}
	summary.CanResume, summary.ResumeReason = EvaluateResume(summary, rawAttempts, isArchived, now)
}
