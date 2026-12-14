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
	source, err := progressMediaSource(videoPath)
	if err != nil {
		return workoutprogress.Build(nil, []workoutprogress.Gap{{Start: 0, End: duration, Clock: "media", Reason: "video_source_unverified"}}, "unverified:"+enrichmentHash([]string{p.SessionID, p.FilePath}))
	}
	gaps = subtractSkippedNonExerciseByIntervals(intervals, gaps)
	var hardBoundaries []float64
	if w.DB != nil {
		if strings.HasPrefix(videoPath, "https://") {
			var prior db.AnalysisResult
			if w.DB.WithContext(ctx).Select("workout_progress").Where("session_id = ? AND profile_id = ? AND gemini_file_uri = ?", p.SessionID, p.ProfileID, videoPath).First(&prior).Error == nil {
				if progress, decodeErr := workoutprogress.Decode(prior.WorkoutProgress); decodeErr == nil && progress.MediaSourceID != "" {
					source = progress.MediaSourceID
				}
			}
		}
		var chunks []db.ChunkAnalysisResult
		if w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ?", p.SessionID, p.ProfileID).Order("media_start_secs ASC NULLS LAST, id ASC").Find(&chunks).Error == nil {
			intervals, gaps = mergeChunkFallbackObservationsWithOptions(intervals, gaps, chunks, p.WorkoutType, w.pass2RestFallbackSplitEnabled())
			intervals, gaps = mapProgressCaptureTimes(intervals, gaps, chunks)
			hardBoundaries = captureDiscontinuityPoints(chunks)
		}
	}
	intervals = append([]workoutprogress.Interval(nil), intervals...)
	attachProgressLoadCandidates(intervals, normalizedWorkout)
	if activity.ValidInterval(0, duration) {
		coverageStart := 0.0
		if strings.EqualFold(p.WorkoutType, WorkoutTypeWOD) && (len(intervals) > 0 || len(gaps) > 0) {
			coverageStart = duration
			for _, in := range intervals {
				coverageStart = math.Min(coverageStart, in.Start)
			}
			for _, gap := range gaps {
				if gap.Clock == "media" {
					coverageStart = math.Min(coverageStart, gap.Start)
				}
			}
			if coverageStart == duration {
				coverageStart = 0
			}
		}
		gaps = append(gaps, missingProgressCoverage(intervals, gaps, coverageStart, duration)...)
	}
	// One person is followed continuously: sub-second boundary fragments join
	// the next observation and touching same-movement windows become one interval.
	intervals, gaps = workoutprogress.NormalizeContinuity(intervals, gaps, hardBoundaries)
	return workoutprogress.Build(intervals, gaps, source)
}

