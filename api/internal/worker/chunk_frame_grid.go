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
)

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
			"\n- 이어지는 단독 원본 프레임(1장)은 현재 클립의 대표 시점 t=%.2fs 프레임입니다. `target_person.boxes`의 `box_2d`([ymin, xmin, ymax, xmax], 0~1000 정규화 좌표)는 접촉 시트(Contact Sheet)가 아니라 반드시 이 단독 프레임 좌표계를 기준으로 기록하고 해당 항목의 `t`를 %.2f로 지정하세요.",
			keyframeAt.Seconds(),
			keyframeAt.Seconds(),
		)
	} else {
		b.WriteString("\n- 단독 원본 프레임이 제공되지 않았으므로 `target_person.boxes`는 빈 배열(`[]`)로 두세요(접촉 시트 좌표 사용 금지).")
	}
	if len(trackingImages) > 0 {
		images = append(images, trackingImages...)
		fmt.Fprintf(
			&b,
			"\n- 이어지는 마지막 %d장은 프레임 그리드가 아니라 대상 인물 추적 기준 이미지입니다(초록 박스, TARGET 표시).",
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
	probedDuration *float64,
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
			callCtx, sessionID, profileID, workoutType, localPath, prompt, trackingImages, schema, probedDuration,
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
		gemini.ModelHydrogen4,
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
	prompt string,
	trackingImages [][]byte,
	schema *genai.Schema,
	probedDuration *float64,
) (string, *gemini.TokenUsage, bool, error) {
	duration := w.effectiveMediaRunner().ProbeVideoDuration(ctx, localPath)
	if probedDuration != nil && duration > 0 {
		*probedDuration = duration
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

	images, fullPrompt := buildChunkFrameGridPayload(sheets, resolvedOpts, prompt, keyframe, keyframeAt, trackingImages)
	oaModel := w.openAIFrameGridModel()
	effort := w.openAIFrameGridReasoningEffort()
	oaStart := time.Now()
	oaCtx, oaCancel := openAIPrimaryCallContext(ctx, w.GeminiClient != nil, w.effectiveOpenAIFrameGridPrimaryTimeout())
	analysis, usage, err := w.OpenAIClient.AnalyzeFrameGrids(oaCtx, images, "image/jpeg", fullPrompt, openai.FrameGridOptions{
		Model:           oaModel,
		ReasoningEffort: effort,
		ImageDetail:     "high",
		ResponseSchema:  schema,
		SchemaName:      "chunk_analysis_response",
		MaxOutputTokens: video_analysis.ChunkMaxOutputTokens,
	})
	oaCancel()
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
			zap.Int64("elapsed_ms", time.Since(oaStart).Milliseconds()),
			zap.Bool("empty_output", err == nil),
		}
		fields = append(fields, openAIFallbackUsageFields(usage)...)
		fields = append(fields, zap.Error(err))
		w.logger.Warn("OpenAI chunk Frame-Grid analysis failed; falling back to Gemini", fields...)
	}
	return "", nil, false, nil
}
