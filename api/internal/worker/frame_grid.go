package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/openai"
	"go.uber.org/zap"
	"golang.org/x/image/font"
	"golang.org/x/image/font/inconsolata"
	"golang.org/x/image/math/fixed"
)

const (
	defaultFrameGridFPS         = 4.0
	minFrameGridFPS             = 0.25
	defaultFrameGridCols        = 8
	defaultFrameGridRows        = 4
	defaultFrameGridMaxSheets   = 12
	defaultFrameGridTileWidth   = 240
	defaultFrameGridJPEGQuality = 85
	defaultFrameGridBorderPx    = 2

	// Below this rate a contact sheet no longer shows individual repetitions.
	// Longer reanalysis intervals use VideoMetadata video analysis instead.
	minReanalysisFrameGridFPS = 2.0
	// Pure frame extraction timeout (excludes CPU slot wait time).
	frameGridExtractTimeout = 60 * time.Second
	// Cap a primary OpenAI Frame-Grid attempt so slow/hanging responses leave
	// budget for Gemini fallback within caller deadlines (e.g. 180s activity:review).
	defaultOpenAIFrameGridPrimaryTimeout = 90 * time.Second
)

var (
	errFrameGridIntervalTooLong = errors.New("frame grid interval exceeds the sheet budget at the minimum reanalysis FPS")
)

// FrameGridOptions configures how a video interval is sampled and tiled into
// contact-sheet JPEG images for reanalysis. Zero values use defaults
// (4 FPS, 8x4 = 32 frames / 8s per sheet, max 12 sheets, 240px tile width).
type FrameGridOptions struct {
	FPS         float64
	Cols        int
	Rows        int
	MaxSheets   int
	TileWidth   int
	JPEGQuality int
	// TimestampOffset overrides the base timestamp burned into the first extracted
	// frame. When nil, the start offset passed to GenerateFrameGrids is used.
	TimestampOffset *time.Duration
	// FormatSecondsBadge burns decimal seconds (e.g. "124.25s") instead of
	// HH:MM:SS.mmm onto each frame tile, matching prompts that require decimal
	// media seconds (such as activity:review).
	FormatSecondsBadge bool
	// ThinkingLevel optionally overrides the Gemini thinking level (e.g. "MEDIUM")
	// for AnalyzeVideoIntervalWithFrameGrids.
	ThinkingLevel string
	// ReferenceImages are tracking reference frames (target marked) appended
	// after the contact sheets. They identify the person, not their movement.
	ReferenceImages [][]byte
	// Task identifies the Frame-Grid workload for OpenAI routing
	// (e.g. "activity:review", "reanalysis").
	Task string
	// SchemaName overrides the OpenAI strict JSON Schema name when ResponseSchema is attached.
	SchemaName string
	// PromptCacheKey overrides the OpenAI prompt_cache_key routing hint when non-empty.
	PromptCacheKey string
	// DeveloperPrompt separates a stable session prefix into OpenAI's role:"developer"
	// block with an explicit cache breakpoint; Gemini fallback receives the combined prompt.
	DeveloperPrompt string
	// PreferOpenAI overrides task-based OpenAI routing when non-nil.
	PreferOpenAI *bool
	// FilterIsolatedBlackFrames omits strictly interior isolated pure-black
	// frames (bounded on both sides by non-black frames) when composing contact
	// sheets. Keep disabled outside Activity Review so live 2 FPS chunk analysis
	// and reanalysis use the full sequence.
	FilterIsolatedBlackFrames bool
	// OnFallbackUsage records primary-provider usage when falling back after an error.
	OnFallbackUsage func(*gemini.TokenUsage)
}

// FrameGridSheet holds one generated contact-sheet image and its covered media interval.
type FrameGridSheet struct {
	ImageBytes    []byte
	MIMEType      string
	Start         time.Duration
	End           time.Duration
	FrameCount    int
	DroppedFrames int
	Cols          int
	Rows          int
}

