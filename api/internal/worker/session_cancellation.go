package worker

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hibiken/asynq"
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
		if err := db.SessionAutomaticWorkAllowed(ctx, g.database, g.profileID, g.sessionID); err != nil {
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
		// Redis can deliver an ingress task before its metadata transaction
		// commits. Wait on the same fence before any worker reads source data.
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
	workCtx, cancel := context.WithCancelCause(
		workfence.WithGuard(
			context.WithValue(withWorkerMediaRuntime(ctx, w), sessionWorkContextKey{}, guard),
			guard.allowed,
		),
	)
	return workCtx, func() { cancel(context.Canceled) }, nil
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
	if w.QueueClient != nil {
		scoped.QueueClient = &sessionWorkQueue{w.QueueClient, w.DB, ctx}
	}
	return &scoped
}

type sessionWorkQueue struct {
	QueueClient
	database *gorm.DB
	ctx      context.Context
}

func (q *sessionWorkQueue) Enqueue(task *asynq.Task, opts ...asynq.Option) (info *asynq.TaskInfo, err error) {
	guard, ok := q.ctx.Value(sessionWorkContextKey{}).(*sessionWorkGuard)
	if !ok {
		return q.QueueClient.Enqueue(task, opts...)
	}
	if err = checkSessionWork(q.ctx); err != nil {
		return nil, err
	}
	if guard.automatic {
		err = db.WithSessionAutomaticWork(q.ctx, q.database, guard.profileID, guard.sessionID, func(tx *gorm.DB) error {
			var enqueueErr error
			info, enqueueErr = q.QueueClient.Enqueue(task, opts...)
			return enqueueErr
		})
		return info, err
	}
	return q.QueueClient.Enqueue(task, opts...)
}

func (w *Worker) HandleVideoAnalysisTask(ctx context.Context, t *asynq.Task) error {
	var p VideoAnalysisPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
	}
	if p.MediaRunID > 0 {
		return w.handleRecordingVideoAnalysisTask(ctx, t, p)
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleVideoAnalysisTask(workCtx, t))
}

func (w *Worker) HandleChunkAnalysisWithSessionTask(ctx context.Context, t *asynq.Task) error {
	var p VideoAnalysisWithSessionPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleChunkAnalysisWithSessionTask(workCtx, t))
}

func (w *Worker) HandleActivityReviewTask(ctx context.Context, t *asynq.Task) error {
	var p activityReviewPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
	if err != nil {
		if errors.Is(err, db.ErrSessionWorkCancelled) {
			if cancelErr := w.cancelActivityReviewBatchJobs(ctx, p); cancelErr != nil {
				return cancelErr
			}
		}
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	runErr := w.scopedSessionWorker(workCtx).handleActivityReviewTask(workCtx, t)
	if errors.Is(runErr, db.ErrSessionWorkCancelled) || errors.Is(context.Cause(workCtx), db.ErrSessionWorkCancelled) {
		if cancelErr := w.cancelActivityReviewBatchJobs(ctx, p); cancelErr != nil {
			return cancelErr
		}
	}
	return sessionWorkResult(workCtx, runErr)
}

func (w *Worker) HandleInjuryAnalysisTask(ctx context.Context, t *asynq.Task) error {
	var p InjuryAnalysisPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleInjuryAnalysisTask(workCtx, t))
}

func (w *Worker) HandleGenerateHighlightTask(ctx context.Context, t *asynq.Task) error {
	var p HighlightPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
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

func (w *Worker) HandleVerifyHighlightsTask(ctx context.Context, t *asynq.Task) error {
	var p VerifyHighlightsPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, uint(0), false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleVerifyHighlightsTask(workCtx, t))
}

func (w *Worker) HandleGenerateHardSubTask(ctx context.Context, t *asynq.Task) error {
	var p HardSubPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleGenerateHardSubTask(workCtx, t))
}

func (w *Worker) HandleSensorTelemetryTask(ctx context.Context, t *asynq.Task) error {
	var p SensorTelemetryPayload
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil {
		return asynq.SkipRetry
	}
	var parent db.AnalysisResult
	if w.DB == nil {
		return w.handleSensorTelemetryTask(ctx, t)
	}
	if err := w.DB.WithContext(ctx).Select("session_id, profile_id").First(&parent, p.AnalysisResultID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, parent.SessionID, parent.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleSensorTelemetryTask(workCtx, t))
}

