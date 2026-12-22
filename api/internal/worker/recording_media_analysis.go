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
	recordingAnalysisTimeout = 20 * time.Minute
	recordingSegmentTimeout  = 10 * time.Minute
	recordingPollTimeout     = 3 * time.Minute
	recordingFinalizeTimeout = 15 * time.Minute
)

type recordingAnalysisDelivery struct {
	kind    string
	queue   string
	timeout time.Duration
}

// Only initial analysis uses the default queue. Older workers can drain a
// PASS2_BATCH poll but cannot consume any of the new deliveries.
func recordingDelivery(state string) recordingAnalysisDelivery {
	switch state {
	case "READY_FOR_ANALYSIS", "ANALYZING":
		return recordingAnalysisDelivery{TypeVideoAnalysis, "default", recordingAnalysisTimeout}
	case recordingCloudAnalysisState, recordingCloudSubmitRedisPollState, recordingCloudSubmitCloudPollState:
		return recordingAnalysisDelivery{kind: TypeVideoAnalysis, timeout: recordingAnalysisTimeout}
	case recordingLegacyBatchState:
		return recordingAnalysisDelivery{TypeRecordingPass2Poll, LegacyRecordingPass2QueueName, recordingPollTimeout}
	case recordingSubmitState, recordingCloudSubmitState:
		return recordingAnalysisDelivery{TypeVideoAnalysis, RecordingPass2QueueName, recordingAnalysisTimeout}
	case recordingPass2State:
		return recordingAnalysisDelivery{TypeRecordingPass2Poll, RecordingPass2QueueName, recordingPollTimeout}
	case recordingCloudPollState:
		return recordingAnalysisDelivery{kind: TypeRecordingPass2Poll, timeout: recordingPollTimeout}
	case recordingSegmentsState:
		return recordingAnalysisDelivery{TypeRecordingPass2Segment, RecordingPass2QueueName, recordingSegmentTimeout}
	case recordingCloudSegmentsState:
		return recordingAnalysisDelivery{kind: TypeRecordingPass2Segment, timeout: recordingSegmentTimeout}
	case recordingFinalizeState:
		return recordingAnalysisDelivery{TypeRecordingFinalize, RecordingPass2QueueName, recordingFinalizeTimeout}
	case recordingCloudFinalizeState:
		return recordingAnalysisDelivery{kind: TypeRecordingFinalize, timeout: recordingFinalizeTimeout}
	default:
		return recordingAnalysisDelivery{}
	}
}

// An expired Redis analysis may return to READY_FOR_ANALYSIS with the original
// attempt count. Only manual retry resets that ownership evidence.
func freshRecordingAnalysis(run db.RecordingMediaRun) bool {
	return run.VideoAnalysisExecutionBackend == "" && run.AnalysisAttempts == 0
}

// Commit the initial cloud handoff before making the remote request. A second
// coordinator with a stale snapshot cannot switch owners or issue another task.
func (w *Worker) dispatchInitialRecordingAnalysis(ctx context.Context, p VideoAnalysisPayload, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation) error {
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	cloud := freshRecordingAnalysis(run) && router.RoutesToCloudTasks(TypeVideoAnalysis)
	if cloud {
		run.State = recordingCloudAnalysisState
	}
	reserved := false
	err := w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		result := tx.Model(&db.RecordingMediaRun{}).
			Where("id = ? AND state = 'READY_FOR_ANALYSIS' AND dispatch_version = ? AND analysis_dispatched = false", run.ID, run.DispatchVersion).
			Updates(map[string]any{"state": run.State, "analysis_dispatched": true})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if !cloud {
			return w.enqueueRecordingAnalysis(ctx, p, run, prep, nil)
		}
		reserved = true
		return nil
	})
	if err != nil || !reserved {
		return err
	}
	return w.enqueueRecordingAnalysis(ctx, p, run, prep, nil)
}

