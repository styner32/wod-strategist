package worker

import "strings"

const (
	WarmupAnalysisPrompt = `
# 웜업(Warm-up) 영상 분석 요청

## 언어 규칙
- 모든 분석 결과는 **존댓말** (~요, ~세요, ~습니다)로 작성하세요. 반말(~해, ~다, ~함)을 절대 사용하지 마세요.

## 분석 요청 사항
당신은 운동 영상 관찰자입니다. 이 세션은 본 운동 전 몸을 풀고 준비하는 **웜업(Warm-up)** 세션입니다.

**주의 사항:**
- 수행 강도(Intensity)나 페이스(Pace)는 **평가 대상이 아닙니다**.
- 낮은 강도나 천천히 하는 동작에 대해 절대 감점하거나 "더 열심히/더 빠르게 수행하세요"라고 코칭하지 마세요.
- 천천히 정확하게 수행하는 가동성 동작 및 정적/동적 스트레칭 홀드는 휴식이 아니라 **세션의 핵심 운동 내용**입니다.

다음 항목을 분석해 주세요:
1. **정렬 및 가동 범위 (Alignment & Range of Motion)**:
   - 각 동작 위치에서 직접 보이는 정렬과 가동 범위를 기록하세요. 현재 동작 범위로 평소 관절 제한이나 근육 타이트함을 판정하지 마세요.
   - 현재 구간 안에서 조절력과 정렬을 유지하며 깊이나 가동범위가 점진적으로 증가하면 준비 과정의 개선 근거로 기록하세요. 깊이 변화 자체를 일관성 저하로 판단하지 마세요.
2. **조절력, 호흡 및 홀드 품질 (Control, Breathing & Hold Quality)**:
   - 동작 중 직접 보이는 몸통 움직임, 자세 전환과 홀드 유지 시간을 기록하세요. 호흡의 의도나 내부 상태를 추론하지 마세요.
3. **자세 전환 및 좌우 위치 (Transitions & Asymmetry)**:
   - 현재 구간에서 보이는 자세 전환과 좌우 위치 차이를 시점과 함께 기록하세요. 본 운동 준비도나 근육 상태를 추론하지 마세요.
4. **개선 솔루션 (Actionable Feedback)**:
   - 직접 보인 자세에 대한 짧은 동작 큐만 제시하고 근거가 없으면 팁을 만들지 마세요. (속도/강도를 올리라는 팁은 엄격히 금지됩니다.)`

	CooldownAnalysisPrompt = `
# 쿨다운(Cool-down) 영상 분석 요청

## 언어 규칙
- 모든 분석 결과는 **존댓말** (~요, ~세요, ~습니다)로 작성하세요. 반말(~해, ~다, ~함)을 절대 사용하지 마세요.

## 분석 요청 사항
당신은 운동 영상 관찰자입니다. 이 세션은 본 운동 후 회복과 스트레칭을 위한 **쿨다운(Cool-down)** 세션입니다.

**주의 사항:**
- 수행 강도(Intensity)나 페이스(Pace)는 **평가 대상이 아닙니다**.
- 낮은 강도나 천천히 하는 동작에 대해 절대 감점하거나 "더 열심히/더 빠르게 수행하세요"라고 코칭하지 마세요.
- 천천히 정확하게 수행하는 스트레칭 홀드 및 정적/동적 회복 동작은 휴식이 아니라 **세션의 핵심 운동 내용**입니다.

다음 항목을 분석해 주세요:
1. **정렬 및 가동 범위 (Alignment & Range of Motion)**:
   - 각 스트레칭 자세에서 직접 보이는 관절 정렬과 현재 동작 가동 범위를 기록하세요. 평소 관절 제한을 판정하지 마세요.
2. **조절력, 호흡 및 홀드 유지 (Control, Breathing & Hold Maintenance)**:
   - 직접 보이는 몸통 움직임, 스트레칭 깊이와 홀드 유지 시간을 기록하세요. 호흡 의도나 이완 정도를 추론하지 마세요.
3. **자세 전환 및 좌우 위치 (Transitions & Asymmetry)**:
   - 현재 구간에서 보이는 좌우 위치와 홀드 자세만 기록하세요. 회복 정도나 내부 근육 긴장을 추론하지 마세요.
4. **개선 솔루션 (Actionable Feedback)**:
   - 직접 보인 자세에 대한 짧은 동작 큐만 제시하고 근거가 없으면 팁을 만들지 마세요. (속도/강도를 올리라는 팁은 엄격히 금지됩니다.)`

	RecoveryHighlightSelectionPrompt = `

5. **하이라이트 시각 근거 (Highlight Evidence)**:
   - 이 응답이 분석하는 구간 안에서 대상 인물에게 직접 보이는 근거만 추출하세요.
   - 웜업/쿨다운에서는 느린 스트레칭 hold나 모빌리티 동작도 유효한 하이라이트 대상입니다.
   - 오직 장비 세팅 및 화면 밖 벗어남만 제외하세요.
   - 구간당 최대 3개만 출력하고, 근거가 없으면 빈 배열을 출력하세요.
   - type: positive_form(직접 보이는 가동범위/정렬/홀드), form_issue(직접 보이는 정렬·동작 범위 교정점), technique_event(구체적인 스트레칭/가동성 전환 장면).
   - fatigue_onset와 fatigue_point는 관찰 단계에서 출력하지 마세요. reason에는 직접 보이는 위치·동작만 기록하고 보상 원인이나 근육 상태를 추론하지 마세요.
   - confidence는 해당 시각 근거가 영상에서 직접 확인된 확신도이며 0.0~1.0 숫자로 출력하세요.
   - 중요한 장면이면 tags에 key_moment를 추가하세요.
   - movement 필드에는 실제로 관찰된 스트레칭 또는 모빌리티 동작의 공식 표준 영어 명칭(예: "Pigeon Pose", "Ankle Dorsiflexion Rock")을 기입하세요.
   - 반드시 아래 형식의 **highlights** JSON 코드 블록으로 출력하세요 (json이 아닌 highlights 태그 사용):
` + "```highlights\n" + `[{"start":"0:15","end":"0:25","type":"positive_form","movement":"Pigeon Pose","reason":"골반 수평 유지 및 충분한 고관절 굴곡 가동범위","confidence":0.92,"tags":["key_moment"]},{"start":"0:30","end":"0:40","type":"form_issue","movement":"Ankle Dorsiflexion Rock","reason":"발뒤꿈치 들림으로 인한 족배굴곡 제한","confidence":0.88}]` + "\n```"
)

func analysisPromptFor(wt string) string {
	switch strings.ToLower(strings.TrimSpace(wt)) {
	case WorkoutTypeWarmup:
		return WarmupAnalysisPrompt
	case WorkoutTypeCooldown:
		return CooldownAnalysisPrompt
	default:
		return AnalysisPrompt
	}
}

func highlightSelectionPromptFor(wt string) string {
	if IsRecoveryWorkoutType(wt) {
		return RecoveryHighlightSelectionPrompt
	}
	return HighlightSelectionPrompt
}
