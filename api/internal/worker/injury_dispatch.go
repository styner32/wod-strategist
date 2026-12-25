package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrInjuryAnalysisNotReady = errors.New("injury analysis requires a completed WOD analysis")
	ErrInjuryAnalysisStale    = errors.New("injury analysis attempt has changed")
	ErrInjuryNotApplicable    = errors.New("injury analysis is not applicable for this session")
)

const (
	injuryCheckDelay      = 2 * time.Minute
	injuryAnalysisTimeout = 15 * time.Minute
	injuryRedisMaxRetry   = 2 // Preserve the legacy limit of three paid attempts.
	geminiReuseMargin     = 5 * time.Minute
)

// InjuryProcessing tracks the current durable injury analysis attempt on the parent WOD row.
type InjuryProcessing struct {
	RunID            string     `json:"run_id,omitempty"`
	Status           string     `json:"status,omitempty"`
	QueueBackend     string     `json:"queue_backend,omitempty"`
	ExecutionBackend string     `json:"execution_backend,omitempty"`
	FilePath         string     `json:"file_path,omitempty"`
	SourceGeneration int64      `json:"source_generation,omitempty"`
	Injuries         []string   `json:"injuries,omitempty"`
	FocusTimestamps  string     `json:"focus_timestamps,omitempty"`
	SafeError        string     `json:"safe_error,omitempty"`
	NextCheckAt      *time.Time `json:"next_check_at,omitempty"`
}

func injuryAnalysisQuery(conn *gorm.DB, profileID uint, sessionID string) *gorm.DB {
	return conn.Model(&db.AnalysisResult{}).
		Where("profile_id = ? AND session_id = ?", profileID, sessionID).
		Where("analysis_type = ? AND status = 'COMPLETED'", db.AnalysisTypeWOD)
}

func injuryAttempt(conn *gorm.DB, p InjuryAnalysisPayload, status string) *gorm.DB {
	return injuryAnalysisQuery(conn, p.ProfileID, p.SessionID).
		Where("injury_processing->>'run_id' = ? AND injury_processing->>'status' = ?", p.RunID, status)
}

func loadInjuryProcessing(tx *gorm.DB, profileID uint, sessionID string) (InjuryProcessing, db.AnalysisResult, error) {
	var analysis db.AnalysisResult
	var state InjuryProcessing
	err := injuryAnalysisQuery(tx, profileID, sessionID).
		Select("injury_processing", "output", "gemini_file_uri", "gemini_file_name", "gemini_mime_type", "gemini_file_expires_at", "archived_at", "automatic_processing_cancelled_at").
		Take(&analysis).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return state, analysis, ErrInjuryAnalysisNotReady
	}
	if err != nil {
		return state, analysis, err
	}
	if len(analysis.InjuryProcessing) > 0 {
		err = json.Unmarshal(analysis.InjuryProcessing, &state)
	}
	return state, analysis, err
}

func saveInjuryProcessing(query *gorm.DB, state InjuryProcessing) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return query.UpdateColumn("injury_processing", db.JSONDocument(raw)).Error
}

