package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/worker"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	errResumeSessionNotFound  = errors.New("session not found")
	errResumeOverlong         = errors.New("activity review overlong")
	errResumeNotResumable     = errors.New("activity review not resumable")
	errResumeMediaMissing     = errors.New("activity media unavailable")
	errCheckReviewTask        = errors.New("check current activity review delivery")
	errReviewQueueUnavailable = errors.New("activity review queue status unavailable")
)

type resumeActivityReviewBody struct {
	ProfileID uint `json:"profile_id"`
}

func appendUniqueNonEmptyStrings(existing []string, extra ...string) []string {
	seen := make(map[string]bool, len(existing)+len(extra))
	out := make([]string, 0, len(existing)+len(extra))
	for _, s := range existing {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	for _, s := range extra {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	return out
}

func ledgerBatchJobNames(jobs []activity.ReviewBatchJob) []string {
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		if trimmed := strings.TrimSpace(j.JobName); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func truncateActivityEnqueueErr(msg string) string {
	trimmed := strings.TrimSpace(msg)
	if len(trimmed) <= 512 {
		return trimmed
	}
	return trimmed[:512]
}

type activityReviewTaskCheck struct {
	queue     *worker.RoutingQueueClient
	initialID string
	pollID    string
}

// Set local eligibility first. Only a timed-out Cloud Tasks delivery needs an
// external read before the API can offer or reserve another run.
func (ctl *Controller) prepareActivityResumeCheck(summary *activity.Summary, session *db.Session, blocked bool) *activityReviewTaskCheck {
	activity.AttachResumeStatus(summary, session.ActivityReviewAttempts, blocked, time.Now().UTC())
	switch summary.ResumeReason {
	case activity.ResumeReasonQueueTimeout, activity.ResumeReasonPollStalled, activity.ResumeReasonExecutionStalled:
	default:
		return nil
	}
	queue, ok := ctl.queueClient.(*worker.RoutingQueueClient)
	// A queued delivery can outlive a change to the producer's routing flag.
	if !ok || !queue.HasCloudTasksQueue(worker.TypeActivityReview) {
		return nil
	}
	ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
	if !ok || ledger.RunSeq <= 0 || ledger.MediaGeneration <= 0 || ledger.ReviewVersion != activity.Version ||
		ledger.SourceVersion != summary.SourceVersion ||
		(summary.MediaGeneration != "" && summary.MediaGeneration != strconv.FormatInt(ledger.MediaGeneration, 10)) {
		return nil
	}
	check := &activityReviewTaskCheck{
		queue:     queue,
		initialID: worker.ActivityReviewTaskID(session.ProfileID, session.SessionID, ledger.SourceVersion, ledger.MediaGeneration, ledger.RunSeq),
	}
	if summary.ResumeReason != activity.ResumeReasonQueueTimeout && ledger.BatchPollSeq > 0 {
		check.pollID = worker.ActivityReviewPollTaskID(session.ProfileID, session.SessionID, ledger.SourceVersion, ledger.MediaGeneration, ledger.RunSeq, ledger.BatchPollSeq)
	}
	return check
}

func (check *activityReviewTaskCheck) verifyMissing(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, taskID := range []string{check.pollID, check.initialID} {
		if taskID == "" {
			continue
		}
		exists, err := check.queue.CloudTaskExists(ctx, worker.TypeActivityReview, taskID)
		if err != nil {
			return fmt.Errorf("%w: %w", errReviewQueueUnavailable, err)
		}
		if exists {
			return errResumeNotResumable
		}
	}
	return nil
}

func (ctl *Controller) attachActivityResumeStatus(ctx context.Context, summary *activity.Summary, session *db.Session, blocked bool) {
	if check := ctl.prepareActivityResumeCheck(summary, session, blocked); check != nil && check.verifyMissing(ctx) != nil {
		summary.CanResume = false
		summary.ResumeReason = ""
	}
}

// Only project totals onto the response. The cached review and its source
// fingerprint still describe the chunks used for review and manual resume.
func applyWODActivityTotals(summary *activity.Summary, session *db.Session, result *db.AnalysisResult) {
	if !summary.Available || session == nil || session.WorkoutType != worker.WorkoutTypeWOD ||
		!result.IsCompleted() || result.ArchivedAt != nil || result.AutomaticProcessingCancelledAt != nil ||
		result.AnalysisType != db.AnalysisTypeWOD || result.ProfileID != session.ProfileID {
		return
	}
	score, ok := wodeval.Decode(result.SessionScore)
	if !ok || score.EvidenceStatus != "complete" || !wodeval.ValidWindow(score.WODStart) {
		return
	}
	raw := result.WorkoutProgress
	if len(raw) == 0 {
		raw = result.FatigueWorkoutProgress() // History omits the timeline from its JSON.
	}
	progress, err := workoutprogress.Decode(raw)
	if err != nil {
		return
	}
	if totals, complete := progress.ObservedTotals(*score.WODStart.Seconds, *score.WODStart.EndSeconds); complete {
		summary.Movements = totals
		summary.TotalsSource = "workout_progress"
	}
}

// GetActivitySummary returns deterministic counts, never legacy rep estimates.
// @Summary Get observed workout activity
// @Tags analysis
// @Produce json
// @Param session_id path string true "Session ID"
// @Param profile_id query int true "Owned profile ID"
// @Success 200 {object} activity.Summary
// @Router /sessions/{session_id}/activity-summary [get]
func (ctl *Controller) GetActivitySummary(c *gin.Context) {
	sid := sanitizeIdentifier(c.Param("session_id"))
	pid, err := strconv.ParseUint(c.Query("profile_id"), 10, 32)
	if !isValidSessionID(sid) || err != nil || pid == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid session_id and profile_id are required"})
		return
	}
	if !ctl.assertOwnsProfile(c, uint(pid)) || !ctl.assertOwnsSession(c, sid) {
		return
	}
	var session db.Session
	err = ctl.db.WithContext(c.Request.Context()).Where("session_id = ?", sid).First(&session).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "activity summary unavailable"})
		return
	}
	if err == nil && session.ProfileID != uint(pid) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}
	var parent db.AnalysisResult
	isBlocked := false
	if aErr := ctl.db.WithContext(c.Request.Context()).
		Select("id, profile_id, status, analysis_type, session_score, workout_progress, archived_at, automatic_processing_cancelled_at").
		Where("session_id = ? AND profile_id = ?", sid, pid).
		First(&parent).Error; aErr != nil && !errors.Is(aErr, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "activity summary unavailable"})
		return
	} else if aErr == nil && (parent.ArchivedAt != nil || parent.AutomaticProcessingCancelledAt != nil) {
		isBlocked = true
	}
	if !isBlocked {
		var overlongCount int64
		if dErr := ctl.db.WithContext(c.Request.Context()).
			Model(&db.RecordingMediaRun{}).
			Where("profile_id = ? AND session_id = ? AND version = ? AND failed_stage = ?", pid, sid, db.RecordingMediaVersion, "duration").
			Count(&overlongCount).Error; dErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "activity summary unavailable"})
			return
		} else if overlongCount > 0 {
			isBlocked = true
		}
	}

	var rows []db.ChunkAnalysisResult
	if err = ctl.db.WithContext(c.Request.Context()).Where("session_id = ? AND profile_id = ?", sid, pid).Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "activity summary unavailable"})
		return
	}
	var stored activity.Summary
	_ = json.Unmarshal(session.ActivitySummary, &stored)
	summary := activity.Build(rows, &stored)
	ctl.attachActivityResumeStatus(c.Request.Context(), &summary, &session, isBlocked)
	applyWODActivityTotals(&summary, &session, &parent)
	c.JSON(http.StatusOK, summary)
}