func (w *Worker) HandleChunkDebugReanalysisTask(ctx context.Context, t *asynq.Task) error {
	var payload struct {
		RunID uint `json:"run_id"`
	}

	if t == nil || json.Unmarshal(t.Payload(), &payload) != nil || payload.RunID == 0 {
		return asynq.SkipRetry
	}

	var run db.ChunkReanalysisRun
	if err := w.DB.WithContext(ctx).First(&run, payload.RunID).Error; err != nil {
		return err
	}

	if run.Status == "CANCELLED" {
		return nil
	}

	current := func(probe context.Context) (bool, error) {
		var status string
		err := w.DB.WithContext(probe).Model(&db.ChunkReanalysisRun{}).Select("status").Where("id = ?", payload.RunID).Scan(&status).Error
		return status != "" && status != "CANCELLED", err
	}

	workCtx, done, err := w.withSessionWorkContext(ctx, run.SessionID, run.ProfileID, true, current)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()

	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleChunkDebugReanalysisTask(workCtx, t))
}

func (w *Worker) HandleSessionDebugReanalysisTask(ctx context.Context, t *asynq.Task) error {
	var payload struct {
		RunID uint `json:"run_id"`
	}
	if t == nil || json.Unmarshal(t.Payload(), &payload) != nil || payload.RunID == 0 {
		return asynq.SkipRetry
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

func (w *Worker) HandleRecognitionReviewTask(ctx context.Context, t *asynq.Task) error {
	var payload struct {
		RunID uint `json:"run_id"`
	}
	if t == nil || json.Unmarshal(t.Payload(), &payload) != nil || payload.RunID == 0 {
		return asynq.SkipRetry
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

func (w *Worker) HandleAnalysisEnrichmentTask(ctx context.Context, t *asynq.Task) error {
	return w.handleEnrichmentDelivery(ctx, t, t != nil && t.Type() == TypeAnalysisSummary)
}

// Both transports use analysis:enrichment. Derive the delivery backend from
// the registered handler, never from a producer flag or the JSON payload.
func (w *Worker) handleCloudEnrichmentTask(ctx context.Context, t *asynq.Task) error {
	return w.handleEnrichmentDelivery(ctx, t, true)
}

func (w *Worker) handleEnrichmentDelivery(ctx context.Context, t *asynq.Task, cloud bool) error {
	var p enrichmentTask
	if t == nil || json.Unmarshal(t.Payload(), &p) != nil || p.RunID == "" || p.SessionID == "" {
		return asynq.SkipRetry
	}
	if cloud && (t.Type() == TypeAnalysisSummary) != (p.Phase == "summary") {
		return asynq.SkipRetry
	}
	switch p.Phase {
	case "prepare", "summary":
		if p.Index != 0 {
			return asynq.SkipRetry
		}
	case "highlight", "cleanup":
		if p.Index < 0 {
			return asynq.SkipRetry
		}
	default:
		return asynq.SkipRetry
	}
	if p.Phase == "cleanup" || w.DB == nil {
		return w.handleAnalysisEnrichmentTask(ctx, p, cloud)
	}
	var a db.AnalysisResult
	if err := w.DB.WithContext(ctx).Where("session_id = ?", p.SessionID).First(&a).Error; err != nil {
		return err
	}
	current := func(probe context.Context) (bool, error) {
		var row db.AnalysisResult
		if err := w.DB.WithContext(probe).Select("analysis_summary, agentic_highlight_analysis").Where("id = ?", a.ID).First(&row).Error; err != nil {
			return false, err
		}
		s, b := decodeEnrichment(row)
		if p.Phase == "summary" {
			return s.RunID == p.RunID && activeEnrichment(s.Status), nil
		}
		if b.RunID != p.RunID || !activeEnrichment(b.Status) {
			return false, nil
		}
		if p.Phase == "highlight" && (p.Index < 0 || p.Index >= len(b.Items) || (b.Items[p.Index].Status != "pending" && b.Items[p.Index].Status != "running")) {
			return false, nil
		}
		return true, nil
	}
	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, a.ProfileID, true, current)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleAnalysisEnrichmentTask(workCtx, p, cloud))
}
