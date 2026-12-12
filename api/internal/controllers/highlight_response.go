package controllers

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/fatigue"
	"github.com/wod-strategist/api/internal/sensor"
	"github.com/wod-strategist/api/internal/worker"
)

// workoutLoadSchemaVersion reads capability header X-Workout-Load-Schema
func workoutLoadSchemaVersion(c *gin.Context) int {
	if c == nil {
		return 0
	}
	v := c.GetHeader("X-Workout-Load-Schema")
	if v == "1" {
		return 1
	}
	return 0
}

// normalizeHighlightResultsForResponseWithSchema upgrades recognized legacy highlight
// arrays to the v2 playback-event contract without changing stored rows. An
// unrecognized legacy shape is preserved so older clients do not lose data.
// It also populates session_fatigue dynamically for completed workouts.
func normalizeHighlightResultsForResponseWithSchema(results []db.AnalysisResult, schemaVersion int) []db.AnalysisResult {
	for i := range results {
		results[i].HighlightSegments = normalizeHighlightJSONForResponse(results[i].HighlightSegments)
		populateSessionFatigueWithSchema(&results[i], schemaVersion)
	}
	return results
}

type sensorSummaryFreshness struct {
	Valid              bool
	SummaryJSON        string
	HRBonus            float64
	ValidHR            bool
	CalculationVersion int
}

func evaluateSensorSummaryFreshness(res *db.AnalysisResult) sensorSummaryFreshness {
	if res == nil || res.SensorState != db.SensorStateCompleted || res.SensorVersion <= 0 {
		return sensorSummaryFreshness{}
	}
	var proc struct {
		RequestID         string `json:"request_id"`
		TargetGeneration  string `json:"target_generation"`
		CalculationInputs struct {
			CalculationVersion int `json:"calculation_version"`
		} `json:"calculation_inputs"`
	}
	var sum struct {
		Version            int64  `json:"version"`
		RequestID          string `json:"request_id"`
		SourceGeneration   string `json:"source_generation"`
		CalculationVersion int    `json:"calculation_version"`
		Quality            struct {
			ValidHR    bool `json:"valid_hr"`
			IsComplete bool `json:"is_complete"`
		} `json:"quality"`
		HRBonus float64 `json:"hr_bonus"`
	}
	if err := json.Unmarshal([]byte(res.SensorProcessing), &proc); err != nil {
		return sensorSummaryFreshness{}
	}
	if err := json.Unmarshal([]byte(res.SensorSummary), &sum); err != nil {
		return sensorSummaryFreshness{}
	}
	if sum.Version != res.SensorVersion ||
		sum.RequestID == "" ||
		sum.RequestID != proc.RequestID ||
		sum.SourceGeneration == "" ||
		sum.SourceGeneration != proc.TargetGeneration ||
		sum.CalculationVersion < 1 || sum.CalculationVersion > 3 ||
		(sum.CalculationVersion != proc.CalculationInputs.CalculationVersion && !(sum.CalculationVersion == 1 && proc.CalculationInputs.CalculationVersion == 0)) {
		return sensorSummaryFreshness{}
	}

	return sensorSummaryFreshness{
		Valid:              true,
		SummaryJSON:        string(res.SensorSummary),
		HRBonus:            sum.HRBonus,
		ValidHR:            sum.Quality.ValidHR && sum.Quality.IsComplete,
		CalculationVersion: sum.CalculationVersion,
	}
}

func buildFatigueGuidance(stateCode, adviceCode string, hrAdjusted bool) *db.FatigueGuidance {
	var textEN, textKO string
	switch adviceCode {
	case "low_load":
		textEN = "Estimated workout load is low for this session."
		textKO = "이번 세션의 추정 운동 부하가 낮습니다."
	case "moderate_load":
		textEN = "Estimated workout load is moderate for this session."
		textKO = "이번 세션의 추정 운동 부하가 적정 수준입니다."
	case "high_load":
		textEN = "Estimated workout load is high for this session."
		textKO = "이번 세션의 추정 운동 부하가 높습니다."
	case "extreme_load":
		textEN = "Estimated workout load is very high for this session."
		textKO = "이번 세션의 추정 운동 부하가 매우 높습니다."
	default:
		textEN = "Estimated workout load for this session."
		textKO = "이번 세션의 추정 운동 부하입니다."
	}
	return &db.FatigueGuidance{
		StateCode:  stateCode,
		AdviceCode: adviceCode,
		TextEN:     textEN,
		TextKO:     textKO,
	}
}

