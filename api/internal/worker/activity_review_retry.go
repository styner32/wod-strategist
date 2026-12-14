package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"go.uber.org/zap"
	"google.golang.org/genai"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	activityReviewMaxWindowAttempts      = activity.ReviewMaxWindowAttempts
	activityReviewMaxParseAttempts       = 2
	activityReviewParseRetryDelay        = 1 * time.Second
	activityReviewRawSnippetMaxRunes     = 200
	activityReviewAICallTimeout          = 180 * time.Second
	activityReviewLeaseDuration          = 210 * time.Second
	activityReviewMaxRetryAfter          = 5 * time.Minute
	activityReviewBatchMaxRawBytes       = 12 * 1024 * 1024
	activityReviewBatchMaxSingleRawBytes = 14 * 1024 * 1024
	activityReviewBatchMaxItems          = 10
	activityReviewBatchPollTimeout       = 30 * time.Second
	activityReviewBatchPollLeaseDuration = 60 * time.Second
)

var (
	errActivitySourceSuperseded = errors.New("activity review source or media superseded")
	errActivityWindowLeaseLost  = errors.New("activity review window lease lost or already completed")
	errActivityWindowExhausted  = errors.New("activity review window attempt budget exhausted")
)

type (
	activityReviewBatchJob     = activity.ReviewBatchJob
	activityReviewWindowLedger = activity.ReviewWindowLedger
	activityReviewWindowSlot   = activity.ReviewWindowSlot
)

