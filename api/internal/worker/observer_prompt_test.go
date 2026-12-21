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
	It("bounds unassessed spans to the context and ignores isolated single black frames", func() {
		slot := activityReviewWindowSlot{WinStart: 29.5, WinEnd: 79.5, CoreStart: 39.5, CoreEnd: 69.5}
		prompt := buildActivityReviewWindowPrompt(db.Session{}, nil, slot, "", "")
		Expect(prompt).To(ContainSubstring("29.500000 <= start_secs < end_secs <= 79.500000"))
		Expect(prompt).To(ContainSubstring("non-empty reason"))
		Expect(prompt).To(ContainSubstring("Exception for isolated single black or blank transition frames"))
		Expect(prompt).To(ContainSubstring("clipped incomplete_cycle spans"))
	})

	It("counts a connected Clean & Jerk once in both live and review observations", func() {
		live := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{WorkoutType: WorkoutTypeWOD})
		review := buildActivityReviewWindowPrompt(db.Session{}, nil, activityReviewWindowSlot{}, "", "")
		for _, prompt := range []string{live, review} {
			Expect(prompt).To(ContainSubstring("record as ONE 'Clean & Jerk' event"))
			Expect(prompt).To(ContainSubstring("never merge separate Clean and Jerk"))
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
			Expect(prompt).To(ContainSubstring("NEVER use generic 'Jump Rope'"))
			Expect(prompt).To(ContainSubstring("'Double-under' or 'Single-under'"))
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
		Expect(prompt).To(ContainSubstring("## Observation-Only Boundary: Facts vs Causes"))
		Expect(prompt).To(ContainSubstring("never judge fatigue (presence/level/onset/cause)"))
		Expect(prompt).To(ContainSubstring(`even hedged with "likely", "possible", "suspected"`))
		Expect(prompt).To(ContainSubstring("all JSON strings"))
		Expect(prompt).To(ContainSubstring("never merge multiple sets under one long rest"))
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
			Expect(prompt).To(ContainSubstring("completed rep timestamp and visual evidence intact"))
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
			Expect(prompt).To(ContainSubstring("means fatigue is not judged here, not absence of fatigue"))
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
		Expect(prompt).To(ContainSubstring("Occluded apparatus rule:"))
		Expect(prompt).NotTo(ContainSubstring("Session candidate movements"))
		Expect(prompt).To(ContainSubstring("Evidence must be inside the context window"))
		Expect(prompt).To(ContainSubstring(`"direct_observation"`))
	})

	It("includes canonical SessionMovements as non-exclusive context without prescriptions in Agentic highlight prompts", func() {
		prompt := agenticHighlightPrompt(
			AgenticHighlights{
				Duration:         1020,
				Person:           "black tee, red shoes",
				SessionMovements: []string{"Wallball Shot", "Row"},
			},
			AgenticHighlight{Highlight: HighlightSegment{Start: "11:24.2", End: "11:44.2"}},
		)
		checkBoundary(prompt)
		Expect(prompt).To(ContainSubstring("Prior labels and judgments are deliberately omitted."))
		Expect(prompt).To(ContainSubstring("Occluded apparatus rule:"))
		Expect(prompt).To(ContainSubstring("Session candidate movements (non-exclusive plan reference, not visual proof; counts/loads omitted): Wallball Shot, Row."))
		Expect(prompt).To(ContainSubstring("Never assert a listed movement without direct visual motion evidence"))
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
		Expect(prompt).To(ContainSubstring("Bodyweight drills, joint circles, dynamic mobility"))
		Expect(prompt).To(ContainSubstring("never set has_exercise: false solely for lack of equipment"))
		Expect(prompt).To(ContainSubstring(`has_exercise: true, exercise_type: "Unknown"`))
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
		Expect(segPrompt).To(ContainSubstring("simultaneous two-foot floor takeoff"))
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
		Expect(stationaryChunk).NotTo(ContainSubstring("## Traveling Movement Rules"))

		travelingChunk := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{
			WorkoutType:    WorkoutTypeWOD,
			WODDescription: "For Time:\n200ft Dumbbell Overhead Lunge\n30 Pull-ups",
			MovementHints:  []string{"Dumbbell Overhead Lunge", "Pull-up"},
		})
		checkBoundary(travelingChunk)
		Expect(travelingChunk).To(ContainSubstring("## Traveling Movement Rules"))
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
		Expect(thrusterSegPrompt).NotTo(ContainSubstring("## Traveling Movement Rules"))

		lungeSegPrompt := w.buildSegmentAnalysisPrompt(mixedPayload, Segment{Start: "0:45", End: "1:30", Type: "Dumbbell Overhead Lunge"}, "")
		checkBoundary(lungeSegPrompt)
		Expect(lungeSegPrompt).To(ContainSubstring("## Traveling Movement Rules"))

		bbjSegPrompt := w.buildSegmentAnalysisPrompt(
			VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD, Movements: []string{"Burpee Broad Jump"}},
			Segment{Start: "1:30", End: "2:10", Type: "Burpee Broad Jump"},
			"",
		)
		checkBoundary(bbjSegPrompt)
		Expect(bbjSegPrompt).To(ContainSubstring("## Traveling Movement Rules"))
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
		Expect(reviewPrompt).To(ContainSubstring("ONLY when simultaneous two-foot takeoff is directly visible"))
		Expect(reviewPrompt).To(ContainSubstring("whenever one foot steps onto box first without two-foot takeoff"))
		Expect(reviewPrompt).To(ContainSubstring("'Box Step-up' / 'Box Step-over'"))
		Expect(reviewPrompt).To(ContainSubstring("ONLY when elbows reach full overhead lockout AND both feet recover to standing alignment"))
		Expect(reviewPrompt).To(ContainSubstring("dropping/lowering bar early -> complete: false in unassessed with reason: incomplete_cycle"))
	})
})
