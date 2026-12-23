package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

func progressMediaSource(path string) (string, error) {
	// Reanalysis may reuse the immutable Files object rather than download it.
	// This identifies that exact observed source, not the original file bytes.
	if strings.HasPrefix(path, "https://") {
		hash := sha256.Sum256([]byte(path))
		return "gemini-file-sha256:" + hex.EncodeToString(hash[:]), nil
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, file); err != nil {
		return "", err
	}
	return "media-sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func (w *Worker) buildWorkoutProgress(ctx context.Context, p VideoAnalysisPayload, videoPath string, intervals []workoutprogress.Interval, gaps []workoutprogress.Gap, duration float64, normalizedWorkout string) workoutprogress.Progress {
	source, _ := progressMediaSource(videoPath)
	if w.DB != nil && strings.HasPrefix(videoPath, "https://") {
		var prior db.AnalysisResult
		if w.DB.WithContext(ctx).Select("workout_progress").Where("session_id = ? AND profile_id = ? AND gemini_file_uri = ?", p.SessionID, p.ProfileID, videoPath).First(&prior).Error == nil {
			if progress, decodeErr := workoutprogress.Decode(prior.WorkoutProgress); decodeErr == nil && progress.MediaSourceID != "" {
				source = progress.MediaSourceID
			}
		}
	}
	return w.buildWorkoutProgressFromSource(ctx, p, source, intervals, gaps, duration, normalizedWorkout)
}

func (w *Worker) buildWorkoutProgressFromSource(ctx context.Context, p VideoAnalysisPayload, source string, intervals []workoutprogress.Interval, gaps []workoutprogress.Gap, duration float64, normalizedWorkout string) workoutprogress.Progress {
	if source == "" {
		return workoutprogress.Build(nil, []workoutprogress.Gap{{Start: 0, End: duration, Clock: "media", Reason: "video_source_unverified"}}, "unverified:"+enrichmentHash([]string{p.SessionID, p.FilePath}))
	}
	gaps = subtractSkippedNonExerciseByIntervals(intervals, gaps)
	var timed []db.ChunkAnalysisResult
	if w.DB != nil {
		var chunks []db.ChunkAnalysisResult
		if w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ?", p.SessionID, p.ProfileID).Order("media_start_secs ASC NULLS LAST, id ASC").Find(&chunks).Error == nil {
			intervals, gaps = mergeChunkFallbackObservations(intervals, gaps, chunks, p.WorkoutType)
			timed = progressChunksByMediaTime(chunks)
		}
	}
	intervals = append([]workoutprogress.Interval(nil), intervals...)
	attachProgressLoadCandidates(intervals, normalizedWorkout)
	if activity.ValidInterval(0, duration) {
		wod := strings.EqualFold(p.WorkoutType, WorkoutTypeWOD)
		gaps = append(gaps, missingProgressCoverage(intervals, gaps, duration, wod)...)
	}
	// One person is followed continuously: sub-second boundary fragments join
	// the next observation and touching same-movement windows become one interval.
	intervals, gaps = workoutprogress.NormalizeContinuity(intervals, gaps, captureDiscontinuityPoints(timed))
	// Joining a short gap changes the endpoints. Map the final bounds only
	// when the verified chunks cover the entire normalized interval.
	if len(timed) > 0 {
		intervals, gaps = mapProgressCaptureTimes(intervals, gaps, timed)
	}
	return workoutprogress.Build(intervals, gaps, source)
}

// progressChunksByMediaTime prepares the paired clocks shared by capture
// mapping and pause detection. Only mapping narrows them to the observed span.
func progressChunksByMediaTime(chunks []db.ChunkAnalysisResult) []db.ChunkAnalysisResult {
	valid := make([]db.ChunkAnalysisResult, 0, len(chunks))
	for _, chunk := range chunks {
		if activity.Timed(chunk) && activity.MediaTimed(chunk) {
			valid = append(valid, chunk)
		}
	}
	sort.Slice(valid, func(i, j int) bool { return *valid[i].MediaStartSecs < *valid[j].MediaStartSecs })
	return valid
}

