package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// Save only the inputs to the final fold and the identities of outstanding
// requests. Prompt text, tracking images and local paths never enter the plan.
type pass2BatchState struct {
	Upload          *gemini.UploadResult
	UploadTime      time.Time
	Started         time.Time
	FileSizeBytes   int64
	MediaSource     string
	MergedAvailable bool
	WorkoutType     string
	WODDescription  string
	NewWOD          bool
	WODStart        wodeval.Start
	WODComplete     bool
	Gaps            []workoutprogress.Gap
	Windows         []pass2Window
	SegmentCount    int
	APICalls        int

	Keys                 []string
	UnknownMovement      []int
	Jobs                 []pass2Job
	Sync                 []int             // Windows still waiting for an individual observation.
	SegmentCheckAt       map[int]time.Time `json:",omitempty"`
	StartedSegments      map[int]time.Time `json:",omitempty"`
	StopSegments         bool              `json:",omitempty"`
	Reused               int
	FirstDispatchVersion int64
}

// The cancel endpoint acknowledges a request. Only a later GET can tell us
// whether the job completed before cancellation took effect.
const maxPass2CancelChecks = 3

// An empty name with a deadline means Create may already have reached Gemini.
// Only jobs with neither a name nor a deadline are safe to submit.
type pass2Job struct {
	Model          string
	Indices        []int
	Name           string
	Deadline       time.Time
	CancelChecks   int
	CancelAccepted bool
}

// A handoff is successful work. The caller releases the lease and reserves
// the next delivery before contacting the queue.
type pass2Handoff struct {
	state string
	at    *time.Time
}

func (e *pass2Handoff) Error() string { return "Pass 2 pending: " + e.state }

func (w *Worker) planRecordingPass2(p VideoAnalysisPayload, plan *pass2BatchState, items []preparedPass2Window, completed map[string]string) {
	plan.FirstDispatchVersion = p.MediaDispatchVersion
	out, pending := pendingPass2Windows(items, completed)
	plan.Reused = out.reused
	plan.APICalls += len(pending)
	for i, item := range items {
		plan.Keys = append(plan.Keys, item.checkpointKey)
		// This bit controls FPS but is private to Segment and omitted by JSON.
		if plan.Windows[i].Seg.hasUnknownMovement {
			plan.UnknownMovement = append(plan.UnknownMovement, i)
		}
	}
	if _, enabled := w.segmentBatchClient(); !enabled {
		for _, item := range pending {
			plan.Sync = append(plan.Sync, item.index)
		}
		return
	}
	units, oversized := w.planPass2Batches(p.SessionID, pending)
	for _, unit := range units {
		job := pass2Job{Model: unit.model}
		for _, item := range unit.items {
			job.Indices = append(job.Indices, item.index)
		}
		plan.Jobs = append(plan.Jobs, job)
	}
	for _, item := range oversized {
		plan.Sync = append(plan.Sync, item.index)
	}
}

