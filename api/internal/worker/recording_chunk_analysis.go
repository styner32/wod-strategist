package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"syscall"
	"time"

	gcs "cloud.google.com/go/storage"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/session"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	chunkAnalysisTimeout       = 10 * time.Minute
	chunkAnalysisMaxAttempts   = recordingMediaMaxAttempts
	chunkAnalysisMaxRetryAfter = activityReviewMaxRetryAfter
)

func cloudChunkAnalysisRetryDelay(attempt int, err error) time.Duration {
	base := 15 * time.Second
	if attempt > 1 {
		base = 30 * time.Second
	}
	retryAfter, _ := gemini.RetryAfterDuration(err)
	return max(base, min(retryAfter, chunkAnalysisMaxRetryAfter))
}

func isRetryableCloudChunkAnalysisError(parentCtx context.Context, err error) bool {
	if err == nil || (parentCtx != nil && parentCtx.Err() != nil) {
		return false
	}
	if errors.Is(err, asynq.SkipRetry) || errors.Is(err, db.ErrSessionWorkCancelled) ||
		errors.Is(err, context.Canceled) || errors.Is(err, gcs.ErrObjectNotExist) ||
		errors.Is(err, gemini.ErrResponseBlocked) {
		return false
	}
	var stage chunkAnalysisStage
	var stageErr *chunkAnalysisStageError
	if errors.As(err, &stageErr) {
		stage = stageErr.stage
	}
	switch stage {
	case chunkAnalysisStagePersist:
		return false
	case chunkAnalysisStageParse:
		return errors.Is(err, video_analysis.ErrMalformedStructuredChunkResponse)
	case chunkAnalysisStagePrepare:
		return isRetryableActivityReviewAIError(parentCtx, err)
	case "":
		if errors.Is(err, video_analysis.ErrMalformedStructuredChunkResponse) {
			return true
		}
	}
	if errors.Is(err, video_analysis.ErrChunkAnalysisEmpty) || errors.Is(err, gemini.ErrEmptyResponse) {
		return true
	}
	if code, ok := gemini.HTTPStatusCode(err); ok {
		return code == 429 || (code >= 500 && code <= 599 && code != 501)
	}
	// EOF and timeouts can follow a paid request. Refusal precedes delivery.
	return stage == chunkAnalysisStageModel && errors.Is(err, syscall.ECONNREFUSED)
}

func chunkAnalysisTaskID(p VideoAnalysisWithSessionPayload) string {
	return fmt.Sprintf("recording:%d:chunk-ai:%d:v%d", p.MediaRunID, p.RecordingChunkID, p.MediaDispatchVersion)
}

// Rebuild the request from the accepted receipt. Delivery retries and manual
// retries use the same source generation, capture clock and sensor inputs.
func recordingChunkInput(chunk db.RecordingChunk) (VideoAnalysisWithSessionPayload, error) {
	var p VideoAnalysisWithSessionPayload
	if err := json.Unmarshal(chunk.AIPayload, &p); err != nil {
		return p, err
	}
	p.MediaRunID, p.RecordingChunkID, p.MediaDispatchVersion = chunk.RunID, chunk.ID, chunk.AIDispatchVersion
	p.ProfileID, p.SessionID = chunk.ProfileID, chunk.SessionID
	p.FilePath, p.SourceGeneration = chunk.SourceURI, chunk.SourceGeneration
	p.StartSecs, p.EndSecs = chunk.CaptureStartSecs, chunk.CaptureEndSecs
	return p, nil
}

func recordingChunkIdentity(tx *gorm.DB, p VideoAnalysisWithSessionPayload) *gorm.DB {
	return tx.Model(&db.RecordingChunk{}).
		Where("id = ? AND run_id = ? AND profile_id = ? AND session_id = ?", p.RecordingChunkID, p.MediaRunID, p.ProfileID, p.SessionID).
		Where("ai_type = ? AND source_uri = ? AND source_generation = ?", TypeChunkAnalysisWithSession, p.FilePath, p.SourceGeneration)
}

