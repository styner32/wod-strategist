package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/run/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	prepareAnalysisCloudTimeout = 2 * time.Minute
	prepareAnalysisCheckDelay   = 2 * time.Minute
)

func SelectPrepareAnalysisBackend(mergedBytes int64, queue QueueClient, jobEnabled bool) string {
	if mergedBytes > maxAnalysisVideoSizeBytes {
		if jobEnabled {
			return db.MergeBackendCloudRunJobs
		}
		return db.MergeBackendRedis
	}
	if router, _ := recordingBaseQueue(queue).(*RoutingQueueClient); router.RoutesToCloudTasks(TypePrepareAnalysisVideo) {
		return "cloud_tasks"
	}
	return db.MergeBackendRedis
}

func normalizePrepareAnalysisBackend(backend string) string {
	if backend == "" {
		return db.MergeBackendRedis
	}
	return backend
}

func pendingCloudPrepareAnalysis(conn *gorm.DB, p recordingMediaTask) *gorm.DB {
	return conn.Model(&db.AnalysisVideoPreparation{}).
		Where("id = ? AND run_id = ? AND dispatch_version = ?", p.PreparationID, p.RunID, p.DispatchVersion).
		Where("backend = 'cloud_tasks' AND state = 'PENDING' AND lease_token = ''")
}

func dispatchCloudPrepareAnalysis(ctx context.Context, database *gorm.DB, queue QueueClient, p recordingMediaTask) error {
	now := time.Now().UTC()
	checkAt := now.Add(prepareAnalysisCheckDelay).Truncate(time.Microsecond)
	result := pendingCloudPrepareAnalysis(database.WithContext(ctx), p).
		Where("cloud_task_check_at IS NULL AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", now).
		Where("EXISTS (SELECT 1 FROM recording_media_runs WHERE id = ? AND state = 'PREPARING_ANALYSIS')", p.RunID).
		Update("cloud_task_check_at", checkAt)
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}

	router, _ := queue.(*RoutingQueueClient)
	_, err := router.enqueueCloudTaskContext(ctx, asynq.NewTask(TypePrepareAnalysisVideo, recordingJSON(p)),
		asynq.TaskID(recordingMediaTaskID(TypePrepareAnalysisVideo, p)),
		asynq.Timeout(prepareAnalysisCloudTimeout), asynq.MaxRetry(0))
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err) {
		return nil
	}

	saveCtx, cancel := recordingCleanupContext(ctx, 5*time.Second)
	defer cancel()
	_, failErr := failCloudPrepareAnalysisDelivery(database.WithContext(saveCtx), p, &checkAt)
	return errors.Join(err, failErr)
}

