package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/media"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	LegacyRecordingPass2QueueName      = "video:pass2"
	RecordingPass2QueueName            = "video:stages"
	TypeRecordingPass2Poll             = config.CloudTasksTaskPass2Poll
	TypeRecordingPass2Segment          = config.CloudTasksTaskPass2Segment
	TypeRecordingFinalize              = config.CloudTasksTaskFinalize
	recordingLegacyBatchState          = "PASS2_BATCH"
	recordingCloudAnalysisState        = "CLOUD_ANALYZING"
	recordingCloudSubmitRedisPollState = "CLOUD_SUBMIT_REDIS_POLL"
	recordingCloudSubmitCloudPollState = "CLOUD_SUBMIT_CLOUD_POLL"
	recordingSubmitState               = "PASS2_SUBMIT"
	recordingPass2State                = "PASS2_POLL"
	recordingCloudPollState            = "PASS2_CLOUD_POLL"
	recordingCloudSubmitState          = "PASS2_CLOUD_SUBMIT"
	recordingSegmentsState             = "PASS2_SEGMENTS"
	recordingCloudSegmentsState        = "PASS2_CLOUD_SEGMENTS"
	recordingFinalizeState             = "FINALIZING"
	recordingCloudFinalizeState        = "CLOUD_FINALIZING"
	RecordingChunkQueueName            = "media:chunk"
	RecordingSessionQueueName          = "media:session"
	TypePrepareRecordingChunk          = config.CloudTasksTaskPrepareChunk
	TypeCoordinateRecordingMedia       = config.CloudTasksTaskCoordinate
	TypeMergeRecordingMedia            = "media:merge"
	TypePrepareAnalysisVideo           = config.CloudTasksTaskPrepareAnalysis
	recordingConcatRecipe              = "concat-v1"
	RecordingAnalysisPreset            = "h264-720w30-crf28-aac64-v1"
	recordingMediaLeaseDuration        = 2 * time.Minute
	recordingMediaHeartbeatInterval    = 30 * time.Second
	recordingMediaMaxAttempts          = 3
	prepareChunkTimeout                = 5 * time.Minute
)

var errRecordingMediaStale = errors.New("recording media delivery is no longer current")
var errRecordingLeaseExpired = errors.New("media attempt lease expired")

type recordingMediaTask struct {
	RunID           uint  `json:"run_id"`
	PreparationID   uint  `json:"preparation_id,omitempty"`
	DispatchVersion int64 `json:"dispatch_version"`
}

type recordingConcatProfile struct {
	Width        int  `json:"width"`
	Height       int  `json:"height"`
	IncludeAudio bool `json:"include_audio"`
}

func recordingJSON(value any) db.JSONDocument {
	data, _ := json.Marshal(value)
	return db.JSONDocument(data)
}

func recordingProfileKey(profile recordingConcatProfile) string {
	digest := sha256.Sum256(append([]byte(recordingConcatRecipe+":"), recordingJSON(profile)...))
	return hex.EncodeToString(digest[:])
}

func recordingAnalysisTaskID(runID, preparationID uint, dispatchVersion int64) string {
	return fmt.Sprintf("recording:%d:analysis:%d:%d", runID, preparationID, dispatchVersion)
}

func recordingMediaTaskID(kind string, payload recordingMediaTask) string {
	return fmt.Sprintf("recording:%d:%s:%d:%d", payload.RunID, kind, payload.PreparationID, payload.DispatchVersion)
}

func recordingBaseQueue(queue QueueClient) QueueClient {
	if guarded, ok := queue.(*sessionWorkQueue); ok {
		return guarded.QueueClient
	}
	return queue
}

func enqueueRecordingMedia(queue QueueClient, kind string, payload recordingMediaTask) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	opts := []asynq.Option{asynq.MaxRetry(0)}
	switch kind {
	case TypePrepareRecordingChunk:
		opts = append(opts, asynq.Queue(RecordingChunkQueueName), asynq.Timeout(prepareChunkTimeout))
	case TypeCoordinateRecordingMedia:
		opts = append(opts, asynq.Timeout(time.Minute), asynq.Unique(time.Minute))
	case TypeMergeRecordingMedia:
		opts = append(opts, asynq.Queue(RecordingSessionQueueName), asynq.Timeout(time.Hour))
	case TypePrepareAnalysisVideo:
		opts = append(opts, asynq.Queue(RecordingSessionQueueName), asynq.Timeout(45*time.Minute))
	default:
		return errors.New("unknown recording media task")
	}
	if kind != TypeCoordinateRecordingMedia {
		opts = append(opts, asynq.TaskID(recordingMediaTaskID(kind, payload)), asynq.Retention(24*time.Hour))
	}
	task := asynq.NewTask(kind, data, opts...)
	// Only Redis-owned preparations reach this path, including rows from
	// before the producer flag changed.
	if router, ok := queue.(*RoutingQueueClient); ok && (kind == TypePrepareRecordingChunk || kind == TypePrepareAnalysisVideo) {
		_, err = router.enqueueFallback(task)
	} else {
		_, err = queue.Enqueue(task)
	}
	if errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, asynq.ErrDuplicateTask) {
		return nil
	}
	return err
}