// Reserve after the admission transaction. A concurrent kick can only
// dispatch a different chunk, never this same version. Any persisted future
// retry time is honored by both the initial dispatcher and recovery.
func dispatchCloudChunkAnalysis(ctx context.Context, database *gorm.DB, queue QueueClient, chunk db.RecordingChunk) error {
	p, err := recordingChunkInput(chunk)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	checkAt := now.Add(recordingCloudCheckDelay).Truncate(time.Microsecond)
	opts := []asynq.Option{asynq.TaskID(chunkAnalysisTaskID(p)), asynq.Timeout(chunkAnalysisTimeout), asynq.MaxRetry(0)}
	if chunk.AINextAttemptAt != nil && chunk.AINextAttemptAt.After(now) {
		scheduleAt := chunk.AINextAttemptAt.UTC().Truncate(time.Microsecond)
		checkAt = scheduleAt.Add(recordingCloudCheckDelay).Truncate(time.Microsecond)
		opts = append(opts, asynq.ProcessAt(scheduleAt))
	}
	reservation := recordingChunkIdentity(database.WithContext(ctx), p).
		Where("ai_use_cloud_tasks AND NOT ai_dispatched AND ai_dispatch_version = ?", p.MediaDispatchVersion).
		Where("EXISTS (SELECT 1 FROM recording_media_runs WHERE id = ? AND version = ? AND state NOT IN ('CANCELLED','COMPLETED','FAILED'))", chunk.RunID, db.RecordingMediaVersion).
		Updates(map[string]any{"ai_dispatched": true, "ai_check_at": checkAt})
	if reservation.Error != nil || reservation.RowsAffected == 0 {
		return reservation.Error
	}
	router, _ := queue.(*RoutingQueueClient)
	_, err = router.enqueueCloudTaskContext(ctx, asynq.NewTask(TypeChunkAnalysisWithSession, recordingJSON(p)), opts...)
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err) {
		return nil
	}
	chunk.AICheckAt = &checkAt
	return errors.Join(err, finishCloudChunkAnalysis(ctx, database, chunk, true))
}