func (w *Worker) enqueueRecordingAnalysis(ctx context.Context, p VideoAnalysisPayload, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation, due *time.Time) error {
	delivery := recordingDelivery(run.State)
	if delivery.kind == "" {
		return errRecordingMediaStale
	}
	p.SessionID, p.ProfileID, p.MediaRunID = run.SessionID, run.ProfileID, run.ID
	p.FilePath = "gs://" + w.BucketName + "/" + prep.OutputObject
	p.SourceGeneration, p.AnalysisPreparationID = prep.OutputGeneration, prep.ID
	p.MediaDispatchVersion = run.DispatchVersion
	p.Pass2WindowIndex = nil
	id := recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion)
	if column, _ := recordingCloudCheck(run); column != "" {
		return w.dispatchCloudRecordingAnalysis(ctx, run, p, id, due)
	}
	if delivery.kind == TypeRecordingPass2Segment {
		plan, err := loadRecordingPass2(prep)
		if err != nil {
			return err
		}
		if plan.StopSegments {
			return nil
		}
		if run.State == recordingCloudSegmentsState {
			return w.dispatchCloudSegments(ctx, run, p, plan, id)
		}
		for _, index := range plan.segmentWave() {
			if _, started := plan.StartedSegments[index]; started {
				continue
			}
			p.Pass2WindowIndex = &index
			if err := w.enqueueAnalysisDelivery(p, delivery, segmentTaskID(id, index), nil); err != nil {
				return err
			}
		}
		return nil
	}
	return w.enqueueAnalysisDelivery(p, delivery, id, due)
}

func (w *Worker) enqueueAnalysisDelivery(p VideoAnalysisPayload, delivery recordingAnalysisDelivery, id string, due *time.Time) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	opts := []asynq.Option{
		asynq.Queue(delivery.queue), asynq.Timeout(delivery.timeout), asynq.Retention(24 * time.Hour),
		asynq.TaskID(id), asynq.MaxRetry(3),
	}
	if due != nil {
		opts = append(opts, asynq.ProcessAt(*due))
	}
	queue := recordingBaseQueue(w.QueueClient)
	task := asynq.NewTask(delivery.kind, data, opts...)
	// Redis stages keep their owner across producer flag changes.
	if router, ok := queue.(*RoutingQueueClient); ok && (delivery.kind == TypeRecordingPass2Poll || delivery.kind == TypeRecordingFinalize) {
		_, err = router.enqueueFallback(task)
	} else {
		_, err = queue.Enqueue(task)
	}
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}

func recordingAnalysisTerminalUpdates(state string) map[string]any {
	return map[string]any{
		"state": state, "lease_token": "", "lease_expires_at": nil,
		"next_attempt_at": nil, "video_analysis_check_at": nil, "pass2_poll_check_at": nil, "finalize_check_at": nil,
		"coordinate_dirty": false, "coordinate_lease_token": "", "coordinate_check_at": nil,
		"merge_job_slot": 0,
	}
}

// The caller holds the session fence and run row lock. Publication and the
// final release are separate transactions, so history can already be complete.
func repairRecordingCompletion(tx *gorm.DB, run db.RecordingMediaRun) (bool, error) {
	var completed int64
	if err := tx.Model(&db.AnalysisResult{}).Where("profile_id = ? AND session_id = ? AND status = ? AND updated_at >= ?", run.ProfileID, run.SessionID, "COMPLETED", run.CreatedAt).Count(&completed).Error; err != nil || completed == 0 {
		return false, err
	}
	return true, tx.Model(&run).Updates(recordingAnalysisTerminalUpdates("COMPLETED")).Error
}

func (w *Worker) failRecordingAnalysisTx(ctx context.Context, tx *gorm.DB, run db.RecordingMediaRun, prepID uint, cause error) error {
	scoped := *w
	scoped.DB = tx
	payload := VideoAnalysisPayload{SessionID: run.SessionID, ProfileID: run.ProfileID}
	failed := &db.AnalysisResult{
		SessionID: run.SessionID, ProfileID: run.ProfileID, Status: "FAILED", AnalysisType: db.AnalysisTypeWOD,
		Output: videoAnalysisFailureMessage(cause), AvailableVideos: db.CommaStringArray{"merged"},
	}
	if err := scoped.persistVideoAnalysisFailed(ctx, payload, failed); err != nil {
		return err
	}
	if err := detachPass2Batch(tx, prepID); err != nil {
		return err
	}
	updates := recordingAnalysisTerminalUpdates("FAILED")
	updates["failed_stage"] = "analysis"
	updates["safe_error"] = failed.Output
	return tx.Model(&run).Updates(updates).Error
}

