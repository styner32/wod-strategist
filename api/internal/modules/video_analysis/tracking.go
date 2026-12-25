package video_analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/movement"
	"github.com/wod-strategist/api/internal/storage"
	"go.uber.org/zap"
	"golang.org/x/image/font"
	"golang.org/x/image/font/inconsolata"
	"golang.org/x/image/math/fixed"
	"gorm.io/gorm"
)

// Two-channel contract. Observers may receive the Tracking channel — who the
// target is, where they are, what they were doing — so one person is followed
// continuously. The Assessment channel (form/ROM/tempo observations, counts,
// coaching text, fatigue, scores) is never handed forward: movement quality is
// judged from the current window only, so a later breakdown is not excused by
// earlier work.

const (
	TrackingMinConfidence        = 0.7
	trackingMaxBoxes             = 3
	trackingFallbackWindowSecs   = 60.0
	trackingCaptureToleranceSecs = 0.5
	trackingReferenceMaxWidth    = 512
	trackingMinBoxHeight         = 80.0
	trackingMinBoxWidth          = 40.0
	trackingMinBoxArea           = 8000.0
)

// TrackingOutputPrompt asks the chunk observer to report who and where the target is in the target_person field.
const TrackingOutputPrompt = `

## Target Person Identification & Tracking (target_person)
- Populate target_person whenever target appears in video (regardless of has_exercise).
- Example JSON: {"matched_cues":[],"ambiguous":false,"confidence":0.9,"boxes":[{"t":0.5,"box_2d":[120,400,980,620]},{"t":5.0,"box_2d":[120,410,980,630]},{"t":9.0,"box_2d":[130,415,980,635]}],"frame_region":"center","station":"rower"}
- matched_cues: list ONLY appearance cues directly visible in this clip ([] if none provided or none confirmed).
- ambiguous: true if multiple candidates match or identity is uncertain; otherwise false.
- confidence: 0.0-1.0 certainty of a single target; use 0.85-0.95 when 1 clear person matches attached TARGET frame or leads main foreground/center workout even without cues; use <= 0.5 only when target cannot be identified.
- boxes: 1-3 bounding boxes near clip start, mid, end when target is visible; t = clip-relative seconds (e.g., 0.5, 5.0, 9.0), box_2d = full-body [ymin, xmin, ymax, xmax] in 0-1000 normalized coordinates.
- frame_region: "left", "center", or "right" (null if target is absent or unlocatable).
- station: equipment or area in use (e.g., rower, barbell, dumbbell, box, pull-up bar, floor; "" if unknown).
- Keep boxes on the same target even when inverted (Handstand Push-up) or prone on floor (Burpee, Push-up); NEVER move boxes to resting bystanders near edges.
- If target is absent or uncertain -> ambiguous: true, confidence: <= 0.5, boxes: [], frame_region: null, station: ""; never box another person.`

// TrackingBox is the target's box at chunk-local second T, in Gemini's
// normalized [ymin, xmin, ymax, xmax] 0..1000 format (resolution independent).
type TrackingBox struct {
	T   float64   `json:"t"`
	Box []float64 `json:"box_2d"`
}

// TargetPersonOutput is the parsed target_person JSON block persisted on chunks.
type TargetPersonOutput struct {
	MatchedCues    []string      `json:"matched_cues"`
	Ambiguous      bool          `json:"ambiguous"`
	Confidence     float64       `json:"confidence"`
	Boxes          []TrackingBox `json:"boxes,omitempty"`
	FrameRegion    string        `json:"frame_region,omitempty"`
	Station        string        `json:"station,omitempty"`
	ReferenceImage string        `json:"reference_image,omitempty"`
}

// TrackingHandoff is the whitelisted Tracking channel forwarded to subsequent chunks.
type TrackingHandoff struct {
	MatchedCues   []string `json:"matched_cues,omitempty"`
	FrameRegion   string   `json:"frame_region,omitempty"`
	Station       string   `json:"station,omitempty"`
	ActivityState string   `json:"activity_state,omitempty"`
	MovementHint  string   `json:"movement_hint,omitempty"`
}

func (h TrackingHandoff) empty() bool {
	return len(h.MatchedCues) == 0 && h.FrameRegion == "" && h.Station == "" && h.ActivityState == "" && h.MovementHint == ""
}

// TrackingInputParams holds inputs required to load prior tracking context for a chunk.
type TrackingInputParams struct {
	WorkoutType  string
	CaptureStart float64
}

