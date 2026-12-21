// Package activity counts visible movement cycles independently of coaching,
// workout targets, legacy rep estimates, and muscle-load calculations.
package activity

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/wod-strategist/api/internal/movement"
)

const Version = 1
const boundaryRoundingTolerance = 0.02

type LocalizedText struct {
	KO string `json:"ko"`
	EN string `json:"en"`
}

type CaptureAssessment struct {
	State    string        `json:"state"`
	Issue    string        `json:"issue,omitempty"`
	Evidence string        `json:"evidence,omitempty"`
	Advice   LocalizedText `json:"advice"`
}

type Interval struct {
	Start    float64 `json:"start_secs"`
	End      float64 `json:"end_secs"`
	Reason   string  `json:"reason"`
	Movement string  `json:"movement,omitempty"`
}

// InvalidUnassessedIntervalError contains only timing diagnostics, never model text.
type InvalidUnassessedIntervalError struct {
	Index                  int
	Start, End             float64
	WindowStart, WindowEnd float64
	MissingReason          bool
	MissingBounds          bool
}

func (e *InvalidUnassessedIntervalError) Error() string {
	msg := fmt.Sprintf("invalid unassessed interval: unassessed[%d] start_secs=%g end_secs=%g window=[%g,%g] missing_reason=%t",
		e.Index, e.Start, e.End, e.WindowStart, e.WindowEnd, e.MissingReason)
	if e.MissingBounds {
		msg += " missing_bounds=true"
	}
	return msg
}

type Observation struct {
	Movement string  `json:"movement"`
	Unit     string  `json:"unit"` // reps or seconds
	Start    float64 `json:"start_secs"`
	End      float64 `json:"end_secs"`
	Complete bool    `json:"complete"`
	Evidence string  `json:"evidence"`
}

type Observations struct {
	DurationSecs  float64       `json:"duration_secs"`
	Version       int           `json:"version"`
	TargetState   string        `json:"target_state"`   // identified, ambiguous, not_visible, unknown
	ActivityState string        `json:"activity_state"` // exercise, rest, unknown
	Events        []Observation `json:"events"`
	Unassessed    []Interval    `json:"unassessed"`
}

func Unknown(start, end float64, reason string) Observations {
	return UnknownWithMovement(start, end, reason, "")
}

func UnknownWithMovement(start, end float64, reason, movement string) Observations {
	return Observations{
		DurationSecs:  end - start,
		Version:       Version,
		TargetState:   "unknown",
		ActivityState: "unknown",
		Events:        []Observation{},
		Unassessed:    []Interval{{Start: start, End: end, Reason: reason, Movement: movement}},
	}
}

func ConfirmedRest(duration float64) Observations {
	if math.IsNaN(duration) || math.IsInf(duration, 0) || duration < 0 {
		duration = 0
	}
	return Observations{
		DurationSecs:  duration,
		Version:       Version,
		TargetState:   "identified",
		ActivityState: "rest",
		Events:        []Observation{},
		Unassessed:    []Interval{},
	}
}

func ConfirmedNotVisible(start, end float64, sensorActive bool) Observations {
	dur := 0.0
	unassessed := []Interval{}
	reason := "target_not_visible"
	if sensorActive {
		reason = "target_not_visible_sensor_active"
	}
	if ValidInterval(start, end) {
		dur = end - start
		unassessed = []Interval{{Start: start, End: end, Reason: reason}}
	}
	return Observations{
		DurationSecs:  dur,
		Version:       Version,
		TargetState:   "not_visible",
		ActivityState: "unknown",
		Events:        []Observation{},
		Unassessed:    unassessed,
	}
}

func observedMovements(events []Observation, unassessed []Interval) string {
	seen := map[string]bool{}
	var list []string
	for _, e := range events {
		m := strings.TrimSpace(e.Movement)
		if m != "" && !seen[m] {
			seen[m] = true
			list = append(list, m)
		}
	}
	for _, u := range unassessed {
		m := strings.TrimSpace(u.Movement)
		if m != "" && !seen[m] {
			seen[m] = true
			list = append(list, m)
		}
	}
	return strings.Join(list, ", ")
}

func ValidInterval(start, end float64) bool {
	return !math.IsNaN(start) && !math.IsNaN(end) && !math.IsInf(start, 0) && !math.IsInf(end, 0) && start >= 0 && end > start
}

func CanonicalMovement(raw string) string {
	return movement.Canonical(raw)
}

