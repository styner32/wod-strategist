package fatigue

import (
	"encoding/json"
	"math"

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

	weights := map[string][]float64{}
	for _, record := range records {
		if record.Status != "confirmed" || record.SourceVersion != sourceVersion {
			continue
		}

		result.ByIntervalID[record.IntervalID] = record

		if record.Outcome == "rest" {
			continue
		}

		if record.LoadKG == nil || *record.LoadKG <= 0.0 {
			continue
		}

		if record.LoadBasis == nil || *record.LoadBasis == "" {
			continue
		}

		canonicalMov := record.Movement
		if canonical := movement.Canonical(record.Movement); canonical != "" {
			canonicalMov = canonical
		}
		normalizedMovement := movement.NormalizeKey(canonicalMov)
		weights[normalizedMovement] = append(weights[normalizedMovement], *record.LoadKG)

		result.ByMovementLoad[normalizedMovement] = ResolvedLoad{
			Basis: *record.LoadBasis,
		}
	}

	for movKey, movWeights := range weights {
		averageWeight := averageFloats(movWeights)
		if load, ok := result.ByMovementLoad[movKey]; ok {
			result.ByMovementLoad[movKey] = ResolvedLoad{
				KG:    averageWeight,
				Basis: load.Basis,
			}
		}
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
		if confirmedRecord.Outcome == "rest" {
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
	// user-confirmed load
	if loadKg, loadBasis, ok := record.GetLoadIfExists(); ok {
		return loadKg, loadBasis
	}

	// load from movment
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

// ComputeSessionMuscleLoadsFromInput computes session muscle loads from observed
// workout progress, user-confirmed performance records, and normalized workout weights.
func ComputeSessionMuscleLoadsFromInput(in SessionLoadInput) (SessionLoadResult, bool) {
	progress, err := workoutprogress.Decode(in.WorkoutProgressJSON)
	if err != nil || len(progress.Intervals) == 0 {
		// fallback to legacy v2
		loads, ok := ComputeSessionMuscleLoads(in.SessionScoreJSON)
		if !ok {
			return SessionLoadResult{}, false
		}
		return SessionLoadResult{Loads: loads, CalculationVersion: 2}, true
	}

	confirmed := IndexConfirmedRecords(in.ConfirmedRecords, progress.SourceVersion)
	normalizedLoads := ResolveNormalizedWorkoutLoads(in.NormalizedWorkoutJSON)

	rawLoads := make(map[string]float64, len(AllMuscleGroups))
	loads := make(map[string]float64, len(AllMuscleGroups))
	validAny := false

	for _, interval := range progress.Intervals {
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
