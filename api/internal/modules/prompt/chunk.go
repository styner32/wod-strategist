package prompt

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wod-strategist/api/internal/movement"
)

// ChunkAnalysisInput holds pre-fetched domain data and feature switches required
// to assemble a chunk analysis prompt without performing database queries.
type ChunkAnalysisInput struct {
	WorkoutType               string
	FitnessLevel              string
	WODDescription            string
	MovementHints             []string
	Injuries                  []string
	PersonalProfile           string
	AppearanceCues            []string
	HeartRateBPM              int
	HasPriorTravelingMovement bool
	TrackingContinuityEnabled bool
	CaptureFeedbackEnabled    bool
	ActivityCountingEnabled   bool
	TrackingPrompt            string
}

// ProfileSummary contains optional athlete profile attributes formatted into prompts.
type ProfileSummary struct {
	Gender       *string
	FitnessLevel string
	BirthYear    *int
	BirthMonth   *int
	BirthDay     *int
	HeightCm     *int
	WeightKg     *float64
}

type legacyAppearanceDoc struct {
	Appearance string            `json:"appearance,omitempty"`
	Persistent map[string]string `json:"persistent,omitempty"`
	Session    map[string]string `json:"session,omitempty"`
	Removable  []string          `json:"removable,omitempty"`
}

func isRecoveryWorkoutType(wt string) bool {
	switch strings.ToLower(strings.TrimSpace(wt)) {
	case "warmup", "cooldown":
		return true
	default:
		return false
	}
}

// BaseChunkAnalysis returns the shared system instructions for chunk video observation.
func BaseChunkAnalysis() string {
	return ChunkAnalysisPrompt + MovementEvidenceRulesPrompt + ObservationOnlyRulesPrompt + SpinalObservationRulesPrompt
}

// LevelPolicy returns the coaching policy prompt for the given fitness level.
func LevelPolicy(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "beginner":
		return LevelPolicyBeginner
	case "advanced":
		return LevelPolicyAdvanced
	default:
		return LevelPolicyIntermediate
	}
}

// FormatProfileSummary formats athlete attributes into the Korean prompt section.
func FormatProfileSummary(p ProfileSummary) string {
	genderKo := "기타"
	if p.Gender != nil {
		switch *p.Gender {
		case "male":
			genderKo = "남"
		case "female":
			genderKo = "여"
		}
	}

	levelKo := "중급"
	switch strings.ToLower(strings.TrimSpace(p.FitnessLevel)) {
	case "beginner":
		levelKo = "초급"
	case "advanced":
		levelKo = "고급"
	}

	if p.BirthYear != nil && p.BirthMonth != nil && p.BirthDay != nil &&
		p.HeightCm != nil && p.WeightKg != nil {
		return fmt.Sprintf("생년월일: %d년 %d월 %d일, 성별: %s, 키: %dcm, 몸무게: %.1fkg, 피트니스 레벨: %s",
			*p.BirthYear, *p.BirthMonth, *p.BirthDay,
			genderKo, *p.HeightCm, *p.WeightKg, levelKo)
	}

	return fmt.Sprintf("성별: %s, 피트니스 레벨: %s", genderKo, levelKo)
}

// ExtractAppearanceText normalizes structured or plain appearance JSON into descriptive text.
func ExtractAppearanceText(raw []byte) string {
	if len(raw) == 0 || string(raw) == "{}" || string(raw) == "null" {
		return ""
	}

	var doc legacyAppearanceDoc
	if err := json.Unmarshal(raw, &doc); err == nil {
		if strings.TrimSpace(doc.Appearance) != "" {
			return strings.TrimSpace(doc.Appearance)
		}

		var parts []string
		for _, key := range []string{"top", "bottom"} {
			if v, ok := doc.Session[key]; ok && strings.TrimSpace(v) != "" {
				parts = append(parts, strings.TrimSpace(v))
			}
		}
		for _, key := range []string{"shoes", "hair", "build"} {
			if v, ok := doc.Persistent[key]; ok && strings.TrimSpace(v) != "" {
				parts = append(parts, strings.TrimSpace(v))
			}
		}
		for _, item := range doc.Removable {
			if strings.TrimSpace(item) != "" {
				parts = append(parts, strings.TrimSpace(item))
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, ", ")
		}
	}

	var strVal string
	if err := json.Unmarshal(raw, &strVal); err == nil && strings.TrimSpace(strVal) != "" {
		return strings.TrimSpace(strVal)
	}

	s := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "[") && !strings.HasPrefix(s, "\"") && s != "" {
		return s
	}

	return ""
}

