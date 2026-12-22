package worker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
)

// A missing delivery or an interrupted encode requires manual regeneration.
// Never start another FFmpeg or TTS request from the recovery loop.
func (w *Worker) RunHardSubRecovery(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		if err := w.recoverHardSubs(ctx); err != nil && ctx.Err() == nil {
			w.logger.Warn("Hardsub recovery failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) recoverHardSubs(ctx context.Context) error {
	// Keep the active-state predicate in sync with the partial index in migration 67.
	redisDisabled := RedisQueueDisabled(recordingBaseQueue(w.QueueClient))
	query := w.DB.WithContext(ctx).Model(&db.AnalysisResult{}).
		Select("id, archived_at, hardsub_processing").
		Where("hardsub_processing->>'status' IN ('pending', 'running')").
		Where("(hardsub_processing->>'next_check_at')::timestamptz <= ? OR (? AND COALESCE(hardsub_processing->>'queue_backend', '') IN ('', 'redis'))", time.Now(), redisDisabled).
		Where("archived_at IS NOT NULL OR hardsub_processing->>'status' = 'running' OR ? OR hardsub_processing->>'queue_backend' = 'cloud_tasks'", redisDisabled || w.QueueInspector != nil)
	return scanRecoveryPages(ctx, query, func(a db.AnalysisResult) uint { return a.ID }, func(analysis db.AnalysisResult) error {
		var run HardSubProcessing
		if err := json.Unmarshal(analysis.HardSubProcessing, &run); err != nil {
			return err
		}
		var lookupErr error
		run.NextCheckAt = nil
		switch {
		case analysis.ArchivedAt != nil:
			run.Status, run.SafeError = "failed", "SESSION_ARCHIVED"
		case redisDisabled && (run.QueueBackend == "" || run.QueueBackend == "redis"):
			run.Status, run.SafeError = "failed", RedisQueueDisabledCode
		case run.Status == "pending":
			var exists bool
			exists, lookupErr = w.hardSubTaskExists(ctx, run)
			if lookupErr != nil {
				w.logger.Warn("Hardsub task lookup failed", zap.String("run_id", run.RunID), zap.Error(lookupErr))
			}
			if exists || lookupErr != nil {
				next := time.Now().UTC().Add(hardSubCheckDelay)
				run.NextCheckAt = &next
			} else {
				run.Status, run.SafeError = "failed", "DELIVERY_MISSING"
			}
		default:
			run.Status, run.SafeError = "failed", "GENERATION_TIMEOUT"
		}
		// Queue lookup is outside the transaction. A claim, retry or completion
		// during that lookup always wins over this observed deadline.
		saveQuery := w.DB.WithContext(ctx).Model(&analysis).
			Where("hardsub_processing = ?", analysis.HardSubProcessing)
		return errors.Join(lookupErr, saveHardSubProcessing(saveQuery, run))
	})
}

func (w *Worker) hardSubTaskExists(ctx context.Context, run HardSubProcessing) (bool, error) {
	if run.QueueBackend == "cloud_tasks" {
		router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
		return router.CloudTaskExists(ctx, TypeGenerateHardSub, run.RunID)
	}
	if w.QueueInspector == nil {
		return false, errors.New("hardsub recovery requires a queue inspector")
	}
	info, err := w.QueueInspector.GetTaskInfo("default", run.RunID)
	if errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.State != asynq.TaskStateArchived && info.State != asynq.TaskStateCompleted, nil
}