func normalizeFrameGridOptions(opts FrameGridOptions) FrameGridOptions {
	if opts.FPS <= 0 || math.IsNaN(opts.FPS) || math.IsInf(opts.FPS, 0) {
		opts.FPS = defaultFrameGridFPS
	}
	if opts.Cols <= 0 {
		opts.Cols = defaultFrameGridCols
	}
	if opts.Rows <= 0 {
		opts.Rows = defaultFrameGridRows
	}
	if opts.MaxSheets <= 0 {
		opts.MaxSheets = defaultFrameGridMaxSheets
	}
	if opts.TileWidth <= 0 {
		opts.TileWidth = defaultFrameGridTileWidth
	}
	if opts.TileWidth%2 != 0 {
		opts.TileWidth++
	}
	if opts.JPEGQuality <= 0 || opts.JPEGQuality > 100 {
		opts.JPEGQuality = defaultFrameGridJPEGQuality
	}
	return opts
}

func resolveFrameGridOptionsForDuration(duration time.Duration, opts FrameGridOptions) FrameGridOptions {
	opts = normalizeFrameGridOptions(opts)
	if duration <= 0 {
		return opts
	}
	maxFrames := opts.Cols * opts.Rows * opts.MaxSheets
	if maxFrames <= 0 {
		return opts
	}
	estimatedFrames := duration.Seconds() * opts.FPS
	if estimatedFrames > float64(maxFrames) {
		opts.FPS = float64(maxFrames) / duration.Seconds()
		if opts.FPS < minFrameGridFPS {
			opts.FPS = minFrameGridFPS
		}
	}
	return opts
}

// frameGridEligible reports whether a reanalysis interval fits the sheet budget
// at minReanalysisFrameGridFPS or faster.
func frameGridEligible(duration time.Duration, opts FrameGridOptions) bool {
	if duration <= 0 {
		return false
	}
	return resolveFrameGridOptionsForDuration(duration, opts).FPS >= minReanalysisFrameGridFPS-1e-9
}

// formatFrameTimestamp formats a duration as HH:MM:SS.mmm (e.g. "00:10:24.250")
// for burning into the top-left corner of each frame tile.
func formatFrameTimestamp(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalMillis := int64(d.Round(time.Millisecond) / time.Millisecond)
	millis := totalMillis % 1000
	totalSeconds := totalMillis / 1000
	seconds := totalSeconds % 60
	totalMinutes := totalSeconds / 60
	minutes := totalMinutes % 60
	hours := totalMinutes / 60
	return fmt.Sprintf("%02d:%02d:%02d.%03d", hours, minutes, seconds, millis)
}

// formatFrameSecondsTimestamp formats a duration as decimal seconds (e.g. "124.25s")
// for prompts that require absolute media seconds (such as activity:review).
func formatFrameSecondsTimestamp(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

func formatFrameBadgeTimestamp(d time.Duration, opts FrameGridOptions) string {
	if opts.FormatSecondsBadge {
		return formatFrameSecondsTimestamp(d)
	}
	return formatFrameTimestamp(d)
}

func formatFFmpegSeconds(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return fmt.Sprintf("%.3f", d.Seconds())
}

// FrameGridImageBytes extracts the raw image byte slices from a slice of FrameGridSheet
// for passing to GeminiClient.AnalyzeFrameGridsWithModel.
func FrameGridImageBytes(sheets []FrameGridSheet) [][]byte {
	if len(sheets) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(sheets))
	for _, s := range sheets {
		if len(s.ImageBytes) > 0 {
			out = append(out, s.ImageBytes)
		}
	}
	return out
}

