package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/openai"
	"github.com/wod-strategist/api/internal/storage"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	TypeChunkDebugReanalysis = config.CloudTasksTaskChunkDebugReanalysis

	chunkDebugPromptVersion   = "chunk-debug-observations-v4"
	chunkDebugSchemaVersion   = "chunk-reanalysis-candidate-v1"
	chunkDebugMaxRetries      = 2
	chunkDebugMaxOutputTokens = int32(16384)

	ChunkDebugCheckDelay   = 2 * time.Minute
	ChunkDebugCloudTimeout = 15 * time.Minute
)

type ChunkDebugReanalysisPayload struct {
	RunID uint `json:"run_id"`
}

type chunkDebugTarget struct {
	ID                uint
	SessionID         string
	ProfileID         uint
	FilePath          string
	ExerciseType      string
	Status            string
	Output            string
	ObservedSignals   string
	HeartRateBPM      int
	StartSecs         *float64
	EndSecs           *float64
	MediaStartSecs    *float64
	MediaEndSecs      *float64
	WorkoutConfidence float64
	MotionScore       *float64
	SkipReason        string
	WODDescription    string
	WorkoutType       string
	MovementHints     db.JSONDocument
	ProfileInjuries   *string
}

type chunkDebugCandidate struct {
	ExerciseType    string         `json:"exercise_type"`
	Output          string         `json:"output"`
	ObservedSignals map[string]any `json:"observed_signals"`
}

type chunkDebugMedia struct {
	GCSURI string
	Kind   string
	Start  time.Duration
	End    time.Duration
}

func NewChunkDebugReanalysisTask(runID uint) (*asynq.Task, error) {
	if runID == 0 {
		return nil, fmt.Errorf("run_id is required")
	}
	payload, err := json.Marshal(ChunkDebugReanalysisPayload{RunID: runID})
	if err != nil {
		return nil, fmt.Errorf("marshal chunk debug re-analysis payload: %w", err)
	}
	return asynq.NewTask(TypeChunkDebugReanalysis, payload), nil
}

// DispatchChunkDebugReanalysis enqueues one chunk debug re-analysis task to its pinned backend.
// Uncertain Cloud Tasks enqueue responses return nil so recovery checks the named task after ChunkDebugCheckDelay.
func DispatchChunkDebugReanalysis(
	ctx context.Context,
	queue QueueClient,
	runID uint,
	taskID string,
	queueBackend string,
	redisMaxRetry int,
	redisTimeout time.Duration,
) error {
	task, err := NewChunkDebugReanalysisTask(runID)
	if err != nil {
		return err
	}
	base := recordingBaseQueue(queue)
	if queueBackend == "cloud_tasks" {
		router, _ := base.(*RoutingQueueClient)
		if router == nil || !router.HasCloudTasksQueue(TypeChunkDebugReanalysis) {
			return ErrCloudTasksConfigIncomplete
		}
		_, err = router.enqueueCloudTaskContext(ctx, task, asynq.TaskID(taskID), asynq.Timeout(ChunkDebugCloudTimeout))
		if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) {
			return nil
		}
		if IsUncertainEnqueueError(err) {
			if router.logger != nil {
				router.logger.Warn("Uncertain Cloud Tasks enqueue for chunk debug re-analysis; deferring to recovery",
					zap.Uint("run_id", runID),
					zap.String("task_id", taskID),
					zap.Error(err))
			}
			return nil
		}
		return err
	}
	if base == nil {
		return ErrRedisQueueDisabled
	}
	_, err = base.Enqueue(task,
		asynq.TaskID(taskID),
		asynq.MaxRetry(redisMaxRetry),
		asynq.Timeout(redisTimeout))
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}

func (w *Worker) handleCloudChunkDebugReanalysisTask(ctx context.Context, task *asynq.Task) error {
	return w.executeChunkDebugReanalysis(ctx, task, "cloud_tasks")
}

