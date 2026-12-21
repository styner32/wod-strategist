package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// A window keeps its original index even when cached siblings disappear from
// the work list or requests are regrouped by model. Only the final fold uses
// chronological order.
type preparedPass2Window struct {
	index         int
	kind          string
	model         string
	request       gemini.BatchSegmentRequest
	checkpointKey string
}

type pass2Execution struct {
	results []gemini.BatchSegmentResult
	calls   int
	reused  int
}

func (w *Worker) observePass2Windows(ctx context.Context, p VideoAnalysisPayload, upload *gemini.UploadResult, windows []pass2Window, newWOD bool, checkpoint db.JSONDocument) (pass2Execution, error) {
	items, err := w.preparePass2Windows(ctx, p, upload, windows, newWOD)
	if err != nil {
		return pass2Execution{}, err
	}
	completed, err := pass2CheckpointTexts(checkpoint)
	if err != nil {
		return pass2Execution{}, err
	}
	out, pending := pendingPass2Windows(items, completed)
	out.calls = len(pending)
	if client, enabled := w.segmentBatchClient(); enabled && len(pending) > 0 {
		units, oversized := w.planPass2Batches(p.SessionID, pending)
		retry, err := w.runPass2Batches(ctx, client, p, units, out.results)
		if err != nil {
			return out, err
		}
		for _, item := range retry {
			if out.results[item.index].Usage != nil {
				out.calls++
			}
		}
		pending = append(retry, oversized...)
	}
	err = w.runPass2Sync(ctx, p, pending, out.results)
	return out, err
}

func (w *Worker) preparePass2Windows(ctx context.Context, p VideoAnalysisPayload, upload *gemini.UploadResult, windows []pass2Window, newWOD bool) ([]preparedPass2Window, error) {
	refs := w.loadTrackingReferences(ctx, p.SessionID, p.ProfileID)
	wodContext := promptpkg.BuildWODContext(p.WODDescription)
	items := make([]preparedPass2Window, len(windows))
	for i, win := range windows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prompt := w.buildSegmentAnalysisPrompt(p, win.Seg, wodContext)
		tracking, images := w.pass2TrackingInputs(ctx, refs, win.ClipStart.Seconds(), win.ClipEnd.Seconds())
		prompt += tracking
		if newWOD {
			prompt += wodSegmentEvidencePrompt
		}
		if newWOD || tracking != "" {
			prompt += promptpkg.ObservationOnlyOutputCheckPrompt
		}
		model, fps := w.resolvePass2SegmentOptions(p.WorkoutType, win.Seg)
		if model == "" {
			model = w.GeminiClient.Model()
		}
		if fps <= 0 {
			fps = 5
		}
		item := preparedPass2Window{
			index: i, kind: win.Seg.Type, model: model,
			request: gemini.BatchSegmentRequest{
				FileURI: upload.FileURI, MIMEType: upload.MIMEType,
				Start: win.ClipStart, End: win.ClipEnd, FPS: fps,
				Prompt: prompt, Images: images,
			},
		}
		if p.MediaRunID != 0 {
			item.checkpointKey = pass2WindowKey(p, win, item, w.GeminiClient.SegmentThinkingLevel(ctx))
		}
		items[i] = item
	}
	return items, nil
}

func pass2CheckpointTexts(checkpoint db.JSONDocument) (map[string]string, error) {
	completed := make(map[string]string)
	if len(checkpoint) > 0 {
		if err := json.Unmarshal(checkpoint, &completed); err != nil {
			return nil, fmt.Errorf("decode Pass 2 checkpoint: %w", err)
		}
	}
	return completed, nil
}

func pendingPass2Windows(items []preparedPass2Window, completed map[string]string) (pass2Execution, []preparedPass2Window) {
	out := pass2Execution{results: make([]gemini.BatchSegmentResult, len(items))}
	var pending []preparedPass2Window
	for _, item := range items {
		if text := completed[item.checkpointKey]; strings.TrimSpace(text) != "" {
			out.results[item.index].Analysis = text
			out.reused++
		} else {
			pending = append(pending, item)
		}
	}
	return out, pending
}

// A re-upload changes the Gemini URI, not the immutable GCS input. Only a
// digest of the request identity is retained alongside the successful text.
func pass2WindowKey(p VideoAnalysisPayload, win pass2Window, item preparedPass2Window, thinking string) string {
	req := item.request
	digests := make([][sha256.Size]byte, len(req.Images))
	for i, image := range req.Images {
		digests[i] = sha256.Sum256(image)
	}
	return enrichmentHash([]any{
		"pass2-v1", p.FilePath, p.SourceGeneration, win, item.model, thinking,
		req.MIMEType, req.FPS, req.Prompt, digests,
	})
}

