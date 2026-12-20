# Fatigue Tracking & Pre-WOD Strategy System

This document outlines the architecture, mathematical model, database schema, and API contracts for the multi-muscle group fatigue tracking and Pre-WOD Strategy coaching system.

> See also: [wod-training-load.md](wod-training-load.md) for WOD onset/evaluation/training-load contracts, [movement-fatigue-evidence.md](movement-fatigue-evidence.md) for visual-evidence boundaries, and [movement-catalog.md](movement-catalog.md) for catalog touchpoints.

## 1. 6 Functional Muscle Groups & Movement Patterns

The system divides CrossFit and functional fitness movements into 6 core anatomical & kinematic categories:

| Group Key | Korean Name | Key Movements | Configured decay half-life ($T_{1/2}$) |
|---|---|---|---|
| `shoulders_push` | 어깨 / 상체 밀기 | Overhead Press, Push Jerk, HSPU, Thruster (Upper), Bench, Wall Walk | 30 hours |
| `upper_pull_grip` | 등·광배 / 상체 당기기·악력 | Pull-up, Muscle-up, Rope Climb, Row, Heavy Barbell Hold | 28 hours |
| `posterior_chain` | 허리 / 후면사슬 | Deadlift, Clean/Snatch Pull, KB Swing, Good Morning | 42 hours (slowest configured decay) |
| `quads_squat` | 하체 / 스쿼트 | Back/Front Squat, Wall-ball, Box Jump, Lunge | 36 hours |
| `core_midline` | 코어 / 미드라인 | Toes-to-Bar, Sit-up, GHD Sit-up, L-sit | 24 hours |
| `cardio_metabolic` | 심폐 / 전신 유산소 | Burpee, Double Under, Running, Echo Bike | 18 hours (fastest configured decay) |

## 2. Load Calculation & Decay Model

These are heuristic software scores and configured decay constants, not measured biological recovery or medical readiness. Sources: `api/internal/fatigue/fatigue.go`, `movement_profile.go`, `observation_load.go`. The visual-evidence contract remains separate: [movement-fatigue-evidence.md](movement-fatigue-evidence.md).

### (1) Observation-Based Session Load (`v3`, `ComputeSessionMuscleLoadsFromInput`)
Used whenever `WorkoutProgressJSON` contains valid intervals or `ConfirmedRecords` contains active confirmed windows matching `progress.SourceVersion`.

1. **Movement Profiles & Non-Load Exclusions (`movement_profile.go`, `fatigue.go`)**:
   - `movementProfileCatalog` maps normalized canonical movements across 6 mechanical intensity tiers (`MovementLoadProfile`: `StrainPerRep`, `StrainPerMin`, `TimedOnly`, `RefKg`, `RefBasis` = `LoadBasisTotal` `"total"` | `LoadBasisPerImplement` `"per_implement"`), falling back to `defaultMovementLoadProfile` (`StrainPerRep: 0.65`, `StrainPerMin: 12.0`, `LoadBasisTotal`). High-cadence jump-rope movements (`double under`, `single under`, `crossover`) use cadence-aligned `StrainPerRep` values (`0.12`, `0.07`, `0.15`) so rep counts align with `StrainPerMin`.
   - `IsNonLoadMovement` filters out `unknown`, `walking`, `rest`, `setup`, `warmup`, `cooldown`, mobility/yoga/stretches (`stretch`, `mobility`, `mobilization`, `yoga`, `foam roll`, `runner's lunge`, `pose`, `opener`), and non-load holds (`quadruped hold`). Strength holds (`Dead Hang`, `Plank`, `Hollow Hold`) remain loaded.
2. **Confirmed Window Deduplication (`IndexConfirmedRecords`, `loadIntervals`, `appendObservedSlice`)**:
   - Filters `Status == "confirmed"` matching non-empty `SourceVersion` and runs `workoutprogress.ActiveRecords` supersession so a merged multi-set/gap confirmation overrides covered observations cleanly without double counting.
   - Non-completed confirmed outcomes (`NormalizedOutcome(Outcome) != "completed"`, e.g. `"rest"` / `"incomplete"`) suppress covered intervals.
   - Timed windows deduct overlapping observed explicit `rest` intervals (`in.Activity == "rest"` with `w.Measurement == "window"`). Uncovered portions of observed `exercise` intervals outside confirmed windows retain `RepEvents` clipped via `activity.Own` (zero remaining reps skips duration fallback; `ID` is cleared so anchor overrides never reapply).