// BuildWODContext returns a Korean prompt section describing the WOD when wodDescription is set.
func BuildWODContext(wodDescription string) string {
	if strings.TrimSpace(wodDescription) == "" {
		return ""
	}

	const individualMovementsPrefix = "individual movements: "
	if strings.HasPrefix(strings.ToLower(wodDescription), individualMovementsPrefix) {
		movementText := strings.TrimSpace(wodDescription[len(individualMovementsPrefix):])
		return fmt.Sprintf(`

## 운동 후보 힌트 (사용자 입력, 비배타적)
아래 목록은 영상에 등장한다는 보장이 없는 후보입니다. 목록과 다른 종목도 시각적 근거가 있으면 그대로 식별하고, 목록에 있어도 보이지 않으면 결과·점수·하이라이트에서 제외하세요.
%s`, movementText)
	}

	var sb strings.Builder
	sb.WriteString("\n\n## 사용자 입력 WOD 설명 (계획 컨텍스트, 시각 증거 아님)\n")
	sb.WriteString(wodDescription)
	sb.WriteString(`
→ 이 설명에는 계획된 종목, 보조 운동 또는 실제 영상에 보이지 않는 항목이 포함될 수 있습니다.
→ 종목 식별은 대상 인물의 영상 근거를 우선하고, 설명과 관찰 결과를 서로 분리하세요.`)

	lowerDesc := strings.ToLower(wodDescription)
	switch {
	case strings.Contains(lowerDesc, "for time") && containsRoundsPattern(lowerDesc):
		rounds := extractRoundsHint(wodDescription)
		sb.WriteString(fmt.Sprintf(`
→ For Time 구성 (다중 라운드) — 강도와 라운드별 자세 일관성을 추적하세요.
→ %s라운드 위치만으로 피로를 가정하지 말고 영상에서 직접 확인되는 변화만 비교하세요.`, rounds))
	case strings.Contains(lowerDesc, "for time"):
		sb.WriteString(`
→ For Time 구성 — 강도와 페이스를 중점 평가하세요.`)
	case strings.Contains(lowerDesc, "amrap"):
		sb.WriteString(`
→ AMRAP 구성 — 완료 라운드/반복 수와 페이스 유지를 평가하세요.`)
	case strings.Contains(lowerDesc, "emom"):
		sb.WriteString(`
→ EMOM 구성 — 매 인터벌 내 자세 완성도와 미션 완료 여부를 평가하세요.
→ 자세(form)를 가장 높게 가중하세요.`)
	case strings.Contains(lowerDesc, "1rm") || strings.Contains(lowerDesc, "max") || strings.Contains(lowerDesc, "skill"):
		sb.WriteString(`
→ 스킬/강도(Strength/Skill) WOD — 자세(form)를 최우선으로 평가하세요. 페이스는 부차적입니다.`)
	default:
		sb.WriteString(`
→ WOD 구성을 참고하여 적절한 평가 기준을 적용하세요.`)
	}
	sb.WriteString("\n")
	return sb.String()
}

func containsRoundsPattern(s string) bool {
	return strings.Contains(s, "round") || strings.Contains(s, "라운드") || strings.Contains(s, "rds") || strings.Contains(s, "rnd")
}

func extractRoundsHint(description string) string {
	lowerDesc := strings.ToLower(description)
	for _, suffix := range []string{" rounds", " rds", " rnds", " 라운드"} {
		for _, n := range []string{"3", "4", "5", "6", "7", "8", "9", "10"} {
			if strings.Contains(lowerDesc, n+suffix) ||
				strings.Contains(lowerDesc, n+" "+strings.TrimSpace(suffix)) {
				return n + suffix + " 구성 — "
			}
		}
	}
	return ""
}

// NormalizeMovementHintsForWOD promotes distance-based lunges to their walking variants.
func NormalizeMovementHintsForWOD(movements []string, wodDescription string) []string {
	if len(movements) == 0 || strings.TrimSpace(wodDescription) == "" {
		return movements
	}
	var copied []string
	for i, m := range movements {
		promoted := movement.PromoteDistanceLungeInWOD(m, wodDescription)
		if promoted != "" && promoted != m {
			if copied == nil {
				copied = make([]string, len(movements))
				copy(copied, movements)
			}
			copied[i] = promoted
		}
	}
	if copied != nil {
		return copied
	}
	return movements
}

// BuildMovementHintsContext formats candidate workout movements as non-exclusive hints.
func BuildMovementHintsContext(movements []string) string {
	if len(movements) == 0 {
		return ""
	}

	return fmt.Sprintf(`

## 운동 후보 힌트 (사용자 입력, 비배타적)
아래 목록은 사용자가 입력한 후보이며 영상에 등장한다는 보장이 없습니다.
목록과 다른 종목도 시각적 근거가 있으면 그대로 식별하고, 목록에 있어도 보이지 않으면 결과·점수·하이라이트에서 제외하세요.
%s`, strings.Join(movements, ", "))
}