func appendUniqueStrings(dst []string, items ...string) []string {
	seen := make(map[string]bool, len(dst)+len(items))
	out := make([]string, 0, len(dst)+len(items))
	for _, s := range dst {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	for _, s := range items {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	return out
}

func batchJobNames(jobs []activityReviewBatchJob) []string {
	if len(jobs) == 0 {
		return nil
	}
	names := make([]string, 0, len(jobs))
	for _, j := range jobs {
		if trimmed := strings.TrimSpace(j.JobName); trimmed != "" {
			names = append(names, trimmed)
		}
	}
	return names
}

func newActivityReviewLeaseToken() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("lease-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func formatActivityReviewWindowKey(p activityReviewPayload, b activityReviewBatch, rows []db.ChunkAnalysisResult) string {
	if !b.Valid {
		var chunkID uint
		if len(b.Indices) > 0 && b.Indices[0] >= 0 && b.Indices[0] < len(rows) {
			chunkID = rows[b.Indices[0]].ID
		}
		return fmt.Sprintf("%s:%d:%d:invalid:%d", p.SourceVersion, p.Generation, activity.Version, chunkID)
	}
	return fmt.Sprintf(
		"%s:%d:%d:%.6f:%.6f:%.6f:%.6f",
		p.SourceVersion, p.Generation, activity.Version,
		b.WinStart, b.WinEnd, b.CoreStart, b.CoreEnd,
	)
}

func failedActivityWindowReviews(chunkIDs []uint) []activity.ReviewedChunk {
	out := make([]activity.ReviewedChunk, 0, len(chunkIDs))
	for _, id := range chunkIDs {
		out = append(out, activity.ReviewedChunk{
			ChunkID: id,
			State:   "failed",
		})
	}
	return out
}

func mergeActivityLedgerIntoSummary(
	rows []db.ChunkAnalysisResult,
	current *activity.Summary,
	p activityReviewPayload,
	ledger *activityReviewWindowLedger,
	reviewState string,
) activity.Summary {
	var base activity.Summary
	if current != nil && current.SourceVersion == p.SourceVersion && current.MediaGeneration == strconv.FormatInt(p.Generation, 10) {
		base = *current
	}
	byChunk := make(map[uint]activity.ReviewedChunk, len(base.Reviews)+len(ledger.AutoReviews))
	for _, r := range base.Reviews {
		if r.State == "completed" || r.State == "failed" {
			byChunk[r.ChunkID] = r
		}
	}
	for _, r := range ledger.AutoReviews {
		byChunk[r.ChunkID] = r
	}
	for _, win := range ledger.Windows {
		switch win.State {
		case "completed":
			for _, r := range win.ChunkReviews {
				byChunk[r.ChunkID] = r
			}
		case "failed":
			if len(win.ChunkReviews) > 0 {
				for _, r := range win.ChunkReviews {
					byChunk[r.ChunkID] = r
				}
			} else {
				for _, r := range failedActivityWindowReviews(win.ChunkIDs) {
					byChunk[r.ChunkID] = r
				}
			}
		}
	}
	reviews := make([]activity.ReviewedChunk, 0, len(byChunk))
	for _, row := range rows {
		if r, ok := byChunk[row.ID]; ok {
			reviews = append(reviews, r)
		}
	}
	base.SourceVersion = p.SourceVersion
	base.ReviewVersion = activity.Version
	base.MediaGeneration = strconv.FormatInt(p.Generation, 10)
	base.ReviewState = reviewState
	base.Reviews = reviews
	return activity.Build(rows, &base)
}

func (w *Worker) sleepActivityReview(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if w != nil && w.activityReviewSleep != nil {
		return w.activityReviewSleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func activityReviewRetryDelay(attempt int, err error) time.Duration {
	if retryAfter, ok := gemini.RetryAfterDuration(err); ok && retryAfter > 0 {
		if retryAfter > activityReviewMaxRetryAfter {
			return activityReviewMaxRetryAfter
		}
		return retryAfter
	}
	switch attempt {
	case 1:
		return 5 * time.Second
	default:
		return 15 * time.Second
	}
}

func activityReviewResponseSchema() *genai.Schema {
	return video_analysis.BuildMovementObservationsSchema(video_analysis.ActivityReviewMaxTimestampSecs)
}

func withActivityReviewStructuredOutput(ctx context.Context) context.Context {
	return gemini.WithMaxOutputTokens(
		gemini.WithResponseSchema(ctx, activityReviewResponseSchema()),
		video_analysis.ActivityReviewMaxOutputTokens,
	)
}

func isRetryableActivityReviewParseAttempt(parentCtx context.Context, attemptNum int) bool {
	if parentCtx != nil && parentCtx.Err() != nil {
		return false
	}
	return attemptNum < activityReviewMaxParseAttempts && attemptNum < activityReviewMaxWindowAttempts
}

func truncateActivityReviewRawSnippet(raw string, maxRunes int) string {
	trimmed := strings.TrimSpace(raw)
	if maxRunes <= 0 || trimmed == "" {
		return trimmed
	}
	count := 0
	for i := range trimmed {
		if count == maxRunes {
			return trimmed[:i] + "..."
		}
		count++
	}
	return trimmed
}

func isRetryableActivityReviewAIError(parentCtx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if parentCtx != nil && parentCtx.Err() != nil {
		return false
	}
	if errors.Is(err, db.ErrSessionWorkCancelled) || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var batchErr *gemini.BatchItemError
	if errors.As(err, &batchErr) && batchErr.Code == 10 {
		return true
	}
	if code, ok := gemini.HTTPStatusCode(err); ok {
		if code == 429 || (code >= 500 && code <= 599 && code != 501) {
			return true
		}
		if (code >= 400 && code < 500) || code == 501 {
			return false
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection reset",
		"broken pipe",
		"tls handshake timeout",
		"unexpected eof",
		"temporary failure",
		"server closed idle connection",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func (w *Worker) handleActivityReviewTaskWindowRetry(ctx context.Context, t *asynq.Task) (taskErr error) {
	var p activityReviewPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil || p.ProfileID == 0 || p.Generation <= 0 || p.Object != fmt.Sprintf("videos/%d/%s/merged.mp4", p.ProfileID, p.SessionID) {
		return fmt.Errorf("invalid activity review payload: %w", asynq.SkipRetry)
	}

	timeline := w.loadSessionSensorTimeline(ctx, p.ProfileID, p.SessionID)
	workerToken := newActivityReviewLeaseToken()

	var (
		session                  db.Session
		rows                     []db.ChunkAnalysisResult
		ledger                   activityReviewWindowLedger
		claimedIndices           []int
		claimedBatchJobs         []activityReviewBatchJob
		pendingCancelJobsToDrain []string
		doneEarly                bool
		poll                     activityReviewPoll
	)

	err := w.withSessionPublication(ctx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
			First(&session).Error; err != nil {
			return err
		}
		var txRows []db.ChunkAnalysisResult
		if err := tx.Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).Find(&txRows).Error; err != nil {
			return err
		}
		rows = activity.CanonicalChunks(txRows)
		var existingLedger activityReviewWindowLedger
		hasParsedLedger := len(session.ActivityReviewAttempts) > 0 &&
			json.Unmarshal(session.ActivityReviewAttempts, &existingLedger) == nil
		hasMatchingLedger := hasParsedLedger &&
			existingLedger.SourceVersion == p.SourceVersion &&
			existingLedger.MediaGeneration == p.Generation &&
			existingLedger.ReviewVersion == activity.Version

		// A pre-migration delivery has run_seq=0 and is current only
		// until a newer run reserves the same source and media.
		if hasMatchingLedger && existingLedger.RunSeq > p.RunSeq {
			doneEarly = true
			return nil
		}
		clearSupersededBatchJobs := func() error {
			if !hasMatchingLedger {
				return nil
			}
			hadActiveJobs := len(existingLedger.BatchJobs) > 0
			if hadActiveJobs {
				existingLedger.PendingCancelJobs = appendUniqueStrings(existingLedger.PendingCancelJobs, batchJobNames(existingLedger.BatchJobs)...)
				existingLedger.BatchJobs = nil
			}
			pendingCancelJobsToDrain = appendUniqueStrings(pendingCancelJobsToDrain, existingLedger.PendingCancelJobs...)
			if !hadActiveJobs {
				return nil
			}
			rawLedger, lErr := json.Marshal(existingLedger)
			if lErr != nil {
				return lErr
			}
			return tx.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
		}

		if activity.SourceVersion(rows) != p.SourceVersion {
			doneEarly = true
			return clearSupersededBatchJobs()
		}

		var stored activity.Summary
		_ = json.Unmarshal(session.ActivitySummary, &stored)
		currentGeneration, _ := strconv.ParseInt(stored.MediaGeneration, 10, 64)
		if (stored.SourceVersion == p.SourceVersion && currentGeneration > p.Generation) ||
			(hasParsedLedger && existingLedger.SourceVersion == p.SourceVersion && existingLedger.MediaGeneration > p.Generation) {
			doneEarly = true
			return clearSupersededBatchJobs()
		}
		if currentGeneration != p.Generation {
			stored = activity.Summary{}
		}

		initialSummary := activity.Build(rows, &stored)
		if initialSummary.ReviewState == "completed" {
			doneEarly = true
			return clearSupersededBatchJobs()
		}
		if !w.ActivityCountingEnabled {
			initialSummary.MediaGeneration = strconv.FormatInt(p.Generation, 10)
			initialSummary.ReviewState = "disabled"
			disabledSummary := activity.Build(rows, &initialSummary)
			rawSummary, mErr := json.Marshal(disabledSummary)
			if mErr != nil {
				return mErr
			}
			updates := map[string]any{
				"activity_summary":               db.JSONDocument(rawSummary),
				"activity_summary_cache_version": activity.SummaryCacheVersion,
			}
			if hasParsedLedger {
				hadActiveJobs := len(existingLedger.BatchJobs) > 0
				if hadActiveJobs {
					existingLedger.PendingCancelJobs = appendUniqueStrings(existingLedger.PendingCancelJobs, batchJobNames(existingLedger.BatchJobs)...)
					existingLedger.BatchJobs = nil
					if rawLedger, lErr := json.Marshal(existingLedger); lErr == nil {
						updates["activity_review_attempts"] = db.NullableJSONDocument(rawLedger)
					}
				}
				pendingCancelJobsToDrain = appendUniqueStrings(pendingCancelJobsToDrain, existingLedger.PendingCancelJobs...)
			}
			doneEarly = true
			return tx.Model(&session).Updates(updates).Error
		}

		ledgerLoaded := hasMatchingLedger && (existingLedger.Planned || len(existingLedger.Windows) > 0 || len(existingLedger.AutoReviews) > 0)

		if !ledgerLoaded && stored.SourceVersion == p.SourceVersion && currentGeneration == p.Generation && stored.ReviewState == "partial" && len(stored.Reviews) > 0 {
			allTerminal := true
			for _, r := range stored.Reviews {
				if r.State != "completed" && r.State != "failed" {
					allTerminal = false
					break
				}
			}
			if allTerminal {
				doneEarly = true
				if hasParsedLedger {
					hadActiveJobs := len(existingLedger.BatchJobs) > 0
					if hadActiveJobs {
						existingLedger.PendingCancelJobs = appendUniqueStrings(existingLedger.PendingCancelJobs, batchJobNames(existingLedger.BatchJobs)...)
						existingLedger.BatchJobs = nil
					}
					pendingCancelJobsToDrain = appendUniqueStrings(pendingCancelJobsToDrain, existingLedger.PendingCancelJobs...)
					if hadActiveJobs {
						if rawLedger, lErr := json.Marshal(existingLedger); lErr == nil {
							return tx.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
						}
					}
				}
				return nil
			}
		}

		if ledgerLoaded {
			ledger = existingLedger
			ledger.Planned = true
			completedFromSummary := make(map[uint]activity.ReviewedChunk, len(initialSummary.Reviews))
			for _, r := range initialSummary.Reviews {
				if r.State == "completed" {
					completedFromSummary[r.ChunkID] = r
				}
			}
			autoByChunk := make(map[uint]activity.ReviewedChunk, len(ledger.AutoReviews))
			for _, r := range ledger.AutoReviews {
				if saved, ok := completedFromSummary[r.ChunkID]; ok {
					autoByChunk[r.ChunkID] = saved
				} else if len(initialSummary.Reviews) == 0 {
					autoByChunk[r.ChunkID] = r
				}
			}
			completedIDs := make(map[uint]bool, len(rows))
			for cid := range autoByChunk {
				completedIDs[cid] = true
			}
			needsWindowRebuild := false
			maxInheritedAttempts := 0
			for i := range ledger.Windows {
				win := &ledger.Windows[i]
				if len(win.ChunkIDs) == 0 {
					continue
				}
				allCompletedInSummary := true
				someCompletedInSummary := false
				reconstructed := make([]activity.ReviewedChunk, 0, len(win.ChunkIDs))
				for _, cid := range win.ChunkIDs {
					if r, ok := completedFromSummary[cid]; ok {
						someCompletedInSummary = true
						reconstructed = append(reconstructed, r)
					} else {
						allCompletedInSummary = false
					}
				}
				if allCompletedInSummary {
					win.State = "completed"
					win.ChunkReviews = reconstructed
					win.LeaseToken = ""
					win.LeaseExpiresAt = nil
					for _, r := range reconstructed {
						autoByChunk[r.ChunkID] = r
						completedIDs[r.ChunkID] = true
					}
					continue
				}
				if win.State == "completed" || someCompletedInSummary {
					// Summary was externally modified (e.g. partial reset of one chunk);
					// preserve completed chunks in AutoReviews and rebuild pending window bounds
					// while carrying forward ReservedAttempts so the 3-attempt cap stays intact.
					needsWindowRebuild = true
					if win.ReservedAttempts > maxInheritedAttempts {
						maxInheritedAttempts = win.ReservedAttempts
					}
					for _, cid := range win.ChunkIDs {
						if r, ok := completedFromSummary[cid]; ok {
							autoByChunk[cid] = r
							completedIDs[cid] = true
						}
					}
				}
			}
			if needsWindowRebuild {
				rebuiltAuto := make([]activity.ReviewedChunk, 0, len(autoByChunk))
				for _, row := range rows {
					if r, ok := autoByChunk[row.ID]; ok {
						rebuiltAuto = append(rebuiltAuto, r)
					}
				}
				batches := buildActivityReviewBatches(rows, completedIDs)
				rebuiltWindows := make([]activityReviewWindowSlot, 0, len(batches))
				for _, b := range batches {
					chunkIDs := make([]uint, 0, len(b.Indices))
					for _, idx := range b.Indices {
						chunkIDs = append(chunkIDs, rows[idx].ID)
					}
					slot := activityReviewWindowSlot{
						Key:              formatActivityReviewWindowKey(p, b, rows),
						ChunkIDs:         chunkIDs,
						Indices:          append([]int(nil), b.Indices...),
						WinStart:         b.WinStart,
						WinEnd:           b.WinEnd,
						CoreStart:        b.CoreStart,
						CoreEnd:          b.CoreEnd,
						Valid:            b.Valid,
						State:            "pending",
						ReservedAttempts: maxInheritedAttempts,
					}
					if !b.Valid {
						slot.State = "failed"
						slot.LastStage = "invalid_clock"
						slot.ChunkReviews = failedActivityWindowReviews(chunkIDs)
					} else if slot.ReservedAttempts >= activityReviewMaxWindowAttempts {
						slot.State = "failed"
						slot.ChunkReviews = failedActivityWindowReviews(chunkIDs)
					}
					rebuiltWindows = append(rebuiltWindows, slot)
				}
				ledger.AutoReviews = rebuiltAuto
				ledger.Windows = rebuiltWindows
				if len(ledger.BatchJobs) > 0 {
					ledger.PendingCancelJobs = appendUniqueStrings(ledger.PendingCancelJobs, batchJobNames(ledger.BatchJobs)...)
					ledger.BatchJobs = nil
				}
			}
		} else {
			previous := make(map[uint]activity.ReviewedChunk, len(initialSummary.Reviews))
			for _, r := range initialSummary.Reviews {
				previous[r.ChunkID] = r
			}
			restSkipCandidates := make([]bool, len(rows))
			for i := range rows {
				restSkipCandidates[i] = shouldSkipActivityReviewRestChunk(rows, i, session.WorkoutType, timeline)
			}
			completedIDs := make(map[uint]bool, len(rows))
			autoReviews := make([]activity.ReviewedChunk, 0, len(rows))
			skippedRestChunks := 0
			skippedNotVisibleChunks := 0
			for i, row := range rows {
				if saved, ok := previous[row.ID]; ok && saved.State == "completed" {
					autoReviews = append(autoReviews, saved)
					completedIDs[row.ID] = true
					continue
				}
				if isNotVisibleRunInterior(rows, i) {
					acc := chunkAccStats(timeline, *row.StartSecs, *row.EndSecs)
					sensorActive := acc.hasValid && (acc.maxG >= activityReviewAccVetoMaxG || acc.meanG >= activityReviewAccVetoMeanG)
					autoReviews = append(autoReviews, activity.ReviewedChunk{
						ChunkID:      row.ID,
						State:        "completed",
						Observations: activity.ConfirmedNotVisible(*row.MediaStartSecs, *row.MediaEndSecs, sensorActive),
					})
					completedIDs[row.ID] = true
					skippedNotVisibleChunks++
					continue
				}
				skipRest := restSkipCandidates[i]
				if !IsRecoveryWorkoutType(session.WorkoutType) && i > 0 &&
					activity.Adjacent(rows[i-1], row) && !restSkipCandidates[i-1] {
					skipRest = false
				}
				if skipRest {
					dur := *row.MediaEndSecs - *row.MediaStartSecs
					autoReviews = append(autoReviews, activity.ReviewedChunk{
						ChunkID:      row.ID,
						State:        "completed",
						Observations: activity.ConfirmedRest(dur),
					})
					completedIDs[row.ID] = true
					skippedRestChunks++
					continue
				}
			}

			batches := buildActivityReviewBatches(rows, completedIDs)
			w.logger.Info("activity review plan",
				zap.String("session_id", p.SessionID),
				zap.Int("total_chunks", len(rows)),
				zap.Int("skipped_rest_chunks", skippedRestChunks),
				zap.Int("skipped_not_visible_chunks", skippedNotVisibleChunks),
				zap.Int("batch_count", len(batches)),
				zap.Bool("has_sensor_timeline", timeline != nil),
			)

			windows := make([]activityReviewWindowSlot, 0, len(batches))
			for _, b := range batches {
				chunkIDs := make([]uint, 0, len(b.Indices))
				for _, idx := range b.Indices {
					chunkIDs = append(chunkIDs, rows[idx].ID)
				}
				slot := activityReviewWindowSlot{
					Key:       formatActivityReviewWindowKey(p, b, rows),
					ChunkIDs:  chunkIDs,
					Indices:   append([]int(nil), b.Indices...),
					WinStart:  b.WinStart,
					WinEnd:    b.WinEnd,
					CoreStart: b.CoreStart,
					CoreEnd:   b.CoreEnd,
					Valid:     b.Valid,
					State:     "pending",
				}
				if !b.Valid {
					slot.State = "failed"
					slot.LastStage = "invalid_clock"
					slot.ChunkReviews = failedActivityWindowReviews(chunkIDs)
				}
				windows = append(windows, slot)
			}
			var (
				carriedCancelJobs []string
				preservedRunSeq   int
				preservedStatus   string
				preservedQueuedAt *time.Time
				preservedPollSeq  int
			)
			if hasParsedLedger {
				carriedCancelJobs = appendUniqueStrings(existingLedger.PendingCancelJobs, batchJobNames(existingLedger.BatchJobs)...)
			}
			if hasMatchingLedger {
				preservedRunSeq = existingLedger.RunSeq
				preservedStatus = existingLedger.EnqueueStatus
				preservedQueuedAt = existingLedger.QueuedAt
				preservedPollSeq = existingLedger.BatchPollSeq
			}
			ledger = activityReviewWindowLedger{
				SourceVersion:     p.SourceVersion,
				MediaGeneration:   p.Generation,
				ReviewVersion:     activity.Version,
				Planned:           true,
				Object:            p.Object,
				RunSeq:            preservedRunSeq,
				EnqueueStatus:     preservedStatus,
				QueuedAt:          preservedQueuedAt,
				AutoReviews:       autoReviews,
				Windows:           windows,
				PendingCancelJobs: carriedCancelJobs,
				BatchPollSeq:      preservedPollSeq,
			}
		}

		now := time.Now().UTC()
		activeExternalLeases := 0
		activeBatchJobs := make(map[string]activityReviewBatchJob, len(ledger.BatchJobs))
		keptBatchJobs := make([]activityReviewBatchJob, 0, len(ledger.BatchJobs))
		claimedBatchJobs = nil
		var earliestExternalLease *time.Time
		recordExternalLeaseExpiry := func(exp *time.Time) {
			if exp == nil {
				return
			}
			if earliestExternalLease == nil || exp.Before(*earliestExternalLease) {
				expCopy := *exp
				earliestExternalLease = &expCopy
			}
		}
		for _, job := range ledger.BatchJobs {
			if strings.TrimSpace(job.JobName) == "" {
				continue
			}
			var jobWinIndices []int
			hasExternalLease := false
			for _, wk := range job.WindowKeys {
				for idx := range ledger.Windows {
					win := &ledger.Windows[idx]
					if win.Key == wk && win.State == "pending" && win.BatchJobName == job.JobName {
						if win.LeaseToken != "" && win.LeaseExpiresAt != nil && win.LeaseExpiresAt.After(now) {
							hasExternalLease = true
							recordExternalLeaseExpiry(win.LeaseExpiresAt)
						}
						jobWinIndices = append(jobWinIndices, idx)
						break
					}
				}
			}
			if len(jobWinIndices) == 0 {
				continue
			}
			keptBatchJobs = append(keptBatchJobs, job)
			activeBatchJobs[job.JobName] = job
			if hasExternalLease {
				activeExternalLeases++
				continue
			}
			exp := now.Add(activityReviewBatchPollLeaseDuration)
			for _, idx := range jobWinIndices {
				ledger.Windows[idx].LeaseToken = workerToken
				ledger.Windows[idx].LeaseExpiresAt = &exp
			}
			claimedBatchJobs = append(claimedBatchJobs, job)
		}
		ledger.BatchJobs = keptBatchJobs

		claimedIndices = nil
		for i := range ledger.Windows {
			win := &ledger.Windows[i]
			if win.State != "pending" {
				continue
			}
			if win.BatchJobName != "" {
				if _, active := activeBatchJobs[win.BatchJobName]; active {
					continue
				}
				win.BatchJobName = ""
			}
			if win.LeaseToken != "" && win.LeaseExpiresAt != nil && win.LeaseExpiresAt.After(now) {
				activeExternalLeases++
				recordExternalLeaseExpiry(win.LeaseExpiresAt)
				continue
			}
			if win.ReservedAttempts >= activityReviewMaxWindowAttempts {
				win.State = "failed"
				win.LeaseToken = ""
				win.LeaseExpiresAt = nil
				win.ChunkReviews = failedActivityWindowReviews(win.ChunkIDs)
				continue
			}
			exp := now.Add(activityReviewLeaseDuration)
			win.LeaseToken = workerToken
			win.LeaseExpiresAt = &exp
			claimedIndices = append(claimedIndices, i)
		}

		metaUpdated := ledger.StartedAt == nil ||
			ledger.Object != p.Object ||
			ledger.EnqueueStatus == "" ||
			ledger.EnqueueStatus == activity.ReviewEnqueueReserved ||
			ledger.EnqueueStatus == activity.ReviewEnqueueUncertain ||
			ledger.NextPollAt != nil ||
			ledger.PollEnqueueStatus != "" ||
			ledger.LastEnqueueError != "" ||
			p.RunSeq > ledger.RunSeq
		ledger.Object = p.Object
		if p.RunSeq > ledger.RunSeq {
			ledger.RunSeq = p.RunSeq
		}
		if ledger.StartedAt == nil {
			started := now
			ledger.StartedAt = &started
		}
		if ledger.EnqueueStatus == "" ||
			ledger.EnqueueStatus == activity.ReviewEnqueueReserved ||
			ledger.EnqueueStatus == activity.ReviewEnqueueUncertain {
			ledger.EnqueueStatus = activity.ReviewEnqueueDispatched
		}
		ledger.NextPollAt = nil
		ledger.PollEnqueueStatus = ""
		ledger.LastEnqueueError = ""

		if earliestExternalLease != nil && w.QueueClient != nil {
			poll.seq = reserveActivityReviewPoll(&ledger, earliestExternalLease.Add(time.Second))
			poll.at = *ledger.NextPollAt
		}

		pendingCancelJobsToDrain = appendUniqueStrings(pendingCancelJobsToDrain, ledger.PendingCancelJobs...)

		if len(claimedIndices) == 0 && len(claimedBatchJobs) == 0 {
			doneEarly = true
			if activeExternalLeases > 0 || len(ledger.BatchJobs) > 0 {
				if poll.seq > 0 || len(pendingCancelJobsToDrain) > 0 || metaUpdated {
					rawLedger, lErr := json.Marshal(ledger)
					if lErr != nil {
						return lErr
					}
					return tx.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
				}
				return nil
			}
			anyFailed := false
			for _, win := range ledger.Windows {
				if win.State != "completed" {
					anyFailed = true
					break
				}
			}
			finalSummary := mergeActivityLedgerIntoSummary(rows, &stored, p, &ledger, "completed")
			if anyFailed || len(finalSummary.Unassessed) > 0 {
				finalSummary = mergeActivityLedgerIntoSummary(rows, &stored, p, &ledger, "partial")
			}
			rawSummary, mErr := json.Marshal(finalSummary)
			if mErr != nil {
				return mErr
			}
			rawLedger, lErr := json.Marshal(ledger)
			if lErr != nil {
				return lErr
			}
			return tx.Model(&session).Updates(map[string]any{
				"activity_summary":               db.JSONDocument(rawSummary),
				"activity_review_attempts":       db.NullableJSONDocument(rawLedger),
				"activity_summary_cache_version": activity.SummaryCacheVersion,
			}).Error
		}

		runningSummary := mergeActivityLedgerIntoSummary(rows, &stored, p, &ledger, "running")
		rawSummary, mErr := json.Marshal(runningSummary)
		if mErr != nil {
			return mErr
		}
		rawLedger, lErr := json.Marshal(ledger)
		if lErr != nil {
			return lErr
		}
		return tx.Model(&session).Updates(map[string]any{
			"activity_summary":               db.JSONDocument(rawSummary),
			"activity_review_attempts":       db.NullableJSONDocument(rawLedger),
			"activity_summary_cache_version": activity.SummaryCacheVersion,
		}).Error
	})
	if err != nil {
		return err
	}
	// A poll checks every job and expired lease in this run. Dispatch only the
	// earliest wakeup, using the latest committed reservation sequence.
	dispatchPoll := func() error {
		if enqErr := w.dispatchActivityReviewPoll(ctx, p, &poll); enqErr != nil {
			return fmt.Errorf("enqueue delayed activity review poll: %w", enqErr)
		}
		return nil
	}

	releaseActiveLeasesOnAbort := !doneEarly
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if releaseActiveLeasesOnAbort {
			_ = w.releaseActivityReviewWorkerLeases(cleanupCtx, p, workerToken)
		}
		if poll.shouldRecover(ctx, taskErr) && w.hasActiveReservedActivityReviewPoll(cleanupCtx, p, poll.seq) {
			if err := w.dispatchActivityReviewPoll(cleanupCtx, p, &poll); err != nil {
				// Let HandleActivityReviewTask cancel remote jobs if the fence closed.
				taskErr = errors.Join(taskErr, err)
			}
		}
		if taskErr != nil &&
			!errors.Is(taskErr, db.ErrSessionWorkCancelled) &&
			!errors.Is(taskErr, asynq.SkipRetry) &&
			getRetryCount(ctx) >= getMaxRetry(ctx, 2) {
			_ = w.recordActivityReviewExecutionFailure(cleanupCtx, p, workerToken, taskErr.Error())
		}
	}()
	hasPendingCancelToRetry := false
	if len(pendingCancelJobsToDrain) > 0 {
		if cancelErr := w.drainPendingCancelBatchJobs(ctx, p, pendingCancelJobsToDrain); cancelErr != nil {
			if doneEarly && poll.seq == 0 {
				return cancelErr
			}
			hasPendingCancelToRetry = true
			w.logger.Warn("deferred pending batch cancel retry so current activity review can proceed",
				zap.String("session_id", p.SessionID),
				zap.Int("pending_cancel_count", len(pendingCancelJobsToDrain)),
				zap.Error(cancelErr))
		}
	}
	if doneEarly {
		return dispatchPoll()
	}

	slotsByKey := make(map[string]activityReviewWindowSlot, len(ledger.Windows))
	for _, s := range ledger.Windows {
		slotsByKey[s.Key] = s
	}

	if len(claimedBatchJobs) > 0 {
		poller, hasPoller := w.activityReviewBatchPoller()
		var stillRunningJobs []activityReviewBatchJob
		nextPollAt := poll.at
		markJobIndicesForSync := func(job activityReviewBatchJob, retryAt map[string]time.Time) {
			claimedIndices = append(claimedIndices, activityReviewFallbackIndices(ledger.Windows, job, workerToken, retryAt)...)
		}
		for _, job := range claimedBatchJobs {
			if !hasPoller {
				if remErr := w.removeActivityReviewBatchJob(ctx, p, workerToken, job.JobName, true, false); remErr != nil && !errors.Is(remErr, errActivitySourceSuperseded) {
					return remErr
				}
				markJobIndicesForSync(job, nil)
				continue
			}

			pollCtx, cancelPoll := context.WithTimeout(ctx, activityReviewBatchPollTimeout)
			pollRes, pollErr := poller.PollBatchJob(pollCtx, job.Model, job.JobName, len(job.WindowKeys))
			cancelPoll()
			if pollErr != nil && (ctx.Err() != nil || errors.Is(pollErr, db.ErrSessionWorkCancelled)) {
				if errors.Is(pollErr, db.ErrSessionWorkCancelled) {
					_ = poller.CancelBatchJob(ctx, job.JobName)
				}
				return pollErr
			}
			if pollErr != nil && !isRetryableActivityReviewAIError(ctx, pollErr) {
				statusCode, _ := gemini.HTTPStatusCode(pollErr)
				retainForCancel := false
				if statusCode != http.StatusNotFound {
					cancelCtx, cancelCancel := context.WithTimeout(ctx, 10*time.Second)
					cancelErr := poller.CancelBatchJob(cancelCtx, job.JobName)
					cancelCancel()
					if cancelErr != nil && !isTerminalBatchCancelError(cancelErr) {
						retainForCancel = true
						hasPendingCancelToRetry = true
						w.logger.Warn("failed to cancel failed-poll activity review batch job; retaining job ID for retry",
							zap.String("session_id", p.SessionID),
							zap.String("job_name", job.JobName),
							zap.Error(cancelErr))
					}
				}
				w.logger.Warn("activity review batch poll failed with non-retryable error; falling back to synchronous window execution",
					zap.String("session_id", p.SessionID),
					zap.String("job_name", job.JobName),
					zap.Int("window_count", len(job.WindowKeys)),
					zap.Error(pollErr))
				if remErr := w.removeActivityReviewBatchJob(ctx, p, workerToken, job.JobName, true, retainForCancel); remErr != nil && !errors.Is(remErr, errActivitySourceSuperseded) {
					return remErr
				}
				markJobIndicesForSync(job, nil)
				continue
			}

			timedOut := time.Since(job.SubmittedAt) >= w.geminiBatchTimeout()
			if pollErr != nil || pollRes == nil || !pollRes.Done {
				if timedOut {
					retainForCancel := false
					cancelCtx, cancelCancel := context.WithTimeout(ctx, 10*time.Second)
					cancelErr := poller.CancelBatchJob(cancelCtx, job.JobName)
					cancelCancel()
					if cancelErr != nil && !isTerminalBatchCancelError(cancelErr) {
						retainForCancel = true
						hasPendingCancelToRetry = true
						w.logger.Warn("failed to cancel timed-out activity review batch job; retaining job ID for retry",
							zap.String("session_id", p.SessionID),
							zap.String("job_name", job.JobName),
							zap.Error(cancelErr))
					}
					w.logger.Warn("activity review batch job timed out; falling back to synchronous window execution",
						zap.String("session_id", p.SessionID),
						zap.String("job_name", job.JobName),
						zap.Int("window_count", len(job.WindowKeys)),
						zap.Duration("timeout", w.geminiBatchTimeout()),
						zap.Error(pollErr))
					if remErr := w.removeActivityReviewBatchJob(ctx, p, workerToken, job.JobName, true, retainForCancel); remErr != nil && !errors.Is(remErr, errActivitySourceSuperseded) {
						return remErr
					}
					markJobIndicesForSync(job, nil)
					continue
				}
				now := time.Now().UTC()
				job.PollCount++
				job.LastPolledAt = &now
				stillRunningJobs = append(stillRunningJobs, job)
				nextPollAt = earlierActivityReviewPoll(nextPollAt, now.Add(w.nextActivityReviewBatchPollDelay(job.PollCount, job.SubmittedAt)))
				continue
			}

			if pollRes.Err != nil {
				w.logger.Warn("activity review batch job ended without usable results; falling back to synchronous window execution",
					zap.String("session_id", p.SessionID),
					zap.String("job_name", job.JobName),
					zap.Int("window_count", len(job.WindowKeys)),
					zap.String("state", string(pollRes.State)),
					zap.Error(pollRes.Err))
				if remErr := w.removeActivityReviewBatchJob(ctx, p, workerToken, job.JobName, true, false); remErr != nil && !errors.Is(remErr, errActivitySourceSuperseded) {
					return remErr
				}
				markJobIndicesForSync(job, nil)
				continue
			}

			retryNextAt, applyErr := w.applyActivityReviewBatchResults(ctx, p, rows, slotsByKey, workerToken, job.JobName, job.WindowKeys, job.AttemptNums, pollRes.Results)
			if applyErr != nil {
				return applyErr
			}
			if remErr := w.removeActivityReviewBatchJob(ctx, p, workerToken, job.JobName, false, false); remErr != nil && !errors.Is(remErr, errActivitySourceSuperseded) {
				return remErr
			}
			markJobIndicesForSync(job, retryNextAt)
		}

		if len(stillRunningJobs) > 0 {
			polledErr := w.recordActivityReviewBatchPolled(ctx, p, workerToken, stillRunningJobs, nextPollAt, &poll)
			if polledErr != nil {
				if errors.Is(polledErr, errActivitySourceSuperseded) {
					releaseActiveLeasesOnAbort = false
					return nil
				}
				return polledErr
			}
		}
	}

	if len(claimedIndices) == 0 {
		if err := dispatchPoll(); err != nil {
			return err
		}
		if err := checkSessionWork(ctx); err != nil {
			return err
		}
		if err := w.finalizeActivityReviewLedger(ctx, p, workerToken); err != nil {
			if errors.Is(err, errActivitySourceSuperseded) {
				releaseActiveLeasesOnAbort = false
				return nil
			}
			return err
		}
		releaseActiveLeasesOnAbort = false
		if hasPendingCancelToRetry && poll.seq == 0 {
			if cleanupErr := w.schedulePendingBatchCancelCleanup(ctx, p); cleanupErr != nil {
				return cleanupErr
			}
		}
		return nil
	}

	// Download merged.mp4 once for all remaining windows in this task execution.
	reader, err := w.StorageClient.NewReaderWithGeneration(ctx, p.Object, p.Generation)
	if err != nil {
		return err
	}
	local, err := os.CreateTemp("", "activity-review-*.mp4")
	if err != nil {
		_ = reader.Close()
		return err
	}
	localPath := local.Name()
	defer os.Remove(localPath)

	_, copyErr := io.Copy(local, reader)
	closeReaderErr := reader.Close()
	closeFileErr := local.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeReaderErr != nil {
		return closeReaderErr
	}
	if closeFileErr != nil {
		return closeFileErr
	}

	var (
		uploadMu          sync.Mutex
		uploaded          *gemini.UploadResult
		uploadedFileNames = make(map[string]struct{})
	)
	defer func() {
		for fileName := range uploadedFileNames {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = w.GeminiClient.DeleteFile(cleanup, fileName)
			cancel()
		}
	}()
	ensureUploaded := func(callCtx context.Context) (*gemini.UploadResult, error) {
		uploadMu.Lock()
		defer uploadMu.Unlock()
		if uploaded != nil && uploaded.FileURI != "" {
			return uploaded, nil
		}
		res, upErr := w.GeminiClient.UploadVideo(callCtx, localPath)
		if res != nil && res.FileName != "" {
			// A failed Files processing/poll can still return an owned FileName.
			// Retain every name so a later upload cannot orphan an earlier file.
			uploadedFileNames[res.FileName] = struct{}{}
			uploaded = res
		}
		if upErr != nil {
			return nil, upErr
		}
		return uploaded, nil
	}

	duration := w.MediaRunner.ProbeVideoDuration(ctx, localPath)
	localProbed := duration > 0
	if !localProbed {
		up, upErr := ensureUploaded(ctx)
		if upErr != nil {
			return upErr
		}
		duration = up.VideoDuration.Seconds()
	}
	if duration <= 0 {
		return errors.New("activity review media duration unavailable")
	}

	if duration > maxAnalysisVideoDuration.Seconds() {
		w.logger.Warn("Activity review skipped: video duration exceeds maximum analysis limit",
			zap.String("session_id", p.SessionID),
			zap.Float64("duration_secs", duration),
			zap.Float64("max_duration_secs", maxAnalysisVideoDuration.Seconds()))
		if err := w.failOverlongActivityReviewWindows(ctx, p, workerToken); err != nil {
			return err
		}

		if err := dispatchPoll(); err != nil {
			return err
		}

		releaseActiveLeasesOnAbort = false
		if hasPendingCancelToRetry && poll.seq == 0 {
			if cleanupErr := w.schedulePendingBatchCancelCleanup(ctx, p); cleanupErr != nil {
				return cleanupErr
			}
		}
		return nil
	}

	target := w.buildTargetPersonContext(p.ProfileID, p.SessionID)
	trackingRefs := w.loadTrackingReferences(ctx, p.SessionID, p.ProfileID)
	trackingCache := make(map[string][]byte, len(trackingRefs))

	type preparedWindowInputs struct {
		slotIdx        int
		slot           activityReviewWindowSlot
		trackingPrompt string
		trackingImages [][]byte
		preparedSheets []FrameGridSheet
	}
	buildPreparedInput := func(slotIdx int) preparedWindowInputs {
		slot := ledger.Windows[slotIdx]
		var trackingPrompt string
		var trackingImages [][]byte
		if slot.Valid && slot.WinEnd <= duration+0.001 {
			trackingPrompt, trackingImages = w.cachedPass2TrackingInputs(ctx, trackingRefs, trackingCache, slot.WinStart, slot.WinEnd)
		}
		return preparedWindowInputs{
			slotIdx:        slotIdx,
			slot:           slot,
			trackingPrompt: trackingPrompt,
			trackingImages: trackingImages,
		}
	}
	workItems := make([]preparedWindowInputs, 0, len(claimedIndices))
	fallbackItems := make([]preparedWindowInputs, 0, len(claimedIndices))
	for _, slotIdx := range claimedIndices {
		wi := buildPreparedInput(slotIdx)
		if wi.slot.SyncOnly {
			fallbackItems = append(fallbackItems, wi)
			continue
		}
		workItems = append(workItems, wi)
	}
	asyncClient, asyncOK := w.frameGridAsyncBatchClient()
	syncBatchClient, syncBatchOK := w.frameGridBatchClient()
	useAsyncBatch := asyncOK && w.QueueClient != nil && localProbed && len(workItems) > 0
	useBlockingBatch := !useAsyncBatch && syncBatchOK && w.QueueClient == nil && localProbed && len(workItems) > 0

	if useAsyncBatch || useBlockingBatch {
		type batchPreparedItem struct {
			wi            preparedWindowInputs
			prompt        string
			images        [][]byte
			thinkingLevel string
			rawBytes      int
		}
		now := time.Now().UTC()
		batchReady := make([]batchPreparedItem, 0, len(workItems))
		for _, wi := range workItems {
			if !wi.slot.Valid || wi.slot.WinEnd > duration+0.001 || (wi.slot.NextAttemptAt != nil && wi.slot.NextAttemptAt.After(now)) {
				fallbackItems = append(fallbackItems, wi)
				continue
			}
			segStart := time.Duration(wi.slot.WinStart * float64(time.Second))
			segEnd := time.Duration(wi.slot.WinEnd * float64(time.Second))
			gridOpts := resolveFrameGridOptionsForDuration(segEnd-segStart, w.activityReviewFrameGridOptions())
			gridOpts.ReferenceImages = wi.trackingImages
			if !frameGridEligible(segEnd-segStart, gridOpts) {
				fallbackItems = append(fallbackItems, wi)
				continue
			}
			sheets, _, _, extErr := ExtractFrameGridsForInterval(
				withWorkerMediaRuntime(ctx, w), localPath, segStart, segEnd, gridOpts,
			)
			if extErr != nil {
				var firstChunkID uint
				if len(wi.slot.ChunkIDs) > 0 {
					firstChunkID = wi.slot.ChunkIDs[0]
				}
				w.logger.Warn("frame grid extraction failed for activity review batch window; falling back to synchronous execution",
					zap.String("session_id", p.SessionID),
					zap.String("window_key", wi.slot.Key),
					zap.Uint("chunk_id", firstChunkID),
					zap.Error(extErr))
				fallbackItems = append(fallbackItems, wi)
				continue
			}
			wi.preparedSheets = sheets
			basePrompt := buildActivityReviewWindowPrompt(session, rows, wi.slot, target, wi.trackingPrompt)
			images, fullPrompt := buildPreparedFrameGridPayload(sheets, basePrompt, gridOpts)
			rawBytes := len(fullPrompt)
			for _, img := range images {
				rawBytes += len(img)
			}
			if rawBytes > activityReviewBatchMaxSingleRawBytes {
				fallbackItems = append(fallbackItems, wi)
				continue
			}
			batchReady = append(batchReady, batchPreparedItem{
				wi:            wi,
				prompt:        fullPrompt,
				images:        images,
				thinkingLevel: normalizeFrameGridOptions(gridOpts).ThinkingLevel,
				rawBytes:      rawBytes,
			})
		}

		subBatches := partitionActivityReviewBatchItems(len(batchReady), func(i int) int { return batchReady[i].rawBytes }, activityReviewBatchMaxRawBytes, activityReviewBatchMaxItems)
		for _, indices := range subBatches {
			if err := checkSessionWork(ctx); err != nil {
				return err
			}
			type reservedBatchItem struct {
				item       batchPreparedItem
				attemptNum int
			}
			reserved := make([]reservedBatchItem, 0, len(indices))
			lease := activityReviewLeaseDuration
			if useBlockingBatch {
				lease += w.geminiBatchTimeout()
			}
			for _, idx := range indices {
				item := batchReady[idx]
				attemptNum, reserveErr := w.reserveActivityReviewWindowAttemptWithLease(ctx, p, item.wi.slot.Key, workerToken, lease)
				if reserveErr != nil {
					if errors.Is(reserveErr, errActivityWindowExhausted) || errors.Is(reserveErr, errActivityWindowLeaseLost) || errors.Is(reserveErr, errActivitySourceSuperseded) {
						continue
					}
					return reserveErr
				}
				reserved = append(reserved, reservedBatchItem{item: item, attemptNum: attemptNum})
			}
			if len(reserved) == 0 {
				continue
			}

			reqs := make([]gemini.BatchFrameGridRequest, 0, len(reserved))
			winKeys := make([]string, 0, len(reserved))
			attemptNums := make([]int, 0, len(reserved))
			byKey := make(map[string]preparedWindowInputs, len(reserved))
			reviewSchema := activityReviewResponseSchema()
			for _, r := range reserved {
				reqs = append(reqs, gemini.BatchFrameGridRequest{
					Images:          r.item.images,
					MIMEType:        "image/jpeg",
					Prompt:          r.item.prompt,
					ThinkingLevel:   r.item.thinkingLevel,
					ResponseSchema:  reviewSchema,
					MaxOutputTokens: video_analysis.ActivityReviewMaxOutputTokens,
				})
				winKeys = append(winKeys, r.item.wi.slot.Key)
				attemptNums = append(attemptNums, r.attemptNum)
				byKey[r.item.wi.slot.Key] = r.item.wi
			}

			if useAsyncBatch {
				submitCtx, cancel := context.WithTimeout(ctx, activityReviewAICallTimeout)
				submitStatus, submitErr := asyncClient.SubmitFrameGridsBatch(submitCtx, gemini.ModelHydrogen4, reqs)
				cancel()
				if submitErr != nil && (ctx.Err() != nil || errors.Is(submitErr, db.ErrSessionWorkCancelled)) {
					return submitErr
				}
				if submitErr != nil || submitStatus == nil {
					w.logger.Warn("activity review async batch submit failed; falling back to synchronous window execution",
						zap.String("session_id", p.SessionID),
						zap.Int("window_count", len(reserved)),
						zap.Error(submitErr))
					if syncErr := w.markActivityReviewWindowsSyncOnly(ctx, p, workerToken, winKeys); syncErr != nil && !errors.Is(syncErr, errActivitySourceSuperseded) {
						return syncErr
					}
					for _, r := range reserved {
						fallbackItems = append(fallbackItems, r.item.wi)
					}
					continue
				}
				if !submitStatus.Done {
					submittedAt := time.Now().UTC()
					nextPollAt := earlierActivityReviewPoll(poll.at, submittedAt.Add(w.nextActivityReviewBatchPollDelay(0, submittedAt)))
					subErr := w.recordActivityReviewBatchSubmitted(ctx, p, workerToken, activityReviewBatchJob{
						JobName:     submitStatus.JobName,
						Model:       gemini.ModelHydrogen4,
						WindowKeys:  winKeys,
						AttemptNums: attemptNums,
						SubmittedAt: submittedAt,
					}, nextPollAt, &poll)
					if subErr != nil {
						cancelCtx, cancelCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
						cancelErr := asyncClient.CancelBatchJob(cancelCtx, submitStatus.JobName)
						cancelCancel()
						if cancelErr != nil && !isTerminalBatchCancelError(cancelErr) {
							w.logger.Warn("failed to cancel unrecorded activity review batch job; retaining job ID for retry",
								zap.String("session_id", p.SessionID),
								zap.String("job_name", submitStatus.JobName),
								zap.Error(cancelErr))
							w.appendPendingCancelBatchJob(ctx, p, submitStatus.JobName)
						}
						if errors.Is(subErr, errActivitySourceSuperseded) {
							releaseActiveLeasesOnAbort = false
							return nil
						}
						return subErr
					}
					continue
				}
				if submitStatus.Err != nil || len(submitStatus.Results) != len(reserved) {
					batchErr := submitStatus.Err
					if batchErr == nil {
						batchErr = fmt.Errorf("unexpected activity review batch result count: got %d, want %d", len(submitStatus.Results), len(reserved))
					}
					w.logger.Warn("activity review batch completed with error; falling back to synchronous window execution",
						zap.String("session_id", p.SessionID),
						zap.Int("window_count", len(reserved)),
						zap.Error(batchErr))
					if syncErr := w.markActivityReviewWindowsSyncOnly(ctx, p, workerToken, winKeys); syncErr != nil && !errors.Is(syncErr, errActivitySourceSuperseded) {
						return syncErr
					}
					for _, r := range reserved {
						fallbackItems = append(fallbackItems, r.item.wi)
					}
					continue
				}
				retryNextAt, applyErr := w.applyActivityReviewBatchResults(ctx, p, rows, slotsByKey, workerToken, "", winKeys, attemptNums, submitStatus.Results)
				if applyErr != nil {
					return applyErr
				}
				for wk, nextAt := range retryNextAt {
					wi := byKey[wk]
					wi.slot.NextAttemptAt = &nextAt
					fallbackItems = append(fallbackItems, wi)
				}
				continue
			}

			batchCtx, cancel := context.WithTimeout(ctx, w.geminiBatchTimeout())
			batchResults, batchErr := syncBatchClient.AnalyzeFrameGridsBatch(batchCtx, gemini.ModelHydrogen4, reqs)
			cancel()
			if batchErr != nil && (ctx.Err() != nil || errors.Is(batchErr, db.ErrSessionWorkCancelled)) {
				return batchErr
			}
			if batchErr != nil || len(batchResults) != len(reserved) {
				if batchErr == nil {
					batchErr = fmt.Errorf("unexpected activity review batch result count: got %d, want %d", len(batchResults), len(reserved))
				}
				w.logger.Warn("activity review batch failed; falling back to synchronous window execution",
					zap.String("session_id", p.SessionID),
					zap.Int("window_count", len(reserved)),
					zap.Error(batchErr))
				if syncErr := w.markActivityReviewWindowsSyncOnly(ctx, p, workerToken, winKeys); syncErr != nil && !errors.Is(syncErr, errActivitySourceSuperseded) {
					return syncErr
				}
				for _, r := range reserved {
					fallbackItems = append(fallbackItems, r.item.wi)
				}
				continue
			}
			retryNextAt, applyErr := w.applyActivityReviewBatchResults(ctx, p, rows, slotsByKey, workerToken, "", winKeys, attemptNums, batchResults)
			if applyErr != nil {
				return applyErr
			}
			for wk, nextAt := range retryNextAt {
				wi := byKey[wk]
				wi.slot.NextAttemptAt = &nextAt
				fallbackItems = append(fallbackItems, wi)
			}
		}
	} else {
		fallbackItems = append(fallbackItems, workItems...)
	}

	// A synchronous retry can outlast the entire poll grace period. Arm the
	// poll before waiting for it, while the fallback windows still hold leases.
	if err := dispatchPoll(); err != nil {
		return err
	}
	sem := make(chan struct{}, maxConcurrentSegmentAnalyses)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		fatalErr error
	)
	recordFatal := func(e error) {
		if e == nil || errors.Is(e, errActivitySourceSuperseded) || errors.Is(e, errActivityWindowLeaseLost) {
			return
		}
		errMu.Lock()
		if fatalErr == nil {
			fatalErr = e
		}
		errMu.Unlock()
	}

	for _, item := range fallbackItems {
		wg.Add(1)
		go func(wi preparedWindowInputs) {
			defer wg.Done()
			if err := w.executeActivityReviewWindowWithRetry(
				ctx, p, session, rows, localPath, duration, localProbed,
				ensureUploaded, target, wi.slot, wi.trackingPrompt, wi.trackingImages,
				wi.preparedSheets, workerToken, sem,
			); err != nil {
				recordFatal(err)
			}
		}(item)
	}
	wg.Wait()

	if fatalErr != nil {
		return fatalErr
	}
	if err := checkSessionWork(ctx); err != nil {
		return err
	}
	if err := w.finalizeActivityReviewLedger(ctx, p, workerToken); err != nil {
		if errors.Is(err, errActivitySourceSuperseded) {
			releaseActiveLeasesOnAbort = false
			return nil
		}
		return err
	}
	releaseActiveLeasesOnAbort = false
	if hasPendingCancelToRetry && poll.seq == 0 {
		if cleanupErr := w.schedulePendingBatchCancelCleanup(ctx, p); cleanupErr != nil {
			return cleanupErr
		}
	}
	return nil
}

func partitionActivityReviewBatchItems(n int, sizeFn func(int) int, maxRawBytes, maxItems int) [][]int {
	if n <= 0 {
		return nil
	}
	if maxItems <= 0 {
		maxItems = activityReviewBatchMaxItems
	}
	if maxRawBytes <= 0 {
		maxRawBytes = activityReviewBatchMaxRawBytes
	}
	var groups [][]int
	var current []int
	currentBytes := 0
	for i := 0; i < n; i++ {
		sz := sizeFn(i)
		if len(current) > 0 && (len(current) >= maxItems || currentBytes+sz > maxRawBytes) {
			groups = append(groups, current)
			current = nil
			currentBytes = 0
		}
		current = append(current, i)
		currentBytes += sz
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

func buildActivityReviewWindowPrompt(session db.Session, rows []db.ChunkAnalysisResult, slot activityReviewWindowSlot, target, trackingPrompt string) string {
	batchPolicy := ""
	if hasActivityBatchTravelingPolicyContext(session, rows, slot.Indices) {
		batchPolicy = promptpkg.TravelingMovementPolicyPrompt
	}
	return promptpkg.MovementObservationPrompt + batchPolicy + target + trackingPrompt + fmt.Sprintf(
		"\n검토 영상의 절대 media 초를 사용하세요. 문맥 구간 %.6f~%.6f초. 현재 집계 소유 구간은 (%.6f, %.6f]초입니다. 문맥에서 사이클 시작과 끝을 확인하고 기록하되, 이전 합계나 목표 횟수로 추측하지 마세요. 구간 중 일부에서만 대상이나 동작이 확인되고 다른 하위 구간만 가림·이탈·판독불가인 경우, 확인된 구간이 있으면 target_state는 identified로 유지하고 판독불가 하위 구간만 unassessed 배열에 기록하세요. 전체 구간 내내 대상을 식별할 수 없을 때만 unknown입니다.",
		slot.WinStart, slot.WinEnd, slot.CoreStart, slot.CoreEnd,
	)
}

func parseAndOwnActivityReviewWindow(raw string, slot activityReviewWindowSlot, rows []db.ChunkAnalysisResult) ([]activity.ReviewedChunk, error) {
	document := strings.TrimSpace(raw)
	for _, m := range liveBlocks.FindAllStringSubmatch(raw, -1) {
		if strings.EqualFold(m[1], "movement_observations") {
			document = m[2]
			break
		}
	}
	doc, parseErr := activity.Decode([]byte(stripJSONFence(document)), slot.WinStart, slot.WinEnd)
	if parseErr != nil {
		return nil, parseErr
	}
	chunkReviews := make([]activity.ReviewedChunk, 0, len(slot.Indices))
	for _, idx := range slot.Indices {
		chunkRow := rows[idx]
		chunkReviews = append(chunkReviews, activity.ReviewedChunk{
			ChunkID:      chunkRow.ID,
			State:        "completed",
			Observations: activity.Own(doc, *chunkRow.MediaStartSecs, *chunkRow.MediaEndSecs),
		})
	}
	return chunkReviews, nil
}

func (w *Worker) executeActivityReviewWindowWithRetry(
	ctx context.Context,
	p activityReviewPayload,
	session db.Session,
	rows []db.ChunkAnalysisResult,
	localPath string,
	duration float64,
	localProbed bool,
	ensureUploaded func(context.Context) (*gemini.UploadResult, error),
	target string,
	slot activityReviewWindowSlot,
	trackingPrompt string,
	trackingImages [][]byte,
	preExtractedSheets []FrameGridSheet,
	workerToken string,
	sem chan struct{},
) error {
	if !slot.Valid || slot.WinEnd > duration+0.001 {
		return w.markActivityReviewWindowFailed(ctx, p, slot.Key, workerToken, "out_of_bounds", "invalid or out-of-bounds activity review window")
	}

	prompt := buildActivityReviewWindowPrompt(session, rows, slot, target, trackingPrompt)

	segStart := time.Duration(slot.WinStart * float64(time.Second))
	segEnd := time.Duration(slot.WinEnd * float64(time.Second))
	gridOpts := resolveFrameGridOptionsForDuration(segEnd-segStart, w.activityReviewFrameGridOptions())
	gridOpts.ReferenceImages = trackingImages

	var (
		preparedSheets   []FrameGridSheet
		framesReady      bool
		useVideoFallback bool
		firstChunkID     uint
	)
	if len(preExtractedSheets) > 0 {
		preparedSheets = preExtractedSheets
		framesReady = true
	}
	if len(slot.ChunkIDs) > 0 {
		firstChunkID = slot.ChunkIDs[0]
	}

	if slot.NextAttemptAt != nil {
		if delay := time.Until(*slot.NextAttemptAt); delay > 0 {
			if err := w.sleepActivityReview(ctx, delay); err != nil {
				return err
			}
		}
	}

	for {
		if err := checkSessionWork(ctx); err != nil {
			return err
		}

		waitStart := time.Now()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sem <- struct{}{}:
		}
		semWait := time.Since(waitStart)

		var (
			slotWait   time.Duration
			extractDur time.Duration
			reusedPrep bool
		)

		if !framesReady && !useVideoFallback {
			if localProbed && frameGridEligible(segEnd-segStart, gridOpts) {
				sheets, mediaWait, extDur, extErr := ExtractFrameGridsForInterval(
					withWorkerMediaRuntime(ctx, w), localPath, segStart, segEnd, gridOpts,
				)
				slotWait = mediaWait
				extractDur = extDur
				if extErr != nil {
					w.logger.Warn("frame grid extraction failed for activity review window; falling back to video segment analysis",
						zap.String("session_id", p.SessionID),
						zap.String("window_key", slot.Key),
						zap.Uint("chunk_id", firstChunkID),
						zap.Float64("win_start", slot.WinStart),
						zap.Float64("win_end", slot.WinEnd),
						zap.Int64("wait_ms", (semWait+slotWait).Milliseconds()),
						zap.Int64("extract_ms", extractDur.Milliseconds()),
						zap.Error(extErr))
					useVideoFallback = true
				} else {
					preparedSheets = sheets
					framesReady = true
				}
			} else {
				useVideoFallback = true
			}
		} else {
			reusedPrep = true
		}

		totalWaitMs := (semWait + slotWait).Milliseconds()
		extractMs := extractDur.Milliseconds()

		attemptNum, reserveErr := w.reserveActivityReviewWindowAttempt(ctx, p, slot.Key, workerToken)
		if reserveErr != nil {
			<-sem
			if errors.Is(reserveErr, errActivityWindowExhausted) || errors.Is(reserveErr, errActivityWindowLeaseLost) || errors.Is(reserveErr, errActivitySourceSuperseded) {
				return nil
			}
			return reserveErr
		}

		// Start the 180s AI call deadline strictly AFTER semaphore wait, frame extraction,
		// and short-TX attempt reservation complete.
		aiStart := time.Now()
		callCtx, cancel := context.WithTimeout(ctx, activityReviewAICallTimeout)
		structuredCtx := withActivityReviewStructuredOutput(callCtx)
		var (
			raw     string
			usage   *gemini.TokenUsage
			callErr error
		)
		if framesReady {
			raw, usage, callErr = w.AnalyzePreparedFrameGrids(structuredCtx, preparedSheets, prompt, gemini.ModelHydrogen4, gridOpts)
		} else {
			up, upErr := ensureUploaded(callCtx)
			if upErr != nil {
				callErr = upErr
			} else {
				segCtx := gemini.WithThinkingLevel(structuredCtx, w.activityReviewThinkingLevel())
				if len(trackingImages) > 0 {
					raw, usage, callErr = w.GeminiClient.AnalyzeSegmentWithModelAndImages(
						segCtx, up.FileURI, up.MIMEType, segStart, segEnd, prompt, gemini.ModelHydrogen4, trackingImages,
					)
				} else {
					raw, usage, callErr = w.GeminiClient.AnalyzeSegmentWithModel(
						segCtx, up.FileURI, up.MIMEType, segStart, segEnd, prompt, gemini.ModelHydrogen4,
					)
				}
			}
		}
		cancel()
		aiMs := time.Since(aiStart).Milliseconds()
		<-sem

		reqKey := fmt.Sprintf("activity_review:%d:%s:attempt:%d", p.ProfileID, slot.Key, attemptNum)
		w.saveTokenUsageForRequest(p.SessionID, p.ProfileID, "activity:review", reqKey, usage)

		if callErr != nil {
			if err := checkSessionWork(ctx); err != nil {
				return err
			}
			retryable := isRetryableActivityReviewAIError(ctx, callErr) && attemptNum < activityReviewMaxWindowAttempts
			delay := time.Duration(0)
			if retryable {
				delay = activityReviewRetryDelay(attemptNum, callErr)
			}
			w.logger.Warn("activity review window attempt failed",
				zap.String("session_id", p.SessionID),
				zap.String("window_key", slot.Key),
				zap.Uint("chunk_id", firstChunkID),
				zap.Int("batch_chunks", len(slot.Indices)),
				zap.Float64("win_start", slot.WinStart),
				zap.Float64("win_end", slot.WinEnd),
				zap.Float64("core_start", slot.CoreStart),
				zap.Float64("core_end", slot.CoreEnd),
				zap.String("stage", "ai_call"),
				zap.Int("attempt", attemptNum),
				zap.Int("max_attempts", activityReviewMaxWindowAttempts),
				zap.Bool("retryable", retryable),
				zap.Bool("reused_frames", reusedPrep),
				zap.Int64("wait_ms", totalWaitMs),
				zap.Int64("extract_ms", extractMs),
				zap.Int64("ai_ms", aiMs),
				zap.Int64("parse_ms", 0),
				zap.Int64("backoff_ms", delay.Milliseconds()),
				zap.Error(callErr),
			)
			if !retryable {
				return w.markActivityReviewWindowFailed(ctx, p, slot.Key, workerToken, "ai_call", callErr.Error())
			}
			nextAt := time.Now().UTC().Add(delay)
			if err := w.recordActivityReviewWindowBackoff(ctx, p, slot.Key, workerToken, "ai_call", callErr.Error(), nextAt); err != nil {
				if errors.Is(err, errActivityWindowLeaseLost) || errors.Is(err, errActivitySourceSuperseded) {
					return nil
				}
				return err
			}
			if err := w.sleepActivityReview(ctx, delay); err != nil {
				return err
			}
			continue
		}

		parseStart := time.Now()
		chunkReviews, parseErr := parseAndOwnActivityReviewWindow(raw, slot, rows)
		parseMs := time.Since(parseStart).Milliseconds()
		if parseErr != nil {
			if err := checkSessionWork(ctx); err != nil {
				return err
			}
			retryable := isRetryableActivityReviewParseAttempt(ctx, attemptNum)
			delay := time.Duration(0)
			if retryable {
				delay = activityReviewParseRetryDelay
			}
			w.logger.Warn("activity review window attempt failed",
				zap.String("session_id", p.SessionID),
				zap.String("window_key", slot.Key),
				zap.Uint("chunk_id", firstChunkID),
				zap.Int("batch_chunks", len(slot.Indices)),
				zap.Float64("win_start", slot.WinStart),
				zap.Float64("win_end", slot.WinEnd),
				zap.Float64("core_start", slot.CoreStart),
				zap.Float64("core_end", slot.CoreEnd),
				zap.String("stage", "parse"),
				zap.Int("attempt", attemptNum),
				zap.Int("max_attempts", activityReviewMaxWindowAttempts),
				zap.Bool("retryable", retryable),
				zap.Bool("reused_frames", reusedPrep),
				zap.Int64("wait_ms", totalWaitMs),
				zap.Int64("extract_ms", extractMs),
				zap.Int64("ai_ms", aiMs),
				zap.Int64("parse_ms", parseMs),
				zap.Int64("backoff_ms", delay.Milliseconds()),
				zap.Int("raw_len", len(raw)),
				zap.String("raw_snippet", truncateActivityReviewRawSnippet(raw, activityReviewRawSnippetMaxRunes)),
				zap.Error(parseErr),
			)
			if !retryable {
				return w.markActivityReviewWindowFailed(ctx, p, slot.Key, workerToken, "parse", parseErr.Error())
			}
			nextAt := time.Now().UTC().Add(delay)
			if err := w.recordActivityReviewWindowBackoff(ctx, p, slot.Key, workerToken, "parse", parseErr.Error(), nextAt); err != nil {
				if errors.Is(err, errActivityWindowLeaseLost) || errors.Is(err, errActivitySourceSuperseded) {
					return nil
				}
				return err
			}
			if err := w.sleepActivityReview(ctx, delay); err != nil {
				return err
			}
			continue
		}

		w.logger.Info("activity review window",
			zap.String("session_id", p.SessionID),
			zap.String("window_key", slot.Key),
			zap.Uint("chunk_id", firstChunkID),
			zap.Int("batch_chunks", len(slot.Indices)),
			zap.Float64("win_start", slot.WinStart),
			zap.Float64("win_end", slot.WinEnd),
			zap.Float64("core_start", slot.CoreStart),
			zap.Float64("core_end", slot.CoreEnd),
			zap.Int("attempt", attemptNum),
			zap.Bool("reused_frames", reusedPrep),
			zap.Int64("wait_ms", totalWaitMs),
			zap.Int64("extract_ms", extractMs),
			zap.Int64("ai_ms", aiMs),
			zap.Int64("parse_ms", parseMs),
			zap.Bool("failed", false),
		)

		if err := w.saveActivityReviewWindowSuccess(ctx, p, slot.Key, workerToken, chunkReviews); err != nil {
			if errors.Is(err, errActivityWindowLeaseLost) || errors.Is(err, errActivitySourceSuperseded) {
				return nil
			}
			return err
		}
		return nil
	}
}

func (w *Worker) updateActivityReviewLedgerTx(
	ctx context.Context,
	p activityReviewPayload,
	mutate func(tx *gorm.DB, session *db.Session, rows []db.ChunkAnalysisResult, stored *activity.Summary, ledger *activityReviewWindowLedger) (persistSummary bool, summaryState string, err error),
) error {
	return w.withSessionPublication(ctx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		var session db.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
			First(&session).Error; err != nil {
			return err
		}
		var txRows []db.ChunkAnalysisResult
		if err := tx.Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).Find(&txRows).Error; err != nil {
			return err
		}
		rows := activity.CanonicalChunks(txRows)
		if activity.SourceVersion(rows) != p.SourceVersion {
			return errActivitySourceSuperseded
		}
		var stored activity.Summary
		_ = json.Unmarshal(session.ActivitySummary, &stored)
		currentGeneration, _ := strconv.ParseInt(stored.MediaGeneration, 10, 64)
		if stored.SourceVersion == p.SourceVersion && currentGeneration > p.Generation {
			return errActivitySourceSuperseded
		}

		var ledger activityReviewWindowLedger
		if len(session.ActivityReviewAttempts) == 0 ||
			json.Unmarshal(session.ActivityReviewAttempts, &ledger) != nil ||
			ledger.SourceVersion != p.SourceVersion ||
			ledger.MediaGeneration != p.Generation ||
			ledger.ReviewVersion != activity.Version {
			return errActivitySourceSuperseded
		}
		if ledger.RunSeq > p.RunSeq {
			return errActivitySourceSuperseded
		}

		persistSummary, summaryState, err := mutate(tx, &session, rows, &stored, &ledger)
		if err != nil {
			return err
		}

		rawLedger, err := json.Marshal(ledger)
		if err != nil {
			return err
		}
		updates := map[string]any{
			"activity_review_attempts": db.NullableJSONDocument(rawLedger),
		}
		if persistSummary {
			merged := mergeActivityLedgerIntoSummary(rows, &stored, p, &ledger, summaryState)
			rawSummary, mErr := json.Marshal(merged)
			if mErr != nil {
				return mErr
			}
			updates["activity_summary"] = db.JSONDocument(rawSummary)
			updates["activity_summary_cache_version"] = activity.SummaryCacheVersion
		}
		return tx.Model(&session).Updates(updates).Error
	})
}

func findActivityReviewWindowByKey(ledger *activityReviewWindowLedger, key string) *activityReviewWindowSlot {
	for i := range ledger.Windows {
		if ledger.Windows[i].Key == key {
			return &ledger.Windows[i]
		}
	}
	return nil
}

func (w *Worker) reserveActivityReviewWindowAttempt(ctx context.Context, p activityReviewPayload, windowKey, workerToken string) (int, error) {
	return w.reserveActivityReviewWindowAttemptWithLease(ctx, p, windowKey, workerToken, activityReviewLeaseDuration)
}

func (w *Worker) reserveActivityReviewWindowAttemptWithLease(ctx context.Context, p activityReviewPayload, windowKey, workerToken string, leaseDuration time.Duration) (int, error) {
	if leaseDuration <= 0 {
		leaseDuration = activityReviewLeaseDuration
	}
	var attempt int
	err := w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, stored *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		slot := findActivityReviewWindowByKey(ledger, windowKey)
		if slot == nil || slot.State != "pending" || slot.LeaseToken != workerToken {
			return false, "", errActivityWindowLeaseLost
		}
		if slot.ReservedAttempts >= activityReviewMaxWindowAttempts {
			slot.State = "failed"
			slot.LeaseToken = ""
			slot.LeaseExpiresAt = nil
			slot.ChunkReviews = failedActivityWindowReviews(slot.ChunkIDs)
			state := stored.ReviewState
			if state == "" {
				state = "running"
			}
			return true, state, nil
		}
		slot.ReservedAttempts++
		attempt = slot.ReservedAttempts
		exp := time.Now().UTC().Add(leaseDuration)
		slot.LeaseExpiresAt = &exp
		slot.NextAttemptAt = nil
		return false, "", nil
	})
	if err != nil {
		return 0, err
	}
	if attempt == 0 {
		return 0, errActivityWindowExhausted
	}
	return attempt, nil
}

