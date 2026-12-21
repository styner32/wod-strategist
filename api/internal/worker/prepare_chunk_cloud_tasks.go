package worker

import (
	"context"
	"errors"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const prepareChunkCheckDelay = 2 * time.Minute

var errCloudTaskDBBusy = errors.New("cloud task could not acquire a database connection")

// Bound only checkout. All reads and the lease transaction share the connection,
// which GORM returns to the pool before any media work starts.
func (w *Worker) withCloudTaskClaim(ctx context.Context, claim func(*Worker) error) error {
	checkoutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	acquired := false
	err := w.DB.WithContext(checkoutCtx).Connection(func(conn *gorm.DB) error {
		if err := checkoutCtx.Err(); err != nil {
			return err
		}
		acquired = true
		scoped := *w
		scoped.DB = conn.WithContext(ctx)
		return claim(&scoped)
	})
	if acquired || ctx.Err() != nil {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.Is(checkoutCtx.Err(), context.DeadlineExceeded) || (errors.As(err, &pgErr) && pgErr.Code == "53300") {
		return errCloudTaskDBBusy
	}
	return err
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

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, failCloudChunkDelivery(pendingCloudChunk(database.WithContext(saveCtx), p)))
}

// Leave the parent open for further uploads. Once the manifest is sealed,
// coordinateRecordingPreparation publishes the failure for manual retry.
func failCloudChunkDelivery(query *gorm.DB) error {
	return query.Updates(map[string]any{
		"state": "FAILED", "safe_error": "청크 영상 준비 작업을 전달하지 못했습니다.",
		"cloud_task_check_at": nil, "next_attempt_at": nil,
	}).Error
}

// Bound lookups across all sessions so a Cloud Tasks outage cannot monopolize
// the recording recovery loop or delay unrelated lease checks.
func (w *Worker) recoverCloudChunks(ctx context.Context) error {
	ctx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	var due []db.ChunkMediaPreparation
	err := w.DB.WithContext(ctx).Table("chunk_media_preparations p").
		Select("p.id, p.run_id, p.dispatch_version, p.cloud_task_check_at").
		Joins("JOIN recording_media_runs r ON r.id = p.run_id").
		Where("r.version = ? AND r.state IN ('RECORDING', 'WAITING_PREPARATION')", db.RecordingMediaVersion).
		Where("p.use_cloud_tasks AND p.state = 'PENDING' AND p.cloud_task_check_at <= ?", time.Now().UTC()).
		Order("p.cloud_task_check_at, p.id").Limit(50).Find(&due).Error
	if err != nil {
		return err
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	for _, prep := range due {
		p := recordingMediaTask{prep.RunID, prep.ID, prep.DispatchVersion}
		id := recordingMediaTaskID(TypePrepareRecordingChunk, p)
		lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		exists, lookupErr := router.CloudTaskExists(lookupCtx, TypePrepareRecordingChunk, id)
		cancel()
		if lookupErr != nil {
			w.logger.Warn("Recording chunk delivery lookup failed", zap.String("task_id", id), zap.Error(lookupErr))
		}

		// A worker claim, another lookup or a new attempt wins over this check.
		query := pendingCloudChunk(w.DB.WithContext(ctx), p).Where("cloud_task_check_at = ?", prep.CloudTaskCheckAt)
		if exists || lookupErr != nil {
			err = query.Update("cloud_task_check_at", time.Now().UTC().Add(prepareChunkCheckDelay)).Error
		} else {
			err = failCloudChunkDelivery(query)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