// ResumeActivityReview reserves a new activity review run sequence under the profile lock,
// releases the lock before dispatching to Cloud Tasks/Asynq, and records the enqueue result.
func (ctl *Controller) ResumeActivityReview(c *gin.Context) {
	sid := sanitizeIdentifier(c.Param("session_id"))
	var pid uint64
	if rawPID := strings.TrimSpace(c.Query("profile_id")); rawPID != "" {
		parsed, err := strconv.ParseUint(rawPID, 10, 32)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid session_id and profile_id are required"})
			return
		}
		pid = parsed
	} else if c.Request.Body != nil {
		var body resumeActivityReviewBody
		if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid session_id and profile_id are required"})
			return
		}
		pid = uint64(body.ProfileID)
	}
	if !isValidSessionID(sid) || pid == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid session_id and profile_id are required"})
		return
	}
	if !ctl.assertOwnsProfile(c, uint(pid)) || !ctl.assertOwnsSession(c, sid) {
		return
	}
	if ctl.queueClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "task queue unavailable"})
		return
	}

	ctx := c.Request.Context()
	var session db.Session
	if err := ctl.db.WithContext(ctx).Select("profile_id", "session_id").Where("session_id = ?", sid).First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load session"})
		return
	}
	if session.ProfileID != uint(pid) {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}

	object := fmt.Sprintf("videos/%d/%s/merged.mp4", pid, sid)
	var (
		payload          worker.ActivityReviewPayload
		reservedSummary  activity.Summary
		reservedAttempts db.NullableJSONDocument
		conflictSummary  activity.Summary
		lookupSource     string
		objectGeneration int64
		queueCheck       *activityReviewTaskCheck
		checkedAttempts  db.NullableJSONDocument
	)

	reserve := func(tx *gorm.DB) error {
		var blocked int64
		if err := tx.Model(&db.RecordingMediaRun{}).
			Where("profile_id = ? AND session_id = ? AND version = ? AND failed_stage = ?", pid, sid, db.RecordingMediaVersion, "duration").
			Count(&blocked).Error; err != nil {
			return err
		}
		if blocked > 0 {
			return errResumeOverlong
		}

		var locked db.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", pid, sid).
			First(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errResumeSessionNotFound
			}
			return err
		}

		var txRows []db.ChunkAnalysisResult
		if err := tx.Where("profile_id = ? AND session_id = ?", pid, sid).Find(&txRows).Error; err != nil {
			return err
		}
		rows := activity.CanonicalChunks(txRows)

		var stored activity.Summary
		_ = json.Unmarshal(locked.ActivitySummary, &stored)
		summary := activity.Build(rows, &stored)
		currentCheck := ctl.prepareActivityResumeCheck(&summary, &locked, false)
		if !summary.CanResume {
			conflictSummary = summary
			return errResumeNotResumable
		}
		if queueCheck != nil {
			// A 404 for a previous delivery cannot authorize replacing a newer
			// reservation, or one that made progress while we checked the queue.
			if currentCheck == nil || *currentCheck != *queueCheck || !bytes.Equal(checkedAttempts, locked.ActivityReviewAttempts) {
				conflictSummary = summary
				conflictSummary.CanResume = false
				conflictSummary.ResumeReason = ""
				return errResumeNotResumable
			}
		} else if currentCheck != nil {
			queueCheck = currentCheck
			checkedAttempts = locked.ActivityReviewAttempts
			conflictSummary = summary
			conflictSummary.CanResume = false
			conflictSummary.ResumeReason = ""
			return errCheckReviewTask
		}

		existingLedger, hasParsedLedger := activity.ParseReviewLedger(locked.ActivityReviewAttempts)
		effectiveGen, _ := strconv.ParseInt(summary.MediaGeneration, 10, 64)
		if hasParsedLedger && existingLedger.SourceVersion == summary.SourceVersion &&
			existingLedger.ReviewVersion == activity.Version && existingLedger.MediaGeneration > effectiveGen {
			effectiveGen = existingLedger.MediaGeneration
		}
		if effectiveGen <= 0 {
			if objectGeneration <= 0 || lookupSource != summary.SourceVersion {
				lookupSource = summary.SourceVersion
				return errResumeMediaMissing
			}
			effectiveGen = objectGeneration
		}
		matchingLedger := hasParsedLedger &&
			existingLedger.SourceVersion == summary.SourceVersion &&
			existingLedger.MediaGeneration == effectiveGen &&
			existingLedger.ReviewVersion == activity.Version

		runSeq := 1
		if hasParsedLedger && existingLedger.RunSeq >= 1 {
			runSeq = existingLedger.RunSeq + 1
		}

		var nextLedger activity.ReviewWindowLedger
		now := time.Now().UTC()
		if matchingLedger {
			nextLedger = existingLedger
			for i := range nextLedger.Windows {
				win := &nextLedger.Windows[i]
				if win.LeaseExpiresAt != nil && !win.LeaseExpiresAt.After(now) {
					win.LeaseToken = ""
					win.LeaseExpiresAt = nil
				}
			}
		} else {
			var carriedCancel []string
			if hasParsedLedger {
				carriedCancel = appendUniqueNonEmptyStrings(existingLedger.PendingCancelJobs, ledgerBatchJobNames(existingLedger.BatchJobs)...)
			}
			nextLedger = activity.ReviewWindowLedger{
				SourceVersion:     summary.SourceVersion,
				MediaGeneration:   effectiveGen,
				ReviewVersion:     activity.Version,
				PendingCancelJobs: carriedCancel,
			}
		}
		nextLedger.Object = object
		nextLedger.RunSeq = runSeq
		nextLedger.EnqueueStatus = activity.ReviewEnqueueReserved
		nextLedger.QueuedAt = &now
		nextLedger.StartedAt = nil
		nextLedger.NextPollAt = nil
		nextLedger.PollEnqueueStatus = ""
		nextLedger.LastEnqueueError = ""

		if summary.MediaGeneration != "" && summary.MediaGeneration != strconv.FormatInt(effectiveGen, 10) {
			summary.Reviews = nil
		}
		summary.MediaGeneration = strconv.FormatInt(effectiveGen, 10)
		summary.ReviewState = "queued"
		queuedSummary := activity.Build(rows, &summary)

		rawSummary, err := json.Marshal(queuedSummary)
		if err != nil {
			return err
		}
		rawLedger, err := json.Marshal(nextLedger)
		if err != nil {
			return err
		}
		if err := tx.Model(&locked).Updates(map[string]any{
			"activity_summary":               db.JSONDocument(rawSummary),
			"activity_review_attempts":       db.NullableJSONDocument(rawLedger),
			"activity_summary_cache_version": activity.SummaryCacheVersion,
		}).Error; err != nil {
			return err
		}

		reservedSummary = queuedSummary
		reservedAttempts = db.NullableJSONDocument(rawLedger)
		payload = worker.ActivityReviewPayload{
			SessionID:     sid,
			ProfileID:     uint(pid),
			SourceVersion: summary.SourceVersion,
			Object:        object,
			Generation:    effectiveGen,
			RunSeq:        runSeq,
		}
		return nil
	}
	err := db.WithSessionAutomaticWork(ctx, ctl.db, uint(pid), sid, reserve)
	if errors.Is(err, errResumeMediaMissing) {
		// Only an eligible older review without a recorded generation needs GCS.
		// Repeat eligibility and reservation under the lock after the external read.
		if attrs, lookupErr := ctl.storageClient.ObjectAttrs(ctx, object); lookupErr == nil && attrs != nil && attrs.Generation > 0 {
			objectGeneration = attrs.Generation
			err = db.WithSessionAutomaticWork(ctx, ctl.db, uint(pid), sid, reserve)
		}
	}
	if errors.Is(err, errCheckReviewTask) {
		err = queueCheck.verifyMissing(ctx)
		if err == nil {
			err = db.WithSessionAutomaticWork(ctx, ctl.db, uint(pid), sid, reserve)
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, db.ErrSessionWorkCancelled):
			c.JSON(http.StatusConflict, gin.H{"error": "archived or cancelled session cannot be resumed"})
		case errors.Is(err, errResumeSessionNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		case errors.Is(err, errResumeOverlong):
			c.JSON(http.StatusConflict, gin.H{"error": "recording exceeds activity review duration limit"})
		case errors.Is(err, errResumeMediaMissing):
			c.JSON(http.StatusConflict, gin.H{"error": "activity media unavailable"})
		case errors.Is(err, errReviewQueueUnavailable):
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": errReviewQueueUnavailable.Error(), "activity_summary": conflictSummary})
		case errors.Is(err, errResumeNotResumable):
			c.JSON(http.StatusConflict, gin.H{"error": "activity review cannot be resumed", "activity_summary": conflictSummary})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to reserve activity review resume"})
		}
		return
	}

	maxRetry := 2
	if rq, ok := ctl.queueClient.(*worker.RoutingQueueClient); ok && rq.RoutesToCloudTasks(worker.TypeActivityReview) {
		maxRetry = 0
	}
	task, err := worker.NewActivityReviewTask(payload, maxRetry)
	var enqErr error
	if err != nil {
		enqErr = err
	} else {
		taskID := worker.ActivityReviewTaskID(payload.ProfileID, payload.SessionID, payload.SourceVersion, payload.Generation, payload.RunSeq)
		_, enqErr = ctl.queueClient.Enqueue(task, asynq.TaskID(taskID))
	}

	updatedSummary := reservedSummary
	updatedAttempts := reservedAttempts
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	_ = db.WithSessionAutomaticWork(recordCtx, ctl.db, uint(pid), sid, func(tx *gorm.DB) error {
		var locked db.Session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("profile_id = ? AND session_id = ?", pid, sid).
			First(&locked).Error; err != nil {
			return err
		}
		ledger, ok := activity.ParseReviewLedger(locked.ActivityReviewAttempts)
		if !ok ||
			ledger.SourceVersion != payload.SourceVersion ||
			ledger.MediaGeneration != payload.Generation ||
			ledger.ReviewVersion != activity.Version ||
			ledger.RunSeq != payload.RunSeq {
			return nil
		}

		updates := map[string]any{}
		var summaryRows []db.ChunkAnalysisResult
		switch {
		case enqErr == nil || errors.Is(enqErr, asynq.ErrTaskIDConflict):
			if ledger.EnqueueStatus == "" ||
				ledger.EnqueueStatus == activity.ReviewEnqueueReserved ||
				ledger.EnqueueStatus == activity.ReviewEnqueueUncertain {
				ledger.EnqueueStatus = activity.ReviewEnqueueDispatched
				ledger.LastEnqueueError = ""
			}
		case worker.IsUncertainEnqueueError(enqErr):
			if ledger.EnqueueStatus == "" || ledger.EnqueueStatus == activity.ReviewEnqueueReserved {
				ledger.EnqueueStatus = activity.ReviewEnqueueUncertain
			}
			ledger.LastEnqueueError = truncateActivityEnqueueErr(enqErr.Error())
		default:
			if ledger.StartedAt == nil {
				ledger.EnqueueStatus = activity.ReviewEnqueueFailed
			}
			ledger.LastEnqueueError = truncateActivityEnqueueErr(enqErr.Error())
			var stored activity.Summary
			_ = json.Unmarshal(locked.ActivitySummary, &stored)
			if stored.ReviewState == "" || stored.ReviewState == "queued" || stored.ReviewState == "provisional" {
				if err := tx.Where("profile_id = ? AND session_id = ?", pid, sid).Find(&summaryRows).Error; err != nil {
					return err
				}
				stored.MediaGeneration = strconv.FormatInt(payload.Generation, 10)
				stored.ReviewState = "failed"
				updatedSummary = activity.Build(summaryRows, &stored)
				if rawSummary, mErr := json.Marshal(updatedSummary); mErr == nil {
					updates["activity_summary"] = db.JSONDocument(rawSummary)
					updates["activity_summary_cache_version"] = activity.SummaryCacheVersion
				}
			}
		}

		rawLedger, lErr := json.Marshal(ledger)
		if lErr != nil {
			return lErr
		}
		updates["activity_review_attempts"] = db.NullableJSONDocument(rawLedger)
		if err := tx.Model(&locked).Updates(updates).Error; err != nil {
			return err
		}
		updatedAttempts = db.NullableJSONDocument(rawLedger)
		if _, hasSummaryUpdate := updates["activity_summary"]; !hasSummaryUpdate && len(locked.ActivitySummary) > 0 {
			var latestStored activity.Summary
			_ = json.Unmarshal(locked.ActivitySummary, &latestStored)
			if err := tx.Where("profile_id = ? AND session_id = ?", pid, sid).Find(&summaryRows).Error; err == nil {
				updatedSummary = activity.Build(summaryRows, &latestStored)
			}
		}
		return nil
	})

	session.ActivityReviewAttempts = updatedAttempts
	ctl.attachActivityResumeStatus(ctx, &updatedSummary, &session, false)
	if enqErr != nil && !errors.Is(enqErr, asynq.ErrTaskIDConflict) && !worker.IsUncertainEnqueueError(enqErr) {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":            "failed to enqueue activity review",
			"activity_summary": updatedSummary,
		})
		return
	}
	c.JSON(http.StatusOK, updatedSummary)
}
