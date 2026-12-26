package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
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
	timeout time.Duration
}

// Only HTTP stages have deliverable work. Historical Redis stages are retired separately.
func recordingDelivery(state string) recordingAnalysisDelivery {
	switch state {
	case recordingCloudAnalysisState, recordingCloudSubmitRedisPollState, recordingCloudSubmitCloudPollState:
		return recordingAnalysisDelivery{kind: TypeVideoAnalysis, timeout: recordingAnalysisTimeout}
	case recordingCloudPollState:
		return recordingAnalysisDelivery{kind: TypeRecordingPass2Poll, timeout: recordingPollTimeout}
	case recordingCloudSegmentsState:
		return recordingAnalysisDelivery{kind: TypeRecordingPass2Segment, timeout: recordingSegmentTimeout}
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
	if !freshRecordingAnalysis(run) {
		return errRecordingMediaStale
	}
	run.State = recordingCloudAnalysisState
	reserved := false
	err := w.withSessionPublication(ctx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		result := tx.Model(&db.RecordingMediaRun{}).
			Where("id = ? AND state = 'READY_FOR_ANALYSIS' AND dispatch_version = ? AND analysis_dispatched = false", run.ID, run.DispatchVersion).
			Updates(map[string]any{"state": run.State, "analysis_dispatched": true})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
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
	if delivery.kind != TypeRecordingPass2Segment {
		return w.dispatchCloudRecordingAnalysis(ctx, run, p, id, due)
	}
	plan, err := loadRecordingPass2(prep)
	if err != nil || plan.StopSegments {
		return err
	}
	return w.dispatchCloudSegments(ctx, run, p, plan, id)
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

func (w *Worker) handleRecordingVideoAnalysisTask(ctx context.Context, p VideoAnalysisPayload, kind string) error {
	if p.AnalysisPreparationID == 0 || p.SourceGeneration <= 0 || (kind == TypeRecordingPass2Segment) != (p.Pass2WindowIndex != nil) {
		return fmt.Errorf("recording analysis input is not prepared: %w", ErrSkipRetry)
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
		if column != "" && checkAt == nil {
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
			return fmt.Errorf("recording analysis source does not match prepared generation: %w", ErrSkipRetry)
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
		initial = run.State == recordingCloudAnalysisState
		if initial {
			if len(prep.Pass2Batch) > 0 {
				// Recovery promotes an older saved plan without downloading the input again.
				return errRecordingMediaStale
			}
			if run.AnalysisAttempts >= recordingMediaMaxAttempts {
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
				return errCloudTaskNotDue
			}
		}
		claimed = true
		updates := map[string]any{
			"state": run.State, "lease_token": token, "lease_expires_at": time.Now().UTC().Add(recordingMediaLeaseDuration),
			"analysis_attempts": run.AnalysisAttempts, "analysis_dispatched": true, "next_attempt_at": nil,
		}
		switch kind {
		case TypeVideoAnalysis:
			if initial {
				run.VideoAnalysisExecutionBackend = "cloud_tasks"
				updates["video_analysis_execution_backend"] = "cloud_tasks"
			} else {
				// A submission already has a durable plan. After a crash resume
				// by polling its saved jobs. Never replay the same Create request.
				run.State = recordingCloudPollState
				updates["state"] = run.State
				updates["video_analysis_check_at"] = nil
			}
		case TypeRecordingPass2Poll:
			updates["pass2_poll_execution_backend"] = "cloud_tasks"
		case TypeRecordingFinalize:
			updates["finalize_execution_backend"] = "cloud_tasks"
		}
		return tx.Model(&run).Updates(updates).Error
	}
	err := w.withTaskClaim(ctx, func(owner *Worker) error {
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
		run.State = pending.state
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
		if run.State == recordingCloudPollState {
			message = "Pass 2 batch awaiting poll"
		}
		w.logger.Info(message, zap.String("session_id", run.SessionID),
			zap.String("stage", run.State), zap.Int64("dispatch_version", run.DispatchVersion), zap.Timep("next_attempt_at", pending.at),
			zap.Int64("delivery_ms", time.Since(deliveryStarted).Milliseconds()))
		w.dispatchRecordingContinuation(ctx, p, run, prep, pending.at)
		return nil
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	persistErr := db.WithSessionAutomaticWork(persistCtx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND lease_token = ?", run.ID, token).First(&current).Error; err != nil {
			return err
		}
		if err != nil {
			if done, err := repairRecordingCompletion(tx, current); done || err != nil {
				return err
			}
			return w.failRecordingAnalysisTx(persistCtx, tx, current, prep.ID, err)
		}
		release := recordingAnalysisTerminalUpdates("COMPLETED")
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
	if err != nil && !errors.Is(err, ErrSkipRetry) {
		return fmt.Errorf("recording analysis failed: %v: %w", err, ErrSkipRetry)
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

func (w *Worker) recoverRecordingVideoAnalysis(ctx context.Context, run db.RecordingMediaRun) error {
	if run.LeaseToken != "" && run.LeaseExpiresAt != nil && run.LeaseExpiresAt.After(time.Now()) {
		return nil
	}
	column, checkAt := recordingCloudCheck(run)
	if checkAt != nil && checkAt.After(time.Now()) && !expiredCloudAnalysisClaim(run) {
		return nil
	}
	if column == "" && run.State != recordingCloudSegmentsState {
		return nil
	}
	var prep db.AnalysisVideoPreparation
	if err := w.DB.WithContext(ctx).Where("run_id = ? AND source_generation = ? AND preset_version = ? AND state = ?", run.ID, run.MergedGeneration, RecordingAnalysisPreset, "READY").First(&prep).Error; err != nil {
		return err
	}
	if column != "" {
		return w.recoverCloudRecordingAnalysis(ctx, run, prep)
	}
	return w.recoverRecordingSegments(ctx, run, prep)
}