func (w *Worker) continueRecordingPass2(ctx context.Context, p VideoAnalysisPayload, prep *db.AnalysisVideoPreparation, plan *pass2BatchState, poll bool) error {
	completed, err := pass2CheckpointTexts(prep.Pass2Checkpoint)
	if err != nil {
		return err
	}
	var items []preparedPass2Window
	if len(prep.Pass2Batch) == 0 {
		items, err = w.preparePass2Windows(ctx, p, plan.Upload, plan.Windows, plan.NewWOD)
		if err != nil {
			return err
		}
		w.planRecordingPass2(p, plan, items, completed)
		if len(plan.Windows) == 0 {
			return fmt.Errorf("no Pass 2 windows: %w", asynq.SkipRetry)
		}
	}

	// Polls never rebuild requests or submit the next wave. Those operations
	// have a longer deadline and run under a separate video:analysis delivery.
	prepare := func(indices []int) error {
		if items == nil {
			var err error
			items, err = w.preparePass2Windows(ctx, p, plan.Upload, plan.Windows, plan.NewWOD)
			if err != nil {
				return err
			}
		}
		for _, index := range indices {
			if items[index].checkpointKey != plan.Keys[index] {
				return fmt.Errorf("Pass 2 window %d inputs changed: %w", index, asynq.SkipRetry)
			}
		}
		return nil
	}

	// Bound both GETs and Creates even when jobs complete immediately.
	processed := 0
	for i := 0; i < min(len(plan.Jobs), maxConcurrentPass2Batches) && processed < maxConcurrentPass2Batches; {
		job := &plan.Jobs[i]
		var status *gemini.BatchJobStatus
		if job.Name == "" {
			if !job.Deadline.IsZero() {
				return fmt.Errorf("Pass 2 submission outcome unknown: %w", asynq.SkipRetry)
			}
			if poll {
				break
			}
			if err := prepare(job.Indices); err != nil {
				return err
			}
			// Allow a minute for Create and ten seconds on either side to
			// persist intent and identity. A short delivery defers unpaid work.
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 80*time.Second {
				if len(prep.Pass2Batch) == 0 {
					if err := w.savePass2Batch(ctx, p, prep, plan, nil); err != nil {
						return err
					}
				}
				return &pass2Handoff{state: recordingSubmitState}
			}
			status, err = w.submitPass2Job(ctx, p, prep, plan, job, items)
		} else if poll {
			// Leave enough time for GET, cancellation and checkpointing.
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 50*time.Second {
				break
			}
			status, err = w.pollPass2Job(ctx, p, job)
		} else {
			i++
			continue
		}
		processed++
		if err != nil {
			return err
		}
		if !status.Done {
			if job.CancelChecks > 0 {
				if err := w.savePass2Batch(ctx, p, prep, plan, nil); err != nil {
					return err
				}
			}
			i++
			continue
		}
		texts := w.consumePass2Job(ctx, p, plan, *job, status)
		plan.Jobs = slices.Delete(plan.Jobs, i, i+1)
		if err := w.savePass2Batch(ctx, p, prep, plan, texts); err != nil {
			return err
		}
		for key, text := range texts {
			completed[key] = text
		}
	}

	if len(plan.Jobs) > 0 {
		for _, job := range plan.Jobs[:min(len(plan.Jobs), maxConcurrentPass2Batches)] {
			if job.Name == "" {
				return &pass2Handoff{state: recordingSubmitState}
			}
		}
		pollCount := int(p.MediaDispatchVersion - plan.FirstDispatchVersion)
		next := time.Now().UTC().Add(batchPollDelay(pollCount))
		for _, job := range plan.Jobs {
			if job.CancelChecks == 0 && !job.Deadline.IsZero() && job.Deadline.Before(next) {
				next = job.Deadline
			}
		}
		// Asynq stores scheduled times with second precision.
		at := next.Truncate(time.Second).Add(time.Second)
		return &pass2Handoff{state: recordingPass2State, at: &at}
	}

	// Legacy plans may have already checkpointed part of their sync list.
	originalSync := slices.Clone(plan.Sync)
	plan.Sync = slices.DeleteFunc(plan.Sync, func(index int) bool {
		return strings.TrimSpace(completed[plan.Keys[index]]) != ""
	})
	slices.Sort(plan.Sync)
	plan.Sync = slices.Compact(plan.Sync)
	if len(prep.Pass2Batch) == 0 || !slices.Equal(originalSync, plan.Sync) {
		if err := w.savePass2Batch(ctx, p, prep, plan, nil); err != nil {
			return err
		}
	}
	if len(plan.Sync) > 0 {
		return &pass2Handoff{state: recordingSegmentsState}
	}
	return &pass2Handoff{state: recordingFinalizeState}
}

func loadRecordingPass2(prep db.AnalysisVideoPreparation) (*pass2BatchState, error) {
	var plan pass2BatchState
	if err := json.Unmarshal(prep.Pass2Batch, &plan); err != nil {
		return nil, fmt.Errorf("decode Pass 2 batch: %v: %w", err, asynq.SkipRetry)
	}
	if err := plan.restore(); err != nil {
		return nil, fmt.Errorf("invalid Pass 2 batch: %v: %w", err, asynq.SkipRetry)
	}
	return &plan, nil
}