// Keep division before multiplication: the exact endpoints enter source_version.
func mapChunkTime(t, fromStart, fromEnd, toStart, toEnd float64) float64 {
	return toStart + (t-fromStart)/(fromEnd-fromStart)*(toEnd-toStart)
}

func captureAtMedia(chunk *db.ChunkAnalysisResult, media float64) float64 {
	return mapChunkTime(media, *chunk.MediaStartSecs, *chunk.MediaEndSecs, *chunk.StartSecs, *chunk.EndSecs)
}

func capturePaused(prev, next *db.ChunkAnalysisResult) bool {
	return *next.StartSecs-*prev.EndSecs > *next.MediaStartSecs-*prev.MediaEndSecs+0.01
}

// captureDiscontinuityPoints returns merged-media seconds where the capture
// clock advanced more than the media clock between adjacent verified chunks
// (a recording pause). Continuity normalization never joins across them.
func captureDiscontinuityPoints(valid []db.ChunkAnalysisResult) []float64 {
	points := []float64{}
	for i := 1; i < len(valid); i++ {
		if capturePaused(&valid[i-1], &valid[i]) {
			points = append(points, *valid[i-1].MediaEndSecs)
		}
	}
	return points
}

func (w *Worker) sessionCaptureDiscontinuities(ctx context.Context, sessionID string, profileID uint) []float64 {
	if w == nil || w.DB == nil || strings.TrimSpace(sessionID) == "" || profileID == 0 {
		return nil
	}
	var chunks []db.ChunkAnalysisResult
	if w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ?", sessionID, profileID).Order("media_start_secs ASC NULLS LAST, id ASC").Find(&chunks).Error != nil {
		return nil
	}
	return captureDiscontinuityPoints(progressChunksByMediaTime(chunks))
}

// subtractSkippedNonExerciseByIntervals trims only skipped_non_exercise gaps by
// verified exercise intervals (e.g. repetitions completing across a rest-chunk
// spillover), leaving all other gap reasons and unobserved rest intact.
func subtractSkippedNonExerciseByIntervals(intervals []workoutprogress.Interval, gaps []workoutprogress.Gap) []workoutprogress.Gap {
	if len(intervals) == 0 || len(gaps) == 0 {
		return gaps
	}
	out := append([]workoutprogress.Gap(nil), gaps...)
	for _, in := range intervals {
		if in.Activity != "exercise" || !activity.ValidInterval(in.Start, in.End) {
			continue
		}
		next := make([]workoutprogress.Gap, 0, len(out)+1)
		for _, g := range out {
			if g.Clock != "media" || g.Reason != skippedNonExerciseReason {
				next = append(next, g)
				continue
			}
			next = append(next, subtractMediaSpanFromGaps([]workoutprogress.Gap{g}, in.Start, in.End)...)
		}
		out = next
	}
	return out
}

func subtractMediaSpanFromGaps(gaps []workoutprogress.Gap, spanStart, spanEnd float64) []workoutprogress.Gap {
	if !activity.ValidInterval(spanStart, spanEnd) {
		return gaps
	}
	out := make([]workoutprogress.Gap, 0, len(gaps))
	for _, g := range gaps {
		if g.Clock != "media" || g.Reason == "unverified_capture_mapping" || g.End <= spanStart+1e-6 || g.Start >= spanEnd-1e-6 {
			out = append(out, g)
			continue
		}
		if g.Start < spanStart-1e-6 {
			left := g
			left.End = spanStart
			if activity.ValidInterval(left.Start, left.End) {
				out = append(out, left)
			}
		}
		if g.End > spanEnd+1e-6 {
			right := g
			right.Start = spanEnd
			if activity.ValidInterval(right.Start, right.End) {
				out = append(out, right)
			}
		}
	}
	return out
}

