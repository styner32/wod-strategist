package video_analysis

import (
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
)

var _ = Describe("ParseChunkResponse", func() {
	Describe("exercise tag extraction and stripping", func() {
		It("extracts [EXERCISE: ...] tags case-insensitively and strips them from Output", func() {
			cases := []struct {
				raw      string
				exercise string
				output   string
			}{
				{
					raw:      "[EXERCISE: Snatch]\nGreat form on the pull",
					exercise: "Snatch",
					output:   "Great form on the pull",
				},
				{
					raw:      "[EXERCISE: Back Squat]\nKeep it up",
					exercise: "Back Squat",
					output:   "Keep it up",
				},
				{
					raw:      "[EXERCISE: Pull-up]\nNice kipping",
					exercise: "Pull-up",
					output:   "Nice kipping",
				},
				{
					raw:      "[exercise: deadlift]\nFeedback",
					exercise: "deadlift",
					output:   "Feedback",
				},
			}

			for _, tc := range cases {
				parsed := ParseChunkResponse(tc.raw, ParseChunkOptions{})
				Expect(parsed.ExerciseType).To(Equal(tc.exercise))
				Expect(parsed.Output).To(Equal(tc.output))
			}
		})

		It("returns empty ExerciseType and strips [NO_EXERCISE] case-insensitively", func() {
			for _, raw := range []string{"[NO_EXERCISE]", "[NO_EXERCISE]\n", "[no_exercise]\nResting between sets"} {
				parsed := ParseChunkResponse(raw, ParseChunkOptions{})
				Expect(parsed.ExerciseType).To(BeEmpty())
				Expect(parsed.Output).NotTo(ContainSubstring("NO_EXERCISE"))
				Expect(parsed.Output).NotTo(ContainSubstring("no_exercise"))
			}

			withText := ParseChunkResponse("[no_exercise]\nResting between sets", ParseChunkOptions{})
			Expect(withText.Output).To(Equal("Resting between sets"))
			Expect(ParseChunkResponse("[NO_EXERCISE]", ParseChunkOptions{}).Output).To(BeEmpty())
		})

		It("returns empty ExerciseType and preserves text when no tag is present", func() {
			parsed := ParseChunkResponse("Just feedback text", ParseChunkOptions{})
			Expect(parsed.ExerciseType).To(BeEmpty())
			Expect(parsed.Output).To(Equal("Just feedback text"))
		})
	})

	Describe("observed_signals extraction, fallback, and stripping", func() {
		It("preserves unevaluated physiology while retaining visible form and timing", func() {
			input := "```observed_signals\n" +
				`{"movement":"Power Clean","activity_state":"exercise","rep_count":3,"avg_cadence_s":2.5,"exertion_estimate":"unknown","form_issues_seen":["캐치 순간 팔꿈치가 아래쪽을 향함"],"fatigue_visually_established":false,"fatigue_evidence_types":[],"fatigue_evidence":[]}` +
				"\n```"

			parsed := ParseChunkResponse(input, ParseChunkOptions{})
			var signals map[string]any
			Expect(json.Unmarshal([]byte(parsed.ObservedSignals), &signals)).To(Succeed())
			Expect(signals).To(HaveKeyWithValue("exertion_estimate", "unknown"))
			Expect(signals).To(HaveKeyWithValue("fatigue_visually_established", false))
			Expect(signals).To(HaveKeyWithValue("rep_count", float64(3)))
			Expect(signals).To(HaveKeyWithValue("avg_cadence_s", 2.5))
			Expect(signals["form_issues_seen"]).To(ContainElement("캐치 순간 팔꿈치가 아래쪽을 향함"))
			Expect(signals["fatigue_evidence_types"]).To(BeEmpty())
			Expect(signals["fatigue_evidence"]).To(BeEmpty())
			Expect(parsed.Output).To(BeEmpty())
		})

		It("extracts and strips ```observed_signals, ```json, and bare ``` blocks containing movement", func() {
			cases := []struct {
				raw      string
				movement string
				output   string
			}{
				{
					raw:      "엉덩이를 더 내려주세요.\n```observed_signals\n{\"movement\": \"Deadlift\", \"rep_count\": 5}\n```",
					movement: "Deadlift",
					output:   "엉덩이를 더 내려주세요.",
				},
				{
					raw:      "좋은 자세입니다.\n```json\n{\"movement\": \"Snatch\", \"rep_count\": 3, \"exertion_estimate\": \"high\", \"form_issues_seen\": []}\n```",
					movement: "Snatch",
					output:   "좋은 자세입니다.",
				},
				{
					raw:      "코칭 피드백\n```\n{\"movement\": \"Squat\", \"rep_count\": 8, \"avg_cadence_s\": 2.5, \"exertion_estimate\": \"moderate\", \"form_issues_seen\": [\"knee_valgus\"]}\n```",
					movement: "Squat",
					output:   "코칭 피드백",
				},
			}

			for _, tc := range cases {
				parsed := ParseChunkResponse(tc.raw, ParseChunkOptions{})
				var signals map[string]any
				Expect(json.Unmarshal([]byte(parsed.ObservedSignals), &signals)).To(Succeed())
				Expect(signals).To(HaveKeyWithValue("movement", tc.movement))
				Expect(parsed.Output).To(Equal(tc.output))
			}
		})

		It("returns {} when no observed_signals block is present or JSON is invalid", func() {
			missing := ParseChunkResponse("just coaching text, nothing else", ParseChunkOptions{})
			Expect(missing.ObservedSignals).To(Equal("{}"))
			Expect(missing.Output).To(Equal("just coaching text, nothing else"))

			invalid := ParseChunkResponse("```observed_signals\n{invalid json\n```", ParseChunkOptions{})
			Expect(invalid.ObservedSignals).To(Equal("{}"))
		})

		It("sanitizes fatigue signals extracted from observed_signals", func() {
			input := "```observed_signals\n" +
				`{"movement":"Walking","activity_state":"walking","fatigue_visually_established":true,"fatigue_evidence_types":["rep_slowdown"],"fatigue_evidence":["slow walking"]}` +
				"\n```"

			parsed := ParseChunkResponse(input, ParseChunkOptions{})
			var signals map[string]any
			Expect(json.Unmarshal([]byte(parsed.ObservedSignals), &signals)).To(Succeed())
			Expect(signals["fatigue_visually_established"]).To(BeFalse())
			Expect(signals["fatigue_evidence_types"]).To(BeEmpty())
			Expect(signals["fatigue_evidence"]).To(BeEmpty())
		})

		It("preserves unrelated fenced code blocks in Output", func() {
			input := "자세 설명입니다.\n```text\n참고 메모: 1분 휴식\n```"
			parsed := ParseChunkResponse(input, ParseChunkOptions{})
			Expect(parsed.ObservedSignals).To(Equal("{}"))
			Expect(parsed.Output).To(ContainSubstring("참고 메모: 1분 휴식"))
		})
	})

	Describe("target_person extraction, clamping, merging, and stripping", func() {
		It("extracts target_person from explicit tag or ```json fallback and strips it from Output", func() {
			input := "Beginning of response\n```json\n" +
				`{"matched_cues":["Black t-shirt","Grey shorts"],"confidence":0.9,"ambiguous":false}` +
				"\n```\nRest of analysis text."

			parsed := ParseChunkResponse(input, ParseChunkOptions{})
			Expect(parsed.TargetConfidence).To(Equal(0.9))
			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.MatchedCues).To(Equal([]string{"Black t-shirt", "Grey shorts"}))
			Expect(parsed.Output).NotTo(ContainSubstring("matched_cues"))
			Expect(parsed.Output).To(ContainSubstring("Beginning of response"))
			Expect(parsed.Output).To(ContainSubstring("Rest of analysis text."))
		})

		It("clamps confidence to <=0.5 when ambiguous and within [0.0, 1.0]", func() {
			ambiguous := "```target_person\n" + `{"matched_cues":["Red Metcon"],"confidence":0.8,"ambiguous":true}` + "\n```"
			parsedAmbiguous := ParseChunkResponse(ambiguous, ParseChunkOptions{})
			Expect(parsedAmbiguous.TargetConfidence).To(Equal(0.5))

			high := "```target_person\n" + `{"matched_cues":["Red Metcon"],"confidence":1.4,"ambiguous":false}` + "\n```"
			Expect(ParseChunkResponse(high, ParseChunkOptions{}).TargetConfidence).To(Equal(1.0))

			low := "```target_person\n" + `{"matched_cues":["Red Metcon"],"confidence":-0.3,"ambiguous":false}` + "\n```"
			Expect(ParseChunkResponse(low, ParseChunkOptions{}).TargetConfidence).To(Equal(0.0))
		})

		It("returns defaults when target_person block is missing or invalid JSON", func() {
			missing := ParseChunkResponse("Plain analysis without JSON block", ParseChunkOptions{})
			Expect(missing.TargetCues).To(Equal("{}"))
			Expect(missing.TargetConfidence).To(Equal(0.5))

			invalid := ParseChunkResponse("```target_person\n{not json\n```", ParseChunkOptions{})
			Expect(invalid.TargetCues).To(Equal("{}"))
			Expect(invalid.TargetConfidence).To(Equal(0.5))
		})

		It("retains valid sorted/capped boxes, frame_region, and station while dropping model reference_image and preserving legacy shape", func() {
			raw := "```target_person\n" +
				`{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9,"boxes":[{"t":9,"box_2d":[100,200,900,500]},{"t":1,"box_2d":[100,200,900,500]},{"t":5,"box_2d":[500,100,400,400]},{"t":4,"box_2d":[100,200,900,500]},{"t":6,"box_2d":[100,200,900,500]}],"frame_region":"left","station":"rower","reference_image":"videos/9/other/tracking/1.jpg"}` +
				"\n```"
			parsed := ParseChunkResponse(raw, ParseChunkOptions{})
			Expect(parsed.TargetConfidence).To(Equal(0.9))

			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.Boxes).To(HaveLen(3))
			Expect([]float64{tp.Boxes[0].T, tp.Boxes[1].T, tp.Boxes[2].T}).To(Equal([]float64{1, 4, 6}))
			Expect(tp.FrameRegion).To(Equal("left"))
			Expect(tp.Station).To(Equal("rower"))
			Expect(tp.ReferenceImage).To(BeEmpty())

			legacy := ParseChunkResponse("```target_person\n"+`{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9}`+"\n```", ParseChunkOptions{})
			Expect(legacy.TargetCues).To(Equal(`{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9}`))
		})

		It("supports boxes-only target_person blocks without matched_cues", func() {
			raw := "[NO_EXERCISE]\n```target_person\n" +
				`{"boxes":[{"t":2.5,"box_2d":[110,300,940,610]}],"confidence":0.88,"ambiguous":false,"frame_region":"center","station":"floor"}` +
				"\n```"
			parsed := ParseChunkResponse(raw, ParseChunkOptions{})
			Expect(parsed.ExerciseType).To(BeEmpty())
			Expect(parsed.Output).To(BeEmpty())
			Expect(parsed.TargetConfidence).To(Equal(0.88))

			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.MatchedCues).To(BeEmpty())
			Expect(tp.Boxes).To(HaveLen(1))
			Expect(tp.Station).To(Equal("floor"))
		})

		It("merges multiple target_person blocks and strips all of them from Output", func() {
			raw := "좋은 자세입니다.\n```target_person\n" +
				`{"matched_cues":["black shirt"],"ambiguous":false,"confidence":0.9}` +
				"\n```\n```target_person\n" +
				`{"matched_cues":[],"ambiguous":false,"confidence":0.92,"boxes":[{"t":0.5,"box_2d":[120,400,980,620]}],"frame_region":"center","station":"barbell"}` +
				"\n```"

			parsed := ParseChunkResponse(raw, ParseChunkOptions{})
			Expect(parsed.TargetConfidence).To(Equal(0.92))
			Expect(parsed.Output).To(Equal("좋은 자세입니다."))

			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.MatchedCues).To(Equal([]string{"black shirt"}))
			Expect(tp.Boxes).To(HaveLen(1))
			Expect(tp.FrameRegion).To(Equal("center"))
			Expect(tp.Station).To(Equal("barbell"))
		})
	})

	Describe("capture_assessment and movement_observations", func() {
		It("strips live blocks from Output even when capture feedback and activity counting are disabled", func() {
			raw := "[NO_EXERCISE]\n휴식 중입니다.\n```CAPTURE_ASSESSMENT\n" +
				`{"state":"needs_adjustment","issue":"dark","evidence":"body silhouette indistinct","advice":{"ko":"조명을 밝혀주세요","en":"Improve lighting"}}` +
				"\n```\n```movement_observations\n" +
				`{"version":1,"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}` +
				"\n```"

			parsed := ParseChunkResponse(raw, ParseChunkOptions{
				DurationSecs:            10,
				CaptureFeedbackEnabled:  false,
				ActivityCountingEnabled: false,
			})
			Expect(parsed.Output).To(Equal("휴식 중입니다."))
			Expect(parsed.CaptureAssessment).To(BeNil())
			Expect(parsed.MovementObservations).To(BeNil())
			Expect(parsed.ObservedSignals).To(Equal("{}"))
			Expect(parsed.TargetCues).To(Equal("{}"))
		})

		It("handles CaptureFeedbackEnabled missing, good, valid needs_adjustment, and invalid needs_adjustment cases", func() {
			missing := ParseChunkResponse("코칭 텍스트", ParseChunkOptions{CaptureFeedbackEnabled: true})
			var ca activity.CaptureAssessment
			Expect(json.Unmarshal(missing.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca.State).To(Equal("unknown"))

			goodRaw := "```capture_assessment\n" + `{"state":"good","issue":"dark","evidence":"extra"}` + "\n```"
			good := ParseChunkResponse(goodRaw, ParseChunkOptions{CaptureFeedbackEnabled: true})
			Expect(json.Unmarshal(good.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca).To(Equal(activity.CaptureAssessment{State: "good"}))

			validRaw := "[NO_EXERCISE]\n```CAPTURE_ASSESSMENT\n" +
				`{"state":"needs_adjustment","issue":"dark","evidence":"body silhouette indistinct","advice":{"ko":"조명을 밝혀주세요","en":"Improve lighting"}}` +
				"\n```"
			valid := ParseChunkResponse(validRaw, ParseChunkOptions{CaptureFeedbackEnabled: true})
			Expect(valid.Output).To(BeEmpty())
			Expect(json.Unmarshal(valid.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca.State).To(Equal("needs_adjustment"))
			Expect(ca.Issue).To(Equal("dark"))
			Expect(ca.Advice.EN).To(Equal("Improve lighting"))

			invalidIssue := "```capture_assessment\n" +
				`{"state":"needs_adjustment","issue":"blurry","evidence":"out of focus","advice":{"ko":"초점","en":"Focus"}}` +
				"\n```"
			Expect(json.Unmarshal(ParseChunkResponse(invalidIssue, ParseChunkOptions{CaptureFeedbackEnabled: true}).CaptureAssessment, &ca)).To(Succeed())
			Expect(ca.State).To(Equal("unknown"))

			tooLongAdvice := "```capture_assessment\n" +
				`{"state":"needs_adjustment","issue":"dark","evidence":"dark room","advice":{"ko":"` + strings.Repeat("가", 241) + `","en":"Improve lighting"}}` +
				"\n```"
			Expect(json.Unmarshal(ParseChunkResponse(tooLongAdvice, ParseChunkOptions{CaptureFeedbackEnabled: true}).CaptureAssessment, &ca)).To(Succeed())
			Expect(ca.State).To(Equal("unknown"))

			tooLongEnglish := "```capture_assessment\n" +
				`{"state":"needs_adjustment","issue":"dark","evidence":"dark room","advice":{"ko":"조명 개선","en":"` + strings.Repeat("a", 401) + `"}}` +
				"\n```"
			Expect(json.Unmarshal(ParseChunkResponse(tooLongEnglish, ParseChunkOptions{CaptureFeedbackEnabled: true}).CaptureAssessment, &ca)).To(Succeed())
			Expect(ca.State).To(Equal("unknown"))
		})

		It("handles ActivityCountingEnabled decoded events, missing observations, and conflicting_exercise_state", func() {
			validRaw := "[EXERCISE: Air Squat]\n스쿼트 깊이가 좋습니다.\n```movement_observations\n" +
				`{"version":1,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":1.0,"end_secs":3.0,"complete":true,"evidence":"descends and returns"}],"unassessed":[]}` +
				"\n```"
			valid := ParseChunkResponse(validRaw, ParseChunkOptions{
				DurationSecs:            10.0,
				ActivityCountingEnabled: true,
			})
			var obs activity.Observations
			Expect(json.Unmarshal(valid.MovementObservations, &obs)).To(Succeed())
			Expect(obs.DurationSecs).To(Equal(10.0))
			Expect(obs.ActivityState).To(Equal("exercise"))
			Expect(obs.Events).To(HaveLen(1))
			Expect(obs.Events[0].Movement).To(Equal("Air Squat"))

			missing := ParseChunkResponse("[EXERCISE: Air Squat]\n좋은 반복입니다.", ParseChunkOptions{
				DurationSecs:            10.0,
				ActivityCountingEnabled: true,
			})
			Expect(json.Unmarshal(missing.MovementObservations, &obs)).To(Succeed())
			Expect(obs).To(Equal(activity.Unknown(0, 10.0, "missing_observations")))

			conflictingRaw := "[NO_EXERCISE]\n```movement_observations\n" +
				`{"version":1,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":1.0,"end_secs":3.0,"complete":true,"evidence":"squat"}],"unassessed":[]}` +
				"\n```"
			conflicting := ParseChunkResponse(conflictingRaw, ParseChunkOptions{
				DurationSecs:            10.0,
				ActivityCountingEnabled: true,
			})
			Expect(conflicting.ExerciseType).To(BeEmpty())
			Expect(json.Unmarshal(conflicting.MovementObservations, &obs)).To(Succeed())
			Expect(obs).To(Equal(activity.Unknown(0, 10.0, "conflicting_exercise_state")))
		})
	})

	Describe("combined full chunk response", func() {
		It("parses exercise tag, coaching text, observed_signals, target_person, and live feedback blocks in one call", func() {
			raw := `[EXERCISE: Power Clean]
바벨을 정강이 가까이 붙여서 2차 풀을 이어가세요.
` + "```observed_signals\n" +
				`{"movement":"Power Clean","activity_state":"exercise","rep_count":2,"avg_cadence_s":3.0,"exertion_estimate":"moderate","form_issues_seen":["early_arm_bend"],"fatigue_visually_established":true,"fatigue_evidence_types":["form_breakdown"],"fatigue_evidence":["두 번째 반복에서 상체가 더 숙여짐"]}` +
				"\n```\n" +
				"```target_person\n" +
				`{"matched_cues":["검은 반팔"],"ambiguous":false,"confidence":0.95,"boxes":[{"t":1.0,"box_2d":[120,350,950,650]}],"frame_region":"center","station":"barbell"}` +
				"\n```\n" +
				"```capture_assessment\n" +
				`{"state":"good"}` +
				"\n```\n" +
				"```movement_observations\n" +
				`{"version":1,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Power Clean","unit":"reps","start_secs":1.0,"end_secs":3.5,"complete":true,"evidence":"clean catch above parallel"}],"unassessed":[]}` +
				"\n```"

			parsed := ParseChunkResponse(raw, ParseChunkOptions{
				DurationSecs:            10.0,
				CaptureFeedbackEnabled:  true,
				ActivityCountingEnabled: true,
			})

			Expect(parsed.ExerciseType).To(Equal("Power Clean"))
			Expect(parsed.Output).To(Equal("바벨을 정강이 가까이 붙여서 2차 풀을 이어가세요."))
			Expect(parsed.TargetConfidence).To(Equal(0.95))

			var signals map[string]any
			Expect(json.Unmarshal([]byte(parsed.ObservedSignals), &signals)).To(Succeed())
			Expect(signals).To(HaveKeyWithValue("movement", "Power Clean"))
			Expect(signals).To(HaveKeyWithValue("fatigue_visually_established", true))

			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.MatchedCues).To(Equal([]string{"검은 반팔"}))
			Expect(tp.Station).To(Equal("barbell"))

			var ca activity.CaptureAssessment
			Expect(json.Unmarshal(parsed.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca.State).To(Equal("good"))

			var obs activity.Observations
			Expect(json.Unmarshal(parsed.MovementObservations, &obs)).To(Succeed())
			Expect(obs.Events).To(HaveLen(1))
			Expect(obs.Events[0].Movement).To(Equal("Power Clean"))
		})
	})

	Describe("structured JSON response", func() {
		It("parses a full unified structured JSON response with all optional blocks enabled", func() {
			raw := `{
				"has_exercise": true,
				"exercise_type": "Power Clean",
				"coaching_feedback": "바벨을 정강이 가까이 붙여서 2차 풀을 이어가세요.",
				"observed_signals": {
					"movement": "Power Clean",
					"activity_state": "exercise",
					"set_duration_s": 9,
					"rep_count": 2,
					"avg_cadence_s": 3.0,
					"exertion_estimate": "unknown",
					"form_issues_seen": ["early_arm_bend"],
					"fatigue_visually_established": false,
					"fatigue_evidence_types": [],
					"fatigue_evidence": []
				},
				"target_person": {
					"matched_cues": ["검은 반팔"],
					"ambiguous": false,
					"confidence": 0.95,
					"boxes": [{"t": 1.0, "box_2d": [120, 350, 950, 650]}],
					"frame_region": "center",
					"station": "barbell"
				},
				"capture_assessment": {
					"state": "good"
				},
				"movement_observations": {
					"version": 1,
					"target_state": "identified",
					"activity_state": "exercise",
					"events": [{
						"movement": "Power Clean",
						"unit": "reps",
						"start_secs": 1.0,
						"end_secs": 3.5,
						"complete": true,
						"evidence": "clean catch above parallel"
					}],
					"unassessed": []
				}
			}`

			parsed := ParseChunkResponse(raw, ParseChunkOptions{
				DurationSecs:            10.0,
				CaptureFeedbackEnabled:  true,
				ActivityCountingEnabled: true,
			})

			Expect(parsed.ExerciseType).To(Equal("Power Clean"))
			Expect(parsed.Output).To(Equal("바벨을 정강이 가까이 붙여서 2차 풀을 이어가세요."))
			Expect(parsed.TargetConfidence).To(Equal(0.95))

			var signals map[string]any
			Expect(json.Unmarshal([]byte(parsed.ObservedSignals), &signals)).To(Succeed())
			Expect(signals).To(HaveKeyWithValue("movement", "Power Clean"))
			Expect(signals).To(HaveKeyWithValue("rep_count", float64(2)))

			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.MatchedCues).To(Equal([]string{"검은 반팔"}))
			Expect(tp.Boxes).To(HaveLen(1))
			Expect(tp.FrameRegion).To(Equal("center"))
			Expect(tp.Station).To(Equal("barbell"))

			var ca activity.CaptureAssessment
			Expect(json.Unmarshal(parsed.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca).To(Equal(activity.CaptureAssessment{State: "good"}))

			var obs activity.Observations
			Expect(json.Unmarshal(parsed.MovementObservations, &obs)).To(Succeed())
			Expect(obs.DurationSecs).To(Equal(10.0))
			Expect(obs.Events).To(HaveLen(1))
			Expect(obs.Events[0].Movement).To(Equal("Power Clean"))
		})

		It("also accepts a unified structured JSON object wrapped in a json code fence", func() {
			raw := "```json\n" + `{"has_exercise":true,"exercise_type":"Back Squat","coaching_feedback":"무릎을 바깥으로 밀어주세요."}` + "\n```"

			parsed := ParseChunkResponse(raw, ParseChunkOptions{})
			Expect(parsed.ExerciseType).To(Equal("Back Squat"))
			Expect(parsed.Output).To(Equal("무릎을 바깥으로 밀어주세요."))
		})

		It("clears exercise_type, output, and observed_signals when has_exercise is false while preserving tracking and live blocks", func() {
			raw := `{
				"has_exercise": false,
				"exercise_type": "Walking",
				"coaching_feedback": "쉬고 있습니다.",
				"observed_signals": {"movement": "Walking", "rep_count": 2},
				"target_person": {
					"matched_cues": ["검은 반팔"],
					"ambiguous": false,
					"confidence": 0.9,
					"frame_region": "center",
					"station": "floor"
				},
				"capture_assessment": {
					"state": "needs_adjustment",
					"issue": "dark",
					"evidence": "silhouette indistinct",
					"advice": {"ko": "조명을 밝혀주세요", "en": "Improve lighting"}
				},
				"movement_observations": {
					"version": 1,
					"target_state": "identified",
					"activity_state": "rest",
					"events": [],
					"unassessed": []
				}
			}`

			parsed := ParseChunkResponse(raw, ParseChunkOptions{
				DurationSecs:            10.0,
				CaptureFeedbackEnabled:  true,
				ActivityCountingEnabled: true,
			})
			Expect(parsed.ExerciseType).To(BeEmpty())
			Expect(parsed.Output).To(BeEmpty())
			Expect(parsed.ObservedSignals).To(Equal("{}"))
			Expect(parsed.TargetConfidence).To(Equal(0.9))

			var ca activity.CaptureAssessment
			Expect(json.Unmarshal(parsed.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca.State).To(Equal("needs_adjustment"))
			Expect(ca.Issue).To(Equal("dark"))

			var obs activity.Observations
			Expect(json.Unmarshal(parsed.MovementObservations, &obs)).To(Succeed())
			Expect(obs.ActivityState).To(Equal("rest"))

			conflictingRaw := `{
				"has_exercise": false,
				"exercise_type": "",
				"coaching_feedback": "",
				"movement_observations": {
					"version": 1,
					"target_state": "identified",
					"activity_state": "exercise",
					"events": [{"movement":"Air Squat","unit":"reps","start_secs":1.0,"end_secs":3.0,"complete":true,"evidence":"squat"}],
					"unassessed": []
				}
			}`
			conflicting := ParseChunkResponse(conflictingRaw, ParseChunkOptions{
				DurationSecs:            10.0,
				ActivityCountingEnabled: true,
			})
			Expect(json.Unmarshal(conflicting.MovementObservations, &obs)).To(Succeed())
			Expect(obs).To(Equal(activity.Unknown(0, 10.0, "conflicting_exercise_state")))
		})

		It("applies existing sanitizers and guardrails to structured JSON sub-objects", func() {
			raw := `{
				"has_exercise": true,
				"exercise_type": "Burpee",
				"coaching_feedback": "리듬을 유지하세요.",
				"observed_signals": {
					"movement": "Burpee",
					"activity_state": "exercise",
					"fatigue_visually_established": true,
					"fatigue_evidence_types": ["heart_rate"],
					"fatigue_evidence": ["175 bpm"]
				},
				"target_person": {
					"matched_cues": ["red shorts"],
					"ambiguous": true,
					"confidence": 0.92,
					"reference_image": "gs://spoofed"
				},
				"capture_assessment": {
					"state": "needs_adjustment",
					"issue": "blur",
					"evidence": "out of focus",
					"advice": {"ko": "초점", "en": "Focus"}
				},
				"movement_observations": null
			}`

			parsed := ParseChunkResponse(raw, ParseChunkOptions{
				DurationSecs:            10.0,
				CaptureFeedbackEnabled:  true,
				ActivityCountingEnabled: true,
			})

			var signals map[string]any
			Expect(json.Unmarshal([]byte(parsed.ObservedSignals), &signals)).To(Succeed())
			Expect(signals["fatigue_visually_established"]).To(BeFalse())
			Expect(signals["fatigue_evidence_types"]).To(BeEmpty())
			Expect(signals["fatigue_evidence"]).To(BeEmpty())

			Expect(parsed.TargetConfidence).To(Equal(0.5))
			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.ReferenceImage).To(BeEmpty())

			var ca activity.CaptureAssessment
			Expect(json.Unmarshal(parsed.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca).To(Equal(activity.CaptureAssessment{State: "unknown"}))

			tooLongKO := `{
				"has_exercise": true,
				"exercise_type": "Burpee",
				"coaching_feedback": "유지하세요.",
				"capture_assessment": {
					"state": "needs_adjustment",
					"issue": "dark",
					"evidence": "dark room",
					"advice": {"ko": "` + strings.Repeat("가", 241) + `", "en": "Improve lighting"}
				}
			}`
			Expect(json.Unmarshal(ParseChunkResponse(tooLongKO, ParseChunkOptions{CaptureFeedbackEnabled: true}).CaptureAssessment, &ca)).To(Succeed())
			Expect(ca).To(Equal(activity.CaptureAssessment{State: "unknown"}))

			var obs activity.Observations
			Expect(json.Unmarshal(parsed.MovementObservations, &obs)).To(Succeed())
			Expect(obs).To(Equal(activity.Unknown(0, 10.0, "missing_observations")))
		})

		It("ignores capture_assessment and movement_observations when their feature flags are disabled and defaults missing target_person", func() {
			raw := `{
				"has_exercise": true,
				"exercise_type": "Deadlift",
				"coaching_feedback": "등을 곧게 펴세요.",
				"target_person": null,
				"capture_assessment": {"state": "good"},
				"movement_observations": {
					"version": 1,
					"target_state": "identified",
					"activity_state": "exercise",
					"events": [{"movement":"Deadlift","unit":"reps","start_secs":1.0,"end_secs":3.0,"complete":true,"evidence":"lockout"}],
					"unassessed": []
				}
			}`

			parsed := ParseChunkResponse(raw, ParseChunkOptions{
				DurationSecs:            10.0,
				CaptureFeedbackEnabled:  false,
				ActivityCountingEnabled: false,
			})
			Expect(parsed.ExerciseType).To(Equal("Deadlift"))
			Expect(parsed.Output).To(Equal("등을 곧게 펴세요."))
			Expect(parsed.TargetCues).To(Equal("{}"))
			Expect(parsed.TargetConfidence).To(Equal(0.5))
			Expect(parsed.CaptureAssessment).To(BeNil())
			Expect(parsed.MovementObservations).To(BeNil())
		})

		It("decodes nullable enum fields (frame_region and capture_assessment.issue) cleanly when null", func() {
			raw := `{
				"has_exercise": true,
				"exercise_type": "Back Squat",
				"coaching_feedback": "무릎 정렬이 좋습니다.",
				"target_person": {
					"matched_cues": [],
					"ambiguous": false,
					"confidence": 0.9,
					"frame_region": null,
					"station": ""
				},
				"capture_assessment": {
					"state": "good",
					"issue": null,
					"evidence": "",
					"advice": {"ko": "", "en": ""}
				}
			}`

			parsed := ParseChunkResponse(raw, ParseChunkOptions{
				CaptureFeedbackEnabled: true,
			})

			var tp TargetPersonOutput
			Expect(json.Unmarshal([]byte(parsed.TargetCues), &tp)).To(Succeed())
			Expect(tp.FrameRegion).To(BeEmpty())

			var ca activity.CaptureAssessment
			Expect(json.Unmarshal(parsed.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca).To(Equal(activity.CaptureAssessment{State: "good"}))

			needsAdjNullIssue := `{
				"has_exercise": true,
				"exercise_type": "Back Squat",
				"coaching_feedback": "유지하세요.",
				"capture_assessment": {
					"state": "needs_adjustment",
					"issue": null,
					"evidence": "dark",
					"advice": {"ko": "조명", "en": "Lighting"}
				}
			}`
			parsedNeedsAdj := ParseChunkResponse(needsAdjNullIssue, ParseChunkOptions{
				CaptureFeedbackEnabled: true,
			})
			Expect(json.Unmarshal(parsedNeedsAdj.CaptureAssessment, &ca)).To(Succeed())
			Expect(ca).To(Equal(activity.CaptureAssessment{State: "unknown"}))
		})

		It("defaults omitted version in movement_observations to activity.Version", func() {
			raw := `{
				"has_exercise": true,
				"exercise_type": "Deadlift",
				"coaching_feedback": "바벨을 정강이에 붙이세요.",
				"movement_observations": {
					"target_state": "identified",
					"activity_state": "exercise",
					"events": [{
						"movement": "Deadlift",
						"unit": "reps",
						"start_secs": 1.0,
						"end_secs": 3.0,
						"complete": true,
						"evidence": "full lockout"
					}],
					"unassessed": []
				}
			}`

			parsed, err := ParseChunkResponseStrict(raw, ParseChunkOptions{
				DurationSecs:            10.0,
				ActivityCountingEnabled: true,
			})
			Expect(err).NotTo(HaveOccurred())

			var obs activity.Observations
			Expect(json.Unmarshal(parsed.MovementObservations, &obs)).To(Succeed())
			Expect(obs.Version).To(Equal(activity.Version))
			Expect(obs.Events).To(HaveLen(1))
			Expect(obs.Events[0].Movement).To(Equal("Deadlift"))
		})

		It("rejects truncated or malformed structured JSON in ParseChunkResponseStrict while preserving legacy fenced fallback", func() {
			for _, bad := range []string{
				`{"has_exercise":true,"movement_observations":{"version":100000`,
				"```json\n{\"has_exercise\":true,\"exercise_type\":\"Deadlift\"",
				"```json{\"has_exercise\":true,\"exercise_type\":\"Deadlift\"",
				`{"foo":"bar"}`,
				"null",
				"[]",
				"```json\nnull\n```",
			} {
				_, err := ParseChunkResponseStrict(bad, ParseChunkOptions{ActivityCountingEnabled: true})
				Expect(err).To(MatchError(ErrMalformedStructuredChunkResponse), "input: %s", bad)
			}

			valid, err := ParseChunkResponseStrict(`{"has_exercise":false,"exercise_type":"","coaching_feedback":""}`, ParseChunkOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(valid.ExerciseType).To(BeEmpty())

			legacyTag, err := ParseChunkResponseStrict("[EXERCISE: Deadlift]\n좋은 궤적입니다.", ParseChunkOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(legacyTag.ExerciseType).To(Equal("Deadlift"))
			Expect(legacyTag.Output).To(Equal("좋은 궤적입니다."))

			legacyFence, err := ParseChunkResponseStrict("```observed_signals\n{invalid json\n```", ParseChunkOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(legacyFence.ObservedSignals).To(Equal("{}"))
		})
	})
})

var _ = Describe("SanitizeObservedSignals", func() {
	It("returns {} for invalid JSON", func() {
		Expect(SanitizeObservedSignals("{invalid json")).To(Equal("{}"))
	})

	It("clears fatigue attached to walking, rest, setup, recovery, or unknown activity", func() {
		for _, raw := range []string{
			`{"movement":"Walking","activity_state":"walking","fatigue_visually_established":true,"fatigue_evidence_types":["rep_slowdown"],"fatigue_evidence":["걸음이 느려짐"]}`,
			`{"movement":"Rest","activity_state":"rest","fatigue_visually_established":true,"fatigue_evidence_types":["cadence_loss"],"fatigue_evidence":["paused"]}`,
			`{"movement":"Squat","activity_state":"unknown","fatigue_visually_established":true,"fatigue_evidence_types":["form_breakdown"],"fatigue_evidence":["knee cave"]}`,
		} {
			var got map[string]any
			Expect(json.Unmarshal([]byte(SanitizeObservedSignals(raw)), &got)).To(Succeed())
			Expect(got["fatigue_visually_established"]).To(BeFalse())
			Expect(got["fatigue_evidence_types"]).To(BeEmpty())
			Expect(got["fatigue_evidence"]).To(BeEmpty())
		}
	})

	It("rejects BPM-only fatigue evidence", func() {
		raw := `{"movement":"Burpee","activity_state":"exercise","fatigue_visually_established":true,"fatigue_evidence_types":["heart_rate"],"fatigue_evidence":["170 bpm"]}`

		var got map[string]any
		Expect(json.Unmarshal([]byte(SanitizeObservedSignals(raw)), &got)).To(Succeed())
		Expect(got["fatigue_visually_established"]).To(BeFalse())
		Expect(got["fatigue_evidence_types"]).To(BeEmpty())
		Expect(got["fatigue_evidence"]).To(BeEmpty())
	})

	It("rejects heart-rate text even when paired with an allowed visual evidence type", func() {
		for _, text := range []string{"heart rate reached 170 bpm", "heartrate spike", "심박수 상승"} {
			raw := `{"movement":"Burpee","activity_state":"exercise","fatigue_visually_established":true,"fatigue_evidence_types":["rep_slowdown"],"fatigue_evidence":["` + text + `"]}`

			var got map[string]any
			Expect(json.Unmarshal([]byte(SanitizeObservedSignals(raw)), &got)).To(Succeed())
			Expect(got["fatigue_visually_established"]).To(BeFalse())
			Expect(got["fatigue_evidence_types"]).To(BeEmpty())
			Expect(got["fatigue_evidence"]).To(BeEmpty())
		}
	})

	It("retains and deduplicates only allowed visual fatigue evidence types", func() {
		raw := `{"movement":"Snatch","activity_state":"exercise","fatigue_visually_established":true,"fatigue_evidence_types":["form_breakdown","heart_rate","FORM_BREAKDOWN","rep_slowdown","cadence_loss","range_of_motion_loss"],"fatigue_evidence":["반복마다 허리가 더 굽음"]}`

		var got map[string]any
		Expect(json.Unmarshal([]byte(SanitizeObservedSignals(raw)), &got)).To(Succeed())
		Expect(got["fatigue_visually_established"]).To(BeTrue())
		Expect(got["fatigue_evidence_types"]).To(Equal([]any{"form_breakdown", "rep_slowdown", "cadence_loss", "range_of_motion_loss"}))
		Expect(got["fatigue_evidence"]).To(Equal([]any{"반복마다 허리가 더 굽음"}))
	})

	It("clears fatigue arrays when fatigue_visually_established is explicitly false", func() {
		raw := `{"movement":"Snatch","activity_state":"exercise","fatigue_visually_established":false,"fatigue_evidence_types":["rep_slowdown"],"fatigue_evidence":["slower third rep"]}`

		var got map[string]any
		Expect(json.Unmarshal([]byte(SanitizeObservedSignals(raw)), &got)).To(Succeed())
		Expect(got["fatigue_visually_established"]).To(BeFalse())
		Expect(got["fatigue_evidence_types"]).To(BeEmpty())
		Expect(got["fatigue_evidence"]).To(BeEmpty())
	})
})
