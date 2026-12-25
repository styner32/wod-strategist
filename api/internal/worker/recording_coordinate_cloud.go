package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	recordingCoordinateTimeout              = time.Minute
	recordingCoordinateLeaseDuration        = 90 * time.Second
	recordingCoordinateRecoveryPollInterval = time.Minute
)

// recordingCoordinateTask separates the run's execution epoch (DispatchVersion)
// from individual coordination wakeups (CoordinateSeq) so repeated evaluations
// in the same state never collide on Cloud Tasks task names.
type recordingCoordinateTask struct {
	RunID           uint  `json:"run_id"`
	DispatchVersion int64 `json:"dispatch_version"`
	CoordinateSeq   int64 `json:"coordinate_seq"`
}

func recordingCoordinateTaskID(runID uint, dispatchVersion, coordinateSeq int64) string {
	return fmt.Sprintf("recording:%d:coordinate:v%d:s%d", runID, dispatchVersion, coordinateSeq)
}

func needsRecordingCoordination(run db.RecordingMediaRun, now time.Time) bool {
	switch run.State {
	case "WAITING_PREPARATION", "MERGED", "PREPARING_ANALYSIS":
		return true
	case "READY_FOR_ANALYSIS":
		return !run.AnalysisDispatched
	case "MERGING":
		return run.CoordinateUseCloudTasks &&
			run.MergeBackend == db.MergeBackendCloudRunJobs &&
			run.LeaseToken == "" &&
			run.MergeJobSlot == 0 &&
			(run.NextAttemptAt == nil || !run.NextAttemptAt.After(now))
	case "FAILED":
		return run.FailedStage != "chunk_analysis" && run.FailedStage != "redis" && run.MergedGeneration > 0 && !run.ActivityDispatched
	default:
		return false
	}
}

func markCloudCoordinateDirtyTx(tx *gorm.DB, runID uint) error {
	return tx.Model(&db.RecordingMediaRun{}).
		Where("id = ? AND version = ? AND coordinate_use_cloud_tasks AND state NOT IN ('RECORDING','COMPLETED','CANCELLED')", runID, db.RecordingMediaVersion).
		Updates(map[string]any{"coordinate_dirty": true, "updated_at": time.Now().UTC()}).Error
}

func markChunkPrepCoordinateDirtyTx(tx *gorm.DB, runID uint) error {
	return tx.Model(&db.RecordingMediaRun{}).
		Where("id = ? AND version = ? AND coordinate_use_cloud_tasks AND state = 'WAITING_PREPARATION'", runID, db.RecordingMediaVersion).
		Where(`NOT EXISTS (SELECT 1 FROM recording_chunks WHERE run_id = ? AND NOT probe_ready)
			AND NOT EXISTS (SELECT 1 FROM chunk_media_preparations WHERE run_id = ? AND state IN ('PENDING', 'RUNNING'))`, runID, runID).
		Updates(map[string]any{"coordinate_dirty": true, "updated_at": time.Now().UTC()}).Error
}

func markPostMergeCloudCoordinateDirtyTx(tx *gorm.DB, runID uint) error {
	return tx.Model(&db.RecordingMediaRun{}).
		Where("id = ? AND version = ? AND coordinate_use_cloud_tasks", runID, db.RecordingMediaVersion).
		Where(`state IN ('MERGED','PREPARING_ANALYSIS','READY_FOR_ANALYSIS')
			OR (state = 'FAILED' AND failed_stage NOT IN ('chunk_analysis','redis') AND merged_generation > 0 AND NOT activity_dispatched)`).
		Updates(map[string]any{"coordinate_dirty": true, "updated_at": time.Now().UTC()}).Error
}