func (w *Worker) handleCloudChunkAnalysis(ctx context.Context, task *asynq.Task) error {
	var p VideoAnalysisWithSessionPayload
	if json.Unmarshal(task.Payload(), &p) != nil || p.MediaRunID == 0 || p.RecordingChunkID == 0 ||
		p.MediaDispatchVersion < 1 || p.ProfileID == 0 || p.SourceGeneration < 1 || p.FilePath == "" {
		return asynq.SkipRetry
	}
	if _, err := session.ValidateCanonicalSessionID(p.SessionID, ""); err != nil {
		return asynq.SkipRetry
	}
	var chunk db.RecordingChunk
	var closedForDuration bool
	err := w.withTaskClaim(ctx, true, func(owner *Worker) error {
		return db.WithSessionAutomaticWork(ctx, owner.DB, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
			var runMeta struct {
				State       string
				FailedStage string
			}
			if err := tx.Model(&db.RecordingMediaRun{}).Select("state, failed_stage").
				Where("id = ? AND version = ?", p.MediaRunID, db.RecordingMediaVersion).
				First(&runMeta).Error; err != nil {
				return err
			}
			if runMeta.State == "CANCELLED" || runMeta.State == "COMPLETED" {
				return errRecordingMediaStale
			}
			err := recordingChunkIdentity(tx, p).
				Where("ai_use_cloud_tasks AND ai_dispatched AND ai_dispatch_version = ?", p.MediaDispatchVersion).
				Where("ai_execution_backend = '' AND ai_check_at IS NOT NULL AND ai_attempts < ?", chunkAnalysisMaxAttempts).
				First(&chunk).Error
			if err != nil {
				return err
			}
			if runMeta.State == "FAILED" && runMeta.FailedStage == "duration" {
				closedForDuration = true
				chunk.AICheckAt = nil
				chunk.AINextAttemptAt = nil
				if err := tx.Model(&chunk).UpdateColumns(map[string]any{
					"ai_check_at":        nil,
					"ai_next_attempt_at": nil,
				}).Error; err != nil {
					return err
				}
				return persistFailedChunkObservationsTx(tx, "Recording exceeded maximum analysis duration.", chunk)
			}
			// A lost worker may already have called the model. A delivery
			// retry can never take over this claim, even after its deadline.
			expires := time.Now().UTC().Add(chunkAnalysisTimeout + time.Minute).Truncate(time.Microsecond)
			chunk.AICheckAt = &expires
			chunk.AINextAttemptAt = nil
			chunk.AIExecutionBackend = "cloud_tasks"
			chunk.AIAttempts++
			return tx.Model(&chunk).UpdateColumns(map[string]any{
				"ai_execution_backend": chunk.AIExecutionBackend,
				"ai_check_at":          expires,
				"ai_next_attempt_at":   nil,
				"ai_attempts":          chunk.AIAttempts,
			}).Error
		})
	})
	if recordingMediaIgnored(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if closedForDuration {
		w.kickPostMergeRecordingCoordinator(ctx, chunk.RunID)
		return nil
	}
	p, err = recordingChunkInput(chunk)
	if err != nil {
		return err
	}
	current := func(checkCtx context.Context) (bool, error) {
		conn := w.DB
		if tx, ok := checkCtx.Value(sessionPublicationTransactionKey{}).(*gorm.DB); ok {
			conn = tx
		}
		var count int64
		err := recordingChunkIdentity(conn.WithContext(checkCtx), p).
			Where("ai_dispatch_version = ? AND ai_check_at > NOW()", p.MediaDispatchVersion).Count(&count).Error
		return count == 1, err
	}
	// Delivery count is independent of the Redis model retry budget.
	workCtx, cancel := w.bindSessionWorkContext(WithRetryCount(ctx, 0), &sessionWorkGuard{
		database: w.DB, sessionID: p.SessionID, profileID: p.ProfileID,
		automatic: true, stillCurrent: current,
	})
	defer cancel()
	err = w.scopedSessionWorker(workCtx).processChunkAnalysis(workCtx, p, chunk.CreatedAt)
	if err != nil && chunk.AIAttempts < chunkAnalysisMaxAttempts && isRetryableCloudChunkAnalysisError(ctx, err) {
		delay := cloudChunkAnalysisRetryDelay(chunk.AIAttempts, err)
		retryAt := time.Now().UTC().Add(delay).Truncate(time.Microsecond)
		nextChunk, retried, retryErr := w.scheduleCloudChunkAnalysisRetry(ctx, chunk, retryAt)
		if retryErr != nil {
			return retryErr
		}
		if retried {
			w.logger.Warn("Recording chunk AI failed; scheduling retry",
				zap.String("session_id", p.SessionID),
				zap.Uint("chunk_id", chunk.ID),
				zap.Int("attempt", chunk.AIAttempts),
				zap.Int64("next_dispatch_version", nextChunk.AIDispatchVersion),
				zap.Duration("retry_delay", delay),
				zap.Time("retry_at", retryAt),
				zap.Error(err))
			if dispatchErr := dispatchCloudChunkAnalysis(ctx, w.DB, recordingBaseQueue(w.QueueClient), nextChunk); dispatchErr != nil {
				w.logger.Warn("Recording chunk AI retry dispatch failed",
					zap.String("session_id", p.SessionID),
					zap.Uint("chunk_id", chunk.ID),
					zap.Int64("dispatch_version", nextChunk.AIDispatchVersion),
					zap.Error(dispatchErr))
				w.kickPostMergeRecordingCoordinator(ctx, chunk.RunID)
			}
			return asynq.SkipRetry
		}
	}
	if saveErr := finishCloudChunkAnalysis(ctx, w.DB, chunk, err != nil); saveErr != nil {
		return saveErr
	}
	w.kickPostMergeRecordingCoordinator(ctx, chunk.RunID)
	if err != nil {
		w.logger.Warn("Recording chunk AI processing failed", zap.String("session_id", p.SessionID),
			zap.Uint("chunk_id", chunk.ID), zap.Int("attempt", chunk.AIAttempts), zap.Error(err))
		return asynq.SkipRetry
	}
	return nil
}

