package worker

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// Pin the queue to the run in the outbox transaction. Existing pending rows
// without a Cloud Task ID stay with the original Redis enrichment handler.
func (w *Worker) pendingSummary(fingerprint, stage string, now time.Time, last *SummaryContent) AnalysisSummary {
	s := AnalysisSummary{
		Status: "pending", RunID: uuid.NewString(), Fingerprint: fingerprint,
		Stage: stage, UpdatedAt: now, Result: last, LastSuccess: last,
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	if router.RoutesToCloudTasks(TypeAnalysisSummary) {
		s.CloudTaskID = "summary-" + s.RunID
	}
	return s
}

// Both outboxes reserve one CreateTask before releasing the row lock. After
// an ambiguous result or a crash, only look up the reserved name. A definite
// rejection or missing task ends the delivery; RPC errors also fail the sweep.
func (w *Worker) cloudEnrichmentDispatchFailed(ctx context.Context, kind, id string, p enrichmentTask, lookup bool) (bool, error) {
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	if lookup {
		lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		exists, err := router.CloudTaskExists(lookupCtx, kind, id)
		if err != nil {
			w.logger.Warn("cannot verify pending Cloud Task", zap.String("task_id", id), zap.Error(err))
			return false, err
		}
		return !exists, nil
	}
	opts := []asynq.Option{asynq.TaskID(id), asynq.MaxRetry(0), asynq.Timeout(enrichmentTaskTimeout)}
	if delay := p.cleanupDelay(); delay > 0 {
		opts = append(opts, asynq.ProcessIn(delay))
	}
	_, err := router.enqueueCloudTaskContext(ctx, asynq.NewTask(kind, enrichmentJSON(p)), opts...)
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) {
		return false, nil
	}
	return !errors.Is(err, context.Canceled) && !IsUncertainEnqueueError(err), err
}

func (w *Worker) publishCloudSummary(ctx context.Context, sessionID string, s AnalysisSummary) error {
	p := enrichmentTask{SessionID: sessionID, RunID: s.RunID, Phase: "summary"}
	failed, dispatchErr := w.cloudEnrichmentDispatchFailed(ctx, TypeAnalysisSummary, s.CloudTaskID, p, s.CloudTaskCheckAt != nil)
	if !failed {
		return dispatchErr
	}

	// A delivery, cancellation or regeneration can win the race with the RPC.
	// Update just the failed dispatch, preserving the last good summary.
	saveCtx, cancel := recordingCleanupContext(ctx, 5*time.Second)
	defer cancel()
	failure := enrichmentJSON(map[string]any{
		"status": "failed", "updated_at": time.Now().UTC(),
		"error": "요약 작업을 시작할 수 없습니다. 요약을 다시 생성해 주세요.",
	})
	err := w.DB.WithContext(saveCtx).Model(&db.AnalysisResult{}).
		Where("session_id = ? AND archived_at IS NULL", sessionID).
		Where("analysis_summary->>'run_id' = ? AND analysis_summary->>'status' = 'pending'", s.RunID).
		Where("analysis_summary->>'cloud_task_id' = ?", s.CloudTaskID).
		UpdateColumn("analysis_summary", gorm.Expr("(analysis_summary - 'cloud_task_check_at') || ?::jsonb", failure)).Error
	if err != nil {
		w.logger.Error("could not mark summary dispatch failed", zap.String("task_id", s.CloudTaskID), zap.Error(err))
	}
	return errors.Join(dispatchErr, err)
}
