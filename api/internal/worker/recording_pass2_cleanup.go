package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Detach stopped work under the run lock. Successful window observations
// survive cleanup for the next manual attempt.
func detachPass2Batch(tx *gorm.DB, prepID uint) error {
	return tx.Model(&db.AnalysisVideoPreparation{}).Where("id = ? AND pass2_batch IS NOT NULL", prepID).
		UpdateColumns(map[string]any{
			"pass2_batch": nil,
			"pass2_cleanup": gorm.Expr(`COALESCE(pass2_cleanup, '[]'::jsonb) ||
				jsonb_build_object('Jobs', pass2_batch->'Jobs', 'Upload', pass2_batch->'Upload', 'Keys', pass2_batch->'Keys')`),
		}).Error
}

// Never repeat Create when the response arrived but its DB commit failed.
// Reconcile the job by name first so a lost commit acknowledgement cannot
// cancel a job that the active plan already owns.
func (w *Worker) protectPass2Submission(ctx context.Context, p VideoAnalysisPayload, job pass2Job, keys []string, done bool) {
	if err := w.retainPass2CleanupJob(ctx, p, job, keys); err == nil {
		return
	}
	// Allow a fresh connection after a short DB interruption.
	time.Sleep(time.Second)
	if err := w.retainPass2CleanupJob(ctx, p, job, keys); err == nil {
		return
	}
	if !done {
		job.CancelAccepted = w.cancelPass2Job(context.WithoutCancel(ctx), job.Name)
	}
	if err := w.retainPass2CleanupJob(ctx, p, job, keys); err != nil {
		w.logger.Error("Could not retain unconfirmed Pass 2 job for cleanup",
			zap.String("session_id", p.SessionID), zap.String("job_name", job.Name),
			zap.Bool("cancel_accepted", job.CancelAccepted), zap.Error(err))
	}
}

// Gemini can acknowledge Create after archive or lease replacement. Persist
// only the cleanup identity. An uncertain commit may have saved the same job
// as active, so check both ledgers atomically before adding anything.
func (w *Worker) retainPass2CleanupJob(ctx context.Context, p VideoAnalysisPayload, job pass2Job, keys []string) error {
	if job.Name == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	match := map[string]any{"Jobs": []map[string]string{{"Name": job.Name}}}
	entry := recordingJSON(map[string]any{"Jobs": []pass2Job{job}, "Keys": keys})
	return w.DB.WithContext(ctx).Model(&db.AnalysisVideoPreparation{}).
		Where("id = ? AND run_id = ? AND output_generation = ?", p.AnalysisPreparationID, p.MediaRunID, p.SourceGeneration).
		Where("EXISTS (SELECT 1 FROM recording_media_runs WHERE id = ? AND profile_id = ? AND session_id = ? AND version = ?)",
			p.MediaRunID, p.ProfileID, p.SessionID, db.RecordingMediaVersion).
		Where("(pass2_batch @> ?::jsonb) IS NOT TRUE", recordingJSON(match)).
		Where("(pass2_cleanup @> ?::jsonb) IS NOT TRUE", recordingJSON([]map[string]any{match})).
		UpdateColumn("pass2_cleanup", gorm.Expr("COALESCE(pass2_cleanup, '[]'::jsonb) || ?::jsonb", entry)).Error
}