// dispatchCloudRecordingCoordinate reserves one monotonic sequence number outside
// the profile lock before sending a named Cloud Task. A definite rejection clears
// only this unclaimed reservation while leaving coordinate_dirty=true for retry.
func dispatchCloudRecordingCoordinate(ctx context.Context, database *gorm.DB, queue QueueClient, runID uint) error {
	now := time.Now().UTC()
	checkAt := now.Add(recordingCloudCheckDelay).Truncate(time.Microsecond)
	var reserved struct {
		DispatchVersion int64
		CoordinateSeq   int64
	}
	err := database.WithContext(ctx).Raw(`
		UPDATE recording_media_runs
		SET coordinate_seq = coordinate_seq + 1,
		    coordinate_check_at = ?,
		    updated_at = ?
		WHERE id = ? AND version = ?
		  AND coordinate_use_cloud_tasks
		  AND coordinate_dirty
		  AND coordinate_lease_token = ''
		  AND coordinate_check_at IS NULL
		  AND (
		      state IN ('WAITING_PREPARATION', 'MERGED', 'PREPARING_ANALYSIS')
		      OR (state = 'READY_FOR_ANALYSIS' AND NOT analysis_dispatched)
		      OR (state = 'MERGING' AND merge_backend = ? AND lease_token = '' AND merge_job_slot = 0 AND (next_attempt_at IS NULL OR next_attempt_at <= ?))
		      OR (state = 'FAILED' AND failed_stage NOT IN ('chunk_analysis','redis') AND merged_generation > 0 AND NOT activity_dispatched
		          AND (failed_stage = 'duration'
		               OR NOT EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = recording_media_runs.id AND `+db.FailedCloudChunkAnalysisSQL+`)))
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM analysis_results a
		      WHERE a.profile_id = recording_media_runs.profile_id
		        AND a.session_id = recording_media_runs.session_id
		        AND (a.archived_at IS NOT NULL OR a.automatic_processing_cancelled_at IS NOT NULL)
		  )
		RETURNING dispatch_version, coordinate_seq
	`, checkAt, now, runID, db.RecordingMediaVersion, db.MergeBackendCloudRunJobs, now).Scan(&reserved).Error
	if err != nil || reserved.CoordinateSeq == 0 {
		return err
	}

	payload := recordingCoordinateTask{
		RunID:           runID,
		DispatchVersion: reserved.DispatchVersion,
		CoordinateSeq:   reserved.CoordinateSeq,
	}
	taskID := recordingCoordinateTaskID(runID, reserved.DispatchVersion, reserved.CoordinateSeq)
	router, _ := queue.(*RoutingQueueClient)
	_, err = router.enqueueCloudTaskContext(ctx, asynq.NewTask(TypeCoordinateRecordingMedia, recordingJSON(payload)),
		asynq.TaskID(taskID),
		asynq.Timeout(recordingCoordinateTimeout),
		asynq.MaxRetry(0))
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err) {
		return nil
	}

	releaseCtx, cancel := recordingCleanupContext(ctx, 5*time.Second)
	defer cancel()
	releaseErr := database.WithContext(releaseCtx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND coordinate_use_cloud_tasks AND coordinate_seq = ? AND coordinate_lease_token = '' AND coordinate_check_at = ?",
			runID, reserved.CoordinateSeq, checkAt).
		UpdateColumn("coordinate_check_at", nil).Error
	return errors.Join(err, releaseErr)
}