// TrackingContext contains the pure selection result across prior completed chunks.
type TrackingContext struct {
	Handoff      TrackingHandoff
	RecentObject string
	AnchorObject string
}

type ChunkActivityClass int

const (
	ChunkUnclassified ChunkActivityClass = iota
	ChunkActive
	ChunkExplicitRest
)

type ChunkMovementEvidence struct {
	activityState  string
	targetState    string
	hasDoc         bool
	anyEvents      bool
	hasUnassessed  bool
	CompleteCycles map[string]int
	topMovement    string
}

func validTrackingBoxes(in []TrackingBox) []TrackingBox {
	out := []TrackingBox{}
	for _, b := range in {
		if math.IsNaN(b.T) || math.IsInf(b.T, 0) || b.T < 0 || len(b.Box) != 4 {
			continue
		}
		ok := true
		for _, v := range b.Box {
			if math.IsNaN(v) || v < 0 || v > 1000 {
				ok = false
			}
		}
		if !ok || b.Box[0] >= b.Box[2] || b.Box[1] >= b.Box[3] {
			continue
		}
		out = append(out, TrackingBox{T: b.T, Box: append([]float64(nil), b.Box...)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].T < out[j].T })
	if len(out) > trackingMaxBoxes {
		out = out[:trackingMaxBoxes]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func SanitizeTrackingLabel(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "`", ""))
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40])
	}
	return s
}

func ParseStoredTargetPerson(raw string) (TargetPersonOutput, bool) {
	var tp TargetPersonOutput
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &tp) != nil {
		return tp, false
	}
	return tp, true
}

func IsConcreteMovement(m string) bool {
	trimmed := strings.TrimSpace(m)
	return trimmed != "" && !strings.EqualFold(trimmed, "unknown")
}

func isRecoveryWorkoutType(wt string) bool {
	switch strings.ToLower(strings.TrimSpace(wt)) {
	case "warmup", "cooldown":
		return true
	default:
		return false
	}
}

func IsWalkingActivity(val string) bool {
	norm := strings.ToLower(strings.TrimSpace(val))
	return norm == "walk" || norm == "walking"
}

func IsExplicitNonExerciseActivity(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.NewReplacer("_", " ", "-", " ", "/", " ", "[", " ", "]", " ").Replace(normalized)
	normalized = strings.Join(strings.Fields(normalized), " ")
	switch normalized {
	case "walk", "walking", "rest", "setup", "rest setup", "recovery", "not exercise", "no exercise", "noexercise":
		return true
	default:
		return false
	}
}

func ReadChunkMovementEvidence(chunk db.ChunkAnalysisResult) ChunkMovementEvidence {
	out := ChunkMovementEvidence{CompleteCycles: map[string]int{}}
	if len(chunk.MovementObservations) == 0 {
		return out
	}
	var doc activity.Observations
	if json.Unmarshal(chunk.MovementObservations, &doc) != nil || doc.Version != activity.Version {
		return out
	}
	out.hasDoc = true
	out.activityState = strings.ToLower(strings.TrimSpace(doc.ActivityState))
	out.targetState = strings.ToLower(strings.TrimSpace(doc.TargetState))
	best := 0
	for _, e := range doc.Events {
		out.anyEvents = true
		name := activity.CanonicalMovement(e.Movement)
		if name == "" {
			name = strings.TrimSpace(e.Movement)
		}
		if name == "" || IsNonExerciseMovement(name) {
			continue
		}
		if e.Complete {
			out.CompleteCycles[name]++
		}
		if out.CompleteCycles[name] > best {
			best, out.topMovement = out.CompleteCycles[name], name
		} else if out.topMovement == "" {
			out.topMovement = name
		}
	}
	for _, gap := range doc.Unassessed {
		reason := strings.ToLower(strings.TrimSpace(gap.Reason))
		if reason != "target_not_visible" {
			out.hasUnassessed = true
		}
		if reason == "incomplete_cycle" {
			out.anyEvents = true
		}
		if out.topMovement == "" && strings.TrimSpace(gap.Movement) != "" && !IsNonExerciseMovement(gap.Movement) {
			name := activity.CanonicalMovement(gap.Movement)
			if name == "" {
				name = strings.TrimSpace(gap.Movement)
			}
			out.topMovement = name
		}
	}
	return out
}