// GenerateFrameGrids extracts frames from videoPath over [start, end) at opts.FPS,
// burns the exact media timestamp (HH:MM:SS.mmm) into the top-left corner of each
// frame, and tiles them into one or more Cols x Rows contact-sheet JPEG images.
// If the interval produces more than Cols*Rows frames (default 32 frames / 8s at 4 FPS),
// multiple sheets are returned in chronological order.
func GenerateFrameGrids(ctx context.Context, videoPath string, start, end time.Duration, opts FrameGridOptions) ([]FrameGridSheet, error) {
	if strings.TrimSpace(videoPath) == "" {
		return nil, errors.New("video path is required")
	}
	if start < 0 || end <= start {
		return nil, fmt.Errorf("invalid frame grid interval: start=%s end=%s", start, end)
	}
	duration := end - start
	opts = resolveFrameGridOptionsForDuration(duration, opts)

	tmpDir, err := createTempDir("frame-grid")
	if err != nil {
		return nil, fmt.Errorf("create frame grid temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	framePattern := filepath.Join(tmpDir, "frame_%05d.jpg")
	if _, err := runMediaExec(ctx, "frame_grid_ffmpeg", func(execCtx context.Context) error {
		// A fractional-rate source frame can straddle the end and produce
		// one extra tile. Ignore floating-point noise at whole frame counts.
		frameLimit := max(1, int(math.Ceil(duration.Seconds()*opts.FPS-1e-9)))
		// Anchor the first decoded frame at zero after a seek. Rounding source
		// PTS up selects the frame at each badge time instead of mid-period.
		args := []string{
			"-ss", formatFFmpegSeconds(start),
			"-t", formatFFmpegSeconds(duration),
			"-i", videoPath,
			"-vf", fmt.Sprintf("setpts=PTS-STARTPTS,fps=%.9f:round=up,scale=%d:-2", opts.FPS, opts.TileWidth),
			"-frames:v", fmt.Sprint(frameLimit),
			"-q:v", "2",
		}
		if mediaThreadsLimited(execCtx) {
			args = append(args, "-threads", "1")
		}
		args = append(args, framePattern)
		args = append([]string{"-v", "error"}, limitMediaCommandThreads(execCtx, args)...)
		cmd := exec.CommandContext(execCtx, "ffmpeg", args...)
		if output, runErr := cmd.CombinedOutput(); runErr != nil {
			return fmt.Errorf("ffmpeg frame extraction failed: %s: %w", strings.TrimSpace(string(output)), runErr)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("read extracted frames dir: %w", err)
	}
	var frameFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "frame_") && strings.HasSuffix(entry.Name(), ".jpg") {
			frameFiles = append(frameFiles, filepath.Join(tmpDir, entry.Name()))
		}
	}
	sort.Strings(frameFiles)
	if len(frameFiles) == 0 {
		return nil, errors.New("ffmpeg frame extraction produced no frames")
	}

	frames := make([]image.Image, 0, len(frameFiles))
	for _, file := range frameFiles {
		raw, readErr := os.ReadFile(file)
		if readErr != nil {
			return nil, fmt.Errorf("read extracted frame %s: %w", filepath.Base(file), readErr)
		}
		img, decErr := jpeg.Decode(bytes.NewReader(raw))
		if decErr != nil {
			return nil, fmt.Errorf("decode extracted frame %s: %w", filepath.Base(file), decErr)
		}
		frames = append(frames, img)
	}

	baseOffset := start
	if opts.TimestampOffset != nil {
		baseOffset = *opts.TimestampOffset
	}
	return composeFrameGridImages(frames, baseOffset, duration, opts)
}

type frameGridTile struct {
	img image.Image
	ts  time.Duration
}

const (
	isolatedBlackPixelChannelMax = 16
	isolatedBlackPixelLumaMax    = 13
	isolatedBlackMinPixelRatio   = 98 // matches ffmpeg blackdetect pic_th=0.98
)

func isPureBlackFrame(img image.Image) bool {
	if img == nil {
		return false
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return false
	}
	stepX := max(1, w/32)
	stepY := max(1, h/32)
	var total, black int
	for y := bounds.Min.Y; y < bounds.Max.Y; y += stepY {
		for x := bounds.Min.X; x < bounds.Max.X; x += stepX {
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r, g, b := uint8(r16>>8), uint8(g16>>8), uint8(b16>>8)
			luma, _, _ := color.RGBToYCbCr(r, g, b)
			total++
			if r <= isolatedBlackPixelChannelMax &&
				g <= isolatedBlackPixelChannelMax &&
				b <= isolatedBlackPixelChannelMax &&
				luma <= isolatedBlackPixelLumaMax {
				black++
			}
		}
	}
	return total > 0 && black*100 >= total*isolatedBlackMinPixelRatio
}

func filterIsolatedBlackFrames(tiles []frameGridTile) ([]frameGridTile, int) {
	if len(tiles) < 3 {
		return tiles, 0
	}
	isBlack := make([]bool, len(tiles))
	for i, tile := range tiles {
		isBlack[i] = isPureBlackFrame(tile.img)
	}
	kept := make([]frameGridTile, 0, len(tiles))
	dropped := 0
	for i, tile := range tiles {
		if i > 0 && i+1 < len(tiles) && isBlack[i] && !isBlack[i-1] && !isBlack[i+1] {
			dropped++
			continue
		}
		kept = append(kept, tile)
	}
	return kept, dropped
}

// composeFrameGridImages stamps HH:MM:SS.mmm onto each frame and tiles them into
// one or more Cols x Rows contact sheets.
func composeFrameGridImages(frames []image.Image, baseOffset, totalDuration time.Duration, opts FrameGridOptions) ([]FrameGridSheet, error) {
	if len(frames) == 0 {
		return nil, errors.New("no frames to compose")
	}
	opts = normalizeFrameGridOptions(opts)

	firstBounds := frames[0].Bounds()
	tileW := firstBounds.Dx()
	tileH := firstBounds.Dy()
	if tileW <= 0 || tileH <= 0 {
		return nil, errors.New("invalid frame dimensions")
	}

	framesPerSheet := opts.Cols * opts.Rows
	maxFrames := framesPerSheet * opts.MaxSheets
	if maxFrames > 0 && len(frames) > maxFrames {
		sampled := make([]image.Image, maxFrames)
		for i := 0; i < maxFrames; i++ {
			srcIdx := i * len(frames) / maxFrames
			sampled[i] = frames[srcIdx]
		}
		frames = sampled
		if totalDuration > 0 {
			opts.FPS = float64(maxFrames) / totalDuration.Seconds()
		}
	}

	tiles := make([]frameGridTile, len(frames))
	for i, frame := range frames {
		frameOffset := time.Duration(math.Round(float64(i) * float64(time.Second) / opts.FPS))
		tiles[i] = frameGridTile{
			img: frame,
			ts:  baseOffset + frameOffset,
		}
	}
	droppedFrames := 0
	if opts.FilterIsolatedBlackFrames {
		tiles, droppedFrames = filterIsolatedBlackFrames(tiles)
	}

	numSheets := (len(tiles) + framesPerSheet - 1) / framesPerSheet
	sheets := make([]FrameGridSheet, 0, numSheets)
	frameStep := time.Duration(math.Round(float64(time.Second) / opts.FPS))
	maxEnd := baseOffset + totalDuration

	for sheetIdx := 0; sheetIdx < numSheets; sheetIdx++ {
		batchStart := sheetIdx * framesPerSheet
		batchEnd := batchStart + framesPerSheet
		if batchEnd > len(tiles) {
			batchEnd = len(tiles)
		}
		batch := tiles[batchStart:batchEnd]
		activeRows := (len(batch) + opts.Cols - 1) / opts.Cols

		canvasW := opts.Cols*tileW + (opts.Cols-1)*defaultFrameGridBorderPx
		canvasH := activeRows*tileH + (activeRows-1)*defaultFrameGridBorderPx
		canvas := image.NewRGBA(image.Rect(0, 0, canvasW, canvasH))
		draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.RGBA{R: 0, G: 0, B: 0, A: 255}}, image.Point{}, draw.Src)

		sheetStart := batch[0].ts
		sheetEnd := batch[len(batch)-1].ts + frameStep
		if totalDuration > 0 && sheetEnd > maxEnd {
			sheetEnd = maxEnd
		}
		for i, tile := range batch {
			col := i % opts.Cols
			row := i / opts.Cols
			x0 := col * (tileW + defaultFrameGridBorderPx)
			y0 := row * (tileH + defaultFrameGridBorderPx)
			cellRect := image.Rect(x0, y0, x0+tileW, y0+tileH)

			draw.Draw(canvas, cellRect, tile.img, tile.img.Bounds().Min, draw.Src)
			drawFrameTimestampBadge(canvas, cellRect, formatFrameBadgeTimestamp(tile.ts, opts))
		}

		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: opts.JPEGQuality}); err != nil {
			return nil, fmt.Errorf("encode frame grid sheet %d: %w", sheetIdx, err)
		}

		sheetDropped := 0
		if sheetIdx == 0 {
			sheetDropped = droppedFrames
		}
		sheets = append(sheets, FrameGridSheet{
			ImageBytes:    buf.Bytes(),
			MIMEType:      "image/jpeg",
			Start:         sheetStart,
			End:           sheetEnd,
			FrameCount:    len(batch),
			DroppedFrames: sheetDropped,
			Cols:          opts.Cols,
			Rows:          activeRows,
		})
	}

	return sheets, nil
}

