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
			PersonalProfile: "Gender: male, Fitness Level: intermediate",
			AppearanceCues:  []string{"흰색 티셔츠", "", "검은색 반바지"},
			HeartRateBPM:    152,
		})
		Expect(withDetails).To(ContainSubstring("## Known Injuries\nshoulder, lower back"))
		Expect(withDetails).To(ContainSubstring("## Athlete Profile\nGender: male, Fitness Level: intermediate"))
		Expect(withDetails).To(ContainSubstring("- 흰색 티셔츠, 검은색 반바지"))
		Expect(withDetails).To(ContainSubstring("152 bpm"))

		minimal := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			WorkoutType: "wod",
		})
		Expect(minimal).NotTo(ContainSubstring("## Known Injuries"))
		Expect(minimal).NotTo(ContainSubstring("## Athlete Profile"))
		Expect(minimal).To(ContainSubstring("[Visual Cues] None provided."))
		Expect(minimal).NotTo(ContainSubstring("## Chunk Heart Rate Reference"))
	})

	It("always appends live observation prompts and places tracking prompt last", func() {
		liveTracking := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			TrackingPrompt: "\nTRACKING_TAIL",
		})
		Expect(liveTracking).To(ContainSubstring(prompt.ObservedSignalsPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.IndependentSegmentPolicyPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.ObservationOnlyOutputCheckPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.CaptureAssessmentPrompt))
		Expect(liveTracking).To(ContainSubstring(prompt.MovementObservationPrompt))
		Expect(liveTracking).To(ContainSubstring("## Output Language Contract"))
		Expect(liveTracking).To(HaveSuffix("\nTRACKING_TAIL"))

		checkIdx := strings.Index(liveTracking, prompt.ObservationOnlyOutputCheckPrompt)
		captureIdx := strings.Index(liveTracking, prompt.CaptureAssessmentPrompt)
		obsIdx := strings.Index(liveTracking, prompt.MovementObservationPrompt)
		langIdx := strings.Index(liveTracking, "## Output Language Contract")
		targetIdx := strings.Index(liveTracking, "## Target Person Confirmation")
		trackIdx := strings.Index(liveTracking, "\nTRACKING_TAIL")
		Expect(checkIdx).To(BeNumerically("<", captureIdx))
		Expect(captureIdx).To(BeNumerically("<", obsIdx))
		Expect(obsIdx).To(BeNumerically("<", langIdx))
		Expect(langIdx).To(BeNumerically("<", targetIdx))
		Expect(targetIdx).To(BeNumerically("<", trackIdx))
	})

	It("keeps static rules and session context as an identical leading prefix before per-chunk HR and tracking", func() {
		baseInput := prompt.ChunkAnalysisInput{
			WorkoutType:     "wod",
			FitnessLevel:    "intermediate",
			OutputLanguage:  prompt.OutputLanguageKo,
			WODDescription:  "Grace\nFor Time:\n30 Clean and Jerks (135/95 lb)",
			MovementHints:   []string{"Clean & Jerk"},
			Injuries:        []string{"lower back"},
			PersonalProfile: "Gender: male, Fitness Level: intermediate",
			AppearanceCues:  []string{"black tee, grey shorts"},
		}
		chunk1Input := baseInput
		chunk1Input.HeartRateBPM = 145
		chunk1Input.TrackingPrompt = "\n## Target Person Tracking Context (Reference Only, Not Proof)\nchunk1"

		chunk2Input := baseInput
		chunk2Input.HeartRateBPM = 172
		chunk2Input.TrackingPrompt = "\n## Target Person Tracking Context (Reference Only, Not Proof)\nchunk2"

		prompt1 := prompt.BuildChunkAnalysis(chunk1Input)
		prompt2 := prompt.BuildChunkAnalysis(chunk2Input)

		hrIdx1 := strings.Index(prompt1, "## Chunk Heart Rate Reference")
		hrIdx2 := strings.Index(prompt2, "## Chunk Heart Rate Reference")
		Expect(hrIdx1).To(BeNumerically(">", 0))
		Expect(hrIdx2).To(Equal(hrIdx1))
		Expect(prompt1[:hrIdx1]).To(Equal(prompt2[:hrIdx2]))

		for _, stableSection := range []string{
			"## Output Language Contract",
			"## User WOD Description",
			"## Candidate Movement Hints",
			"## Known Injuries",
			"## Athlete Profile",
			"## Target Person Confirmation",
		} {
			idx := strings.Index(prompt1, stableSection)
			Expect(idx).To(BeNumerically(">", 0))
			Expect(idx).To(BeNumerically("<", hrIdx1))
		}
	})

	Describe("structured JSON output instructions", func() {
		It("describes unified JSON fields instead of legacy bracket tags and markdown code fences", func() {
			out := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
				WorkoutType: "wod",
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

			Expect(out).To(ContainSubstring("## Output Language Contract"))
			Expect(out).To(ContainSubstring("존댓말"))
			Expect(out).To(ContainSubstring("Standard English"))
			Expect(out).To(ContainSubstring("4-8 words max"))
		})
	})

	Describe("OutputLanguage contract", func() {
		DescribeTable("normalizes language codes cleanly",
			func(raw, want string) {
				Expect(prompt.NormalizeOutputLanguage(raw)).To(Equal(want))
			},
			Entry("empty defaults to ko", "", prompt.OutputLanguageKo),
			Entry("whitespace defaults to ko", "   ", prompt.OutputLanguageKo),
			Entry("ko-KR normalizes to ko", "ko-KR", prompt.OutputLanguageKo),
			Entry("unknown defaults to ko", "ja", prompt.OutputLanguageKo),
			Entry("en normalizes to en", "en", prompt.OutputLanguageEn),
			Entry("en-US normalizes to en", " EN-us ", prompt.OutputLanguageEn),
		)

		It("enforces polite Korean for user-facing fields by default while keeping evidence concisely English", func() {
			out := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{WorkoutType: "wod"})
			Expect(out).To(ContainSubstring("write strictly in natural polite Korean (존댓말 ~요, ~세요, ~습니다; never 반말)"))
			Expect(out).To(ContainSubstring("NEVER write English prose in these fields"))
			Expect(out).To(ContainSubstring("ALWAYS write concise English phrases (4-8 words max"))
			Expect(out).To(ContainSubstring(`ALWAYS provide both "ko" (natural Korean) and "en" (natural English)`))
		})

		It("enforces English user-facing prose when OutputLanguage is en without leaking Korean rules", func() {
			out := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
				WorkoutType:    "wod",
				OutputLanguage: "en-US",
			})
			Expect(out).To(ContainSubstring("write strictly in natural, concise English matching the level tone"))
			Expect(out).To(ContainSubstring("NEVER output Korean characters (only capture_assessment.advice.ko uses Korean when needs_adjustment)"))
			Expect(out).To(ContainSubstring("ALWAYS write concise English phrases (4-8 words max"))
			Expect(out).NotTo(ContainSubstring("존댓말"))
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
		Entry("individual movements", "Individual Movements: Thruster, Pull-up", "## Candidate Movement Hints (User Input, Non-Exclusive)"),
		Entry("for time with rounds", "For Time 5 rounds: 10 Thrusters", "5 rounds — Never assume fatigue from round number alone"),
		Entry("for time korean rounds", "For Time 5 라운드: 10 Thrusters", "5 rounds — Never assume fatigue from round number alone"),
		Entry("for time single", "For Time: 21-15-9 Fran", "For Time — focus on execution intensity and pacing."),
		Entry("amrap", "AMRAP 12 min", "AMRAP — focus on completed rounds/reps and pace sustainability."),
		Entry("emom", "EMOM 10: 3 Power Cleans", "EMOM — focus on movement quality per interval and interval completion."),
		Entry("strength/skill", "1RM Back Squat", "Strength/Skill WOD — prioritize form over pace."),
		Entry("generic WOD", "Chipper workout", "Apply evaluation criteria suited to the WOD format."),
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
		Expect(full).To(Equal("DOB: 1995-04-12, Gender: female, Height: 165cm, Weight: 58.5kg, Fitness Level: advanced"))

		minimal := prompt.FormatProfileSummary(prompt.ProfileSummary{})
		Expect(minimal).To(Equal("Gender: other, Fitness Level: intermediate"))
	})
})