func (w *Worker) scheduleCloudChunkAnalysisRetry(ctx context.Context, chunk db.RecordingChunk, retryAt time.Time) (db.RecordingChunk, bool, error) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	retryAt = retryAt.UTC().Truncate(time.Microsecond)
	var next db.RecordingChunk
	var retried bool
	err := db.WithSessionAutomaticWork(saveCtx, w.DB, chunk.ProfileID, chunk.SessionID, func(tx *gorm.DB) error {
		var completed int64
		if err := tx.Model(&db.ChunkAnalysisResult{}).
			Where("profile_id = ? AND session_id = ? AND file_path = ? AND status = 'COMPLETED'", chunk.ProfileID, chunk.SessionID, chunk.SourceURI).
			Limit(1).Count(&completed).Error; err != nil {
			return err
		}
		if completed > 0 {
			return nil
		}
		result := observedChunkAnalysis(tx, chunk).
			Where("ai_attempts < ?", chunkAnalysisMaxAttempts).
			Where("EXISTS (SELECT 1 FROM recording_media_runs WHERE id = ? AND version = ? AND state NOT IN ('CANCELLED','COMPLETED','FAILED'))", chunk.RunID, db.RecordingMediaVersion).
			Updates(map[string]any{
				"ai_dispatched":        false,
				"ai_execution_backend": "",
				"ai_check_at":          nil,
				"ai_next_attempt_at":   retryAt,
				"ai_dispatch_version":  gorm.Expr("ai_dispatch_version + 1"),
			})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		next = chunk
		next.AIDispatched = false
		next.AIExecutionBackend = ""
		next.AICheckAt = nil
		next.AINextAttemptAt = &retryAt
		next.AIDispatchVersion++
		retried = true
		return nil
	})
	if recordingMediaIgnored(err) {
		return db.RecordingChunk{}, false, nil
	}
	return next, retried, err
}

// All chunks belong to the same recording. Rebuild its activity summary once
// after publishing the observations, while the transaction holds the session lock.
func persistFailedChunkObservationsTx(tx *gorm.DB, message string, chunks ...db.RecordingChunk) error {
	var observed *db.ChunkAnalysisResult
	for _, chunk := range chunks {
		p, err := recordingChunkInput(chunk)
		if err != nil {
			return err
		}
		result := failedChunkAnalysisResult(p, message)
		if err := persistChunkAnalysisResultTx(tx, result); err != nil {
			return err
		}
		if len(result.MovementObservations) > 0 {
			observed = result
		}
	}
	if observed == nil {
		return nil
	}
	if _, err := refreshLiveActivityTx(tx, observed); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return nil
}