func (w *Worker) executeChunkDebugReanalysis(ctx context.Context, task *asynq.Task, backend string) error {
	started := time.Now()

	var payload ChunkDebugReanalysisPayload
	if task == nil || json.Unmarshal(task.Payload(), &payload) != nil || payload.RunID == 0 {
		return fmt.Errorf("invalid chunk debug re-analysis payload: %w", asynq.SkipRetry)
	}

	retryCount, _ := asynq.GetRetryCount(ctx)
	var (
		run      db.ChunkReanalysisRun
		notFound bool
		claimed  bool
	)
	err := w.withTaskClaim(ctx, backend == "cloud_tasks", func(owner *Worker) error {
		if err := owner.DB.First(&run, payload.RunID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				notFound = true
				return nil
			}
			return fmt.Errorf("load chunk debug re-analysis run: %w", err)
		}
		if isChunkReanalysisTerminal(run.Status) {
			return nil
		}
		if backend == "cloud_tasks" && run.QueueBackend != "cloud_tasks" {
			return nil
		}
		if backend == "redis" && run.QueueBackend != "" && run.QueueBackend != "redis" {
			return nil
		}

		archived, err := owner.isSessionArchivedForChunkDebug(ctx, run.ProfileID, run.SessionID)
		if err != nil {
			return fmt.Errorf("check session archive state: %w", err)
		}
		now := time.Now().UTC()
		if archived {
			return owner.DB.Model(&db.ChunkReanalysisRun{}).
				Where("id = ? AND status IN ?", run.ID, []string{db.ChunkReanalysisStatusQueued, db.ChunkReanalysisStatusRunning}).
				Updates(map[string]any{
					"status":        "CANCELLED",
					"safe_error":    "SESSION_ARCHIVED",
					"next_check_at": nil,
					"completed_at":  now,
					"updated_at":    now,
				}).Error
		}

		updates := map[string]any{
			"status":            db.ChunkReanalysisStatusRunning,
			"execution_backend": backend,
			"started_at":        now,
			"safe_error":        "",
			"updated_at":        now,
		}
		claimQuery := owner.DB.Model(&db.ChunkReanalysisRun{}).
			Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusQueued)
		if backend == "cloud_tasks" {
			expires := now.Add(ChunkDebugCloudTimeout + time.Minute).Truncate(time.Microsecond)
			updates["next_check_at"] = expires
			claimQuery = claimQuery.Where("queue_backend = ?", "cloud_tasks")
		} else {
			claimQuery = claimQuery.Where("COALESCE(queue_backend, '') IN ('', 'redis')")
		}
		claim := claimQuery.Updates(updates)
		if claim.Error != nil {
			return fmt.Errorf("claim chunk debug re-analysis run: %w", claim.Error)
		}
		if claim.RowsAffected == 0 {
			return nil
		}
		run.Status = db.ChunkReanalysisStatusRunning
		run.ExecutionBackend = backend
		claimed = true
		return nil
	})
	if err != nil {
		return err
	}
	if notFound {
		return fmt.Errorf("chunk debug re-analysis run not found: %w", asynq.SkipRetry)
	}
	if !claimed {
		return nil
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if backend == "cloud_tasks" {
		runCtx, cancel = context.WithTimeout(ctx, ChunkDebugCloudTimeout)
		defer cancel()
	}

	current := func(probe context.Context) (bool, error) {
		var status string
		err := w.DB.WithContext(probe).Model(&db.ChunkReanalysisRun{}).Select("status").Where("id = ?", run.ID).Scan(&status).Error
		return status == db.ChunkReanalysisStatusRunning, err
	}
	workCtx, done, err := w.withSessionWorkContext(runCtx, run.SessionID, run.ProfileID, true, current)
	if err != nil {
		if done != nil {
			done()
		}
		if errors.Is(err, db.ErrSessionWorkCancelled) {
			if saveErr := w.cancelChunkDebugRun(ctx, run.ID, started); saveErr != nil {
				return saveErr
			}
			if backend == "cloud_tasks" {
				return nil
			}
			return sessionWorkResult(workCtx, err)
		}
		return w.failChunkDebugRun(ctx, &run, retryCount, backend, started,
			db.ChunkReanalysisStatusFailed, "The re-analysis could not be started.", err)
	}
	defer done()

	resErr := w.scopedSessionWorker(workCtx).runChunkDebugReanalysis(workCtx, &run, retryCount, backend, started)
	if backend == "cloud_tasks" {
		return resErr
	}
	return sessionWorkResult(workCtx, resErr)
}