func (w *Worker) handleCloudCoordinateRecordingMedia(ctx context.Context, task *asynq.Task) error {
	var p recordingCoordinateTask
	if task == nil || json.Unmarshal(task.Payload(), &p) != nil || p.RunID == 0 || p.DispatchVersion < 0 || p.CoordinateSeq < 1 {
		return asynq.SkipRetry
	}

	var run db.RecordingMediaRun
	var token string
	err := w.withTaskClaim(ctx, true, func(owner *Worker) error {
		var meta db.RecordingMediaRun
		if err := owner.DB.WithContext(ctx).
			Select("id, profile_id, session_id").
			Where("id = ? AND version = ?", p.RunID, db.RecordingMediaVersion).
			First(&meta).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errRecordingMediaStale
			}
			return err
		}
		return db.WithSessionAutomaticWork(ctx, owner.DB, meta.ProfileID, meta.SessionID, func(tx *gorm.DB) error {
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id = ? AND version = ?", p.RunID, db.RecordingMediaVersion).
				First(&run).Error; err != nil {
				return err
			}
			if run.State == "CANCELLED" || run.State == "COMPLETED" ||
				!run.CoordinateUseCloudTasks ||
				run.DispatchVersion != p.DispatchVersion ||
				run.CoordinateSeq != p.CoordinateSeq ||
				run.CoordinateLeaseToken != "" ||
				run.CoordinateCheckAt == nil {
				return errRecordingMediaStale
			}
			now := time.Now().UTC()
			token = uuid.NewString()
			expires := now.Add(recordingCoordinateLeaseDuration).Truncate(time.Microsecond)
			run.CoordinateLeaseToken = token
			run.CoordinateCheckAt = &expires
			run.CoordinateDirty = false
			run.CoordinateExecutionBackend = "cloud_tasks"
			return tx.Model(&run).Updates(map[string]any{
				"coordinate_lease_token":       token,
				"coordinate_check_at":          expires,
				"coordinate_dirty":             false,
				"coordinate_execution_backend": "cloud_tasks",
				"updated_at":                   now,
			}).Error
		})
	})
	if recordingMediaIgnored(err) {
		return nil
	}
	if err != nil {
		return err
	}

	// Do not filter by DispatchVersion: coordinateRecordingPreparation advances
	// dispatch_version when moving WAITING_PREPARATION -> MERGING.
	current := func(checkCtx context.Context) (bool, error) {
		conn := w.DB
		if tx, ok := checkCtx.Value(sessionPublicationTransactionKey{}).(*gorm.DB); ok {
			conn = tx
		}
		var count int64
		err := conn.WithContext(checkCtx).Model(&db.RecordingMediaRun{}).
			Where("id = ? AND version = ? AND coordinate_use_cloud_tasks AND coordinate_seq = ? AND coordinate_lease_token = ? AND coordinate_check_at > NOW()",
				run.ID, db.RecordingMediaVersion, p.CoordinateSeq, token).
			Count(&count).Error
		return count == 1, err
	}
	workCtx, cancel := w.bindSessionWorkContext(ctx, &sessionWorkGuard{
		database:     w.DB,
		sessionID:    run.SessionID,
		profileID:    run.ProfileID,
		automatic:    true,
		stillCurrent: current,
	})
	defer cancel()

	scoped := w.scopedSessionWorker(workCtx)
	var workErr error
	switch {
	case run.State == "WAITING_PREPARATION":
		workErr = scoped.coordinateRecordingPreparation(workCtx, run)
	case run.State == "MERGING" && run.MergeBackend == db.MergeBackendCloudRunJobs && run.LeaseToken == "":
		workErr = scoped.dispatchMergeJob(workCtx, run)
	case run.MergedGeneration > 0:
		workErr = scoped.coordinateRecordingAnalysis(workCtx, run)
	}
	if workErr == nil {
		workErr = scoped.persistRecordingMediaFailure(workCtx, run.ID)
	}

	cancelled := errors.Is(workErr, db.ErrSessionWorkCancelled) || errors.Is(context.Cause(workCtx), db.ErrSessionWorkCancelled)
	releaseCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	releaseUpdates := map[string]any{
		"coordinate_lease_token": "",
		"coordinate_check_at":    nil,
	}
	switch {
	case cancelled:
		releaseUpdates["coordinate_dirty"] = false
	case workErr != nil && !errors.Is(workErr, errRecordingMediaStale):
		releaseUpdates["coordinate_check_at"] = time.Now().UTC().Add(recordingCloudCheckDelay).Truncate(time.Microsecond)
	}
	releaseErr := w.DB.WithContext(releaseCtx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND coordinate_seq = ? AND coordinate_lease_token = ?", run.ID, p.CoordinateSeq, token).
		Updates(releaseUpdates).Error
	if releaseErr != nil {
		return errors.Join(workErr, releaseErr)
	}
	if cancelled {
		return nil
	}
	if workErr != nil && !errors.Is(workErr, errRecordingMediaStale) {
		return sessionWorkResult(workCtx, workErr)
	}
	if workErr != nil {
		return nil
	}
	return sessionWorkResult(workCtx, DispatchRecordingMedia(workCtx, w.DB, w.QueueClient, run.ID))
}