func (w *Worker) handleRecordingVideoAnalysisTask(ctx context.Context, p VideoAnalysisPayload, kind string, cloud bool) error {
	if p.AnalysisPreparationID == 0 || p.SourceGeneration <= 0 || (kind == TypeRecordingPass2Segment) != (p.Pass2WindowIndex != nil) {
		return fmt.Errorf("recording analysis input is not prepared: %w", asynq.SkipRetry)
	}
	var run db.RecordingMediaRun
	var prep db.AnalysisVideoPreparation
	token := uuid.NewString()
	claimed := false
	initial := false
	claim := func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND profile_id = ? AND session_id = ? AND version = ?", p.MediaRunID, p.ProfileID, p.SessionID, db.RecordingMediaVersion).First(&run).Error; err != nil {
			return err
		}
		if recordingDelivery(run.State).kind != kind || p.MediaDispatchVersion != run.DispatchVersion {
			return errRecordingMediaStale
		}
		column, checkAt := recordingCloudCheck(run)
		cloudOwned := column != "" || run.State == recordingCloudSegmentsState
		if cloud != cloudOwned || (column != "" && checkAt == nil) {
			return errRecordingMediaStale
		}
		if run.LeaseToken != "" && run.LeaseExpiresAt != nil && run.LeaseExpiresAt.After(time.Now()) {
			return errRecordingMediaStale
		}
		if done, err := repairRecordingCompletion(tx, run); done || err != nil {
			return err
		}
		if err := tx.Where("id = ? AND run_id = ? AND source_generation = ? AND preset_version = ? AND state = ?", p.AnalysisPreparationID, run.ID, run.MergedGeneration, RecordingAnalysisPreset, "READY").First(&prep).Error; err != nil {
			return err
		}
		if prep.OutputGeneration != p.SourceGeneration || p.FilePath != "gs://"+w.BucketName+"/"+prep.OutputObject {
			return fmt.Errorf("recording analysis source does not match prepared generation: %w", asynq.SkipRetry)
		}
		if kind == TypeRecordingPass2Segment {
			if err := claimRecordingSegment(tx, p, run, &prep); err != nil {
				return err
			}
			claimed = true
			return nil
		}
		if expiredCloudAnalysisClaim(run) {
			return w.failRecordingAnalysisTx(ctx, tx, run, prep.ID, nil)
		}
		initial = run.State == "ANALYZING" || run.State == "READY_FOR_ANALYSIS" || run.State == recordingCloudAnalysisState
		if initial {
			if len(prep.Pass2Batch) > 0 {
				// Recovery promotes an older saved plan without downloading the input again.
				return errRecordingMediaStale
			}
			if !cloud {
				run.State = "ANALYZING"
			}
			if run.AnalysisAttempts >= recordingMediaMaxAttempts || (!cloud && getRetryCount(ctx) >= 3) {
				return w.failRecordingAnalysisTx(ctx, tx, run, prep.ID, nil)
			}
			run.AnalysisAttempts++
		} else {
			if len(prep.Pass2Batch) == 0 || (kind == TypeRecordingFinalize && run.LeaseToken != "") {
				// A lost finalizer may have issued paid requests. Only an explicit
				// manual retry can authorize another synthesis.
				return w.failRecordingAnalysisTx(ctx, tx, run, prep.ID, nil)
			}
			if run.NextAttemptAt != nil && run.NextAttemptAt.After(time.Now()) {
				// A 2xx for an early HTTP delivery would consume the only poll.
				if cloud {
					return errCloudTaskNotDue
				}
				return errRecordingMediaStale
			}
		}
		claimed = true
		updates := map[string]any{
			"state": run.State, "lease_token": token, "lease_expires_at": time.Now().UTC().Add(recordingMediaLeaseDuration),
			"analysis_attempts": run.AnalysisAttempts, "analysis_dispatched": true, "next_attempt_at": nil,
		}
		backend := "redis"
		if cloud {
			backend = "cloud_tasks"
		}
		switch kind {
		case TypeVideoAnalysis:
			if initial {
				run.VideoAnalysisExecutionBackend = backend
				updates["video_analysis_execution_backend"] = backend
			} else if cloud {
				// A submission already has a durable plan. After a crash resume
				// by polling its saved jobs. Never replay the same Create request.
				run.State = w.recordingPollStage(run.State)
				updates["state"] = run.State
				updates["video_analysis_check_at"] = nil
			}
		case TypeRecordingPass2Poll:
			updates["pass2_poll_execution_backend"] = backend
		case TypeRecordingFinalize:
			updates["finalize_execution_backend"] = backend
		}
		return tx.Model(&run).Updates(updates).Error
	}
	err := w.withTaskClaim(ctx, cloud, func(owner *Worker) error {
		return db.WithSessionAutomaticWork(ctx, owner.DB, p.ProfileID, p.SessionID, claim)
	})
	if err != nil {
		if recordingMediaIgnored(err) {
			return nil
		}
		return err
	}
	if !claimed {
		return nil
	}
	if kind == TypeRecordingPass2Segment {
		return w.executeRecordingSegment(ctx, p, run, prep)
	}
	workCtx, done, err := w.recordingMediaContext(ctx, run, "recording_media_runs", run.ID, token)
	if err != nil {
		return err
	}
	defer done()
	deliveryStarted := time.Now()
	scoped := w.scopedSessionWorker(workCtx)
	if initial {
		err = scoped.handleVideoAnalysisTask(workCtx, p, &prep)
	} else {
		err = scoped.resumeRecordingPass2(workCtx, p, &prep, kind)
	}
	var pending *pass2Handoff
	if errors.As(err, &pending) {
		// Commit ownership of the next delivery before contacting the queue. Recovery
		// can reconstruct these exact tasks if enqueue fails or the worker exits.
		run.State = w.nextRecordingStage(run, pending.state)
		run.DispatchVersion++
		run.VideoAnalysisCheckAt = nil
		run.Pass2PollCheckAt = nil
		run.FinalizeCheckAt = nil
		releaseErr := scoped.withSessionPublication(workCtx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			result := tx.Model(&db.RecordingMediaRun{}).
				Where("id = ? AND lease_token = ? AND dispatch_version = ?", run.ID, token, p.MediaDispatchVersion).
				Updates(map[string]any{
					"state": run.State, "lease_token": "", "lease_expires_at": nil,
					"next_attempt_at": pending.at, "dispatch_version": run.DispatchVersion,
					"video_analysis_check_at": nil, "pass2_poll_check_at": nil, "finalize_check_at": nil,
				})
			if result.Error == nil && result.RowsAffected != 1 {
				return errRecordingMediaStale
			}
			return result.Error
		})
		if releaseErr != nil {
			return sessionWorkResult(workCtx, releaseErr)
		}
		message := "Pass 2 delivery scheduled"
		if run.State == recordingPass2State || run.State == recordingCloudPollState {
			message = "Pass 2 batch awaiting poll"
		}
		w.logger.Info(message, zap.String("session_id", run.SessionID),
			zap.String("stage", run.State), zap.Int64("dispatch_version", run.DispatchVersion), zap.Timep("next_attempt_at", pending.at),
			zap.Int64("delivery_ms", time.Since(deliveryStarted).Milliseconds()))
		w.dispatchRecordingContinuation(ctx, p, run, prep, pending.at)
		return nil
	}
	// Keep an uncertain committed reservation intact on retriable errors.
	failed := err != nil && (cloud || kind == TypeRecordingFinalize || errors.Is(err, asynq.SkipRetry) || getRetryCount(ctx) >= 3)
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	persistErr := db.WithSessionAutomaticWork(persistCtx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND lease_token = ?", run.ID, token).First(&current).Error; err != nil {
			return err
		}
		if failed {
			if done, err := repairRecordingCompletion(tx, current); done || err != nil {
				return err
			}
			return w.failRecordingAnalysisTx(persistCtx, tx, current, prep.ID, err)
		}
		release := map[string]any{"lease_token": "", "lease_expires_at": nil}
		if err == nil {
			release = recordingAnalysisTerminalUpdates("COMPLETED")
		}
		release["failed_stage"] = ""
		return tx.Model(&current).Updates(release).Error
	})
	if errors.Is(persistErr, db.ErrSessionWorkCancelled) {
		return w.DB.WithContext(persistCtx).Model(&db.RecordingMediaRun{}).
			Where("id = ? AND lease_token = ?", run.ID, token).
			Updates(recordingAnalysisTerminalUpdates("CANCELLED")).Error
	}
	if persistErr != nil && !errors.Is(persistErr, gorm.ErrRecordNotFound) {
		return persistErr
	}
	if failed && !errors.Is(err, asynq.SkipRetry) {
		return fmt.Errorf("recording analysis failed: %v: %w", err, asynq.SkipRetry)
	}
	return sessionWorkResult(workCtx, err)
}