3. **Base Strain Priority (`computeIntervalBaseStrain`)**:
   - `TimedOnly` movements → `(durSecs / 60.0) * StrainPerMin` (summing positive `"seconds"` `RepEvents`, else `interval.End - interval.Start`).
   - Confirmed `Reps` (`record.GetRepsIfExists()`) → skipped if `<= 0`; otherwise `float64(reps) * StrainPerRep`.
   - Unconfirmed observed `RepEvents` (`complete && unit == "reps"`) → `float64(observedReps) * StrainPerRep`.
   - Duration fallback when `durSecs > 0` → `(durSecs / 60.0) * StrainPerMin`.
4. **4-Tier Load Resolution & Scaling (`loadIntervalLoad`, `ComputeLoadFactor`)**:
   - Load priority: (1) confirmed record `GetLoadIfExists()` (`LoadKG == nil` means explicitly unweighted `1.0x`, never inherits other sets) → (2) session-averaged confirmed movement loads normalized via `profile.referenceBasisKg(kg, basis)` → (3) `workoutprogress.Kilograms(interval.Load)` → (4) averaged `ResolveNormalizedWorkoutLoads(NormalizedWorkoutJSON)` (using `profile.RefBasis`) → (5) `1.0x`.
   - When `profile.RefBasis == LoadBasisPerImplement` and `basis == LoadBasisTotal`, `effectiveKg = loadKg / 2.0`. Multiplier = `clamp(sqrt(effectiveKg / profile.RefKg), MinLoadMultiplier=0.65, MaxLoadMultiplier=1.40)`. (`ProfileWeightKg` is threaded for future Phase 2 bodyweight scaling.)
5. **Group Distribution & Single-Session Saturation (`SessionSaturationK = 75.0`)**:
   - Interval strain (`baseStrain * loadFactor`) is distributed via `GetMovementWeights(canonicalName)` into `RawLoads` (rounded to 2 decimals) and mapped onto 0–100 via `SaturateMuscleScore(accumulatedStrain, SessionSaturationK)`:
     $$\text{Score}_{1\text{dp}} = 100 \times \left(1 - e^{-\text{accumulatedStrain} / 75.0}\right)$$
   - Returns `CalculationVersion: 3`.

### (2) Legacy Fallback (`v2`, `ComputeSessionMuscleLoads`)
Used when `WorkoutProgressJSON` fails decoding or yields no valid intervals/windows (`CalculationVersion: 2`).
- Rejects v1 `session_score` payloads with missing or explicit `null` `intensity` (`(nil, false)`).
- Matches normalized catalog/alias keys or `!movement.IsAmbiguous` whole-phrase matches (`len >= 3`, longest-first via `sortedCatalogKeys`), ignoring `IsNonLoadMovement` entries.
- Applies `baseStrain = 30.0 * intensityFactor`, where `intensityFactor = clamp(intensity / 70.0, 0.5, 1.5)` whenever `intensity > 0 || len(evidence.Intensity) > 0` (so `intensity: 0` floors at `0.5`, while absent legacy `intensity` keeps `1.0`), capped to `[0, 100]`.
- The v2 fallback uses the score alone. It adds no heart-rate bonus.

### (3) 7-Day Exponential Decay (`ComputeCurrentReadiness`, `ReadinessSaturationK = 120.0`)
Evaluates `SessionLoadRecord` entries within `[asOf - 7d, asOf]` using per-group `HalfLifeHours[g]`:
- **v3 Raw-Stimulus Mode (`useRawMode = true`)**: active when any in-window record carries non-empty `RawMuscleLoads`. Sums decayed `RawMuscleLoads[g]` across sessions (preserving split-session vs combined-session invariance) and applies `SaturateMuscleScore(accumulatedFatigue[g], ReadinessSaturationK)` (`120.0`) once at the end. Any mixed legacy v2 record lacking `RawMuscleLoads` is converted via inverse saturation first to avoid double saturation:
  $$\text{raw} = -75.0 \times \ln\left(1 - \frac{\min(99.0, s)}{100.0}\right)$$
