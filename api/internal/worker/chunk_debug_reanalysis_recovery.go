package worker

import (
	"context"
	"errors"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
)

func (w *Worker) isSessionArchivedForChunkDebug(ctx context.Context, profileID uint, sessionID string) (bool, error) {
	var count int64
	err := w.DB.WithContext(ctx).Model(&db.AnalysisResult{}).
		Where("profile_id = ? AND session_id = ? AND archived_at IS NOT NULL", profileID, sessionID).
		Count(&count).Error
	return count > 0, err
}

// recoverChunkDebugReanalyses reconciles overdue Cloud Tasks chunk debug deliveries
// and expired RUNNING leases without auto-retrying paid AI calls.
func (w *Worker) recoverChunkDebugReanalyses(ctx context.Context) error {
	now := time.Now().UTC()
	query := w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).
		Select("id, session_id, profile_id, task_id, status, queue_backend, next_check_at").
		Where("status IN ?", []string{db.ChunkReanalysisStatusQueued, db.ChunkReanalysisStatusRunning}).
		Where("queue_backend = ?", "cloud_tasks").
		Where("next_check_at IS NOT NULL AND next_check_at <= ?", now)

	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	return scanRecoveryPages(ctx, query, func(run db.ChunkReanalysisRun) uint { return run.ID }, func(run db.ChunkReanalysisRun) error {
		archived, err := w.isSessionArchivedForChunkDebug(ctx, run.ProfileID, run.SessionID)
		if err != nil {
			return err
		}
		writeNow := time.Now().UTC()
		if archived {
			return w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).
				Where("id = ? AND status IN ?", run.ID, []string{db.ChunkReanalysisStatusQueued, db.ChunkReanalysisStatusRunning}).
				Updates(map[string]any{
					"status":        "CANCELLED",
					"safe_error":    "SESSION_ARCHIVED",
					"next_check_at": nil,
					"completed_at":  writeNow,
					"updated_at":    writeNow,
				}).Error
		}

		if run.Status == db.ChunkReanalysisStatusQueued {
			exists, lookupErr := router.CloudTaskExists(ctx, TypeChunkDebugReanalysis, run.TaskID)
			if lookupErr != nil && w.logger != nil {
				w.logger.Warn("Chunk debug re-analysis task lookup failed",
					zap.Uint("run_id", run.ID),
					zap.String("task_id", run.TaskID),
					zap.Error(lookupErr))
			}
			switch {
			case isPermanentCloudTaskLookupError(lookupErr):
				saveErr := w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).
					Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusQueued).
					Updates(map[string]any{
						"status":        db.ChunkReanalysisStatusFailed,
						"safe_error":    "The re-analysis delivery could not be verified.",
						"next_check_at": nil,
						"completed_at":  writeNow,
						"updated_at":    writeNow,
					}).Error
				return errors.Join(lookupErr, saveErr)
			case exists || lookupErr != nil:
				next := writeNow.Add(ChunkDebugCheckDelay).Truncate(time.Microsecond)
				saveErr := w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).
					Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusQueued).
					Updates(map[string]any{
						"next_check_at": next,
						"updated_at":    writeNow,
					}).Error
				return errors.Join(lookupErr, saveErr)
			default:
				return w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).
					Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusQueued).
					Updates(map[string]any{
						"status":        db.ChunkReanalysisStatusFailed,
						"safe_error":    "The re-analysis task was not delivered.",
						"next_check_at": nil,
						"completed_at":  writeNow,
						"updated_at":    writeNow,
					}).Error
			}
		}

		return w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).
			Where("id = ? AND status = ? AND next_check_at <= ?", run.ID, db.ChunkReanalysisStatusRunning, now).
			Updates(map[string]any{
				"status":        db.ChunkReanalysisStatusFailed,
				"safe_error":    "The re-analysis timed out before completing.",
				"next_check_at": nil,
				"completed_at":  writeNow,
				"updated_at":    writeNow,
			}).Error
	})
}