func (w *Worker) resumeRecordingPass2(ctx context.Context, p VideoAnalysisPayload, prep *db.AnalysisVideoPreparation, kind string) error {
	plan, err := loadRecordingPass2(*prep)
	if err != nil {
		return err
	}
	p.WorkoutType, p.WODDescription = plan.WorkoutType, plan.WODDescription
	if kind == TypeRecordingFinalize {
		return w.finalizeRecordingPass2(ctx, p, *prep, plan)
	}
	return w.continueRecordingPass2(ctx, p, prep, plan, kind == TypeRecordingPass2Poll)
}

func (w *Worker) dispatchRecordingContinuation(ctx context.Context, p VideoAnalysisPayload, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation, due *time.Time) {
	if err := w.enqueueRecordingAnalysis(ctx, p, run, prep, due); err != nil {
		w.logger.Warn("Recording analysis enqueue deferred to recovery", zap.String("session_id", run.SessionID),
			zap.String("stage", run.State), zap.Error(err))
	}
}

// Only missing or terminal queue deliveries are recovered. A scheduled retry
// remains owned by Asynq, so a recovery tick cannot create another paid call.
func (w *Worker) recoverRecordingVideoAnalysis(ctx context.Context, run db.RecordingMediaRun) error {
	if run.LeaseToken != "" && run.LeaseExpiresAt != nil && run.LeaseExpiresAt.After(time.Now()) {
		return nil
	}
	column, checkAt := recordingCloudCheck(run)
	if checkAt != nil && checkAt.After(time.Now()) && !expiredCloudAnalysisClaim(run) {
		return nil
	}
	if w.QueueInspector == nil && column == "" && run.State != recordingCloudSegmentsState {
		return errors.New("analysis recovery requires a queue inspector")
	}
	var prep db.AnalysisVideoPreparation
	if err := w.DB.WithContext(ctx).Where("run_id = ? AND source_generation = ? AND preset_version = ? AND state = ?", run.ID, run.MergedGeneration, RecordingAnalysisPreset, "READY").First(&prep).Error; err != nil {
		return err
	}
	if column != "" {
		return w.recoverCloudRecordingAnalysis(ctx, run, prep)
	}
	if run.State == recordingSegmentsState || run.State == recordingCloudSegmentsState {
		return w.recoverRecordingSegments(ctx, run, prep)
	}
	delivery := recordingDelivery(run.State)
	if delivery.kind == "" {
		return nil
	}
	info, err := w.QueueInspector.GetTaskInfo(delivery.queue, recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion))
	if err != nil && !errors.Is(err, asynq.ErrTaskNotFound) && !errors.Is(err, asynq.ErrQueueNotFound) {
		return err
	}
	if info != nil {
		switch info.State {
		case asynq.TaskStatePending, asynq.TaskStateActive, asynq.TaskStateScheduled, asynq.TaskStateRetry, asynq.TaskStateAggregating:
			return nil
		}
	}
	var resume *db.RecordingMediaRun
	err = db.WithSessionAutomaticWork(ctx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, run.ID).Error; err != nil {
			return err
		}
		if current.State != run.State || current.DispatchVersion != run.DispatchVersion || (current.LeaseExpiresAt != nil && current.LeaseExpiresAt.After(time.Now())) {
			return nil
		}
		if done, err := repairRecordingCompletion(tx, current); done || err != nil {
			return err
		}
		if current.State == recordingFinalizeState && current.LeaseToken != "" {
			return w.failRecordingAnalysisTx(ctx, tx, current, prep.ID, nil)
		}
		if len(prep.Pass2Batch) > 0 {
			resume = &current
			if delivery.queue == RecordingPass2QueueName && info == nil && current.LeaseToken == "" {
				// Missing enqueue after a committed handoff: reuse the reserved ID.
				return nil
			}
			// A retained task owns its ID for 24h. Fence it and any expired
			// claimant, keeping the original stage and its next poll deadline.
			if delivery.queue != RecordingPass2QueueName {
				current.State = recordingPass2State
			}
			current.DispatchVersion++
			return tx.Model(&current).Updates(map[string]any{
				"state": current.State, "dispatch_version": current.DispatchVersion, "lease_token": "", "lease_expires_at": nil,
			}).Error
		}
		if delivery.queue != "default" || current.AnalysisAttempts >= recordingMediaMaxAttempts {
			return w.failRecordingAnalysisTx(ctx, tx, current, prep.ID, nil)
		}
		return tx.Model(&current).Updates(map[string]any{"state": "READY_FOR_ANALYSIS", "analysis_dispatched": false, "dispatch_version": gorm.Expr("dispatch_version + 1"), "lease_token": "", "lease_expires_at": nil}).Error
	})
	if err != nil || resume == nil {
		return err
	}
	var payload VideoAnalysisPayload
	if err := json.Unmarshal(resume.Payload, &payload); err != nil {
		return err
	}
	return w.enqueueRecordingAnalysis(ctx, payload, *resume, prep, resume.NextAttemptAt)
}
