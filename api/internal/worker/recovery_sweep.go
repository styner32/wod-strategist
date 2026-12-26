package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const recoverySweepTimeout = 45 * time.Second

type recoverySweepKey struct{}

// Task handlers need a short window to persist their outcome after cancellation.
// The same writes in a sweep are retryable and share the domain deadline.
func recordingCleanupContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx.Value(recoverySweepKey{}) == nil {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

// Hardsub and injury runs use their run ID as the task ID. Always look up the
// backend saved at reservation, even if routing has since changed.
func (w *Worker) pendingRunTaskExists(ctx context.Context, backend, taskType, runID string) (bool, error) {
	if backend == "cloud_tasks" {
		router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
		return router.CloudTaskExists(ctx, taskType, runID)
	}
	if w.QueueInspector == nil {
		return false, fmt.Errorf("%s recovery requires a queue inspector", taskType)
	}
	info, err := w.QueueInspector.GetTaskInfo("default", runID)
	if errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.State != asynq.TaskStateArchived && info.State != asynq.TaskStateCompleted, nil
}

// Read one page at a time and release its connection before doing any work.
// Rows may leave the result set as we visit them, so an offset would skip work.
func scanRecoveryPages[T any](ctx context.Context, query *gorm.DB, rowID func(T) uint, visit func(T) error) error {
	const pageSize = 50
	pages := query.WithContext(ctx).Order("id ASC").Limit(pageSize).Session(&gorm.Session{})
	var after uint
	var failures []error
	for {
		var page []T
		if err := pages.Where("id > ?", after).Find(&page).Error; err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, row := range page {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(failures, err)...)
			}
			if err := visit(row); err != nil {
				failures = append(failures, err)
			}
		}
		if len(page) < pageSize {
			return errors.Join(failures...)
		}
		after = rowID(page[len(page)-1])
	}
}

// RecoverySweepResult summarizes a bounded HTTP-triggered recovery pass.
type RecoverySweepResult struct {
	Status        string   `json:"status"`
	DurationMs    int64    `json:"duration_ms"`
	FailedDomains []string `json:"failed_domains,omitempty"`
}

// RunRecoverySweep runs one bounded pass across all recovery domains.
func (w *Worker) RunRecoverySweep(ctx context.Context) RecoverySweepResult {
	log := w.logger
	if log == nil {
		log = zap.NewNop()
	}
	started := time.Now()
	var failed []string
	domains := []struct {
		name string
		run  func(context.Context) error
	}{
		{name: "sensor", run: NewSensorRecoveryManager(w.DB, w.QueueClient, log).runRecovery},
		{name: "recording_media", run: w.recoverRecordingMediaOnce},
		{name: "enrichment", run: w.recoverEnrichmentsOnce},
		{name: "hardsub", run: w.recoverHardSubs},
		{name: "injury", run: w.recoverInjuryAnalyses},
		{name: "chunk_debug_reanalysis", run: w.recoverChunkDebugReanalyses},
		{name: "legacy_redis", run: w.retireRedisOnlyRuns},
	}
	ctx, stop := context.WithTimeout(ctx, recoverySweepTimeout)
	defer stop()
	ctx = context.WithValue(ctx, recoverySweepKey{}, true)
	deadline, _ := ctx.Deadline()
	for i, domain := range domains {
		remaining := time.Until(deadline)
		if ctx.Err() != nil || remaining <= 0 {
			for _, skipped := range domains[i:] {
				failed = append(failed, skipped.name)
			}
			break
		}
		// Stay sequential on the two-connection HTTP pool. Reserve time for
		// later domains and let them use any time an earlier domain saved.
		budget := remaining / time.Duration(len(domains)-i)
		domainCtx, cancel := context.WithTimeout(ctx, budget)
		err := domain.run(domainCtx)
		if err == nil {
			err = domainCtx.Err()
		}
		cancel()
		if err != nil {
			log.Warn("Recovery sweep domain failed", zap.String("domain", domain.name), zap.Error(err))
			failed = append(failed, domain.name)
		}
	}
	status := "ok"
	if len(failed) > 0 {
		status = "failed"
	}
	duration := time.Since(started)
	log.Info("Recovery sweep completed",
		zap.String("status", status),
		zap.Duration("duration", duration),
		zap.Strings("failed_domains", failed))
	return RecoverySweepResult{
		Status:        status,
		DurationMs:    duration.Milliseconds(),
		FailedDomains: failed,
	}
}
