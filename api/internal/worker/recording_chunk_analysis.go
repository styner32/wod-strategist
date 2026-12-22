package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/session"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const chunkAnalysisTimeout = 10 * time.Minute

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
// dispatch a different chunk, never this same version.
func dispatchCloudChunkAnalysis(ctx context.Context, database *gorm.DB, queue QueueClient, chunk db.RecordingChunk) error {
	p, err := recordingChunkInput(chunk)
	if err != nil {
		return err
	}
	checkAt := time.Now().UTC().Add(recordingCloudCheckDelay).Truncate(time.Microsecond)
	reservation := recordingChunkIdentity(database.WithContext(ctx), p).
		Where("ai_use_cloud_tasks AND NOT ai_dispatched AND ai_dispatch_version = ?", p.MediaDispatchVersion).
		Where("EXISTS (SELECT 1 FROM recording_media_runs WHERE id = ? AND version = ? AND state NOT IN ('CANCELLED','COMPLETED','FAILED'))", chunk.RunID, db.RecordingMediaVersion).
		Updates(map[string]any{"ai_dispatched": true, "ai_check_at": checkAt})
	if reservation.Error != nil || reservation.RowsAffected == 0 {
		return reservation.Error
	}
	router, _ := queue.(*RoutingQueueClient)
	_, err = router.enqueueCloudTaskContext(ctx, asynq.NewTask(TypeChunkAnalysisWithSession, recordingJSON(p)),
		asynq.TaskID(chunkAnalysisTaskID(p)), asynq.Timeout(chunkAnalysisTimeout), asynq.MaxRetry(0))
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
	err := w.withTaskClaim(ctx, true, func(owner *Worker) error {
		return db.WithSessionAutomaticWork(ctx, owner.DB, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
			err := recordingChunkIdentity(tx, p).
				Where("ai_use_cloud_tasks AND ai_dispatched AND ai_dispatch_version = ?", p.MediaDispatchVersion).
				Where("ai_execution_backend = '' AND ai_check_at IS NOT NULL").
				Where("EXISTS (SELECT 1 FROM recording_media_runs WHERE id = ? AND version = ? AND state NOT IN ('CANCELLED','COMPLETED'))", p.MediaRunID, db.RecordingMediaVersion).
				First(&chunk).Error
			if err != nil {
				return err
			}
			// A lost worker may already have called the model. A delivery
			// retry can never take over this claim, even after its deadline.
			expires := time.Now().UTC().Add(chunkAnalysisTimeout + time.Minute).Truncate(time.Microsecond)
			chunk.AICheckAt = &expires
			chunk.AIExecutionBackend = "cloud_tasks"
			return tx.Model(&chunk).UpdateColumns(map[string]any{
				"ai_execution_backend": chunk.AIExecutionBackend, "ai_check_at": expires,
			}).Error
		})
	})
	if recordingMediaIgnored(err) {
		return nil
	}
	if err != nil {
		return err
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
	err = w.scopedSessionWorker(workCtx).processChunkAnalysis(workCtx, p)
	if saveErr := finishCloudChunkAnalysis(ctx, w.DB, chunk, err != nil); saveErr != nil {
		return saveErr
	}
	if err != nil {
		w.logger.Warn("Recording chunk AI processing failed", zap.String("session_id", p.SessionID),
			zap.Uint("chunk_id", chunk.ID), zap.Error(err))
		return asynq.SkipRetry
	}
	return nil
}

// The delivery deadline and backend identify the reservation or claim that
// was observed. A negative lookup cannot erase a subsequent claim, and the
// result writer preserves a success saved before a post-processing failure.
func observedChunkAnalysis(tx *gorm.DB, chunk db.RecordingChunk) *gorm.DB {
	return tx.Model(&db.RecordingChunk{}).
		Where("id = ? AND ai_use_cloud_tasks AND ai_dispatched AND ai_dispatch_version = ?", chunk.ID, chunk.AIDispatchVersion).
		Where("ai_execution_backend = ? AND ai_check_at = ?", chunk.AIExecutionBackend, chunk.AICheckAt)
}

func finishCloudChunkAnalysis(ctx context.Context, database *gorm.DB, chunk db.RecordingChunk, failed bool) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := db.WithSessionAutomaticWork(saveCtx, database, chunk.ProfileID, chunk.SessionID, func(tx *gorm.DB) error {
		result := observedChunkAnalysis(tx, chunk).UpdateColumn("ai_check_at", nil)
		if result.Error != nil || result.RowsAffected == 0 || !failed {
			return result.Error
		}
		p, err := recordingChunkInput(chunk)
		if err != nil {
			return err
		}
		return persistChunkAnalysisResultTx(tx, failedChunkAnalysisResult(p, "Recording chunk analysis failed."))
	})
	if recordingMediaIgnored(err) {
		return nil
	}
	return err
}

func (w *Worker) recoverCloudChunkAnalysis(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var due []db.RecordingChunk
	err := w.DB.WithContext(ctx).Table("recording_chunks c").Select("c.*").
		Joins("JOIN recording_media_runs r ON r.id = c.run_id").
		Where("r.version = ? AND r.state NOT IN ('CANCELLED','COMPLETED')", db.RecordingMediaVersion).
		Where("c.ai_use_cloud_tasks AND c.ai_check_at <= NOW()").
		Order("c.ai_check_at, c.id").Limit(50).Find(&due).Error
	if err != nil {
		return err
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	for _, chunk := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		if chunk.AIExecutionBackend == "" {
			p, err := recordingChunkInput(chunk)
			if err != nil {
				return err
			}
			lookupCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			exists, lookupErr := router.CloudTaskExists(lookupCtx, TypeChunkAnalysisWithSession, chunkAnalysisTaskID(p))
			stop()
			if lookupErr != nil {
				w.logger.Warn("Chunk AI delivery lookup failed", zap.Uint("chunk_id", chunk.ID), zap.Error(lookupErr))
			}
			if exists || lookupErr != nil {
				if err := observedChunkAnalysis(w.DB.WithContext(ctx), chunk).
					UpdateColumn("ai_check_at", time.Now().UTC().Add(recordingCloudCheckDelay)).Error; err != nil {
					return err
				}
				continue
			}
		}
		if err := finishCloudChunkAnalysis(ctx, w.DB, chunk, true); err != nil {
			return err
		}
	}
	return nil
}