func populateSessionFatigueWithSchema(res *db.AnalysisResult, schemaVersion int) {
	populateHeartRateSummary(res)
	if res == nil || res.Status != "COMPLETED" {
		return
	}

	scoreJSON := res.SessionScore
	if scoreJSON == "" || scoreJSON == "{}" {
		if res.Output != "" {
			scoreJSON = worker.ParseSessionScore(res.Output)
		}
	}

	progressJSON := res.FatigueWorkoutProgress()
	if len(progressJSON) == 0 {
		progressJSON = res.WorkoutProgress
	}

	if len(progressJSON) == 0 && (scoreJSON == "" || scoreJSON == "{}") {
		if schemaVersion == 1 {
			res.SessionFatigue = &db.SessionFatigue{
				Status:                 "insufficient_evidence",
				LoadCalculationVersion: 1,
				SensorStatus:           "none",
			}
		}
		return
	}

	// Verify sensor freshness (§3)
	sensorStatus := "none"
	hrAdjusted := false

	freshness := evaluateSensorSummaryFreshness(res)
	if freshness.Valid {
		if freshness.ValidHR {
			sensorStatus = "reference_only"
		} else {
			sensorStatus = "none"
		}
	} else if res.SensorState == db.SensorStatePending || res.SensorState == db.SensorStateRunning || res.SensorState == db.SensorStateUploading {
		sensorStatus = "pending"
	} else if res.SensorState == db.SensorStateCancelled {
		sensorStatus = "unavailable"
	} else if res.SensorState == db.SensorStateFailed || res.SensorState == db.SensorStateExpired {
		sensorStatus = "failed"
	}

	loadRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
		WorkoutProgressJSON:   progressJSON,
		ConfirmedRecords:      res.ConfirmedRecords(),
		NormalizedWorkoutJSON: res.NormalizedWorkout,
		SessionScoreJSON:      scoreJSON,
	})

	if !ok {
		if schemaVersion == 1 {
			res.SessionFatigue = &db.SessionFatigue{
				Status:                 "insufficient_evidence",
				LoadCalculationVersion: 2,
				SensorStatus:           sensorStatus,
				HeartRateAdjusted:      false,
			}
		}
		return
	}

	loads := loadRes.Loads

	var total float64
	muscles := make(map[string]int, len(fatigue.AllMuscleGroups))
	scoresList := make([]float64, 0, len(fatigue.AllMuscleGroups))
	for _, g := range fatigue.AllMuscleGroups {
		score := int(math.Round(loads[g]))
		muscles[g] = score
		total += float64(score)
		scoresList = append(scoresList, float64(score))
	}

	// Calculate weighted fatigue score:
	// Peak localized fatigue in top-2 loaded muscles accounts for 60%
	// Whole-body general distribution accounts for 40%
	sort.Float64s(scoresList)
	top2Avg := (scoresList[len(scoresList)-1] + scoresList[len(scoresList)-2]) / 2.0
	wholeBodyAvg := total / float64(len(fatigue.AllMuscleGroups))
	blendedScore := int(math.Round(0.60*top2Avg + 0.40*wholeBodyAvg))

	// Heart rate sensor verification & cardiovascular fatigue floor:
	// If sensor shows high cardiovascular load (Zone 4+5 ratio >= 40%, or avg HR >= 155 bpm, or peak HR >= 170 bpm with zone 4+5 >= 25%),
	// ensure overall score reflects at least moderate fatigue (floor of 40: "moderate" / "보통").
	if freshness.Valid && freshness.ValidHR {
		var summary sensor.SensorSummaryResult
		if json.Unmarshal([]byte(res.SensorSummary), &summary) == nil {
			hr := summary.Metrics.HR
			highIntensity := false
			if hr.Zones != nil && (hr.Zones.Zone4Ratio+hr.Zones.Zone5Ratio >= 0.40) {
				highIntensity = true
			} else if hr.WeightedMeanBPM != nil && *hr.WeightedMeanBPM >= 155 {
				highIntensity = true
			} else if hr.PeakBPM != nil && *hr.PeakBPM >= 170 && hr.Zones != nil && (hr.Zones.Zone4Ratio+hr.Zones.Zone5Ratio >= 0.25) {
				highIntensity = true
			}
			if highIntensity {
				hrAdjusted = true
				if blendedScore < 40 {
					blendedScore = 40
				}
			}
		}
	}

	overallScore := blendedScore
	state, stateKO := fatigue.StateFromFatigueScore(overallScore)

	adviceCode := "low_load"
	switch {
	case overallScore <= 25:
		adviceCode = "low_load"
	case overallScore <= 50:
		adviceCode = "moderate_load"
	case overallScore <= 75:
		adviceCode = "high_load"
	default:
		adviceCode = "extreme_load"
	}

	type muscleScore struct {
		group string
		score int
		order int
	}
	var candidates []muscleScore
	for i, g := range fatigue.AllMuscleGroups {
		if muscles[g] >= 50 {
			candidates = append(candidates, muscleScore{group: g, score: muscles[g], order: i})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].order < candidates[j].order
	})
	var focusMuscles []string
	for i := 0; i < len(candidates) && i < 2; i++ {
		focusMuscles = append(focusMuscles, candidates[i].group)
	}

	if schemaVersion == 1 {
		res.SessionFatigue = &db.SessionFatigue{
			Status:                 "available",
			LoadCalculationVersion: loadRes.CalculationVersion,
			SensorStatus:           sensorStatus,
			HeartRateAdjusted:      hrAdjusted,
			OverallScore:           overallScore,
			State:                  state,
			StateKO:                stateKO,
			AdviceCode:             adviceCode,
			FocusMuscles:           focusMuscles,
			Muscles:                muscles,
			Guidance:               buildFatigueGuidance(state, adviceCode, hrAdjusted),
		}
	} else {
		res.SessionFatigue = &db.SessionFatigue{
			OverallScore: overallScore,
			State:        state,
			StateKO:      stateKO,
			Muscles:      muscles,
		}
	}
}

