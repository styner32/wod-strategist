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
)

var (
	ErrHardSubConflict         = errors.New("hardsub generation already active with different TTS settings")
	ErrHardSubAnalysisNotReady = errors.New("hardsub generation requires a completed WOD analysis")
)

const (
	hardSubCheckDelay = 2 * time.Minute
	hardSubTimeout    = 20 * time.Minute
)

// HardSubProcessing is the current delivery for an analysis. The session and
// profile belong to the parent row. Only the claiming worker sets ExecutionBackend.
type HardSubProcessing struct {
	RunID            string     `json:"run_id"`
	EnableTTS        bool       `json:"enable_tts"`
	Status           string     `json:"status"`
	QueueBackend     string     `json:"queue_backend"`
	ExecutionBackend string     `json:"execution_backend,omitempty"`
	SafeError        string     `json:"safe_error,omitempty"`
	NextCheckAt      *time.Time `json:"next_check_at,omitempty"`
}

func hardSubAnalysis(conn *gorm.DB, p HardSubPayload) *gorm.DB {
	return conn.Model(&db.AnalysisResult{}).
		Where("profile_id = ? AND session_id = ?", p.ProfileID, p.SessionID).
		Where("analysis_type = ? AND status = 'COMPLETED'", db.AnalysisTypeWOD)
}

func hardSubAttempt(conn *gorm.DB, p HardSubPayload, status string) *gorm.DB {
	return hardSubAnalysis(conn, p).
		Where("hardsub_processing->>'run_id' = ? AND hardsub_processing->>'status' = ?", p.RunID, status)
}

// Callers already hold the session's analysis lock through WithSessionAutomaticWork.
func loadHardSubProcessing(tx *gorm.DB, p HardSubPayload) (HardSubProcessing, error) {
	var analysis db.AnalysisResult
	var state HardSubProcessing
	err := hardSubAnalysis(tx, p).Select("hardsub_processing").Take(&analysis).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return state, ErrHardSubAnalysisNotReady
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(analysis.HardSubProcessing, &state)
	return state, err
}

// State-only changes must not advance the parent analysis completion timestamp.
func saveHardSubProcessing(query *gorm.DB, state HardSubProcessing) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return query.UpdateColumn("hardsub_processing", db.JSONDocument(raw)).Error
}

// ScheduleHardSub reserves manual requests under the same lock as automatic ones.
func ScheduleHardSub(ctx context.Context, database *gorm.DB, queue QueueClient, task *asynq.Task) (string, error) {
	var p HardSubPayload
	if task == nil || json.Unmarshal(task.Payload(), &p) != nil || p.SessionID == "" || p.ProfileID == 0 {
		return "", errors.New("invalid hardsub request")
	}
	var created bool
	err := db.WithSessionAutomaticWork(ctx, database, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		var err error
		created, err = reserveHardSub(tx, queue, &p)
		return err
	})
	if err != nil || !created {
		return p.RunID, err
	}
	return p.RunID, dispatchHardSub(ctx, database, queue, p)
}

// Save the reservation with the main analysis. A crash before dispatch leaves a
// named pending run for recovery, while a failed savepoint preserves the analysis.
func (w *Worker) prepareAutomaticHardSub(tx *gorm.DB, p VideoAnalysisPayload) *HardSubPayload {
	if w.QueueClient == nil || p.ProfileID == 0 {
		return nil
	}
	request := HardSubPayload{ProfileID: p.ProfileID, SessionID: p.SessionID, EnableTTS: p.EnableTTS}
	var created bool
	err := tx.Transaction(func(savepoint *gorm.DB) error {
		var err error
		created, err = reserveHardSub(savepoint, w.QueueClient, &request)
		return err
	})
	if err != nil {
		w.logger.Warn("Failed to reserve hardsub generation", zap.String("session_id", p.SessionID), zap.Error(err))
		return nil
	}
	if !created {
		return nil
	}
	return &request
}

func reserveHardSub(tx *gorm.DB, queue QueueClient, p *HardSubPayload) (bool, error) {
	existing, err := loadHardSubProcessing(tx, *p)
	if err != nil {
		return false, err
	}
	if existing.Status == "pending" || existing.Status == "running" {
		if existing.EnableTTS != p.EnableTTS {
			return false, ErrHardSubConflict
		}
		p.RunID = existing.RunID
		return false, nil
	}
	router, _ := recordingBaseQueue(queue).(*RoutingQueueClient)
	backend := "redis"
	if router.RoutesToCloudTasks(TypeGenerateHardSub) {
		backend = "cloud_tasks"
	}
	p.RunID = "hardsub-" + uuid.NewString()
	checkAt := time.Now().UTC().Add(hardSubCheckDelay)
	state := HardSubProcessing{
		RunID: p.RunID, EnableTTS: p.EnableTTS, QueueBackend: backend,
		Status: "pending", NextCheckAt: &checkAt,
	}
	err = saveHardSubProcessing(hardSubAnalysis(tx, *p), state)
	return err == nil, err
}

