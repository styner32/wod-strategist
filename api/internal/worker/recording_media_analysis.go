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

func (w *Worker) enqueueRecordingAnalysis(p VideoAnalysisPayload, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation, due *time.Time) error {
	p.SessionID, p.ProfileID, p.MediaRunID = run.SessionID, run.ProfileID, run.ID
	p.FilePath = "gs://" + w.BucketName + "/" + prep.OutputObject
	p.SourceGeneration, p.AnalysisPreparationID = prep.OutputGeneration, prep.ID
	p.MediaDispatchVersion = run.DispatchVersion
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	opts := []asynq.Option{
		asynq.Timeout(videoAnalysisTaskTimeout), asynq.Retention(24 * time.Hour),
		asynq.TaskID(recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion)),
	}
	kind := TypeVideoAnalysis
	if run.State == recordingPass2State {
		kind = TypeRecordingPass2Poll
		opts = append(opts, asynq.Queue(RecordingPass2QueueName))
	}
	if due != nil {
		opts = append(opts, asynq.ProcessAt(*due))
	}
	_, err = recordingBaseQueue(w.QueueClient).Enqueue(asynq.NewTask(kind, data, opts...))
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}

func (w *Worker) handleRecordingVideoAnalysisTask(ctx context.Context, p VideoAnalysisPayload, isPoll bool) error {
	if p.AnalysisPreparationID == 0 || p.SourceGeneration <= 0 {
		return fmt.Errorf("recording analysis input is not prepared: %w", asynq.SkipRetry)
	}
	var run db.RecordingMediaRun
	var prep db.AnalysisVideoPreparation
	token := uuid.NewString()
	alreadyCompleted := false
	err := db.WithSessionAutomaticWork(ctx, w.DB, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND profile_id = ? AND session_id = ? AND version = ?", p.MediaRunID, p.ProfileID, p.SessionID, db.RecordingMediaVersion).First(&run).Error; err != nil {
			return err
		}
		if isPoll != (run.State == recordingPass2State) {
			return errRecordingMediaStale
		}
		if !isPoll && run.State != "READY_FOR_ANALYSIS" && run.State != "ANALYZING" {
			return errRecordingMediaStale
		}
		if p.MediaDispatchVersion != run.DispatchVersion {
			return errRecordingMediaStale
		}
		var completed int64
		if err := tx.Model(&db.AnalysisResult{}).Where("profile_id = ? AND session_id = ? AND status = ? AND updated_at >= ?", run.ProfileID, run.SessionID, "COMPLETED", run.CreatedAt).Count(&completed).Error; err != nil {
			return err
		}
		if completed > 0 {
			alreadyCompleted = true
			return tx.Model(&run).Updates(map[string]any{"state": "COMPLETED", "lease_token": "", "lease_expires_at": nil}).Error
		}
		if run.LeaseToken != "" && run.LeaseExpiresAt != nil && run.LeaseExpiresAt.After(time.Now()) {
			return errRecordingMediaStale
		}
		if err := tx.Where("id = ? AND run_id = ? AND source_generation = ? AND state = ?", p.AnalysisPreparationID, run.ID, run.MergedGeneration, "READY").First(&prep).Error; err != nil {
			return err
		}
		if prep.OutputGeneration != p.SourceGeneration || p.FilePath != "gs://"+w.BucketName+"/"+prep.OutputObject {
			return fmt.Errorf("recording analysis source does not match prepared generation: %w", asynq.SkipRetry)
		}
		if isPoll && len(prep.Pass2Batch) == 0 {
			return fmt.Errorf("Pass 2 poll missing persisted plan: %w", asynq.SkipRetry)
		}
		run.State = "ANALYZING"
		if len(prep.Pass2Batch) > 0 {
			run.State = recordingPass2State
			if run.NextAttemptAt != nil && run.NextAttemptAt.After(time.Now()) {
				return errRecordingMediaStale
			}
		} else if run.AnalysisAttempts >= recordingMediaMaxAttempts {
			ctx = WithRetryCount(ctx, 3)
		} else {
			run.AnalysisAttempts++
		}
		return tx.Model(&run).Updates(map[string]any{
			"state": run.State, "lease_token": token, "lease_expires_at": time.Now().UTC().Add(recordingMediaLeaseDuration),
			"analysis_attempts": run.AnalysisAttempts, "analysis_dispatched": true, "next_attempt_at": nil,
		}).Error
	})
	if err != nil {
		if recordingMediaIgnored(err) {
			return nil
		}
		return err
	}
	if alreadyCompleted {
		return nil
	}
	workCtx, done, err := w.recordingMediaContext(ctx, run, "recording_media_runs", run.ID, token)
	if err != nil {
		return err
	}
	defer done()
	deliveryStarted := time.Now()
	scoped := w.scopedSessionWorker(workCtx)
	err = scoped.handleVideoAnalysisTask(workCtx, p, &prep)
	var pending *pass2PollPending
	if errors.As(err, &pending) {
		// Commit ownership of the next delivery before contacting Redis. Recovery
		// can reconstruct this exact task if enqueue fails or the worker exits.
		run.State = recordingPass2State
		run.DispatchVersion++
		releaseErr := scoped.withSessionPublication(workCtx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			result := tx.Model(&db.RecordingMediaRun{}).
				Where("id = ? AND state = ? AND lease_token = ? AND dispatch_version = ?", run.ID, recordingPass2State, token, p.MediaDispatchVersion).
				Updates(map[string]any{
					"lease_token": "", "lease_expires_at": nil,
					"next_attempt_at": pending.at, "dispatch_version": run.DispatchVersion,
				})
			if result.Error == nil && result.RowsAffected != 1 {
				return errRecordingMediaStale
			}
			return result.Error
		})
		if releaseErr != nil {
			return sessionWorkResult(workCtx, releaseErr)
		}
		w.logger.Info("Pass 2 batch awaiting poll", zap.String("session_id", run.SessionID),
			zap.Int64("dispatch_version", run.DispatchVersion), zap.Time("next_attempt_at", pending.at),
			zap.Int64("delivery_ms", time.Since(deliveryStarted).Milliseconds()))
		if err := w.enqueueRecordingAnalysis(p, run, prep, &pending.at); err != nil {
			w.logger.Warn("Pass 2 poll enqueue deferred to recovery", zap.String("session_id", run.SessionID), zap.Error(err))
		}
		return nil
	}
	// A retriable error can follow an uncertain DB commit. Keep the persisted
	// state so a completed batch reservation never reverts to ANALYZING.
	release := map[string]any{"lease_token": "", "lease_expires_at": nil, "failed_stage": ""}
	failed := err != nil && (errors.Is(err, asynq.SkipRetry) || getRetryCount(ctx) >= 3)
	if err == nil {
		release["state"] = "COMPLETED"
	} else if failed {
		release["state"], release["failed_stage"] = "FAILED", "analysis"
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if errors.Is(db.SessionAutomaticWorkAllowed(persistCtx, w.DB, run.ProfileID, run.SessionID), db.ErrSessionWorkCancelled) {
		_ = w.DB.WithContext(persistCtx).Model(&db.RecordingMediaRun{}).Where("id = ? AND lease_token = ?", run.ID, token).Updates(map[string]any{"state": "CANCELLED", "lease_token": "", "lease_expires_at": nil}).Error
		return nil
	}
	persistErr := db.WithSessionAutomaticWork(persistCtx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		result := tx.Model(&db.RecordingMediaRun{}).Where("id = ? AND lease_token = ?", run.ID, token).Updates(release)
		if result.Error != nil || result.RowsAffected == 0 || !failed {
			return result.Error
		}
		return detachPass2Batch(tx, prep.ID)
	})
	if persistErr != nil {
		return persistErr
	}
	return sessionWorkResult(workCtx, err)
}

