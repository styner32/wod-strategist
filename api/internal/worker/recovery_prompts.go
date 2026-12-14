package worker

const (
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

func highlightSelectionPromptFor(wt string) string {
	if IsRecoveryWorkoutType(wt) {
		return RecoveryHighlightSelectionPrompt
	}
	return HighlightSelectionPrompt
}