func (w *Worker) recordActivityReviewWindowBackoff(
	ctx context.Context,
	p activityReviewPayload,
	windowKey, workerToken, stage, errMsg string,
	nextAttemptAt time.Time,
) error {
	return w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, _ *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		slot := findActivityReviewWindowByKey(ledger, windowKey)
		if slot == nil || slot.State != "pending" || slot.LeaseToken != workerToken {
			return false, "", errActivityWindowLeaseLost
		}
		exp := nextAttemptAt.Add(activityReviewLeaseDuration)
		slot.LeaseExpiresAt = &exp
		slot.NextAttemptAt = &nextAttemptAt
		slot.BatchJobName = ""
		slot.SyncOnly = true
		slot.LastStage = stage
		slot.LastError = truncateActivityReviewError(errMsg)
		return false, "", nil
	})
}

func (w *Worker) saveActivityReviewWindowSuccess(
	ctx context.Context,
	p activityReviewPayload,
	windowKey, workerToken string,
	chunkReviews []activity.ReviewedChunk,
) error {
	return w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, stored *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		slot := findActivityReviewWindowByKey(ledger, windowKey)
		if slot == nil || slot.State != "pending" || slot.LeaseToken != workerToken {
			return false, "", errActivityWindowLeaseLost
		}
		slot.State = "completed"
		slot.ChunkReviews = chunkReviews
		slot.LeaseToken = ""
		slot.LeaseExpiresAt = nil
		slot.NextAttemptAt = nil
		slot.BatchJobName = ""
		slot.SyncOnly = false
		slot.LastStage = ""
		slot.LastError = ""
		state := stored.ReviewState
		if state == "" || state == "queued" {
			state = "running"
		}
		return true, state, nil
	})
}

