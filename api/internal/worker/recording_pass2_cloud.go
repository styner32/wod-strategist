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

const pass2PollCheckDelay = 2 * time.Minute

// Choose the transport when the first plan is saved. A later wave is still
// submitted by Asynq, but retains ownership of the next poll across rollbacks.
func (w *Worker) nextRecordingStage(current, next string) string {
	if next != recordingPass2State && next != recordingSubmitState {
		return next
	}
	cloud := current == recordingCloudPollState || current == recordingCloudSubmitState
	if current == "ANALYZING" {
		router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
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

func (w *Worker) handleCloudPass2Poll(ctx context.Context, task *asynq.Task) error {
	var p VideoAnalysisPayload
	if json.Unmarshal(task.Payload(), &p) != nil || p.MediaRunID == 0 || p.ProfileID == 0 || p.SessionID == "" {
		return asynq.SkipRetry
	}
	return w.handleRecordingVideoAnalysisTask(ctx, p, TypeRecordingPass2Poll, true)
}

// Reserve a single CreateTask per dispatch version. Recovery can reserve a
// missed handoff, but a lost response is resolved by lookup, never by Redis.
func (w *Worker) dispatchCloudPass2Poll(ctx context.Context, run db.RecordingMediaRun, p VideoAnalysisPayload, id string, due *time.Time) error {
	now := time.Now().UTC()
	checkAt := now.Add(pass2PollCheckDelay)
	opts := []asynq.Option{asynq.TaskID(id), asynq.Timeout(recordingPollTimeout), asynq.MaxRetry(0)}
	if due != nil && due.After(now) {
		opts = append(opts, asynq.ProcessAt(*due))
		checkAt = due.Add(pass2PollCheckDelay)
	}
	// An interrupted first submission can leave an expired lease with no
	// scheduled poll. Fence that claimant before recovering its saved plan.
	result := w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND state = ? AND dispatch_version = ? AND pass2_poll_check_at IS NULL", run.ID, recordingCloudPollState, run.DispatchVersion).
		Where("lease_token = '' OR lease_expires_at <= ?", now).
		Updates(map[string]any{"pass2_poll_check_at": checkAt, "lease_token": "", "lease_expires_at": nil})
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	task := asynq.NewTask(TypeRecordingPass2Poll, recordingJSON(p))
	_, err := router.enqueueCloudTaskContext(ctx, task, opts...)
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err) {
		return nil
	}
	w.logger.Warn("Pass 2 Cloud Tasks dispatch rejected", zap.String("session_id", run.SessionID), zap.Error(err))
	return w.failCloudPass2Poll(ctx, run, p.AnalysisPreparationID)
}

func (w *Worker) recoverCloudPass2Poll(ctx context.Context, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation) error {
	if run.Pass2PollCheckAt == nil {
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
	exists, err := router.CloudTaskExists(lookupCtx, TypeRecordingPass2Poll, id)
	if err != nil {
		w.logger.Warn("Pass 2 Cloud Tasks lookup failed", zap.String("task_id", id), zap.Error(err))
	}
	if !exists && err == nil {
		return w.failCloudPass2Poll(ctx, run, prep.ID)
	}
	return w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND state = ? AND dispatch_version = ? AND pass2_poll_check_at = ?", run.ID, recordingCloudPollState, run.DispatchVersion, run.Pass2PollCheckAt).
		UpdateColumn("pass2_poll_check_at", time.Now().UTC().Add(pass2PollCheckDelay)).Error
}

func (w *Worker) failCloudPass2Poll(ctx context.Context, run db.RecordingMediaRun, prepID uint) error {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return db.WithSessionAutomaticWork(persistCtx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, run.ID).Error; err != nil {
			return err
		}
		// A concurrent HTTP claim, newer delivery or successful lookup wins
		// over a stale negative response.
		if current.State != recordingCloudPollState || current.DispatchVersion != run.DispatchVersion || current.Pass2PollCheckAt == nil ||
			(current.LeaseExpiresAt != nil && current.LeaseExpiresAt.After(time.Now())) ||
			(run.Pass2PollCheckAt != nil && !run.Pass2PollCheckAt.Equal(*current.Pass2PollCheckAt)) {
			return nil
		}
		return w.failRecordingAnalysisTx(persistCtx, tx, current, prepID, nil)
	})
}
