package worker

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

type chunkRestSplitCandidate struct {
	eligible bool
	movement string
	repCount int
}

func chunkPassingRestSplitTargetGuard(chunk db.ChunkAnalysisResult) bool {
	if chunk.Status != "COMPLETED" || chunk.MediaStartSecs == nil || chunk.MediaEndSecs == nil || !activity.ValidInterval(*chunk.MediaStartSecs, *chunk.MediaEndSecs) {
		return false
	}
	if chunk.TargetConfidence > 0 && chunk.TargetConfidence < video_analysis.TrackingMinConfidence {
		return false
	}
	if strings.TrimSpace(chunk.TargetCues) != "" {
		tp, ok := video_analysis.ParseStoredTargetPerson(chunk.TargetCues)
		if !ok || tp.Ambiguous || (tp.Confidence > 0 && tp.Confidence < video_analysis.TrackingMinConfidence) {
			return false
		}
	}
	return true
}

func decodeVerifiedChunkCompleteEvents(chunk db.ChunkAnalysisResult) ([]activity.Observation, bool) {
	if chunk.Status != "COMPLETED" || chunk.MediaStartSecs == nil || chunk.MediaEndSecs == nil || !activity.ValidInterval(*chunk.MediaStartSecs, *chunk.MediaEndSecs) || len(chunk.MovementObservations) == 0 {
		return nil, false
	}
	cStart, cEnd := *chunk.MediaStartSecs, *chunk.MediaEndSecs
	var local activity.Observations
	if json.Unmarshal(chunk.MovementObservations, &local) != nil {
		return nil, false
	}
	dur := local.DurationSecs
	if dur <= 0 {
		dur = cEnd - cStart
	}
	doc, err := activity.Decode(chunk.MovementObservations, 0, dur)
	if err != nil || doc.TargetState != "identified" || doc.ActivityState != "exercise" || len(doc.Events) == 0 {
		return nil, false
	}
	scale := 1.0
	if dur > 0 && math.Abs((cEnd-cStart)-dur) > 0.01 {
		scale = (cEnd - cStart) / dur
	}
	mapped := make([]activity.Observation, 0, len(doc.Events))
	for _, ev := range doc.Events {
		if !ev.Complete {
			continue
		}
		evStart := math.Max(cStart, cStart+ev.Start*scale)
		evEnd := math.Min(cEnd, cStart+ev.End*scale)
		if !activity.ValidInterval(evStart, evEnd) {
			continue
		}
		ev.Start = evStart
		ev.End = evEnd
		mapped = append(mapped, ev)
	}
	if len(mapped) == 0 {
		return nil, false
	}
	return mapped, true
}

func primaryConcreteFallbackMovement(events []activity.Observation) (string, []activity.Observation) {
	counts := map[string]int{}
	order := []string{}
	labelByKey := map[string]string{}
	for _, ev := range events {
		mov := strings.TrimSpace(ev.Movement)
		if mov == "" || video_analysis.IsNonExerciseMovement(mov) || strings.EqualFold(mov, "Unknown") {
			continue
		}
		key := strings.ToLower(activity.CanonicalMovement(mov))
		if key == "" {
			key = strings.ToLower(mov)
		}
		if counts[key] == 0 {
			order = append(order, key)
			labelByKey[key] = mov
		}
		counts[key]++
	}
	if len(order) == 0 {
		return "", nil
	}
	bestKey := order[0]
	for _, k := range order[1:] {
		if counts[k] > counts[bestKey] {
			bestKey = k
		}
	}
	chosen := labelByKey[bestKey]
	filtered := make([]activity.Observation, 0, counts[bestKey])
	for _, ev := range events {
		if sameCanonicalMovement(ev.Movement, chosen) {
			filtered = append(filtered, ev)
		}
	}
	return chosen, filtered
}

func buildChunkRestSplitCandidates(canonical []db.ChunkAnalysisResult) []chunkRestSplitCandidate {
	out := make([]chunkRestSplitCandidate, len(canonical))
	for i, chunk := range canonical {
		if !chunkPassingRestSplitTargetGuard(chunk) {
			continue
		}
		mapped, ok := decodeVerifiedChunkCompleteEvents(chunk)
		if !ok {
			continue
		}
		mov, concrete := primaryConcreteFallbackMovement(mapped)
		if mov == "" || len(concrete) == 0 {
			continue
		}
		out[i] = chunkRestSplitCandidate{
			eligible: true,
			movement: mov,
			repCount: len(concrete),
		}
	}
	return out
}