// drawFrameTimestampBadge renders a dark semi-transparent pill and white bold
// monospace timestamp text (HH:MM:SS.mmm) in the top-left corner of cellRect.
func drawFrameTimestampBadge(canvas *image.RGBA, cellRect image.Rectangle, label string) {
	face := inconsolata.Bold8x16
	const (
		charW  = 8
		charH  = 16
		margin = 2
		padX   = 4
		padY   = 2
	)
	textW := len(label) * charW
	boxW := textW + padX*2
	boxH := charH + padY*2

	bx0 := cellRect.Min.X + margin
	by0 := cellRect.Min.Y + margin
	bx1 := bx0 + boxW
	by1 := by0 + boxH
	if bx1 > cellRect.Max.X {
		bx1 = cellRect.Max.X
	}
	if by1 > cellRect.Max.Y {
		by1 = cellRect.Max.Y
	}

	badgeBg := image.NewUniform(color.RGBA{R: 0, G: 0, B: 0, A: 175})
	draw.Draw(canvas, image.Rect(bx0, by0, bx1, by1), badgeBg, image.Point{}, draw.Over)

	d := &font.Drawer{
		Dst:  canvas,
		Src:  image.NewUniform(color.RGBA{R: 255, G: 255, B: 255, A: 255}),
		Face: face,
		Dot:  fixed.P(bx0+padX, by0+padY+face.Ascent),
	}
	d.DrawString(label)
}