// FormatTargetPersonContext formats athlete appearance cues for target-person identification.
func FormatTargetPersonContext(merged string) string {
	merged = strings.TrimSpace(merged)

	var sb strings.Builder
	sb.WriteString("\n\n## 대상 인물 확정\n")
	if merged != "" {
		sb.WriteString("[시각 특징] — 대상 확정의 근거로 사용하세요.\n")
		sb.WriteString(fmt.Sprintf("- %s\n\n", merged))

		sb.WriteString(`식별 규칙:
- 상의·하의·신발·체형 등 지속적 외형 특징을 최우선 기준으로 판단하세요. 가방, 수건, 겉옷 등 탈착 가능 장비는 벗거나 위치가 바뀌었을 수 있습니다.
- 지속적 외형 특징이 일치하는 인물이 정확히 1명이면 그 사람만 분석하세요.
- 지속적 외형 특징이 일치하는 인물이 화면에 한 명도 보이지 않으면(프레임 이탈·사각지대·가림), 화면 중앙이나 전면에 잡히는 다른 인물로 절대 대체하지 마세요. 반복 탐색을 멈추고 즉시 대상 부재(not_visible / has_exercise: false / unassessed)로 종료하세요.
- 외형 특징이 유사한 후보가 2명 이상 동시에 보일 때만 화면 중앙에 가장 크게, 지속적으로 잡히는 인물을 보조 기준으로 삼고 불확실성을 기록하세요.`)
	} else {
		sb.WriteString(`[시각 특징] — 별도로 지정된 외형 특징이 없습니다.
- 카메라 전면 또는 화면 중앙에서 주요 운동을 수행하는 인물을 대상 인물로 식별하세요.
- 주변 보조자나 배경에서 지나가는 인물의 동작은 분석 대상에 포함하지 마세요.`)
	}

	return sb.String()
}

// BuildHeartRateContext appends optional BLE heart rate reference instructions.
func BuildHeartRateContext(heartRateBPM int) string {
	if heartRateBPM <= 0 {
		return ""
	}

	return fmt.Sprintf(`

## 청크 심박수 참고값
이 청크와 함께 수신된 심박수는 %d bpm입니다. 정확한 측정 시점은 알 수 없습니다.
이 값은 측정 사실의 참고값이며, 관찰 단계에서 피로·힘·운동 강도 또는 자세 변화의 원인을 판정하는 근거로 사용하지 마세요.
심박수만으로 피로를 판정하거나 피로 구간을 선택하지 말고, 심박수 수치를 코칭 문장에 포함하지 마세요.`, heartRateBPM)
}

func nonEmptyTrimmed(values []string) []string {
	var out []string
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// BuildChunkAnalysis assembles the complete prompt for a single chunk analysis request.
func BuildChunkAnalysis(in ChunkAnalysisInput) string {
	var sb strings.Builder
	sb.WriteString(BaseChunkAnalysis())

	if isRecoveryWorkoutType(in.WorkoutType) {
		sb.WriteString(RecoveryChunkPolicyPrompt)
	} else {
		sb.WriteString(LevelPolicy(in.FitnessLevel))
	}

	if wod := BuildWODContext(in.WODDescription); wod != "" {
		sb.WriteString(wod)
	}

	hints := NormalizeMovementHintsForWOD(in.MovementHints, in.WODDescription)
	sb.WriteString(BuildMovementHintsContext(hints))
	if in.HasPriorTravelingMovement || movement.HasTravelingPolicyContext(hints, in.WODDescription) {
		sb.WriteString(TravelingMovementPolicyPrompt)
	}

	if injuries := nonEmptyTrimmed(in.Injuries); len(injuries) > 0 {
		sb.WriteString(fmt.Sprintf("\n\n## 알려진 부상 사항\n%s\n(이 부위에 위험한 자세가 보이면 반드시 경고하세요)", strings.Join(injuries, ", ")))
	}

	if profile := strings.TrimSpace(in.PersonalProfile); profile != "" {
		sb.WriteString(fmt.Sprintf("\n\n## 개인 프로필\n%s", profile))
	}

	cues := nonEmptyTrimmed(in.AppearanceCues)
	sb.WriteString(FormatTargetPersonContext(strings.Join(cues, ", ")))
	sb.WriteString(BuildHeartRateContext(in.HeartRateBPM))

	sb.WriteString(ObservedSignalsPrompt)
	if !in.TrackingContinuityEnabled {
		sb.WriteString(TargetPersonPrompt)
	}
	sb.WriteString(IndependentSegmentPolicyPrompt)
	sb.WriteString(ObservationOnlyOutputCheckPrompt)

	if in.CaptureFeedbackEnabled {
		sb.WriteString(CaptureAssessmentPrompt)
	}
	if in.ActivityCountingEnabled {
		sb.WriteString(MovementObservationPrompt)
	}
	sb.WriteString(in.TrackingPrompt)

	return sb.String()
}