func (w *Worker) markActivityReviewWindowFailed(
	ctx context.Context,
	p activityReviewPayload,
	windowKey, workerToken, stage, errMsg string,
) error {
	err := w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, stored *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		slot := findActivityReviewWindowByKey(ledger, windowKey)
		if slot == nil || slot.State != "pending" || slot.LeaseToken != workerToken {
			return false, "", errActivityWindowLeaseLost
		}
		slot.State = "failed"
		slot.ChunkReviews = failedActivityWindowReviews(slot.ChunkIDs)
		slot.LeaseToken = ""
		slot.LeaseExpiresAt = nil
		slot.NextAttemptAt = nil
		slot.BatchJobName = ""
		slot.SyncOnly = false
		slot.LastStage = stage
		slot.LastError = truncateActivityReviewError(errMsg)
		state := stored.ReviewState
		if state == "" || state == "queued" {
			state = "running"
		}
		return true, state, nil
	})
	if errors.Is(err, errActivityWindowLeaseLost) || errors.Is(err, errActivitySourceSuperseded) {
		return nil
	}
	return err
}

func (w *Worker) failOverlongActivityReviewWindows(ctx context.Context, p activityReviewPayload, workerToken string) error {
	err := w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, _ *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		for i := range ledger.Windows {
			slot := &ledger.Windows[i]
			if slot.State == "completed" {
				continue
			}
			if slot.LeaseToken == workerToken || slot.State == "pending" {
				slot.State = "failed"
				slot.ChunkReviews = failedActivityWindowReviews(slot.ChunkIDs)
				slot.LeaseToken = ""
				slot.LeaseExpiresAt = nil
				slot.NextAttemptAt = nil
				slot.BatchJobName = ""
				slot.SyncOnly = false
				slot.LastStage = "duration_exceeded"
			}
		}
		return true, "partial", nil
	})
	if errors.Is(err, errActivitySourceSuperseded) {
		return nil
	}
	return err
}