// runChunkDebugReanalysis analyzes one exact media interval and stores a
// debug candidate without touching production chunk or final-analysis rows.
func (w *Worker) runChunkDebugReanalysis(ctx context.Context, run *db.ChunkReanalysisRun, retryCount int, backend string, started time.Time) error {
	target, err := w.loadChunkDebugTarget(ctx, run)
	if err != nil {
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusFailed, "The source chunk could not be loaded.", err)
	}

	media, terminalStatus, err := w.resolveChunkDebugMedia(ctx, target)
	if err != nil {
		if terminalStatus != "" {
			if persistErr := w.completeChunkDebugRun(ctx, run.ID, terminalStatus, started, map[string]any{
				"safe_error": safeChunkDebugError(terminalStatus),
			}); persistErr != nil {
				return persistErr
			}
			return nil
		}
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusVideoUnavailable, "The session video could not be loaded.", err)
	}

	if err := w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusRunning).Updates(map[string]any{
		"source_kind":      media.Kind,
		"source_gcs_uri":   media.GCSURI,
		"media_start_secs": media.Start.Seconds(),
		"media_end_secs":   nullablePositiveDurationSeconds(media.End),
	}).Error; err != nil {
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusFailed, "The re-analysis state could not be saved.", err)
	}

	reusePrevious := shouldReuseChunkDebugCandidate(run.SourceContextSnapshot)
	prompt := w.buildChunkDebugReanalysisPrompt(target)
	// The analysis mode is part of the reuse identity: frame-grid and video
	// candidates of the same prompt are different observations.
	// Before the source is prepared either mode is possible; reuse accepts a
	// candidate of either mode and keeps that candidate's own prompt_hash.
	reusableHashes := []string{chunkDebugPromptHash(prompt, debugAnalysisModeFrameGrid), chunkDebugPromptHash(prompt, debugAnalysisModeVideo)}
	defaultClientModel := w.GeminiClient.Model()
	selectedModel := resolveReanalysisModelWithDefault(run.Model, defaultClientModel)
	openAIRequested := strings.TrimSpace(run.Model) == "" && w.useOpenAIFrameGridForTask(config.OpenAIFrameGridTaskReanalysis)
	earlyReuseModel := selectedModel
	if openAIRequested {
		earlyReuseModel = w.openAIFrameGridModel()
	}

	buildSnapshot := func(m chunkDebugMedia) []byte {
		payload := map[string]any{
			"session_id":       target.SessionID,
			"profile_id":       target.ProfileID,
			"profile_context":  w.lookupProfileString(target.ProfileID),
			"appearance":       w.buildTargetPersonContext(target.ProfileID, target.SessionID),
			"profile_injuries": target.ProfileInjuries,
			"wod_description":  target.WODDescription,
			"workout_type":     target.WorkoutType,
			"movement_hints":   movementHintsFromDocument(target.MovementHints),
			"heart_rate_bpm":   target.HeartRateBPM,
			"source_kind":      m.Kind,
			"source_gcs_uri":   m.GCSURI,
			"media_start_secs": m.Start.Seconds(),
			"media_end_secs":   m.End.Seconds(),
			"prompt_version":   chunkDebugPromptVersion,
			"schema_version":   chunkDebugSchemaVersion,
		}
		if reusePrevious {
			payload["reuse_previous"] = true
		}
		raw, _ := json.Marshal(payload)
		return raw
	}

	if reusePrevious && media.End > media.Start {
		if cached, ok := w.findReusableChunkDebugCandidate(ctx, run, earlyReuseModel, reusableHashes, media); ok {
			contextSnapshot := buildSnapshot(media)
			if err := w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusRunning).Updates(map[string]any{
				"source_context_snapshot": string(contextSnapshot),
				"media_start_secs":        media.Start.Seconds(),
				"media_end_secs":          media.End.Seconds(),
				"prompt_version":          chunkDebugPromptVersion,
				"prompt_hash":             cached.PromptHash,
				"schema_version":          chunkDebugSchemaVersion,
			}).Error; err != nil {
				return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
					db.ChunkReanalysisStatusFailed, "The re-analysis state could not be saved.", err)
			}
			w.recordStageMetrics(target.SessionID, target.ProfileID, "chunk_reanalysis", "current", 0, 1, 0, time.Since(started))
			return w.completeChunkDebugRun(ctx, run.ID, db.ChunkReanalysisStatusCompleted, started, map[string]any{
				"raw_output":           cached.RawOutput,
				"structured_candidate": string(cached.StructuredCandidate),
				"model":                cached.Model,
				"prompt_tokens":        0,
				"candidate_tokens":     0,
				"total_tokens":         0,
				"safe_error":           "",
			})
		}
	}

	file, uploadBytes, err := w.prepareChunkDebugGeminiFile(ctx, run, media)
	if err != nil {
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusVideoUnavailable, "The session video could not be prepared.", err)
	}
	defer file.removeLocal()

	if media.Kind == db.ChunkReanalysisSourceChunk {
		// An individual chunk is itself the exact interval. Its Gemini-probed
		// duration is authoritative even when legacy capture offsets are not.
		media.Start = 0
		if fileDuration := fileVideoDuration(file); fileDuration > 0 {
			media.End = fileDuration
		}
	}
	if media.End <= media.Start {
		if err := w.completeChunkDebugRun(ctx, run.ID, db.ChunkReanalysisStatusIntervalUnavailable, started, map[string]any{
			"safe_error": safeChunkDebugError(db.ChunkReanalysisStatusIntervalUnavailable),
		}); err != nil {
			return err
		}
		return nil
	}
	if duration := fileVideoDuration(file); duration > 0 && media.End > duration+250*time.Millisecond {
		if err := w.completeChunkDebugRun(ctx, run.ID, db.ChunkReanalysisStatusIntervalUnavailable, started, map[string]any{
			"safe_error": safeChunkDebugError(db.ChunkReanalysisStatusIntervalUnavailable),
		}); err != nil {
			return err
		}
		return nil
	}

	contextSnapshot := buildSnapshot(media)
	plannedMode := chunkDebugAnalysisMode(file.LocalPath != "", media.End-media.Start)
	promptHashHex := chunkDebugPromptHash(prompt, plannedMode)

	if err := w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusRunning).Updates(map[string]any{
		"source_context_snapshot": string(contextSnapshot),
		"media_start_secs":        media.Start.Seconds(),
		"media_end_secs":          media.End.Seconds(),
		"prompt_version":          chunkDebugPromptVersion,
		"prompt_hash":             promptHashHex,
		"schema_version":          chunkDebugSchemaVersion,
	}).Error; err != nil {
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusFailed, "The re-analysis state could not be saved.", err)
	}

	useOpenAI := plannedMode == debugAnalysisModeFrameGrid && openAIRequested
	reuseModel := selectedModel
	if useOpenAI {
		reuseModel = w.openAIFrameGridModel()
	}

	if reusePrevious {
		if cached, ok := w.findReusableChunkDebugCandidate(ctx, run, reuseModel, reusableHashes, media); ok {
			w.recordStageMetrics(target.SessionID, target.ProfileID, "chunk_reanalysis", "current", 0, 1, uploadBytes, time.Since(started))
			return w.completeChunkDebugRun(ctx, run.ID, db.ChunkReanalysisStatusCompleted, started, map[string]any{
				"raw_output":           cached.RawOutput,
				"structured_candidate": string(cached.StructuredCandidate),
				"prompt_hash":          cached.PromptHash,
				"model":                cached.Model,
				"prompt_tokens":        0,
				"candidate_tokens":     0,
				"total_tokens":         0,
				"safe_error":           "",
			})
		}
	}

	var (
		analysis string
		sheets   []FrameGridSheet
		usage    = (*gemini.TokenUsage)(nil)
	)
	usedMode := plannedMode

	schemaCtx := gemini.WithResponseSchema(
		ctx,
		video_analysis.BuildBaseChunkResponseSchema(),
	)
	if !gemini.IsGemini4FrontierModel(selectedModel) {
		schemaCtx = gemini.WithMaxOutputTokens(schemaCtx, chunkDebugMaxOutputTokens)
	}

	if plannedMode == debugAnalysisModeFrameGrid {
		gridOpts := FrameGridOptions{
			Task:           config.OpenAIFrameGridTaskReanalysis,
			SchemaName:     "chunk_debug_reanalysis",
			PromptCacheKey: openai.BuildPromptCacheKey("chunk-reanalysis", target.SessionID),
			PreferOpenAI:   &useOpenAI,
			OnFallbackUsage: func(u *gemini.TokenUsage) {
				w.saveTokenUsage(target.SessionID, target.ProfileID, "chunk:reanalysis", u)
			},
		}
		if media.Kind == db.ChunkReanalysisSourceChunk && target.MediaStartSecs != nil && *target.MediaStartSecs >= 0 {
			offset := secondsDuration(*target.MediaStartSecs)
			gridOpts.TimestampOffset = &offset
		}

		analysis, sheets, usage, err = w.AnalyzeVideoIntervalWithFrameGrids(
			schemaCtx, file.LocalPath, media.Start, media.End, prompt, selectedModel, gridOpts,
		)
	}

	if plannedMode == debugAnalysisModeVideo || (err != nil && len(sheets) == 0) {
		if err != nil {
			w.logger.Warn("frame grid extraction failed for chunk debug run; falling back to video segment analysis",
				zap.Uint("run_id", run.ID), zap.Error(err))
		}

		usedMode = debugAnalysisModeVideo
		analysis, usage, err = w.GeminiClient.AnalyzeSegmentWithModel(
			schemaCtx, file.URI, chunkDebugMIMEType(file.MIMEType), media.Start, media.End, prompt, selectedModel,
		)
	}

	w.saveTokenUsage(target.SessionID, target.ProfileID, "chunk:reanalysis", usage)
	if err != nil || strings.TrimSpace(analysis) == "" {
		if err == nil {
			err = errors.New("Gemini returned an empty chunk re-analysis")
		}
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusFailed, "The analyzer could not produce a candidate.", err)
	}

	candidate, err := parseChunkDebugCandidate(analysis)
	if err != nil {
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusFailed, "The analyzer returned a malformed candidate.", err)
	}
	candidateJSON, err := json.Marshal(candidate)
	if err != nil {
		return w.failChunkDebugRun(ctx, run, retryCount, backend, started,
			db.ChunkReanalysisStatusFailed, "The analyzer candidate could not be saved.", err)
	}

	model := selectedModel
	promptTokens := int32(0)
	candidateTokens := int32(0)
	totalTokens := int32(0)
	if usage != nil {
		if usage.Model != "" {
			model = usage.Model
		}
		promptTokens = usage.PromptTokens
		candidateTokens = usage.CandidateTokens
		totalTokens = usage.TotalTokens
	}

	w.recordStageMetrics(target.SessionID, target.ProfileID, "chunk_reanalysis", "current", 1, 0, uploadBytes, time.Since(started))

	if err := w.completeChunkDebugRun(ctx, run.ID, db.ChunkReanalysisStatusCompleted, started, map[string]any{
		"raw_output":           analysis,
		"structured_candidate": string(candidateJSON),
		"prompt_hash":          chunkDebugPromptHash(prompt, usedMode),
		"model":                model,
		"prompt_tokens":        promptTokens,
		"candidate_tokens":     candidateTokens,
		"total_tokens":         totalTokens,
		"safe_error":           "",
	}); err != nil {
		return err
	}

	w.logger.Info("Chunk debug re-analysis completed",
		zap.Uint("run_id", run.ID),
		zap.String("session_id", target.SessionID),
		zap.Uint("chunk_id", target.ID),
		zap.String("source_kind", media.Kind),
		zap.Duration("media_start", media.Start),
		zap.Duration("media_end", media.End))
	return nil
}

