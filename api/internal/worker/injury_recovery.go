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

// RunInjuryRecovery reconciles overdue injury_processing deliveries and timed-out runs.
// Missing deliveries and interrupted runs require manual resume; never auto-retry paid Gemini calls.
func (w *Worker) RunInjuryRecovery(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		if err := w.recoverInjuryAnalyses(ctx); err != nil && ctx.Err() == nil {
			w.logger.Warn("Injury analysis recovery failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) recoverInjuryAnalyses(ctx context.Context) error {
	// Keep the active-state predicate in sync with idx_analysis_results_injury_open (migration 82).
	redisDisabled := RedisQueueDisabled(recordingBaseQueue(w.QueueClient))
	query := w.DB.WithContext(ctx).Model(&db.AnalysisResult{}).
		Select("id, archived_at, injury_processing").
		Where("injury_processing->>'status' IN ('pending', 'running')").
		Where("(injury_processing->>'next_check_at')::timestamptz <= ? OR (? AND COALESCE(injury_processing->>'queue_backend', '') IN ('', 'redis'))", time.Now(), redisDisabled).
		Where("archived_at IS NOT NULL OR injury_processing->>'status' = 'running' OR ? OR injury_processing->>'queue_backend' = 'cloud_tasks'", redisDisabled || w.QueueInspector != nil)
	return scanRecoveryPages(ctx, query, func(a db.AnalysisResult) uint { return a.ID }, func(analysis db.AnalysisResult) error {
		var run InjuryProcessing
		if err := json.Unmarshal(analysis.InjuryProcessing, &run); err != nil {
			w.logger.Warn("Skipping unreadable injury_processing state", zap.Uint("analysis_id", analysis.ID), zap.Error(err))
			return nil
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
			exists, lookupErr = w.injuryTaskExists(ctx, run)
			if lookupErr != nil {
				w.logger.Warn("Injury task lookup failed", zap.String("run_id", run.RunID), zap.Error(lookupErr))
			}
			switch {
			case run.QueueBackend == "cloud_tasks" && isPermanentCloudTaskLookupError(lookupErr):
				run.Status, run.SafeError = "failed", "DELIVERY_LOOKUP_FAILED"
			case exists || lookupErr != nil:
				next := time.Now().UTC().Add(injuryCheckDelay).Truncate(time.Microsecond)
				run.NextCheckAt = &next
			default:
				run.Status, run.SafeError = "failed", "DELIVERY_MISSING"
			}
		default:
			run.Status, run.SafeError = "failed", "INJURY_ANALYSIS_TIMEOUT"
		}
		// Queue lookup runs outside the transaction; a claim, retry, or completion wins.
		saveQuery := w.DB.WithContext(ctx).Model(&analysis).
			Where("injury_processing = ?", analysis.InjuryProcessing)
		return errors.Join(lookupErr, saveInjuryProcessing(saveQuery, run))
	})
}

func (w *Worker) injuryTaskExists(ctx context.Context, run InjuryProcessing) (bool, error) {
	if run.QueueBackend == "cloud_tasks" {
		router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
		return router.CloudTaskExists(ctx, TypeInjuryAnalysis, run.RunID)
	}
	if w.QueueInspector == nil {
		return false, errors.New("injury recovery requires a queue inspector")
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