func (w *Worker) finalizeActivityReviewLedger(ctx context.Context, p activityReviewPayload, workerToken string) error {
	return w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, rows []db.ChunkAnalysisResult, stored *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		now := time.Now().UTC()
		hasPending := false
		hasFailed := false
		for i := range ledger.Windows {
			slot := &ledger.Windows[i]
			if slot.State == "pending" && slot.BatchJobName != "" {
				if slot.LeaseToken == workerToken {
					slot.LeaseToken = ""
					slot.LeaseExpiresAt = nil
				}
				hasPending = true
				continue
			}
			if slot.State == "pending" && slot.LeaseToken == workerToken {
				if slot.ReservedAttempts >= activityReviewMaxWindowAttempts {
					slot.State = "failed"
					slot.ChunkReviews = failedActivityWindowReviews(slot.ChunkIDs)
				}
				slot.LeaseToken = ""
				slot.LeaseExpiresAt = nil
			}
			if slot.State == "pending" {
				if slot.ReservedAttempts >= activityReviewMaxWindowAttempts && (slot.LeaseExpiresAt == nil || !slot.LeaseExpiresAt.After(now)) {
					slot.State = "failed"
					slot.ChunkReviews = failedActivityWindowReviews(slot.ChunkIDs)
					slot.LeaseToken = ""
					slot.LeaseExpiresAt = nil
				} else {
					hasPending = true
				}
			}
			if slot.State == "failed" {
				hasFailed = true
			}
		}
		if hasPending {
			return true, "running", nil
		}
		provisional := mergeActivityLedgerIntoSummary(rows, stored, p, ledger, "completed")
		if hasFailed || len(provisional.Unassessed) > 0 {
			return true, "partial", nil
		}
		return true, "completed", nil
	})
}

