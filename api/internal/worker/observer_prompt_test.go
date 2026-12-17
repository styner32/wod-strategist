package worker

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"go.uber.org/zap"
)

var _ = Describe("buildActivityReviewWindowPrompt", func() {
	It("counts a connected Clean & Jerk once in both live and review observations", func() {
		live := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{WorkoutType: WorkoutTypeWOD})
		review := buildActivityReviewWindowPrompt(db.Session{}, nil, activityReviewWindowSlot{}, "", "")
		for _, prompt := range []string{live, review} {
			Expect(prompt).To(ContainSubstring("'Clean & Jerk' 한 건으로 기록"))
			Expect(prompt).To(ContainSubstring("독립된 클린과 저크는 합치지 마세요"))
		}
	})

	It("passes only canonical Clean & Jerk candidates without the prescription", func() {
		session := db.Session{
			WODDescription: "Grace\nFor Time:\n30 Clean and Jerks (135/95 lb)",
			MovementHints:  db.JSONDocument(`["Clean and Jerk", "C&J", "Deadlift", "30 Clean and Jerks"]`),
		}
		slot := activityReviewWindowSlot{WinEnd: 40, CoreEnd: 30}
		prompt := buildActivityReviewWindowPrompt(session, nil, slot, "", "")
		hint := promptpkg.BuildMovementHintsContext([]string{"Clean & Jerk"})
		Expect(prompt).To(ContainSubstring(hint))
		Expect(strings.Replace(prompt, hint, "", 1)).To(Equal(
			buildActivityReviewWindowPrompt(db.Session{}, nil, slot, "", ""),
		))
	})

	It("forbids generic Jump Rope and forwards canonical Double-under and Single-under hints without prescription counts", func() {
		live := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{WorkoutType: WorkoutTypeWOD})
		review := buildActivityReviewWindowPrompt(db.Session{}, nil, activityReviewWindowSlot{}, "", "")
		for _, prompt := range []string{live, review} {
			Expect(prompt).To(ContainSubstring("'Jump Rope' 같은 포괄적 명칭을 쓰지 말고"))
			Expect(prompt).To(ContainSubstring("'Double-under' 또는 'Single-under'"))
		}

		session := db.Session{
			WODDescription: "5 sets: 100 Double-under, 50 Single-under",
			MovementHints:  db.JSONDocument(`["DU", "Double Unders", "SU", "Jump Rope", "Deadlift"]`),
		}
		slot := activityReviewWindowSlot{WinEnd: 40, CoreEnd: 30}
		prompt := buildActivityReviewWindowPrompt(session, nil, slot, "", "")
		hint := promptpkg.BuildMovementHintsContext([]string{"Double-under", "Single-under"})
		Expect(prompt).To(ContainSubstring(hint))
		Expect(prompt).NotTo(ContainSubstring("100 Double-under"))
		Expect(strings.Replace(prompt, hint, "", 1)).To(Equal(
			buildActivityReviewWindowPrompt(db.Session{}, nil, slot, "", ""),
		))

		combinedSession := db.Session{
			MovementHints: db.JSONDocument(`["Clean and Jerk", "Double-under", "Front Squat"]`),
		}
		combinedPrompt := buildActivityReviewWindowPrompt(combinedSession, nil, slot, "", "")
		Expect(combinedPrompt).To(ContainSubstring(
			promptpkg.BuildMovementHintsContext([]string{"Clean & Jerk", "Double-under"}),
		))
	})
})

