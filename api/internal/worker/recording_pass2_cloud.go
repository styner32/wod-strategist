package worker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const recordingCloudCheckDelay = 2 * time.Minute

// Poll ownership is pinned for the lifetime of a plan. The finalizer gets
// its own owner at handoff, whether the last result came from a poll or a segment.
func (w *Worker) nextRecordingStage(current, next string) string {
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	if next == recordingFinalizeState && router.RoutesToCloudTasks(TypeRecordingFinalize) {
		return recordingCloudFinalizeState
	}
	if next != recordingPass2State && next != recordingSubmitState {
		return next
	}
	cloud := current == recordingCloudPollState || current == recordingCloudSubmitState
	if current == "ANALYZING" {
		cloud = router.RoutesToCloudTasks(TypeRecordingPass2Poll)
	}
	if !cloud {
		return next
	}
	if next == recordingSubmitState {
		return recordingCloudSubmitState
	}
	return recordingCloudPollState
}

// A non-empty column identifies a Cloud Tasks delivery. A nil timestamp
// means the handoff was committed but CreateTask has not been reserved yet.
func recordingCloudCheck(run db.RecordingMediaRun) (string, *time.Time) {
	switch run.State {
	case recordingCloudPollState:
		return "pass2_poll_check_at", run.Pass2PollCheckAt
	case recordingCloudFinalizeState:
		return "finalize_check_at", run.FinalizeCheckAt
	default:
		return "", nil
	}
}

func (w *Worker) handleCloudRecordingAnalysis(ctx context.Context, task *asynq.Task) error {
	var p VideoAnalysisPayload
	if json.Unmarshal(task.Payload(), &p) != nil || p.MediaRunID == 0 || p.ProfileID == 0 || p.SessionID == "" {
		return asynq.SkipRetry
	}
	return w.handleRecordingVideoAnalysisTask(ctx, p, task.Type(), true)
}

// Reserve a single CreateTask per dispatch version. Recovery can reserve a
// missed handoff, but a lost response is resolved by lookup, never by Redis.
func (w *Worker) dispatchCloudRecordingAnalysis(ctx context.Context, run db.RecordingMediaRun, p VideoAnalysisPayload, id string, due *time.Time) error {
	delivery := recordingDelivery(run.State)
	column, _ := recordingCloudCheck(run)
	now := time.Now().UTC()
	checkAt := now.Add(recordingCloudCheckDelay)
	opts := []asynq.Option{asynq.TaskID(id), asynq.Timeout(delivery.timeout), asynq.MaxRetry(0)}
	if due != nil && due.After(now) {
		opts = append(opts, asynq.ProcessAt(*due))
		checkAt = due.Add(recordingCloudCheckDelay)
	}
	reserve := w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND state = ? AND dispatch_version = ?", run.ID, run.State, run.DispatchVersion).
		Where(map[string]any{column: nil})
	if run.State == recordingCloudPollState {
		// A saved first batch can outlive the submitting worker's lease.
		reserve = reserve.Where("lease_token = '' OR lease_expires_at <= ?", now)
	} else {
		// A finalizer with any prior claim may have issued a paid request.
		reserve = reserve.Where("lease_token = ''")
	}
	result := reserve.Updates(map[string]any{column: checkAt, "lease_token": "", "lease_expires_at": nil})
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	task := asynq.NewTask(delivery.kind, recordingJSON(p))
	_, err := router.enqueueCloudTaskContext(ctx, task, opts...)
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err) {
		return nil
	}
	w.logger.Warn("Recording Cloud Tasks dispatch rejected", zap.String("stage", run.State), zap.String("session_id", run.SessionID), zap.Error(err))
	return w.failCloudRecordingAnalysis(ctx, run, p.AnalysisPreparationID)
}

func (w *Worker) recoverCloudRecordingAnalysis(ctx context.Context, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation) error {
	if run.State == recordingCloudFinalizeState && run.LeaseToken != "" {
		return w.failCloudRecordingAnalysis(ctx, run, prep.ID)
	}
	column, checkAt := recordingCloudCheck(run)
	if checkAt == nil {
		var p VideoAnalysisPayload
		if err := json.Unmarshal(run.Payload, &p); err != nil {
			return err
		}
		return w.enqueueRecordingAnalysis(ctx, p, run, prep, run.NextAttemptAt)
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	id := recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion)
	exists, err := router.CloudTaskExists(lookupCtx, recordingDelivery(run.State).kind, id)
	if err != nil {
		w.logger.Warn("Recording Cloud Tasks lookup failed", zap.String("task_id", id), zap.Error(err))
	}
	if !exists && err == nil {
		return w.failCloudRecordingAnalysis(ctx, run, prep.ID)
	}
	return w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND state = ? AND dispatch_version = ?", run.ID, run.State, run.DispatchVersion).
		Where(map[string]any{column: *checkAt}).
		UpdateColumn(column, time.Now().UTC().Add(recordingCloudCheckDelay)).Error
}

func (w *Worker) failCloudRecordingAnalysis(ctx context.Context, run db.RecordingMediaRun, prepID uint) error {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return db.WithSessionAutomaticWork(persistCtx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, run.ID).Error; err != nil {
			return err
		}
		// A concurrent HTTP claim, newer delivery or successful lookup wins
		// over a stale negative response.
		if current.State != run.State || current.DispatchVersion != run.DispatchVersion ||
			(current.LeaseExpiresAt != nil && current.LeaseExpiresAt.After(time.Now())) {
			return nil
		}
		_, previousCheck := recordingCloudCheck(run)
		_, currentCheck := recordingCloudCheck(current)
		if previousCheck != nil && (currentCheck == nil || !previousCheck.Equal(*currentCheck)) {
			return nil
		}
		if done, err := repairRecordingCompletion(tx, current); done || err != nil {
			return err
		}
		return w.failRecordingAnalysisTx(persistCtx, tx, current, prepID, nil)
	})
}