func (w *Worker) nextActivityReviewBatchPollDelay(pollCount int, submittedAt time.Time) time.Duration {
	var delay time.Duration
	customHook := w != nil && w.activityReviewBatchPollDelay != nil
	if customHook {
		delay = w.activityReviewBatchPollDelay(pollCount)
	} else {
		switch {
		case pollCount <= 0:
			delay = 15 * time.Second
		case pollCount == 1:
			delay = 30 * time.Second
		case pollCount == 2:
			delay = 45 * time.Second
		default:
			delay = 60 * time.Second
		}
	}
	remaining := w.geminiBatchTimeout() - time.Since(submittedAt)
	if remaining > 0 && remaining < delay && !(customHook && delay < time.Second) {
		delay = remaining
		if delay < time.Second {
			delay = time.Second
		}
	}
	if delay <= 0 {
		delay = time.Second
	}
	return delay
}

func earlierActivityReviewPoll(current, candidate time.Time) time.Time {
	if current.IsZero() || candidate.Before(current) {
		return candidate
	}
	return current
}

type activityReviewPoll struct {
	seq       int
	at        time.Time
	attempted bool
}

// A failed transaction can return either zero or a rolled-back sequence.
// Keep the last committed deadline and sequence together for recovery.
func (poll *activityReviewPoll) recordReservation(seq int, at time.Time, err error) error {
	if err == nil {
		*poll = activityReviewPoll{seq: seq, at: at}
	}
	return err
}

func (poll activityReviewPoll) shouldRecover(ctx context.Context, taskErr error) bool {
	if poll.seq == 0 || poll.attempted || taskErr == nil ||
		errors.Is(taskErr, db.ErrSessionWorkCancelled) || errors.Is(context.Cause(ctx), db.ErrSessionWorkCancelled) ||
		errors.Is(taskErr, errActivitySourceSuperseded) {
		return false
	}
	// An automatic retry will poll every pending batch itself.
	return errors.Is(taskErr, asynq.SkipRetry) || getRetryCount(ctx) >= getMaxRetry(ctx, 2)
}

func reserveActivityReviewPoll(ledger *activityReviewWindowLedger, nextPollAt time.Time) int {
	ledger.BatchPollSeq++
	// Other jobs in this delivery may have consumed the original delay.
	if now := time.Now().UTC(); nextPollAt.Before(now) {
		nextPollAt = now
	}
	ledger.NextPollAt = &nextPollAt
	ledger.PollEnqueueStatus = activity.ReviewEnqueueReserved
	return ledger.BatchPollSeq
}

// Some queues report zero or the current time even for a future task.
func activityReviewPollDispatchTime(requested time.Time, info *asynq.TaskInfo) time.Time {
	if info != nil && info.NextProcessAt.After(requested) {
		return info.NextProcessAt.UTC()
	}
	return requested
}

func (w *Worker) enqueueActivityReviewBatchPoll(ctx context.Context, p activityReviewPayload, pollSeq int, nextPollAt time.Time) error {
	return w.dispatchActivityReviewPoll(ctx, p, &activityReviewPoll{seq: pollSeq, at: nextPollAt})
}

