package worker

import (
	"context"
	"errors"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const prepareChunkCheckDelay = 2 * time.Minute

var (
	cloudLookupRecoveryBudget = 5 * time.Second
	cloudLookupMinRemaining   = 250 * time.Millisecond
)

func cloudLookupBudgetExhausted(parentCtx, loopCtx context.Context) bool {
	if parentCtx.Err() != nil {
		return false
	}
	if loopCtx.Err() != nil {
		return true
	}
	deadline, ok := loopCtx.Deadline()
	return ok && time.Until(deadline) < cloudLookupMinRemaining
}

// A short sweep step still needs time to persist the next check after a slow
// GetTask. The loop's own budget can expire independently and defer the row.
func cloudLookupRPCContext(parentCtx, loopCtx context.Context) (context.Context, context.CancelFunc) {
	timeout := 3 * time.Second
	if deadline, ok := parentCtx.Deadline(); ok {
		remaining := time.Until(deadline)
		timeout = min(timeout, remaining-min(cloudLookupMinRemaining, remaining/4))
	}
	return context.WithTimeout(loopCtx, timeout)
}

func cloudLookupWriteContext(parentCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parentCtx, 3*time.Second)
}

// The preparation ID and dispatch version form a durable task name. A manual
// retry advances the version, so an old delivery cannot claim the new attempt.
func pendingCloudChunk(conn *gorm.DB, p recordingMediaTask) *gorm.DB {
	return conn.Model(&db.ChunkMediaPreparation{}).
		Where("id = ? AND run_id = ? AND dispatch_version = ?", p.PreparationID, p.RunID, p.DispatchVersion).
		Where("use_cloud_tasks AND state = 'PENDING' AND lease_token = ''")
}

func dispatchCloudChunk(ctx context.Context, database *gorm.DB, queue QueueClient, p recordingMediaTask) error {
	// Reserve one CreateTask even when admission, completion and recovery all
	// observe the same pending row. A crash after reservation goes to lookup.
	now := time.Now().UTC()
	result := pendingCloudChunk(database.WithContext(ctx), p).
		Where("cloud_task_check_at IS NULL AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", now).
		Where("EXISTS (SELECT 1 FROM recording_media_runs WHERE id = ? AND state IN ('RECORDING', 'WAITING_PREPARATION'))", p.RunID).
		Update("cloud_task_check_at", now.Add(prepareChunkCheckDelay))
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}

	router, _ := queue.(*RoutingQueueClient)
	_, err := router.enqueueCloudTaskContext(ctx, asynq.NewTask(TypePrepareRecordingChunk, recordingJSON(p)),
		asynq.TaskID(recordingMediaTaskID(TypePrepareRecordingChunk, p)),
		asynq.Timeout(prepareChunkTimeout), asynq.MaxRetry(0))
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err) {
		return nil
	}

	saveCtx, cancel := recordingCleanupContext(ctx, 5*time.Second)
	defer cancel()
	return errors.Join(err, failCloudChunkDelivery(database.WithContext(saveCtx), p, nil))
}

// Leave the parent open for further uploads. Once the manifest is sealed,
// coordinateRecordingPreparation publishes the failure for manual retry.
func failCloudChunkDelivery(conn *gorm.DB, p recordingMediaTask, observedCheckAt *time.Time) error {
	return conn.Transaction(func(tx *gorm.DB) error {
		query := pendingCloudChunk(tx, p)
		if observedCheckAt != nil {
			query = query.Where("cloud_task_check_at = ?", observedCheckAt)
		}
		result := query.Updates(map[string]any{
			"state": "FAILED", "safe_error": "청크 영상 준비 작업을 전달하지 못했습니다.",
			"cloud_task_check_at": nil, "next_attempt_at": nil,
		})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		return markCloudCoordinateDirtyTx(tx, p.RunID)
	})
}

// Bound lookups across all sessions so a Cloud Tasks outage cannot monopolize
// the recording recovery loop or delay unrelated lease checks.
func (w *Worker) recoverCloudChunks(ctx context.Context) error {
	parentCtx := ctx
	loopCtx, stop := context.WithTimeout(parentCtx, cloudLookupRecoveryBudget)
	defer stop()
	var due []db.ChunkMediaPreparation
	err := w.DB.WithContext(loopCtx).Table("chunk_media_preparations p").
		Select("p.id, p.run_id, p.dispatch_version, p.cloud_task_check_at").
		Joins("JOIN recording_media_runs r ON r.id = p.run_id").
		Where("r.version = ? AND r.state IN ('RECORDING', 'WAITING_PREPARATION')", db.RecordingMediaVersion).
		Where("p.use_cloud_tasks AND p.state = 'PENDING' AND p.cloud_task_check_at <= ?", time.Now().UTC()).
		Order("p.cloud_task_check_at, p.id").Limit(50).Find(&due).Error
	if err != nil {
		return err
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	var lookupFailures []error
	for _, prep := range due {
		if err := parentCtx.Err(); err != nil {
			return errors.Join(append(lookupFailures, err)...)
		}
		if cloudLookupBudgetExhausted(parentCtx, loopCtx) {
			break
		}
		p := recordingMediaTask{prep.RunID, prep.ID, prep.DispatchVersion}
		id := recordingMediaTaskID(TypePrepareRecordingChunk, p)
		lookupCtx, cancel := cloudLookupRPCContext(parentCtx, loopCtx)
		exists, lookupErr := router.CloudTaskExists(lookupCtx, TypePrepareRecordingChunk, id)
		cancel()
		if lookupErr != nil && loopCtx.Err() != nil && parentCtx.Err() == nil {
			break
		}
		if lookupErr != nil {
			w.logger.Warn("Recording chunk delivery lookup failed", zap.String("task_id", id), zap.Error(lookupErr))
			if isPermanentCloudTaskLookupError(lookupErr) {
				lookupFailures = append(lookupFailures, lookupErr)
			}
		}

		// A worker claim, another lookup or a new attempt wins over this check.
		writeCtx, writeCancel := cloudLookupWriteContext(parentCtx)
		if exists || lookupErr != nil {
			err = pendingCloudChunk(w.DB.WithContext(writeCtx), p).
				Where("cloud_task_check_at = ?", prep.CloudTaskCheckAt).
				Update("cloud_task_check_at", time.Now().UTC().Add(prepareChunkCheckDelay)).Error
		} else {
			err = failCloudChunkDelivery(w.DB.WithContext(writeCtx), p, prep.CloudTaskCheckAt)
		}
		writeCancel()
		if err != nil {
			return err
		}
	}
	return errors.Join(lookupFailures...)
}