func chunksContinuousForRestSplit(a, b db.ChunkAnalysisResult) bool {
	if a.MediaEndSecs == nil || b.MediaStartSecs == nil {
		return false
	}
	if math.Abs(*b.MediaStartSecs-*a.MediaEndSecs) > timelineTouchToleranceSecs {
		return false
	}
	if a.EndSecs != nil && b.StartSecs != nil {
		return (*b.StartSecs-*a.EndSecs)-(*b.MediaStartSecs-*a.MediaEndSecs) <= 0.01
	}
	return true
}

func canSplitRestIntervalForChunkFallback(
	canonical []db.ChunkAnalysisResult,
	candidates []chunkRestSplitCandidate,
	chunkIdx int,
	movement string,
	pass2Intervals []workoutprogress.Interval,
	restIn workoutprogress.Interval,
) bool {
	if chunkIdx < 0 || chunkIdx >= len(candidates) || !candidates[chunkIdx].eligible || !video_analysis.IsConcreteMovement(movement) || video_analysis.IsNonExerciseMovement(movement) {
		return false
	}
	for _, adj := range pass2Intervals {
		if adj.Activity != "exercise" || !video_analysis.IsConcreteMovement(adj.Movement) || video_analysis.IsNonExerciseMovement(adj.Movement) {
			continue
		}
		touchesLeft := math.Abs(adj.End-restIn.Start) <= 1.05
		touchesRight := math.Abs(adj.Start-restIn.End) <= 1.05
		if (touchesLeft || touchesRight) &&
			(sameCanonicalMovement(adj.Movement, movement) ||
				isCompositeMovementUpgrade(adj.Movement, movement) ||
				isCompositeMovementUpgrade(movement, adj.Movement)) {
			return true
		}
	}
	totalReps := candidates[chunkIdx].repCount
	for l := chunkIdx - 1; l >= 0; l-- {
		if !candidates[l].eligible || !sameCanonicalMovement(candidates[l].movement, movement) || !chunksContinuousForRestSplit(canonical[l], canonical[l+1]) {
			break
		}
		totalReps += candidates[l].repCount
	}
	for r := chunkIdx + 1; r < len(canonical); r++ {
		if !candidates[r].eligible || !sameCanonicalMovement(candidates[r].movement, movement) || !chunksContinuousForRestSplit(canonical[r-1], canonical[r]) {
			break
		}
		totalReps += candidates[r].repCount
	}
	return totalReps >= 2
}

type chunkFallbackMerger struct {
	origIntervals       []workoutprogress.Interval
	canonical           []db.ChunkAnalysisResult
	restSplitCandidates []chunkRestSplitCandidate
	outIntervals        []workoutprogress.Interval
	outGaps             []workoutprogress.Gap
	origGaps            []workoutprogress.Gap
}