func (w *Worker) dispatchActivityReviewPoll(ctx context.Context, p activityReviewPayload, poll *activityReviewPoll) error {
	if w == nil || w.QueueClient == nil || poll.seq == 0 || poll.attempted {
		return nil
	}
	if err := checkSessionWork(ctx); err != nil {
		return err
	}
	cloudPoll := w.routesActivityReviewToCloudTasks()
	maxRetry := 2
	if cloudPoll {
		maxRetry = 0
	}
	task, err := NewActivityReviewTask(p, maxRetry)
	if err != nil {
		return err
	}
	taskID := ActivityReviewPollTaskID(p.ProfileID, p.SessionID, p.SourceVersion, p.Generation, p.RunSeq, poll.seq)
	nextPollAt := poll.at
	if now := time.Now().UTC(); nextPollAt.Before(now) {
		nextPollAt = now
	}
	poll.attempted = true
	info, enqErr := recordingBaseQueue(w.QueueClient).Enqueue(task, asynq.ProcessAt(nextPollAt), asynq.TaskID(taskID))
	if enqErr == nil {
		nextPollAt = activityReviewPollDispatchTime(nextPollAt, info)
	}

	if recErr := w.recordActivityReviewPollEnqueueResult(ctx, p, poll.seq, nextPollAt, enqErr); recErr != nil {
		if errors.Is(recErr, db.ErrSessionWorkCancelled) {
			return recErr
		}
		if w.logger != nil && !errors.Is(recErr, errActivitySourceSuperseded) {
			w.logger.Warn("failed to record activity review poll enqueue result",
				zap.String("session_id", p.SessionID),
				zap.Int("run_seq", p.RunSeq),
				zap.Int("poll_seq", poll.seq),
				zap.Error(recErr))
		}
	}

	// The poll reservation and NextPollAt were committed before dispatch. A lost
	// CreateTask response leaves that poll pending until delivery or manual resume.
	if errors.Is(enqErr, asynq.ErrTaskIDConflict) || (cloudPoll && IsUncertainEnqueueError(enqErr)) {
		return nil
	}
	return enqErr
}

func (w *Worker) recordActivityReviewPollEnqueueResult(ctx context.Context, p activityReviewPayload, pollSeq int, nextPollAt time.Time, enqErr error) error {
	if w == nil || w.DB == nil {
		return nil
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return w.updateActivityReviewLedgerTx(recordCtx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, _ *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		if ledger.BatchPollSeq != pollSeq || ledger.PollEnqueueStatus != activity.ReviewEnqueueReserved {
			return false, "", errActivitySourceSuperseded
		}
		np := nextPollAt
		switch {
		case enqErr == nil || errors.Is(enqErr, asynq.ErrTaskIDConflict):
			ledger.PollEnqueueStatus = activity.ReviewEnqueueDispatched
			ledger.NextPollAt = &np
			ledger.LastEnqueueError = ""
		case IsUncertainEnqueueError(enqErr):
			ledger.PollEnqueueStatus = activity.ReviewEnqueueUncertain
			ledger.NextPollAt = &np
			ledger.LastEnqueueError = truncateActivityReviewError(enqErr.Error())
		default:
			ledger.PollEnqueueStatus = activity.ReviewEnqueueFailed
			ledger.NextPollAt = &np
			ledger.LastEnqueueError = truncateActivityReviewError(enqErr.Error())
		}
		return false, "", nil
	})
}

func (w *Worker) hasActiveReservedActivityReviewPoll(ctx context.Context, p activityReviewPayload, pollSeq int) bool {
	if w == nil || w.DB == nil || pollSeq <= 0 {
		return false
	}
	var session db.Session
	if err := w.DB.WithContext(ctx).
		Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
		First(&session).Error; err != nil {
		return false
	}
	ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
	if !ok ||
		ledger.SourceVersion != p.SourceVersion ||
		ledger.MediaGeneration != p.Generation ||
		ledger.ReviewVersion != activity.Version {
		return false
	}
	return ledger.RunSeq == p.RunSeq &&
		ledger.BatchPollSeq == pollSeq &&
		ledger.PollEnqueueStatus == activity.ReviewEnqueueReserved
}

func (w *Worker) recordActivityReviewBatchSubmitted(ctx context.Context, p activityReviewPayload, workerToken string, job activityReviewBatchJob, nextPollAt time.Time, poll *activityReviewPoll) error {
	var pollSeq int
	err := w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, stored *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		keySet := make(map[string]bool, len(job.WindowKeys))
		for _, wk := range job.WindowKeys {
			keySet[wk] = true
		}
		for i := range ledger.Windows {
			slot := &ledger.Windows[i]
			if keySet[slot.Key] && slot.State == "pending" && slot.LeaseToken == workerToken {
				slot.BatchJobName = job.JobName
				slot.LeaseToken = ""
				slot.LeaseExpiresAt = nil
				slot.NextAttemptAt = nil
			}
		}
		ledger.BatchJobs = append(ledger.BatchJobs, job)
		pollSeq = reserveActivityReviewPoll(ledger, nextPollAt)
		nextPollAt = *ledger.NextPollAt
		state := stored.ReviewState
		if state == "" || state == "queued" {
			state = "running"
		}
		return true, state, nil
	})
	return poll.recordReservation(pollSeq, nextPollAt, err)
}

func (w *Worker) recordActivityReviewBatchPolled(ctx context.Context, p activityReviewPayload, workerToken string, polledJobs []activityReviewBatchJob, nextPollAt time.Time, poll *activityReviewPoll) error {
	var pollSeq int
	err := w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, _ *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		byName := make(map[string]activityReviewBatchJob, len(polledJobs))
		for _, j := range polledJobs {
			byName[j.JobName] = j
		}
		for i := range ledger.BatchJobs {
			if updated, ok := byName[ledger.BatchJobs[i].JobName]; ok {
				ledger.BatchJobs[i].PollCount = updated.PollCount
				ledger.BatchJobs[i].LastPolledAt = updated.LastPolledAt
			}
		}
		for i := range ledger.Windows {
			slot := &ledger.Windows[i]
			if slot.State == "pending" && slot.LeaseToken == workerToken {
				if _, ok := byName[slot.BatchJobName]; ok {
					slot.LeaseToken = ""
					slot.LeaseExpiresAt = nil
				}
			}
		}
		pollSeq = reserveActivityReviewPoll(ledger, nextPollAt)
		nextPollAt = *ledger.NextPollAt
		return false, "", nil
	})
	return poll.recordReservation(pollSeq, nextPollAt, err)
}

func (w *Worker) markActivityReviewWindowsSyncOnly(ctx context.Context, p activityReviewPayload, workerToken string, windowKeys []string) error {
	if len(windowKeys) == 0 {
		return nil
	}
	keySet := make(map[string]bool, len(windowKeys))
	for _, wk := range windowKeys {
		keySet[wk] = true
	}
	return w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, _ *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		for i := range ledger.Windows {
			slot := &ledger.Windows[i]
			if slot.State == "pending" && keySet[slot.Key] && slot.LeaseToken == workerToken {
				slot.SyncOnly = true
				slot.BatchJobName = ""
			}
		}
		return false, "", nil
	})
}

// isTerminalBatchCancelError reports whether a CancelBatchJob result proves
// the remote batch job no longer exists and can safely be dropped from
// pending cancellation tracking. Auth/permission/precondition/rate/server
// errors (such as 400, 401, 403, 408, 409, 429, 5xx) do NOT prove the remote
// job ended and must retain the job ID for retry.
func isTerminalBatchCancelError(err error) bool {
	if err == nil {
		return true
	}
	code, hasCode := gemini.HTTPStatusCode(err)
	return hasCode && (code == http.StatusNotFound || code == http.StatusGone)
}

func (w *Worker) appendPendingCancelBatchJob(ctx context.Context, p activityReviewPayload, jobName string) {
	trimmed := strings.TrimSpace(jobName)
	if w == nil || w.DB == nil || trimmed == "" || p.ProfileID == 0 || strings.TrimSpace(p.SessionID) == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	if txErr := w.DB.WithContext(cleanupCtx).Transaction(func(tx *gorm.DB) error {
		var locked db.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
			First(&locked).Error; err != nil {
			return err
		}
		if len(locked.ActivityReviewAttempts) == 0 {
			return nil
		}
		var currentLedger activityReviewWindowLedger
		if err := json.Unmarshal(locked.ActivityReviewAttempts, &currentLedger); err != nil {
			return nil
		}
		currentLedger.PendingCancelJobs = appendUniqueStrings(currentLedger.PendingCancelJobs, trimmed)
		rawLedger, err := json.Marshal(currentLedger)
		if err != nil {
			return err
		}
		return tx.Model(&locked).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
	}); txErr != nil && w.logger != nil {
		w.logger.Warn("failed to persist uncancelled activity review batch job ID",
			zap.String("session_id", p.SessionID),
			zap.String("job_name", trimmed),
			zap.Error(txErr))
	}
}

func (w *Worker) schedulePendingBatchCancelCleanup(ctx context.Context, p activityReviewPayload) error {
	if w == nil || w.DB == nil || w.QueueClient == nil || p.ProfileID == 0 || strings.TrimSpace(p.SessionID) == "" {
		return nil
	}
	delay := w.nextActivityReviewBatchPollDelay(0, time.Now().UTC())
	nextPollAt := time.Now().UTC().Add(delay)
	var pollSeq int
	txErr := w.withSessionPublication(ctx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		var locked db.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
			First(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if len(locked.ActivityReviewAttempts) == 0 {
			return nil
		}
		var currentLedger activityReviewWindowLedger
		if err := json.Unmarshal(locked.ActivityReviewAttempts, &currentLedger); err != nil {
			return nil
		}
		if currentLedger.SourceVersion != p.SourceVersion ||
			currentLedger.MediaGeneration != p.Generation ||
			currentLedger.ReviewVersion != activity.Version ||
			currentLedger.RunSeq > p.RunSeq ||
			len(currentLedger.PendingCancelJobs) == 0 {
			return nil
		}
		pollSeq = reserveActivityReviewPoll(&currentLedger, nextPollAt)
		rawLedger, err := json.Marshal(currentLedger)
		if err != nil {
			return err
		}
		return tx.Model(&locked).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
	})
	if txErr != nil {
		if errors.Is(txErr, db.ErrSessionWorkCancelled) {
			return txErr
		}
		return fmt.Errorf("reserve activity review poll seq for pending batch cancellation: %w", txErr)
	}
	if pollSeq <= 0 {
		return nil
	}
	if enqErr := w.enqueueActivityReviewBatchPoll(ctx, p, pollSeq, nextPollAt); enqErr != nil {
		if errors.Is(enqErr, db.ErrSessionWorkCancelled) {
			return enqErr
		}
		return fmt.Errorf("enqueue delayed cleanup task for pending batch cancellation: %w", enqErr)
	}
	return nil
}