func (w *Worker) finalizeRecordingPass2(ctx context.Context, p VideoAnalysisPayload, prep db.AnalysisVideoPreparation, plan *pass2BatchState) error {
	if len(plan.Jobs) != 0 || len(plan.Sync) != 0 || len(plan.StartedSegments) != 0 {
		return fmt.Errorf("outstanding Pass 2 work: %w", asynq.SkipRetry)
	}
	completed, err := pass2CheckpointTexts(prep.Pass2Checkpoint)
	if err != nil {
		return err
	}
	out := pass2Execution{results: make([]gemini.BatchSegmentResult, len(plan.Windows)), reused: plan.Reused}
	for i, key := range plan.Keys {
		if text := completed[key]; strings.TrimSpace(text) != "" {
			out.results[i].Analysis = text
		} else {
			out.results[i].Err = errors.New("no observation returned for Pass 2 window")
		}
	}
	return w.finishVideoAnalysis(ctx, p, plan, out)
}

func (plan *pass2BatchState) restore() error {
	if plan.Upload == nil || plan.Upload.FileURI == "" || len(plan.Keys) != len(plan.Windows) || len(plan.Keys) == 0 {
		return errors.New("missing upload or window keys")
	}
	for _, indices := range [][]int{plan.UnknownMovement, plan.Sync} {
		for _, i := range indices {
			if i < 0 || i >= len(plan.Windows) {
				return errors.New("invalid window index")
			}
		}
	}
	for _, i := range plan.UnknownMovement {
		plan.Windows[i].Seg.hasUnknownMovement = true
	}
	for _, job := range plan.Jobs {
		if job.Model == "" || len(job.Indices) == 0 || (job.Name != "" && job.Deadline.IsZero()) {
			return errors.New("invalid job")
		}
		for _, i := range job.Indices {
			if i < 0 || i >= len(plan.Windows) {
				return errors.New("invalid job index")
			}
		}
	}
	return nil
}

func (w *Worker) savePass2Batch(ctx context.Context, p VideoAnalysisPayload, prep *db.AnalysisVideoPreparation, plan *pass2BatchState, texts map[string]string) error {
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err = w.withSessionPublication(persistCtx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		if len(prep.Pass2Batch) == 0 {
			// Fence older handlers and recovery sweeps before the first paid POST,
			// including a crash between Create and the next scheduled delivery.
			poll := w.recordingPollStage("ANALYZING")
			claim := tx.Model(&db.RecordingMediaRun{}).
				Where("id = ? AND state IN ? AND dispatch_version = ?", p.MediaRunID, []string{"ANALYZING", recordingCloudAnalysisState}, p.MediaDispatchVersion).
				Updates(map[string]any{"state": poll, "video_analysis_check_at": nil})
			if claim.Error != nil {
				return claim.Error
			}
			if claim.RowsAffected != 1 {
				return errRecordingMediaStale
			}
		}
		updates := map[string]any{"pass2_batch": db.NullableJSONDocument(data)}
		if len(texts) > 0 {
			updates["pass2_checkpoint"] = gorm.Expr("pass2_checkpoint || ?::jsonb", recordingJSON(texts))
		}
		return updatePass2Preparation(tx, p, updates)
	})
	if err == nil {
		prep.Pass2Batch = data
	}
	return err
}

func (w *Worker) submitPass2Job(ctx context.Context, p VideoAnalysisPayload, prep *db.AnalysisVideoPreparation, plan *pass2BatchState, job *pass2Job, items []preparedPass2Window) (*gemini.BatchJobStatus, error) {
	// Preserve the original fallback reserve even across multiple deliveries.
	// Only the remote job uses the full analysis budget. Its HTTP request
	// below still inherits the submitting delivery's cancellation and deadline.
	budget, cancelBudget := context.WithDeadline(context.WithoutCancel(ctx), plan.Started.Add(videoAnalysisTaskTimeout))
	defer cancelBudget()
	waves := pass2BatchRemainingWaves(0, len(plan.Jobs), maxConcurrentPass2Batches)
	timeout, ok := pass2BatchTimeout(budget, w.geminiBatchTimeout(), waves)
	if !ok || !w.geminiBatchEnabledForTask(GeminiBatchTaskVideoSegment) {
		return &gemini.BatchJobStatus{Done: true, Err: errors.New("batch disabled or out of time")}, nil
	}
	requests := make([]gemini.BatchSegmentRequest, len(job.Indices))
	for i, index := range job.Indices {
		w.logPass2Window(items[index], len(items), true)
		requests[i] = items[index].request
	}
	if err := checkSessionWork(ctx); err != nil {
		return nil, err
	}
	job.Deadline = time.Now().UTC().Add(timeout)
	if err := w.savePass2Batch(ctx, p, prep, plan, nil); err != nil {
		return nil, err
	}
	submitCtx, cancel := context.WithTimeout(ctx, min(timeout, time.Minute))
	defer cancel()
	status, err := w.GeminiClient.SubmitSegmentsBatch(submitCtx, job.Model, requests)
	if err != nil {
		if errors.Is(err, db.ErrSessionWorkCancelled) {
			return nil, err
		}
		if code, ok := gemini.HTTPStatusCode(err); ok && code >= 400 && code < 500 && code != 408 {
			return &gemini.BatchJobStatus{Done: true, Err: err}, nil
		}
		// A lost Create response may hide an accepted paid batch. Stop for
		// manual recovery rather than automatically creating a second one.
		return nil, fmt.Errorf("Pass 2 submission outcome unknown (%v): %w", err, asynq.SkipRetry)
	}
	job.Name = status.JobName
	if err := w.savePass2Batch(ctx, p, prep, plan, nil); err != nil {
		w.protectPass2Submission(ctx, p, *job, plan.Keys, status.Done)
		return nil, err
	}
	w.logger.Info("Pass 2 batch submitted", zap.String("session_id", p.SessionID),
		zap.String("job_name", job.Name), zap.Int("windows", len(job.Indices)))
	return status, nil
}