// Process one detached entry per recovery tick. A transient failure or worker
// exit leaves the remote identities available after the short cleanup lease.
func (w *Worker) cleanupStoppedPass2Batches(ctx context.Context) error {
	if w.GeminiClient == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var stopped struct {
		ID        uint
		State     string
		SessionID string
		ProfileID uint
	}
	var entry db.AnalysisVideoPreparation
	err := w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := tx.Table("analysis_video_preparations p").
			Select("p.id, r.state, r.session_id, r.profile_id").
			Joins("JOIN recording_media_runs r ON r.id = p.run_id").
			Where("(p.next_attempt_at IS NULL OR p.next_attempt_at <= NOW()) AND (p.pass2_cleanup IS NOT NULL OR (p.pass2_batch IS NOT NULL AND r.state IN ('CANCELLED', 'FAILED')))").
			Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Order("p.run_id").Limit(1).Find(&stopped).Error
		if err != nil || stopped.ID == 0 {
			return err
		}
		if stopped.State == "FAILED" || stopped.State == "CANCELLED" {
			if err := detachPass2Batch(tx, stopped.ID); err != nil {
				return err
			}
		}
		return tx.Model(&entry).Clauses(clause.Returning{Columns: []clause.Column{{Name: "pass2_cleanup"}}}).
			Where("id = ?", stopped.ID).UpdateColumn("next_attempt_at", time.Now().UTC().Add(time.Minute)).Error
	})
	if err != nil || stopped.ID == 0 {
		return err
	}
	var pending []pass2BatchState
	if err := json.Unmarshal(entry.Pass2Cleanup, &pending); err != nil {
		return fmt.Errorf("decode cleanup for preparation %d: %w", stopped.ID, err)
	}
	if len(pending) == 0 {
		return fmt.Errorf("empty cleanup for preparation %d", stopped.ID)
	}
	plan := &pending[0]
	results, confirmed, err := w.confirmStoppedPass2Jobs(ctx, plan.Jobs)
	if err != nil || !confirmed {
		return errors.Join(err, ctx.Err())
	}
	updates := map[string]any{
		"pass2_cleanup":   gorm.Expr("NULLIF(pass2_cleanup - 0, '[]'::jsonb)"),
		"next_attempt_at": nil,
	}
	// A batch can finish after the last cancellation check. Keep its paid
	// observations for a manual retry without publishing a failed session.
	payload := VideoAnalysisPayload{SessionID: stopped.SessionID, ProfileID: stopped.ProfileID}
	texts := make(map[string]string)
	for i, status := range results {
		if status == nil || status.Err != nil {
			continue
		}
		maps.Copy(texts, w.consumePass2Job(ctx, payload, plan, plan.Jobs[i], status))
	}
	if stopped.State == "FAILED" && len(texts) > 0 {
		updates["pass2_checkpoint"] = gorm.Expr("?::jsonb || pass2_checkpoint", recordingJSON(texts))
	}
	upload := plan.Upload
	if upload != nil && upload.FileName != "" {
		var references int64
		if err := w.DB.WithContext(ctx).Model(&db.AnalysisResult{}).
			Where("profile_id = ? AND session_id = ?", stopped.ProfileID, stopped.SessionID).
			Where("gemini_file_name = ? OR (gemini_file_uri <> '' AND gemini_file_uri = ?)", upload.FileName, upload.FileURI).
			Count(&references).Error; err != nil {
			return fmt.Errorf("check upload ownership: %w", err)
		}
		if references == 0 {
			if err := w.GeminiClient.DeleteFile(ctx, upload.FileName); !isTerminalBatchCancelError(err) {
				return fmt.Errorf("delete stopped upload for %s: %w", stopped.SessionID, err)
			}
		}
	}
	return w.DB.WithContext(ctx).Model(&db.AnalysisVideoPreparation{}).
		Where("id = ? AND pass2_cleanup->0 = (?::jsonb)->0", stopped.ID, entry.Pass2Cleanup).
		UpdateColumns(updates).Error
}

// A successful Cancel only acknowledges the request. Keep the cleanup lease
// until GET confirms every named job is terminal or no longer exists.
func (w *Worker) confirmStoppedPass2Jobs(ctx context.Context, jobs []pass2Job) ([]*gemini.BatchJobStatus, bool, error) {
	// At most maxConcurrentPass2Batches jobs have names. Give siblings the
	// same time budget even when one remote request stalls.
	confirmed := make([]bool, len(jobs))
	failures := make([]error, len(jobs))
	results := make([]*gemini.BatchJobStatus, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		if job.Name == "" {
			confirmed[i] = true
			continue
		}
		wg.Go(func() {
			status, err := w.GeminiClient.PollBatchJob(ctx, job.Model, job.Name, len(job.Indices))
			if err != nil {
				confirmed[i] = isTerminalBatchCancelError(err)
				if !confirmed[i] {
					failures[i] = fmt.Errorf("poll stopped Pass 2 job %s: %w", job.Name, err)
					w.logger.Warn("Could not verify stopped Pass 2 job", zap.String("job_name", job.Name), zap.Error(err))
				}
				return
			}
			if status.Done {
				results[i] = status
				confirmed[i] = true
				return
			}
			if !job.CancelAccepted && !w.cancelPass2Job(ctx, job.Name) {
				failures[i] = fmt.Errorf("cancel stopped Pass 2 job %s", job.Name)
			}
		})
	}
	wg.Wait()
	return results, !slices.Contains(confirmed, false), errors.Join(failures...)
}

func (w *Worker) cancelPass2Job(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := w.GeminiClient.CancelBatchJob(ctx, name); !isTerminalBatchCancelError(err) {
		w.logger.Warn("Could not cancel Pass 2 batch", zap.String("job_name", name), zap.Error(err))
		return false
	}
	return true
}