func (w *Worker) loadChunkDebugTarget(ctx context.Context, run *db.ChunkReanalysisRun) (*chunkDebugTarget, error) {
	var target chunkDebugTarget
	err := w.DB.WithContext(ctx).Table("chunk_analysis_results AS chunks").
		Select(`chunks.id, chunks.session_id, chunks.profile_id, chunks.file_path,
			chunks.exercise_type, chunks.status, chunks.output, chunks.observed_signals,
			chunks.heart_rate_bpm, chunks.start_secs, chunks.end_secs,
			chunks.media_start_secs, chunks.media_end_secs, chunks.workout_confidence,
			chunks.motion_score, chunks.skip_reason,
			CASE
				WHEN sessions.wod_description ~ '[^[:space:]]' THEN sessions.wod_description
				WHEN analysis_results.wod_description ~ '[^[:space:]]' THEN analysis_results.wod_description
				ELSE ''
			END AS wod_description,
			COALESCE(sessions.workout_type, '') AS workout_type,
			COALESCE(sessions.movement_hints, '[]'::jsonb) AS movement_hints,
			profiles.injuries AS profile_injuries`).
		Joins("JOIN profiles ON profiles.id = chunks.profile_id").
		Joins("LEFT JOIN sessions ON sessions.session_id = chunks.session_id AND sessions.profile_id = chunks.profile_id").
		Joins("LEFT JOIN analysis_results ON analysis_results.session_id = chunks.session_id AND analysis_results.profile_id = chunks.profile_id").
		Where("chunks.id = ? AND chunks.session_id = ? AND chunks.profile_id = ?",
			run.ChunkAnalysisResultID, run.SessionID, run.ProfileID).
		Take(&target).Error
	if err != nil {
		return nil, fmt.Errorf("load exact source chunk: %w", err)
	}
	return &target, nil
}

