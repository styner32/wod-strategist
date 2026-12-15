package worker

import (
	"context"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

var _ = Describe("clipWODEvidence", func() {
	w := pass2Window{Seg: Segment{Start: "2:35", End: "5:00"}, CoreStart: 160, CoreEnd: 300, Split: true, SplitLeft: true}

	It("keeps owned bounds without importing the neighbor's count into WOD synthesis", func() {
		items := []wodSegmentEvidence{
			{Movement: "Clean & Jerk", TargetConfirmed: true, StartSecs: 155, EndSecs: 300,
				Form: []string{"13 catches"}, Pace: []string{"총 13회"}},
		}
		clipped := clipWODEvidence(items, w)
		Expect(clipped).To(Equal([]wodSegmentEvidence{
			{Movement: "Clean & Jerk", TargetConfirmed: true, StartSecs: 160, EndSecs: 300},
		}))
		Expect(items[0].Pace).To(Equal([]string{"총 13회"}))

		reps := make([]activity.Observation, 12)
		for i := range reps {
			start := 170 + float64(i)*10
			reps[i] = activity.Observation{Movement: "Clean & Jerk", Unit: "reps", Start: start, End: start + 2, Complete: true, Evidence: "lockout"}
		}
		progress := workoutprogress.Build([]workoutprogress.Interval{{
			Start: 160, End: 300, Activity: "exercise", Movement: "Clean & Jerk", RepEvents: reps,
			FormObservations: []workoutprogress.Observation{{Start: 170, End: 172, Evidence: "level bar"}},
		}}, nil, "video")
		transport := testhelpers.NewMockTransport()
		mockGeminiTextSuccess(transport, `{"summary":"ok"}`)
		worker := &Worker{GeminiClient: newTestGeminiClient(transport)}
		start := wodeval.Start{Status: "confirmed", Seconds: &w.CoreStart}
		worker.synthesizeWODWithProgress(context.Background(), VideoAnalysisPayload{}, start, clipped, true, progress, "")
		Expect(transport.Verify()).To(Succeed())
		body := string(transport.Requests()[0].Body)
		Expect(body).NotTo(ContainSubstring("총 13회"))
		Expect(body).NotTo(ContainSubstring("13 catches"))
		Expect(body).To(ContainSubstring("level bar"))
		Expect(body).To(ContainSubstring(`\"count\":12`))
		Expect(body).To(ContainSubstring(`\"observed_totals_complete\":true`))
	})

	It("keeps form and pace for evidence wholly inside the core", func() {
		items := []wodSegmentEvidence{{StartSecs: 160, EndSecs: 220, Form: []string{"stable"}, Pace: []string{"steady"}}}
		Expect(clipWODEvidence(items, w)).To(Equal(items))
	})

	It("does not mark a window complete on overlap-only evidence", func() {
		results := pass2Results{wodComplete: true}
		text := wodEvidenceFence + "\n" + `{"target_confirmed":true,"movement":"Clean & Jerk","start_secs":156.8,"end_secs":158.6}` + "\n```"
		results.addWindow(1, w, text, true)
		Expect(results.wodEvidence).To(BeEmpty())
		Expect(results.wodComplete).To(BeFalse())
	})
})

var _ = Describe("analysisSummaryInput", func() {
	It("keeps owned events and highlight evidence without replaying raw segment or old score counts", func() {
		progress := workoutprogress.Build([]workoutprogress.Interval{{
			Start: 125, End: 131, Activity: "exercise", Movement: "Clean & Jerk",
			RepEvents: []activity.Observation{
				{Movement: "Clean & Jerk", Unit: "reps", Start: 126.4, End: 130.6, Complete: true, Evidence: "overhead lockout"},
			},
		}}, nil, "video")
		raw, err := json.Marshal(progress)
		Expect(err).NotTo(HaveOccurred())
		a := db.AnalysisResult{
			WorkoutProgress: raw, Output: "총 13회\n" + wodEvidenceFence + "\n{}\n```",
			SessionScore: `{"evaluation_version":1,"overall":77,"summary":"13회와 12회 불일치"}`,
		}
		agentic := AgenticHighlights{RunID: "current", Items: []AgenticHighlight{
			{Status: "completed", Result: &AgenticObservation{DirectObservation: "bar tilted"}},
		}}
		input := analysisSummaryInput(a, WorkoutTypeWOD, AnalysisSummary{Stage: "agentic", AgenticRunID: "current"}, agentic)
		Expect(input["observed_totals"]).To(Equal([]activity.Total{{Movement: "Clean & Jerk", Unit: "reps", Count: 1}}))
		Expect(input["observed_totals_complete"]).To(BeFalse())
		data, err := json.Marshal(input)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).NotTo(ContainSubstring("13회"))
		Expect(string(data)).To(ContainSubstring("overhead lockout"))
		Expect(string(data)).To(ContainSubstring("bar tilted"))
		Expect(string(data)).To(ContainSubstring(`"overall":77`))
	})

	DescribeTable("keeps original analysis when structured evidence cannot replace it",
		func(score string, intervals []workoutprogress.Interval) {
			raw, err := json.Marshal(workoutprogress.Build(intervals, nil, "video"))
			Expect(err).NotTo(HaveOccurred())
			a := db.AnalysisResult{Output: "legacy evidence", SessionScore: score, WorkoutProgress: raw}
			input := analysisSummaryInput(a, WorkoutTypeWOD, AnalysisSummary{}, AgenticHighlights{})
			Expect(input["original_analysis"]).To(Equal(a.Output))
			Expect(input).NotTo(HaveKey("observed_totals"))
		},
		Entry("only rest", `{"evaluation_version":1}`, []workoutprogress.Interval{{Start: 0, End: 10, Activity: "rest"}}),
		Entry("legacy score", `{}`, []workoutprogress.Interval{{
			Start: 0, End: 10, Activity: "exercise", Movement: "Power Clean",
			RepEvents: []activity.Observation{
				{Movement: "Power Clean", Unit: "reps", Start: 1, End: 3, Complete: true, Evidence: "catch"},
			},
		}}),
	)
})