func (w *Worker) recoverCloudRecordingCoordinate(ctx context.Context) error {
	parentCtx := ctx
	loopCtx, cancel := context.WithTimeout(parentCtx, cloudLookupRecoveryBudget)
	defer cancel()
	var due []db.RecordingMediaRun
	err := w.DB.WithContext(loopCtx).
		Where("version = ? AND coordinate_use_cloud_tasks AND coordinate_check_at IS NOT NULL AND coordinate_check_at <= NOW()", db.RecordingMediaVersion).
		Where("state NOT IN ('CANCELLED','COMPLETED')").
		Order("coordinate_check_at, id").Limit(50).Find(&due).Error
	if err != nil {
		return err
	}
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	var errs []error
	for _, run := range due {
		if err := parentCtx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if cloudLookupBudgetExhausted(parentCtx, loopCtx) {
			break
		}
		allowed, err := w.recordingRecoveryAllowed(loopCtx, run)
		if !allowed {
			if err != nil && loopCtx.Err() != nil && parentCtx.Err() == nil {
				break
			}
			errs = append(errs, err)
			continue
		}
		if run.CoordinateLeaseToken != "" {
			writeCtx, writeCancel := cloudLookupWriteContext(parentCtx)
			if err := w.DB.WithContext(writeCtx).Model(&db.RecordingMediaRun{}).
				Where("id = ? AND coordinate_seq = ? AND coordinate_lease_token = ? AND coordinate_check_at = ?",
					run.ID, run.CoordinateSeq, run.CoordinateLeaseToken, run.CoordinateCheckAt).
				Updates(map[string]any{
					"coordinate_lease_token": "",
					"coordinate_check_at":    nil,
					"coordinate_dirty":       true,
				}).Error; err != nil {
				errs = append(errs, err)
			}
			writeCancel()
			continue
		}
		taskID := recordingCoordinateTaskID(run.ID, run.DispatchVersion, run.CoordinateSeq)
		lookupCtx, stop := cloudLookupRPCContext(parentCtx, loopCtx)
		exists, lookupErr := router.CloudTaskExists(lookupCtx, TypeCoordinateRecordingMedia, taskID)
		stop()
		if lookupErr != nil && loopCtx.Err() != nil && parentCtx.Err() == nil {
			break
		}
		if lookupErr != nil {
			w.logger.Warn("Recording coordinate delivery lookup failed",
				zap.Uint("run_id", run.ID), zap.String("task_id", taskID), zap.Error(lookupErr))
			if isPermanentCloudTaskLookupError(lookupErr) {
				errs = append(errs, fmt.Errorf("lookup %s: %w", taskID, lookupErr))
			}
		}
		writeCtx, writeCancel := cloudLookupWriteContext(parentCtx)
		guard := w.DB.WithContext(writeCtx).Model(&db.RecordingMediaRun{}).
			Where("id = ? AND coordinate_seq = ? AND coordinate_lease_token = '' AND coordinate_check_at = ?",
				run.ID, run.CoordinateSeq, run.CoordinateCheckAt)
		if exists || lookupErr != nil {
			nextCheck := time.Now().UTC().Add(recordingCloudCheckDelay).Truncate(time.Microsecond)
			if err := guard.UpdateColumn("coordinate_check_at", nextCheck).Error; err != nil {
				errs = append(errs, err)
			}
			writeCancel()
			continue
		}
		if err := guard.Updates(map[string]any{
			"coordinate_check_at": nil,
			"coordinate_dirty":    true,
		}).Error; err != nil {
			errs = append(errs, err)
		}
		writeCancel()
	}
	return errors.Join(errs...)
}

