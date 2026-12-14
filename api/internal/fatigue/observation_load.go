package fatigue

import (
	"encoding/json"
	"math"
	"sort"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/movement"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

// SessionLoadInput holds all available inputs for computing a session's muscle loads.
// Observation-based calculation (v3) prioritizes WorkoutProgressJSON + ConfirmedRecords
// + NormalizedWorkoutJSON, falling back to legacy SessionScoreJSON (v2) when no valid
// exercise intervals are present.
type SessionLoadInput struct {
	WorkoutProgressJSON   []byte
	ConfirmedRecords      []db.PerformanceRecord
	NormalizedWorkoutJSON string
	SessionScoreJSON      string
	ProfileWeightKg       *float64 // Reserved for Phase 2 bodyweight-relative load scaling
}

// SessionLoadResult contains saturated 0-100 display loads, raw stimulus loads for
// 7-day readiness accumulation, and the calculation version used (3=observation, 2=legacy).
type SessionLoadResult struct {
	Loads              map[string]float64
	RawLoads           map[string]float64
	CalculationVersion int
}

// ResolvedLoad holds a resolved weight in kilograms and its optional basis ("total" | "per_implement").
type ResolvedLoad struct {
	KG    float64
	Basis string
}

// ConfirmedRecordIndex indexes valid confirmed PerformanceRecords for a single progress SourceVersion.
type ConfirmedRecordIndex struct {
	ByIntervalID   map[string]db.PerformanceRecord
	ByMovementLoad map[string]ResolvedLoad
	windows        []workoutprogress.Record
}

// ResolveNormalizedWorkoutLoads parses a normalized_workout JSON array into a map of
// normalized movement key -> average weight_kg across valid entries for each movement.
func ResolveNormalizedWorkoutLoads(raw string) map[string]float64 {
	normalizedWorkouts := []db.NormalizedMovement{}
	err := json.Unmarshal([]byte(raw), &normalizedWorkouts)
	if err != nil {
		return map[string]float64{}
	}

	totals := map[string][]float64{}
	for _, workout := range normalizedWorkouts {
		rawKey := movement.NormalizeKey(workout.Movement)
		canonicalName := workout.Movement
		if canonical := movement.Canonical(workout.Movement); canonical != "" {
			canonicalName = canonical
		}

		key := movement.NormalizeKey(canonicalName)

		if IsNonLoadMovement(rawKey) || IsNonLoadMovement(key) {
			continue
		}

		if workout.WeightKG == nil || *workout.WeightKG <= 0.0 {
			continue
		}

		entry := totals[key]
		entry = append(entry, *workout.WeightKG)
		totals[key] = entry
	}

	resolvedLoads := make(map[string]float64, len(totals))
	for key, weights := range totals {
		resolvedLoads[key] = averageFloats(weights)
	}

	return resolvedLoads
}

// IndexConfirmedRecords filters confirmed PerformanceRecords matching sourceVersion
// into interval overrides and averaged per-movement loads.
func IndexConfirmedRecords(records []db.PerformanceRecord, sourceVersion string) ConfirmedRecordIndex {
	result := ConfirmedRecordIndex{
		ByIntervalID:   map[string]db.PerformanceRecord{},
		ByMovementLoad: map[string]ResolvedLoad{},
	}

	if sourceVersion == "" {
		return result
	}

	// Apply the same supersession rules as performance history before propagating
	// a movement's load. An older covered set must not affect another interval.
	candidates := make([]workoutprogress.Record, 0, len(records))
	rowIndex := make(map[string]int, len(records))
	for i, record := range records {
		if !record.IsConfirmed() || record.SourceVersion != sourceVersion {
			continue
		}
		rowIndex[record.IntervalID] = i
		candidates = append(candidates, workoutprogress.Record{
			ID: record.ID, SessionID: record.SessionID, IntervalID: record.IntervalID,
			Status: record.Status, ConfirmedAt: record.ConfirmedAt, PerformedAt: record.PerformedAt,
			Start: record.StartSecs, End: record.EndSecs, ElapsedSeconds: record.ElapsedSeconds,
			Measurement: record.Measurement, Movement: record.Movement,
		})
	}
	active := workoutprogress.ActiveRecords(candidates)
	sort.Slice(active, func(i, j int) bool {
		if active[i].Start == active[j].Start {
			return active[i].IntervalID < active[j].IntervalID
		}
		return active[i].Start < active[j].Start
	})

	weights := map[string][]float64{}
	for _, window := range active {
		record := records[rowIndex[window.IntervalID]]
		result.ByIntervalID[record.IntervalID] = record
		if activity.ValidInterval(window.Start, window.End) {
			result.windows = append(result.windows, window)
		}
		if workoutprogress.NormalizedOutcome(record.Outcome) != "completed" {
			continue
		}

		kg, basis, ok := record.GetLoadIfExists()
		if !ok {
			continue
		}

		canonicalMov := record.Movement
		if canonical := movement.Canonical(record.Movement); canonical != "" {
			canonicalMov = canonical
		}
		normalizedMovement := movement.NormalizeKey(canonicalMov)
		profile := GetMovementProfile(canonicalMov)
		weights[normalizedMovement] = append(weights[normalizedMovement], profile.referenceBasisKg(kg, basis))
	}

	for movKey, movWeights := range weights {
		result.ByMovementLoad[movKey] = ResolvedLoad{KG: averageFloats(movWeights), Basis: GetMovementProfile(movKey).RefBasis}
	}

	return result
}

// ComputeIntervalRawStrain computes the canonical movement label and raw stimulus strain
// for a single workoutprogress.Interval after applying confirmed overrides and 4-tier load resolution.
func ComputeIntervalRawStrain(
	interval workoutprogress.Interval,
	confirmed ConfirmedRecordIndex,
	normalizedLoads map[string]float64,
	profileWeightKg *float64,
) (string, float64, bool) {
	if interval.Activity != "exercise" {
		return "", 0, false
	}

	confirmedRecord, hasRecord := confirmed.ByIntervalID[interval.ID]
	var recordPtr *db.PerformanceRecord
	if hasRecord {
		if workoutprogress.NormalizedOutcome(confirmedRecord.Outcome) != "completed" {
			return "", 0, false
		}

		recordPtr = &confirmedRecord
	}

	rawName := interval.Movement
	if hasRecord && confirmedRecord.Movement != "" {
		rawName = confirmedRecord.Movement
	}

	if rawName == "" {
		return "", 0, false
	}

	canonicalName := rawName
	if canonical := movement.Canonical(rawName); canonical != "" {
		canonicalName = canonical
	}

	key := movement.NormalizeKey(canonicalName)
	if IsNonLoadMovement(movement.NormalizeKey(rawName)) || IsNonLoadMovement(key) {
		return "", 0, false
	}

	profile := GetMovementProfile(canonicalName)

	baseStrain, ok := computeIntervalBaseStrain(interval, profile, recordPtr)
	if !ok {
		return "", 0, false
	}

	loadKg, loadBasis := loadIntervalLoad(interval, key, confirmed, profile, recordPtr, normalizedLoads)
	loadFactor := ComputeLoadFactor(loadKg, loadBasis, profile, profileWeightKg)

	return canonicalName, baseStrain * loadFactor, true
}

func computeIntervalBaseStrain(
	interval workoutprogress.Interval,
	profile MovementLoadProfile,
	record *db.PerformanceRecord,
) (float64, bool) {
	durSecs := 0.0
	for _, event := range interval.RepEvents {
		if event.Unit == "seconds" && event.End > event.Start {
			durSecs += event.End - event.Start
		}
	}
	if durSecs <= 0 {
		durSecs = interval.End - interval.Start
	}

	// Row, Bike kind of movements
	if profile.TimedOnly {
		if durSecs <= 0 {
			return 0, false
		}
		strain := (durSecs / 60.0) * profile.StrainPerMin
		return strain, true
	}

	// user-confirmed reps
	if reps, ok := record.GetRepsIfExists(); ok {
		if reps <= 0 {
			return 0, false
		}

		strain := float64(reps) * profile.StrainPerRep
		return strain, true
	}

	// not user comfirmed yet, observed by AI activity recognition
	observedReps := 0
	for _, event := range interval.RepEvents {
		if event.Complete && event.Unit == "reps" {
			observedReps++
		}
	}

	if observedReps > 0 {
		strain := float64(observedReps) * profile.StrainPerRep
		return strain, true
	}

	if durSecs <= 0 {
		return 0, false
	}
	return (durSecs / 60.0) * profile.StrainPerMin, true
}

func loadIntervalLoad(
	interval workoutprogress.Interval,
	key string,
	confirmed ConfirmedRecordIndex,
	profile MovementLoadProfile,
	record *db.PerformanceRecord,
	normalizedLoads map[string]float64,
) (float64, string) {
	// A confirmed null load explicitly means no external weight.
	if record != nil {
		loadKg, loadBasis, _ := record.GetLoadIfExists()
		return loadKg, loadBasis
	}

	// load from movement
	if load, ok := confirmed.ByMovementLoad[key]; ok {
		return load.KG, load.Basis
	}

	// load from interval
	if kgPtr := workoutprogress.Kilograms(interval.Load); kgPtr != nil && *kgPtr > 0 {
		return *kgPtr, interval.Load.Basis
	}

	if kg, ok := normalizedLoads[key]; ok {
		return kg, profile.RefBasis
	}

	return 0, ""
}

func averageFloats(floats []float64) float64 {
	if len(floats) == 0 {
		return 0.0
	}
	sum := 0.0

	for _, f := range floats {
		sum += f
	}
	return sum / float64(len(floats))
}

// A confirmation's ID points to its anchor, but its media range can cover
// several intervals or a user-identified gap. Count each window once and
// retain only the portions of the original observations outside all windows.
func loadIntervals(observed []workoutprogress.Interval, windows []workoutprogress.Record) []workoutprogress.Interval {
	if len(windows) == 0 {
		return observed
	}
	out := make([]workoutprogress.Interval, len(windows), len(windows)+len(observed))
	for i, w := range windows {
		// The synthetic interval represents duration only. Keep the actual
		// media bounds in windows for matching and clipping observations.
		duration := w.ElapsedSeconds
		if !isFinitePositive(duration) {
			duration = w.End - w.Start
		}
		out[i] = workoutprogress.Interval{ID: w.IntervalID, Activity: "exercise", Movement: w.Movement, End: duration}
	}

	first := 0
	for _, in := range observed {
		for first < len(windows) && windows[first].End <= in.Start {
			first++
		}
		if first == len(windows) || windows[first].Start >= in.End {
			out = append(out, in)
			continue
		}
		cursor := in.Start
		for i := first; i < len(windows) && windows[i].Start < in.End; i++ {
			w := windows[i]
			if in.Activity == "rest" && w.Measurement == "window" && in.ID != w.IntervalID {
				// Match Confirm's time base. Non-identity capture mappings
				// are valid only for wholly included source intervals.
				rest := min(in.End, w.End) - max(in.Start, w.Start)
				if w.ElapsedSeconds > 0 && in.CaptureStart != nil && in.CaptureEnd != nil && in.Start >= w.Start && in.End <= w.End {
					rest = *in.CaptureEnd - *in.CaptureStart
				}
				out[i].End -= rest
			}
			out = appendObservedSlice(out, in, cursor, w.Start)
			cursor = max(cursor, w.End)
		}
		out = appendObservedSlice(out, in, cursor, in.End)
	}
	return out
}

func appendObservedSlice(out []workoutprogress.Interval, in workoutprogress.Interval, start, end float64) []workoutprogress.Interval {
	if start >= end || in.Activity != "exercise" {
		return out
	}
	if len(in.RepEvents) > 0 {
		// Completion belongs to (start,end]. Do not switch to a duration
		// estimate if all of the original evidence was inside a confirmation.
		in.RepEvents = activity.Own(activity.Observations{Events: in.RepEvents}, start, end).Events
		if len(in.RepEvents) == 0 {
			return out
		}
	}
	in.ID = "" // Never reapply the anchor's override to an uncovered slice.
	in.Start, in.End = start, end
	return append(out, in)
}

// ComputeSessionMuscleLoadsFromInput computes session muscle loads from observed
// workout progress, user-confirmed performance records, and normalized workout weights.
func ComputeSessionMuscleLoadsFromInput(in SessionLoadInput) (SessionLoadResult, bool) {
	progress, err := workoutprogress.Decode(in.WorkoutProgressJSON)
	confirmed := IndexConfirmedRecords(in.ConfirmedRecords, progress.SourceVersion)
	if err != nil || (len(progress.Intervals) == 0 && len(confirmed.windows) == 0) {
		// fallback to legacy v2
		loads, ok := ComputeSessionMuscleLoads(in.SessionScoreJSON)
		if !ok {
			return SessionLoadResult{}, false
		}
		return SessionLoadResult{Loads: loads, CalculationVersion: 2}, true
	}

	normalizedLoads := ResolveNormalizedWorkoutLoads(in.NormalizedWorkoutJSON)

	rawLoads := make(map[string]float64, len(AllMuscleGroups))
	loads := make(map[string]float64, len(AllMuscleGroups))
	validAny := false

	for _, interval := range loadIntervals(progress.Intervals, confirmed.windows) {
		canonicalName, strain, ok := ComputeIntervalRawStrain(interval, confirmed, normalizedLoads, in.ProfileWeightKg)
		if !ok {
			continue
		}

		validAny = true
		weights := GetMovementWeights(canonicalName)
		rawLoads[GroupShouldersPush] += strain * weights.ShouldersPush
		rawLoads[GroupUpperPullGrip] += strain * weights.UpperPullGrip
		rawLoads[GroupPosteriorChain] += strain * weights.PosteriorChain
		rawLoads[GroupQuadsSquat] += strain * weights.QuadsSquat
		rawLoads[GroupCoreMidline] += strain * weights.CoreMidline
		rawLoads[GroupCardioMetabolic] += strain * weights.CardioMetabolic
	}

	if !validAny {
		return SessionLoadResult{}, false
	}

	for _, groupName := range AllMuscleGroups {
		rawLoads[groupName] = math.Round(rawLoads[groupName]*100) / 100
		loads[groupName] = SaturateMuscleScore(rawLoads[groupName], SessionSaturationK)
	}

	return SessionLoadResult{
		Loads:              loads,
		RawLoads:           rawLoads,
		CalculationVersion: 3,
	}, true
}