var _ = Describe("Observation-only prompt boundaries", func() {
	var w *Worker

	BeforeEach(func() {
		w = NewWorker(nil, nil, "", nil, nil, zap.NewNop())
	})

	// Check assembled prompts: policy/context appended after a base prompt must
	// not restore the old instruction to diagnose physiology from movement.
	checkBoundary := func(prompt string) {
		Expect(prompt).To(ContainSubstring("관찰 전용 경계: 보이는 현상과 원인을 분리"))
		Expect(prompt).To(ContainSubstring("피로의 유무·수준·시작·원인"))
		Expect(prompt).To(ContainSubstring("가능성"))
		Expect(prompt).To(ContainSubstring("모든 JSON 문자열에 동일하게 적용"))
		Expect(prompt).To(ContainSubstring("여러 세트를 하나의 긴 휴식으로 덮지 마세요"))
		Expect(prompt).To(ContainSubstring(promptpkg.ObservationOnlyOutputCheckPrompt))
		for _, obsolete := range []string{
			"피로가 자세에 어떤 영향을", "힘의 누수(Force Leakage)",
			"피로 신호로 인정", "피로는 운동 반복 중에만 판정",
			"약한 근육을 강화", "피로를 이겨내", "fatigue_onset(피로",
			"호흡 유도, 호흡과 결합된", "준비도(Readiness)",
		} {
			Expect(prompt).NotTo(ContainSubstring(obsolete))
		}
	}

	DescribeTable("preserves complete timed evidence across workout segment routes",
		func(workoutType string) {
			p := VideoAnalysisPayload{WorkoutType: workoutType, Movements: []string{"Power Clean"}, Injuries: []string{"Knee"}}
			prompt := w.buildSegmentAnalysisPrompt(p, Segment{Start: "0:10.25", End: "0:30.75", Type: "Power Clean"}, "")
			checkBoundary(prompt)
			Expect(strings.HasSuffix(prompt, promptpkg.ObservationOnlyOutputCheckPrompt)).To(BeTrue())
			Expect(prompt).To(ContainSubstring("rep_events"))
			Expect(prompt).To(ContainSubstring("form_observations"))
			Expect(prompt).To(ContainSubstring("rom_observations"))
			Expect(prompt).To(ContainSubstring("pace_observations"))
			Expect(prompt).To(ContainSubstring("완료된 반복별 시각"))
			Expect(prompt).To(ContainSubstring("fatigue_onset와 fatigue_point는 관찰 단계에서 출력하지 마세요"))
			Expect(prompt).To(ContainSubstring("type: positive_form("))
			Expect(prompt).To(ContainSubstring("limited_*는 현재 동작에서 보인 범위만"))
		},
		Entry("WOD segment", WorkoutTypeWOD),
		Entry("warmup segment", WorkoutTypeWarmup),
		Entry("cooldown segment", WorkoutTypeCooldown),
		Entry("accessory segment", WorkoutTypeAccessory),
	)

	DescribeTable("keeps chunk metrics unknown for physiological judgments after context injection",
		func(route string) {
			var prompt string
			switch route {
			case "chunk":
				prompt = promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{HeartRateBPM: 168, WODDescription: "Power Clean"})
			case "debug chunk":
				prompt = w.buildChunkDebugReanalysisPrompt(&chunkDebugTarget{HeartRateBPM: 168, WODDescription: "Power Clean"})
			case "recovery chunk":
				prompt = promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{WorkoutType: WorkoutTypeWarmup, HeartRateBPM: 168})
			}
			checkBoundary(prompt)
			Expect(prompt).To(ContainSubstring("168 bpm"))
			Expect(prompt).To(ContainSubstring(`"exertion_estimate": "unknown"`))
			Expect(prompt).To(ContainSubstring(`"fatigue_evidence_types": []`))
			Expect(prompt).To(ContainSubstring("이는 피로가 없다는 뜻이 아니라 관찰 단계에서 피로를 판정하지 않았다는 뜻"))
		},
		Entry("chunk", "chunk"),
		Entry("debug chunk", "debug chunk"),
		Entry("recovery chunk", "recovery chunk"),
	)

	DescribeTable("does not reintroduce muscle weakness or effort prescriptions through fitness policy",
		func(level string) {
			prompt := promptpkg.BaseChunkAnalysis() + promptpkg.LevelPolicy(level) + promptpkg.ObservedSignalsPrompt + promptpkg.ObservationOnlyOutputCheckPrompt
			checkBoundary(prompt)
			Expect(prompt).NotTo(ContainSubstring("피로를 무시"))
			Expect(prompt).NotTo(ContainSubstring("수행 여유가 있어 보이면"))
		},
		Entry("beginner", "beginner"), Entry("intermediate", "intermediate"), Entry("advanced", "advanced"),
	)

	It("applies the same observation boundary to Agentic highlight reasons without changing JSON output", func() {
		prompt := agenticHighlightPrompt(AgenticHighlights{Duration: 60, Person: "foreground athlete"}, AgenticHighlight{Highlight: HighlightSegment{Start: "0:10", End: "0:15"}})
		checkBoundary(prompt)
		Expect(prompt).To(ContainSubstring("one JSON object, without markdown fences"))
		Expect(prompt).To(ContainSubstring("Prior labels and judgments are deliberately omitted"))
		Expect(prompt).To(ContainSubstring("Evidence must be inside the context window"))
		Expect(prompt).To(ContainSubstring(`"direct_observation"`))
	})

	It("keeps injury-focused supplementary video analysis observational after profile and timestamp context", func() {
		prompt := w.buildInjuryAnalysisPrompt(InjuryAnalysisPayload{Injuries: []string{"Knee"}, FocusTimestamps: `[{"start":"0:10","end":"0:15","reason":"무릎 내전"}]`})
		checkBoundary(prompt)
		Expect(prompt).To(ContainSubstring("0:10"))
		Expect(prompt).To(ContainSubstring("Knee"))
		Expect(prompt).To(ContainSubstring("통증 유무나 안전한 복귀 여부를 영상으로 판정하지"))
		Expect(prompt).NotTo(ContainSubstring("부상 부위를 보호하기 위한 보상 작용"))
		Expect(prompt).NotTo(ContainSubstring("팁 3가지"))
	})

	It("keeps observable equipment-free warmup exercise distinct from no exercise", func() {
		prompt := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{WorkoutType: WorkoutTypeWarmup})
		checkBoundary(prompt)
		Expect(prompt).To(ContainSubstring("기구 없이 수행하는 맨몸 동작"))
		Expect(prompt).To(ContainSubstring("기구를 들고 있지 않다는 이유로 has_exercise를 false로 출력하지"))
		Expect(prompt).To(ContainSubstring(`운동은 보이지만 정확한 종목이 불명확하면 has_exercise를 true, exercise_type을 "Unknown"으로`))
	})

	It("enforces visual takeoff distinction for Box Jump vs Box Step-up and boundary incomplete_cycle rules", func() {
		wCounting := NewWorker(nil, nil, "", nil, nil, zap.NewNop())

		segPrompt := wCounting.buildSegmentAnalysisPrompt(
			VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD, WODDescription: "Box Jump Over", Movements: []string{"Box Jump Over"}},
			Segment{Start: "14:10", End: "14:30", Type: "Box Jump Over"},
			"",
		)
		checkBoundary(segPrompt)
		Expect(segPrompt).To(ContainSubstring("Box Step-up / Box Step-over"))
		Expect(segPrompt).To(ContainSubstring("두 발이 바닥에서 동시에 떨어져"))
		Expect(segPrompt).To(ContainSubstring(`emit activity "rest" with target_confirmed true`))

		basePrompt := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{WorkoutType: WorkoutTypeWOD, WODDescription: "Box Jump Over"})
		checkBoundary(basePrompt)
		Expect(basePrompt).To(ContainSubstring("Box Step-up / Box Step-over"))
		Expect(basePrompt).To(ContainSubstring("Box Step-up"))
		Expect(basePrompt).To(ContainSubstring("reason: incomplete_cycle"))
	})

	It("injects TravelingMovementPolicyPrompt only for traveling lunge / Burpee Broad Jump contexts while keeping stationary prompts untouched", func() {
		stationaryChunk := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{
			WorkoutType:    WorkoutTypeWOD,
			WODDescription: "AMRAP 10m:\n12 DB Overhead Lunges\n12 Pull-ups",
			MovementHints:  []string{"DB Overhead Lunge", "Pull-up"},
		})
		checkBoundary(stationaryChunk)
		Expect(stationaryChunk).NotTo(ContainSubstring("이동형 종목 관찰 규칙"))

		travelingChunk := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{
			WorkoutType:    WorkoutTypeWOD,
			WODDescription: "For Time:\n200ft Dumbbell Overhead Lunge\n30 Pull-ups",
			MovementHints:  []string{"Dumbbell Overhead Lunge", "Pull-up"},
		})
		checkBoundary(travelingChunk)
		Expect(travelingChunk).To(ContainSubstring("이동형 종목 관찰 규칙"))
		Expect(travelingChunk).To(ContainSubstring("DB Overhead Walking Lunge"))
		Expect(travelingChunk).To(ContainSubstring(`unit: "seconds"`))

		// In a mixed WOD, a stationary Thruster segment in Pass 2 must NOT receive TravelingMovementPolicyPrompt.
		mixedPayload := VideoAnalysisPayload{
			WorkoutType:    WorkoutTypeWOD,
			WODDescription: "For Time:\n21 Thrusters\n200ft DB Overhead Walking Lunge",
			Movements:      []string{"Thruster", "DB Overhead Walking Lunge"},
		}
		thrusterSegPrompt := w.buildSegmentAnalysisPrompt(mixedPayload, Segment{Start: "0:00", End: "0:40", Type: "Thruster"}, "")
		checkBoundary(thrusterSegPrompt)
		Expect(thrusterSegPrompt).NotTo(ContainSubstring("이동형 종목 관찰 규칙"))

		lungeSegPrompt := w.buildSegmentAnalysisPrompt(mixedPayload, Segment{Start: "0:45", End: "1:30", Type: "Dumbbell Overhead Lunge"}, "")
		checkBoundary(lungeSegPrompt)
		Expect(lungeSegPrompt).To(ContainSubstring("이동형 종목 관찰 규칙"))

		bbjSegPrompt := w.buildSegmentAnalysisPrompt(
			VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD, Movements: []string{"Burpee Broad Jump"}},
			Segment{Start: "1:30", End: "2:10", Type: "Burpee Broad Jump"},
			"",
		)
		checkBoundary(bbjSegPrompt)
		Expect(bbjSegPrompt).To(ContainSubstring("이동형 종목 관찰 규칙"))
		Expect(bbjSegPrompt).To(ContainSubstring("Burpee Broad Jump"))
	})

	It("enforces per-rep two-foot takeoff for Box Jump vs Step-up and lockout plus foot-recovery completion for Split Jerk in Activity Review prompts", func() {
		reviewPrompt := buildActivityReviewWindowPrompt(
			db.Session{WorkoutType: WorkoutTypeWOD},
			nil,
			activityReviewWindowSlot{WinStart: 0, WinEnd: 30, CoreStart: 10, CoreEnd: 20},
			"", "",
		)
		Expect(reviewPrompt).To(ContainSubstring(promptpkg.MovementObservationPrompt))
		Expect(reviewPrompt).To(ContainSubstring("두 발이 바닥에서 동시에 떨어져 양발로 점프 도약하는 순간이 직접 보일 때만 분류"))
		Expect(reviewPrompt).To(ContainSubstring("양발 동시 이륙 없이 한 발을 먼저 박스 위에 딛고 체중을 실어 올라서면"))
		Expect(reviewPrompt).To(ContainSubstring("반드시 Box Step-up / Box Step-over로 분류"))
		Expect(reviewPrompt).To(ContainSubstring("팔꿈치 완전 락아웃과 양발 회수·정렬까지 완료했을 때만 complete: true"))
		Expect(reviewPrompt).To(ContainSubstring("발 회수 전에 바벨을 내리거나 떨어뜨리면 미완료이므로 complete: false로 unassessed(reason: incomplete_cycle) 기록"))
	})
})
