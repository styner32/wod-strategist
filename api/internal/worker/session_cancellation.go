package worker

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/workfence"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Archive is terminal for original recording jobs. A restore does not clear the
// durable fence; separately identified manual runs can still be requested.

type sessionWorkContextKey struct{}
type sessionPublicationTransactionKey struct{}
type sessionWorkGuard struct {
	database     *gorm.DB
	sessionID    string
	profileID    uint
	automatic    bool
	stillCurrent func(context.Context) (bool, error)
}

func (g *sessionWorkGuard) allowed(ctx context.Context) error {
	if g.automatic {
		// A conditional GCS publication already owns the Job's only connection.
		database := g.database
		if tx, ok := ctx.Value(sessionPublicationTransactionKey{}).(*gorm.DB); ok {
			database = tx
		}
		if err := db.SessionAutomaticWorkAllowed(ctx, database, g.profileID, g.sessionID); err != nil {
			return err
		}
	} else if g.database != nil {
		var row db.AnalysisResult
		err := g.database.WithContext(ctx).Select("id, profile_id, archived_at").Where("session_id = ?", g.sessionID).First(&row).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && (row.ArchivedAt != nil || (g.profileID != 0 && row.ProfileID != g.profileID)) {
			return db.ErrSessionWorkCancelled
		}
	}
	if g.stillCurrent != nil {
		ok, err := g.stillCurrent(ctx)
		if err != nil {
			return err
		}
		if !ok {
			return db.ErrSessionWorkCancelled
		}
	}
	return nil
}

// The guard is also retained by WithoutCancel contexts: cancellation may allow
// accounting/cleanup, but cannot authorize a late result or a new paid request.
func checkSessionWork(ctx context.Context) error {
	return workfence.Check(ctx)
}

func (w *Worker) withSessionWorkContext(ctx context.Context, sessionID string, profileID uint, allowCancelledOriginal bool, current func(context.Context) (bool, error)) (context.Context, context.CancelFunc, error) {
	guard := &sessionWorkGuard{w.DB, sessionID, profileID, !allowCancelledOriginal, current}
	if guard.automatic && w.DB != nil {
		// Wait for the ingress transaction before reading source data.
		if err := db.WithSessionAutomaticWork(ctx, w.DB, profileID, sessionID, func(*gorm.DB) error { return nil }); err != nil {
			return ctx, func() {}, err
		}
		if guard.stillCurrent != nil {
			ok, err := guard.stillCurrent(ctx)
			if err != nil {
				return ctx, func() {}, err
			}
			if !ok {
				return ctx, func() {}, db.ErrSessionWorkCancelled
			}
		}
	} else if err := guard.allowed(ctx); err != nil {
		return ctx, func() {}, err
	}
	workCtx, done := w.bindSessionWorkContext(ctx, guard)
	return workCtx, done, nil
}

// A handler that checks the session under its own claim lock can bind the
// guard directly. Later checks must use the pool after the claim returns.
func (w *Worker) bindSessionWorkContext(ctx context.Context, guard *sessionWorkGuard) (context.Context, context.CancelFunc) {
	workCtx, cancel := context.WithCancelCause(
		workfence.WithGuard(
			context.WithValue(withWorkerMediaRuntime(ctx, w), sessionWorkContextKey{}, guard),
			guard.allowed,
		),
	)
	return workCtx, func() { cancel(context.Canceled) }
}

