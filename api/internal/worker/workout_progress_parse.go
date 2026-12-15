package worker

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

// Segment observations have no access to session history or assessment output.
const workoutObservationPrompt = `

## Independent current-window workout observations
Observe ONLY the target person in the exact current segment media bounds. Prior observations, scores, history and accumulated fatigue are not inputs. Do not produce a session score, fatigue/recovery estimate, strength conclusion or intensity interpretation here.
Append a fenced workout_observations JSON block. All timestamps are absolute FULL VIDEO media seconds, inside the current segment. Preserve complete visible repetition cycles with start/completion times and direct visual evidence; never substitute estimated counts/cadence, workout targets or missing evidence. Incomplete cycles go to unassessed with reason incomplete_cycle. For continuous timed movements (Row, Run, Echo Bike, Bike Erg, Skierg, Farmer's Carry, Handstand Walk, Yoga holds), emit the continuous observed active span with unit "seconds" rather than individual strokes or steps as unit "reps". A long segment must retain separately timed early and late/set-level direct form, ROM and pace observations when visible; do not compress them into one judgment. Do not invent an early/late change when none is visible.
Each exercise interval requires target_confirmed true and visible apparatus/body trajectory evidence. Use exercise|rest|unknown; only visibly observed rest may be rest. Cover the full current segment continuously from start to end without leaving uncovered time between intervals or unassessed spans: emit activity "rest" with target_confirmed true for visible standing, breathing or walking transitions between stations, and use unassessed only when target identity or visibility prevents classification. Camera/identity ambiguity and omitted time are unknown/unassessed, never rest or zero. User workout/load hints are plans, not performed evidence. Describe spinal/pelvic position only as visible and movement-specific; video cannot establish abdominal pressure, muscle activation or diagnosis.
Every evidence string must describe visible positions, trajectories, completed cycles or timed pauses. Do not attribute a change to fatigue, reduced strength/force/power, weak muscles, compensation, pain, recovery or breathing intent, including hedged explanations. A slower cycle or wider stance is an observation, not proof of its cause.
Schema:
` + "```workout_observations\n" + `{"intervals":[{"start_secs":0.0,"end_secs":5.0,"activity":"exercise","movement":"Power Clean","target_confirmed":true,"rep_events":[{"movement":"Power Clean","unit":"reps","start_secs":1.0,"end_secs":2.0,"complete":true,"evidence":"visible full lift and catch"}],"form_observations":[{"start_secs":1.0,"end_secs":2.0,"evidence":"direct visible form"}],"rom_observations":[],"pace_observations":[]}],"unassessed":[{"clock":"media","start_secs":5.0,"end_secs":6.0,"reason":"not_visible"}]}` + "\n```\n" + `Use empty arrays when no valid observation exists. The schema example is not evidence and its timestamps must not be copied.`

var workoutObservationBlock = regexp.MustCompile("(?is)```workout_observations\\s*(.*?)\\s*```")

type workoutObservationInterval struct {
	workoutprogress.Interval
	TargetConfirmed bool `json:"target_confirmed"`
}

// parseWorkoutObservations never reads prose, estimated signals or previous state.
func parseWorkoutObservations(text string, seg Segment, index int) ([]workoutprogress.Interval, []workoutprogress.Gap) {
	start, e1 := parseTimestampToSeconds(seg.Start)
	end, e2 := parseTimestampToSeconds(seg.End)
	if e1 != nil || e2 != nil {
		return nil, nil
	}
	return parseWorkoutObservationsInBounds(text, start, end, index)
}