// mergeChunkFallbackObservationsWithOptions restores verified chunk-level repetition events
// (target_state == "identified", activity_state == "exercise", complete == true)
// when Pass 2 segment observation omitted or rejected the chunk window.
func mergeChunkFallbackObservationsWithOptions(
	intervals []workoutprogress.Interval,
	gaps []workoutprogress.Gap,
	chunks []db.ChunkAnalysisResult,
	workoutType string,
	allowRestSplit bool,
) ([]workoutprogress.Interval, []workoutprogress.Gap) {
	if len(chunks) == 0 {
		return intervals, gaps
	}

	minOnset := wodMinOnset(intervals, workoutType)
	canonical := activity.CanonicalChunks(chunks)
	m := chunkFallbackMerger{
		origIntervals:       intervals,
		canonical:           canonical,
		restSplitCandidates: buildChunkRestSplitCandidates(canonical),
		outIntervals:        append([]workoutprogress.Interval(nil), intervals...),
		outGaps:             append([]workoutprogress.Gap(nil), gaps...),
		origGaps:            gaps,
	}
	for chunkIdx, chunk := range m.canonical {
		mapped, ok := decodeVerifiedChunkCompleteEvents(chunk)
		if !ok {
			continue
		}
		cStart, cEnd := *chunk.MediaStartSecs, *chunk.MediaEndSecs
		if cEnd <= minOnset+1e-6 {
			continue
		}
		missing := uncoveredChunkEvents(mapped, m.outIntervals)
		if len(missing) == 0 {
			continue
		}
		targetIdx, hasPartialOverlap := locateChunkFallbackTarget(m.outIntervals, cStart, cEnd, missing)
		ref := fmt.Sprintf("chunk-%d", chunk.ID)
		switch {
		case targetIdx >= 0 && m.outIntervals[targetIdx].Activity == "rest":
			if allowRestSplit {
				m.splitRestInterval(chunkIdx, targetIdx, missing, ref, cStart, cEnd)
			}
		case targetIdx >= 0:
			m.mergeIntoInterval(targetIdx, missing, ref, cStart, cEnd)
		case !hasPartialOverlap:
			m.appendStandalone(chunkIdx, missing, ref, cStart, cEnd)
		}
	}
	sort.SliceStable(m.outIntervals, func(i, j int) bool { return m.outIntervals[i].Start < m.outIntervals[j].Start })
	return m.outIntervals, m.outGaps
}

func wodMinOnset(intervals []workoutprogress.Interval, workoutType string) float64 {
	if !strings.EqualFold(workoutType, WorkoutTypeWOD) || len(intervals) == 0 {
		return 0.0
	}
	minOnset := math.Inf(1)
	for _, in := range intervals {
		minOnset = math.Min(minOnset, in.Start)
	}
	if math.IsInf(minOnset, 1) {
		return 0.0
	}
	return minOnset
}

func uncoveredChunkEvents(mapped []activity.Observation, intervals []workoutprogress.Interval) []activity.Observation {
	missing := make([]activity.Observation, 0, len(mapped))
	for _, ev := range mapped {
		covered := false
		for _, in := range intervals {
			for _, existing := range in.RepEvents {
				if existing.Complete && existing.Start < ev.End-1e-6 && existing.End > ev.Start+1e-6 {
					covered = true
					break
				}
			}
			if covered {
				break
			}
		}
		if !covered {
			missing = append(missing, ev)
		}
	}
	return missing
}

func locateChunkFallbackTarget(intervals []workoutprogress.Interval, cStart, cEnd float64, missing []activity.Observation) (int, bool) {
	hasPartialOverlap := false
	for idx, in := range intervals {
		if in.Start <= cStart+0.05 && in.End >= cEnd-0.05 {
			return idx, hasPartialOverlap
		}
		if in.Start <= missing[0].Start+0.05 && in.End >= missing[len(missing)-1].End-0.05 {
			return idx, hasPartialOverlap
		}
		if in.Start < cEnd-1e-6 && in.End > cStart+1e-6 {
			hasPartialOverlap = true
		}
	}
	return -1, hasPartialOverlap
}

func expandSpanToMinDuration(spanStart, spanEnd, minBound, maxBound float64) (float64, float64) {
	if spanEnd-spanStart >= workoutprogress.MinIntervalDurationSecs {
		return spanStart, spanEnd
	}
	mid := (spanStart + spanEnd) / 2.0
	half := workoutprogress.MinIntervalDurationSecs / 2.0
	candStart := math.Max(minBound, mid-half)
	candEnd := math.Min(maxBound, candStart+workoutprogress.MinIntervalDurationSecs)
	if candEnd-candStart < workoutprogress.MinIntervalDurationSecs {
		candStart = math.Max(minBound, candEnd-workoutprogress.MinIntervalDurationSecs)
	}
	return math.Min(spanStart, candStart), math.Max(spanEnd, candEnd)
}

func normalizeChunkFallbackEvents(ref, mov string, events []activity.Observation) ([]activity.Observation, []string) {
	out := append([]activity.Observation(nil), events...)
	refs := make([]string, 0, len(out)+1)
	refs = append(refs, ref)
	movUnit := activity.UnitForMovement(mov)
	for i := range out {
		if activity.UnitForMovement(out[i].Movement) == movUnit {
			out[i].Movement = mov
		}
		refs = append(refs, fmt.Sprintf("%s:event-%d", ref, i))
	}
	return out, refs
}