func missingProgressCoverage(intervals []workoutprogress.Interval, gaps []workoutprogress.Gap, duration float64, wod bool) []workoutprogress.Gap {
	type span struct{ start, end float64 }
	spans := make([]span, 0, len(intervals)+len(gaps))
	for _, in := range intervals {
		spans = append(spans, span{in.Start, in.End})
	}
	for _, gap := range gaps {
		if gap.Clock == "media" {
			spans = append(spans, span{gap.Start, gap.End})
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	out := []workoutprogress.Gap{}
	// WOD coverage starts at the first observed media span, after any setup.
	end := 0.0
	if wod && len(spans) > 0 && spans[0].start < duration {
		end = spans[0].start
	}
	for _, item := range spans {
		if item.start > end {
			out = append(out, workoutprogress.Gap{Start: end, End: math.Min(item.start, duration), Clock: "media", Reason: "not_analyzed"})
		}
		end = math.Max(end, item.end)
	}
	if end < duration {
		out = append(out, workoutprogress.Gap{Start: end, End: duration, Clock: "media", Reason: "not_analyzed"})
	}
	return out
}

// Capture endpoints are recorded only when the entire media span is backed by
// non-overlapping verified chunk mapping. Capture gaps remain explicit gaps.
func mapProgressCaptureTimes(intervals []workoutprogress.Interval, gaps []workoutprogress.Gap, timed []db.ChunkAnalysisResult) ([]workoutprogress.Interval, []workoutprogress.Gap) {
	attemptedStart, attemptedEnd := progressMediaBounds(intervals, gaps, false)
	valid := make([]db.ChunkAnalysisResult, 0, len(timed))
	for _, chunk := range timed {
		if *chunk.MediaEndSecs > attemptedStart && *chunk.MediaStartSecs < attemptedEnd {
			valid = append(valid, chunk)
		}
	}
	var pauses []int
	for i := 1; i < len(valid); i++ {
		prev, next := &valid[i-1], &valid[i]
		if *next.MediaStartSecs < *prev.MediaEndSecs-0.01 || *next.StartSecs < *prev.EndSecs-0.01 {
			gaps = append(gaps, workoutprogress.Gap{Start: attemptedStart, End: attemptedEnd, Clock: "media", Reason: "unverified_capture_mapping"})
			return intervals, gaps // conflicting mappings cannot support an elapsed rate
		}
		if !capturePaused(prev, next) {
			continue
		}
		pauses = append(pauses, i)
		if *next.MediaStartSecs > attemptedStart && *prev.MediaEndSecs < attemptedEnd {
			reason := "recording_gap"
			if *next.MediaStartSecs-*prev.MediaEndSecs > 0.01 {
				reason = "unverified_capture_mapping" // missing-media position within this clock span is unknown
			}
			gaps = append(gaps, workoutprogress.Gap{Start: *prev.EndSecs, End: *next.StartSecs, Clock: "capture", Reason: reason})
		}
	}
	out := append([]workoutprogress.Interval(nil), intervals...)
	for i := range out {
		in := &out[i]
		if slices.ContainsFunc(pauses, func(j int) bool {
			return in.Start < *valid[j].MediaStartSecs && in.End > *valid[j-1].MediaEndSecs
		}) {
			in.CaptureStart, in.CaptureEnd = nil, nil
			continue // never interpolate through a pause
		}
		covered := in.Start
		var a, b *float64
		for j := range valid {
			chunk := &valid[j]
			if *chunk.MediaEndSecs <= covered || *chunk.MediaStartSecs > covered+0.01 {
				continue
			}
			if a == nil {
				mapped := captureAtMedia(chunk, covered)
				a = &mapped
			}
			covered = math.Min(in.End, *chunk.MediaEndSecs)
			mapped := captureAtMedia(chunk, covered)
			b = &mapped
			if covered >= in.End {
				break
			}
		}
		if covered >= in.End && a != nil && b != nil {
			in.CaptureStart, in.CaptureEnd = a, b
		}
	}
	return out, gaps
}

var unambiguousProgressLoad = regexp.MustCompile(`(?i)^\s*(\d+(?:\.\d+)?)\s*(lb|lbs|kg)\s*$`)

func attachProgressLoadCandidates(intervals []workoutprogress.Interval, raw string) {
	var prescribed []db.NormalizedMovement
	if json.Unmarshal([]byte(raw), &prescribed) != nil {
		return
	}
	candidates := map[string]*workoutprogress.Load{}
	ambiguous := map[string]bool{}
	for _, item := range prescribed {
		name := activity.CanonicalMovement(item.Movement)
		match := unambiguousProgressLoad.FindStringSubmatch(item.WeightRaw)
		if name == "" || len(match) != 3 {
			continue
		}
		value, _ := strconv.ParseFloat(match[1], 64)
		if value <= 0 || math.IsInf(value, 0) {
			continue
		}
		unit := strings.ToLower(match[2])
		if unit == "lbs" {
			unit = "lb"
		}
		basis := "total"
		if strings.Contains(name, "Dumbbell") || strings.Contains(name, "Kettlebell") {
			basis = "per_implement"
		}
		candidate := &workoutprogress.Load{Value: value, Unit: unit, Basis: basis, Status: "pending_confirmation"}
		if old := candidates[name]; old != nil && (old.Value != value || old.Unit != unit || old.Basis != basis) {
			ambiguous[name] = true
		}
		candidates[name] = candidate
	}
	for i := range intervals {
		name := activity.CanonicalMovement(intervals[i].Movement)
		if intervals[i].Activity == "exercise" && !ambiguous[name] && candidates[name] != nil {
			candidate := *candidates[name]
			intervals[i].Load = &candidate
		}
	}
}

// skippedNonExerciseReason marks media that chunk analysis or a saved correction
// explicitly classified as walking/rest/setup, so it was not sent to segment
// observation. Media nobody classified stays not_analyzed.
const skippedNonExerciseReason = "skipped_non_exercise"

// skippedNonExerciseGaps records explicitly classified non-exercise media minus
// any span a selected segment still observes.
func skippedNonExerciseGaps(skipped, selected []Segment) []workoutprogress.Gap {
	out := []workoutprogress.Gap{}
	if len(skipped) == 0 {
		return out
	}
	selectedTimes := segmentTimes(selected)
	for _, seg := range skipped {
		segStart, startOK := parseSegmentTimestamp(seg.Start)
		segEnd, endOK := parseSegmentTimestamp(seg.End)
		if !startOK || !endOK || segEnd <= segStart {
			continue
		}
		pieces := [][2]float64{{segStart.Seconds(), segEnd.Seconds()}}
		for _, sel := range selectedTimes {
			start, end := sel.start.Seconds(), sel.end.Seconds()
			next := make([][2]float64, 0, len(pieces)+1)
			for _, piece := range pieces {
				if end <= piece[0] || start >= piece[1] {
					next = append(next, piece)
					continue
				}
				if start > piece[0] {
					next = append(next, [2]float64{piece[0], start})
				}
				if end < piece[1] {
					next = append(next, [2]float64{end, piece[1]})
				}
			}
			pieces = next
		}
		for _, piece := range pieces {
			if activity.ValidInterval(piece[0], piece[1]) {
				out = append(out, workoutprogress.Gap{Start: piece[0], End: piece[1], Clock: "media", Reason: skippedNonExerciseReason})
			}
		}
	}
	return out
}

// The assessed span covers every attempted window, including failed or
// budget-omitted ones, but not unindexed or classified-skipped media.
func progressAssessedSpan(progress workoutprogress.Progress) (float64, float64) {
	return progressMediaBounds(progress.Intervals, progress.Unassessed, true)
}

func progressMediaBounds(intervals []workoutprogress.Interval, gaps []workoutprogress.Gap, assessedOnly bool) (float64, float64) {
	from, to := math.Inf(1), math.Inf(-1)
	for _, in := range intervals {
		from, to = math.Min(from, in.Start), math.Max(to, in.End)
	}
	for _, gap := range gaps {
		// Synthetic coverage gaps do not extend the attempted capture span.
		if gap.Clock != "media" || gap.Reason == "not_analyzed" || (assessedOnly && gap.Reason == skippedNonExerciseReason) {
			continue
		}
		from, to = math.Min(from, gap.Start), math.Max(to, gap.End)
	}
	return from, to
}

func gapCoveredByObservedExercise(gap workoutprogress.Gap, intervals []workoutprogress.Interval) bool {
	for _, in := range intervals {
		if in.Activity == "exercise" && in.Start <= gap.Start+1e-6 && in.End >= gap.End-1e-6 {
			return true
		}
	}

	return false
}

type progressCoverageSummary struct {
	Complete          bool
	Coverage          float64
	ObservedSeconds   float64
	UnobservedSeconds float64
	TotalSeconds      float64
}

func roundCoverageRatio(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	clamped := math.Max(0, math.Min(1, v))
	return math.Round(clamped*10000) / 10000
}

func roundTenths(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*10) / 10
}

// computeProgressCoverage preserves the exact completeness classification while
// also measuring the union of unobserved media gaps inside [from, to].
func computeProgressCoverage(progress workoutprogress.Progress, from, to float64) progressCoverageSummary {
	type span struct{ start, end float64 }
	validSpan := activity.ValidInterval(from, to)
	complete := true
	var unobservedSpans []span
	for _, gap := range progress.Unassessed {
		switch {
		case gap.Reason == "no_countable_evidence" || gap.Reason == "incomplete_cycle":
		case gap.Clock == "media" &&
			(gap.Reason == "unsupported_movement_or_unit" || gap.Reason == "unit_mismatch") &&
			gapCoveredByObservedExercise(gap, progress.Intervals):
		case gap.Clock == "capture" && gap.Reason == "recording_gap":
		case gap.Clock == "media" && gap.Reason == skippedNonExerciseReason:
		case gap.Clock == "media" && (gap.End <= from || gap.Start >= to):
		default:
			complete = false
			if gap.Clock == "media" && validSpan {
				start := math.Max(gap.Start, from)
				end := math.Min(gap.End, to)
				if end > start {
					unobservedSpans = append(unobservedSpans, span{start: start, end: end})
				}
			}
		}
	}
	if !validSpan {
		return progressCoverageSummary{Complete: complete}
	}
	var unobserved float64
	if len(unobservedSpans) > 0 {
		sort.Slice(unobservedSpans, func(i, j int) bool {
			if unobservedSpans[i].start == unobservedSpans[j].start {
				return unobservedSpans[i].end < unobservedSpans[j].end
			}
			return unobservedSpans[i].start < unobservedSpans[j].start
		})
		curStart, curEnd := unobservedSpans[0].start, unobservedSpans[0].end
		for _, item := range unobservedSpans[1:] {
			if item.start <= curEnd {
				if item.end > curEnd {
					curEnd = item.end
				}
				continue
			}
			unobserved += curEnd - curStart
			curStart, curEnd = item.start, item.end
		}
		unobserved += curEnd - curStart
	}
	total := to - from
	unobserved = math.Max(0, math.Min(total, unobserved))
	observed := math.Max(0, total-unobserved)
	return progressCoverageSummary{
		Complete:          complete,
		Coverage:          observed / total,
		ObservedSeconds:   observed,
		UnobservedSeconds: unobserved,
		TotalSeconds:      total,
	}
}

// Media outside [from, to] (pre-onset waiting, post-workout footage) and media
// explicitly classified as non-exercise do not invalidate workout coverage.
// Interior not_analyzed media (never classified or observed), budget-omitted
// and failed windows remain incomplete.
func progressCoverageComplete(progress workoutprogress.Progress, from, to float64) bool {
	return computeProgressCoverage(progress, from, to).Complete
}