func (w *Worker) resolveChunkDebugMedia(ctx context.Context, target *chunkDebugTarget) (chunkDebugMedia, string, error) {
	if !debugMediaIntervalValid(target.MediaStartSecs, target.MediaEndSecs) {
		start, end, err := w.reconstructChunkDebugMediaInterval(ctx, target)
		if err == nil {
			target.MediaStartSecs = &start
			target.MediaEndSecs = &end
		} else {
			w.logger.Warn("could not reconstruct legacy merged-media interval; using exact chunk fallback",
				zap.String("session_id", target.SessionID),
				zap.Uint("chunk_id", target.ID),
				zap.Error(err))
		}
	}

	if debugMediaIntervalValid(target.MediaStartSecs, target.MediaEndSecs) {
		objects, err := w.listChunkDebugSessionObjects(ctx, target.ProfileID, target.SessionID)
		if err != nil {
			if strings.TrimSpace(target.FilePath) == "" {
				return chunkDebugMedia{}, "", err
			}
			w.logger.Warn("could not list session video; using exact retained chunk fallback",
				zap.String("session_id", target.SessionID),
				zap.Uint("chunk_id", target.ID),
				zap.Error(err))
			objects = nil
		}
		objectName := selectChunkDebugSessionVideo(objects)
		if objectName != "" {
			return chunkDebugMedia{
				GCSURI: fmt.Sprintf("gs://%s/%s", w.BucketName, objectName),
				Kind:   db.ChunkReanalysisSourceSessionVideo,
				Start:  secondsDuration(*target.MediaStartSecs),
				End:    secondsDuration(*target.MediaEndSecs),
			}, "", nil
		}
		// A retained individual chunk is still an exact source even if the
		// session-level object was removed by lifecycle policy.
		if strings.TrimSpace(target.FilePath) == "" {
			return chunkDebugMedia{}, db.ChunkReanalysisStatusVideoUnavailable, errors.New("no session video object")
		}
	}

	if strings.TrimSpace(target.FilePath) == "" {
		return chunkDebugMedia{}, db.ChunkReanalysisStatusIntervalUnavailable, errors.New("no verified media interval or chunk object")
	}
	bucket, _, err := storage.ParseGCSURI(target.FilePath)
	if err != nil || (w.BucketName != "" && bucket != w.BucketName) {
		return chunkDebugMedia{}, db.ChunkReanalysisStatusVideoUnavailable, errors.New("invalid source chunk URI")
	}
	return chunkDebugMedia{
		GCSURI: target.FilePath,
		Kind:   db.ChunkReanalysisSourceChunk,
		Start:  0,
		// UploadVideo supplies the retained object's actual processed duration.
		// Capture-clock deltas are deliberately not used as media duration.
		End: 0,
	}, "", nil
}

// reconstructChunkDebugMediaInterval rebuilds the concat timeline up to the
// target chunk. It never maps capture-clock offsets directly onto merged.mp4.
func (w *Worker) reconstructChunkDebugMediaInterval(ctx context.Context, target *chunkDebugTarget) (float64, float64, error) {
	if strings.TrimSpace(target.FilePath) == "" {
		return 0, 0, errors.New("target chunk has no retained object")
	}
	intervals, err := w.retainedChunkTimeline(ctx, target.SessionID, target.ProfileID, target.FilePath)
	if err != nil {
		return 0, 0, err
	}
	// Cache every verified prefix interval so later debug runs avoid repeated
	// downloads. A partial prefix remains valid even if a later chunk is absent.
	if err := w.persistConcatMediaIntervals(ctx, target.SessionID, target.ProfileID, intervals); err != nil {
		return 0, 0, fmt.Errorf("save reconstructed intervals: %w", err)
	}
	targetInterval := intervals[len(intervals)-1]
	return targetInterval.Start, targetInterval.End, nil
}