// maybeMarkCloudCoordinateDirtyForRecovery re-arms an idle Cloud-coordinated run
// only when recovery sees durable readiness or an aging legacy Redis chunk.
func (w *Worker) maybeMarkCloudCoordinateDirtyForRecovery(ctx context.Context, run db.RecordingMediaRun) error {
	now := time.Now().UTC()
	if !run.CoordinateUseCloudTasks || run.CoordinateDirty || run.CoordinateLeaseToken != "" || run.CoordinateCheckAt != nil || !needsRecordingCoordination(run, now) {
		return nil
	}
	ready := false
	switch run.State {
	case "MERGED":
		ready = true
	case "MERGING":
		var occupied int64
		if err := w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
			Where("state IN ('MERGING', 'PREPARING_ANALYSIS') AND merge_job_slot > 0").Count(&occupied).Error; err != nil {
			return err
		}
		ready = occupied < maxMergeJobSlots
	case "WAITING_PREPARATION":
		if err := w.DB.WithContext(ctx).Raw(`
			SELECT EXISTS (
				SELECT 1 FROM chunk_media_preparations WHERE run_id = ? AND state = 'FAILED'
			) OR (
				NOT EXISTS (SELECT 1 FROM recording_chunks WHERE run_id = ? AND NOT probe_ready)
				AND NOT EXISTS (SELECT 1 FROM chunk_media_preparations WHERE run_id = ? AND state IN ('PENDING', 'RUNNING'))
			)
		`, run.ID, run.ID, run.ID).Scan(&ready).Error; err != nil {
			return err
		}
	case "PREPARING_ANALYSIS", "READY_FOR_ANALYSIS", "FAILED":
		if run.State == "PREPARING_ANALYSIS" && run.MergeJobSlot == 0 {
			var pendingJob int64
			if err := w.DB.WithContext(ctx).Model(&db.AnalysisVideoPreparation{}).
				Where("run_id = ? AND source_object = ? AND source_generation = ? AND preset_version = ?",
					run.ID, run.MergedObject, run.MergedGeneration, RecordingAnalysisPreset).
				Where("backend = ? AND state = 'PENDING' AND lease_token = '' AND (next_attempt_at IS NULL OR next_attempt_at <= ?)",
					db.MergeBackendCloudRunJobs, now).
				Count(&pendingJob).Error; err != nil {
				return err
			}
			if pendingJob > 0 {
				var occupied int64
				if err := w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
					Where("state IN ('MERGING', 'PREPARING_ANALYSIS') AND merge_job_slot > 0").Count(&occupied).Error; err != nil {
					return err
				}
				if occupied < maxMergeJobSlots {
					ready = true
					break
				}
			}
		}
		if run.State == "PREPARING_ANALYSIS" && run.ActivityDispatched {
			return nil
		}
		var err error
		ready, err = w.postMergeChunksReadyForRecovery(ctx, run, now)
		if err != nil {
			return err
		}
	}
	if !ready {
		return nil
	}
	return w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
		Where("id = ? AND version = ? AND coordinate_use_cloud_tasks AND NOT coordinate_dirty AND coordinate_lease_token = '' AND coordinate_check_at IS NULL",
			run.ID, db.RecordingMediaVersion).
		UpdateColumn("coordinate_dirty", true).Error
}

func (w *Worker) postMergeChunksReadyForRecovery(ctx context.Context, run db.RecordingMediaRun, now time.Time) (bool, error) {
	var stats struct {
		CloudOutstanding bool
		CloudFailed      bool
		AllTerminal      bool
		HasPendingRedis  bool
	}
	if err := w.DB.WithContext(ctx).Raw(`
		SELECT
			COALESCE(BOOL_OR(c.ai_use_cloud_tasks AND (NOT c.ai_dispatched OR c.ai_check_at IS NOT NULL)), false) AS cloud_outstanding,
			COALESCE(BOOL_OR(`+db.FailedCloudChunkAnalysisSQL+`), false) AS cloud_failed,
			COALESCE(BOOL_AND(EXISTS (
				SELECT 1 FROM chunk_analysis_results a
				WHERE a.profile_id = c.profile_id AND a.session_id = c.session_id
				  AND a.file_path = c.source_uri AND a.status IN ('COMPLETED', 'FAILED')
			)), true) AS all_terminal,
			COALESCE(BOOL_OR(NOT c.ai_use_cloud_tasks AND NOT EXISTS (
				SELECT 1 FROM chunk_analysis_results a
				WHERE a.profile_id = c.profile_id AND a.session_id = c.session_id
				  AND a.file_path = c.source_uri AND a.status IN ('COMPLETED', 'FAILED')
			)), false) AS has_pending_redis
		FROM recording_chunks c
		WHERE c.run_id = ?
	`, run.ID).Scan(&stats).Error; err != nil {
		return false, err
	}
	if stats.CloudOutstanding || (run.State == "FAILED" && run.FailedStage != "duration" && stats.CloudFailed) {
		return false, nil
	}
	if stats.AllTerminal {
		// A failed Cloud chunk blocks review. Input readiness wakes the
		// coordinator to publish the failure with a reusable video.
		return run.State != "PREPARING_ANALYSIS" || !stats.CloudFailed, nil
	}
	return stats.HasPendingRedis && !run.UpdatedAt.After(now.Add(-recordingCoordinateRecoveryPollInterval)), nil
}