func normalizeInjuries(injuries []string) []string {
	out := make([]string, 0, len(injuries))
	for _, item := range injuries {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func freshInjuryGeminiFile(a db.AnalysisResult, now time.Time) (uri, name, mime string) {
	if a.GeminiFileURI == "" || a.GeminiFileExpiresAt == nil || !a.GeminiFileExpiresAt.After(now.Add(geminiReuseMargin)) {
		return "", "", ""
	}
	return a.GeminiFileURI, a.GeminiFileName, a.GeminiMIMEType
}

// The caller holds the WOD row lock. Isolate the optional outbox write in a
// savepoint and publish only a newly reserved run after the parent commits.
func (w *Worker) prepareInjuryOutbox(tx *gorm.DB, p VideoAnalysisPayload, result *db.AnalysisResult, previous db.JSONDocument) string {
	if result.AnalysisType != db.AnalysisTypeWOD || result.Status != "COMPLETED" || !strings.HasPrefix(p.FilePath, "gs://") {
		return ""
	}
	var existing InjuryProcessing
	if len(previous) > 0 {
		if err := json.Unmarshal(previous, &existing); err != nil {
			w.logger.Warn("Unreadable injury analysis state", zap.String("session_id", p.SessionID), zap.Error(err))
			return ""
		}
	}
	injuries := normalizeInjuries(p.Injuries)
	sameSource := existing.FilePath == p.FilePath && existing.SourceGeneration == p.SourceGeneration
	if len(injuries) == 0 && (existing.RunID == "" || sameSource) {
		return ""
	}
	if sameSource && (existing.Status == "pending" || existing.Status == "running") {
		return ""
	}
	// Redelivery of the same WOD must not restart a paid attempt.
	focus := parseInjuryTimestamps(result.Output)
	if sameSource && existing.RunID != "" && slices.Equal(existing.Injuries, injuries) && existing.FocusTimestamps == focus {
		return ""
	}
	var runID string
	err := tx.Transaction(func(savepoint *gorm.DB) error {
		query := injuryAnalysisQuery(savepoint, p.ProfileID, p.SessionID).
			Where("archived_at IS NULL AND automatic_processing_cancelled_at IS NULL")
		if len(injuries) == 0 {
			// A replacement without injury inputs must retire the old delivery
			// before it can use the new parent's Gemini file.
			return saveInjuryProcessing(query, InjuryProcessing{})
		}
		backend := "redis"
		if router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient); router.RoutesToCloudTasks(TypeInjuryAnalysis) {
			backend = "cloud_tasks"
		}
		checkAt := time.Now().UTC().Add(injuryCheckDelay).Truncate(time.Microsecond)
		runID = "injury-" + uuid.NewString()
		state := InjuryProcessing{
			RunID:            runID,
			Status:           "pending",
			QueueBackend:     backend,
			FilePath:         p.FilePath,
			SourceGeneration: p.SourceGeneration,
			Injuries:         injuries,
			FocusTimestamps:  focus,
			NextCheckAt:      &checkAt,
		}
		return saveInjuryProcessing(query, state)
	})
	if err != nil {
		if w.logger != nil {
			w.logger.Warn("injury analysis outbox skipped", zap.String("session_id", p.SessionID), zap.Error(err))
		}
		return ""
	}
	return runID
}

// PublishInjuryOutbox enqueues a pending injury analysis recorded by prepareInjuryOutbox.
// Call after the caller's transaction commits so queue RPCs stay outside DB locks.
func (w *Worker) PublishInjuryOutbox(ctx context.Context, profileID uint, sessionID, runID string) {
	if w == nil || w.DB == nil || w.QueueClient == nil || profileID == 0 || sessionID == "" || runID == "" {
		return
	}
	state, analysis, err := loadInjuryProcessing(w.DB.WithContext(ctx), profileID, sessionID)
	if err != nil {
		if !errors.Is(err, ErrInjuryAnalysisNotReady) && w.logger != nil {
			w.logger.Warn("Failed to load injury analysis outbox", zap.String("session_id", sessionID), zap.Error(err))
		}
		return
	}
	if analysis.ArchivedAt != nil || analysis.AutomaticProcessingCancelledAt != nil ||
		state.Status != "pending" || state.RunID != runID || state.FilePath == "" || len(state.Injuries) == 0 {
		return
	}
	uri, name, mime := freshInjuryGeminiFile(analysis, time.Now().UTC())
	payload := InjuryAnalysisPayload{
		RunID:           state.RunID,
		SessionID:       sessionID,
		ProfileID:       profileID,
		FilePath:        state.FilePath,
		Injuries:        state.Injuries,
		FocusTimestamps: state.FocusTimestamps,
		GeminiFileURI:   uri,
		GeminiFileName:  name,
		GeminiMIMEType:  mime,
	}
	if err := dispatchInjuryAnalysis(ctx, w.DB, w.QueueClient, state, payload); err != nil && w.logger != nil {
		w.logger.Warn("Failed to enqueue injury analysis task",
			zap.String("session_id", sessionID),
			zap.String("run_id", state.RunID),
			zap.Error(err))
	}
}

// ResumeInjuryAnalysis reserves a new injury analysis attempt for a failed/completed row
// that already carries injury inputs, or returns the active run ID idempotently.
func ResumeInjuryAnalysis(ctx context.Context, database *gorm.DB, queue QueueClient, profileID uint, sessionID, expectedRunID string) (string, error) {
	if profileID == 0 || sessionID == "" {
		return "", errors.New("invalid injury resume request")
	}
	var state InjuryProcessing
	var payload InjuryAnalysisPayload
	created := false
	err := db.WithSessionAutomaticWork(ctx, database, profileID, sessionID, func(tx *gorm.DB) error {
		existing, analysis, err := loadInjuryProcessing(tx, profileID, sessionID)
		if err != nil {
			return err
		}
		if existing.Status == "pending" || existing.Status == "running" {
			state = existing
			return nil
		}
		// A failed attempt shown in another tab may already have been retried.
		// Compare under the same lock that reserves the new paid attempt.
		if expectedRunID != "" && (existing.RunID != expectedRunID || existing.Status != "failed") {
			return ErrInjuryAnalysisStale
		}
		injuries := normalizeInjuries(existing.Injuries)
		if existing.FilePath == "" || !strings.HasPrefix(existing.FilePath, "gs://") || len(injuries) == 0 {
			return ErrInjuryNotApplicable
		}
		backend := "redis"
		if router, _ := recordingBaseQueue(queue).(*RoutingQueueClient); router.RoutesToCloudTasks(TypeInjuryAnalysis) {
			backend = "cloud_tasks"
		}
		focus := existing.FocusTimestamps
		if focus == "" {
			focus = parseInjuryTimestamps(analysis.Output)
		}
		now := time.Now().UTC()
		checkAt := now.Add(injuryCheckDelay).Truncate(time.Microsecond)
		state = InjuryProcessing{
			RunID:            "injury-" + uuid.NewString(),
			Status:           "pending",
			QueueBackend:     backend,
			FilePath:         existing.FilePath,
			SourceGeneration: existing.SourceGeneration,
			Injuries:         injuries,
			FocusTimestamps:  focus,
			NextCheckAt:      &checkAt,
		}
		uri, name, mime := freshInjuryGeminiFile(analysis, now)
		payload = InjuryAnalysisPayload{
			RunID:           state.RunID,
			SessionID:       sessionID,
			ProfileID:       profileID,
			FilePath:        state.FilePath,
			Injuries:        state.Injuries,
			FocusTimestamps: state.FocusTimestamps,
			GeminiFileURI:   uri,
			GeminiFileName:  name,
			GeminiMIMEType:  mime,
		}
		created = true
		return saveInjuryProcessing(injuryAnalysisQuery(tx, profileID, sessionID), state)
	})
	if err != nil || !created {
		return state.RunID, err
	}
	return state.RunID, dispatchInjuryAnalysis(ctx, database, queue, state, payload)
}

func dispatchInjuryAnalysis(ctx context.Context, database *gorm.DB, queue QueueClient, state InjuryProcessing, p InjuryAnalysisPayload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	task := asynq.NewTask(TypeInjuryAnalysis, data)
	opts := []asynq.Option{asynq.TaskID(state.RunID), asynq.Timeout(injuryAnalysisTimeout)}
	base := recordingBaseQueue(queue)
	if state.QueueBackend == "cloud_tasks" {
		router, _ := base.(*RoutingQueueClient)
		if router == nil || !router.HasCloudTasksQueue(TypeInjuryAnalysis) {
			err = ErrCloudTasksConfigIncomplete
		} else {
			_, err = router.enqueueCloudTaskContext(ctx, task, opts...)
		}
	} else {
		opts = append(opts, asynq.MaxRetry(injuryRedisMaxRetry))
		_, err = base.Enqueue(task, opts...)
	}
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || IsUncertainEnqueueError(err) {
		return nil
	}
	saveErr := updateInjuryFailure(ctx, database, p, "pending", "failed", "ENQUEUE_FAILED")
	return errors.Join(err, saveErr)
}

func updateInjuryFailure(ctx context.Context, conn *gorm.DB, p InjuryAnalysisPayload, from, to, code string) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	changes := map[string]any{"status": to, "safe_error": code}
	if to == "pending" {
		changes["next_check_at"] = time.Now().UTC().Add(injuryCheckDelay).Truncate(time.Microsecond)
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	return injuryAttempt(conn.WithContext(saveCtx), p, from).
		UpdateColumn("injury_processing", gorm.Expr("(injury_processing - 'next_check_at') || ?::jsonb", string(raw))).Error
}

func (w *Worker) handleCloudInjuryAnalysisTask(ctx context.Context, task *asynq.Task) error {
	return w.executeInjuryAnalysis(ctx, task, "cloud_tasks")
}

func (w *Worker) executeInjuryAnalysis(ctx context.Context, task *asynq.Task, backend string) error {
	var p InjuryAnalysisPayload
	if task == nil || json.Unmarshal(task.Payload(), &p) != nil {
		return asynq.SkipRetry
	}
	if p.RunID == "" {
		if backend != "redis" {
			return asynq.SkipRetry
		}
		workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
		if err != nil {
			return sessionWorkResult(workCtx, err)
		}
		defer done()
		return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleInjuryAnalysisTask(workCtx, task))
	}
	if p.ProfileID == 0 || p.SessionID == "" {
		return asynq.SkipRetry
	}

	claimed := false
	var claimedState InjuryProcessing
	claim := func(tx *gorm.DB) error {
		state, analysis, err := loadInjuryProcessing(tx, p.ProfileID, p.SessionID)
		if errors.Is(err, ErrInjuryAnalysisNotReady) {
			return nil
		}
		if err != nil {
			return err
		}
		if state.RunID != p.RunID || state.Status != "pending" || state.QueueBackend != backend {
			return nil
		}
		// An older producer may have queued this run with Asynq's default budget.
		if backend == "redis" && getRetryCount(ctx) > injuryRedisMaxRetry {
			state.Status, state.SafeError = "failed", "INJURY_ANALYSIS_FAILED"
			state.NextCheckAt = nil
			return saveInjuryProcessing(injuryAnalysisQuery(tx, p.ProfileID, p.SessionID), state)
		}
		now := time.Now().UTC()
		expires := now.Add(injuryAnalysisTimeout + time.Minute).Truncate(time.Microsecond)
		state.Status = "running"
		state.ExecutionBackend = backend
		state.SafeError = ""
		state.NextCheckAt = &expires
		p.GeminiFileURI, p.GeminiFileName, p.GeminiMIMEType = freshInjuryGeminiFile(analysis, now)
		if state.FilePath != "" {
			p.FilePath = state.FilePath
		}
		if len(state.Injuries) > 0 {
			p.Injuries = state.Injuries
		}
		if state.FocusTimestamps != "" {
			p.FocusTimestamps = state.FocusTimestamps
		}
		claimedState = state
		claimed = true
		return saveInjuryProcessing(injuryAnalysisQuery(tx, p.ProfileID, p.SessionID), state)
	}
	err := w.withTaskClaim(ctx, backend == "cloud_tasks", func(owner *Worker) error {
		return db.WithSessionAutomaticWork(ctx, owner.DB, p.ProfileID, p.SessionID, claim)
	})
	if err != nil || !claimed {
		return sessionWorkResult(ctx, err)
	}
	if !strings.HasPrefix(p.FilePath, "gs://") {
		if saveErr := updateInjuryFailure(ctx, w.DB, p, "running", "failed", "INVALID_FILE_PATH"); saveErr != nil {
			return fmt.Errorf("save injury failure: %w", saveErr)
		}
		if backend == "cloud_tasks" {
			return nil
		}
		return asynq.SkipRetry
	}

	current := func(probe context.Context) (bool, error) {
		conn, ok := probe.Value(sessionPublicationTransactionKey{}).(*gorm.DB)
		if !ok {
			conn = w.DB.WithContext(probe)
		}
		var count int64
		err := injuryAttempt(conn, p, "running").Count(&count).Error
		return count == 1, err
	}
	runCtx, cancel := context.WithTimeout(ctx, injuryAnalysisTimeout)
	defer cancel()
	workCtx, done, err := w.withSessionWorkContext(runCtx, p.SessionID, p.ProfileID, false, current)
	defer done()
	if err == nil {
		err = w.scopedSessionWorker(workCtx).runTrackedInjuryAnalysis(workCtx, p, claimedState)
	}
	if err == nil {
		return nil
	}

	status, code := "failed", "INJURY_ANALYSIS_FAILED"
	switch {
	case errors.Is(err, db.ErrSessionWorkCancelled) || errors.Is(context.Cause(workCtx), db.ErrSessionWorkCancelled):
		code = "SESSION_ARCHIVED"
	case backend == "redis" && getRetryCount(ctx) < min(getMaxRetry(ctx, injuryRedisMaxRetry), injuryRedisMaxRetry):
		status = "pending"
	}
	if saveErr := updateInjuryFailure(ctx, w.DB, p, "running", status, code); saveErr != nil {
		return fmt.Errorf("save injury failure: %w", saveErr)
	}
	if status == "failed" {
		w.logger.Error("Injury analysis failed",
			zap.String("run_id", p.RunID),
			zap.String("session_id", p.SessionID),
			zap.String("backend", backend),
			zap.Error(err))
		if backend == "cloud_tasks" {
			// A recorded failure must never auto-retry a paid Gemini call; require manual resume.
			return nil
		}
	}
	return sessionWorkResult(workCtx, err)
}