func ClassifyChunkActivity(chunk db.ChunkAnalysisResult, workoutType string) (ChunkActivityClass, string) {
	mv := strings.TrimSpace(chunk.ExerciseType)
	var signals struct {
		Movement      string `json:"movement"`
		ActivityState string `json:"activity_state"`
	}
	_ = json.Unmarshal([]byte(chunk.ObservedSignals), &signals)
	evidence := ReadChunkMovementEvidence(chunk)

	if isRecoveryWorkoutType(workoutType) {
		if IsWalkingActivity(mv) || IsWalkingActivity(signals.ActivityState) {
			return ChunkExplicitRest, ""
		}
		if mv == "" {
			mv = "Mobility"
		}
		return ChunkActive, mv
	}

	label := func() string {
		if mv != "" && !IsNonExerciseMovement(mv) {
			return mv
		}
		if evidence.topMovement != "" {
			return evidence.topMovement
		}
		if m := strings.TrimSpace(signals.Movement); m != "" && !IsNonExerciseMovement(m) {
			return m
		}
		return "Unknown"
	}

	if evidence.anyEvents {
		return ChunkActive, label()
	}
	if IsExplicitNonExerciseActivity(signals.ActivityState) ||
		(mv != "" && IsNonExerciseMovement(mv) && !strings.EqualFold(mv, "unknown")) ||
		(evidence.hasDoc && evidence.targetState == "identified" && evidence.activityState == "rest" && !evidence.hasUnassessed) {
		return ChunkExplicitRest, ""
	}
	if mv != "" {
		return ChunkActive, label()
	}
	if strings.EqualFold(signals.ActivityState, "exercise") ||
		(strings.EqualFold(signals.ActivityState, "unknown") && !(evidence.hasDoc && evidence.targetState == "not_visible")) ||
		evidence.activityState == "exercise" ||
		(evidence.hasDoc && evidence.targetState == "identified" && evidence.hasUnassessed) ||
		(evidence.hasDoc && evidence.activityState == "unknown" && evidence.targetState != "not_visible" && evidence.targetState != "") {
		return ChunkActive, label()
	}
	return ChunkUnclassified, ""
}

func buildTrackingHandoff(prev db.ChunkAnalysisResult, workoutType string) TrackingHandoff {
	h := TrackingHandoff{}
	if tp, ok := ParseStoredTargetPerson(prev.TargetCues); ok && !tp.Ambiguous && prev.TargetConfidence >= TrackingMinConfidence {
		for _, cue := range tp.MatchedCues {
			if c := SanitizeTrackingLabel(cue); c != "" {
				h.MatchedCues = append(h.MatchedCues, c)
			}
		}
		h.FrameRegion = SanitizeTrackingLabel(tp.FrameRegion)
		h.Station = SanitizeTrackingLabel(tp.Station)
	}
	class, detectedMovement := ClassifyChunkActivity(prev, workoutType)
	if class == ChunkActive {
		h.ActivityState = "exercise"
		if IsConcreteMovement(detectedMovement) {
			h.MovementHint = SanitizeTrackingLabel(detectedMovement)
		}
	}
	if movement.IsTraveling(detectedMovement) || movement.IsTraveling(prev.ExerciseType) {
		h.FrameRegion = ""
		if h.Station != "" || len(h.MatchedCues) > 0 {
			h.Station = "moving"
		}
	}
	return h
}

func selectTrackingContext(rows []db.ChunkAnalysisResult, workoutType string, captureStart float64) TrackingContext {
	var previous *db.ChunkAnalysisResult
	for i := range rows {
		if rows[i].EndSecs != nil && math.Abs(*rows[i].EndSecs-captureStart) <= trackingCaptureToleranceSecs {
			previous = &rows[i]
		}
	}
	var handoff TrackingHandoff
	if previous != nil {
		handoff = buildTrackingHandoff(*previous, workoutType)
	}

	recentActiveObject, recentFallbackObject := "", ""
	anchorActiveObject, anchorFallbackObject := "", ""
	for i := range rows {
		end := rows[i].EndSecs
		recent := end != nil && *end <= captureStart+trackingCaptureToleranceSecs && *end >= captureStart-trackingFallbackWindowSecs
		// Once the first active anchor is known, only recent rows can affect the choice.
		if anchorActiveObject != "" && !recent {
			continue
		}
		tp, ok := ParseStoredTargetPerson(rows[i].TargetCues)
		if !ok || tp.ReferenceImage == "" {
			continue
		}
		class, _ := ClassifyChunkActivity(rows[i], workoutType)
		isActive := class == ChunkActive
		if anchorFallbackObject == "" {
			anchorFallbackObject = tp.ReferenceImage
		}
		if isActive && anchorActiveObject == "" {
			anchorActiveObject = tp.ReferenceImage
		}
		if recent {
			recentFallbackObject = tp.ReferenceImage
			if isActive {
				recentActiveObject = tp.ReferenceImage
			}
		}
	}

	anchorObject := anchorActiveObject
	if anchorObject == "" {
		anchorObject = anchorFallbackObject
	}
	recentObject := recentActiveObject
	if recentObject == "" {
		recentObject = recentFallbackObject
	}
	if anchorObject == recentObject {
		anchorObject = ""
	}
	return TrackingContext{
		Handoff:      handoff,
		RecentObject: recentObject,
		AnchorObject: anchorObject,
	}
}

