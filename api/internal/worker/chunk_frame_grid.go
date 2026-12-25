package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strings"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/openai"
	"go.uber.org/zap"
	"google.golang.org/genai"
)

const (
	chunkFrameGridCols          = 5
	chunkFrameGridRows          = 4
	chunkFrameGridSheets        = 2
	chunkKeyframeMaxWidth       = 512
	chunkKeyframeExtractTimeout = 15 * time.Second
	liveChunkOpenAITimeout      = 20 * time.Second
)

// Live grids have one standalone frame. Cache its tracking rules with the
// session instead of asking for three boxes from the original video.
const liveGridTrackingPrompt = `

## Live target_person
- Track the same target through inversions and floor work, including rest. Never switch to a bystander. List only verified appearance cues in matched_cues.
- For a clear TARGET match or unique foreground athlete use confidence 0.85-0.95 and ambiguous=false. If absent or uncertain use ambiguous=true, confidence <=0.5, boxes=[], frame_region=null and station="".
- Give frame_region (left/center/right or null) and station (equipment/area or ""). Return at most one box, full-body, only if identified in the standalone raw frame. Otherwise use boxes=[].
- Use compact JSON and short numeric values. Keep every distinct rep, timestamp, evidence and unassessed span. Avoid repeating timestamps in prose. When coaching is required give one short sentence, prioritizing visible safety risks.`

func buildChunkFrameGridOptions(fps float64) FrameGridOptions {
	if fps < minReanalysisFrameGridFPS || math.IsNaN(fps) || math.IsInf(fps, 0) {
		fps = defaultChunkFrameGridFPS
	}
	zero := time.Duration(0)
	return FrameGridOptions{
		FPS:                fps,
		Cols:               chunkFrameGridCols,
		Rows:               chunkFrameGridRows,
		MaxSheets:          chunkFrameGridSheets,
		TileWidth:          defaultFrameGridTileWidth,
		JPEGQuality:        defaultFrameGridJPEGQuality,
		TimestampOffset:    &zero,
		FormatSecondsBadge: true,
	}
}

