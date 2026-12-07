package prompt_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/modules/prompt"
)

var _ = Describe("BuildChunkAnalysis", func() {
	It("uses RecoveryChunkPolicyPrompt instead of level policies for warmup and cooldown", func() {
		for _, wt := range []string{"warmup", " Warmup ", "cooldown", "COOLDOWN"} {
			out := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
				WorkoutType:  wt,
				FitnessLevel: "beginner",
			})
			Expect(out).To(ContainSubstring(prompt.RecoveryChunkPolicyPrompt))
			Expect(out).NotTo(ContainSubstring(prompt.LevelPolicyBeginner))
			Expect(out).NotTo(ContainSubstring(prompt.LevelPolicyIntermediate))
			Expect(out).NotTo(ContainSubstring(prompt.LevelPolicyAdvanced))
		}
	})

	DescribeTable("applies the expected fitness level policy for workout sessions",
		func(level, expectedPolicy string) {
			out := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
				WorkoutType:  "wod",
				FitnessLevel: level,
			})
			Expect(out).To(ContainSubstring(expectedPolicy))
			Expect(out).NotTo(ContainSubstring(prompt.RecoveryChunkPolicyPrompt))
		},
		Entry("beginner", "beginner", prompt.LevelPolicyBeginner),
		Entry("advanced", "Advanced", prompt.LevelPolicyAdvanced),
		Entry("intermediate", "intermediate", prompt.LevelPolicyIntermediate),
		Entry("empty defaults to intermediate", "", prompt.LevelPolicyIntermediate),
	)

	It("promotes distance lunges and injects TravelingMovementPolicyPrompt when triggered by hints, WOD, or prior chunk", func() {
		fromWOD := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			WorkoutType:    "wod",
			WODDescription: "For Time: 100ft DB Overhead Lunges",
			MovementHints:  []string{"DB Overhead Lunge", "Pull-up"},
		})
		Expect(fromWOD).To(ContainSubstring("DB Overhead Walking Lunge, Pull-up"))
		Expect(fromWOD).To(ContainSubstring(prompt.TravelingMovementPolicyPrompt))

		fromPrior := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			WorkoutType:               "wod",
			HasPriorTravelingMovement: true,
		})
		Expect(fromPrior).To(ContainSubstring(prompt.TravelingMovementPolicyPrompt))

		stationary := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			WorkoutType:    "wod",
			WODDescription: "AMRAP 10m:\n12 DB Overhead Lunges\n12 Pull-ups",
			MovementHints:  []string{"DB Overhead Lunge", "Pull-up"},
		})
		Expect(stationary).NotTo(ContainSubstring(prompt.TravelingMovementPolicyPrompt))
	})

	It("includes optional injuries, personal profile, appearance cues, and heart rate only when present", func() {
		withDetails := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			WorkoutType:     "wod",
			Injuries:        []string{"shoulder", " ", "lower back"},
			PersonalProfile: "성별: 남, 피트니스 레벨: 중급",
			AppearanceCues:  []string{"흰색 티셔츠", "", "검은색 반바지"},
			HeartRateBPM:    152,
		})
		Expect(withDetails).To(ContainSubstring("## 알려진 부상 사항\nshoulder, lower back"))
		Expect(withDetails).To(ContainSubstring("## 개인 프로필\n성별: 남, 피트니스 레벨: 중급"))
		Expect(withDetails).To(ContainSubstring("- 흰색 티셔츠, 검은색 반바지"))
		Expect(withDetails).To(ContainSubstring("152 bpm"))

		minimal := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			WorkoutType: "wod",
		})
		Expect(minimal).NotTo(ContainSubstring("## 알려진 부상 사항"))
		Expect(minimal).NotTo(ContainSubstring("## 개인 프로필"))
		Expect(minimal).To(ContainSubstring("별도로 지정된 외형 특징이 없습니다"))
		Expect(minimal).NotTo(ContainSubstring("## 청크 심박수 참고값"))
	})

	It("controls target_person fallback, live observation prompts, and tracking prompt ordering", func() {
		legacyTarget := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			TrackingContinuityEnabled: false,
			CaptureFeedbackEnabled:    false,
			ActivityCountingEnabled:   false,
		})
		Expect(legacyTarget).To(ContainSubstring(prompt.TargetPersonPrompt))
		Expect(legacyTarget).NotTo(ContainSubstring(prompt.CaptureAssessmentPrompt))
		Expect(legacyTarget).NotTo(ContainSubstring(prompt.MovementObservationPrompt))

		liveTracking := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			TrackingContinuityEnabled: true,
			CaptureFeedbackEnabled:    true,
			ActivityCountingEnabled:   true,
			TrackingPrompt:            "\nTRACKING_TAIL",
		})
		Expect(liveTracking).NotTo(ContainSubstring(prompt.TargetPersonPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.ObservedSignalsPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.IndependentSegmentPolicyPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.ObservationOnlyOutputCheckPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.CaptureAssessmentPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.MovementObservationPrompt))
		Expect(liveTracking).To(HaveSuffix("\nTRACKING_TAIL"))

		checkIdx := strings.Index(liveTracking, prompt.ObservationOnlyOutputCheckPrompt)
		captureIdx := strings.Index(liveTracking, prompt.CaptureAssessmentPrompt)
		obsIdx := strings.Index(liveTracking, prompt.MovementObservationPrompt)
		trackIdx := strings.Index(liveTracking, "\nTRACKING_TAIL")
		Expect(checkIdx).To(BeNumerically("<", captureIdx))
		Expect(captureIdx).To(BeNumerically("<", obsIdx))
		Expect(obsIdx).To(BeNumerically("<", trackIdx))
	})

	Describe("structured JSON output instructions", func() {
		It("describes unified JSON fields instead of legacy bracket tags and markdown code fences", func() {
			out := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
				WorkoutType:               "wod",
				TrackingContinuityEnabled: false,
				CaptureFeedbackEnabled:    true,
				ActivityCountingEnabled:   true,
			})

			Expect(out).To(ContainSubstring("has_exercise"))
			Expect(out).To(ContainSubstring("exercise_type"))
			Expect(out).To(ContainSubstring("coaching_feedback"))
			Expect(out).To(ContainSubstring("observed_signals"))
			Expect(out).To(ContainSubstring("target_person"))
			Expect(out).To(ContainSubstring("capture_assessment"))
			Expect(out).To(ContainSubstring("movement_observations"))

			Expect(out).NotTo(ContainSubstring("[EXERCISE:"))
			Expect(out).NotTo(ContainSubstring("[NO_EXERCISE]"))
			Expect(out).NotTo(ContainSubstring("```observed_signals"))
			Expect(out).NotTo(ContainSubstring("```target_person"))
			Expect(out).NotTo(ContainSubstring("```capture_assessment"))
			Expect(out).NotTo(ContainSubstring("```movement_observations"))

			Expect(out).To(ContainSubstring("존댓말"))
			Expect(out).To(ContainSubstring("Standard English"))
			Expect(out).To(ContainSubstring("관찰"))
		})
	})
})

