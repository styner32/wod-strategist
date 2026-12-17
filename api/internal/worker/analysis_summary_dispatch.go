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

// A nil check time in the pre-reservation snapshot means this is the only
// CreateTask attempt. After an ambiguous result or a crash, only look it up.
func (w *Worker) publishCloudSummary(ctx context.Context, sessionID string, s AnalysisSummary) {
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	if s.CloudTaskCheckAt == nil {
		payload := enrichmentTask{SessionID: sessionID, RunID: s.RunID, Phase: "summary"}
		task := asynq.NewTask(TypeAnalysisSummary, enrichmentJSON(payload))
		_, err := router.Enqueue(task, asynq.TaskID(s.CloudTaskID), asynq.MaxRetry(0), asynq.Timeout(enrichmentTaskTimeout))
		if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || IsUncertainEnqueueError(err) {
			return
		}
	} else {
		lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		exists, err := router.CloudTaskExists(lookupCtx, TypeAnalysisSummary, s.CloudTaskID)
		cancel()
		if err != nil {
			w.logger.Warn("cannot verify pending summary Cloud Task", zap.String("task_id", s.CloudTaskID), zap.Error(err))
			return
		}
		if exists {
			return
		}
	}

	// A delivery, cancellation or regeneration can win the race with the RPC.
	// Update just the failed dispatch, preserving the last good summary.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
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
}