func normalizeHighlightJSONForResponse(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return raw
	}

	segments, err := worker.NormalizeHighlightSegmentsJSON(raw, worker.HighlightNormalizeOptions{
		ConservativeUnknownVideoEnd: true,
	})
	if err != nil || (len(segments) == 0 && !hasRecognizedHighlightShape(raw)) {
		return raw
	}
	return worker.MarshalHighlightSegments(segments)
}

func hasRecognizedHighlightShape(raw string) bool {
	var values []map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &values) != nil {
		return false
	}
	knownKeys := []string{
		"version", "start", "end", "start_time", "end_time", "start_secs", "end_secs",
		"type", "movement", "reason", "description", "tags", "observations",
	}
	for _, value := range values {
		for _, key := range knownKeys {
			if _, ok := value[key]; ok {
				return true
			}
		}
	}
	return len(values) == 0
}

func (ctl *Controller) attachConfirmedPerformanceRecords(ctx context.Context, res *db.AnalysisResult) error {
	if res == nil || !res.IsCompleted() || len(res.WorkoutProgress) == 0 {
		return nil
	}

	sessionID := res.TrimmedSessionID()
	var records []db.PerformanceRecord
	err := ctl.db.WithContext(ctx).
		Where("profile_id = ? AND session_id = ? AND status = ?", res.ProfileID, sessionID, "confirmed").
		Order("start_secs ASC, id ASC").
		Find(&records).Error
	if err != nil {
		return err
	}
	res.SetConfirmedRecords(records)
	return nil
}