var _ = Describe("BuildWODContext", func() {
	DescribeTable("formats workout structure hints",
		func(description, expectedSubstring string) {
			out := prompt.BuildWODContext(description)
			if expectedSubstring == "" {
				Expect(out).To(BeEmpty())
			} else {
				Expect(out).To(ContainSubstring(expectedSubstring))
			}
		},
		Entry("empty", "   ", ""),
		Entry("individual movements", "Individual Movements: Thruster, Pull-up", "## 운동 후보 힌트"),
		Entry("for time with rounds", "For Time 5 rounds: 10 Thrusters", "5 rounds 구성 — 라운드 위치만으로 피로를 가정하지 말고"),
		Entry("for time single", "For Time: 21-15-9 Fran", "For Time 구성 — 강도와 페이스를 중점 평가하세요."),
		Entry("amrap", "AMRAP 12 min", "AMRAP 구성 — 완료 라운드/반복 수와 페이스 유지를 평가하세요."),
		Entry("emom", "EMOM 10: 3 Power Cleans", "EMOM 구성 — 매 인터벌 내 자세 완성도와 미션 완료 여부를 평가하세요."),
		Entry("strength/skill", "1RM Back Squat", "스킬/강도(Strength/Skill) WOD"),
		Entry("generic WOD", "Chipper workout", "적절한 평가 기준을 적용하세요."),
	)
})