var _ = Describe("FormatTargetPersonContext", func() {
	It("formats appearance string into prompt context block and forbids substituting center bystanders when absent", func() {
		res := prompt.FormatTargetPersonContext("검은 반팔, 회색 반바지, 빨간 나이키 신발")
		Expect(res).To(ContainSubstring("검은 반팔, 회색 반바지, 빨간 나이키 신발"))
		Expect(res).To(ContainSubstring("## Target Person Confirmation"))
		Expect(res).To(ContainSubstring("If zero people match persistent cues"))
		Expect(res).To(ContainSubstring("NEVER substitute a bystander"))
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
		Expect(ctx).To(ContainSubstring("## Candidate Movement Hints"))
		Expect(ctx).To(ContainSubstring("Thruster, Pull-up"))
	})
})

var _ = Describe("BuildHeartRateContext", func() {
	It("omits zero/negative BPM and formats positive heart rate reference", func() {
		Expect(prompt.BuildHeartRateContext(0)).To(BeEmpty())
		Expect(prompt.BuildHeartRateContext(-10)).To(BeEmpty())
		hr := prompt.BuildHeartRateContext(168)
		Expect(hr).To(ContainSubstring("## Chunk Heart Rate Reference"))
		Expect(hr).To(ContainSubstring("168 bpm"))
	})
})

var _ = Describe("BuildChunkAnalysisSplit", func() {
	It("matches BuildChunkAnalysis byte-for-byte when concatenated and isolates per-chunk HR and tracking", func() {
		in := prompt.ChunkAnalysisInput{
			WorkoutType:               "wod",
			FitnessLevel:              "advanced",
			OutputLanguage:            "ko",
			WODDescription:            "AMRAP 15 min: 19 Wallball Shots, 19-cal Row",
			MovementHints:             []string{"Wallball Shot", "Row"},
			Injuries:                  []string{"Left knee"},
			PersonalProfile:           "Gender: male, Fitness Level: advanced",
			AppearanceCues:            []string{"black t-shirt", "red shoes"},
			HeartRateBPM:              164,
			HasPriorTravelingMovement: false,
			TrackingPrompt:            "\nTRACKING_REFERENCE_PROMPT",
		}

		staticPrefix, dynamicSuffix := prompt.BuildChunkAnalysisSplit(in)
		Expect(staticPrefix + dynamicSuffix).To(Equal(prompt.BuildChunkAnalysis(in)))
		Expect(staticPrefix).To(ContainSubstring("## User WOD Description"))
		Expect(staticPrefix).To(ContainSubstring("black t-shirt"))
		Expect(staticPrefix).NotTo(ContainSubstring("164 bpm"))
		Expect(staticPrefix).NotTo(ContainSubstring("TRACKING_REFERENCE_PROMPT"))
		Expect(dynamicSuffix).To(ContainSubstring("164 bpm"))
		Expect(dynamicSuffix).To(ContainSubstring("TRACKING_REFERENCE_PROMPT"))
	})
})