func buildFrameGridPromptContext(sheets []FrameGridSheet, opts FrameGridOptions) string {
	opts = normalizeFrameGridOptions(opts)
	if len(sheets) == 0 {
		return ""
	}
	totalFrames := 0
	totalDropped := 0
	for _, s := range sheets {
		totalFrames += s.FrameCount
		totalDropped += s.DroppedFrames
	}
	stepDesc := fmt.Sprintf("%.0fms step", 1000.0/opts.FPS)
	spacingNote := ""
	if totalDropped > 0 {
		stepDesc = fmt.Sprintf("nominal %.0fms step; %d isolated black transition frame(s) omitted", 1000.0/opts.FPS, totalDropped)
		spacingNote = " Do not assume uniform step spacing between adjacent tiles—use each tile's stamped timestamp directly."
	}
	if opts.FormatSecondsBadge {
		startLabel := formatFrameSecondsTimestamp(sheets[0].Start)
		endLabel := formatFrameSecondsTimestamp(sheets[len(sheets)-1].End)
		timeBasis := "absolute media seconds (e.g., 124.25s)"
		if opts.TimestampOffset != nil && *opts.TimestampOffset == 0 {
			timeBasis = "chunk-relative seconds (e.g., 0.00s, 4.50s)"
		}
		return fmt.Sprintf(
			"\n\n[Frame Grid (Contact Sheet) Input]\n"+
				"- %d attached image(s) tile %d frames sampled over %s ~ %s at %.2g FPS (%s), arranged %d cols x up to %d rows (left-to-right, top-to-bottom).\n"+
				"- Read the top-left %s stamp on each tile directly for start_secs, end_secs, and rep counts.%s",
			len(sheets), totalFrames, startLabel, endLabel, opts.FPS, stepDesc, opts.Cols, opts.Rows, timeBasis, spacingNote,
		)
	}
	startLabel := formatFrameTimestamp(sheets[0].Start)
	endLabel := formatFrameTimestamp(sheets[len(sheets)-1].End)
	return fmt.Sprintf(
		"\n\n[Frame Grid (Contact Sheet) Input]\n"+
			"- %d attached image(s) tile %d frames sampled over %s ~ %s at %.2g FPS (%s), arranged %d cols x up to %d rows (left-to-right, top-to-bottom).\n"+
			"- Read the top-left HH:MM:SS.mmm timestamp stamp on each tile directly for event timestamps and rep counts.%s",
		len(sheets), totalFrames, startLabel, endLabel, opts.FPS, stepDesc, opts.Cols, opts.Rows, spacingNote,
	)
}

// ExtractFrameGridsForInterval acquires the shared media CPU slot, then starts
// the 60s extraction timeout only after slot wait completes so capacity contention
// never triggers false frame-extraction timeouts.
func ExtractFrameGridsForInterval(
	ctx context.Context,
	videoPath string,
	start, end time.Duration,
	opts FrameGridOptions,
) ([]FrameGridSheet, time.Duration, time.Duration, error) {
	if !frameGridEligible(end-start, opts) {
		return nil, 0, 0, errFrameGridIntervalTooLong
	}
	opts = resolveFrameGridOptionsForDuration(end-start, opts)
	var (
		sheets     []FrameGridSheet
		extractDur time.Duration
	)
	slotWait, err := runMediaExec(ctx, "frame_grid_extract", func(execCtx context.Context) error {
		extractStart := time.Now()
		extractCtx, cancel := context.WithTimeout(execCtx, frameGridExtractTimeout)
		defer cancel()
		var runErr error
		sheets, runErr = GenerateFrameGrids(extractCtx, videoPath, start, end, opts)
		extractDur = time.Since(extractStart)
		return runErr
	})
	if err != nil {
		return nil, slotWait, extractDur, err
	}
	return sheets, slotWait, extractDur, nil
}