func (w *Worker) drainPendingCancelBatchJobs(ctx context.Context, p activityReviewPayload, jobNames []string) error {
	uniqueNames := appendUniqueStrings(nil, jobNames...)
	if len(uniqueNames) == 0 || w == nil || w.DB == nil || p.ProfileID == 0 || strings.TrimSpace(p.SessionID) == "" {
		return nil
	}
	poller, ok := w.activityReviewBatchPoller()
	if !ok {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	resolved := make(map[string]bool, len(uniqueNames))
	var firstTransientErr error
	for _, name := range uniqueNames {
		if cancelErr := poller.CancelBatchJob(cleanupCtx, name); cancelErr != nil {
			if isTerminalBatchCancelError(cancelErr) {
				resolved[name] = true
				continue
			}
			w.logger.Warn("failed to cancel superseded activity review batch job; retaining job ID for retry",
				zap.String("session_id", p.SessionID),
				zap.String("job_name", name),
				zap.Error(cancelErr))
			if firstTransientErr == nil {
				firstTransientErr = cancelErr
			}
			continue
		}
		resolved[name] = true
	}

	if len(resolved) > 0 {
		if txErr := w.DB.WithContext(cleanupCtx).Transaction(func(tx *gorm.DB) error {
			var locked db.Session
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
				First(&locked).Error; err != nil {
				return err
			}
			if len(locked.ActivityReviewAttempts) == 0 {
				return nil
			}
			var currentLedger activityReviewWindowLedger
			if err := json.Unmarshal(locked.ActivityReviewAttempts, &currentLedger); err != nil {
				return nil
			}
			keptPending := make([]string, 0, len(currentLedger.PendingCancelJobs))
			for _, jName := range currentLedger.PendingCancelJobs {
				trimmed := strings.TrimSpace(jName)
				if trimmed == "" || resolved[trimmed] {
					continue
				}
				keptPending = append(keptPending, trimmed)
			}
			currentLedger.PendingCancelJobs = keptPending
			rawLedger, err := json.Marshal(currentLedger)
			if err != nil {
				return err
			}
			return tx.Model(&locked).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
		}); txErr != nil && firstTransientErr == nil {
			firstTransientErr = txErr
		}
	}

	return firstTransientErr
}

func (w *Worker) cancelActivityReviewBatchJobs(ctx context.Context, p activityReviewPayload) error {
	if w == nil || w.DB == nil || p.ProfileID == 0 || strings.TrimSpace(p.SessionID) == "" {
		return nil
	}
	poller, ok := w.activityReviewBatchPoller()
	if !ok {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	var session db.Session
	if err := w.DB.WithContext(cleanupCtx).
		Select("id, activity_review_attempts").
		Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
		First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if len(session.ActivityReviewAttempts) == 0 {
		return nil
	}
	var ledger activityReviewWindowLedger
	if err := json.Unmarshal(session.ActivityReviewAttempts, &ledger); err != nil {
		return nil
	}
	allJobNames := appendUniqueStrings(ledger.PendingCancelJobs, batchJobNames(ledger.BatchJobs)...)
	if len(allJobNames) == 0 {
		return nil
	}

	resolved := make(map[string]bool, len(allJobNames))
	var firstTransientErr error
	for _, name := range allJobNames {
		if cancelErr := poller.CancelBatchJob(cleanupCtx, name); cancelErr != nil {
			if isTerminalBatchCancelError(cancelErr) {
				resolved[name] = true
				continue
			}
			w.logger.Warn("failed to cancel archived activity review batch job; retaining job ID for retry",
				zap.String("session_id", p.SessionID),
				zap.String("job_name", name),
				zap.Error(cancelErr))
			if firstTransientErr == nil {
				firstTransientErr = cancelErr
			}
			continue
		}
		resolved[name] = true
	}

	if len(resolved) > 0 {
		if txErr := w.DB.WithContext(cleanupCtx).Transaction(func(tx *gorm.DB) error {
			var locked db.Session
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
				First(&locked).Error; err != nil {
				return err
			}
			if len(locked.ActivityReviewAttempts) == 0 {
				return nil
			}
			var currentLedger activityReviewWindowLedger
			if err := json.Unmarshal(locked.ActivityReviewAttempts, &currentLedger); err != nil {
				return nil
			}
			kept := make([]activityReviewBatchJob, 0, len(currentLedger.BatchJobs))
			for _, j := range currentLedger.BatchJobs {
				name := strings.TrimSpace(j.JobName)
				if name == "" || resolved[name] {
					continue
				}
				kept = append(kept, j)
			}
			currentLedger.BatchJobs = kept
			keptPending := make([]string, 0, len(currentLedger.PendingCancelJobs))
			for _, jName := range currentLedger.PendingCancelJobs {
				trimmed := strings.TrimSpace(jName)
				if trimmed == "" || resolved[trimmed] {
					continue
				}
				keptPending = append(keptPending, trimmed)
			}
			currentLedger.PendingCancelJobs = keptPending
			for i := range currentLedger.Windows {
				slot := &currentLedger.Windows[i]
				if slot.State == "pending" && resolved[slot.BatchJobName] {
					slot.BatchJobName = ""
					slot.LeaseToken = ""
					slot.LeaseExpiresAt = nil
				}
			}
			rawLedger, err := json.Marshal(currentLedger)
			if err != nil {
				return err
			}
			return tx.Model(&locked).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
		}); txErr != nil && firstTransientErr == nil {
			firstTransientErr = txErr
		}
	}

	return firstTransientErr
}

func (w *Worker) removeActivityReviewBatchJob(ctx context.Context, p activityReviewPayload, workerToken, jobName string, clearWindowJobName, retainForCancel bool) error {
	return w.updateActivityReviewLedgerTx(ctx, p, func(_ *gorm.DB, _ *db.Session, _ []db.ChunkAnalysisResult, _ *activity.Summary, ledger *activityReviewWindowLedger) (bool, string, error) {
		for _, slot := range ledger.Windows {
			if slot.State == "pending" && slot.BatchJobName == jobName && slot.LeaseToken != workerToken {
				// Another delivery reclaimed this job while we were polling.
				return false, "", nil
			}
		}
		kept := make([]activityReviewBatchJob, 0, len(ledger.BatchJobs))
		for _, j := range ledger.BatchJobs {
			if j.JobName != jobName {
				kept = append(kept, j)
			}
		}
		ledger.BatchJobs = kept
		if retainForCancel {
			ledger.PendingCancelJobs = appendUniqueStrings(ledger.PendingCancelJobs, jobName)
		}
		if clearWindowJobName {
			exp := time.Now().UTC().Add(activityReviewLeaseDuration)
			for i := range ledger.Windows {
				slot := &ledger.Windows[i]
				if slot.State == "pending" && slot.BatchJobName == jobName {
					slot.BatchJobName = ""
					slot.SyncOnly = true
					slot.LeaseExpiresAt = &exp
				}
			}
		}
		return false, "", nil
	})
}

func ownsActivityReviewBatchWindow(slot activityReviewWindowSlot, workerToken, jobName string) bool {
	return slot.State == "pending" && slot.LeaseToken == workerToken && slot.BatchJobName == jobName
}

// A partially applied job retains its original positional WindowKeys. Some
// slots may already have detached for synchronous retry in an earlier delivery.
// Clear the binding here as well as in the DB so a slot can only be added once.
func activityReviewFallbackIndices(windows []activityReviewWindowSlot, job activityReviewBatchJob, workerToken string, retryAt map[string]time.Time) []int {
	var indices []int
	for _, key := range job.WindowKeys {
		nextAt, retry := retryAt[key]
		if retryAt != nil && !retry {
			continue
		}
		for i := range windows {
			slot := &windows[i]
			if slot.Key != key || !ownsActivityReviewBatchWindow(*slot, workerToken, job.JobName) {
				continue
			}
			slot.BatchJobName = ""
			slot.SyncOnly = true
			if retry {
				slot.NextAttemptAt = &nextAt
			}
			indices = append(indices, i)
			break
		}
	}
	return indices
}

func (w *Worker) applyActivityReviewBatchResults(
	ctx context.Context,
	p activityReviewPayload,
	rows []db.ChunkAnalysisResult,
	slotsByKey map[string]activityReviewWindowSlot,
	workerToken, jobName string,
	windowKeys []string,
	attemptNums []int,
	batchResults []gemini.BatchSegmentResult,
) (map[string]time.Time, error) {
	retryNextAt := make(map[string]time.Time)
	for j, res := range batchResults {
		if j >= len(windowKeys) || j >= len(attemptNums) {
			break
		}
		windowKey := windowKeys[j]
		slot, ok := slotsByKey[windowKey]
		if !ok || !ownsActivityReviewBatchWindow(slot, workerToken, jobName) {
			continue
		}
		attemptNum := attemptNums[j]
		reqKey := fmt.Sprintf("activity_review:%d:%s:attempt:%d", p.ProfileID, windowKey, attemptNum)
		w.saveTokenUsageForRequest(p.SessionID, p.ProfileID, "activity:review:batch", reqKey, res.Usage)

		var firstChunkID uint
		if len(slot.ChunkIDs) > 0 {
			firstChunkID = slot.ChunkIDs[0]
		}
		if res.Err != nil {
			if err := checkSessionWork(ctx); err != nil {
				return nil, err
			}
			retryable := isRetryableActivityReviewAIError(ctx, res.Err) && attemptNum < activityReviewMaxWindowAttempts
			if !retryable {
				if err := w.markActivityReviewWindowFailed(ctx, p, windowKey, workerToken, "ai_call", res.Err.Error()); err != nil {
					return nil, err
				}
				continue
			}
			delay := activityReviewRetryDelay(attemptNum, res.Err)
			nextAt := time.Now().UTC().Add(delay)
			if err := w.recordActivityReviewWindowBackoff(ctx, p, windowKey, workerToken, "ai_call", res.Err.Error(), nextAt); err != nil {
				if errors.Is(err, errActivityWindowLeaseLost) || errors.Is(err, errActivitySourceSuperseded) {
					continue
				}
				return nil, err
			}
			retryNextAt[windowKey] = nextAt
			continue
		}

		chunkReviews, parseErr := parseAndOwnActivityReviewWindow(res.Analysis, slot, rows)
		if parseErr != nil {
			if err := checkSessionWork(ctx); err != nil {
				return nil, err
			}
			retryable := isRetryableActivityReviewParseAttempt(ctx, attemptNum)
			w.logger.Warn("activity review batch window attempt failed",
				zap.String("session_id", p.SessionID),
				zap.String("window_key", windowKey),
				zap.Uint("chunk_id", firstChunkID),
				zap.String("stage", "parse"),
				zap.Int("attempt", attemptNum),
				zap.Int("max_attempts", activityReviewMaxWindowAttempts),
				zap.Bool("retryable", retryable),
				zap.Int("raw_len", len(res.Analysis)),
				zap.String("raw_snippet", truncateActivityReviewRawSnippet(res.Analysis, activityReviewRawSnippetMaxRunes)),
				zap.Error(parseErr))
			if !retryable {
				if err := w.markActivityReviewWindowFailed(ctx, p, windowKey, workerToken, "parse", parseErr.Error()); err != nil {
					return nil, err
				}
				continue
			}
			nextAt := time.Now().UTC().Add(activityReviewParseRetryDelay)
			if err := w.recordActivityReviewWindowBackoff(ctx, p, windowKey, workerToken, "parse", parseErr.Error(), nextAt); err != nil {
				if errors.Is(err, errActivityWindowLeaseLost) || errors.Is(err, errActivitySourceSuperseded) {
					continue
				}
				return nil, err
			}
			retryNextAt[windowKey] = nextAt
			continue
		}
		if err := w.saveActivityReviewWindowSuccess(ctx, p, windowKey, workerToken, chunkReviews); err != nil {
			if errors.Is(err, errActivityWindowLeaseLost) || errors.Is(err, errActivitySourceSuperseded) {
				continue
			}
			return nil, err
		}
	}
	return retryNextAt, nil
}

func (w *Worker) releaseActivityReviewWorkerLeases(ctx context.Context, p activityReviewPayload, workerToken string) error {
	if w.DB == nil {
		return nil
	}
	return w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var session db.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
			First(&session).Error; err != nil {
			return nil
		}
		var ledger activityReviewWindowLedger
		if len(session.ActivityReviewAttempts) == 0 ||
			json.Unmarshal(session.ActivityReviewAttempts, &ledger) != nil ||
			ledger.SourceVersion != p.SourceVersion ||
			ledger.MediaGeneration != p.Generation {
			return nil
		}
		changed := false
		for i := range ledger.Windows {
			slot := &ledger.Windows[i]
			if slot.LeaseToken == workerToken {
				slot.LeaseToken = ""
				slot.LeaseExpiresAt = nil
				changed = true
			}
		}
		if !changed {
			return nil
		}
		rawLedger, err := json.Marshal(ledger)
		if err != nil {
			return nil
		}
		return tx.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error
	})
}

func (w *Worker) recordActivityReviewExecutionFailure(ctx context.Context, p activityReviewPayload, workerToken, errMsg string) error {
	if w == nil || w.DB == nil {
		return nil
	}
	return w.withSessionPublication(ctx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		var session db.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
			First(&session).Error; err != nil {
			return err
		}
		var txRows []db.ChunkAnalysisResult
		if err := tx.Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).Find(&txRows).Error; err != nil {
			return err
		}
		rows := activity.CanonicalChunks(txRows)
		if activity.SourceVersion(rows) != p.SourceVersion {
			return nil
		}
		var stored activity.Summary
		_ = json.Unmarshal(session.ActivitySummary, &stored)
		currentGeneration, _ := strconv.ParseInt(stored.MediaGeneration, 10, 64)
		if stored.SourceVersion == p.SourceVersion && currentGeneration > p.Generation {
			return nil
		}
		ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		if !ok ||
			ledger.SourceVersion != p.SourceVersion ||
			ledger.MediaGeneration != p.Generation ||
			ledger.ReviewVersion != activity.Version {
			return nil
		}
		if ledger.RunSeq != p.RunSeq {
			return nil
		}
		for i := range ledger.Windows {
			slot := &ledger.Windows[i]
			if slot.LeaseToken == workerToken {
				slot.LeaseToken = ""
				slot.LeaseExpiresAt = nil
			}
		}
		ledger.LastEnqueueError = truncateActivityReviewError(errMsg)

		rawLedger, err := json.Marshal(ledger)
		if err != nil {
			return err
		}
		updates := map[string]any{
			"activity_review_attempts": db.NullableJSONDocument(rawLedger),
		}
		if stored.ReviewState != "completed" && stored.ReviewState != "partial" && stored.ReviewState != "disabled" {
			summaryState := "failed"
			if ledger.PollEnqueueStatus == activity.ReviewEnqueueFailed ||
				(ledger.NextPollAt != nil && (ledger.PollEnqueueStatus == activity.ReviewEnqueueDispatched ||
					ledger.PollEnqueueStatus == activity.ReviewEnqueueUncertain)) {
				summaryState = "running"
			}
			var merged activity.Summary
			if ledger.Planned || len(ledger.Windows) > 0 || len(ledger.AutoReviews) > 0 {
				merged = mergeActivityLedgerIntoSummary(rows, &stored, p, &ledger, summaryState)
			} else {
				stored.MediaGeneration = strconv.FormatInt(p.Generation, 10)
				stored.ReviewState = summaryState
				merged = activity.Build(rows, &stored)
			}
			if rawSummary, mErr := json.Marshal(merged); mErr == nil {
				updates["activity_summary"] = db.JSONDocument(rawSummary)
				updates["activity_summary_cache_version"] = activity.SummaryCacheVersion
			}
		}
		return tx.Model(&session).Updates(updates).Error
	})
}

func truncateActivityReviewError(msg string) string {
	trimmed := strings.TrimSpace(msg)
	if len(trimmed) <= 512 {
		return trimmed
	}
	return trimmed[:512]
}
