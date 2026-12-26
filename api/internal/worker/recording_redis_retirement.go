package worker

import (
	"context"

	"github.com/wod-strategist/api/internal/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const redisRecordingFailure = "기존 작업 큐가 종료되었습니다. 기록에서 분석을 다시 시작해 주세요."

// A recording can have a Cloud coordinator but Redis receipts, or the reverse.
// Once analysis owns the recording, only the current delivery matters.
func recordingNeedsRedis(tx *gorm.DB, run db.RecordingMediaRun) (bool, error) {
	if run.State == "MERGING" {
		return run.MergeBackend != db.MergeBackendCloudRunJobs, nil
	}
	if run.State == "PREPARING_ANALYSIS" {
		// The former coordinator need not run while a Cloud preparation
		// owns the input. Let it finish and keep its Job slot reserved.
		var cloudPreparing bool
		err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM analysis_video_preparations
			WHERE run_id = ? AND source_object = ? AND source_generation = ? AND preset_version = ?
			AND backend IN ('cloud_tasks','cloud_run_jobs') AND state IN ('PENDING','RUNNING'))`,
			run.ID, run.MergedObject, run.MergedGeneration, RecordingAnalysisPreset).Scan(&cloudPreparing).Error
		if err != nil || cloudPreparing {
			return false, err
		}
	}
	if run.State == "READY_FOR_ANALYSIS" {
		if run.AnalysisDispatched || !freshRecordingAnalysis(run) {
			return true, nil
		}
	}
	switch run.State {
	case "ANALYZING", recordingLegacyBatchState, recordingSubmitState, recordingCloudSubmitState,
		recordingPass2State, recordingSegmentsState, recordingFinalizeState:
		return true, nil
	}
	if recordingDelivery(run.State).kind != "" {
		return false, nil
	}
	if run.State != "RECORDING" && !run.CoordinateUseCloudTasks {
		return true, nil
	}
	var pending bool
	err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM chunk_media_preparations
			WHERE run_id = ? AND NOT use_cloud_tasks AND state IN ('PENDING','RUNNING'))
		OR EXISTS (SELECT 1 FROM analysis_video_preparations
			WHERE run_id = ? AND backend IN ('','redis') AND state IN ('PENDING','RUNNING'))
		OR EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = ? AND `+db.IncompleteRedisChunkAnalysisSQL+`)`,
		run.ID, run.ID, run.ID).Scan(&pending).Error
	return pending, err
}

// Recheck ownership under the same locks as manual retry. No queue operation
// belongs in this transaction. Completed artifacts and paid checkpoints survive.
func (w *Worker) retireRedisRecording(ctx context.Context, snapshot db.RecordingMediaRun) (bool, error) {
	if snapshot.State == "FAILED" {
		if snapshot.FailedStage == "redis" {
			return true, w.persistRecordingMediaFailure(ctx, snapshot.ID)
		}
		return false, nil
	}
	needed, err := recordingNeedsRedis(w.DB.WithContext(ctx), snapshot)
	if err != nil || !needed {
		return false, err
	}
	stopped := true
	err = db.WithSessionAutomaticWork(ctx, w.DB, snapshot.ProfileID, snapshot.SessionID, func(tx *gorm.DB) error {
		var run db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&run, snapshot.ID).Error; err != nil {
			return err
		}
		if run.State != snapshot.State || run.DispatchVersion != snapshot.DispatchVersion {
			return nil
		}
		if needed, err := recordingNeedsRedis(tx, run); err != nil || !needed {
			return err
		}
		if done, err := repairRecordingCompletion(tx, run); err != nil || done {
			return err
		}
		if err := failRedisRecordingInputs(tx, run.ID); err != nil {
			return err
		}
		if run.State == "RECORDING" {
			// The phone can still finish the manifest and admit Cloud chunks.
			stopped = false
			return nil
		}
		updates := recordingAnalysisTerminalUpdates("FAILED")
		updates["failed_stage"] = "redis"
		updates["safe_error"] = redisRecordingFailure
		updates["dispatch_version"] = gorm.Expr("dispatch_version + 1")
		return tx.Model(&run).Updates(updates).Error
	})
	if err != nil || !stopped {
		return stopped, err
	}
	return true, w.persistRecordingMediaFailure(ctx, snapshot.ID)
}

func failRedisRecordingInputs(tx *gorm.DB, runID uint) error {
	failed := map[string]any{
		"state": "FAILED", "safe_error": redisRecordingFailure, "lease_token": "",
		"lease_expires_at": nil, "next_attempt_at": nil, "cloud_task_check_at": nil,
		"dispatch_version": gorm.Expr("dispatch_version + 1"),
	}
	if err := tx.Model(&db.ChunkMediaPreparation{}).
		Where("run_id = ? AND NOT use_cloud_tasks AND state IN ('PENDING','RUNNING')", runID).
		Updates(failed).Error; err != nil {
		return err
	}
	if err := tx.Model(&db.AnalysisVideoPreparation{}).
		Where("run_id = ? AND backend IN ('','redis') AND state IN ('PENDING','RUNNING')", runID).
		Updates(failed).Error; err != nil {
		return err
	}
	var chunks []db.RecordingChunk
	if err := tx.Table("recording_chunks AS c").Where("c.run_id = ? AND "+db.IncompleteRedisChunkAnalysisSQL, runID).
		Where(`NOT EXISTS (SELECT 1 FROM chunk_analysis_results a WHERE a.profile_id = c.profile_id
			AND a.session_id = c.session_id AND a.file_path = c.source_uri AND a.status = 'FAILED')`).
		Find(&chunks).Error; err != nil {
		return err
	}
	if err := tx.Model(&db.RecordingChunk{}).Where("run_id = ? AND NOT ai_use_cloud_tasks AND NOT ai_dispatched", runID).
		Update("ai_dispatched", true).Error; err != nil {
		return err
	}
	return persistFailedChunkObservationsTx(tx, redisRecordingFailure, chunks...)
}