func parseWorkoutObservationsInBounds(text string, start, end float64, index int) ([]workoutprogress.Interval, []workoutprogress.Gap) {
	if !activity.ValidInterval(start, end) {
		return nil, nil
	}
	unknown := func(reason string) ([]workoutprogress.Interval, []workoutprogress.Gap) {
		return nil, []workoutprogress.Gap{{Start: start, End: end, Clock: "media", Reason: reason}}
	}
	match := workoutObservationBlock.FindStringSubmatch(text)
	if len(match) != 2 {
		return unknown("observations_not_available")
	}
	var raw struct {
		Intervals  []workoutObservationInterval `json:"intervals"`
		Unassessed []workoutprogress.Gap        `json:"unassessed"`
	}
	if json.Unmarshal([]byte(match[1]), &raw) != nil || raw.Intervals == nil || raw.Unassessed == nil {
		return unknown("invalid_observation_response")
	}
	var intervals []workoutprogress.Interval
	var gaps []workoutprogress.Gap
	for i, item := range raw.Intervals {
		item.Start, item.End = normalizeSegmentBounds(item.Start, item.End, start, end)
		if !activity.ValidInterval(item.Start, item.End) || item.Start < start || item.End > end {
			gaps = append(gaps, localizedProgressGap(item.Start, item.End, start, end, "invalid_observation_bounds"))
			continue
		}
		in := item.Interval
		in.ID = fmt.Sprintf("segment-%d:interval-%d", index, i)
		in.ObservationRefs = []string{in.ID}
		in.Load, in.CaptureStart, in.CaptureEnd = nil, nil, nil // observers cannot confirm load or clocks
		if !item.TargetConfirmed || (in.Activity != "exercise" && in.Activity != "rest") {
			in.Activity, in.Movement = "unknown", ""
			in.RepEvents = []activity.Observation{}
			in.FormObservations, in.ROMObservations, in.PaceObservations = nil, nil, nil
			gaps = append(gaps, workoutprogress.Gap{Start: in.Start, End: in.End, Clock: "media", Reason: "unconfirmed_target_or_activity"})
		} else {
			if in.Activity == "rest" {
				in.Movement = ""
			} else {
				canonical := activity.CanonicalMovement(in.Movement)
				if canonical != "" {
					in.Movement = canonical
				}
				for k := range in.RepEvents {
					in.RepEvents[k].Start, in.RepEvents[k].End = normalizeSegmentBounds(in.RepEvents[k].Start, in.RepEvents[k].End, start, end)
				}
				in.Movement = resolveIntervalMovementFromEvents(in.Movement, in.RepEvents)
				if strings.TrimSpace(in.Movement) == "" || video_analysis.IsNonExerciseMovement(in.Movement) {
					in.Activity, in.Movement = "unknown", ""
					in.RepEvents = []activity.Observation{}
					gaps = append(gaps, workoutprogress.Gap{Start: in.Start, End: in.End, Clock: "media", Reason: "unknown_movement"})
				}
			}
			in.FormObservations = boundedProgressObservations(normalizeObservationSliceBounds(in.FormObservations, start, end), in.Start, in.End)
			in.ROMObservations = boundedProgressObservations(normalizeObservationSliceBounds(in.ROMObservations, start, end), in.Start, in.End)
			in.PaceObservations = boundedProgressObservations(normalizeObservationSliceBounds(in.PaceObservations, start, end), in.Start, in.End)
			events := make([]activity.Observation, 0, len(in.RepEvents))
			for j, event := range in.RepEvents {
				if !activity.ValidInterval(event.Start, event.End) || event.Start < start || event.End > end || strings.TrimSpace(event.Evidence) == "" {
					gaps = append(gaps, localizedProgressGap(event.Start, event.End, in.Start, in.End, "invalid_event_bounds_or_evidence"))
					continue
				}
				eventCanonical := activity.CanonicalMovement(event.Movement)
				if in.Movement != "" && eventCanonical != activity.CanonicalMovement(in.Movement) {
					if eventCanonical != "" && !video_analysis.IsNonExerciseMovement(eventCanonical) && activity.UnitForMovement(eventCanonical) == activity.UnitForMovement(in.Movement) {
						if isCompositeMovementUpgrade(in.Movement, eventCanonical) {
							in.Movement = eventCanonical
						}
						event.Movement = in.Movement
					} else {
						gaps = append(gaps, workoutprogress.Gap{Start: event.Start, End: event.End, Clock: "media", Reason: "event_movement_conflict"})
						continue
					}
				}
				events = append(events, event)
				in.ObservationRefs = append(in.ObservationRefs, fmt.Sprintf("%s:event-%d", in.ID, j))
			}
			in.RepEvents = events
		}
		intervals = append(intervals, in)
	}
	for _, gap := range raw.Unassessed {
		if gap.Clock == "media" {
			gap.Start, gap.End = normalizeSegmentBounds(gap.Start, gap.End, start, end)
		}
		if gap.Clock == "media" && activity.ValidInterval(gap.Start, gap.End) && gap.Start >= start && gap.End <= end && strings.TrimSpace(gap.Reason) != "" {
			gaps = append(gaps, gap)
		} else {
			gaps = append(gaps, localizedProgressGap(gap.Start, gap.End, start, end, "invalid_unassessed_bounds"))
		}
	}
	// Domain validation reuses activity.Decode/Own, including incomplete cycles.
	validated := workoutprogress.Build(intervals, gaps, "segment-observations")
	return validated.Intervals, validated.Unassessed
}

