package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A non-nil dispatch pins the run to Cloud Tasks, even between phases.
// One delivery can await a claim while an earlier highlight is running.
type agenticCloudDispatch struct {
	TaskID  string    `json:"task_id"`
	CheckAt time.Time `json:"check_at"`
	// Set at prepare time. Runs prepared by older workers finish serially
	// because those workers replace the whole run on completion.
	ItemScoped bool `json:"item_scoped,omitempty"`
}

type agenticDelivery struct {
	task   enrichmentTask
	lookup bool
}

func (p enrichmentTask) cloudTaskID() string {
	return fmt.Sprintf("enrichment-%s-%s-%d", p.RunID, p.Phase, p.Index)
}

func (p enrichmentTask) cleanupDelay() time.Duration {
	if p.Phase != "cleanup" {
		return 0
	}
	return time.Duration(p.Index) * time.Minute
}

// nextHighlight is evaluated under the analysis row lock. A queued task still
// counts as pending until claimed, so concurrent publishers pick the same ID.
func (b AgenticHighlights) nextHighlight() (index int, finished bool) {
	limit := 1
	if b.CloudDispatch != nil && b.CloudDispatch.ItemScoped {
		limit = 2
	}
	index = -1
	running := 0
	for i := range b.Items {
		switch b.Items[i].Status {
		case "running":
			running++
			if running >= limit {
				return -1, false
			}
		case "pending":
			if index < 0 {
				index = i
			}
		}
	}
	return index, index < 0 && running == 0
}

func (p enrichmentTask) matchesAgentic(b AgenticHighlights) bool {
	if p.RunID != b.RunID {
		return false
	}
	switch p.Phase {
	case "prepare":
		return b.Status == "pending"
	case "highlight":
		next, _ := b.nextHighlight()
		return b.Status == "running" && p.Index >= 0 && p.Index == next
	case "cleanup":
		return b.CleanupPending && !activeEnrichment(b.Status) && p.Index == b.CleanupAttempts && b.CleanupStartedAt == nil
	}
	return false
}

func (d agenticCloudDispatch) due(p enrichmentTask, now time.Time) bool {
	return d.TaskID != p.cloudTaskID() || !now.Before(d.CheckAt)
}

func (d *agenticCloudDispatch) clearReservation() {
	d.TaskID = ""
	d.CheckAt = time.Time{}
}

func (d *agenticCloudDispatch) reserve(p enrichmentTask, now time.Time) *agenticDelivery {
	if !d.due(p, now) {
		return nil
	}
	id := p.cloudTaskID()
	lookup := d.TaskID == id
	d.TaskID = id
	d.CheckAt = now.Add(2 * time.Minute)
	if !lookup {
		d.CheckAt = d.CheckAt.Add(p.cleanupDelay())
	}
	return &agenticDelivery{task: p, lookup: lookup}
}

// A summary RPC may have consumed the sweep deadline or let another publisher
// advance this run. Reserve only after that RPC and recheck the phase under lock.
func (w *Worker) dispatchCloudAgentic(ctx context.Context, p enrichmentTask) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var delivery *agenticDelivery
	err := w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var a db.AnalysisResult
		if err := tx.Select("id, archived_at, output, highlight_segments, agentic_highlight_analysis").
			Clauses(clause.Locking{Strength: "UPDATE"}).Where("session_id = ?", p.SessionID).First(&a).Error; err != nil {
			return err
		}
		_, b := decodeEnrichment(a)
		if b.CloudDispatch == nil || !p.matchesAgentic(b) {
			return nil
		}
		if p.Phase != "cleanup" && (a.ArchivedAt != nil || b.Fingerprint != agenticFingerprint(a)) {
			return nil
		}
		delivery = b.CloudDispatch.reserve(p, time.Now().UTC())
		if delivery == nil {
			return nil
		}
		return tx.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error
	})
	if err != nil || delivery == nil {
		return err
	}
	return w.publishCloudAgentic(ctx, *delivery)
}

func (w *Worker) publishCloudAgentic(ctx context.Context, delivery agenticDelivery) error {
	p := delivery.task
	id := p.cloudTaskID()
	failed, dispatchErr := w.cloudEnrichmentDispatchFailed(ctx, TypeAnalysisEnrichment, id, p, delivery.lookup)
	if !failed {
		return dispatchErr
	}

	// A late rejection or 404 must not overwrite a claim, cancellation,
	// subsequent phase or manual rerun that won the race with the RPC.
	saveCtx, cancel := recordingCleanupContext(ctx, 5*time.Second)
	defer cancel()
	err := w.DB.WithContext(saveCtx).Transaction(func(tx *gorm.DB) error {
		var a db.AnalysisResult
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("session_id = ?", p.SessionID).First(&a).Error; err != nil {
			return err
		}
		_, b := decodeEnrichment(a)
		if b.RunID != p.RunID || b.CloudDispatch == nil || b.CloudDispatch.TaskID != id {
			return nil
		}
		now := time.Now().UTC()
		const message = "추가 분석 작업을 시작할 수 없습니다. 다시 분석해 주세요."
		switch p.Phase {
		case "prepare":
			if b.Status != "pending" || a.ArchivedAt != nil {
				return nil
			}
			b.Status, b.Error, b.CompletedAt = "failed", message, &now
			for i := range b.Items {
				item := &b.Items[i]
				item.Status, item.Error, item.CompletedAt = "failed", message, &now
			}
		case "highlight":
			if b.Status != "running" || a.ArchivedAt != nil || p.Index >= len(b.Items) || b.Items[p.Index].Status != "pending" {
				return nil
			}
			item := &b.Items[p.Index]
			item.Status, item.Error, item.CompletedAt = "failed", message, &now
		case "cleanup":
			if !b.CleanupPending || b.CleanupAttempts != p.Index || b.CleanupStartedAt != nil {
				return nil
			}
			b.CleanupAttempts++
			b.finishCleanupAttempt(false)
		}
		b.CloudDispatch.clearReservation()
		b.UpdatedAt = now
		return tx.Model(&a).UpdateColumn("agentic_highlight_analysis", enrichmentJSON(b)).Error
	})
	if err != nil {
		w.logger.Error("could not mark enrichment dispatch failed", zap.String("task_id", id), zap.Error(err))
	}
	return errors.Join(dispatchErr, err)
}

func (b *AgenticHighlights) cleanupReady(now time.Time) bool {
	if !b.CleanupPending || activeEnrichment(b.Status) {
		return false
	}
	// DeleteFile is bounded to one minute. Leave a grace period for its
	// result to commit before treating a crashed attempt as failed.
	if b.CleanupStartedAt != nil {
		if now.Sub(*b.CleanupStartedAt) < 2*time.Minute {
			return false
		}
		b.finishCleanupAttempt(false)
	}
	return b.CleanupPending
}

func (b *AgenticHighlights) finishCleanupAttempt(deleted bool) {
	b.CleanupStartedAt = nil
	if !deleted && b.CleanupAttempts < maxEnrichmentCleanupAttempts {
		return
	}
	// Files API uploads expire after 48 hours. Permit a new run after the cap.
	b.CleanupFailed = !deleted
	b.CleanupPending = false
	b.OwnedUpload = false
	b.FileName, b.FileURI, b.MIMEType = "", "", ""
}
