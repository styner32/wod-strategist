package worker

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// These run tables belong exclusively to paused Redis features. Close their
// active rows so an abandoned request cannot keep the session unarchivable.
func (w *Worker) retireRedisOnlyRuns(ctx context.Context) error {
	if !RedisQueueDisabled(recordingBaseQueue(w.QueueClient)) {
		return nil
	}
	now := time.Now().UTC()
	var failures []error
	for _, table := range []string{"chunk_reanalysis_runs", "session_reanalysis_runs", "recognition_review_runs"} {
		err := w.DB.WithContext(ctx).Table(table).
			Where("status IN ('QUEUED', 'RUNNING')").
			UpdateColumns(map[string]any{
				"status":       "FAILED",
				"safe_error":   RedisQueueDisabledCode,
				"completed_at": now,
				"updated_at":   now,
			}).Error
		if err != nil {
			failures = append(failures, fmt.Errorf("retire Redis runs in %s: %w", table, err))
		}
	}
	return errors.Join(failures...)
}