// retainedChunkTimeline rebuilds the cumulative concat timeline from retained
// original chunks. Each media duration is probed from the actual GCS object, and
// each URI is counted once because merge includes duplicate rows' URI once.
// With stopAt set, the walk ends at that object. Any unavailable object fails
// the reconstruction; a partial timeline is never returned.
func (w *Worker) retainedChunkTimeline(ctx context.Context, sessionID string, profileID uint, stopAt string) ([]concatMediaInterval, error) {
	var chunks []struct {
		ID       uint
		FilePath string
	}
	if err := w.DB.WithContext(ctx).Table("chunk_analysis_results").
		Select("id, file_path").
		Where("session_id = ? AND profile_id = ? AND status IN ? AND file_path <> '' AND file_path NOT LIKE ?",
			sessionID, profileID, []string{"COMPLETED", "FAILED"}, "%/split_chunk_%").
		// Mirror the order used to build the legacy concat manifest. Capture
		// timestamps determine ordering only; their values are never used as
		// offsets in the merged media.
		Order("start_secs ASC NULLS LAST, file_path ASC, id ASC").Find(&chunks).Error; err != nil {
		return nil, fmt.Errorf("load retained chunks for timeline reconstruction: %w", err)
	}
	if len(chunks) == 0 {
		return nil, errors.New("no retained chunks for timeline reconstruction")
	}

	intervals := make([]concatMediaInterval, 0, len(chunks))
	seen := make(map[string]bool, len(chunks))
	cumulative := 0.0
	for _, chunk := range chunks {
		if seen[chunk.FilePath] {
			continue
		}
		seen[chunk.FilePath] = true
		bucket, _, err := storage.ParseGCSURI(chunk.FilePath)
		if err != nil || (w.BucketName != "" && bucket != w.BucketName) {
			return nil, fmt.Errorf("invalid retained chunk URI for chunk %d", chunk.ID)
		}
		localPath, err := createTempFile("chunk-timeline", ".mp4")
		if err != nil {
			return nil, err
		}
		downloadErr := w.StorageClient.DownloadFile(ctx, chunk.FilePath, localPath)
		if downloadErr != nil {
			_ = os.Remove(localPath)
			return nil, fmt.Errorf("download retained chunk %d: %w", chunk.ID, downloadErr)
		}
		duration := w.MediaRunner.ProbeVideoDuration(ctx, localPath)
		_ = os.Remove(localPath)
		if duration <= 0 {
			return nil, fmt.Errorf("probe retained chunk %d duration", chunk.ID)
		}
		intervals = append(intervals, concatMediaInterval{FilePath: chunk.FilePath, Start: cumulative, End: cumulative + duration})
		cumulative += duration
		if stopAt != "" && chunk.FilePath == stopAt {
			return intervals, nil
		}
	}
	if stopAt != "" {
		return nil, errors.New("target chunk is not in the retained concat order")
	}
	return intervals, nil
}

func (w *Worker) listChunkDebugSessionObjects(ctx context.Context, profileID uint, sessionID string) ([]string, error) {
	objects, err := w.StorageClient.ListObjects(ctx, fmt.Sprintf("videos/%d/%s/", profileID, sessionID))
	if err != nil {
		return nil, err
	}
	if selectChunkDebugSessionVideo(objects) != "" {
		return objects, nil
	}
	return w.StorageClient.ListObjects(ctx, "videos/"+sessionID+"_")
}

func selectChunkDebugSessionVideo(objects []string) string {
	best := ""
	bestScore := 0
	for _, object := range objects {
		base := strings.ToLower(filepath.Base(object))
		score := 0
		switch {
		case base == "analysis.mp4":
			score = 110
		case base == "merged.mp4":
			score = 100
		case strings.Contains(base, "_merged_") && strings.HasSuffix(base, ".mp4"):
			score = 95
		case strings.Contains(base, "_encoded") && strings.HasSuffix(base, ".mp4"):
			score = 80
		}
		if score > bestScore {
			best = object
			bestScore = score
		}
	}
	return best
}

func (w *Worker) prepareChunkDebugGeminiFile(ctx context.Context, run *db.ChunkReanalysisRun, media chunkDebugMedia) (reusableGeminiFile, int64, error) {
	if media.Kind == db.ChunkReanalysisSourceSessionVideo {
		if cached := w.findReusableChunkDebugGeminiFile(ctx, run, media.GCSURI); cached.URI != "" {
			// A reused Files object avoids a second download of the whole session
			// video, so this run uses VideoMetadata analysis (no local media).
			return cached, 0, nil
		}
	}

	file, uploadBytes, err := w.uploadDebugGeminiSource(ctx, "chunk-debug-reanalysis", "debug source", media.GCSURI, false)
	if err != nil {
		return reusableGeminiFile{}, uploadBytes, err
	}
	if err := w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusRunning).Updates(map[string]any{
		"gemini_file_uri":        file.URI,
		"gemini_file_name":       file.Name,
		"gemini_mime_type":       file.MIMEType,
		"gemini_file_expires_at": *file.Expires,
	}).Error; err != nil {
		w.logger.Warn("failed to persist debug Gemini cache metadata", zap.Uint("run_id", run.ID), zap.Error(err))
	}
	return keepLocalForFrameGrids(file), uploadBytes, nil
}

func (w *Worker) findReusableChunkDebugGeminiFile(ctx context.Context, run *db.ChunkReanalysisRun, sourceURI string) reusableGeminiFile {
	cutoff := time.Now().UTC().Add(time.Minute)
	if run.SourceGCSURI == sourceURI {
		if file, ok := w.reusableGeminiFileIfValid(ctx, run.GeminiFileURI, run.GeminiFileName, run.GeminiMIMEType, run.GeminiFileExpiresAt, cutoff); ok {
			return file
		}
	}
	return w.findReusableDebugGeminiFile(ctx, run.SessionID, run.ProfileID, sourceURI, run.ID, 0, false, cutoff)
}