var _ = Describe("ExtractAppearanceText", func() {
	DescribeTable("extracts appearance descriptions across JSON and legacy formats",
		func(raw []byte, expected string) {
			Expect(prompt.ExtractAppearanceText(raw)).To(Equal(expected))
		},
		Entry("nil", nil, ""),
		Entry("empty object", []byte(`{}`), ""),
		Entry("null", []byte(`null`), ""),
		Entry("appearance field", []byte(`{"appearance":"  white tee, black shorts  "}`), "white tee, black shorts"),
		Entry("legacy nested fields", []byte(`{"session":{"top":"red top","bottom":"black leggings"},"persistent":{"shoes":"white shoes"},"removable":["cap"]}`), "red top, black leggings, white shoes, cap"),
		Entry("json string", []byte(`"blue hoodie"`), "blue hoodie"),
		Entry("plain text", []byte(`green tank`), "green tank"),
	)
})

var _ = Describe("FormatProfileSummary", func() {
	It("formats full biometric profile and minimal fallback profile", func() {
		female := "female"
		y, m, d := 1995, 4, 12
		h, w := 165, 58.5
		full := prompt.FormatProfileSummary(prompt.ProfileSummary{
			Gender:       &female,
			FitnessLevel: "advanced",
			BirthYear:    &y,
			BirthMonth:   &m,
			BirthDay:     &d,
			HeightCm:     &h,
			WeightKg:     &w,
		})
		Expect(full).To(Equal("생년월일: 1995년 4월 12일, 성별: 여, 키: 165cm, 몸무게: 58.5kg, 피트니스 레벨: 고급"))

		minimal := prompt.FormatProfileSummary(prompt.ProfileSummary{})
		Expect(minimal).To(Equal("성별: 기타, 피트니스 레벨: 중급"))
	})
})

var _ = Describe("FormatTargetPersonContext", func() {
	It("formats appearance string into prompt context block and forbids substituting center bystanders when absent", func() {
		res := prompt.FormatTargetPersonContext("검은 반팔, 회색 반바지, 빨간 나이키 신발")
		Expect(res).To(ContainSubstring("검은 반팔, 회색 반바지, 빨간 나이키 신발"))
		Expect(res).To(ContainSubstring("## 대상 인물 확정"))
		Expect(res).To(ContainSubstring("지속적 외형 특징이 일치하는 인물이 화면에 한 명도 보이지 않으면"))
		Expect(res).To(ContainSubstring("절대 대체하지 마세요"))
		Expect(res).To(ContainSubstring("not_visible"))
	})
})

var _ = Describe("NormalizeMovementHintsForWOD", func() {
	It("promotes distance lunges without mutating input and leaves stationary WODs unchanged", func() {
		input := []string{"DB Overhead Lunge", "Pull-up"}
		promoted := prompt.NormalizeMovementHintsForWOD(input, "For Time: 100ft DB Overhead Lunge")
		Expect(promoted).To(Equal([]string{"DB Overhead Walking Lunge", "Pull-up"}))
		Expect(input).To(Equal([]string{"DB Overhead Lunge", "Pull-up"}))

		stationary := prompt.NormalizeMovementHintsForWOD(input, "AMRAP 10: 12 DB Overhead Lunge")
		Expect(stationary).To(Equal([]string{"DB Overhead Lunge", "Pull-up"}))
	})
})

var _ = Describe("BuildMovementHintsContext", func() {
	It("returns empty for nil/empty slices and formats non-exclusive candidates", func() {
		Expect(prompt.BuildMovementHintsContext(nil)).To(BeEmpty())
		ctx := prompt.BuildMovementHintsContext([]string{"Thruster", "Pull-up"})
		Expect(ctx).To(ContainSubstring("## 운동 후보 힌트"))
		Expect(ctx).To(ContainSubstring("Thruster, Pull-up"))
	})
})

var _ = Describe("BuildHeartRateContext", func() {
	It("omits zero/negative BPM and formats positive heart rate reference", func() {
		Expect(prompt.BuildHeartRateContext(0)).To(BeEmpty())
		Expect(prompt.BuildHeartRateContext(-10)).To(BeEmpty())
		hr := prompt.BuildHeartRateContext(168)
		Expect(hr).To(ContainSubstring("## 청크 심박수 참고값"))
		Expect(hr).To(ContainSubstring("168 bpm"))
	})
})