func buildTrackingInputPrompt(h TrackingHandoff, hasPrevious, hasAnchor bool) string {
	if h.empty() && !hasPrevious && !hasAnchor {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Target Person Tracking Context (Reference Only, Not Proof)\n")
	index := 1
	if hasPrevious {
		fmt.Fprintf(&b, "- Reference image %d: previous-chunk still frame with target marked by a green box and TARGET label.\n", index)
		index++
	}
	if hasAnchor {
		fmt.Fprintf(&b, "- Reference image %d: session-anchor still frame with target marked by a green box and TARGET label.\n", index)
	}
	if !h.empty() {
		raw, _ := json.Marshal(h)
		fmt.Fprintf(&b, "- Previous chunk tracking summary: %s\n", raw)
	}
	b.WriteString("- Use this context and still reference images strictly to identify WHO the target person is; never use still pose or bar position as rest evidence.\n")
	b.WriteString("- Decide current exercise/rest and rep counts solely from motion across the current clip frames; if reference conflicts with current video, follow current video.\n")
	if h.Station == "moving" || movement.IsTraveling(h.MovementHint) {
		b.WriteString("- Prior segment involved a traveling movement (not a fixed station): target may move across frame, turn around, or exit/re-enter. If occluded by foreground athletes/walkers, NEVER switch target to bystanders standing near prior position or nearby gear; mark ambiguous: true or not_visible if key cues are occluded.\n")
	}
	b.WriteString("- If the marked target does not appear in the current clip, report not_visible rather than substituting someone else.\n")
	b.WriteString("- Record form, ROM, and tempo strictly from current video; never use prior segments or cumulative work as a cause or excuse.\n")
	return b.String()
}

func trackingReferenceObject(profileID uint, sessionID string, chunkID uint) string {
	return fmt.Sprintf("videos/%d/%s/tracking/%d.jpg", profileID, sessionID, chunkID)
}

func usableTrackingReferenceBox(b TrackingBox) bool {
	if len(b.Box) != 4 {
		return false
	}
	h := b.Box[2] - b.Box[0]
	w := b.Box[3] - b.Box[1]
	return h >= trackingMinBoxHeight && w >= trackingMinBoxWidth && h*w >= trackingMinBoxArea
}

func selectTrackingReferenceBox(boxes []TrackingBox, rawObservations []byte) (TrackingBox, bool) {
	usable := make([]TrackingBox, 0, len(boxes))
	for _, b := range boxes {
		if usableTrackingReferenceBox(b) {
			usable = append(usable, b)
		}
	}
	if len(usable) == 0 {
		return TrackingBox{}, false
	}
	if len(rawObservations) > 0 {
		var doc activity.Observations
		if json.Unmarshal(rawObservations, &doc) == nil {
			for i := len(usable) - 1; i >= 0; i-- {
				t := usable[i].T
				for _, ev := range doc.Events {
					activeEnd := math.Max(ev.Start, ev.End-0.3)
					if t >= ev.Start && t <= activeEnd {
						return usable[i], true
					}
				}
			}
			for i := len(usable) - 1; i >= 0; i-- {
				t := usable[i].T
				for _, u := range doc.Unassessed {
					if u.Reason == "incomplete_cycle" && t >= u.Start && t <= u.End {
						return usable[i], true
					}
				}
			}
		}
	}
	return usable[len(usable)/2], true
}

func trackingBoxRect(bounds image.Rectangle, box []float64) image.Rectangle {
	w, h := float64(bounds.Dx()), float64(bounds.Dy())
	r := image.Rect(
		bounds.Min.X+int(math.Round(box[1]/1000*w)), bounds.Min.Y+int(math.Round(box[0]/1000*h)),
		bounds.Min.X+int(math.Round(box[3]/1000*w)), bounds.Min.Y+int(math.Round(box[2]/1000*h)),
	)
	return r.Intersect(bounds)
}

func drawTrackingBox(src image.Image, box []float64) *image.RGBA {
	canvas := image.NewRGBA(src.Bounds())
	draw.Draw(canvas, canvas.Bounds(), src, src.Bounds().Min, draw.Src)
	r := trackingBoxRect(canvas.Bounds(), box)
	if r.Empty() {
		return canvas
	}
	green := image.NewUniform(color.RGBA{R: 0, G: 230, B: 90, A: 255})
	const t = 4
	for _, edge := range []image.Rectangle{
		image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+t), image.Rect(r.Min.X, r.Max.Y-t, r.Max.X, r.Max.Y),
		image.Rect(r.Min.X, r.Min.Y, r.Min.X+t, r.Max.Y), image.Rect(r.Max.X-t, r.Min.Y, r.Max.X, r.Max.Y),
	} {
		draw.Draw(canvas, edge.Intersect(canvas.Bounds()), green, image.Point{}, draw.Src)
	}
	face := inconsolata.Bold8x16
	label := "TARGET"
	lx0, ly1 := r.Min.X, r.Min.Y
	if ly1-20 < canvas.Bounds().Min.Y {
		ly1 = r.Min.Y + 20
	}
	labelRect := image.Rect(lx0, ly1-20, lx0+len(label)*8+8, ly1).Intersect(canvas.Bounds())
	draw.Draw(canvas, labelRect, green, image.Point{}, draw.Src)
	d := &font.Drawer{Dst: canvas, Src: image.NewUniform(color.RGBA{A: 255}), Face: face, Dot: fixed.P(labelRect.Min.X+4, labelRect.Min.Y+2+face.Ascent)}
	d.DrawString(label)
	return canvas
}