func (w *Worker) pollPass2Job(ctx context.Context, p VideoAnalysisPayload, job *pass2Job) (*gemini.BatchJobStatus, error) {
	// A scheduled poll may arrive late. Always collect an already-completed
	// result before considering cancellation and a second, synchronous call.
	pollCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	status, err := w.GeminiClient.PollBatchJob(pollCtx, job.Model, job.Name, len(job.Indices))
	if err == nil && status.Done {
		return status, nil
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if errors.Is(err, db.ErrSessionWorkCancelled) {
		return nil, err
	}
	if err != nil {
		w.logger.Warn("Pass 2 poll failed", zap.String("session_id", p.SessionID), zap.String("job_name", job.Name), zap.Error(err))
	}
	if job.CancelChecks == 0 && time.Now().Before(job.Deadline) && (err == nil || isRetryableActivityReviewAIError(ctx, err)) {
		return &gemini.BatchJobStatus{JobName: job.Name}, nil
	}
	if job.CancelChecks >= maxPass2CancelChecks {
		// Detach the job for cleanup. Manual retry is gated until it stops.
		return nil, fmt.Errorf("Pass 2 cancellation unconfirmed for %s: %w", job.Name, asynq.SkipRetry)
	}
	if !job.CancelAccepted {
		job.CancelAccepted = w.cancelPass2Job(ctx, job.Name)
	}
	job.CancelChecks++
	return &gemini.BatchJobStatus{JobName: job.Name}, nil
}

func (w *Worker) consumePass2Job(ctx context.Context, p VideoAnalysisPayload, plan *pass2BatchState, job pass2Job, status *gemini.BatchJobStatus) map[string]string {
	if status.Err != nil {
		w.logger.Warn("Pass 2 batch requires synchronous analysis", zap.String("session_id", p.SessionID),
			zap.String("job_name", job.Name), zap.Error(status.Err))
		plan.Sync = append(plan.Sync, job.Indices...)
		return nil
	}
	texts := make(map[string]string)
	for i, result := range status.Results {
		index := job.Indices[i]
		key := fmt.Sprintf("pass2:%s:%d", job.Name, i)
		w.saveTokenUsageForRequest(p.SessionID, p.ProfileID, "video:segment:batch", key, result.Usage)
		if result.Err != nil {
			w.logger.Warn("Pass 2 batch item failed", zap.String("session_id", p.SessionID),
				zap.Int("segment", index+1), zap.Error(result.Err))
			if isRetryableActivityReviewAIError(ctx, result.Err) {
				plan.Sync = append(plan.Sync, index)
				if result.Usage != nil {
					plan.APICalls++
				}
			}
			continue
		}
		// Older cleanup records have no keys. Account for the original
		// request even when its window can no longer be identified.
		if index >= 0 && index < len(plan.Keys) && strings.TrimSpace(result.Analysis) != "" {
			texts[plan.Keys[index]] = result.Analysis
		}
	}
	return texts
}