func failAnalysisPreparationParentTx(tx *gorm.DB, run db.RecordingMediaRun, stage, message string) (bool, error) {
	result := tx.Model(&db.RecordingMediaRun{}).
		Where("id = ? AND state NOT IN ?", run.ID, []string{"CANCELLED", "COMPLETED", "FAILED"}).
		Updates(map[string]any{
			"state":            "FAILED",
			"failed_stage":     stage,
			"safe_error":       message,
			"lease_token":      "",
			"lease_expires_at": nil,
			"merge_job_slot":   0,
		})
	if result.Error != nil {
		return false, result.Error
	}
	parentFailed := result.RowsAffected > 0
	if !parentFailed {
		return false, nil
	}
	if err := closeUnclaimedCloudChunksTx(tx, run.ID, false, "Recording chunk analysis failed."); err != nil {
		return true, err
	}
	if run.MergedGeneration > 0 && !run.ActivityDispatched {
		var hasFailedCloudChunk bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = ? AND `+db.FailedCloudChunkAnalysisSQL+`)`, run.ID).Scan(&hasFailedCloudChunk).Error; err != nil {
			return true, err
		}
		if !hasFailedCloudChunk {
			return true, markPostMergeCloudCoordinateDirtyTx(tx, run.ID)
		}
	}
	return true, nil
}

func failCloudPrepareAnalysisDelivery(conn *gorm.DB, p recordingMediaTask, observedCheckAt *time.Time) (bool, error) {
	parentFailed := false
	err := conn.Transaction(func(tx *gorm.DB) error {
		var run db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND version = ? AND state = 'PREPARING_ANALYSIS'", p.RunID, db.RecordingMediaVersion).
			First(&run).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		query := pendingCloudPrepareAnalysis(tx, p)
		if observedCheckAt != nil {
			query = query.Where("cloud_task_check_at = ?", *observedCheckAt)
		}
		const message = "분석 영상 준비 작업을 전달하지 못했습니다."
		result := query.Updates(map[string]any{
			"state":               "FAILED",
			"safe_error":          message,
			"cloud_task_check_at": nil,
			"next_attempt_at":     nil,
		})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		var failErr error
		parentFailed, failErr = failAnalysisPreparationParentTx(tx, run, "analysis_preparation", message)
		return failErr
	})
	return parentFailed, err
}

func (w *Worker) recoverCloudPrepareAnalysis(ctx context.Context) error {
	parentCtx := ctx
	loopCtx, stop := context.WithTimeout(parentCtx, cloudLookupRecoveryBudget)
	defer stop()
	var due []db.AnalysisVideoPreparation
	err := w.DB.WithContext(loopCtx).Table("analysis_video_preparations p").
		Select("p.id, p.run_id, p.dispatch_version, p.cloud_task_check_at").
		Joins("JOIN recording_media_runs r ON r.id = p.run_id").
		Where("r.version = ? AND r.state = 'PREPARING_ANALYSIS'", db.RecordingMediaVersion).
		Where("p.backend = 'cloud_tasks' AND p.state = 'PENDING' AND p.cloud_task_check_at <= ?", time.Now().UTC()).
		Order("p.cloud_task_check_at, p.id").Limit(50).Find(&due).Error
	if err != nil {
		return err
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	var errs []error
	for _, prep := range due {
		if err := parentCtx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if cloudLookupBudgetExhausted(parentCtx, loopCtx) {
			break
		}
		var meta db.RecordingMediaRun
		if err := w.DB.WithContext(loopCtx).Select("id, profile_id, session_id").Where("id = ? AND version = ?", prep.RunID, db.RecordingMediaVersion).First(&meta).Error; err != nil {
			if loopCtx.Err() != nil && parentCtx.Err() == nil {
				break
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				errs = append(errs, err)
			}
			continue
		}
		if allowed, err := w.recordingRecoveryAllowed(loopCtx, meta); !allowed {
			if err != nil && loopCtx.Err() != nil && parentCtx.Err() == nil {
				break
			}
			errs = append(errs, err)
			continue
		}
		p := recordingMediaTask{prep.RunID, prep.ID, prep.DispatchVersion}
		id := recordingMediaTaskID(TypePrepareAnalysisVideo, p)
		lookupCtx, cancel := cloudLookupRPCContext(parentCtx, loopCtx)
		exists, lookupErr := router.CloudTaskExists(lookupCtx, TypePrepareAnalysisVideo, id)
		cancel()
		if lookupErr != nil && loopCtx.Err() != nil && parentCtx.Err() == nil {
			break
		}
		if lookupErr != nil {
			w.logger.Warn("Recording analysis preparation delivery lookup failed", zap.String("task_id", id), zap.Error(lookupErr))
		}
		writeCtx, writeCancel := cloudLookupWriteContext(parentCtx)
		if exists || (lookupErr != nil && !isPermanentCloudTaskLookupError(lookupErr)) {
			nextCheck := time.Now().UTC().Add(prepareAnalysisCheckDelay).Truncate(time.Microsecond)
			if err := pendingCloudPrepareAnalysis(w.DB.WithContext(writeCtx), p).
				Where("cloud_task_check_at = ?", prep.CloudTaskCheckAt).
				Update("cloud_task_check_at", nextCheck).Error; err != nil {
				errs = append(errs, err)
			}
			writeCancel()
			continue
		}
		if lookupErr != nil {
			errs = append(errs, fmt.Errorf("lookup %s: %w", id, lookupErr))
		}
		parentFailed, err := failCloudPrepareAnalysisDelivery(w.DB.WithContext(writeCtx), p, prep.CloudTaskCheckAt)
		if err != nil {
			writeCancel()
			errs = append(errs, err)
			continue
		}
		if parentFailed {
			if err := w.persistRecordingMediaFailure(writeCtx, prep.RunID); err != nil {
				errs = append(errs, fmt.Errorf("publish failure for run %d: %w", prep.RunID, err))
			}
		}
		writeCancel()
	}
	return errors.Join(errs...)
}

// RunPrepareAnalysisJob is the single-execution entry point for oversized analysis encodings.
// Unlike merges, analysis_video_preparations.dispatch_version starts at 0.
func (w *Worker) RunPrepareAnalysisJob(ctx context.Context, runID, prepID uint, dispatchVersion int64) error {
	if runID == 0 || prepID == 0 || dispatchVersion < 0 {
		return errors.New("missing prepare analysis job reservation")
	}
	p := recordingMediaTask{RunID: runID, PreparationID: prepID, DispatchVersion: dispatchVersion}
	return w.executePrepareAnalysisVideo(ctx, p, db.MergeBackendCloudRunJobs)
}

func (w *Worker) dispatchPrepareAnalysisJob(ctx context.Context, recording db.RecordingMediaRun, prep db.AnalysisVideoPreparation) error {
	if recording.MergeJobSlot > 0 {
		if prep.NextAttemptAt != nil && time.Now().Before(*prep.NextAttemptAt) {
			return nil
		}
		return w.failPendingPrepareAnalysisJob(ctx, recording, prep, "분석 영상 준비 작업이 시작되지 않았습니다.")
	}
	if w.MergeJobClient == nil || w.PrepareAnalysisJobName == "" {
		w.logger.Error("Missing Cloud Run prepare analysis job configuration", zap.Uint("run_id", recording.ID), zap.Uint("preparation_id", prep.ID))
		return w.failPendingPrepareAnalysisJob(ctx, recording, prep, "분석 영상 준비 작업을 시작하지 못했습니다.")
	}

	var reserved bool
	err := w.withSessionPublication(ctx, recording.ProfileID, recording.SessionID, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('media:merge:slots', 0))").Error; err != nil {
			return err
		}
		var slot int
		if err := tx.Raw(`
			SELECT candidate FROM generate_series(1, ?) AS candidate
			WHERE NOT EXISTS (
				SELECT 1 FROM recording_media_runs
				WHERE state IN ('MERGING', 'PREPARING_ANALYSIS') AND merge_job_slot = candidate
			)
			ORDER BY candidate LIMIT 1`, maxMergeJobSlots).Scan(&slot).Error; err != nil || slot == 0 {
			return err
		}
		now := time.Now().UTC()
		deadline := now.Add(mergeJobStartTimeout).Truncate(time.Microsecond)
		runResult := tx.Model(&db.RecordingMediaRun{}).
			Where("id = ? AND version = ? AND dispatch_version = ?", recording.ID, db.RecordingMediaVersion, recording.DispatchVersion).
			Where("state = 'PREPARING_ANALYSIS' AND merge_job_slot = 0").
			Update("merge_job_slot", slot)
		if runResult.Error != nil || runResult.RowsAffected == 0 {
			return runResult.Error
		}
		prepResult := pendingPrepareAnalysisJob(tx, recording, prep).
			Where("next_attempt_at IS NULL OR next_attempt_at <= ?", now).
			Update("next_attempt_at", deadline)
		if prepResult.Error != nil {
			return prepResult.Error
		}
		if prepResult.RowsAffected != 1 {
			return errRecordingMediaStale
		}
		reserved = true
		recording.MergeJobSlot = slot
		prep.NextAttemptAt = &deadline
		return nil
	})
	if errors.Is(err, errRecordingMediaStale) {
		return nil
	}
	if err != nil || !reserved {
		return err
	}

	request := &run.GoogleCloudRunV2RunJobRequest{
		Overrides: &run.GoogleCloudRunV2Overrides{
			ContainerOverrides: []*run.GoogleCloudRunV2ContainerOverride{{
				Name: "prepare-analysis",
				Env: []*run.GoogleCloudRunV2EnvVar{
					{Name: "PREPARE_ANALYSIS_RUN_ID", Value: strconv.FormatUint(uint64(recording.ID), 10)},
					{Name: "PREPARE_ANALYSIS_PREP_ID", Value: strconv.FormatUint(uint64(prep.ID), 10)},
					{Name: "PREPARE_ANALYSIS_DISPATCH_VERSION", Value: strconv.FormatInt(prep.DispatchVersion, 10)},
				},
			}},
		},
	}
	launchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	op, err := w.MergeJobClient.Projects.Locations.Jobs.Run(w.PrepareAnalysisJobName, request).Context(launchCtx).Do()
	log := w.logger.With(zap.Uint("run_id", recording.ID), zap.String("session_id", recording.SessionID),
		zap.Uint("preparation_id", prep.ID), zap.Int64("dispatch_version", prep.DispatchVersion), zap.Int("merge_job_slot", recording.MergeJobSlot))
	if err != nil {
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) || apiErr.Code >= 500 || apiErr.Code == http.StatusRequestTimeout {
			log.Warn("Recording analysis preparation launch uncertain, awaiting claim", zap.Error(err))
			return nil
		}
	} else if op.Error != nil {
		err = fmt.Errorf("prepare analysis job operation failed with code %d: %s", op.Error.Code, op.Error.Message)
	} else {
		log.Info("Recording analysis preparation job dispatched", zap.String("operation", op.Name))
		return nil
	}
	log.Error("Recording analysis preparation job rejected", zap.Error(err))
	return w.failPendingPrepareAnalysisJob(ctx, recording, prep, "분석 영상 준비 작업을 시작하지 못했습니다.")
}

func pendingPrepareAnalysisJob(tx *gorm.DB, recording db.RecordingMediaRun, prep db.AnalysisVideoPreparation) *gorm.DB {
	return tx.Model(&db.AnalysisVideoPreparation{}).
		Where("id = ? AND run_id = ? AND dispatch_version = ?", prep.ID, recording.ID, prep.DispatchVersion).
		Where("backend = ? AND state = 'PENDING' AND lease_token = ''", db.MergeBackendCloudRunJobs)
}

func (w *Worker) failPendingPrepareAnalysisJob(ctx context.Context, recording db.RecordingMediaRun, prep db.AnalysisVideoPreparation, message string) error {
	saveCtx, cancel := recordingCleanupContext(ctx, 10*time.Second)
	defer cancel()
	var parentFailed bool
	err := db.WithSessionAutomaticWork(saveCtx, w.DB, recording.ProfileID, recording.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND version = ?", recording.ID, db.RecordingMediaVersion).
			First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if current.State != "PREPARING_ANALYSIS" || current.DispatchVersion != recording.DispatchVersion || current.MergeJobSlot != recording.MergeJobSlot {
			return nil
		}
		// Recovery reads the parent and child separately. Only the observed
		// reservation may time out, even if a retry reuses the same slot.
		result := pendingPrepareAnalysisJob(tx, recording, prep).
			Where("next_attempt_at IS NOT DISTINCT FROM ?", prep.NextAttemptAt).
			Updates(map[string]any{
				"state":            "FAILED",
				"safe_error":       message,
				"next_attempt_at":  nil,
				"dispatch_version": gorm.Expr("dispatch_version + 1"),
			})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		var failErr error
		parentFailed, failErr = failAnalysisPreparationParentTx(tx, current, "analysis_preparation", message)
		return failErr
	})
	if err != nil || !parentFailed {
		return err
	}
	return w.persistRecordingMediaFailure(saveCtx, recording.ID)
}