func buildPreparedFrameGridPayload(sheets []FrameGridSheet, prompt string, opts FrameGridOptions) ([][]byte, string) {
	opts = normalizeFrameGridOptions(opts)
	images := FrameGridImageBytes(sheets)
	fullPrompt := prompt + buildFrameGridPromptContext(sheets, opts)
	if len(opts.ReferenceImages) > 0 {
		images = append(images, opts.ReferenceImages...)
		fullPrompt += fmt.Sprintf("\n- Last %d attached image(s) are target-tracking reference frames (green box, TARGET label), not contact sheets.", len(opts.ReferenceImages))
	}
	return images, fullPrompt
}

func isOpenAIModelName(model string) bool {
	norm := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(norm, "gpt-") ||
		strings.Contains(norm, "luna") ||
		strings.Contains(norm, "sol") ||
		strings.Contains(norm, "astra")
}

func (w *Worker) effectiveOpenAIFrameGridPrimaryTimeout() time.Duration {
	if w != nil && w.openAIFrameGridPrimaryTimeout > 0 {
		return w.openAIFrameGridPrimaryTimeout
	}
	return defaultOpenAIFrameGridPrimaryTimeout
}

// openAIPrimaryCallContext bounds an OpenAI primary Frame-Grid call when a Gemini
// fallback client is available so a slow or hanging OpenAI request leaves time
// for fallback within the caller's deadline.
func openAIPrimaryCallContext(ctx context.Context, hasFallback bool, maxPrimary time.Duration) (context.Context, context.CancelFunc) {
	if !hasFallback || maxPrimary <= 0 {
		return ctx, func() {}
	}
	timeout := maxPrimary
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx, func() {}
		}
		if half := remaining / 2; half < timeout {
			timeout = half
		}
	}
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func openAIFallbackUsageFields(usage *gemini.TokenUsage) []zap.Field {
	if usage == nil {
		return nil
	}
	fields := []zap.Field{
		zap.Int32("prompt_tokens", usage.PromptTokens),
		zap.Int32("candidate_tokens", usage.CandidateTokens),
		zap.Int32("total_tokens", usage.TotalTokens),
	}
	if usage.Details != nil && usage.Details.Thinking != nil {
		fields = append(fields, zap.Int64("thinking_tokens", *usage.Details.Thinking))
	}
	return fields
}

func splitPreparedFrameGridPrompts(
	sheets []FrameGridSheet,
	prompt string,
	opts FrameGridOptions,
) (images [][]byte, devPrompt, userPrompt, fullPrompt string) {
	devPrompt = strings.TrimSpace(opts.DeveloperPrompt)
	if devPrompt == "" {
		images, fullPrompt = buildPreparedFrameGridPayload(sheets, prompt, opts)
		return images, "", fullPrompt, fullPrompt
	}
	if strings.HasPrefix(prompt, opts.DeveloperPrompt) {
		dyn := strings.TrimPrefix(prompt, opts.DeveloperPrompt)
		images, rawUser := buildPreparedFrameGridPayload(sheets, dyn, opts)
		userPrompt = strings.TrimLeft(rawUser, "\n")
		fullPrompt = opts.DeveloperPrompt + rawUser
		return images, devPrompt, userPrompt, fullPrompt
	}
	images, rawUser := buildPreparedFrameGridPayload(sheets, prompt, opts)
	userPrompt = strings.TrimLeft(rawUser, "\n")
	if userPrompt != "" {
		fullPrompt = devPrompt + "\n\n" + userPrompt
	} else {
		fullPrompt = devPrompt
	}
	return images, devPrompt, userPrompt, fullPrompt
}