// normalizeSegmentBounds shifts clip-relative timestamps (0..segDuration) to
// full-video media seconds when the segment starts after its own duration.
func normalizeSegmentBounds(s, e, segStart, segEnd float64) (float64, float64) {
	segDuration := segEnd - segStart
	if segStart > 0 && activity.ValidInterval(s, e) && e <= segDuration+1e-6 && e <= segStart {
		return s + segStart, e + segStart
	}
	return s, e
}

func normalizeObservationSliceBounds(items []workoutprogress.Observation, segStart, segEnd float64) []workoutprogress.Observation {
	if len(items) == 0 {
		return items
	}
	out := make([]workoutprogress.Observation, len(items))
	for i, item := range items {
		item.Start, item.End = normalizeSegmentBounds(item.Start, item.End, segStart, segEnd)
		out[i] = item
	}
	return out
}

func sameCanonicalMovement(a, b string) bool {
	ca, cb := activity.CanonicalMovement(a), activity.CanonicalMovement(b)
	if ca != "" && cb != "" {
		return strings.EqualFold(ca, cb)
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func isCompositeMovementUpgrade(base, candidate string) bool {
	b := strings.ToLower(strings.TrimSpace(activity.CanonicalMovement(base)))
	c := strings.ToLower(strings.TrimSpace(activity.CanonicalMovement(candidate)))
	if b == "" || c == "" || b == c {
		return false
	}
	if (strings.Contains(c, "clean & jerk") || strings.Contains(c, "clean and jerk")) &&
		!strings.Contains(b, "clean & jerk") && !strings.Contains(b, "clean and jerk") &&
		(strings.Contains(b, "clean") || strings.Contains(b, "jerk")) {
		return true
	}
	if (c == "thruster" || c == "cluster") && (strings.Contains(b, "front squat") || strings.Contains(b, "push press") || strings.Contains(b, "clean")) {
		return true
	}
	switch c {
	case "burpee broad jump":
		return b == "burpee" || b == "broad jump"
	case "bar-facing burpee", "burpee over bar":
		return b == "burpee"
	}
	return false
}

func resolveIntervalMovementFromEvents(intervalMovement string, events []activity.Observation) string {
	current := strings.TrimSpace(intervalMovement)
	if canonical := activity.CanonicalMovement(current); canonical != "" {
		current = canonical
	}
	agreed := ""
	for _, ev := range events {
		evCanon := activity.CanonicalMovement(ev.Movement)
		if evCanon == "" || video_analysis.IsNonExerciseMovement(evCanon) {
			continue
		}
		if isCompositeMovementUpgrade(current, evCanon) {
			return evCanon
		}
		if agreed == "" {
			agreed = evCanon
		} else if agreed != evCanon {
			agreed = "*"
		}
	}
	if agreed != "" && agreed != "*" && agreed != current {
		if current == "" || video_analysis.IsNonExerciseMovement(current) || !isCompositeMovementUpgrade(agreed, current) {
			return agreed
		}
	}
	return current
}

// A rejected entry voids only the part of the window it claimed, so one malformed
// sibling cannot erase valid repetitions. Unlocatable entries void the window.
func localizedProgressGap(claimedStart, claimedEnd, start, end float64, reason string) workoutprogress.Gap {
	gapStart, gapEnd := math.Max(claimedStart, start), math.Min(claimedEnd, end)
	if !activity.ValidInterval(gapStart, gapEnd) {
		gapStart, gapEnd = start, end
	}
	return workoutprogress.Gap{Start: gapStart, End: gapEnd, Clock: "media", Reason: reason}
}

func boundedProgressObservations(items []workoutprogress.Observation, start, end float64) []workoutprogress.Observation {
	out := make([]workoutprogress.Observation, 0, len(items))
	for _, item := range items {
		if activity.ValidInterval(item.Start, item.End) && item.Start >= start && item.End <= end && strings.TrimSpace(item.Evidence) != "" {
			out = append(out, item)
		}
	}
	return out
}