func DownloadTrackingReference(ctx context.Context, storageClient *storage.Client, bucketName, object string) []byte {
	if object == "" || storageClient == nil {
		return nil
	}
	if bucketName == "" {
		bucketName = storageClient.BucketName()
	}
	if bucketName == "" {
		return nil
	}
	local, err := createTempFile("tracking-ref", ".jpg")
	if err != nil {
		return nil
	}
	defer os.Remove(local)
	if err := storageClient.DownloadFile(ctx, "gs://"+bucketName+"/"+object, local); err != nil {
		logger.Log.Warn("tracking reference unavailable; continuing without it", zap.String("object", object), zap.Error(err))
		return nil
	}
	raw, err := os.ReadFile(local)
	if err != nil || len(raw) == 0 {
		return nil
	}
	return raw
}

func renderTrackingReference(ctx context.Context, mediaRunner *media.Runner, videoPath string, box TrackingBox) ([]byte, error) {
	if mediaRunner == nil {
		return nil, fmt.Errorf("media runner is nil")
	}
	var stdout, stderr bytes.Buffer
	if _, err := mediaRunner.Run(ctx, "render_tracking_reference", func(execCtx context.Context) error {
		cmd := mediaRunner.FFmpegCommand(
			execCtx,
			"-v", "error",
			"-ss", fmt.Sprintf("%.3f", box.T),
			"-i", videoPath,
			"-frames:v", "1",
			"-vf", fmt.Sprintf("scale='min(%d,iw)':-2", trackingReferenceMaxWidth),
			"-f", "image2pipe", "-vcodec", "mjpeg", "-q:v", "3",
			"-threads", mediaRunner.DecoderThreads(),
			"-",
		)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if runErr := cmd.Run(); runErr != nil {
			return fmt.Errorf("extract tracking frame: %s: %w", strings.TrimSpace(stderr.String()), runErr)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	frame, err := jpeg.Decode(bytes.NewReader(stdout.Bytes()))
	if err != nil {
		return nil, fmt.Errorf("decode tracking frame: %w", err)
	}
	marked := drawTrackingBox(frame, box.Box)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, marked, &jpeg.Options{Quality: 85}); err != nil {
		return nil, fmt.Errorf("encode tracking frame: %w", err)
	}
	return out.Bytes(), nil
}

// BuildTrackingInputs returns the tracking prompt and reference images for a chunk
// starting at CaptureStart without waiting on slower prior chunks.
func BuildTrackingInputs(ctx context.Context, storageClient *storage.Client, priorChunks []db.ChunkAnalysisResult, in TrackingInputParams) (string, [][]byte) {
	if in.CaptureStart <= 0 || len(priorChunks) == 0 {
		return TrackingOutputPrompt, nil
	}

	tc := selectTrackingContext(priorChunks, in.WorkoutType, in.CaptureStart)
	var anchor []byte
	var wg sync.WaitGroup
	if tc.AnchorObject != "" {
		wg.Go(func() {
			anchor = DownloadTrackingReference(ctx, storageClient, "", tc.AnchorObject)
		})
	}
	recent := DownloadTrackingReference(ctx, storageClient, "", tc.RecentObject)
	wg.Wait()

	// Attachment order must match the reference numbers even if one fetch failed.
	var images [][]byte
	if recent != nil {
		images = append(images, recent)
	}
	if anchor != nil {
		images = append(images, anchor)
	}
	return TrackingOutputPrompt + buildTrackingInputPrompt(tc.Handoff, recent != nil, anchor != nil), images
}

// SaveTrackingReference renders and stores the marked target frame for subsequent chunks.
// Failures are logged and never fail chunk analysis.
func SaveTrackingReference(
	ctx context.Context,
	dbConn *gorm.DB,
	mediaRunner *media.Runner,
	storageClient *storage.Client,
	videoPath string,
	chunk *db.ChunkAnalysisResult,
) {
	if chunk == nil || chunk.ID == 0 {
		logger.Log.Debug("tracking reference not saved; chunk is nil or ID is 0")
		return
	}

	tp, ok := ParseStoredTargetPerson(chunk.TargetCues)
	if !ok || tp.Ambiguous || chunk.TargetConfidence < TrackingMinConfidence || len(tp.Boxes) == 0 || tp.ReferenceImage != "" {
		logger.Log.Debug("tracking reference not saved",
			zap.Uint("chunk_id", chunk.ID),
			zap.String("target_cues", chunk.TargetCues))
		return
	}

	box, ok := selectTrackingReferenceBox(tp.Boxes, chunk.MovementObservations)
	if !ok {
		logger.Log.Warn("tracking reference box not selected",
			zap.Uint("chunk_id", chunk.ID),
			zap.String("movement_observations", string(chunk.MovementObservations)))
		return
	}

	rendered, err := renderTrackingReference(ctx, mediaRunner, videoPath, box)
	if err != nil {
		logger.Log.Warn("tracking reference render failed", zap.Uint("chunk_id", chunk.ID), zap.Error(err))
		return
	}

	local, err := createTempFile("tracking-out", ".jpg")
	if err != nil {
		return
	}
	defer os.Remove(local)

	if err := os.WriteFile(local, rendered, 0o600); err != nil {
		return
	}

	object := trackingReferenceObject(chunk.ProfileID, chunk.SessionID, chunk.ID)
	if _, err := storageClient.UploadFromFile(ctx, local, object); err != nil {
		logger.Log.Warn("tracking reference upload failed", zap.Uint("chunk_id", chunk.ID), zap.Error(err))
		return
	}

	tp.ReferenceImage = object
	raw, err := json.Marshal(tp)
	if err != nil {
		logger.Log.Warn("failed to marshal target cues", zap.Any("target_person", tp), zap.Error(err))
		return
	}

	if err := db.WithSessionAutomaticWork(ctx, dbConn, chunk.ProfileID, chunk.SessionID, func(tx *gorm.DB) error {
		return tx.Model(&db.ChunkAnalysisResult{}).Where("id = ?", chunk.ID).Update("target_cues", string(raw)).Error
	}); err != nil {
		logger.Log.Warn("tracking reference not recorded", zap.Uint("chunk_id", chunk.ID), zap.Error(err))
	}
	chunk.TargetCues = string(raw)
}

func IsNonExerciseMovement(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.NewReplacer("_", " ", "-", " ", "/", " ", "[", " ", "]", " ").Replace(normalized)
	normalized = strings.Join(strings.Fields(normalized), " ")

	switch normalized {
	case "", "walk", "walking", "rest", "setup", "rest setup", "recovery", "not exercise", "no exercise", "noexercise", "unknown":
		return true
	}

	return strings.HasPrefix(normalized, "rest ") ||
		strings.HasPrefix(normalized, "setup ") ||
		strings.HasPrefix(normalized, "recovery ")
}

// createTempFile creates a temporary file with a kernel-generated random name
// in os.TempDir(). The prefix is used for human readability in debug logs.
// The caller is responsible for removing the file when done.
func createTempFile(prefix, ext string) (string, error) {
	f, err := os.CreateTemp("", prefix+"-*"+ext)
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	path := f.Name()
	f.Close()
	return path, nil
}