// AnalyzePreparedFrameGrids runs OpenAI or Gemini inference on pre-extracted contact
// sheets and optional tracking reference images without touching FFmpeg or disk.
func (w *Worker) AnalyzePreparedFrameGrids(
	ctx context.Context,
	sheets []FrameGridSheet,
	prompt, model string,
	opts FrameGridOptions,
) (string, *gemini.TokenUsage, error) {
	if w == nil {
		return "", nil, errors.New("worker is nil")
	}
	opts = normalizeFrameGridOptions(opts)
	images, devPrompt, userPrompt, fullPrompt := splitPreparedFrameGridPrompts(sheets, prompt, opts)

	useOpenAI := opts.Task != "" && w.useOpenAIFrameGridForTask(opts.Task)
	if opts.PreferOpenAI != nil {
		useOpenAI = *opts.PreferOpenAI && w.OpenAIClient != nil
	}

	if useOpenAI {
		oaModel := w.openAIFrameGridModel()
		if isOpenAIModelName(model) {
			oaModel = strings.TrimSpace(model)
		}
		maxOut := gemini.MaxOutputTokensFromContext(ctx)
		effort := w.openAIFrameGridReasoningEffort()
		oaStart := time.Now()
		oaCtx, oaCancel := openAIPrimaryCallContext(ctx, w.GeminiClient != nil, w.effectiveOpenAIFrameGridPrimaryTimeout())
		text, usage, err := w.OpenAIClient.AnalyzeFrameGrids(oaCtx, images, "image/jpeg", userPrompt, openai.FrameGridOptions{
			Model:           oaModel,
			ReasoningEffort: effort,
			ImageDetail:     "high",
			ResponseSchema:  gemini.ResponseSchemaFromContext(ctx),
			SchemaName:      opts.SchemaName,
			MaxOutputTokens: maxOut,
			PromptCacheKey:  opts.PromptCacheKey,
			DeveloperPrompt: devPrompt,
		})
		oaCancel()
		if err == nil {
			return text, usage, nil
		}
		if ctx.Err() != nil || errors.Is(err, db.ErrSessionWorkCancelled) || w.GeminiClient == nil {
			return text, usage, err
		}
		if opts.OnFallbackUsage != nil && usage != nil {
			opts.OnFallbackUsage(usage)
		}
		if w.logger != nil {
			fields := []zap.Field{
				zap.String("task", opts.Task),
				zap.String("openai_model", oaModel),
				zap.String("schema_name", opts.SchemaName),
				zap.String("reasoning_effort", effort),
				zap.Int32("max_output_tokens", maxOut),
				zap.Int64("elapsed_ms", time.Since(oaStart).Milliseconds()),
			}
			fields = append(fields, openAIFallbackUsageFields(usage)...)
			fields = append(fields, zap.Error(err))
			w.logger.Warn("OpenAI frame grid analysis failed, falling back to Gemini", fields...)
		}
	}

	if w.GeminiClient == nil {
		return "", nil, errors.New("gemini client is nil")
	}
	geminiModel := strings.TrimSpace(model)
	if isOpenAIModelName(geminiModel) {
		geminiModel = w.GeminiClient.Model()
	}
	callCtx := ctx
	if strings.TrimSpace(opts.ThinkingLevel) != "" {
		callCtx = gemini.WithThinkingLevel(ctx, opts.ThinkingLevel)
	}
	return w.GeminiClient.AnalyzeFrameGridsWithModel(callCtx, images, "image/jpeg", fullPrompt, geminiModel)
}

// AnalyzeVideoIntervalWithFrameGrids extracts contact-sheet frame grids from a
// local video file over [start, end] and runs reanalysis via GeminiClient.AnalyzeFrameGridsWithModel.
func (w *Worker) AnalyzeVideoIntervalWithFrameGrids(
	ctx context.Context,
	videoPath string,
	start, end time.Duration,
	prompt, model string,
	opts FrameGridOptions,
) (string, []FrameGridSheet, *gemini.TokenUsage, error) {
	if w == nil {
		return "", nil, nil, errors.New("worker is nil")
	}
	resolvedOpts := resolveFrameGridOptionsForDuration(end-start, opts)
	sheets, _, _, err := ExtractFrameGridsForInterval(withWorkerMediaRuntime(ctx, w), videoPath, start, end, resolvedOpts)
	if err != nil {
		return "", nil, nil, err
	}
	analysis, usage, err := w.AnalyzePreparedFrameGrids(ctx, sheets, prompt, model, resolvedOpts)
	if err != nil {
		return "", sheets, usage, err
	}
	return analysis, sheets, usage, nil
}