// Dispatch only after commit, without holding profile locks during queue I/O.
func dispatchHardSub(ctx context.Context, database *gorm.DB, queue QueueClient, p HardSubPayload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = recordingBaseQueue(queue).Enqueue(asynq.NewTask(TypeGenerateHardSub, data),
		asynq.TaskID(p.RunID), asynq.Timeout(hardSubTimeout))
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || IsUncertainEnqueueError(err) {
		// A lost response is reconciled against the named task after the grace period.
		return nil
	}
	saveErr := updateHardSubFailure(ctx, database, p, "pending", "failed", "ENQUEUE_FAILED")
	return errors.Join(err, saveErr)
}

func updateHardSubFailure(ctx context.Context, conn *gorm.DB, p HardSubPayload, from, to, code string) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	changes := map[string]any{"status": to, "safe_error": code}
	if to == "pending" {
		changes["next_check_at"] = time.Now().UTC().Add(hardSubCheckDelay)
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	return hardSubAttempt(conn.WithContext(saveCtx), p, from).
		UpdateColumn("hardsub_processing", gorm.Expr("(hardsub_processing - 'next_check_at') || ?::jsonb", string(raw))).Error
}

func (w *Worker) handleCloudHardSubTask(ctx context.Context, task *asynq.Task) error {
	return w.executeHardSub(ctx, task, "cloud_tasks")
}

func (w *Worker) executeHardSub(ctx context.Context, task *asynq.Task, backend string) error {
	var p HardSubPayload
	if task == nil || json.Unmarshal(task.Payload(), &p) != nil || p.ProfileID == 0 || p.SessionID == "" {
		return asynq.SkipRetry
	}
	legacy := p.RunID == ""
	if legacy {
		if backend != "redis" {
			return asynq.SkipRetry
		}
		p.RunID, _ = asynq.GetTaskID(ctx)
		if p.RunID == "" {
			p.RunID = uuid.NewString()
		}
	}
	claimed := false
	claim := func(tx *gorm.DB) error {
		state, err := loadHardSubProcessing(tx, p)
		if errors.Is(err, ErrHardSubAnalysisNotReady) {
			return nil
		}
		if err != nil {
			return err
		}
		// Redis deliveries from before rollout can claim only an untracked analysis.
		if legacy && state.RunID == "" {
			state = HardSubProcessing{RunID: p.RunID, EnableTTS: p.EnableTTS, Status: "pending", QueueBackend: backend}
		}
		if state.RunID != p.RunID || state.Status != "pending" || state.QueueBackend != backend || state.EnableTTS != p.EnableTTS {
			return nil
		}
		expires := time.Now().UTC().Add(hardSubTimeout + time.Minute)
		state.Status = "running"
		state.ExecutionBackend = backend
		state.SafeError = ""
		state.NextCheckAt = &expires
		claimed = true
		return saveHardSubProcessing(hardSubAnalysis(tx, p), state)
	}
	err := w.withTaskClaim(ctx, backend == "cloud_tasks", func(owner *Worker) error {
		return db.WithSessionAutomaticWork(ctx, owner.DB, p.ProfileID, p.SessionID, claim)
	})
	if err != nil || !claimed {
		return sessionWorkResult(ctx, err)
	}
	current := func(probe context.Context) (bool, error) {
		conn, ok := probe.Value(sessionPublicationTransactionKey{}).(*gorm.DB)
		if !ok {
			conn = w.DB.WithContext(probe)
		}
		var count int64
		err := hardSubAttempt(conn, p, "running").Count(&count).Error
		return count == 1, err
	}
	ctx, cancel := context.WithTimeout(ctx, hardSubTimeout)
	defer cancel()
	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, current)
	defer done()
	if err == nil {
		err = w.scopedSessionWorker(workCtx).handleGenerateHardSubTask(workCtx, p)
	}
	if err == nil {
		return nil
	}
	status, code := "failed", "GENERATION_FAILED"
	switch {
	case errors.Is(err, asynq.SkipRetry):
		status, code = "skipped", "NO_SUBTITLES"
	case errors.Is(err, db.ErrSessionWorkCancelled):
		code = "SESSION_ARCHIVED"
	case backend == "redis" && getRetryCount(ctx) < getMaxRetry(ctx, 0):
		status = "pending"
	}
	if saveErr := updateHardSubFailure(ctx, w.DB, p, "running", status, code); saveErr != nil {
		return fmt.Errorf("save hardsub failure: %w", saveErr)
	}
	if status == "failed" {
		w.logger.Error("Hardsub generation failed", zap.String("run_id", p.RunID), zap.String("session_id", p.SessionID), zap.Error(err))
		if backend == "cloud_tasks" {
			// A recorded failure can only be retried with a new manual run ID.
			return nil
		}
	}
	return sessionWorkResult(workCtx, err)
}