var _ = Describe("Pass 2 continuous windows", func() {
	It("observes a continuous bout up to 150 seconds in one call", func() {
		windows := splitPass2WindowsWithNaturalBoundaries([]Segment{{Start: "18:20.37", End: "19:30.37", Type: "Row"}}, nil, nil, 0, nil)
		Expect(windows).To(HaveLen(1))
		Expect(windows[0].Split).To(BeFalse())
		Expect(windows[0].Seg.Start).To(Equal("18:20.37"))
	})

	It("splits a long bout with 5-second overlap and contiguous cores", func() {
		windows := splitPass2WindowsWithNaturalBoundaries([]Segment{{Start: "0:00", End: "6:40", Type: "Thruster"}}, nil, nil, 0, nil)
		Expect(windows).To(HaveLen(3))
		for i, w := range windows {
			Expect(w.Split).To(BeTrue())
			Expect(w.CoreEnd - w.CoreStart).To(BeNumerically("<=", maxPass2WindowSecs))
			if i > 0 {
				Expect(w.CoreStart).To(BeNumerically("~", windows[i-1].CoreEnd, 1e-9))
				Expect(convertToSeconds(w.Seg.Start).Seconds()).To(BeNumerically("~", w.CoreStart-pass2OverlapSecs, 0.01))
			}
		}
		Expect(windows[0].Seg.Start).To(Equal("0:00"))
		Expect(windows[2].Seg.End).To(Equal("6:40"))
	})

	It("counts a repetition crossing an internal split exactly once and stitches the windows back", func() {
		windows := splitPass2WindowsWithNaturalBoundaries([]Segment{{Start: "0:00", End: "5:00", Type: "Thruster"}}, nil, nil, 0, nil)
		Expect(windows).To(HaveLen(2))
		split := windows[0].CoreEnd
		rep := func(start, end float64) activity.Observation {
			return activity.Observation{Movement: "Thruster", Unit: "reps", Start: start, End: end, Complete: true, Evidence: "front squat to overhead lockout"}
		}
		crossing := rep(split-1, split+1)
		first := workoutprogress.Interval{ID: "w0", Start: 0, End: split + 5, Activity: "exercise", Movement: "Thruster", RepEvents: []activity.Observation{rep(10, 13), crossing}}
		second := workoutprogress.Interval{ID: "w1", Start: split - 5, End: 300, Activity: "exercise", Movement: "Thruster", RepEvents: []activity.Observation{crossing, rep(200, 203)}}
		a, _ := ownWindowObservations([]workoutprogress.Interval{first}, nil, windows[0])
		b, _ := ownWindowObservations([]workoutprogress.Interval{second}, nil, windows[1])
		Expect(a[0].RepEvents).To(HaveLen(1), "the crossing rep completes in the second core")
		Expect(b[0].RepEvents).To(HaveLen(2))
		Expect(a[0].End).To(Equal(b[0].Start))

		merged, gaps := workoutprogress.NormalizeContinuity(append(a, b...), nil, nil)
		progress := workoutprogress.Build(merged, gaps, "video")
		Expect(progress.Intervals).To(HaveLen(1))
		Expect(progress.Intervals[0].RepEvents).To(HaveLen(3))
	})

	It("passes only movement candidates, never chunk coaching text, to the observer prompt", func() {
		seg := Segment{Type: "Row", Description: candidateMovementsPrefix + "Row, Burpee | keep your back straight"}
		Expect(segmentCandidateMovements(seg)).To(Equal([]string{"Row", "Burpee"}))
		Expect(segmentCandidateMovements(Segment{Description: "keep your back straight"})).To(BeEmpty())
		prompt := (&Worker{}).buildSegmentAnalysisPrompt(VideoAnalysisPayload{}, seg, "")
		Expect(prompt).To(ContainSubstring("청크 후보 종목(확정 아님): Row, Burpee"))
		Expect(prompt).To(ContainSubstring("직전 운동이나 누적 수행을 원인이나 변명으로 쓰지 마세요"))
		Expect(prompt).NotTo(ContainSubstring("keep your back straight"))
	})

	It("decodes several wod_evidence entries for one continuous bout", func() {
		seg := Segment{Start: "0:00", End: "1:00"}
		text := "```wod_evidence\n" + `[{"target_confirmed":true,"movement":"Row","start_secs":0,"end_secs":30},{"target_confirmed":true,"movement":"Burpee","start_secs":30,"end_secs":60}]` + "\n```"
		items, ok := decodeWODEvidenceList(text, seg)
		Expect(ok).To(BeTrue())
		Expect(items).To(HaveLen(2))
		_, ok = decodeWODEvidenceList("```wod_evidence\n"+`{"target_confirmed":false,"movement":"Row","start_secs":0,"end_secs":30}`+"\n```", seg)
		Expect(ok).To(BeFalse())
	})

	It("extends outer bout clips up to 5s into continuous skipped_non_exercise rest, owns boundary-completing reps, and clips spillover rest", func() {
		segments := []Segment{{Start: "7:53.40", End: "7:55.41", Type: "Power Snatch"}}
		gaps := []workoutprogress.Gap{{Start: 475.41, End: 495.25, Clock: "media", Reason: skippedNonExerciseReason}}
		windows := splitPass2WindowsWithNaturalBoundaries(segments, gaps, nil, 0, nil)
		Expect(windows).To(HaveLen(1))
		Expect(windows[0].Split).To(BeFalse())
		Expect(windows[0].CoreStart).To(BeNumerically("~", 473.40, 1e-6))
		Expect(windows[0].CoreEnd).To(BeNumerically("~", 475.41, 1e-6))
		Expect(windows[0].TrailRestSecs).To(BeNumerically("~", 5.0, 1e-6))
		Expect(windows[0].Seg.End).To(Equal("8:00.41"))
		Expect(windows[0].core().End).To(Equal("7:55.41"))

		boundaryRep := activity.Observation{
			Movement: "Power Snatch",
			Unit:     "reps",
			Start:    474.90,
			End:      477.60,
			Complete: true,
			Evidence: "pulls barbell from floor into overhead lockout behind box",
		}
		observedIntervals := []workoutprogress.Interval{
			{
				ID:        "seg-4-ex",
				Start:     473.40,
				End:       477.60,
				Activity:  "exercise",
				Movement:  "Power Snatch",
				RepEvents: []activity.Observation{boundaryRep},
			},
			{
				ID:       "seg-4-rest",
				Start:    477.60,
				End:      480.41,
				Activity: "rest",
			},
		}
		observedGaps := []workoutprogress.Gap{
			{Start: 478.00, End: 480.41, Clock: "media", Reason: "not_visible"},
		}
		ownedIntervals, ownedGaps := ownWindowObservations(observedIntervals, observedGaps, windows[0])
		Expect(ownedIntervals).To(HaveLen(1))
		Expect(ownedIntervals[0].Activity).To(Equal("exercise"))
		Expect(ownedIntervals[0].Start).To(BeNumerically("~", 473.40, 1e-6))
		Expect(ownedIntervals[0].End).To(BeNumerically("~", 477.60, 1e-6))
		Expect(ownedIntervals[0].RepEvents).To(HaveLen(1))
		Expect(ownedIntervals[0].RepEvents[0]).To(Equal(boundaryRep))
		Expect(ownedGaps).To(BeEmpty(), "spillover rest/unassessed outside [CoreStart, CoreEnd] must not leak")
	})

	It("bisects a short skipped_non_exercise gap between bouts and blocks spillover across recording pauses or wodStart", func() {
		segments := []Segment{
			{Start: "0:10", End: "0:45", Type: "Snatch"},
			{Start: "0:51", End: "1:20", Type: "Pull-up"},
		}
		gaps := []workoutprogress.Gap{
			{Start: 0, End: 10, Clock: "media", Reason: skippedNonExerciseReason},
			{Start: 45, End: 51, Clock: "media", Reason: skippedNonExerciseReason},
		}

		// Midpoint bisection (48.0s) for a 6s shared skipped gap + wodStart clamp at 8.0s.
		windows := splitPass2WindowsWithNaturalBoundaries(segments, gaps, nil, 8.0, nil)
		Expect(windows).To(HaveLen(2))
		Expect(windows[0].Seg.Start).To(Equal("0:08"))
		Expect(windows[0].LeadRestSecs).To(BeNumerically("~", 2.0, 1e-6))
		Expect(windows[0].Seg.End).To(Equal("0:48"))
		Expect(windows[0].TrailRestSecs).To(BeNumerically("~", 3.0, 1e-6))
		Expect(windows[1].Seg.Start).To(Equal("0:48"))
		Expect(windows[1].LeadRestSecs).To(BeNumerically("~", 3.0, 1e-6))

		// Recording pause at 45.0s blocks trailing spillover on the first bout.
		paused := splitPass2WindowsWithNaturalBoundaries(segments, gaps, []float64{45.0}, 0, nil)
		Expect(paused[0].Seg.End).To(Equal("0:45"))
		Expect(paused[0].TrailRestSecs).To(Equal(0.0))
	})
})