func (w *Worker) checkpointPass2Windows(ctx context.Context, p VideoAnalysisPayload, items []preparedPass2Window, results []gemini.BatchSegmentResult) error {
	if p.MediaRunID == 0 {
		return nil
	}
	completed := make(map[string]string, len(items))
	for _, item := range items {
		result := results[item.index]
		if result.Err == nil && strings.TrimSpace(result.Analysis) != "" {
			completed[item.checkpointKey] = result.Analysis
		}
	}
	if len(completed) == 0 {
		return nil
	}
	// Save returned results on timeout, but recheck archive and the lease under
	// the same lock as publication. No remote work runs inside this transaction.
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return w.withSessionPublication(persistCtx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		return updatePass2Checkpoint(tx, p, completed)
	})
}

// Concurrent batches append disjoint keys atomically. A nil map clears the
// checkpoint as part of publishing the final analysis.
func updatePass2Checkpoint(tx *gorm.DB, p VideoAnalysisPayload, completed map[string]string) error {
	if completed == nil {
		return updatePass2Preparation(tx, p, map[string]any{"pass2_checkpoint": gorm.Expr("'{}'::jsonb"), "pass2_batch": nil})
	}
	return updatePass2Preparation(tx, p, map[string]any{"pass2_checkpoint": gorm.Expr("pass2_checkpoint || ?::jsonb", recordingJSON(completed))})
}

func updatePass2Preparation(tx *gorm.DB, p VideoAnalysisPayload, updates map[string]any) error {
	result := tx.Model(&db.AnalysisVideoPreparation{}).
		Where("id = ? AND run_id = ? AND state = 'READY' AND output_generation = ?",
			p.AnalysisPreparationID, p.MediaRunID, p.SourceGeneration).
		UpdateColumns(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errRecordingMediaStale
	}
	return nil
}

type pass2BatchUnit struct {
	model string
	items []preparedPass2Window
}

func (w *Worker) planPass2Batches(sessionID string, windows []preparedPass2Window) ([]pass2BatchUnit, []preparedPass2Window) {
	var models []string
	grouped := make(map[string][]preparedPass2Window)
	for _, item := range windows {
		if _, found := grouped[item.model]; !found {
			models = append(models, item.model)
		}
		grouped[item.model] = append(grouped[item.model], item)
	}

	var units []pass2BatchUnit
	var oversized []preparedPass2Window
	for _, model := range models {
		group := grouped[model]
		sizes := make([]int, len(group))
		for i, item := range group {
			sizes[i] = pass2WindowInlineRawBytes(item.request.Prompt, item.request.Images)
		}
		batches, large := partitionInlineBatchIndices(sizes, videoSegmentBatchMaxRawBytes, videoSegmentBatchMaxSingleRawBytes, videoSegmentBatchMaxItems)
		for _, i := range large {
			item := group[i]
			w.logger.Warn("Pass 2 segment inline payload exceeds single-item batch cap; using synchronous analysis",
				zap.String("session_id", sessionID), zap.String("model", model),
				zap.Int("segment", item.index+1), zap.Int("raw_bytes", sizes[i]),
				zap.Int("tracking_references", len(item.request.Images)))
			oversized = append(oversized, item)
		}
		for _, indices := range batches {
			items := make([]preparedPass2Window, len(indices))
			for i, idx := range indices {
				items[i] = group[idx]
			}
			units = append(units, pass2BatchUnit{model: model, items: items})
		}
	}
	return units, oversized
}

func (w *Worker) logPass2Window(item preparedPass2Window, total int, batch bool) {
	req := item.request
	w.logger.Info("Pass 2: Analyzing segment",
		zap.Int("segment", item.index+1), zap.Int("total", total),
		zap.String("type", item.kind), zap.Duration("start", req.Start), zap.Duration("end", req.End),
		zap.String("model", item.model), zap.Float64("fps", req.FPS),
		zap.Bool("score_prompt", false), zap.Bool("flash_model", item.model == gemini.DefaultLightModel),
		zap.Bool("batch", batch), zap.Int("tracking_references", len(req.Images)))
}