// Only missing or terminal queue deliveries are recovered. A scheduled retry
// remains owned by Asynq, so a recovery tick cannot create another paid call.
func (w *Worker) recoverRecordingVideoAnalysis(ctx context.Context, run db.RecordingMediaRun) error {
	if run.LeaseToken != "" && run.LeaseExpiresAt != nil && run.LeaseExpiresAt.After(time.Now()) {
		return nil
	}
	if w.QueueInspector == nil {
		return errors.New("analysis recovery requires a queue inspector")
	}
	var prep db.AnalysisVideoPreparation
	if err := w.DB.WithContext(ctx).Where("run_id = ? AND source_generation = ? AND preset_version = ? AND state = ?", run.ID, run.MergedGeneration, RecordingAnalysisPreset, "READY").First(&prep).Error; err != nil {
		return err
	}
	queue := "default"
	if run.State == recordingPass2State {
		queue = RecordingPass2QueueName
	}
	info, err := w.QueueInspector.GetTaskInfo(queue, recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion))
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
		if current.State != recordingPass2State && current.State != "ANALYZING" && current.State != "READY_FOR_ANALYSIS" {
			return nil
		}
		if current.State != run.State || current.DispatchVersion != run.DispatchVersion || (current.LeaseExpiresAt != nil && current.LeaseExpiresAt.After(time.Now())) {
			return nil
		}
		var completed int64
		if err := tx.Model(&db.AnalysisResult{}).Where("profile_id = ? AND session_id = ? AND status = ? AND updated_at >= ?", current.ProfileID, current.SessionID, "COMPLETED", current.CreatedAt).Count(&completed).Error; err != nil {
			return err
		}
		if completed > 0 {
			return tx.Model(&current).Updates(map[string]any{"state": "COMPLETED", "lease_token": "", "lease_expires_at": nil}).Error
		}
		if len(prep.Pass2Batch) > 0 {
			resume = &current
			if current.State == recordingPass2State && info == nil && current.LeaseToken == "" {
				// Missing enqueue after a committed handoff: reuse the reserved ID.
				return nil
			}
			// A retained terminal task owns its ID for 24h. Fence it and any
			// expired claimant without moving the next poll ahead of its due time.
			current.State = recordingPass2State
			current.DispatchVersion++
			return tx.Model(&current).Updates(map[string]any{
				"state": current.State, "dispatch_version": current.DispatchVersion, "lease_token": "", "lease_expires_at": nil,
			}).Error
		}
		if current.State == recordingPass2State || current.AnalysisAttempts >= recordingMediaMaxAttempts {
			// Keep the existing history status terminal too when a worker dies
			// before its ordinary final retry can publish the failure.
			scoped := *w
			scoped.DB = tx
			payload := VideoAnalysisPayload{SessionID: current.SessionID, ProfileID: current.ProfileID}
			failed := &db.AnalysisResult{SessionID: current.SessionID, ProfileID: current.ProfileID, Status: "FAILED", AnalysisType: db.AnalysisTypeWOD, Output: "동영상 분석 중 오류가 발생했습니다. 다시 시도해주세요.", AvailableVideos: db.CommaStringArray{"merged"}}
			if err := scoped.persistVideoAnalysisFailed(ctx, payload, failed); err != nil {
				return err
			}
			return tx.Model(&current).Updates(map[string]any{"state": "FAILED", "failed_stage": "analysis", "safe_error": "동영상 분석 중 오류가 발생했습니다. 다시 시도해주세요.", "lease_token": "", "lease_expires_at": nil}).Error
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
	return w.enqueueRecordingAnalysis(payload, *resume, prep, resume.NextAttemptAt)
}