func (w *Worker) runTrackedInjuryAnalysis(ctx context.Context, p InjuryAnalysisPayload, state InjuryProcessing) error {
	if p.GeminiFileURI == "" {
		localFilePath, err := createTempFile("injury", ".mp4")
		if err != nil {
			return err
		}
		defer func() {
			if remErr := os.Remove(localFilePath); remErr != nil {
				w.logger.Error("Failed to remove temp file", zap.Error(remErr))
			}
		}()

		w.logger.Info("Downloading file from GCS for injury analysis", zap.String("uri", p.FilePath), zap.String("dest", localFilePath))
		if err := w.StorageClient.DownloadFileWithGeneration(ctx, p.FilePath, state.SourceGeneration, localFilePath); err != nil {
			return fmt.Errorf("failed to download file from GCS: %w", err)
		}

		upload, upErr := w.GeminiClient.UploadVideo(ctx, localFilePath)
		if upload != nil && upload.FileName != "" {
			defer func(fileName string) {
				if delErr := w.GeminiClient.DeleteFile(context.WithoutCancel(ctx), fileName); delErr != nil {
					w.logger.Error("Failed to delete file from Gemini", zap.Error(delErr))
				}
			}(upload.FileName)
		}
		if upErr != nil {
			return fmt.Errorf("failed to upload video for injury analysis: %w", upErr)
		}
		p.GeminiFileURI = upload.FileURI
		p.GeminiFileName = upload.FileName
		p.GeminiMIMEType = upload.MIMEType
	}

	mainOutput := w.generateInjuryOutput(ctx, p)
	if mainOutput == "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("injury analysis failed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	completed := state
	completed.Status = "completed"
	completed.SafeError = ""
	completed.NextCheckAt = nil
	raw, err := json.Marshal(completed)
	if err != nil {
		return err
	}

	return w.withSessionPublication(ctx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		var existing db.AnalysisResult
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "injury_output").
			Where("profile_id = ? AND session_id = ? AND analysis_type = ? AND status = 'COMPLETED'", p.ProfileID, p.SessionID, db.AnalysisTypeWOD).
			First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return db.ErrSessionWorkCancelled
			}
			return err
		}
		newInjuryOutput := mainOutput
		if existing.InjuryOutput != "" {
			if !strings.Contains(existing.InjuryOutput, mainOutput) {
				newInjuryOutput = existing.InjuryOutput + "\n\n---\n\n" + mainOutput
			} else {
				newInjuryOutput = existing.InjuryOutput
			}
		}
		res := injuryAttempt(tx, p, "running").UpdateColumns(map[string]any{
			"injury_output":     newInjuryOutput,
			"injury_processing": db.JSONDocument(raw),
		})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return db.ErrSessionWorkCancelled
		}
		return nil
	})
}