- **Pure Legacy Mode (`useRawMode = false`)**: sums decayed `MuscleLoads[g]` and clamps at `min(100.0, sum)`.
- Integer group scores map to states:
  - $0 \sim 25\%$: `fresh` (`신선`)
  - $26 \sim 50\%$: `moderate` (`보통`)
  - $51 \sim 75\%$: `fatigued` (`피로 주의`)
  - $76 \sim 100\%$: `exhausted` (`극심한 피로`)

## 3. Storage & Calculation Strategy (Zero Schema Changes)

- **No DB Schema Changes**: `AnalysisResult` requires no new columns for v3 fatigue. To expose `WorkoutProgress` and confirmed `PerformanceRecord`s downstream without serializing raw `workout_progress` in list responses or creating a `db -> workoutprogress -> activity -> db` import cycle, `db.AnalysisResult` stores `gorm:"-" json:"-"` transient fields (`fatigueWorkoutProgress NullableJSONDocument`, `confirmedRecords []PerformanceRecord`) via `FatigueWorkoutProgress`/`SetFatigueWorkoutProgress` and `ConfirmedRecords`/`SetConfirmedRecords`.
- **7-Day Readiness Loader (`api/internal/controllers/strategy_handlers.go`, `loadProfileReadinessAndRecentWorkouts`)**:
  - Inside a `REPEATABLE READ READ ONLY` transaction, queries all completed non-archived sessions in `[asOf - 7d, asOf]` with reliable `workout_at_source` (`SELECT id, session_id, workout_at, session_score, workout_progress, normalized_workout`, including `WARMUP`/`ACCESSORY` so real volume/loads count proportionally without fixed penalty), plus a single batched query for confirmed `performance_records` on sessions with `workout_progress`.
  - Computes each session via `fatigue.ComputeSessionMuscleLoadsFromInput(..., ProfileWeightKg: calibrationProfile.WeightKg)` and passes both `MuscleLoads` and `RawMuscleLoads` to `fatigue.ComputeCurrentReadiness`.

## 4. API Endpoint

- **Route**: `POST /api/v1/strategies/pre-wod-advice` (JWT Protected)
- **Request Body**:
  ```json
  {
    "profile_id": 1,
    "wod_description": "21-15-9 Thrusters (95lb), Pull-ups",
    "movements": ["Thruster", "Pull-up"]
  }
  ```
- **Response**:
  - `muscle_readiness`: 6 muscle group items with scores and coaching notes
  - `target_rpe`: Recommended RPE and pacing strategy (withheld as `null` unless `evidence_status == "complete"`)
  - `effort_reflection`: Optional recent-WOD feedback summary (`applied`, `rated_count`, `sensor_count`, `total_recent`, `reason`, `recent_workouts`) — strictly `null`/omitted unless `evidence_status == "complete"` and at least 1 recent main WOD exists in `[asOf-28d, asOf]`
  - `scaling_advice`: List of specific movement scaling/substitutions
  - `mobility_warmup`: 1-2 targeted pre-WOD mobility movements
  - `overall_summary`: Head coach executive briefing

### Recent 3 WOD Feedback & Hybrid Sensor Rules (`GetPreWODAdvice` / `FinalizePreWODAdvice`)
- **Query scope**: Inside the same `REPEATABLE READ READ ONLY` transaction, queries up to 3 completed non-archived main WODs (`analysis_type = 'wod'`, `COALESCE(s.workout_type, 'wod') = 'wod'`, `workout_at_source IN ('session_ulid', 'legacy_local_time')`) in `[asOf-28d, asOf]`.
- **No guessing or scale conflation**:
  - `recent_workouts[i].effort` comes strictly from manual `sessions.effort` (`1..10`) when `workout_type == "wod" && wod_evaluation_version == 1`. Unrated workouts stay `nil` (never inferred from HR/sensor or mapped 1:1 to RIR).
  - `recent_workouts[i].duration_seconds` comes strictly from `wodeval.DurationSeconds(score.WODStart)` (`evaluation_version == 1` and `ValidWindow`); unresolved windows stay `nil`.
  - `recent_workouts[i].hybrid_sensor` comes only from verified fresh `CalculationVersion >= 3` `sensor_summary` rows with `hybrid_intensity != nil`, `data_coverage >= 0.50`, and `valid_hybrid_seconds >= 60`.
