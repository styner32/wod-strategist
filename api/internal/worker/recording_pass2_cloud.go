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

// The first saved plan pins the poll backend for all future waves.
func (w *Worker) recordingPollStage(state string) string {
	switch state {
	case "ANALYZING", recordingCloudAnalysisState:
		router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
		if router.RoutesToCloudTasks(TypeRecordingPass2Poll) {
			return recordingCloudPollState
		}
	case recordingCloudPollState, recordingCloudSubmitState, recordingCloudSubmitCloudPollState:
		return recordingCloudPollState
	}
	return recordingPass2State
}

func (w *Worker) nextRecordingStage(run db.RecordingMediaRun, next string) string {
	switch next {
	case recordingSegmentsState:
		router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
		if router.RoutesToCloudTasks(TypeRecordingPass2Segment) {
			return recordingCloudSegmentsState
		}
	case recordingFinalizeState:
		router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
		if router.RoutesToCloudTasks(TypeRecordingFinalize) {
			return recordingCloudFinalizeState
		}
	case recordingPass2State:
		return w.recordingPollStage(run.State)
	case recordingSubmitState:
		// Additional submissions keep the initial analysis backend. Older
		// plans with no execution marker always submit on Redis.
		cloudPoll := w.recordingPollStage(run.State) == recordingCloudPollState
		if run.VideoAnalysisExecutionBackend == "cloud_tasks" {
			if cloudPoll {
				return recordingCloudSubmitCloudPollState
			}
			return recordingCloudSubmitRedisPollState
		}
		if cloudPoll {
			return recordingCloudSubmitState
		}
	}
	return next
}

// Single-task stages reserve one delivery on the run. Parallel segments
// store their check times per window in the plan instead. A nil timestamp
// means the handoff was committed but CreateTask has not been reserved yet.
func recordingCloudCheck(run db.RecordingMediaRun) (string, *time.Time) {
	switch run.State {
	case recordingCloudAnalysisState, recordingCloudSubmitRedisPollState, recordingCloudSubmitCloudPollState:
		return "video_analysis_check_at", run.VideoAnalysisCheckAt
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
		// Initial analysis and finalization may have issued paid requests.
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

// The caller already ruled out a live lease. Analysis moves to its poll
// state as soon as a plan is durable, so a lost initial claim has no safe
// checkpoint. Finalization similarly cannot repeat paid work automatically.
func expiredCloudAnalysisClaim(run db.RecordingMediaRun) bool {
	return run.LeaseToken != "" && (run.State == recordingCloudAnalysisState || run.State == recordingCloudFinalizeState)
}

func (w *Worker) recoverCloudRecordingAnalysis(ctx context.Context, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation) error {
	if expiredCloudAnalysisClaim(run) {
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
	updateErr := w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND state = ? AND dispatch_version = ?", run.ID, run.State, run.DispatchVersion).
		Where(map[string]any{column: *checkAt}).
		UpdateColumn(column, time.Now().UTC().Add(recordingCloudCheckDelay)).Error
	if isPermanentCloudTaskLookupError(err) {
		return errors.Join(err, updateErr)
	}
	return updateErr
}

func (w *Worker) failCloudRecordingAnalysis(ctx context.Context, run db.RecordingMediaRun, prepID uint) error {
	persistCtx, cancel := recordingCleanupContext(ctx, 10*time.Second)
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