func (m *chunkFallbackMerger) splitRestInterval(chunkIdx, targetIdx int, missing []activity.Observation, ref string, cStart, cEnd float64) {
	in := &m.outIntervals[targetIdx]
	mov, concreteMissing := primaryConcreteFallbackMovement(missing)
	if mov == "" || len(concreteMissing) == 0 {
		return
	}
	// Find the original Pass 2 rest interval covering this sub-span so adjacent
	// Pass 2 exercise context remains observable even after an earlier chunk split.
	enclosingRest := *in
	for _, orig := range m.origIntervals {
		if orig.Activity == "rest" && orig.Start <= in.Start+1e-6 && orig.End >= in.End-1e-6 {
			enclosingRest = orig
			break
		}
	}
	chunk := m.canonical[chunkIdx]
	if !canSplitRestIntervalForChunkFallback(m.canonical, m.restSplitCandidates, chunkIdx, mov, m.origIntervals, enclosingRest) {
		return
	}
	restCopy := *in
	spanStart := math.Max(restCopy.Start, concreteMissing[0].Start)
	spanEnd := math.Min(restCopy.End, concreteMissing[len(concreteMissing)-1].End)
	if spanEnd <= spanStart+1e-6 {
		return
	}
	// When an immediately preceding chunk of the same set already split the left
	// side of this rest interval across a continuous chunk boundary, bridge intra-set
	// inter-rep cadence (<= 3.0s) so a single continuous set is not broken in two.
	if chunkIdx > 0 && chunksContinuousForRestSplit(m.canonical[chunkIdx-1], chunk) && targetIdx > 0 {
		prevIn := m.outIntervals[targetIdx-1]
		if prevIn.ID == fmt.Sprintf("chunk-%d", m.canonical[chunkIdx-1].ID) &&
			prevIn.Activity == "exercise" &&
			sameCanonicalMovement(prevIn.Movement, mov) &&
			math.Abs(prevIn.End-restCopy.Start) <= 1e-6 &&
			spanStart-prevIn.End <= 3.0 {
			spanStart = restCopy.Start
		}
	}
	spanStart, spanEnd = expandSpanToMinDuration(spanStart, spanEnd, math.Max(restCopy.Start, cStart), math.Min(restCopy.End, cEnd))
	events, refs := normalizeChunkFallbackEvents(ref, mov, concreteMissing)

	replacements := make([]workoutprogress.Interval, 0, 3)
	if spanStart-restCopy.Start > 1e-6 {
		pre := restCopy
		pre.End = spanStart
		replacements = append(replacements, pre)
	}
	replacements = append(replacements, workoutprogress.Interval{
		ID:               ref,
		Start:            spanStart,
		End:              spanEnd,
		Activity:         "exercise",
		Movement:         mov,
		ObservationRefs:  refs,
		RepEvents:        events,
		FormObservations: []workoutprogress.Observation{},
		ROMObservations:  []workoutprogress.Observation{},
		PaceObservations: []workoutprogress.Observation{},
	})
	if restCopy.End-spanEnd > 1e-6 {
		post := restCopy
		post.ID = restCopy.ID + ":post"
		post.Start = spanEnd
		replacements = append(replacements, post)
	}
	updated := make([]workoutprogress.Interval, 0, len(m.outIntervals)-1+len(replacements))
	updated = append(updated, m.outIntervals[:targetIdx]...)
	updated = append(updated, replacements...)
	updated = append(updated, m.outIntervals[targetIdx+1:]...)
	m.outIntervals = updated
	m.outGaps = subtractMediaSpanFromGaps(m.outGaps, spanStart, spanEnd)
}