const (
	debugAnalysisModeFrameGrid = "frame-grid-v2" // v1 sampled between the displayed timestamps
	debugAnalysisModeVideo     = "video"
)

// chunkDebugAnalysisMode plans frame grids when local media exists and the
// interval keeps at least minReanalysisFrameGridFPS; otherwise VideoMetadata video.
func chunkDebugAnalysisMode(hasLocalMedia bool, interval time.Duration) string {
	if hasLocalMedia && frameGridEligible(interval, FrameGridOptions{}) {
		return debugAnalysisModeFrameGrid
	}
	return debugAnalysisModeVideo
}

func chunkDebugPromptHash(prompt, mode string) string {
	sum := sha256.Sum256([]byte(prompt + "\n#analysis-mode:" + mode))
	return hex.EncodeToString(sum[:])
}

func shouldReuseChunkDebugCandidate(rawSnapshot []byte) bool {
	if len(rawSnapshot) == 0 {
		return false
	}
	var flags struct {
		ReusePrevious bool `json:"reuse_previous"`
	}
	return json.Unmarshal(rawSnapshot, &flags) == nil && flags.ReusePrevious
}

// reanalysisModelMatches treats exact matches and dated/versioned snapshots
// (e.g. "gpt-6.2-sol-2026-10-01" for requested "gpt-6.2-sol") as compatible
// while rejecting distinct model variants whose suffix starts with a letter
// (e.g. "gpt-6-luna" vs "gpt-6").
func reanalysisModelMatches(storedModel, requestedModel string) bool {
	stored := strings.ToLower(strings.TrimSpace(storedModel))
	requested := strings.ToLower(strings.TrimSpace(requestedModel))
	if stored == "" || requested == "" || stored == requested {
		return true
	}
	prefix := requested + "-"
	if !strings.HasPrefix(stored, prefix) {
		return false
	}
	rest := stored[len(prefix):]
	return len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9'
}

func (w *Worker) findReusableChunkDebugCandidate(ctx context.Context, run *db.ChunkReanalysisRun, selectedModel string, promptHashes []string, media chunkDebugMedia) (db.ChunkReanalysisRun, bool) {
	if w.DB == nil {
		return db.ChunkReanalysisRun{}, false
	}
	var prev db.ChunkReanalysisRun
	err := w.DB.WithContext(ctx).
		Where("session_id = ? AND profile_id = ? AND chunk_analysis_result_id = ? AND id <> ?",
			run.SessionID, run.ProfileID, run.ChunkAnalysisResultID, run.ID).
		Where("status = ? AND source_gcs_uri = ? AND prompt_hash IN ? AND schema_version = ?",
			db.ChunkReanalysisStatusCompleted, media.GCSURI, promptHashes, chunkDebugSchemaVersion).
		Where("ABS(COALESCE(media_start_secs, -1) - ?) < 0.005 AND ABS(COALESCE(media_end_secs, -1) - ?) < 0.005",
			media.Start.Seconds(), media.End.Seconds()).
		Where("raw_output <> '' AND structured_candidate IS NOT NULL").
		Order("completed_at DESC, id DESC").
		First(&prev).Error
	if err != nil {
		return db.ChunkReanalysisRun{}, false
	}
	if !reanalysisModelMatches(prev.Model, selectedModel) {
		return db.ChunkReanalysisRun{}, false
	}
	return prev, true
}

func (w *Worker) buildChunkDebugReanalysisPrompt(target *chunkDebugTarget) string {
	prompt := promptpkg.BaseChunkAnalysis()
	prompt += promptpkg.LevelPolicy(w.lookupFitnessLevel(target.ProfileID))
	prompt += promptpkg.ObservedSignalsPrompt
	prompt += promptpkg.ObservationOnlyOutputCheckPrompt
	prompt += promptpkg.ChunkOutputLanguageContract(promptpkg.OutputLanguageKo)
	prompt += `

## Debug Reanalysis Rules
- Prior analysis results and user corrections are withheld; evaluate independently from current clip evidence only.
- WOD description is incomplete and non-exclusive context; identify any other clearly visible movement directly.
- Verify target physically contacts equipment and executes the movement pattern; bystanders and nearby gear are not evidence.
- Walking, resting, setup, and gear prep -> has_exercise: false (never classify as fatigue/movement).
- Clearly exercising but insufficient movement evidence -> has_exercise: true, exercise_type: "Unknown".
- Set has_exercise: false only when target's exercise status cannot be established visually.
- Set target_person to null in debug reanalysis responses.`
	if wod := promptpkg.BuildWODContext(target.WODDescription); wod != "" {
		prompt += wod
	}
	hints := promptpkg.NormalizeMovementHintsForWOD(movementHintsFromDocument(target.MovementHints), target.WODDescription)
	prompt += promptpkg.BuildMovementHintsContext(hints)
	if w.hasChunkTravelingPolicyContext(target.ProfileID, target.SessionID, hints, target.WODDescription) {
		prompt += promptpkg.TravelingMovementPolicyPrompt
	}
	if target.ProfileInjuries != nil && strings.TrimSpace(*target.ProfileInjuries) != "" {
		prompt += fmt.Sprintf("\n\n## Known Injuries\n%s\n(Warn only when posture placing this area at risk is directly visible.)", *target.ProfileInjuries)
	}
	prompt += fmt.Sprintf("\n\n## Athlete Profile\n%s", w.lookupProfileString(target.ProfileID))
	prompt += w.buildTargetPersonContext(target.ProfileID, target.SessionID)
	prompt += promptpkg.BuildHeartRateContext(target.HeartRateBPM)
	return prompt
}