// captureDiscontinuityPoints returns merged-media seconds where the capture
// clock advanced more than the media clock between adjacent verified chunks
// (a recording pause). Continuity normalization never joins across them.
func captureDiscontinuityPoints(chunks []db.ChunkAnalysisResult) []float64 {
	valid := make([]db.ChunkAnalysisResult, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk.StartSecs != nil && chunk.EndSecs != nil && chunk.MediaStartSecs != nil && chunk.MediaEndSecs != nil &&
			activity.ValidInterval(*chunk.StartSecs, *chunk.EndSecs) && activity.ValidInterval(*chunk.MediaStartSecs, *chunk.MediaEndSecs) {
			valid = append(valid, chunk)
		}
	}
	sort.Slice(valid, func(i, j int) bool { return *valid[i].MediaStartSecs < *valid[j].MediaStartSecs })
	points := []float64{}
	for i := 1; i < len(valid); i++ {
		prev, next := valid[i-1], valid[i]
		if *next.StartSecs-*prev.EndSecs > *next.MediaStartSecs-*prev.MediaEndSecs+0.01 {
			points = append(points, *prev.MediaEndSecs)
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
	return captureDiscontinuityPoints(chunks)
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

func missingProgressCoverage(intervals []workoutprogress.Interval, gaps []workoutprogress.Gap, coverageStart, duration float64) []workoutprogress.Gap {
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
	end := coverageStart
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
func mapProgressCaptureTimes(intervals []workoutprogress.Interval, gaps []workoutprogress.Gap, chunks []db.ChunkAnalysisResult) ([]workoutprogress.Interval, []workoutprogress.Gap) {
	valid := make([]db.ChunkAnalysisResult, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk.StartSecs != nil && chunk.EndSecs != nil && chunk.MediaStartSecs != nil && chunk.MediaEndSecs != nil && activity.ValidInterval(*chunk.StartSecs, *chunk.EndSecs) && activity.ValidInterval(*chunk.MediaStartSecs, *chunk.MediaEndSecs) {
			valid = append(valid, chunk)
		}
	}
	sort.Slice(valid, func(i, j int) bool { return *valid[i].MediaStartSecs < *valid[j].MediaStartSecs })
	attemptedStart, attemptedEnd := math.Inf(1), math.Inf(-1)
	for _, in := range intervals {
		attemptedStart = math.Min(attemptedStart, in.Start)
		attemptedEnd = math.Max(attemptedEnd, in.End)
	}
	for _, gap := range gaps {
		if gap.Clock == "media" {
			attemptedStart = math.Min(attemptedStart, gap.Start)
			attemptedEnd = math.Max(attemptedEnd, gap.End)
		}
	}
	relevant := make([]db.ChunkAnalysisResult, 0, len(valid))
	for _, chunk := range valid {
		if *chunk.MediaEndSecs > attemptedStart && *chunk.MediaStartSecs < attemptedEnd {
			relevant = append(relevant, chunk)
		}
	}
	valid = relevant
	for i := 1; i < len(valid); i++ {
		prev, next := valid[i-1], valid[i]
		if *next.MediaStartSecs < *prev.MediaEndSecs-0.01 || *next.StartSecs < *prev.EndSecs-0.01 {
			gaps = append(gaps, workoutprogress.Gap{Start: attemptedStart, End: attemptedEnd, Clock: "media", Reason: "unverified_capture_mapping"})
			return intervals, gaps // conflicting mappings cannot support an elapsed rate
		}
		mediaSeparation := *next.MediaStartSecs - *prev.MediaEndSecs
		captureSeparation := *next.StartSecs - *prev.EndSecs
		if captureSeparation > mediaSeparation+0.01 && *next.MediaStartSecs > attemptedStart && *prev.MediaEndSecs < attemptedEnd {
			reason := "recording_gap"
			if mediaSeparation > 0.01 {
				reason = "unverified_capture_mapping" // missing-media position within this clock span is unknown
			}
			gaps = append(gaps, workoutprogress.Gap{Start: *prev.EndSecs, End: *next.StartSecs, Clock: "capture", Reason: reason})
		}
	}
	mapPoint := func(chunk db.ChunkAnalysisResult, sec float64) float64 {
		return *chunk.StartSecs + (sec-*chunk.MediaStartSecs)/(*chunk.MediaEndSecs-*chunk.MediaStartSecs)*(*chunk.EndSecs-*chunk.StartSecs)
	}
	out := append([]workoutprogress.Interval(nil), intervals...)
	for i := range out {
		in := &out[i]
		discontinuous := false
		for j := 1; j < len(valid); j++ {
			previous, next := valid[j-1], valid[j]
			if in.Start < *next.MediaStartSecs && in.End > *previous.MediaEndSecs && *next.StartSecs-*previous.EndSecs > *next.MediaStartSecs-*previous.MediaEndSecs+0.01 {
				discontinuous = true
				break
			}
		}
		if discontinuous {
			in.CaptureStart, in.CaptureEnd = nil, nil
			continue // paired endpoints must not imply linear mapping through a gap
		}
		covered := in.Start
		var a, b *float64
		for _, chunk := range valid {
			if *chunk.MediaEndSecs <= covered || *chunk.MediaStartSecs > covered+0.01 {
				continue
			}
			if a == nil {
				mapped := mapPoint(chunk, covered)
				a = &mapped
			}
			covered = math.Min(in.End, *chunk.MediaEndSecs)
			mapped := mapPoint(chunk, covered)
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
	for _, seg := range skipped {
		pieces := [][2]float64{{convertToSeconds(seg.Start).Seconds(), convertToSeconds(seg.End).Seconds()}}
		for _, sel := range selected {
			start, end := convertToSeconds(sel.Start).Seconds(), convertToSeconds(sel.End).Seconds()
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
	from, to := math.Inf(1), math.Inf(-1)
	for _, in := range progress.Intervals {
		from, to = math.Min(from, in.Start), math.Max(to, in.End)
	}
	for _, gap := range progress.Unassessed {
		if gap.Clock == "media" && gap.Reason != "not_analyzed" && gap.Reason != skippedNonExerciseReason {
			from, to = math.Min(from, gap.Start), math.Max(to, gap.End)
		}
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

// Media outside [from, to] (pre-onset waiting, post-workout footage) and media
// explicitly classified as non-exercise do not invalidate workout coverage.
// Interior not_analyzed media (never classified or observed), budget-omitted
// and failed windows remain incomplete.
func progressCoverageComplete(progress workoutprogress.Progress, from, to float64) bool {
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
			return false
		}
	}

	return true
}