// UnitForMovement is intentionally explicit for non-cycle activities. Unsupported
// names cannot quietly create a count. Distinct catalog variants stay distinct.
func UnitForMovement(name string) string {
	switch name {
	case "Farmer's Carry", "Handstand Walk", "Row", "Echo Bike", "Bike Erg", "Skierg", "Run", "Surfing", "Paddle", "Yoga":
		return "seconds"
	}
	if movement.IsWalkingLunge(name) {
		return "seconds"
	}
	for _, group := range movement.MovementGroups {
		if group.Category == "Yoga" {
			for _, candidate := range group.Movements {
				if candidate == name && name != "Sun Salutation" {
					return "seconds"
				}
			}
		}
	}
	return "reps"
}

// Decode rejects malformed/overlapping evidence; it never fills unknown counts.
// Times are chunk-local during capture and absolute media seconds during review.
func Decode(raw []byte, start, end float64) (Observations, error) {
	var doc Observations
	var rawFields struct {
		Version    *int `json:"version"`
		Unassessed []struct {
			Start *float64 `json:"start_secs"`
			End   *float64 `json:"end_secs"`
		} `json:"unassessed"`
	}
	if !ValidInterval(start, end) {
		return Unknown(start, end, "invalid_observations"), fmt.Errorf("invalid movement observations: invalid interval [%.3f, %.3f]", start, end)
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Unknown(start, end, "invalid_observations"), fmt.Errorf("invalid movement observations: malformed json: %w", err)
	}
	if err := json.Unmarshal(raw, &rawFields); err != nil {
		return Unknown(start, end, "invalid_observations"), fmt.Errorf("invalid movement observations: invalid version field: %w", err)
	}
	if doc.Events == nil || doc.Unassessed == nil {
		return Unknown(start, end, "invalid_observations"), fmt.Errorf("invalid movement observations: missing required arrays (events_nil=%t, unassessed_nil=%t)", doc.Events == nil, doc.Unassessed == nil)
	}
	if rawFields.Version == nil {
		doc.Version = Version
	} else if *rawFields.Version != Version {
		return Unknown(start, end, "invalid_observations"), fmt.Errorf("invalid movement observations: unsupported version %d", *rawFields.Version)
	}

	doc.DurationSecs = end - start
	switch doc.TargetState {
	case "identified", "ambiguous", "not_visible", "unknown":
	default:
		return Unknown(start, end, "invalid_target"), errors.New("invalid target state")
	}

	switch doc.ActivityState {
	case "exercise", "rest", "unknown":
	default:
		return Unknown(start, end, "invalid_activity"), errors.New("invalid activity state")
	}

	if doc.TargetState != "identified" || doc.ActivityState == "unknown" {
		m := observedMovements(doc.Events, doc.Unassessed)
		reason := "unassessable_target_or_activity"
		if doc.TargetState == "not_visible" {
			reason = "target_not_visible"
		}
		out := UnknownWithMovement(start, end, reason, m)
		if doc.TargetState == "not_visible" || doc.TargetState == "ambiguous" {
			out.TargetState = doc.TargetState
		}
		return out, nil
	}

	if doc.ActivityState == "rest" && len(doc.Events) > 0 {
		return Unknown(start, end, "conflicting_activity"), errors.New("events during rest")
	}

	sort.Slice(doc.Events, func(i, j int) bool { return doc.Events[i].Start < doc.Events[j].Start })
	previousEnd := start
	accepted := make([]Observation, 0, len(doc.Events))
	for i := range doc.Events {
		// to update the value in place, event is passed by value
		doc.Events[i].Start, doc.Events[i].End = alignToWindow(doc.Events[i].Start, doc.Events[i].End, start, end)
		event := doc.Events[i]

		if !ValidInterval(event.Start, event.End) ||
			event.Start < start || event.End > end ||
			event.Start < previousEnd || strings.TrimSpace(event.Evidence) == "" {
			return Unknown(start, end, "invalid_event"), errors.New("invalid or overlapping event")
		}

		previousEnd = event.End
		rawMovement := event.Movement
		event.Movement = CanonicalMovement(event.Movement)
		if event.Movement == "" || event.Unit != UnitForMovement(event.Movement) {
			reason := "unsupported_movement_or_unit"
			if event.Movement != "" {
				reason = "unit_mismatch"
			}
			doc.Unassessed = append(doc.Unassessed, Interval{Start: event.Start, End: event.End, Reason: reason, Movement: rawMovement})
			continue
		}

		if !event.Complete {
			if event.Unit == "seconds" {
				event.Complete = true
			} else {
				doc.Unassessed = append(doc.Unassessed, Interval{Start: event.Start, End: event.End, Reason: "incomplete_cycle", Movement: event.Movement})
				continue
			}
		}

		accepted = append(accepted, event)
	}

	remainingGaps := make([]Interval, 0, len(doc.Unassessed))
	for i, rawGap := range doc.Unassessed {
		reason := strings.TrimSpace(rawGap.Reason)
		if i < len(rawFields.Unassessed) && (rawFields.Unassessed[i].Start == nil || rawFields.Unassessed[i].End == nil) {
			return Unknown(start, end, "invalid_gap"), &InvalidUnassessedIntervalError{
				Index: i, Start: rawGap.Start, End: rawGap.End,
				WindowStart: start, WindowEnd: end, MissingReason: reason == "",
				MissingBounds: true,
			}
		}
		if isFinite(rawGap.Start) && isFinite(rawGap.End) &&
			rawGap.Start == rawGap.End &&
			rawGap.Start >= 0 &&
			rawGap.Start >= start-boundaryRoundingTolerance &&
			rawGap.End <= end+boundaryRoundingTolerance &&
			reason == "unreadable_frame" {
			continue
		}
		gap := rawGap
		gap.Reason = reason
		gap.Start, gap.End = alignToWindow(gap.Start, gap.End, start, end)
		if !ValidInterval(gap.Start, gap.End) || gap.Start < start || gap.End > end || gap.Reason == "" {
			return Unknown(start, end, "invalid_gap"), &InvalidUnassessedIntervalError{
				Index: i, Start: rawGap.Start, End: rawGap.End,
				WindowStart: start, WindowEnd: end, MissingReason: gap.Reason == "",
			}
		}

		if gap.Reason == "unsupported_movement_or_unit" && gap.Movement != "" {
			canonical := CanonicalMovement(gap.Movement)
			if canonical != "" {
				unit := UnitForMovement(canonical)
				accepted = append(accepted, Observation{
					Start:    gap.Start,
					End:      gap.End,
					Movement: canonical,
					Unit:     unit,
					Complete: true,
					Evidence: "canonical movement: " + canonical,
				})
				continue
			}
		}

		remainingGaps = append(remainingGaps, gap)
	}

	doc.Unassessed = remainingGaps
	sort.Slice(accepted, func(i, j int) bool { return accepted[i].Start < accepted[j].Start })

	// A claimed event intersecting an unassessable interval is not countable.
	doc.Events = nil
	prevEnd := start
	for _, event := range accepted {
		if event.Start < prevEnd {
			continue
		}
		clear := true
		for _, gap := range doc.Unassessed {
			if event.Start < gap.End && event.End > gap.Start {
				clear = false
				break
			}
		}
		if clear {
			doc.Events = append(doc.Events, event)
			prevEnd = event.End
		}
	}

	if doc.Events == nil {
		doc.Events = []Observation{}
	}

	if doc.ActivityState == "exercise" && len(doc.Events) == 0 && len(doc.Unassessed) == 0 {
		doc.Unassessed = append(doc.Unassessed, Interval{Start: start, End: end, Reason: "no_countable_evidence"})
	}
	return doc, nil
}