func extractChunkKeyframe(ctx context.Context, videoPath string, at time.Duration) ([]byte, error) {
	if strings.TrimSpace(videoPath) == "" {
		return nil, errors.New("video path is required")
	}
	if at < 0 {
		at = 0
	}
	var stdout, stderr bytes.Buffer
	if _, err := runMediaExec(ctx, "chunk_keyframe", func(execCtx context.Context) error {
		extractCtx, cancel := context.WithTimeout(execCtx, chunkKeyframeExtractTimeout)
		defer cancel()
		args := []string{
			"-ss", formatFFmpegSeconds(at),
			"-i", videoPath,
			"-frames:v", "1",
			"-vf", fmt.Sprintf("scale='min(%d,iw)':-2", chunkKeyframeMaxWidth),
			"-f", "image2pipe",
			"-vcodec", "mjpeg",
			"-q:v", "3",
		}
		if mediaThreadsLimited(extractCtx) {
			args = append(args, "-threads", "1")
		}
		args = append(args, "-")
		args = append([]string{"-v", "error"}, limitMediaCommandThreads(extractCtx, args)...)
		cmd := exec.CommandContext(extractCtx, "ffmpeg", args...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if runErr := cmd.Run(); runErr != nil {
			return fmt.Errorf("extract chunk keyframe: %s: %w", strings.TrimSpace(stderr.String()), runErr)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if stdout.Len() == 0 {
		return nil, errors.New("chunk keyframe extraction produced no image")
	}
	return stdout.Bytes(), nil
}

func buildChunkFrameGridPayload(
	sheets []FrameGridSheet,
	opts FrameGridOptions,
	prompt string,
	keyframe []byte,
	keyframeAt time.Duration,
	trackingImages [][]byte,
) ([][]byte, string) {
	opts = normalizeFrameGridOptions(opts)
	images := FrameGridImageBytes(sheets)
	var b strings.Builder
	b.WriteString(prompt)
	b.WriteString(buildFrameGridPromptContext(sheets, opts))
	if len(keyframe) > 0 {
		images = append(images, keyframe)
		fmt.Fprintf(
			&b,
			"\n- Next 1 attached image is a standalone raw frame at t=%.2fs. Record target_person.boxes box_2d ([ymin, xmin, ymax, xmax], 0-1000 normalized) strictly against this standalone frame (never the contact sheet) with t=%.2f.",
			keyframeAt.Seconds(),
			keyframeAt.Seconds(),
		)
	} else {
		b.WriteString("\n- No standalone raw frame is provided; set target_person.boxes to [] (never use contact-sheet coordinates).")
	}
	if len(trackingImages) > 0 {
		images = append(images, trackingImages...)
		fmt.Fprintf(
			&b,
			"\n- Last %d attached image(s) are target-tracking reference frames (green box, TARGET label), not contact sheets.",
			len(trackingImages),
		)
	}
	return images, b.String()
}

func (w *Worker) analyzeChunkWithFrameGridOrGemini(
	ctx context.Context,
	sessionID string,
	profileID uint,
	workoutType string,
	localPath string,
	prompt string,
	trackingImages [][]byte,
	live *liveChunkRun,
) (string, *gemini.TokenUsage, error) {
	return w.analyzeChunkWithFrameGridOrGeminiSplit(
		ctx,
		sessionID,
		profileID,
		workoutType,
		localPath,
		"",
		prompt,
		trackingImages,
		live,
	)
}

func (w *Worker) analyzeChunkWithFrameGridOrGeminiSplit(
	ctx context.Context,
	sessionID string,
	profileID uint,
	workoutType string,
	localPath string,
	staticPrompt string,
	prompt string,
	trackingImages [][]byte,
	live *liveChunkRun,
) (string, *gemini.TokenUsage, error) {
	if w == nil {
		return "", nil, errors.New("worker is nil")
	}
	schema := video_analysis.BuildChunkResponseSchema()
	callCtx := gemini.WithMaxOutputTokens(
		gemini.WithResponseSchema(ctx, schema),
		video_analysis.ChunkMaxOutputTokens,
	)

	if w.useOpenAIFrameGridForChunk(workoutType) {
		if analysis, usage, handled, err := w.tryChunkFrameGridOpenAI(
			callCtx, sessionID, profileID, workoutType, localPath, staticPrompt, prompt, trackingImages, schema, live,
		); handled {
			return analysis, usage, err
		}
	}

	if w.GeminiClient == nil {
		return "", nil, errors.New("gemini client is nil")
	}
	analysis, geminiFile, usage, err := w.GeminiClient.AnalyzeChunkVideo(
		callCtx,
		localPath,
		prompt,
		gemini.DefaultLightModel,
		trackingImages,
	)
	if geminiFile != "" {
		defer func() {
			if delErr := w.GeminiClient.DeleteFile(ctx, geminiFile); delErr != nil && w.logger != nil {
				w.logger.Warn("Failed to delete Gemini file for chunk", zap.String("gemini_file", geminiFile), zap.Error(delErr))
			}
		}()
	}
	if err != nil {
		return "", usage, err
	}
	if strings.TrimSpace(analysis) == "" {
		return "", usage, video_analysis.ErrChunkAnalysisEmpty
	}
	return analysis, usage, nil
}

func (w *Worker) tryChunkFrameGridOpenAI(
	ctx context.Context,
	sessionID string,
	profileID uint,
	workoutType string,
	localPath string,
	staticPrompt string,
	prompt string,
	trackingImages [][]byte,
	schema *genai.Schema,
	live *liveChunkRun,
) (string, *gemini.TokenUsage, bool, error) {
	prepStart := time.Now()
	duration := w.effectiveMediaRunner().ProbeVideoDuration(ctx, localPath)
	if live != nil && duration > 0 {
		live.durationSecs = duration
	}
	end := time.Duration(math.Round(duration * float64(time.Second)))
	if duration <= 0 || end <= 0 {
		if w.logger != nil {
			w.logger.Warn("Chunk duration unavailable for OpenAI Frame-Grid; falling back to Gemini",
				zap.String("session_id", sessionID),
				zap.String("workout_type", workoutType))
		}
		return "", nil, false, nil
	}

	mediaCtx := withWorkerMediaRuntime(ctx, w)
	gridOpts := buildChunkFrameGridOptions(w.chunkFrameGridFPS())
	resolvedOpts := resolveFrameGridOptionsForDuration(end, gridOpts)
	sheets, _, _, extErr := ExtractFrameGridsForInterval(mediaCtx, localPath, 0, end, resolvedOpts)
	if extErr != nil || len(sheets) == 0 {
		if ctx.Err() != nil || errors.Is(extErr, db.ErrSessionWorkCancelled) {
			return "", nil, true, extErr
		}
		if w.logger != nil {
			w.logger.Warn("Chunk frame grid extraction failed; falling back to Gemini",
				zap.String("session_id", sessionID),
				zap.String("workout_type", workoutType),
				zap.Error(extErr))
		}
		return "", nil, false, nil
	}

	keyframeAt := end / 2
	keyframe, kfErr := extractChunkKeyframe(mediaCtx, localPath, keyframeAt)
	if kfErr != nil {
		if ctx.Err() != nil || errors.Is(kfErr, db.ErrSessionWorkCancelled) {
			return "", nil, true, kfErr
		}
		if w.logger != nil {
			w.logger.Warn("Chunk keyframe extraction failed; continuing with contact sheet only",
				zap.String("session_id", sessionID),
				zap.Error(kfErr))
		}
		keyframe = nil
	}

	devPrompt := strings.TrimSpace(staticPrompt)
	var (
		images     [][]byte
		userPrompt string
	)
	if devPrompt != "" && strings.HasPrefix(prompt, staticPrompt) {
		dynPrompt := strings.TrimPrefix(prompt, staticPrompt)
		if live != nil {
			devPrompt += liveGridTrackingPrompt
			dynPrompt = strings.Replace(dynPrompt, video_analysis.TrackingOutputPrompt, "", 1)
		}
		var rawUser string
		images, rawUser = buildChunkFrameGridPayload(sheets, resolvedOpts, dynPrompt, keyframe, keyframeAt, trackingImages)
		userPrompt = strings.TrimLeft(rawUser, "\n")
	} else {
		devPrompt = ""
		images, userPrompt = buildChunkFrameGridPayload(sheets, resolvedOpts, prompt, keyframe, keyframeAt, trackingImages)
	}
	oaModel := w.openAIFrameGridModel()
	effort := w.openAIFrameGridReasoningEffort()
	timeout := w.effectiveOpenAIFrameGridPrimaryTimeout()
	if live != nil {
		live.framePrep = time.Since(prepStart)
		timeout = min(timeout, liveChunkOpenAITimeout)
	}
	oaStart := time.Now()
	oaCtx, oaCancel := openAIPrimaryCallContext(ctx, w.GeminiClient != nil, timeout)
	analysis, usage, err := w.OpenAIClient.AnalyzeFrameGrids(oaCtx, images, "image/jpeg", userPrompt, openai.FrameGridOptions{
		Model:           oaModel,
		ReasoningEffort: effort,
		ImageDetail:     "high",
		ResponseSchema:  schema,
		SchemaName:      "chunk_analysis_response",
		MaxOutputTokens: video_analysis.ChunkMaxOutputTokens,
		PromptCacheKey:  openai.BuildPromptCacheKey("chunk", sessionID),
		DeveloperPrompt: devPrompt,
	})
	oaCancel()
	elapsed := time.Since(oaStart)
	if live != nil {
		live.openAI = elapsed
	}
	if err == nil && strings.TrimSpace(analysis) != "" {
		return analysis, usage, true, nil
	}
	if ctx.Err() != nil || errors.Is(err, db.ErrSessionWorkCancelled) || w.GeminiClient == nil {
		if err == nil && strings.TrimSpace(analysis) == "" {
			err = video_analysis.ErrChunkAnalysisEmpty
		}
		return "", usage, true, err
	}

	if usage != nil {
		w.saveTokenUsage(sessionID, profileID, "chunk:analysis", usage)
	}
	if w.logger != nil {
		fields := []zap.Field{
			zap.String("session_id", sessionID),
			zap.String("workout_type", workoutType),
			zap.String("openai_model", oaModel),
			zap.String("reasoning_effort", effort),
			zap.Int32("max_output_tokens", video_analysis.ChunkMaxOutputTokens),
			zap.Int64("elapsed_ms", elapsed.Milliseconds()),
			zap.Bool("empty_output", err == nil),
		}
		fields = append(fields, openAIFallbackUsageFields(usage)...)
		fields = append(fields, zap.Error(err))
		w.logger.Warn("OpenAI chunk Frame-Grid analysis failed; falling back to Gemini", fields...)
	}
	return "", nil, false, nil
}