- **Safety cap (`OverallFatigueScore >= 60`)**: `FinalizePreWODAdvice` forces `TargetRPE.Score <= 6` whenever `OverallFatigueScore >= 60` so low manual `Effort` or low `hybrid_intensity` (e.g., slow heavy barbell work where external weight is unmeasured) can never assert biological recovery or override high 6-muscle fatigue. RIR-mapping and recovery-guarantee claims in `effort_reflection_reason` fall back to `BuildDeterministicEffortReflectionReason`.
- **One classification for adjustment and explanation**: `fatigue.ClassifyRecentEffort(recent)` picks the kind in precedence order `high_effort` (any Effort >= 8) > `low_effort` (any <= 5) > `rated_effort` (only 6–7) > `high_sensor` (no Effort; rounded hybrid >= 80) > `sensor`, and anchors on the most recent workout of that kind. `buildDeterministicFallbackAdvice` lowers RPE (8/9 → 7/8) for `high_effort` and `high_sensor`, and both its pacing text and `BuildDeterministicEffortReflectionReason` cite that anchor's values only (a sensor note is the anchor's own score). `FormatRecentWorkoutAnchor(w, index)` names it (`직전 WOD` for index 0, `N회 전 WOD` otherwise, or `최근 <movements> WOD`); text built on it attaches only `에서`/`의`, never final-syllable particles like `을/를`.
- **Grounded model reasons**: a model-written `effort_reflection_reason` is kept only if every `Effort N`, `N/100` score and duration (`N분 N초`, `N분`, `N초`) it cites matches the recent workouts (Effort, rounded hybrid/heart/motion ×100, `formatDurationKO`) or readiness (overall/muscle fatigue). Otherwise the deterministic reason replaces it.
- **RPE label**: after clamping to 1..10 and the fatigue cap, `syncRPELabel` rewrites an `RPE N` (or `N~M` range) in `target_rpe.label` that no longer contains the final score.

## 5. UI Integration

- Component: `features/wod/ui/PreWodStrategyCard.tsx`
- Rendered in Step 2 (Confirm) of `app/workout/setup.tsx`.
- Automatically fetches advice upon entering confirm step when profile and WOD description / movements are present.

## 6. Per-Workout Fatigue in History & Session Endpoints

- **Endpoints**:
  - `GET /api/v1/history?profile_id={id}`: `history.List` / `populateHistoryInputStatus` (`api/internal/modules/history/list_history.go`) attaches `SetFatigueWorkoutProgress` and confirmed `PerformanceRecord`s (reusing the batched `performance_records` query with zero extra SQL round-trips) before clearing `WorkoutProgress = nil`.
  - `GET /analysis/:session_id` (`handlers.go`) and `GET /api/v1/sessions/:session_id/analysis` (`session_analysis_handlers.go`): call `ctl.attachConfirmedPerformanceRecords` before computing `SessionFatigue`.
- **Field**: `AnalysisResult.SessionFatigue` (`gorm:"-" json:"session_fatigue,omitempty"`)
- **Computation (`api/internal/controllers/highlight_response.go`, `populateSessionFatigueWithSchema`)**:
  - Reads `res.FatigueWorkoutProgress()` first, falling back to `res.WorkoutProgress`, and enters calculation even when `SessionScore` is empty/null-intensity as long as `progressJSON` is present.
  - Calls `fatigue.ComputeSessionMuscleLoadsFromInput` and emits `LoadCalculationVersion: 3` (observation) or `2` (legacy fallback) under `X-Workout-Load-Schema: 1`.
  - Blended session score: `round(0.60 * top2Avg + 0.40 * wholeBodyAvg)`, with verified fresh HR cardiovascular floor `>= 40` (`HeartRateAdjusted = true`).
- **UI Components**:
  - `features/wod/ui/WorkoutFatigueCard.tsx`: Renders overall workout load badge (color-coded) and 6 muscle group progress bars with top loaded muscle summary.
  - `features/wod/ui/HistoryList.tsx`: Displays compact fatigue pill next to date in collapsed card view, and expands to full `WorkoutFatigueCard` in detailed report view.