// Own assigns a repeated cycle to the interval in which it completes: (start,end].
// Duration observations are clipped, so overlapping review context is never added.
func Own(doc Observations, start, end float64) Observations {
	result := doc
	if ValidInterval(start, end) {
		result.DurationSecs = end - start
	}
	result.Events = []Observation{}
	result.Unassessed = []Interval{}
	for _, event := range doc.Events {
		if event.Unit == "reps" {
			if event.End > start && event.End <= end {
				result.Events = append(result.Events, event)
			}
		} else {
			event.Start = math.Max(event.Start, start)
			event.End = math.Min(event.End, end)
			if event.End > event.Start {
				result.Events = append(result.Events, event)
			}
		}
	}
	for _, gap := range doc.Unassessed {
		gap.Start = math.Max(gap.Start, start)
		gap.End = math.Min(gap.End, end)
		if gap.End > gap.Start {
			result.Unassessed = append(result.Unassessed, gap)
		}
	}
	return result
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func alignToWindow(start, end, winStart, winEnd float64) (float64, float64) {
	if start >= 0 && start < winStart && winStart-start <= boundaryRoundingTolerance {
		start = winStart
	}
	if end > winEnd && end-winEnd <= boundaryRoundingTolerance {
		end = winEnd
	}
	return start, end
}