func (m *chunkFallbackMerger) mergeIntoInterval(targetIdx int, missing []activity.Observation, ref string, cStart, cEnd float64) {
	in := &m.outIntervals[targetIdx]
	if in.Activity == "unknown" || strings.TrimSpace(in.Movement) == "" || strings.EqualFold(in.Movement, "Unknown") {
		in.Activity = "exercise"
		in.Movement = missing[0].Movement
	} else {
		compatible := make([]activity.Observation, 0, len(missing))
		for _, ev := range missing {
			if sameCanonicalMovement(in.Movement, ev.Movement) || isCompositeMovementUpgrade(in.Movement, ev.Movement) {
				compatible = append(compatible, ev)
			}
		}
		if len(compatible) == 0 {
			return
		}
		missing = compatible
		in.Movement = resolveIntervalMovementFromEvents(in.Movement, missing)
	}
	in.RepEvents = append([]activity.Observation(nil), in.RepEvents...)
	inUnit := activity.UnitForMovement(in.Movement)
	for i, ev := range missing {
		if activity.UnitForMovement(ev.Movement) == inUnit {
			ev.Movement = in.Movement
		}
		in.RepEvents = append(in.RepEvents, ev)
		in.ObservationRefs = append(in.ObservationRefs, fmt.Sprintf("%s:event-%d", ref, i))
		m.outGaps = subtractMediaSpanFromGaps(m.outGaps, ev.Start, ev.End)
	}
	sort.SliceStable(in.RepEvents, func(i, j int) bool { return in.RepEvents[i].Start < in.RepEvents[j].Start })
	m.outGaps = subtractMediaSpanFromGaps(m.outGaps, cStart, cEnd)
}

func chunkReportsTargetOutOfFrame(chunk db.ChunkAnalysisResult) bool {
	if len(chunk.MovementObservations) == 0 {
		return false
	}
	var obs activity.Observations
	if json.Unmarshal(chunk.MovementObservations, &obs) != nil {
		return false
	}
	for _, ev := range obs.Events {
		if ev.Complete {
			return false
		}
	}
	if strings.EqualFold(strings.TrimSpace(obs.TargetState), "not_visible") {
		return true
	}
	for _, u := range obs.Unassessed {
		reason := strings.ToLower(strings.TrimSpace(u.Reason))
		if strings.Contains(reason, "not_visible") ||
			strings.Contains(reason, "out_of_frame") ||
			strings.Contains(reason, "out of frame") {
			return true
		}
	}
	return false
}

func canInsertStandaloneChunkFallback(
	canonical []db.ChunkAnalysisResult,
	chunkIdx int,
	pass2Gaps []workoutprogress.Gap,
	cStart, cEnd float64,
) bool {
	chunk := canonical[chunkIdx]
	if !chunkPassingRestSplitTargetGuard(chunk) {
		return false
	}
	for _, g := range pass2Gaps {
		if g.Clock != "media" || g.Start >= cEnd-1e-6 || g.End <= cStart+1e-6 {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(g.Reason)) {
		case "not_visible", "target_not_visible", skippedNonExerciseReason:
			return false
		}
	}
	if chunkIdx > 0 && chunksContinuousForRestSplit(canonical[chunkIdx-1], chunk) &&
		chunkReportsTargetOutOfFrame(canonical[chunkIdx-1]) {
		nextHasVerifiedReps := false
		if chunkIdx+1 < len(canonical) && chunksContinuousForRestSplit(chunk, canonical[chunkIdx+1]) {
			_, nextHasVerifiedReps = decodeVerifiedChunkCompleteEvents(canonical[chunkIdx+1])
		}
		if !nextHasVerifiedReps {
			return false
		}
	}
	return true
}

func (m *chunkFallbackMerger) appendStandalone(chunkIdx int, missing []activity.Observation, ref string, cStart, cEnd float64) {
	if !canInsertStandaloneChunkFallback(m.canonical, chunkIdx, m.origGaps, cStart, cEnd) {
		return
	}

	mov := missing[0].Movement
	events, refs := normalizeChunkFallbackEvents(ref, mov, missing)
	m.outIntervals = append(m.outIntervals, workoutprogress.Interval{
		ID:               ref,
		Start:            cStart,
		End:              cEnd,
		Activity:         "exercise",
		Movement:         mov,
		ObservationRefs:  refs,
		RepEvents:        events,
		FormObservations: []workoutprogress.Observation{},
		ROMObservations:  []workoutprogress.Observation{},
		PaceObservations: []workoutprogress.Observation{},
	})
	m.outGaps = subtractMediaSpanFromGaps(m.outGaps, cStart, cEnd)
}