// DispatchRecordingMedia publishes the durable outbox after ingress commits.
// Repeating it is safe; recovery also calls it after a queue outage or restart.
func DispatchRecordingMedia(ctx context.Context, database *gorm.DB, queue QueueClient, runID uint) error {
	queue = recordingBaseQueue(queue)
	skipRedis := RedisQueueDisabled(queue)
	var run db.RecordingMediaRun
	if err := database.WithContext(ctx).Where("id = ? AND version = ?", runID, db.RecordingMediaVersion).First(&run).Error; err != nil {
		return err
	}
	if run.State == "CANCELLED" || run.State == "COMPLETED" {
		return nil
	}
	// Cloud Run owns the merge, but unsent chunk work can still be due.
	now := time.Now().UTC()
	if run.State == "RECORDING" ||
		(run.State == "WAITING_PREPARATION" && run.CoordinateUseCloudTasks && (!run.CoordinateDirty || run.CoordinateLeaseToken != "" || run.CoordinateCheckAt != nil)) ||
		(run.State == "MERGING" && run.MergeBackend == db.MergeBackendCloudRunJobs &&
			(!run.CoordinateDirty || !needsRecordingCoordination(run, now))) {
		var hasPending bool
		if err := database.WithContext(ctx).Raw(`
			SELECT EXISTS (
				SELECT 1 FROM recording_chunks WHERE run_id = ? AND ai_dispatched = false
			) OR EXISTS (
				SELECT 1 FROM chunk_media_preparations WHERE run_id = ? AND state = 'PENDING' AND cloud_task_check_at IS NULL AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
			)
		`, run.ID, run.ID, now).Scan(&hasPending).Error; err != nil {
			return err
		}
		if !hasPending {
			return nil
		}
	}
	var cloudChunks []recordingMediaTask
	var cloudAnalyses []recordingMediaTask
	var cloudAnalysis []db.RecordingChunk
	var dispatchCloudCoordinate bool
	var dispatchErr error
	err := db.WithSessionAutomaticWork(ctx, database, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		if err := tx.Where("id = ? AND version = ?", runID, db.RecordingMediaVersion).First(&run).Error; err != nil {
			return err
		}
		if run.State == "CANCELLED" || run.State == "COMPLETED" {
			return nil
		}
		now := time.Now().UTC()
		if run.State != "FAILED" {
			var chunks []db.RecordingChunk
			if err := tx.Where("run_id = ? AND ai_dispatched = ?", run.ID, false).Order("capture_order ASC").Find(&chunks).Error; err != nil {
				return err
			}
			for _, chunk := range chunks {
				if chunk.AIUseCloudTasks {
					cloudAnalysis = append(cloudAnalysis, chunk)
					continue
				}
				if skipRedis {
					continue
				}
				var payload VideoAnalysisPayload
				if err := json.Unmarshal(chunk.AIPayload, &payload); err != nil {
					return err
				}
				payload.MediaRunID, payload.RecordingChunkID, payload.SourceGeneration = run.ID, chunk.ID, chunk.SourceGeneration
				data, err := json.Marshal(payload)
				if err != nil {
					return err
				}
				_, err = queue.Enqueue(asynq.NewTask(chunk.AIType, data), asynq.TaskID(fmt.Sprintf("recording:%d:chunk-ai:%d", run.ID, chunk.ID)), asynq.Retention(24*time.Hour))
				if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
					return err
				}
				if err := tx.Model(&db.RecordingChunk{}).Where("id = ?", chunk.ID).Update("ai_dispatched", true).Error; err != nil {
					return err
				}
			}
			var chunksToPrepare []db.ChunkMediaPreparation
			if err := tx.Where("run_id = ? AND state = 'PENDING' AND cloud_task_check_at IS NULL AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", run.ID, now).Order("id").Find(&chunksToPrepare).Error; err != nil {
				return err
			}
			for _, preparation := range chunksToPrepare {
				payload := recordingMediaTask{run.ID, preparation.ID, preparation.DispatchVersion}
				if preparation.UseCloudTasks {
					cloudChunks = append(cloudChunks, payload)
					continue
				}
				if skipRedis {
					continue
				}
				if err := enqueueRecordingMedia(queue, TypePrepareRecordingChunk, payload); err != nil {
					return err
				}
			}
		}
		if run.State == "MERGING" && run.MergeBackend != db.MergeBackendCloudRunJobs && run.LeaseToken == "" && (run.NextAttemptAt == nil || !run.NextAttemptAt.After(now)) {
			if !skipRedis {
				return enqueueRecordingMedia(queue, TypeMergeRecordingMedia, recordingMediaTask{RunID: run.ID, DispatchVersion: run.DispatchVersion})
			}
		}
		var analyses []db.AnalysisVideoPreparation
		if run.State != "FAILED" {
			if err := tx.Where("run_id = ? AND state = ? AND cloud_task_check_at IS NULL AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", run.ID, "PENDING", now).Find(&analyses).Error; err != nil {
				return err
			}
		}
		for _, preparation := range analyses {
			payload := recordingMediaTask{run.ID, preparation.ID, preparation.DispatchVersion}
			switch preparation.Backend {
			case "cloud_tasks":
				cloudAnalyses = append(cloudAnalyses, payload)
			case db.MergeBackendCloudRunJobs:
				// The coordinator and its recovery sweep launch Jobs.
			default:
				if skipRedis {
					continue
				}
				if err := enqueueRecordingMedia(queue, TypePrepareAnalysisVideo, payload); err != nil {
					return err
				}
			}
		}
		if needsRecordingCoordination(run, now) {
			if run.State == "FAILED" && run.FailedStage != "duration" {
				var hasFailedCloudChunk bool
				if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = ? AND `+db.FailedCloudChunkAnalysisSQL+`)`, run.ID).Scan(&hasFailedCloudChunk).Error; err != nil {
					return err
				}
				if hasFailedCloudChunk {
					return nil
				}
			}
			if run.CoordinateUseCloudTasks {
				if run.CoordinateDirty && run.CoordinateLeaseToken == "" && run.CoordinateCheckAt == nil {
					dispatchCloudCoordinate = true
				}
				return nil
			}
			if skipRedis {
				return nil
			}
			// A Redis coordinator outage must not block independent Cloud Tasks
			// deliveries. Report the error after publishing the committed work.
			dispatchErr = enqueueRecordingMedia(queue, TypeCoordinateRecordingMedia, recordingMediaTask{RunID: run.ID, DispatchVersion: run.DispatchVersion})
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Never hold the profile lock during a Cloud Tasks request. Reserve each
	// delivery just before sending, so a cancelled kick leaves the rest due.
	for _, chunk := range cloudAnalysis {
		if err := dispatchCloudChunkAnalysis(ctx, database, queue, chunk); err != nil {
			dispatchErr = errors.Join(dispatchErr, err)
			break
		}
	}
	for _, payload := range cloudChunks {
		if err := dispatchCloudChunk(ctx, database, queue, payload); err != nil {
			dispatchErr = errors.Join(dispatchErr, err)
		}
	}
	for _, payload := range cloudAnalyses {
		if err := dispatchCloudPrepareAnalysis(ctx, database, queue, payload); err != nil {
			dispatchErr = errors.Join(dispatchErr, err)
		}
	}
	if dispatchCloudCoordinate {
		if err := dispatchCloudRecordingCoordinate(ctx, database, queue, run.ID); err != nil {
			dispatchErr = errors.Join(dispatchErr, err)
		}
	}
	return dispatchErr
}

func parseRecordingMediaTask(task *asynq.Task) (recordingMediaTask, error) {
	var payload recordingMediaTask
	if task == nil || json.Unmarshal(task.Payload(), &payload) != nil || payload.RunID == 0 {
		return payload, asynq.SkipRetry
	}
	return payload, nil
}

func (w *Worker) loadRecordingMediaTask(ctx context.Context, task *asynq.Task) (recordingMediaTask, db.RecordingMediaRun, error) {
	payload, err := parseRecordingMediaTask(task)
	if err != nil {
		return payload, db.RecordingMediaRun{}, err
	}
	run, err := w.loadRecordingMediaRun(ctx, payload.RunID)
	return payload, run, err
}

func (w *Worker) loadRecordingMediaRun(ctx context.Context, runID uint) (db.RecordingMediaRun, error) {
	var run db.RecordingMediaRun
	if err := w.DB.WithContext(ctx).Where("id = ? AND version = ?", runID, db.RecordingMediaVersion).First(&run).Error; err != nil {
		return run, err
	}
	if err := db.SessionAutomaticWorkAllowed(ctx, w.DB, run.ProfileID, run.SessionID); err != nil {
		return run, err
	}
	if run.State == "CANCELLED" || run.State == "COMPLETED" {
		return run, errRecordingMediaStale
	}
	return run, nil
}

func (w *Worker) claimRecordingMedia(ctx context.Context, run db.RecordingMediaRun, table string, id uint, version int64, expectedState string) (string, error) {
	token := uuid.NewString()
	err := w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND version = ?", run.ID, db.RecordingMediaVersion).First(&current).Error; err != nil {
			return err
		}
		if current.State == "CANCELLED" || current.State == "FAILED" || current.State == "COMPLETED" {
			return errRecordingMediaStale
		}
		now := time.Now().UTC()
		updates := map[string]any{"state": "RUNNING", "lease_token": token, "lease_expires_at": now.Add(recordingMediaLeaseDuration), "attempts": gorm.Expr("attempts + 1"), "updated_at": now}
		claim := tx.Table(table).Where("id = ? AND dispatch_version = ? AND state = ? AND lease_token = '' AND attempts < ?", id, version, expectedState, recordingMediaMaxAttempts)
		switch table {
		case "recording_media_runs":
			if current.MergeBackend != run.MergeBackend {
				return errRecordingMediaStale
			}
			updates["state"] = "MERGING"
			updates["merge_execution_backend"] = db.MergeBackendRedis
			if current.MergeBackend == db.MergeBackendCloudRunJobs {
				// A reserved Job uses next_attempt_at as its deadline to start.
				claim = claim.Where("merge_job_slot > 0 AND next_attempt_at > ?", now)
				updates["next_attempt_at"] = nil
				updates["merge_execution_backend"] = db.MergeBackendCloudRunJobs
			} else {
				claim = claim.Where("next_attempt_at IS NULL OR next_attempt_at <= ?", now)
			}
		case "chunk_media_preparations":
			claim = claim.Where("next_attempt_at IS NULL OR next_attempt_at <= ?", now)
			updates["cloud_task_check_at"] = nil
		case "analysis_video_preparations":
			var prep db.AnalysisVideoPreparation
			if err := tx.Select("id, backend").Where("id = ? AND run_id = ?", id, run.ID).First(&prep).Error; err != nil {
				return err
			}
			backend := normalizePrepareAnalysisBackend(prep.Backend)
			updates["execution_backend"] = backend
			switch backend {
			case db.MergeBackendCloudRunJobs:
				if current.State != "PREPARING_ANALYSIS" || current.MergeJobSlot <= 0 {
					return errRecordingMediaStale
				}
				// A reserved Job uses next_attempt_at as its deadline to start.
				claim = claim.Where("backend = ? AND next_attempt_at > ?", db.MergeBackendCloudRunJobs, now)
				updates["next_attempt_at"] = nil
			case "cloud_tasks":
				claim = claim.Where("backend = 'cloud_tasks' AND cloud_task_check_at IS NOT NULL AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", now)
				updates["cloud_task_check_at"] = nil
			default:
				claim = claim.Where("backend IN ('', 'redis') AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", now)
			}
		default:
			claim = claim.Where("next_attempt_at IS NULL OR next_attempt_at <= ?", now)
		}
		result := claim.Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errRecordingMediaStale
		}
		return nil
	})
	return token, err
}

func (w *Worker) recordingMediaContext(ctx context.Context, run db.RecordingMediaRun, table string, id uint, token string) (context.Context, func(), error) {
	current := func(checkCtx context.Context) (bool, error) {
		var count int64
		database := w.DB
		if transaction, ok := checkCtx.Value(sessionPublicationTransactionKey{}).(*gorm.DB); ok {
			database = transaction
		}
		err := database.WithContext(checkCtx).Table(table).Where("id = ? AND lease_token = ? AND lease_expires_at > ?", id, token, time.Now().UTC()).Count(&count).Error
		return count == 1, err
	}
	guarded, done, err := w.withSessionWorkContext(withLimitedMediaThreads(ctx), run.SessionID, run.ProfileID, false, current)
	if err != nil {
		return guarded, done, err
	}
	workCtx, cancel := context.WithCancelCause(guarded)
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(recordingMediaHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-workCtx.Done():
				return
			case <-ticker.C:
				if err := checkSessionWork(workCtx); err != nil {
					cancel(err)
					return
				}
				now := time.Now().UTC()
				result := w.DB.WithContext(workCtx).Table(table).
					Where("id = ? AND lease_token = ? AND lease_expires_at > clock_timestamp()", id, token).
					Updates(map[string]any{"lease_expires_at": now.Add(recordingMediaLeaseDuration), "updated_at": now})
				if result.Error != nil {
					cancel(result.Error)
					return
				}
				if result.RowsAffected != 1 {
					cancel(errRecordingMediaStale)
					return
				}
			}
		}
	}()
	return workCtx, func() { close(stop); cancel(context.Canceled); done() }, nil
}

func recordingMediaIgnored(err error) bool {
	return errors.Is(err, errRecordingMediaStale) || errors.Is(err, db.ErrSessionWorkCancelled) || errors.Is(err, gorm.ErrRecordNotFound)
}

// Cloud preparations and merge Jobs wait for a manual retry after execution.
func (w *Worker) failRecordingMedia(ctx context.Context, run db.RecordingMediaRun, table string, id uint, token, stage string, cause error) error {
	cleanup, cancel := recordingCleanupContext(ctx, 10*time.Second)
	defer cancel()
	var row struct {
		Attempts      int
		UseCloudTasks bool
		Backend       string
	}
	columns := []string{"attempts"}
	if table == "chunk_media_preparations" {
		columns = append(columns, "use_cloud_tasks")
	} else if table == "analysis_video_preparations" {
		columns = append(columns, "backend")
	}
	if err := w.DB.WithContext(cleanup).Table(table).Select(columns).Where("id = ? AND lease_token = ?", id, token).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	state := "PENDING"
	if table == "recording_media_runs" {
		state = "MERGING"
	}
	var next *time.Time
	mergeJob := table == "recording_media_runs" && run.MergeBackend == db.MergeBackendCloudRunJobs
	analysisCloud := table == "analysis_video_preparations" && (row.Backend == "cloud_tasks" || row.Backend == db.MergeBackendCloudRunJobs)
	if mergeJob || row.UseCloudTasks || analysisCloud || row.Attempts >= recordingMediaMaxAttempts || errors.Is(cause, asynq.SkipRetry) {
		state = "FAILED"
	} else {
		delay := 30 * time.Second
		if row.Attempts > 1 {
			delay = 2 * time.Minute
		}
		at := time.Now().UTC().Add(delay)
		next = &at
	}
	if errors.Is(db.SessionAutomaticWorkAllowed(cleanup, w.DB, run.ProfileID, run.SessionID), db.ErrSessionWorkCancelled) {
		state = "CANCELLED"
	}
	parentFailed := false
	err := w.DB.WithContext(cleanup).Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{
			"state": state, "lease_token": "", "lease_expires_at": nil, "next_attempt_at": next,
			"dispatch_version": gorm.Expr("dispatch_version + 1"), "updated_at": time.Now().UTC(),
			"safe_error": "영상 처리 중 오류가 발생했습니다.",
		}
		if mergeJob {
			updates["merge_job_slot"] = 0
		}
		if table == "analysis_video_preparations" {
			updates["cloud_task_check_at"] = nil
		}
		attempt := tx.Table(table).Where("id = ? AND lease_token = ?", id, token)
		if errors.Is(cause, errRecordingLeaseExpired) {
			attempt = attempt.Where("lease_expires_at <= clock_timestamp()")
		}
		result := attempt.Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		if state == "FAILED" || state == "CANCELLED" {
			if state == "FAILED" && table == "analysis_video_preparations" {
				var current db.RecordingMediaRun
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", run.ID).First(&current).Error; err != nil {
					return err
				}
				var failErr error
				parentFailed, failErr = failAnalysisPreparationParentTx(tx, current, stage, "영상 처리 중 오류가 발생했습니다.")
				return failErr
			}
			parent := tx.Model(&db.RecordingMediaRun{}).Where("id = ? AND state NOT IN ?", run.ID, []string{"CANCELLED", "COMPLETED"})
			if state == "FAILED" && table != "recording_media_runs" {
				// A preparation failure must not close admission while recording.
				// Once sealed, the coordinator reports this failed dependency.
				parent = parent.Where("state <> ?", "RECORDING")
			}
			parentUpdates := map[string]any{"state": state, "failed_stage": stage, "safe_error": "영상 처리 중 오류가 발생했습니다.", "lease_token": "", "lease_expires_at": nil}
			if state == "CANCELLED" || (state == "FAILED" && table == "recording_media_runs") {
				parentUpdates["coordinate_dirty"] = false
				parentUpdates["coordinate_lease_token"] = ""
				parentUpdates["coordinate_check_at"] = nil
				parentUpdates["merge_job_slot"] = 0
			}
			result := parent.Updates(parentUpdates)
			parentFailed = state == "FAILED" && result.RowsAffected > 0
			if result.Error != nil {
				return result.Error
			}
			if parentFailed && table == "chunk_media_preparations" {
				return markCloudCoordinateDirtyTx(tx, run.ID)
			}
			return nil
		}
		return nil
	})
	if err == nil && parentFailed {
		err = w.persistRecordingMediaFailure(cleanup, run.ID)
	}
	w.logger.Warn("Recording media attempt failed", zap.Uint("run_id", run.ID), zap.String("stage", stage), zap.Int("attempt", row.Attempts), zap.Error(cause))
	return err
}

func (w *Worker) HandlePrepareRecordingChunkTask(ctx context.Context, task *asynq.Task) error {
	return w.executePrepareRecordingChunk(ctx, task, "redis")
}

func (w *Worker) handleCloudPrepareChunk(ctx context.Context, task *asynq.Task) error {
	return w.executePrepareRecordingChunk(ctx, task, "cloud_tasks")
}

func (w *Worker) executePrepareRecordingChunk(ctx context.Context, task *asynq.Task, backend string) error {
	p, err := parseRecordingMediaTask(task)
	if err != nil {
		return err
	}
	var run db.RecordingMediaRun
	var prep db.ChunkMediaPreparation
	var token string
	err = w.withTaskClaim(ctx, backend == "cloud_tasks", func(owner *Worker) error {
		var err error
		run, err = owner.loadRecordingMediaRun(ctx, p.RunID)
		if recordingMediaIgnored(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := owner.DB.WithContext(ctx).Where("id = ? AND run_id = ?", p.PreparationID, run.ID).First(&prep).Error; err != nil {
			return err
		}
		if prep.UseCloudTasks != (backend == "cloud_tasks") || (prep.UseCloudTasks && prep.CloudTaskCheckAt == nil) {
			return nil
		}
		lease, err := owner.claimRecordingMedia(ctx, run, "chunk_media_preparations", prep.ID, p.DispatchVersion, "PENDING")
		if recordingMediaIgnored(err) {
			return nil
		}
		token = lease
		return err
	})
	if err != nil || token == "" {
		return err
	}
	workCtx, done, err := w.recordingMediaContext(withMediaExecutionLane(ctx, media.LaneLiveChunk), run, "chunk_media_preparations", prep.ID, token)
	if err != nil {
		return w.failRecordingMedia(ctx, run, "chunk_media_preparations", prep.ID, token, "chunk_preparation", err)
	}
	defer done()
	workCtx, slotWait := media.WithWaitTracker(workCtx)
	started := time.Now()
	scoped := w.scopedSessionWorker(workCtx)
	prep.ExecutionBackend = backend
	if err = scoped.prepareRecordingChunk(workCtx, run, prep, token); err != nil {
		return w.failRecordingMedia(workCtx, run, "chunk_media_preparations", prep.ID, token, "chunk_preparation", err)
	}
	var completed db.ChunkMediaPreparation
	if w.DB.WithContext(ctx).First(&completed, prep.ID).Error == nil {
		w.recordStageMetrics(run.SessionID, run.ProfileID, "media:prepare_chunk", prep.RecipeVersion, 0, 0, completed.OutputBytes, time.Since(started))
	}
	w.logger.Info("Recording chunk preparation completed",
		zap.String("session_id", run.SessionID), zap.String("execution_backend", backend),
		zap.Uint("run_id", run.ID), zap.Uint("preparation_id", prep.ID), zap.String("profile_key", prep.ProfileKey),
		zap.Int64("media_cpu_slot_wait_ms", slotWait.WaitDuration().Milliseconds()), zap.Duration("elapsed", time.Since(started)))
	return DispatchRecordingMedia(workCtx, w.DB, w.QueueClient, run.ID)
}

func (w *Worker) prepareRecordingChunk(ctx context.Context, run db.RecordingMediaRun, prep db.ChunkMediaPreparation, token string) error {
	var chunk db.RecordingChunk
	if err := w.DB.WithContext(ctx).Where("id = ? AND run_id = ? AND source_generation = ?", prep.ChunkID, run.ID, prep.SourceGeneration).First(&chunk).Error; err != nil {
		return err
	}
	tmp, err := createTempDir("recording-chunk")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	source := filepath.Join(tmp, "source.mp4")
	if err := w.downloadPinnedMedia(ctx, chunk.SourceURI, chunk.SourceGeneration, source); err != nil {
		return err
	}
	var profile chunkStreamProfile
	var timeline videoTimeline
	trim := chunk.LeadingTrimSecs
	if chunk.ProbeReady {
		if err := json.Unmarshal(chunk.SourceProfile, &profile); err != nil {
			return err
		}
		if err := json.Unmarshal(chunk.SourceTimeline, &timeline); err != nil {
			return err
		}
	} else {
		profile, err = probeChunkStreamProfile(ctx, source)
		if err != nil {
			return err
		}
		timeline, err = probeVideoTimeline(ctx, source)
		if err != nil {
			return err
		}
		trim, err = probeLeadingBlackTrimSecs(ctx, source, profile, timeline)
		if err != nil {
			return err
		}
		if err := w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			return tx.Model(&db.RecordingChunk{}).Where("id = ? AND source_generation = ?", chunk.ID, prep.SourceGeneration).Updates(map[string]any{"source_profile": recordingJSON(profile), "source_timeline": recordingJSON(timeline), "leading_trim_secs": trim, "probe_ready": true}).Error
		}); err != nil {
			return err
		}
	}
	target := recordingConcatProfile{evenDimension(profile.DisplayWidth), evenDimension(profile.DisplayHeight), profile.HasAudio}
	if prep.ProfileKey != "native" {
		if err := json.Unmarshal(prep.ResolvedProfile, &target); err != nil {
			return err
		}
	}
	prepared, err := prepareChunkForConcatWithEvidence(ctx, w.logger, tmp, 0, source, profile, target.Width, target.Height, target.IncludeAudio, timeline, trim)
	if err != nil {
		return err
	}
	signature, err := encodeFrameSignature(prepared.signature)
	if err != nil {
		return err
	}
	object := fmt.Sprintf("tmp/%d/%s/derived/chunks/%d/%s.mp4", run.ProfileID, run.SessionID, prep.ID, token)
	defer w.cleanupRecordingAttemptObject(ctx, object, "chunk_media_preparations", prep.ID, "output_object")
	if _, err := w.StorageClient.UploadFromFile(ctx, prepared.normPath, object); err != nil {
		return err
	}
	attrs, err := w.StorageClient.ObjectAttrs(ctx, object)
	if err != nil {
		return err
	}
	if attrs.Generation <= 0 || attrs.Size <= 0 {
		return errors.New("prepared chunk metadata unavailable")
	}
	return w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		result := tx.Model(&db.ChunkMediaPreparation{}).
			Where("id = ? AND state = 'RUNNING' AND lease_token = ?", prep.ID, token).
			Updates(map[string]any{
				"state": "READY", "execution_backend": prep.ExecutionBackend, "resolved_profile": recordingJSON(target),
				"timeline": recordingJSON(videoTimeline{
					Start: prepared.signature.Start, End: prepared.signature.End,
					Tick: 1.0 / 30000, FrameCount: prepared.signature.FrameCount,
				}),
				"signature": signature, "output_object": object, "output_generation": attrs.Generation, "output_bytes": attrs.Size,
				"lease_token": "", "lease_expires_at": nil, "next_attempt_at": nil, "safe_error": "",
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errRecordingMediaStale
		}
		return markChunkPrepCoordinateDirtyTx(tx, run.ID)
	})
}

func (w *Worker) HandleCoordinateRecordingMediaTask(ctx context.Context, task *asynq.Task) error {
	_, run, err := w.loadRecordingMediaTask(ctx, task)
	if err != nil {
		if recordingMediaIgnored(err) {
			return nil
		}
		return err
	}
	if run.CoordinateUseCloudTasks || run.FailedStage == "redis" {
		return nil
	}
	guarded, done, err := w.withSessionWorkContext(ctx, run.SessionID, run.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(guarded, err)
	}
	defer done()
	if run.CoordinateExecutionBackend != "redis" {
		if err := w.DB.WithContext(guarded).Model(&db.RecordingMediaRun{}).
			Where("id = ? AND version = ? AND NOT coordinate_use_cloud_tasks", run.ID, db.RecordingMediaVersion).
			UpdateColumn("coordinate_execution_backend", "redis").Error; err != nil {
			return sessionWorkResult(guarded, err)
		}
	}
	scoped := w.scopedSessionWorker(guarded)
	if run.State == "WAITING_PREPARATION" {
		err = scoped.coordinateRecordingPreparation(guarded, run)
	} else if run.MergedGeneration > 0 {
		err = scoped.coordinateRecordingAnalysis(guarded, run)
	}
	if err != nil {
		return sessionWorkResult(guarded, err)
	}
	if err := scoped.persistRecordingMediaFailure(guarded, run.ID); err != nil {
		return sessionWorkResult(guarded, err)
	}
	return sessionWorkResult(guarded, DispatchRecordingMedia(guarded, w.DB, w.QueueClient, run.ID))
}

func recordingManifest(run db.RecordingMediaRun) ([]db.RecordingMediaManifestEntry, error) {
	var manifest []db.RecordingMediaManifestEntry
	if err := json.Unmarshal(run.Manifest, &manifest); err != nil {
		return nil, err
	}
	if len(manifest) == 0 {
		return nil, errors.New("sealed recording manifest is empty")
	}
	return manifest, nil
}

func (w *Worker) coordinateRecordingPreparation(ctx context.Context, run db.RecordingMediaRun) error {
	var launch bool
	err := w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", run.ID).First(&run).Error; err != nil {
			return err
		}
		if run.State != "WAITING_PREPARATION" {
			return nil
		}
		manifest, err := recordingManifest(run)
		if err != nil {
			return err
		}
		var failedNative int64
		if err := tx.Model(&db.ChunkMediaPreparation{}).Where("run_id = ? AND recipe_version = ? AND profile_key = ? AND state = ?", run.ID, recordingConcatRecipe, "native", "FAILED").Count(&failedNative).Error; err != nil {
			return err
		}
		if failedNative > 0 {
			return tx.Model(&run).Updates(map[string]any{"state": "FAILED", "failed_stage": "chunk_preparation", "safe_error": "청크 영상을 준비하지 못했습니다."}).Error
		}
		profiles := make([]chunkStreamProfile, len(manifest))
		for i, entry := range manifest {
			var chunk db.RecordingChunk
			if err := tx.Where("id = ? AND run_id = ? AND source_generation = ?", entry.ChunkID, run.ID, entry.SourceGeneration).First(&chunk).Error; err != nil {
				return err
			}
			if !chunk.ProbeReady {
				return nil
			}
			if err := json.Unmarshal(chunk.SourceProfile, &profiles[i]); err != nil {
				return err
			}
		}
		width, height, audio := concatPreparationSettings(profiles)
		target := recordingConcatProfile{width, height, audio}
		key := recordingProfileKey(target)
		ready := true
		for _, entry := range manifest {
			var native db.ChunkMediaPreparation
			if err := tx.Where("run_id = ? AND chunk_id = ? AND source_generation = ? AND recipe_version = ? AND profile_key = ?", run.ID, entry.ChunkID, entry.SourceGeneration, recordingConcatRecipe, "native").First(&native).Error; err != nil {
				return err
			}
			var nativeProfile recordingConcatProfile
			_ = json.Unmarshal(native.ResolvedProfile, &nativeProfile)
			if native.State == "FAILED" {
				return tx.Model(&run).Updates(map[string]any{"state": "FAILED", "failed_stage": "chunk_preparation", "safe_error": "청크 영상을 준비하지 못했습니다."}).Error
			}
			if native.State == "READY" && nativeProfile == target {
				continue
			}
			if native.State == "PENDING" || native.State == "RUNNING" {
				ready = false
				continue
			}
			var prep db.ChunkMediaPreparation
			err := tx.Where("run_id = ? AND chunk_id = ? AND source_generation = ? AND recipe_version = ? AND profile_key = ?", run.ID, entry.ChunkID, entry.SourceGeneration, recordingConcatRecipe, key).First(&prep).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				now := time.Now().UTC()
				prep = db.ChunkMediaPreparation{
					RunID: run.ID, ChunkID: entry.ChunkID, SourceGeneration: entry.SourceGeneration,
					RecipeVersion: recordingConcatRecipe, ProfileKey: key, ResolvedProfile: recordingJSON(target),
					State: "PENDING", NextAttemptAt: &now, UseCloudTasks: native.UseCloudTasks || RedisQueueDisabled(recordingBaseQueue(w.QueueClient)),
				}
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&prep).Error; err != nil {
					return err
				}
				ready = false
				continue
			}
			if err != nil {
				return err
			}
			if prep.State == "FAILED" {
				return tx.Model(&run).Updates(map[string]any{"state": "FAILED", "failed_stage": "chunk_preparation", "safe_error": "청크 영상을 준비하지 못했습니다."}).Error
			}
			if prep.State != "READY" {
				ready = false
			}
		}
		updates := map[string]any{"output_profile": recordingJSON(target)}
		if ready {
			now := time.Now().UTC()
			if run.MergeBackend == "" {
				run.MergeBackend = db.MergeBackendRedis
				if w.MergeJobEnabled {
					run.MergeBackend = db.MergeBackendCloudRunJobs
				}
			}
			launch = run.MergeBackend == db.MergeBackendCloudRunJobs
			updates["merge_backend"] = run.MergeBackend
			updates["state"] = "MERGING"
			updates["attempts"] = 0
			run.DispatchVersion++
			updates["dispatch_version"] = run.DispatchVersion
			updates["next_attempt_at"] = &now
		}
		return tx.Model(&run).Updates(updates).Error
	})
	if err != nil || !launch {
		return err
	}
	return w.dispatchMergeJob(ctx, run)
}

func (w *Worker) HandleMergeRecordingMediaTask(ctx context.Context, task *asynq.Task) error {
	p, err := parseRecordingMediaTask(task)
	if err != nil {
		return err
	}
	return w.executeRecordingMerge(ctx, p, db.MergeBackendRedis)
}

func (w *Worker) executeRecordingMerge(ctx context.Context, p recordingMediaTask, backend string) error {
	run, err := w.loadRecordingMediaRun(ctx, p.RunID)
	if err != nil {
		if recordingMediaIgnored(err) {
			return nil
		}
		return err
	}
	if (run.MergeBackend == db.MergeBackendCloudRunJobs) != (backend == db.MergeBackendCloudRunJobs) {
		return nil
	}
	token, err := w.claimRecordingMedia(ctx, run, "recording_media_runs", run.ID, p.DispatchVersion, "MERGING")
	if err != nil {
		if recordingMediaIgnored(err) {
			return nil
		}
		return err
	}
	run.LeaseToken = token
	workCtx, done, err := w.recordingMediaContext(ctx, run, "recording_media_runs", run.ID, token)
	defer done()
	started := time.Now()
	if err == nil {
		err = w.scopedSessionWorker(workCtx).mergeRecordingMedia(workCtx, run)
	}
	if err != nil {
		saveErr := w.failRecordingMedia(ctx, run, "recording_media_runs", run.ID, token, "merge", err)
		if backend == db.MergeBackendCloudRunJobs {
			return errors.Join(err, saveErr)
		}
		return saveErr
	}
	var completed db.RecordingMediaRun
	var uploadedBytes int64
	if w.DB.WithContext(ctx).First(&completed, run.ID).Error == nil && run.MergedStagingGeneration == 0 {
		uploadedBytes = completed.MergedBytes
	}
	w.recordStageMetrics(run.SessionID, run.ProfileID, "media:merge", recordingConcatRecipe, 0, 0, uploadedBytes, time.Since(started))
	w.logger.Info("Recording merge completed", zap.Uint("run_id", run.ID), zap.String("session_id", run.SessionID),
		zap.String("execution_backend", backend), zap.Bool("reused_staging", run.MergedStagingGeneration > 0), zap.Duration("elapsed", time.Since(started)))
	if backend == db.MergeBackendCloudRunJobs {
		// MERGED is a durable outbox. The existing sweep dispatches the
		// coordinator, so the isolated Job needs no Redis or AI clients.
		return nil
	}
	return DispatchRecordingMedia(workCtx, w.DB, w.QueueClient, run.ID)
}

func (w *Worker) mergeRecordingMedia(ctx context.Context, run db.RecordingMediaRun) error {
	if run.MergedStagingGeneration <= 0 {
		if err := w.stageRecordingMerge(ctx, &run); err != nil {
			return err
		}
	}
	attrs, err := w.publishRecordingMerged(ctx, run, run.MergedStagingObject, run.MergedStagingGeneration)
	if err != nil {
		return err
	}
	return w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		result := tx.Model(&db.RecordingMediaRun{}).
			Where("id = ? AND state = ? AND lease_token = ? AND manifest_hash = ?", run.ID, "MERGING", run.LeaseToken, run.ManifestHash).
			Where("merged_staging_object = ? AND merged_staging_generation = ?", run.MergedStagingObject, run.MergedStagingGeneration).
			Updates(map[string]any{
				"state": "MERGED", "merged_object": fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID),
				"merge_job_slot":    0,
				"merged_generation": attrs.Generation, "merged_bytes": attrs.Size,
				"lease_token": "", "lease_expires_at": nil, "next_attempt_at": nil, "safe_error": "",
				"coordinate_dirty": gorm.Expr("coordinate_use_cloud_tasks"),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errRecordingMediaStale
		}
		return nil
	})
}

// The immutable staging object and its verified timeline form one checkpoint.
// A new lease can publish it without fetching and concatenating the chunks again.
func (w *Worker) stageRecordingMerge(ctx context.Context, run *db.RecordingMediaRun) error {
	manifest, err := recordingManifest(*run)
	if err != nil {
		return err
	}
	var target recordingConcatProfile
	if err := json.Unmarshal(run.OutputProfile, &target); err != nil {
		return err
	}
	tmp, err := createTempDir("recording-merge")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	entries := make([]string, 0, len(manifest)*2)
	signatures := make([]videoFrameSignature, 0, len(manifest))
	intervals := make([]concatMediaInterval, 0, len(manifest))
	cumulative := 0.0
	for i, entry := range manifest {
		path := filepath.Join(tmp, fmt.Sprintf("chunk_%05d.mp4", i))
		source, signature, err := w.downloadRecordingMergeChunk(ctx, run.ID, entry, target, path)
		if err != nil {
			return err
		}
		duration := signature.End - signature.Start
		if duration <= 0 {
			return errors.New("invalid prepared chunk duration")
		}
		entries = append(entries, fmt.Sprintf("file '%s'", strings.ReplaceAll(path, "'", "'\\''")), fmt.Sprintf("duration %.9f", duration))
		signatures = append(signatures, signature)
		intervals = append(intervals, concatMediaInterval{FilePath: source, Start: cumulative, End: cumulative + duration})
		cumulative += duration
	}
	list := filepath.Join(tmp, "concat.txt")
	if err := os.WriteFile(list, []byte(strings.Join(entries, "\n")), 0o600); err != nil {
		return err
	}
	merged := filepath.Join(tmp, "merged.mp4")
	if err := runFFmpegStreamCopyConcat(ctx, w.logger, list, merged, cumulative, target.IncludeAudio); err != nil {
		return err
	}
	if err := verifyVideoFrameSequence(ctx, merged, signatures); err != nil {
		return err
	}
	if err := verifyMergedDurationMatchesIntervals(ctx, merged, intervals); err != nil {
		return err
	}
	object := fmt.Sprintf("tmp/%d/%s/derived/merge/%d/%s.mp4", run.ProfileID, run.SessionID, run.ID, run.LeaseToken)
	defer w.cleanupRecordingAttemptObject(ctx, object, "recording_media_runs", run.ID, "merged_staging_object")
	if _, err := w.StorageClient.UploadFromFile(ctx, merged, object); err != nil {
		return err
	}
	attrs, err := w.StorageClient.ObjectAttrs(ctx, object)
	if err != nil {
		return err
	}
	if attrs.Generation <= 0 || attrs.Size <= 0 {
		return errors.New("merged staging metadata unavailable")
	}
	run.MergedStagingObject, run.MergedStagingGeneration = object, attrs.Generation
	run.Intervals = recordingJSON(intervals)
	return w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		result := tx.Model(&db.RecordingMediaRun{}).
			Where("id = ? AND state = ? AND lease_token = ? AND manifest_hash = ?", run.ID, "MERGING", run.LeaseToken, run.ManifestHash).
			Updates(map[string]any{
				"merged_staging_object": object, "merged_staging_generation": attrs.Generation,
				"intervals": run.Intervals,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errRecordingMediaStale
		}
		return nil
	})
}

func (w *Worker) downloadRecordingMergeChunk(ctx context.Context, runID uint, entry db.RecordingMediaManifestEntry, target recordingConcatProfile, path string) (string, videoFrameSignature, error) {
	var chunk db.RecordingChunk
	if err := w.DB.WithContext(ctx).
		Where("id = ? AND run_id = ? AND source_generation = ?", entry.ChunkID, runID, entry.SourceGeneration).
		First(&chunk).Error; err != nil {
		return "", videoFrameSignature{}, err
	}
	var choices []db.ChunkMediaPreparation
	profiles := []string{"native", recordingProfileKey(target)}
	if err := w.DB.WithContext(ctx).
		Where("run_id = ? AND chunk_id = ? AND source_generation = ?", runID, chunk.ID, entry.SourceGeneration).
		Where("recipe_version = ? AND state = ? AND profile_key IN ?", recordingConcatRecipe, "READY", profiles).
		Find(&choices).Error; err != nil {
		return "", videoFrameSignature{}, err
	}
	for _, choice := range choices {
		var actual recordingConcatProfile
		if json.Unmarshal(choice.ResolvedProfile, &actual) != nil || actual != target {
			continue
		}
		signature, err := decodeFrameSignature(choice.Signature)
		if err != nil {
			return "", videoFrameSignature{}, err
		}
		if err := w.downloadPinnedMedia(ctx, "gs://"+w.BucketName+"/"+choice.OutputObject, choice.OutputGeneration, path); err != nil {
			return "", videoFrameSignature{}, err
		}
		return chunk.SourceURI, signature, nil
	}
	return "", videoFrameSignature{}, errors.New("prepared recording chunk is unavailable")
}

// Check all admitted sources together. Only Redis-owned chunks can be
// resolved through Asynq's archive or its 35-minute orphan grace period.
func (w *Worker) recordingChunkAITerminal(ctx context.Context, run db.RecordingMediaRun, payload VideoAnalysisPayload) (terminal, cloudFailed bool, err error) {
	manifest, err := recordingManifest(run)
	if err != nil {
		return false, false, err
	}
	var chunks []struct {
		ID               uint
		SourceURI        string
		SourceGeneration int64
		Cloud            bool
		Outstanding      bool
		Completed        bool
		Failed           bool
	}
	err = w.DB.WithContext(ctx).Raw(`
		SELECT c.id, c.source_uri, c.source_generation, c.ai_use_cloud_tasks AS cloud,
		       NOT c.ai_dispatched OR c.ai_check_at IS NOT NULL AS outstanding,
		       COALESCE(BOOL_OR(a.status = 'COMPLETED'), false) AS completed,
		       COALESCE(BOOL_OR(a.status = 'FAILED'), false) AS failed
		FROM recording_chunks c
		LEFT JOIN chunk_analysis_results a ON a.profile_id = c.profile_id
		    AND a.session_id = c.session_id AND a.file_path = c.source_uri
		WHERE c.run_id = ? AND c.profile_id = ? AND c.session_id = ?
		GROUP BY c.id ORDER BY c.capture_order`, run.ID, run.ProfileID, run.SessionID).Scan(&chunks).Error
	if err != nil {
		return false, false, err
	}
	if len(chunks) != len(manifest) {
		return false, false, errRecordingMediaStale
	}
	var pending []string
	for i, chunk := range chunks {
		if chunk.ID != manifest[i].ChunkID || chunk.SourceGeneration != manifest[i].SourceGeneration {
			return false, false, errRecordingMediaStale
		}
		if chunk.Cloud {
			// A manual retry keeps the old FAILED row until the new
			// observation is published. Wait for its own delivery to finish.
			if chunk.Outstanding || (!chunk.Completed && !chunk.Failed) {
				return false, false, nil
			}
			cloudFailed = cloudFailed || !chunk.Completed
		} else if !chunk.Completed && RedisQueueDisabled(recordingBaseQueue(w.QueueClient)) {
			// An old Cloud coordinator may arrive before the retirement sweep.
			// Only the manual retry can unblock paid work for these receipts.
			if run.FailedStage != "duration" {
				return false, false, nil
			}
		} else if !chunk.Completed && !chunk.Failed {
			pending = append(pending, chunk.SourceURI)
		}
	}
	if len(pending) == 0 {
		return true, cloudFailed, nil
	}
	if payload.MergeRequestedAt.IsZero() {
		payload.MergeRequestedAt = run.CreatedAt
	}
	if err := w.resolvePendingChunks(ctx, payload, pending); err != nil {
		if strings.HasPrefix(err.Error(), "waiting for chunk analysis to complete:") {
			return false, false, nil
		}
		return false, false, err
	}
	return true, cloudFailed, nil
}

func (w *Worker) coordinateRecordingAnalysis(ctx context.Context, run db.RecordingMediaRun) error {
	var payload VideoAnalysisPayload
	if err := json.Unmarshal(run.Payload, &payload); err != nil {
		return err
	}
	payload.SessionID, payload.ProfileID, payload.MediaRunID = run.SessionID, run.ProfileID, run.ID
	var intervals []concatMediaInterval
	if err := json.Unmarshal(run.Intervals, &intervals); err != nil {
		return err
	}
	if len(intervals) == 0 {
		return errors.New("merged recording intervals unavailable")
	}
	uri := "gs://" + w.BucketName + "/" + run.MergedObject
	if intervals[len(intervals)-1].End > maxAnalysisVideoDuration.Seconds() {
		// Record the duration fence before inspecting AI rows: late chunk results
		// must not schedule a paid activity review for this merged recording.
		if err := w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			if run.State != "FAILED" || run.FailedStage != "duration" {
				if err := tx.Model(&db.RecordingMediaRun{}).Where("id = ?", run.ID).Updates(map[string]any{"state": "FAILED", "failed_stage": "duration", "safe_error": videoTooLongUserMessage, "activity_dispatched": false}).Error; err != nil {
					return err
				}
			}
			return closeUnclaimedCloudChunksTx(tx, run.ID, true, "Recording exceeded maximum analysis duration.")
		}); err != nil {
			return err
		}
		if err := w.persistRecordingMediaFailure(ctx, run.ID); err != nil {
			return err
		}
		terminal, _, err := w.recordingChunkAITerminal(ctx, run, payload)
		if err != nil {
			return err
		}
		if !terminal || run.ActivityDispatched {
			return nil
		}
		if err := w.persistConcatMediaIntervals(ctx, run.SessionID, run.ProfileID, intervals); err != nil {
			return err
		}
		if err := w.skipOverlongActivityReview(ctx, payload, uri); err != nil {
			return err
		}
		return w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			return tx.Model(&db.RecordingMediaRun{}).Where("id = ? AND state = ? AND failed_stage = ?", run.ID, "FAILED", "duration").Update("activity_dispatched", true).Error
		})
	}
	terminal, cloudFailed, err := w.recordingChunkAITerminal(ctx, run, payload)
	if err != nil {
		return err
	}
	// Preserve the merged video and let input preparation finish first.
	// A retry can then reuse both artifacts and request only failed chunks.
	if cloudFailed && run.State == "READY_FOR_ANALYSIS" {
		return w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			return tx.Model(&db.RecordingMediaRun{}).
				Where("id = ? AND state = ? AND dispatch_version = ? AND NOT analysis_dispatched", run.ID, run.State, run.DispatchVersion).
				Updates(map[string]any{
					"state": "FAILED", "failed_stage": "chunk_analysis", "next_attempt_at": nil,
					"safe_error": "일부 청크 분석에 실패했습니다. 실패한 청크를 다시 분석해 주세요.",
				}).Error
		})
	}
	if terminal && !cloudFailed && !run.ActivityDispatched {
		if err := w.persistConcatMediaIntervals(ctx, run.SessionID, run.ProfileID, intervals); err != nil {
			return err
		}
		if err := w.enqueueActivityReview(ctx, payload, uri); err != nil {
			if !errors.Is(err, errActivityReviewEnqueueFailed) {
				return err
			}
			if w.logger != nil {
				w.logger.Warn("activity review enqueue failed after merge; continuing main video analysis",
					zap.String("session_id", run.SessionID),
					zap.Uint("profile_id", run.ProfileID),
					zap.Error(err))
			}
		}
		if err := w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).Where("id = ?", run.ID).Update("activity_dispatched", true).Error; err != nil {
			return err
		}
	}
	if run.State == "MERGED" {
		var prep db.AnalysisVideoPreparation
		var launch bool
		err := w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			var current db.RecordingMediaRun
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", run.ID).First(&current).Error; err != nil {
				return err
			}
			if current.State != "MERGED" {
				return nil
			}
			now := time.Now().UTC()
			backend := SelectPrepareAnalysisBackend(current.MergedBytes, w.QueueClient, w.PrepareAnalysisJobEnabled)
			prep = db.AnalysisVideoPreparation{
				RunID: run.ID, Backend: backend, SourceObject: current.MergedObject,
				SourceGeneration: current.MergedGeneration, PresetVersion: RecordingAnalysisPreset,
				State: "PENDING", NextAttemptAt: &now,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&prep).Error; err != nil {
				return err
			}
			if prep.ID == 0 {
				if err := tx.Where("run_id = ? AND source_object = ? AND source_generation = ? AND preset_version = ?",
					run.ID, current.MergedObject, current.MergedGeneration, RecordingAnalysisPreset).First(&prep).Error; err != nil {
					return err
				}
			}
			run = current
			run.State = "PREPARING_ANALYSIS"
			launch = prep.Backend == db.MergeBackendCloudRunJobs && prep.State == "PENDING" && prep.LeaseToken == ""
			return tx.Model(&current).Update("state", "PREPARING_ANALYSIS").Error
		})
		if err != nil || !launch {
			return err
		}
		return w.dispatchPrepareAnalysisJob(ctx, run, prep)
	}
	if run.State == "PREPARING_ANALYSIS" {
		var prep db.AnalysisVideoPreparation
		err := w.DB.WithContext(ctx).
			Where("run_id = ? AND source_object = ? AND source_generation = ? AND preset_version = ?",
				run.ID, run.MergedObject, run.MergedGeneration, RecordingAnalysisPreset).
			Where("backend = ? AND state = 'PENDING' AND lease_token = ''", db.MergeBackendCloudRunJobs).
			First(&prep).Error
		if err == nil && (prep.NextAttemptAt == nil || !prep.NextAttemptAt.After(time.Now().UTC()) || run.MergeJobSlot > 0) {
			return w.dispatchPrepareAnalysisJob(ctx, run, prep)
		}
		return nil
	}
	if run.State != "READY_FOR_ANALYSIS" || !terminal || run.AnalysisDispatched {
		return nil
	}
	var prep db.AnalysisVideoPreparation
	if err := w.DB.WithContext(ctx).Where("run_id = ? AND source_generation = ? AND preset_version = ? AND state = ?", run.ID, run.MergedGeneration, RecordingAnalysisPreset, "READY").First(&prep).Error; err != nil {
		return err
	}
	return w.dispatchInitialRecordingAnalysis(ctx, payload, run, prep)
}

func (w *Worker) HandlePrepareAnalysisVideoTask(ctx context.Context, task *asynq.Task) error {
	p, err := parseRecordingMediaTask(task)
	if err != nil {
		return err
	}
	return w.executePrepareAnalysisVideo(ctx, p, db.MergeBackendRedis)
}

func (w *Worker) handleCloudPrepareAnalysisVideo(ctx context.Context, task *asynq.Task) error {
	p, err := parseRecordingMediaTask(task)
	if err != nil {
		return err
	}
	return w.executePrepareAnalysisVideo(ctx, p, "cloud_tasks")
}

func (w *Worker) executePrepareAnalysisVideo(ctx context.Context, p recordingMediaTask, backend string) error {
	var run db.RecordingMediaRun
	var prep db.AnalysisVideoPreparation
	var token string
	err := w.withTaskClaim(ctx, backend == "cloud_tasks", func(owner *Worker) error {
		var err error
		run, err = owner.loadRecordingMediaRun(ctx, p.RunID)
		if recordingMediaIgnored(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := owner.DB.WithContext(ctx).Where("id = ? AND run_id = ?", p.PreparationID, run.ID).First(&prep).Error; err != nil {
			return err
		}
		if normalizePrepareAnalysisBackend(prep.Backend) != backend {
			return nil
		}
		if backend == "cloud_tasks" && prep.CloudTaskCheckAt == nil {
			return nil
		}
		lease, err := owner.claimRecordingMedia(ctx, run, "analysis_video_preparations", prep.ID, p.DispatchVersion, "PENDING")
		if recordingMediaIgnored(err) {
			return nil
		}
		token = lease
		return err
	})
	if err != nil || token == "" {
		return err
	}
	workCtx, done, err := w.recordingMediaContext(ctx, run, "analysis_video_preparations", prep.ID, token)
	if err != nil {
		saveErr := w.failRecordingMedia(ctx, run, "analysis_video_preparations", prep.ID, token, "analysis_preparation", err)
		if backend == db.MergeBackendCloudRunJobs {
			return errors.Join(err, saveErr)
		}
		return saveErr
	}
	defer done()
	started := time.Now()
	prep.ExecutionBackend = backend
	if backend == "cloud_tasks" && run.MergedBytes > maxAnalysisVideoSizeBytes {
		guardErr := fmt.Errorf("analysis video exceeds HTTP preparation limit (%d bytes): %w", run.MergedBytes, asynq.SkipRetry)
		return w.failRecordingMedia(workCtx, run, "analysis_video_preparations", prep.ID, token, "analysis_preparation", guardErr)
	}
	if err := w.scopedSessionWorker(workCtx).prepareRecordingAnalysisVideo(workCtx, run, prep, token); err != nil {
		saveErr := w.failRecordingMedia(workCtx, run, "analysis_video_preparations", prep.ID, token, "analysis_preparation", err)
		if backend == db.MergeBackendCloudRunJobs {
			return errors.Join(err, saveErr)
		}
		return saveErr
	}
	var completed db.AnalysisVideoPreparation
	var uploadedBytes int64
	if w.DB.WithContext(ctx).First(&completed, prep.ID).Error == nil && completed.OutputObject != prep.SourceObject && completed.OutputObject != prep.OutputObject {
		uploadedBytes = completed.OutputBytes
	}
	w.recordStageMetrics(run.SessionID, run.ProfileID, "media:prepare_analysis", prep.PresetVersion, 0, 0, uploadedBytes, time.Since(started))
	w.logger.Info("Recording analysis preparation completed", zap.Uint("run_id", run.ID), zap.Uint("preparation_id", prep.ID),
		zap.String("session_id", run.SessionID), zap.String("execution_backend", backend),
		zap.Bool("reused_merged", completed.OutputObject == prep.SourceObject), zap.Duration("elapsed", time.Since(started)))
	if backend == db.MergeBackendCloudRunJobs {
		// READY_FOR_ANALYSIS is a durable outbox. The coordinator dispatches
		// analysis, so the isolated Job needs no Redis or AI clients.
		return nil
	}
	return DispatchRecordingMedia(workCtx, w.DB, w.QueueClient, run.ID)
}

func (w *Worker) prepareRecordingAnalysisVideo(ctx context.Context, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation, token string) error {
	if prep.RunID != run.ID || prep.SourceObject != run.MergedObject || prep.SourceGeneration != run.MergedGeneration || prep.PresetVersion != RecordingAnalysisPreset {
		return errRecordingMediaStale
	}
	prep.LeaseToken = token
	reusable, err := w.reusableRecordingAnalysisVideo(ctx, run, prep)
	if err != nil {
		return err
	}
	if !reusable {
		prep.OutputObject, prep.OutputGeneration, prep.OutputBytes = prep.SourceObject, prep.SourceGeneration, run.MergedBytes
		if run.MergedBytes > maxAnalysisVideoSizeBytes {
			if err := w.stageRecordingAnalysisVideo(ctx, run, &prep); err != nil {
				return err
			}
		}
	}
	return w.saveRecordingAnalysisVideo(ctx, run, prep, "READY")
}

// Only a verified encode needs a durable intermediate output. Small files and
// allowed encode failures publish the original pinned generation directly.
func (w *Worker) stageRecordingAnalysisVideo(ctx context.Context, run db.RecordingMediaRun, prep *db.AnalysisVideoPreparation) error {
	tmp, err := createTempDir("recording-analysis")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	input, output := filepath.Join(tmp, "input.mp4"), filepath.Join(tmp, "analysis.mp4")
	if err := w.downloadPinnedMedia(ctx, "gs://"+w.BucketName+"/"+prep.SourceObject, prep.SourceGeneration, input); err != nil {
		return err
	}
	encodeErr := runFFmpegAnalysisEncode(ctx, w.logger, input, output)
	if err := ctx.Err(); err != nil {
		return err
	}
	if encodeErr != nil {
		if run.MergedBytes > maxAnalysisFileSizeBytes {
			return encodeErr
		}
		return nil
	}
	info, err := os.Stat(output)
	if err != nil {
		return err
	}
	if info.Size() <= 0 || info.Size() > maxAnalysisFileSizeBytes {
		return errors.New("analysis video exceeds hard size limit")
	}
	var intervals []concatMediaInterval
	if err := json.Unmarshal(run.Intervals, &intervals); err != nil {
		return err
	}
	if len(intervals) == 0 {
		return errors.New("merged duration unavailable")
	}
	if err := verifyMediaEndpoints(ctx, output, intervals[len(intervals)-1].End, 2.0/30+1.0/30000); err != nil {
		return err
	}
	object := recordingAnalysisPrefix(run, prep.ID) + prep.LeaseToken + ".mp4"
	defer w.cleanupRecordingAttemptObject(ctx, object, "analysis_video_preparations", prep.ID, "output_object")
	if _, err := w.StorageClient.UploadFromFile(ctx, output, object); err != nil {
		return err
	}
	attrs, err := w.StorageClient.ObjectAttrs(ctx, object)
	if err != nil {
		return err
	}
	prep.OutputObject, prep.OutputGeneration, prep.OutputBytes = object, attrs.Generation, attrs.Size
	return w.saveRecordingAnalysisVideo(ctx, run, *prep, "RUNNING")
}

// RUNNING records the artifact under the active lease. READY atomically releases
// it and advances the parent, the only transition visible to video:analysis.
func (w *Worker) saveRecordingAnalysisVideo(ctx context.Context, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation, state string) error {
	if prep.OutputObject == "" || prep.OutputGeneration <= 0 || prep.OutputBytes <= 0 || prep.OutputBytes > maxAnalysisFileSizeBytes {
		return errors.New("analysis input metadata is invalid")
	}
	return w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", run.ID).First(&current).Error; err != nil {
			return err
		}
		if current.State != "PREPARING_ANALYSIS" || current.MergedObject != prep.SourceObject || current.MergedGeneration != prep.SourceGeneration {
			return errRecordingMediaStale
		}
		updates := map[string]any{
			"state": state, "output_object": prep.OutputObject,
			"output_generation": prep.OutputGeneration, "output_bytes": prep.OutputBytes,
		}
		if state == "READY" {
			updates["lease_token"], updates["lease_expires_at"] = "", nil
			updates["next_attempt_at"], updates["safe_error"] = nil, ""
			updates["cloud_task_check_at"] = nil
		}
		result := tx.Model(&db.AnalysisVideoPreparation{}).
			Where("id = ? AND run_id = ? AND state = 'RUNNING' AND lease_token = ? AND lease_expires_at > ?", prep.ID, run.ID, prep.LeaseToken, time.Now().UTC()).
			Where("source_object = ? AND source_generation = ? AND preset_version = ?", prep.SourceObject, prep.SourceGeneration, RecordingAnalysisPreset).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errRecordingMediaStale
		}
		if state == "READY" {
			return tx.Model(&current).Updates(map[string]any{
				"state":            "READY_FOR_ANALYSIS",
				"merge_job_slot":   0,
				"coordinate_dirty": current.CoordinateUseCloudTasks,
			}).Error
		}
		return nil
	})
}

// RunRecordingMediaRecovery only visits explicitly admitted version-1 runs.
func (w *Worker) RunRecordingMediaRecovery(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		w.recoverRecordingMedia(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) recoverRecordingMedia(ctx context.Context) {
	if err := w.recoverRecordingMediaOnce(ctx); err != nil && ctx.Err() == nil {
		w.logger.Warn("Recording media recovery failed", zap.Error(err))
	}
}

func (w *Worker) recoverRecordingMediaOnce(ctx context.Context) error {
	steps := []struct {
		name string
		run  func(context.Context) error
	}{
		{"Pass 2 cleanup", w.cleanupStoppedPass2Batches},
		{"coordinate", w.recoverCloudRecordingCoordinate},
		{"chunk analysis", w.recoverCloudChunkAnalysis},
		{"chunk preparation", w.recoverCloudChunks},
		{"analysis preparation", w.recoverCloudPrepareAnalysis},
		{"recording runs", w.recoverRecordingRuns},
	}
	var errs []error
	deadline, bounded := ctx.Deadline()
	for i, step := range steps {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		// Reserve a share for later queues and the final Job and lease scan.
		// A fast step leaves its unused time for the rest of the sweep.
		stepCtx := ctx
		var cancel context.CancelFunc
		if bounded && i < len(steps)-1 {
			stepCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(steps)-i))
		}
		err := step.run(stepCtx)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", step.name, err))
		}
	}
	return errors.Join(errs...)
}

func (w *Worker) recoverRecordingRuns(ctx context.Context) error {
	// A reserved Job can wait for its start deadline or lease expiry. Its
	// independent chunk retries still need dispatch even while all slots are full.
	now := time.Now().UTC()
	query := w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).Where(`version = ? AND (
		state NOT IN ('LEGACY','RECORDING','MERGING','COMPLETED','CANCELLED','FAILED')
		OR (state = 'MERGING' AND (
			merge_backend <> ?
			OR (lease_token = '' AND (next_attempt_at IS NULL OR next_attempt_at <= ?))
			OR lease_expires_at <= ?
		))
		OR (state IN ('RECORDING','MERGING') AND (
			EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = recording_media_runs.id AND c.ai_dispatched = FALSE)
			OR EXISTS (SELECT 1 FROM chunk_media_preparations p WHERE p.run_id = recording_media_runs.id AND p.state IN ('PENDING','RUNNING'))
		))
		OR (? AND state = 'RECORDING' AND EXISTS (
			SELECT 1 FROM recording_chunks c WHERE c.run_id = recording_media_runs.id AND NOT c.ai_use_cloud_tasks
			AND NOT EXISTS (SELECT 1 FROM chunk_analysis_results a WHERE a.session_id = c.session_id
				AND a.profile_id = c.profile_id AND a.file_path = c.source_uri AND a.status IN ('COMPLETED','FAILED'))
		))
		OR (state = 'FAILED' AND failed_stage NOT IN ('chunk_analysis','redis') AND merged_generation > 0 AND activity_dispatched = FALSE AND (
			failed_stage = 'duration'
			OR NOT EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = recording_media_runs.id AND `+db.FailedCloudChunkAnalysisSQL+`)
		))
		OR (state = 'FAILED' AND jsonb_array_length(manifest) > 0 AND NOT EXISTS (
			SELECT 1 FROM analysis_results a WHERE a.profile_id = recording_media_runs.profile_id AND a.session_id = recording_media_runs.session_id AND a.status IN ('FAILED','COMPLETED')
		))
	)`, db.RecordingMediaVersion, db.MergeBackendCloudRunJobs, now, now, RedisQueueDisabled(recordingBaseQueue(w.QueueClient)))
	return scanRecoveryPages(ctx, query, func(run db.RecordingMediaRun) uint { return run.ID }, func(run db.RecordingMediaRun) error {
		if err := w.recoverRecordingRun(ctx, run); err != nil {
			return fmt.Errorf("run %d: %w", run.ID, err)
		}
		return nil
	})
}

func (w *Worker) recordingRecoveryAllowed(ctx context.Context, run db.RecordingMediaRun) (bool, error) {
	err := db.SessionAutomaticWorkAllowed(ctx, w.DB, run.ProfileID, run.SessionID)
	if errors.Is(err, db.ErrSessionWorkCancelled) {
		return false, w.DB.WithContext(ctx).Model(&db.RecordingMediaRun{}).
			Where("id = ? AND version = ?", run.ID, db.RecordingMediaVersion).
			Updates(recordingAnalysisTerminalUpdates("CANCELLED")).Error
	}
	return err == nil, err
}

func (w *Worker) recoverRecordingRun(ctx context.Context, run db.RecordingMediaRun) error {
	if allowed, err := w.recordingRecoveryAllowed(ctx, run); !allowed {
		return err
	}
	if RedisQueueDisabled(recordingBaseQueue(w.QueueClient)) {
		stopped, err := w.retireRedisRecording(ctx, run)
		if err != nil || stopped {
			return err
		}
	}

	// A deferred Job or failed queue lookup must not stop independent deliveries.
	var errs []error
	record := func(stage string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", stage, err))
		}
	}
	if err := w.recoverRecordingJob(ctx, run); !recordingMediaIgnored(err) {
		record("job dispatch", err)
	}
	record("pending deliveries", w.recoverRecordingPendingDeliveries(ctx, run))
	if run.State == "FAILED" && ctx.Err() == nil {
		record("failure publication", w.persistRecordingMediaFailure(ctx, run.ID))
	}
	record("expired leases", w.recoverRecordingLeases(ctx, run))
	if err := ctx.Err(); err != nil {
		return errors.Join(append(errs, err)...)
	}

	delivery := recordingDelivery(run.State)
	if delivery.kind != "" && (run.State != "READY_FOR_ANALYSIS" || run.AnalysisDispatched) {
		// Redis-owned stages require an inspector. Cloud stages have no Redis queue.
		if delivery.queue == "" || w.QueueInspector != nil {
			record("analysis recovery", w.recoverRecordingVideoAnalysis(ctx, run))
		}
	} else {
		record("coordinate readiness", w.maybeMarkCloudCoordinateDirtyForRecovery(ctx, run))
		if err := DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID); !recordingMediaIgnored(err) {
			record("media dispatch", err)
		}
	}
	return errors.Join(errs...)
}

func (w *Worker) recoverRecordingJob(ctx context.Context, run db.RecordingMediaRun) error {
	if run.CoordinateUseCloudTasks && run.MergeJobSlot == 0 {
		return nil
	}
	if run.State == "MERGING" && run.MergeBackend == db.MergeBackendCloudRunJobs && run.LeaseToken == "" {
		return w.dispatchMergeJob(ctx, run)
	}
	if run.State != "PREPARING_ANALYSIS" {
		return nil
	}
	var prep db.AnalysisVideoPreparation
	err := w.DB.WithContext(ctx).
		Where("run_id = ? AND source_object = ? AND source_generation = ? AND preset_version = ?",
			run.ID, run.MergedObject, run.MergedGeneration, RecordingAnalysisPreset).
		Where("backend = ? AND state = 'PENDING' AND lease_token = ''", db.MergeBackendCloudRunJobs).
		First(&prep).Error
	if err != nil {
		return err
	}
	return w.dispatchPrepareAnalysisJob(ctx, run, prep)
}

func (w *Worker) recoverRecordingLeases(ctx context.Context, run db.RecordingMediaRun) error {
	var errs []error
	for _, spec := range []struct{ table, stage string }{
		{"chunk_media_preparations", "chunk_preparation"},
		{"analysis_video_preparations", "analysis_preparation"},
		{"recording_media_runs", "merge"},
	} {
		if ctx.Err() != nil {
			break
		}
		var expired []struct {
			ID         uint
			LeaseToken string
		}
		query := w.DB.WithContext(ctx).Table(spec.table).Select("id, lease_token").Where("lease_token <> '' AND lease_expires_at <= ?", time.Now().UTC())
		if spec.table == "recording_media_runs" {
			query = query.Where("id = ? AND state = ?", run.ID, "MERGING")
		} else {
			query = query.Where("run_id = ? AND state = ?", run.ID, "RUNNING")
		}
		if err := query.Find(&expired).Error; err != nil {
			errs = append(errs, err)
			continue
		}
		for _, row := range expired {
			if ctx.Err() != nil {
				break
			}
			if err := w.failRecordingMedia(ctx, run, spec.table, row.ID, row.LeaseToken, spec.stage, errRecordingLeaseExpired); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// A delivery can die before claiming its row (for example, during a database
// outage). Its archived TaskID must not strand a still-pending durable outbox.
func (w *Worker) recoverRecordingPendingDeliveries(ctx context.Context, run db.RecordingMediaRun) error {
	if w.QueueInspector == nil || run.State == "FAILED" {
		return nil
	}
	var errs []error
	for _, spec := range []struct{ table, kind, queue string }{
		{"chunk_media_preparations", TypePrepareRecordingChunk, RecordingChunkQueueName},
		{"analysis_video_preparations", TypePrepareAnalysisVideo, RecordingSessionQueueName},
		{"recording_media_runs", TypeMergeRecordingMedia, RecordingSessionQueueName},
	} {
		var rows []struct {
			ID              uint
			DispatchVersion int64
		}
		query := w.DB.WithContext(ctx).Table(spec.table).Select("id, dispatch_version").Where("lease_token = ''")
		if spec.table == "chunk_media_preparations" {
			query = query.Where("NOT use_cloud_tasks")
		}
		if spec.table == "analysis_video_preparations" {
			query = query.Where("backend IN ('', 'redis')")
		}
		if spec.table == "recording_media_runs" {
			query = query.Where("id = ? AND state = ? AND merge_backend <> ?", run.ID, "MERGING", db.MergeBackendCloudRunJobs)
		} else {
			query = query.Where("run_id = ? AND state = ?", run.ID, "PENDING")
		}
		if err := query.Find(&rows).Error; err != nil {
			errs = append(errs, err)
			continue
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, err)...)
			}
			payload := recordingMediaTask{RunID: run.ID, PreparationID: row.ID, DispatchVersion: row.DispatchVersion}
			if spec.table == "recording_media_runs" {
				payload.PreparationID = 0
			}
			info, err := w.QueueInspector.GetTaskInfo(spec.queue, recordingMediaTaskID(spec.kind, payload))
			if err != nil {
				if !errors.Is(err, asynq.ErrTaskNotFound) && !errors.Is(err, asynq.ErrQueueNotFound) {
					errs = append(errs, err)
				}
				continue
			}
			if info == nil || (info.State != asynq.TaskStateArchived && info.State != asynq.TaskStateCompleted) {
				continue
			}
			if err := w.DB.WithContext(ctx).Table(spec.table).
				Where("id = ? AND dispatch_version = ? AND lease_token = ''", row.ID, row.DispatchVersion).
				Updates(map[string]any{"dispatch_version": gorm.Expr("dispatch_version + 1"), "next_attempt_at": time.Now().UTC()}).Error; err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