// Close Cloud chunks that have not started executing so a terminal duration or
// analysis_preparation fence cannot strand them at ai_dispatched=false.
func closeUnclaimedCloudChunksTx(tx *gorm.DB, runID uint, includeReservedUnclaimed bool, message string) error {
	query := tx.Where("run_id = ? AND ai_use_cloud_tasks", runID)
	if includeReservedUnclaimed {
		query = query.Where("NOT ai_dispatched OR (ai_dispatched AND ai_execution_backend = '' AND ai_check_at IS NOT NULL)")
	} else {
		query = query.Where("NOT ai_dispatched")
	}
	var chunks []db.RecordingChunk
	if err := query.Order("capture_order ASC, id ASC").Find(&chunks).Error; err != nil {
		return err
	}
	var closed []db.RecordingChunk
	for _, chunk := range chunks {
		result := tx.Model(&db.RecordingChunk{}).
			Where("id = ? AND ai_dispatch_version = ? AND ai_execution_backend = ''", chunk.ID, chunk.AIDispatchVersion).
			UpdateColumns(map[string]any{
				"ai_dispatched":      true,
				"ai_check_at":        nil,
				"ai_next_attempt_at": nil,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			closed = append(closed, chunk)
		}
	}
	return persistFailedChunkObservationsTx(tx, message, closed...)
}

// The delivery deadline and backend identify the reservation or claim that
// was observed. A negative lookup cannot erase a subsequent claim, and the
// result writer preserves a success saved before a post-processing failure.
func observedChunkAnalysis(tx *gorm.DB, chunk db.RecordingChunk) *gorm.DB {
	return tx.Model(&db.RecordingChunk{}).
		Where("id = ? AND ai_use_cloud_tasks AND ai_dispatched AND ai_dispatch_version = ?", chunk.ID, chunk.AIDispatchVersion).
		Where("ai_execution_backend = ? AND ai_check_at = ?", chunk.AIExecutionBackend, chunk.AICheckAt)
}

func (w *Worker) kickPostMergeRecordingCoordinator(ctx context.Context, runID uint) {
	if w.DB == nil || w.QueueClient == nil || runID == 0 {
		return
	}
	kickCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	var shouldKick bool
	err := w.DB.WithContext(kickCtx).Raw(`
		SELECT EXISTS (
			SELECT 1 FROM recording_media_runs
			WHERE id = ? AND version = ?
			  AND (state IN ('MERGED', 'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS')
			       OR (state = 'FAILED' AND failed_stage NOT IN ('chunk_analysis','redis') AND merged_generation > 0 AND NOT activity_dispatched
			           AND (failed_stage = 'duration'
			                OR NOT EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = recording_media_runs.id AND `+db.FailedCloudChunkAnalysisSQL+`))))
		)`, runID, db.RecordingMediaVersion).Scan(&shouldKick).Error
	if err != nil {
		if w.logger != nil {
			w.logger.Warn("Recording coordinator check deferred to recovery",
				zap.Uint("run_id", runID), zap.Error(err))
		}
		return
	}
	if !shouldKick {
		return
	}
	if err := DispatchRecordingMedia(kickCtx, w.DB, w.QueueClient, runID); err != nil && !recordingMediaIgnored(err) {
		if w.logger != nil {
			w.logger.Warn("Recording coordinator dispatch deferred to recovery",
				zap.Uint("run_id", runID), zap.Error(err))
		}
	}
}

func finishCloudChunkAnalysis(ctx context.Context, database *gorm.DB, chunk db.RecordingChunk, failed bool) error {
	saveCtx, cancel := recordingCleanupContext(ctx, 10*time.Second)
	defer cancel()
	err := db.WithSessionAutomaticWork(saveCtx, database, chunk.ProfileID, chunk.SessionID, func(tx *gorm.DB) error {
		result := observedChunkAnalysis(tx, chunk).UpdateColumns(map[string]any{
			"ai_check_at":        nil,
			"ai_next_attempt_at": nil,
		})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if failed {
			if err := persistFailedChunkObservationsTx(tx, "Recording chunk analysis failed.", chunk); err != nil {
				return err
			}
		}
		return markPostMergeCloudCoordinateDirtyTx(tx, chunk.RunID)
	})
	if recordingMediaIgnored(err) {
		return nil
	}
	return err
}

func (w *Worker) recoverCloudChunkAnalysis(ctx context.Context) error {
	parentCtx := ctx
	loopCtx, cancel := context.WithTimeout(parentCtx, cloudLookupRecoveryBudget)
	defer cancel()
	var due []db.RecordingChunk
	err := w.DB.WithContext(loopCtx).Table("recording_chunks c").Select("c.*").
		Joins("JOIN recording_media_runs r ON r.id = c.run_id").
		Where("r.version = ? AND r.state NOT IN ('CANCELLED','COMPLETED')", db.RecordingMediaVersion).
		Where("c.ai_use_cloud_tasks AND c.ai_check_at <= NOW()").
		Order("c.ai_check_at, c.id").Limit(50).Find(&due).Error
	if err != nil {
		return err
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	var lookupFailures []error
	for _, chunk := range due {
		if err := parentCtx.Err(); err != nil {
			return errors.Join(append(lookupFailures, err)...)
		}
		if cloudLookupBudgetExhausted(parentCtx, loopCtx) {
			break
		}
		if chunk.AIExecutionBackend == "" {
			p, err := recordingChunkInput(chunk)
			if err != nil {
				return err
			}
			lookupCtx, stop := cloudLookupRPCContext(parentCtx, loopCtx)
			exists, lookupErr := router.CloudTaskExists(lookupCtx, TypeChunkAnalysisWithSession, chunkAnalysisTaskID(p))
			stop()
			if lookupErr != nil && loopCtx.Err() != nil && parentCtx.Err() == nil {
				break
			}
			if lookupErr != nil {
				w.logger.Warn("Chunk AI delivery lookup failed", zap.Uint("chunk_id", chunk.ID), zap.Error(lookupErr))
			}
			if exists || (lookupErr != nil && !isPermanentCloudTaskLookupError(lookupErr)) {
				writeCtx, writeCancel := cloudLookupWriteContext(parentCtx)
				err := observedChunkAnalysis(w.DB.WithContext(writeCtx), chunk).
					UpdateColumn("ai_check_at", time.Now().UTC().Add(recordingCloudCheckDelay)).Error
				writeCancel()
				if err != nil {
					return err
				}
				continue
			}
			if lookupErr != nil {
				lookupFailures = append(lookupFailures, fmt.Errorf("lookup chunk %d: %w", chunk.ID, lookupErr))
			}
		}
		writeCtx, writeCancel := cloudLookupWriteContext(parentCtx)
		err := finishCloudChunkAnalysis(writeCtx, w.DB, chunk, true)
		writeCancel()
		if err != nil {
			return err
		}
	}
	return errors.Join(lookupFailures...)
}