func sessionWorkResult(ctx context.Context, err error) error {
	if errors.Is(err, db.ErrSessionWorkCancelled) || errors.Is(context.Cause(ctx), db.ErrSessionWorkCancelled) {
		return nil
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

func (w *Worker) scopedSessionWorker(ctx context.Context) *Worker {
	scoped := *w
	if w.DB != nil {
		scoped.DB = w.DB.WithContext(ctx)
	}
	return &scoped
}

func (w *Worker) handleCloudActivityReviewTask(ctx context.Context, t *Task) error {
	// Delivery retries never grant another execution attempt.
	return w.handleActivityReviewTask(WithMaxRetry(ctx, 0), t)
}

func (w *Worker) handleActivityReviewTask(ctx context.Context, t *Task) error {
	var p activityReviewPayload
	if t == nil || json.Unmarshal(t.Payload, &p) != nil {
		return ErrSkipRetry
	}

	// The window claim checks the session fence on the bounded connection.
	workCtx, done := w.bindSessionWorkContext(ctx, &sessionWorkGuard{
		database: w.DB, sessionID: p.SessionID, profileID: p.ProfileID, automatic: true,
	})
	defer done()
	runErr := w.scopedSessionWorker(workCtx).handleActivityReviewTaskWindowRetry(workCtx, p)
	if errors.Is(runErr, db.ErrSessionWorkCancelled) || errors.Is(context.Cause(workCtx), db.ErrSessionWorkCancelled) {
		if cancelErr := w.cancelActivityReviewBatchJobs(ctx, p); cancelErr != nil {
			return cancelErr
		}
	}
	return sessionWorkResult(workCtx, runErr)
}

func (w *Worker) HandleGenerateHighlightTask(ctx context.Context, t *Task) error {
	var p HighlightPayload
	if t == nil || json.Unmarshal(t.Payload, &p) != nil {
		return ErrSkipRetry
	}

	// Legacy highlight jobs can carry a stale profile. The existing handler
	// resolves the owner from the completed analysis; fence that same owner.
	profileID := p.ProfileID
	if w.DB != nil {
		var parent db.AnalysisResult
		err := w.DB.WithContext(ctx).Select("profile_id").Where("session_id = ? AND analysis_type = ? AND status = ?", p.SessionID, db.AnalysisTypeWOD, "COMPLETED").Order("created_at DESC").First(&parent).Error
		if err == nil {
			profileID = parent.ProfileID
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, profileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleGenerateHighlightTask(workCtx, t))
}

func (w *Worker) HandleVerifyHighlightsTask(ctx context.Context, t *Task) error {
	var p VerifyHighlightsPayload
	if t == nil || json.Unmarshal(t.Payload, &p) != nil {
		return ErrSkipRetry
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, uint(0), false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleVerifyHighlightsTask(workCtx, t))
}

func (w *Worker) HandleSessionDebugReanalysisTask(ctx context.Context, t *Task) error {
	var payload struct {
		RunID uint `json:"run_id"`
	}
	if t == nil || json.Unmarshal(t.Payload, &payload) != nil || payload.RunID == 0 {
		return ErrSkipRetry
	}
	if w.DB == nil {
		return w.handleSessionDebugReanalysisTask(ctx, t)
	}
	var run db.SessionReanalysisRun
	if err := w.DB.WithContext(ctx).First(&run, payload.RunID).Error; err != nil {
		return err
	}
	if run.Status == "CANCELLED" {
		return nil
	}
	current := func(probe context.Context) (bool, error) {
		var status string
		err := w.DB.WithContext(probe).Model(&db.SessionReanalysisRun{}).Select("status").Where("id = ?", payload.RunID).Scan(&status).Error
		return status != "" && status != "CANCELLED", err
	}
	workCtx, done, err := w.withSessionWorkContext(ctx, run.SessionID, run.ProfileID, true, current)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleSessionDebugReanalysisTask(workCtx, t))
}

func (w *Worker) HandleRecognitionReviewTask(ctx context.Context, t *Task) error {
	var payload struct {
		RunID uint `json:"run_id"`
	}
	if t == nil || json.Unmarshal(t.Payload, &payload) != nil || payload.RunID == 0 {
		return ErrSkipRetry
	}
	if w.DB == nil {
		return w.handleRecognitionReviewTask(ctx, t)
	}
	var run db.RecognitionReviewRun
	if err := w.DB.WithContext(ctx).First(&run, payload.RunID).Error; err != nil {
		return err
	}
	if run.Status == "CANCELLED" {
		return nil
	}
	current := func(probe context.Context) (bool, error) {
		var status string
		err := w.DB.WithContext(probe).Model(&db.RecognitionReviewRun{}).Select("status").Where("id = ?", payload.RunID).Scan(&status).Error
		return status != "" && status != "CANCELLED", err
	}
	workCtx, done, err := w.withSessionWorkContext(ctx, run.SessionID, run.ProfileID, true, current)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleRecognitionReviewTask(workCtx, t))
}

// Publish under the same parent lock as archive. Manual runs deliberately ignore
// the permanent original-job fence, but still require their own current run.
func (w *Worker) withSessionPublication(ctx context.Context, profileID uint, sessionID string, fn func(*gorm.DB) error) error {
	guard, manual := ctx.Value(sessionWorkContextKey{}).(*sessionWorkGuard)
	if !manual || guard.automatic {
		return db.WithSessionAutomaticWork(ctx, w.DB, profileID, sessionID, func(tx *gorm.DB) error {
			// A leased automatic stage can be superseded independently of archive.
			// Recheck its token while the session fence prevents another claimant
			// from replacing it between this check and the publication.
			if guard != nil && guard.stillCurrent != nil {
				current, err := guard.stillCurrent(context.WithValue(ctx, sessionPublicationTransactionKey{}, tx))
				if err != nil {
					return err
				}
				if !current {
					return db.ErrSessionWorkCancelled
				}
			}
			return fn(tx)
		})
	}
	return w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var parent db.AnalysisResult
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("session_id = ?", sessionID).First(&parent).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && (parent.ArchivedAt != nil || (profileID != 0 && parent.ProfileID != profileID)) {
			return db.ErrSessionWorkCancelled
		}
		if err = guard.allowed(ctx); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (w *Worker) handleCloudEnrichmentTask(ctx context.Context, t *Task) error {
	var p enrichmentTask
	if t == nil || json.Unmarshal(t.Payload, &p) != nil || p.RunID == "" || p.SessionID == "" {
		return ErrSkipRetry
	}
	if (t.Type == TypeAnalysisSummary) != (p.Phase == "summary") {
		return ErrSkipRetry
	}
	switch p.Phase {
	case "prepare", "summary":
		if p.Index != 0 {
			return ErrSkipRetry
		}
	case "highlight", "cleanup":
		if p.Index < 0 {
			return ErrSkipRetry
		}
	default:
		return ErrSkipRetry
	}
	return w.handleAnalysisEnrichmentTask(ctx, p)
}