func (w *Worker) observePass2Segment(ctx context.Context, p VideoAnalysisPayload, item preparedPass2Window, total int) gemini.BatchSegmentResult {
	req := item.request
	w.logPass2Window(item, total, false)
	text, usage, err := w.GeminiClient.AnalyzeSegmentWithModelAndImages(
		gemini.WithSegmentFPS(ctx, req.FPS), req.FileURI, req.MIMEType,
		req.Start, req.End, req.Prompt, item.model, req.Images,
	)
	if p.Pass2WindowIndex != nil {
		id := recordingAnalysisTaskID(p.MediaRunID, p.AnalysisPreparationID, p.MediaDispatchVersion)
		w.saveTokenUsageForRequest(p.SessionID, p.ProfileID, "video:segment", segmentTaskID(id, item.index), usage)
	} else {
		w.saveTokenUsage(p.SessionID, p.ProfileID, "video:segment", usage)
	}
	return gemini.BatchSegmentResult{Analysis: text, Err: err}
}

func (w *Worker) runPass2Sync(ctx context.Context, p VideoAnalysisPayload, items []preparedPass2Window, results []gemini.BatchSegmentResult) error {
	for group := range slices.Chunk(items, maxConcurrentSegmentAnalyses) {
		if err := checkSessionWork(ctx); err != nil {
			return err
		}
		var wg sync.WaitGroup
		for _, item := range group {
			wg.Go(func() {
				results[item.index] = w.observePass2Segment(ctx, p, item, len(results))
			})
		}
		wg.Wait()
		if err := w.checkpointPass2Windows(ctx, p, group, results); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (w *Worker) runPass2Batches(ctx context.Context, client *gemini.Client, p VideoAnalysisPayload, units []pass2BatchUnit, results []gemini.BatchSegmentResult) ([]preparedPass2Window, error) {
	groupCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var retry []preparedPass2Window
	for offset := 0; offset < len(units); offset += maxConcurrentPass2Batches {
		if err := checkSessionWork(groupCtx); err != nil {
			return nil, err
		}
		wave := units[offset:min(offset+maxConcurrentPass2Batches, len(units))]
		remaining := pass2BatchRemainingWaves(offset, len(units), maxConcurrentPass2Batches)
		fallbacks := make([][]preparedPass2Window, len(wave))
		var wg sync.WaitGroup
		for i, unit := range wave {
			wg.Go(func() {
				fallback, err := w.runPass2Batch(groupCtx, client, p, unit, remaining, results)
				if err != nil {
					cancel(err)
					return
				}
				fallbacks[i] = fallback
			})
		}
		wg.Wait()
		if err := context.Cause(groupCtx); err != nil {
			return nil, err
		}
		for _, fallback := range fallbacks {
			retry = append(retry, fallback...)
		}
	}
	return retry, nil
}

func (w *Worker) runPass2Batch(ctx context.Context, client *gemini.Client, p VideoAnalysisPayload, unit pass2BatchUnit, remaining int, results []gemini.BatchSegmentResult) ([]preparedPass2Window, error) {
	timeout, ok := pass2BatchTimeout(ctx, w.geminiBatchTimeout(), remaining)
	if !ok {
		w.logger.Warn("Insufficient task deadline headroom for Pass 2 batch; using synchronous analysis",
			zap.String("session_id", p.SessionID), zap.String("model", unit.model), zap.Int("segment_count", len(unit.items)))
		return unit.items, nil
	}
	requests := make([]gemini.BatchSegmentRequest, len(unit.items))
	for i, item := range unit.items {
		w.logPass2Window(item, len(results), true)
		requests[i] = item.request
	}
	batchCtx, cancel := context.WithTimeout(ctx, timeout)
	batch, err := client.AnalyzeSegmentsBatch(batchCtx, unit.model, requests)
	cancel()
	for _, br := range batch {
		w.saveTokenUsage(p.SessionID, p.ProfileID, "video:segment:batch", br.Usage)
	}
	if errors.Is(err, db.ErrSessionWorkCancelled) {
		return nil, err
	}
	if err == nil && len(batch) != len(unit.items) {
		err = fmt.Errorf("unexpected batch result count: got %d, want %d", len(batch), len(unit.items))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		w.logger.Warn("Pass 2 batch segment analysis failed; falling back to synchronous analysis",
			zap.String("session_id", p.SessionID), zap.String("model", unit.model),
			zap.Int("segment_count", len(unit.items)), zap.Error(err))
		return unit.items, nil
	}

	var retry []preparedPass2Window
	for i, item := range unit.items {
		br := batch[i]
		results[item.index] = br
		if br.Err != nil && isRetryableActivityReviewAIError(ctx, br.Err) {
			w.logger.Warn("Pass 2 batch item hit transient error; retrying segment synchronously",
				zap.String("session_id", p.SessionID), zap.String("model", unit.model),
				zap.Int("segment", item.index+1), zap.Error(br.Err))
			retry = append(retry, item)
		}
	}
	return retry, w.checkpointPass2Windows(ctx, p, unit.items, results)
}