func parseChunkDebugCandidate(analysis string) (chunkDebugCandidate, error) {
	parsed, err := video_analysis.ParseChunkResponseStrict(analysis, video_analysis.ParseChunkOptions{})
	if err != nil {
		return chunkDebugCandidate{}, err
	}
	observed := map[string]any{}
	_ = json.Unmarshal([]byte(parsed.ObservedSignals), &observed)
	return chunkDebugCandidate{
		ExerciseType:    parsed.ExerciseType,
		Output:          parsed.Output,
		ObservedSignals: observed,
	}, nil
}

func (w *Worker) cancelChunkDebugRun(ctx context.Context, runID uint, started time.Time) error {
	return w.completeChunkDebugRun(ctx, runID, "CANCELLED", started, map[string]any{
		"safe_error": "SESSION_ARCHIVED",
	})
}

func (w *Worker) failChunkDebugRun(ctx context.Context, run *db.ChunkReanalysisRun, retryCount int, backend string, started time.Time, terminalStatus, safeError string, cause error) error {
	if errors.Is(cause, db.ErrSessionWorkCancelled) || errors.Is(context.Cause(ctx), db.ErrSessionWorkCancelled) {
		if err := w.cancelChunkDebugRun(ctx, run.ID, started); err != nil {
			return err
		}
		if backend == "cloud_tasks" {
			return nil
		}
		return fmt.Errorf("chunk debug re-analysis cancelled: %w", cause)
	}
	if backend == "cloud_tasks" {
		if err := w.completeChunkDebugRun(ctx, run.ID, terminalStatus, started, map[string]any{"safe_error": safeError}); err != nil {
			return err
		}
		if w.logger != nil {
			w.logger.Error("Chunk debug re-analysis failed permanently (cloud_tasks)", zap.Uint("run_id", run.ID), zap.Error(cause))
		}
		// Never auto-retry a paid AI call after claiming it; acknowledge with HTTP 200.
		return nil
	}
	if retryCount < chunkDebugMaxRetries {
		_ = w.DB.WithContext(ctx).Model(&db.ChunkReanalysisRun{}).Where("id = ? AND status = ?", run.ID, db.ChunkReanalysisStatusRunning).Updates(map[string]any{
			"status":      db.ChunkReanalysisStatusQueued,
			"safe_error":  "",
			"duration_ms": time.Since(started).Milliseconds(),
		}).Error
		return cause
	}
	if err := w.completeChunkDebugRun(ctx, run.ID, terminalStatus, started, map[string]any{"safe_error": safeError}); err != nil {
		return err
	}
	if w.logger != nil {
		w.logger.Error("Chunk debug re-analysis failed permanently", zap.Uint("run_id", run.ID), zap.Error(cause))
	}
	return fmt.Errorf("chunk debug re-analysis failed: %v: %w", cause, asynq.SkipRetry)
}

func (w *Worker) completeChunkDebugRun(ctx context.Context, runID uint, status string, started time.Time, values map[string]any) error {
	now := time.Now().UTC()
	values["status"] = status
	values["duration_ms"] = time.Since(started).Milliseconds()
	values["completed_at"] = now
	values["next_check_at"] = nil
	values["updated_at"] = now
	saveCtx := ctx
	if status != db.ChunkReanalysisStatusCompleted {
		var cancel context.CancelFunc
		saveCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	if err := w.DB.WithContext(saveCtx).Model(&db.ChunkReanalysisRun{}).Where("id = ? AND status = ?", runID, db.ChunkReanalysisStatusRunning).Updates(values).Error; err != nil {
		if w.logger != nil {
			w.logger.Error("failed to persist terminal chunk re-analysis state", zap.Uint("run_id", runID), zap.Error(err))
		}
		return fmt.Errorf("persist terminal chunk re-analysis state: %w", err)
	}
	return nil
}

func isChunkReanalysisTerminal(status string) bool {
	switch status {
	case "CANCELLED", db.ChunkReanalysisStatusCompleted,
		db.ChunkReanalysisStatusFailed,
		db.ChunkReanalysisStatusVideoUnavailable,
		db.ChunkReanalysisStatusIntervalUnavailable:
		return true
	default:
		return false
	}
}

func safeChunkDebugError(status string) string {
	switch status {
	case db.ChunkReanalysisStatusVideoUnavailable:
		return "The session video is unavailable."
	case db.ChunkReanalysisStatusIntervalUnavailable:
		return "An exact media interval is unavailable for this chunk."
	default:
		return "The chunk could not be re-analyzed."
	}
}

func secondsDuration(seconds float64) time.Duration {
	return time.Duration(math.Round(seconds * float64(time.Second)))
}

func nullablePositiveDurationSeconds(duration time.Duration) any {
	if duration <= 0 {
		return nil
	}
	return duration.Seconds()
}

func chunkDebugMIMEType(value string) string {
	if strings.TrimSpace(value) == "" {
		return "video/mp4"
	}
	return value
}
