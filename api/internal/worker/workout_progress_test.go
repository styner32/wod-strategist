package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
)

var _ = Describe("Independent workout progress helpers", func() {
	seg := Segment{Start: "00:10", End: "00:30", Type: "Power Clean"}
	wrap := func(raw string) string { return "```workout_observations\n" + raw + "\n```" }
	observation := func(start, end float64, evidence string) workoutprogress.Observation {
		return workoutprogress.Observation{Start: start, End: end, Evidence: evidence}
	}
	interval := func() workoutprogress.Interval {
		return workoutprogress.Interval{ID: "set-a", Start: 10, End: 30, Activity: "exercise", Movement: "Power Clean", ObservationRefs: []string{"segment-0"}, RepEvents: []activity.Observation{{Start: 11, End: 13, Movement: "Power Clean", Unit: "reps", Complete: true, Evidence: "visible lift and catch"}}, FormObservations: []workoutprogress.Observation{observation(11, 13, "stable catch"), observation(25, 27, "stable catch")}, ROMObservations: []workoutprogress.Observation{}, PaceObservations: []workoutprogress.Observation{observation(11, 13, "two-second cycle")}}
	}
	DescribeTable("preserves the specific burpee label on both the interval and repetition", func(intervalMovement, eventMovement, want string) {
		raw := fmt.Sprintf(`{"intervals":[{"start_secs":10,"end_secs":30,"activity":"exercise","movement":%q,"target_confirmed":true,"rep_events":[{"start_secs":11,"end_secs":14,"movement":%q,"unit":"reps","complete":true,"evidence":"burpee and jump across the bar"}]}],"unassessed":[]}`, intervalMovement, eventMovement)
		items, gaps := parseWorkoutObservations(wrap(raw), seg, 0)
		Expect(gaps).To(BeEmpty())
		Expect(items).To(HaveLen(1))
		Expect(items[0].Movement).To(Equal(want))
		Expect(items[0].RepEvents).To(ConsistOf(HaveField("Movement", want)))
	},
		Entry("bar-facing interval", "Bar-Facing Burpee", "Burpee", "Bar-Facing Burpee"),
		Entry("over-bar interval", "Burpee Over Bar", "Burpee", "Burpee Over Bar"),
		Entry("bar-facing repetition", "Burpee", "Bar-Facing Burpee", "Bar-Facing Burpee"),
		Entry("over-bar repetition", "Burpee", "Burpee Over Bar", "Burpee Over Bar"),
	)

	It("retains early and late direct evidence and complete event references", func() {
		raw := `{"intervals":[{"start_secs":10,"end_secs":30,"activity":"exercise","movement":"Power Clean","target_confirmed":true,"rep_events":[{"movement":"Power Clean","unit":"reps","start_secs":11,"end_secs":13,"complete":true,"evidence":"full visible lift/catch"}],"form_observations":[{"start_secs":11,"end_secs":13,"evidence":"stable catch"},{"start_secs":25,"end_secs":27,"evidence":"late catch drops"}],"rom_observations":[],"pace_observations":[]}],"unassessed":[]}`
		items, gaps := parseWorkoutObservations(wrap(raw), seg, 2)
		Expect(items).To(HaveLen(1))
		Expect(items[0].RepEvents).To(HaveLen(1))
		Expect(items[0].FormObservations).To(HaveLen(2))
		Expect(items[0].ObservationRefs).To(ContainElement("segment-2:interval-0:event-0"))
		Expect(gaps).To(BeEmpty())
	})
	It("does not trust missing target identity, old counts or prose", func() {
		raw := `{"intervals":[{"start_secs":10,"end_secs":30,"activity":"exercise","movement":"Power Clean","rep_events":[{"movement":"Power Clean","unit":"reps","start_secs":11,"end_secs":13,"complete":true,"evidence":"lift"}]}],"unassessed":[]}`
		items, gaps := parseWorkoutObservations("previous estimated 20 reps\n"+wrap(raw), seg, 0)
		Expect(items[0].Activity).To(Equal("unknown"))
		Expect(items[0].RepEvents).To(BeEmpty())
		Expect(gaps).NotTo(BeEmpty())
		items, gaps = parseWorkoutObservations(`{"observed_signals":{"rep_count":20}}`, seg, 0)
		Expect(items).To(BeEmpty())
		Expect(gaps[0].Reason).To(Equal("observations_not_available"))
	})
	It("rejects evidence outside the exact current media window and incomplete cycles", func() {
		raw := `{"intervals":[{"start_secs":10,"end_secs":30,"activity":"exercise","movement":"Power Clean","target_confirmed":true,"rep_events":[{"movement":"Power Clean","unit":"reps","start_secs":9,"end_secs":13,"complete":true,"evidence":"outside window"}],"form_observations":[{"start_secs":9,"end_secs":13,"evidence":"outside window"}]}],"unassessed":[]}`
		items, gaps := parseWorkoutObservations(wrap(raw), seg, 0)
		Expect(items[0].RepEvents).To(BeEmpty())
		Expect(items[0].FormObservations).To(BeEmpty())
		Expect(gaps).NotTo(BeEmpty())
		raw = strings.ReplaceAll(strings.ReplaceAll(raw, `"start_secs":9`, `"start_secs":11`), `"complete":true`, `"complete":false`)
		items, gaps = parseWorkoutObservations(wrap(raw), seg, 0)
		Expect(items[0].RepEvents).To(BeEmpty())
		Expect(gaps).To(ContainElement(HaveField("Reason", "incomplete_cycle")))
	})
	It("localizes a malformed entry so sibling repetitions survive", func() {
		raw := `{"intervals":[{"start_secs":10,"end_secs":20,"activity":"exercise","movement":"Power Clean","target_confirmed":true,"rep_events":[{"movement":"Power Clean","unit":"reps","start_secs":11,"end_secs":13,"complete":true,"evidence":"full visible lift/catch"}]},{"start_secs":20,"end_secs":30.2,"activity":"exercise","movement":"Power Clean","target_confirmed":true,"rep_events":[]}],"unassessed":[{"start_secs":25,"end_secs":26,"reason":"not_visible"}]}`
		items, gaps := parseWorkoutObservations(wrap(raw), seg, 0)
		Expect(items).To(HaveLen(1))
		Expect(items[0].RepEvents).To(HaveLen(1))
		Expect(gaps).To(ConsistOf(
			workoutprogress.Gap{Start: 20, End: 30, Clock: "media", Reason: "invalid_observation_bounds"},
			workoutprogress.Gap{Start: 25, End: 26, Clock: "media", Reason: "invalid_unassessed_bounds"},
		))
		raw = `{"intervals":[{"start_secs":10,"end_secs":30,"activity":"exercise","movement":"Power Clean","target_confirmed":true,"rep_events":[]}],"unassessed":[{"clock":"media","start_secs":"bad","reason":"x"}]}`
		_, gaps = parseWorkoutObservations(wrap(raw), seg, 0)
		Expect(gaps).To(ContainElement(workoutprogress.Gap{Start: 10, End: 30, Clock: "media", Reason: "invalid_observation_response"}))
	})
	It("normalizes segment-relative timestamps and resolves composite movement labels without dropping reps", func() {
		seg250 := Segment{Start: "4:10", End: "4:20", Type: "Power Clean"}
		raw := `{"intervals":[{"start_secs":0,"end_secs":10,"activity":"exercise","movement":"Power Clean","target_confirmed":true,"rep_events":[{"movement":"Clean & Jerk","unit":"reps","start_secs":5.5,"end_secs":8,"complete":true,"evidence":"clean catch and jerk overhead"}],"form_observations":[{"start_secs":5.5,"end_secs":8,"evidence":"elbows up"}],"rom_observations":[],"pace_observations":[]}],"unassessed":[]}`
		items, gaps := parseWorkoutObservations(wrap(raw), seg250, 1)
		Expect(gaps).To(BeEmpty())
		Expect(items).To(HaveLen(1))
		Expect(items[0].Start).To(Equal(250.0))
		Expect(items[0].End).To(Equal(260.0))
		Expect(items[0].Movement).To(Equal("Clean & Jerk"))
		Expect(items[0].RepEvents).To(HaveLen(1))
		Expect(items[0].RepEvents[0].Start).To(Equal(255.5))
		Expect(items[0].RepEvents[0].End).To(Equal(258.0))
		Expect(items[0].RepEvents[0].Movement).To(Equal("Clean & Jerk"))
		Expect(items[0].FormObservations).To(HaveLen(1))
		Expect(items[0].FormObservations[0].Start).To(Equal(255.5))
	})
	It("recovers verified chunk movement_observations when Pass 2 omits or drops a chunk window", func() {
		ptr := func(n float64) *float64 { return &n }
		chunkObs := db.NullableJSONDocument(`{"events":[{"unit":"reps","complete":true,"end_secs":8,"evidence":"바닥의 바벨을 끌어올려 어깨에 얹고 일어섬","movement":"Power Clean","start_secs":5.5}],"version":1,"unassessed":[],"target_state":"identified","duration_secs":10,"activity_state":"exercise"}`)
		chunks := []db.ChunkAnalysisResult{
			{
				ID:                   34221,
				SessionID:            "WOD-20261021-TEST",
				ProfileID:            1,
				Status:               "COMPLETED",
				FilePath:             "gs://bucket/chunk25.mp4",
				ExerciseType:         "Power Clean",
				StartSecs:            ptr(250.43),
				EndSecs:              ptr(260.43),
				MediaStartSecs:       ptr(250.0),
				MediaEndSecs:         ptr(260.0),
				MovementObservations: chunkObs,
			},
		}
		existing := []workoutprogress.Interval{
			{ID: "seg-0", Start: 170, End: 250, Activity: "exercise", Movement: "Shuttle Run", ObservationRefs: []string{"seg-0"}, RepEvents: []activity.Observation{{Start: 175, End: 185, Movement: "Shuttle Run", Unit: "reps", Complete: true, Evidence: "shuttle"}}},
			{ID: "seg-2", Start: 260, End: 270, Activity: "exercise", Movement: "Clean and Jerk", ObservationRefs: []string{"seg-2"}, RepEvents: []activity.Observation{{Start: 262, End: 266, Movement: "Clean and Jerk", Unit: "reps", Complete: true, Evidence: "clean and jerk"}}},
		}
		gaps := []workoutprogress.Gap{{Start: 250, End: 260, Clock: "media", Reason: "unconfirmed_target_or_activity"}}
		recoveredIntervals, recoveredGaps := mergeChunkFallbackObservations(existing, gaps, chunks, WorkoutTypeWOD)
		Expect(recoveredGaps).To(BeEmpty())
		Expect(recoveredIntervals).To(HaveLen(3))
		Expect(recoveredIntervals[1].ID).To(Equal("chunk-34221"))
		Expect(recoveredIntervals[1].Start).To(Equal(250.0))
		Expect(recoveredIntervals[1].End).To(Equal(260.0))
		Expect(recoveredIntervals[1].Movement).To(Equal("Power Clean"))
		Expect(recoveredIntervals[1].RepEvents).To(HaveLen(1))
		Expect(recoveredIntervals[1].RepEvents[0].Start).To(Equal(255.5))
		Expect(recoveredIntervals[1].RepEvents[0].End).To(Equal(258.0))
	})
	It("protects concrete Pass 2 movement labels from conflicting Pass 1 chunk fallbacks while allowing composite upgrades", func() {
		ptr := func(n float64) *float64 { return &n }
		conflictingChunk := db.ChunkAnalysisResult{
			ID:                   36383,
			SessionID:            "WOD-20261029-TEST",
			ProfileID:            1,
			Status:               "COMPLETED",
			FilePath:             "gs://bucket/chunk83.mp4",
			ExerciseType:         "Power Snatch",
			StartSecs:            ptr(1070.0),
			EndSecs:              ptr(1080.0),
			MediaStartSecs:       ptr(1070.0),
			MediaEndSecs:         ptr(1080.0),
			MovementObservations: db.NullableJSONDocument(`{"version":1,"duration_secs":10,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Power Snatch","unit":"reps","start_secs":6.0,"end_secs":8.5,"complete":true,"evidence":"pulls overhead"}],"unassessed":[]}`),
		}
		pass2Clean := []workoutprogress.Interval{
			{
				ID:              "seg-clean",
				Start:           1069.71,
				End:             1080.0,
				Activity:        "exercise",
				Movement:        "Power Clean",
				ObservationRefs: []string{"seg-clean"},
				RepEvents: []activity.Observation{
					{Movement: "Power Clean", Unit: "reps", Start: 1071.6, End: 1073.8, Complete: true, Evidence: "front rack catch"},
				},
			},
		}
		keptIntervals, _ := mergeChunkFallbackObservations(pass2Clean, nil, []db.ChunkAnalysisResult{conflictingChunk}, WorkoutTypeWOD)
		Expect(keptIntervals).To(HaveLen(1))
		Expect(keptIntervals[0].Movement).To(Equal("Power Clean"))
		Expect(keptIntervals[0].RepEvents).To(HaveLen(1), "conflicting Pass 1 movement must not inject extra reps or overwrite Pass 2 label")

		compositeChunk := conflictingChunk
		compositeChunk.MovementObservations = db.NullableJSONDocument(`{"version":1,"duration_secs":10,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Clean & Jerk","unit":"reps","start_secs":6.0,"end_secs":8.8,"complete":true,"evidence":"clean catch then overhead jerk"}],"unassessed":[]}`)
		upgradedIntervals, _ := mergeChunkFallbackObservations(pass2Clean, nil, []db.ChunkAnalysisResult{compositeChunk}, WorkoutTypeWOD)
		Expect(upgradedIntervals).To(HaveLen(1))
		Expect(upgradedIntervals[0].Movement).To(Equal("Clean & Jerk"))
		Expect(upgradedIntervals[0].RepEvents).To(HaveLen(2))
	})
	It("rounds fractional segment timestamps without IEEE-754 invalid_unassessed_bounds truncation", func() {
		fractionalSeg := Segment{Start: "7:53.40", End: "7:55.41", Type: "Power Snatch"}
		raw := `{"intervals":[],"unassessed":[{"clock":"media","start_secs":473.4,"end_secs":475.41,"reason":"incomplete_cycle","movement":"Power Snatch"}]}`
		items, gaps := parseWorkoutObservations(wrap(raw), fractionalSeg, 4)
		Expect(items).To(BeEmpty())
		Expect(gaps).To(ConsistOf(
			workoutprogress.Gap{Start: 473.4, End: 475.41, Clock: "media", Reason: "incomplete_cycle", Movement: "Power Snatch"},
		))
	})
	It("subtracts spillover exercise intervals from skipped_non_exercise gaps so boundary reps survive and coverage stays complete", func() {
		video := filepath.Join(GinkgoT().TempDir(), "spillover.mp4")
		Expect(os.WriteFile(video, []byte("media"), 0o600)).To(Succeed())
		w := &Worker{}
		first := workoutprogress.Interval{
			ID:              "seg-4",
			Start:           470.0,
			End:             477.60,
			Activity:        "exercise",
			Movement:        "Power Snatch",
			ObservationRefs: []string{"seg-4"},
			RepEvents: []activity.Observation{
				{Movement: "Power Snatch", Unit: "reps", Start: 474.90, End: 477.60, Complete: true, Evidence: "completes snatch across chunk boundary"},
			},
		}
		second := workoutprogress.Interval{
			ID:              "seg-5",
			Start:           495.25,
			End:             505.0,
			Activity:        "exercise",
			Movement:        "Box Jump Over",
			ObservationRefs: []string{"seg-5"},
			RepEvents: []activity.Observation{
				{Movement: "Box Jump Over", Unit: "reps", Start: 496.0, End: 498.5, Complete: true, Evidence: "two-foot jump over box"},
			},
		}
		gaps := []workoutprogress.Gap{
			{Start: 475.41, End: 495.25, Clock: "media", Reason: skippedNonExerciseReason},
		}
		progress := w.buildWorkoutProgress(
			context.Background(),
			VideoAnalysisPayload{SessionID: "s-spill", ProfileID: 1, WorkoutType: WorkoutTypeWOD},
			video,
			[]workoutprogress.Interval{first, second},
			gaps,
			505.0,
			"",
		)
		Expect(progress.Intervals).To(HaveLen(2))
		Expect(progress.Intervals[0].End).To(Equal(477.60))
		Expect(progress.Intervals[0].RepEvents).To(HaveLen(1))
		Expect(progress.Unassessed).To(ContainElement(workoutprogress.Gap{
			Start:  477.60,
			End:    495.25,
			Clock:  "media",
			Reason: skippedNonExerciseReason,
		}))
		from, to := progressAssessedSpan(progress)
		Expect(progressCoverageComplete(progress, from, to)).To(BeTrue())
	})
	It("assesses coverage only inside the attempted span", func() {
		in := interval()
		edges := workoutprogress.Build([]workoutprogress.Interval{in}, []workoutprogress.Gap{{Start: 0, End: 10, Clock: "media", Reason: "not_analyzed"}, {Start: 30, End: 40, Clock: "media", Reason: "not_analyzed"}, {Start: 50, End: 60, Clock: "capture", Reason: "recording_gap"}, {Start: 12, End: 14, Clock: "media", Reason: "incomplete_cycle"}}, "source")
		from, to := progressAssessedSpan(edges)
		Expect([]float64{from, to}).To(Equal([]float64{10, 30}))
		Expect(progressCoverageComplete(edges, from, to)).To(BeTrue())
		score := validateWorkoutProgressScore(`{"form":80,"intensity":0,"consistency":90,"movements":{},"summary":"ok"}`, VideoAnalysisPayload{WorkoutType: WorkoutTypeWarmup}, edges)
		Expect(score).To(MatchJSON(`{"overall":83,"form":80,"intensity":0,"consistency":90,"movements":{},"summary":"ok","observation_coverage":1,"observed_seconds":20,"unobserved_seconds":0}`))

		later := in
		later.ID, later.Start, later.End = "set-b", 40, 60
		later.RepEvents = []activity.Observation{}
		later.FormObservations = []workoutprogress.Observation{observation(41, 43, "stable catch")}
		interior := workoutprogress.Build([]workoutprogress.Interval{in, later}, []workoutprogress.Gap{{Start: 30, End: 40, Clock: "media", Reason: "not_analyzed"}}, "source")
		from, to = progressAssessedSpan(interior)
		Expect(progressCoverageComplete(interior, from, to)).To(BeFalse(), "media nobody classified or observed between sets is not assumed to be rest")
		skipped := workoutprogress.Build([]workoutprogress.Interval{in, later}, []workoutprogress.Gap{{Start: 30, End: 40, Clock: "media", Reason: skippedNonExerciseReason}}, "source")
		from, to = progressAssessedSpan(skipped)
		Expect([]float64{from, to}).To(Equal([]float64{10, 60}))
		Expect(progressCoverageComplete(skipped, from, to)).To(BeTrue(), "explicitly classified non-exercise media between sets keeps coverage complete")
		failed := workoutprogress.Build([]workoutprogress.Interval{in, later}, []workoutprogress.Gap{{Start: 30, End: 40, Clock: "media", Reason: "observations_not_available"}}, "source")
		from, to = progressAssessedSpan(failed)
		Expect(progressCoverageComplete(failed, from, to)).To(BeFalse())
		omitted := workoutprogress.Build([]workoutprogress.Interval{in}, []workoutprogress.Gap{{Start: 30, End: 40, Clock: "media", Reason: "not_analyzed"}, {Start: 40, End: 50, Clock: "media", Reason: "segment_budget_omitted"}}, "source")
		from, to = progressAssessedSpan(omitted)
		Expect(progressCoverageComplete(omitted, from, to)).To(BeFalse(), "a budget-omitted edge segment is still part of the workout")
		paused := workoutprogress.Build([]workoutprogress.Interval{in}, []workoutprogress.Gap{{Start: 50, End: 60, Clock: "capture", Reason: "unverified_capture_mapping"}}, "source")
		Expect(progressCoverageComplete(paused, 10, 30)).To(BeFalse())
	})

	It("treats count-only unsupported_movement_or_unit and unit_mismatch gaps inside observed exercise intervals as complete coverage", func() {
		rowIn := workoutprogress.Interval{
			ID:               "row-set",
			Start:            10,
			End:              40,
			Activity:         "exercise",
			Movement:         "Row",
			ObservationRefs:  []string{"seg-0"},
			RepEvents:        []activity.Observation{{Start: 11, End: 13, Movement: "Row", Unit: "reps", Complete: true, Evidence: "stroke"}},
			FormObservations: []workoutprogress.Observation{observation(11, 13, "neutral back"), observation(34, 36, "steady drive")},
			PaceObservations: []workoutprogress.Observation{observation(11, 36, "continuous steady rowing")},
		}
		customIn := workoutprogress.Interval{
			ID:               "custom-set",
			Start:            40,
			End:              70,
			Activity:         "exercise",
			Movement:         "Sled Push",
			ObservationRefs:  []string{"seg-1"},
			RepEvents:        []activity.Observation{{Start: 42, End: 48, Movement: "Sled Push", Unit: "reps", Complete: true, Evidence: "pushed sled"}},
			FormObservations: []workoutprogress.Observation{observation(42, 48, "low torso"), observation(60, 66, "steady drive")},
			PaceObservations: []workoutprogress.Observation{observation(42, 66, "continuous push")},
		}

		insideCountOnly := workoutprogress.Build([]workoutprogress.Interval{rowIn, customIn}, nil, "source")
		Expect(insideCountOnly.Unassessed).To(ContainElements(
			workoutprogress.Gap{Start: 11, End: 13, Clock: "media", Reason: "unit_mismatch", Movement: "Row"},
			workoutprogress.Gap{Start: 42, End: 48, Clock: "media", Reason: "unsupported_movement_or_unit", Movement: "Sled Push"},
		))

		from, to := progressAssessedSpan(insideCountOnly)
		Expect(progressCoverageComplete(insideCountOnly, from, to)).To(BeTrue())

		score := validateWorkoutProgressScore(
			`{"form":80,"intensity":85,"consistency":90,"movements":{},"summary":"observed WOD"}`,
			VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD},
			insideCountOnly,
		)
		Expect(score).To(MatchJSON(`{"overall":84,"form":80,"intensity":85,"consistency":90,"movements":{},"summary":"observed WOD","observation_coverage":1,"observed_seconds":60,"unobserved_seconds":0}`))

		// Outside observed exercise intervals (or inside rest/unknown, or non-count-only gaps) must still fail coverage.
		outsideUnsupported := workoutprogress.Build(
			[]workoutprogress.Interval{rowIn},
			[]workoutprogress.Gap{{Start: 40, End: 45, Clock: "media", Reason: "unsupported_movement_or_unit", Movement: "Unknown Move"}},
			"source",
		)
		from, to = progressAssessedSpan(outsideUnsupported)
		Expect(progressCoverageComplete(outsideUnsupported, from, to)).To(BeFalse())

		restUnitMismatch := workoutprogress.Build(
			[]workoutprogress.Interval{
				{ID: "rest-a", Start: 10, End: 30, Activity: "rest", ObservationRefs: []string{"seg-0"}},
			},
			[]workoutprogress.Gap{{Start: 12, End: 14, Clock: "media", Reason: "unit_mismatch", Movement: "Row"}},
			"source",
		)
		from, to = progressAssessedSpan(restUnitMismatch)
		Expect(progressCoverageComplete(restUnitMismatch, from, to)).To(BeFalse())

		insideNotVisible := workoutprogress.Build(
			[]workoutprogress.Interval{rowIn},
			[]workoutprogress.Gap{{Start: 15, End: 18, Clock: "media", Reason: "not_visible"}},
			"source",
		)
		from, to = progressAssessedSpan(insideNotVisible)
		Expect(progressCoverageComplete(insideNotVisible, from, to)).To(BeFalse())
	})
	It("attaches only unambiguous planned loads as confirmation candidates", func() {
		items := []workoutprogress.Interval{interval()}
		attachProgressLoadCandidates(items, `[{"movement":"Power Clean","weight_raw":"135lb"}]`)
		Expect(items[0].Load).To(Equal(&workoutprogress.Load{Value: 135, Unit: "lb", Basis: "total", Status: "pending_confirmation"}))
		items = []workoutprogress.Interval{interval()}
		attachProgressLoadCandidates(items, `[{"movement":"Power Clean","weight_raw":"135/95lb","weight_kg":61.2}]`)
		Expect(items[0].Load).To(BeNil())
		attachProgressLoadCandidates(items, `[{"movement":"Power Clean","weight_raw":"135lb"},{"movement":"Power Clean","weight_raw":"155lb"}]`)
		Expect(items[0].Load).To(BeNil())
	})
	It("preserves verified capture clocks and explicit recording gaps", func() {
		ptr := func(n float64) *float64 { return &n }
		chunks := []db.ChunkAnalysisResult{{StartSecs: ptr(20), EndSecs: ptr(40), MediaStartSecs: ptr(10), MediaEndSecs: ptr(20)}, {StartSecs: ptr(50), EndSecs: ptr(70), MediaStartSecs: ptr(20), MediaEndSecs: ptr(30)}}
		items, gaps := mapProgressCaptureTimes([]workoutprogress.Interval{interval()}, nil, chunks)
		Expect(items[0].CaptureStart).To(BeNil())
		Expect(items[0].CaptureEnd).To(BeNil())
		Expect(gaps).To(ConsistOf(workoutprogress.Gap{Start: 40, End: 50, Clock: "capture", Reason: "recording_gap"}))
		oneChunk := interval()
		oneChunk.End = 20
		items, _ = mapProgressCaptureTimes([]workoutprogress.Interval{oneChunk}, nil, chunks)
		Expect(*items[0].CaptureStart).To(Equal(20.0))
		Expect(*items[0].CaptureEnd).To(Equal(40.0))
		chunks[1].MediaStartSecs = ptr(19)
		items, _ = mapProgressCaptureTimes([]workoutprogress.Interval{interval()}, nil, chunks)
		Expect(items[0].CaptureStart).To(BeNil())
	})
	It("excludes pre-onset capture pauses and distinguishes recorded between-set time", func() {
		ptr := func(n float64) *float64 { return &n }
		chunks := []db.ChunkAnalysisResult{{StartSecs: ptr(0), EndSecs: ptr(10), MediaStartSecs: ptr(0), MediaEndSecs: ptr(10)}, {StartSecs: ptr(30), EndSecs: ptr(40), MediaStartSecs: ptr(10), MediaEndSecs: ptr(20)}, {StartSecs: ptr(50), EndSecs: ptr(60), MediaStartSecs: ptr(20), MediaEndSecs: ptr(30)}}
		in := interval()
		in.Start, in.End = 10, 20
		items, gaps := mapProgressCaptureTimes([]workoutprogress.Interval{in}, nil, chunks)
		Expect(*items[0].CaptureStart).To(Equal(30.0))
		Expect(*items[0].CaptureEnd).To(Equal(40.0))
		Expect(gaps).To(BeEmpty())
		in.End = 30
		_, gaps = mapProgressCaptureTimes([]workoutprogress.Interval{in}, nil, chunks)
		Expect(gaps).To(ConsistOf(workoutprogress.Gap{Start: 40, End: 50, Clock: "capture", Reason: "recording_gap"}))
		chunks = []db.ChunkAnalysisResult{{StartSecs: ptr(0), EndSecs: ptr(10), MediaStartSecs: ptr(0), MediaEndSecs: ptr(10)}, {StartSecs: ptr(15), EndSecs: ptr(30), MediaStartSecs: ptr(15), MediaEndSecs: ptr(30)}}
		in.Start = 0
		_, gaps = mapProgressCaptureTimes([]workoutprogress.Interval{in}, nil, chunks)
		Expect(gaps).To(BeEmpty()) // five recorded seconds are not a capture pause
	})
	It("withholds benchmark rates for conflicting relevant clocks without contaminating later onset", func() {
		ptr := func(n float64) *float64 { return &n }
		chunks := []db.ChunkAnalysisResult{{StartSecs: ptr(20), EndSecs: ptr(40), MediaStartSecs: ptr(10), MediaEndSecs: ptr(20)}, {StartSecs: ptr(35), EndSecs: ptr(55), MediaStartSecs: ptr(20), MediaEndSecs: ptr(30)}}
		items, gaps := mapProgressCaptureTimes([]workoutprogress.Interval{interval()}, nil, chunks)
		Expect(items[0].CaptureStart).To(BeNil())
		Expect(gaps).To(ContainElement(workoutprogress.Gap{Start: 10, End: 30, Clock: "media", Reason: "unverified_capture_mapping"}))
		progress := workoutprogress.Build(items, gaps, "source")
		_, err := workoutprogress.Confirm(progress, workoutprogress.Confirmation{IntervalID: items[0].ID, Start: 10, End: 30, Reps: workoutprogress.IntPtr(1), Measurement: "set", Technique: "singles"})
		Expect(err).To(HaveOccurred())
		in := interval()
		in.Start, in.End = 20, 30
		items, gaps = mapProgressCaptureTimes([]workoutprogress.Interval{in}, nil, chunks)
		Expect(*items[0].CaptureStart).To(Equal(35.0))
		Expect(*items[0].CaptureEnd).To(Equal(55.0))
		Expect(gaps).To(BeEmpty()) // pre-onset mapping does not contaminate this observed span
	})
	It("marks omitted time as unassessed rather than rest and hashes observed source", func() {
		path := filepath.Join(GinkgoT().TempDir(), "source.mp4")
		Expect(os.WriteFile(path, []byte("immutable-video"), 0600)).To(Succeed())
		w := &Worker{}
		p := VideoAnalysisPayload{SessionID: "source", WorkoutType: WorkoutTypeWarmup}
		result := w.buildWorkoutProgress(context.Background(), p, path, []workoutprogress.Interval{interval()}, nil, 40, "")
		Expect(result.Unassessed).To(ContainElements(workoutprogress.Gap{Start: 0, End: 10, Clock: "media", Reason: "not_analyzed"}, workoutprogress.Gap{Start: 30, End: 40, Clock: "media", Reason: "not_analyzed"}))
		again := w.buildWorkoutProgress(context.Background(), p, path, []workoutprogress.Interval{interval()}, nil, 40, "")
		Expect(again.SourceVersion).To(Equal(result.SourceVersion))
		Expect(os.WriteFile(path, []byte("different-video"), 0600)).To(Succeed())
		changed := w.buildWorkoutProgress(context.Background(), p, path, []workoutprogress.Interval{interval()}, nil, 40, "")
		Expect(changed.SourceVersion).NotTo(Equal(result.SourceVersion))
	})
	It("uses structured all-interval final input without mutating independent observations", func() {
		const base = "https://generativelanguage.googleapis.com"
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{APIKey: "test", HTTPClient: &http.Client{Transport: transport}})
		Expect(err).NotTo(HaveOccurred())
		transport.New(base).Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").MatchBodyContains("workout_progress").MatchBodyContains("late catch").Reply(200).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"overall":99,"form":80,"intensity":99,"consistency":90,"movements":{"Power Clean":{"form":80},"Background Athlete":{"form":100}},"summary":"점진적 가동범위 확장"}`}}}}}})
		in := interval()
		in.FormObservations[1].Evidence = "late catch"
		progress := workoutprogress.Build([]workoutprogress.Interval{in}, nil, "source")
		before, _ := json.Marshal(progress)
		w := &Worker{GeminiClient: client}
		result := w.assessWorkoutProgress(context.Background(), VideoAnalysisPayload{WorkoutType: WorkoutTypeWarmup}, progress, "", func(string, *gemini.TokenUsage) {})
		Expect(result).To(MatchJSON(`{"overall":83,"form":80,"intensity":0,"consistency":90,"movements":{"Power Clean":{"form":80}},"summary":"점진적 가동범위 확장","observation_coverage":1,"observed_seconds":20,"unobserved_seconds":0}`))
		after, _ := json.Marshal(progress)
		Expect(after).To(Equal(before))
		Expect(transport.Verify()).To(Succeed())
	})
	It("keeps absent assessment evidence null and cumulative real-time input disabled", func() {
		progress := workoutprogress.Build(nil, []workoutprogress.Gap{{Start: 0, End: 20, Clock: "media", Reason: "not_analyzed"}}, "source")
		result := validateWorkoutProgressScore(`{"overall":100,"form":100,"intensity":100,"consistency":100,"movements":{"Power Clean":{"form":100}},"summary":"확인 불가"}`, VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, progress)
		Expect(result).To(MatchJSON(`{"overall":null,"form":null,"intensity":null,"consistency":null,"movements":{},"summary":"확인 불가"}`))
		Expect(workoutObservationPrompt).To(ContainSubstring("Do not produce a session score"))
		Expect(workoutObservationPrompt).To(ContainSubstring(`continuous observed active span with unit "seconds"`))
		Expect(workoutObservationPrompt).NotTo(ContainSubstring("Walking Lunge"))
		Expect(workoutObservationPrompt).NotTo(ContainSubstring("## Traveling Movement Rules"))
		Expect(workoutProgressAssessmentPrompt(VideoAnalysisPayload{WorkoutType: WorkoutTypeWarmup}, progress, "", "")).To(ContainSubstring("controlled progressive ROM/depth expansion"))
		Expect(promptpkg.BaseChunkAnalysis()).To(ContainSubstring("## Current-Segment Spinal & Pelvic Observation Boundaries"))
	})
	It("does not treat different labels for one observed repetition as a temporal comparison", func() {
		in := interval()
		in.FormObservations = in.FormObservations[:1]
		in.ROMObservations = []workoutprogress.Observation{observation(11, 13, "same repetition depth")}
		progress := workoutprogress.Build([]workoutprogress.Interval{in}, nil, "source")
		result := validateWorkoutProgressScore(`{"overall":100,"form":80,"intensity":80,"consistency":90,"movements":{"Power Clean":{"form":80,"intensity":80}},"summary":"single observed cycle"}`, VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, progress)
		Expect(result).To(MatchJSON(`{"overall":null,"form":80,"intensity":80,"consistency":null,"movements":{"Power Clean":{"form":80,"intensity":80}},"summary":"single observed cycle","observation_coverage":1,"observed_seconds":20,"unobserved_seconds":0}`))
		Expect(hasComparableProgressObservations(progress)).To(BeFalse())
		in.FormObservations = append(in.FormObservations, observation(25, 27, "late distinct position"))
		other := interval()
		other.ID, other.Start, other.End, other.Movement = "pullup", 30, 40, "Pull-up"
		other.RepEvents = []activity.Observation{}
		other.FormObservations = []workoutprogress.Observation{observation(31, 33, "pull-up position")}
		other.PaceObservations = []workoutprogress.Observation{}
		progress = workoutprogress.Build([]workoutprogress.Interval{in, other}, nil, "source")
		Expect(hasComparableProgressObservations(progress)).To(BeTrue()) // early/late remains usable with other movements present
	})
	It("computes continuous observation coverage without discarding scores on partial gaps", func() {
		set := func(id string, from, to float64) workoutprogress.Interval {
			return workoutprogress.Interval{
				ID:               id,
				Start:            from,
				End:              to,
				Activity:         "exercise",
				Movement:         "Power Clean",
				RepEvents:        []activity.Observation{{Start: from + 1, End: from + 3, Movement: "Power Clean", Unit: "reps", Complete: true, Evidence: "rep"}},
				FormObservations: []workoutprogress.Observation{observation(from + 1, from + 3, "stable catch")},
				PaceObservations: []workoutprogress.Observation{observation(from + 1, from + 3, "steady pace")},
			}
		}

		// 100s span with 1.2s not_visible gap -> 98.8% confidence, scores retained for WOD and WARMUP
		partial := workoutprogress.Build(
			[]workoutprogress.Interval{set("a", 0, 50), set("b", 51.2, 100)},
			[]workoutprogress.Gap{{Start: 50, End: 51.2, Clock: "media", Reason: "not_visible"}},
			"source",
		)
		cov := computeProgressCoverage(partial, 0, 100)
		Expect(cov.Complete).To(BeFalse())
		Expect(cov.Coverage).To(BeNumerically("~", 0.988, 1e-9))
		Expect(cov.ObservedSeconds).To(BeNumerically("~", 98.8, 1e-9))
		Expect(cov.UnobservedSeconds).To(BeNumerically("~", 1.2, 1e-9))

		wodScore := validateWorkoutProgressScore(`{"form":80,"intensity":70,"consistency":90,"observation_coverage":0.1,"observed_seconds":10,"unobserved_seconds":90,"movements":{"Power Clean":{"form":80,"intensity":70}},"summary":"98.8% 관찰"}`, VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, partial)
		Expect(wodScore).To(MatchJSON(`{"overall":79,"form":80,"intensity":70,"consistency":90,"movements":{"Power Clean":{"form":80,"intensity":70}},"summary":"98.8% 관찰","observation_coverage":0.988,"observed_seconds":98.8,"unobserved_seconds":1.2}`))

		warmupScore := validateWorkoutProgressScore(`{"form":80,"intensity":0,"consistency":90,"movements":{"Power Clean":{"form":80}},"summary":"98.8% 관찰"}`, VideoAnalysisPayload{WorkoutType: WorkoutTypeWarmup}, partial)
		Expect(warmupScore).To(MatchJSON(`{"overall":83,"form":80,"intensity":0,"consistency":90,"movements":{"Power Clean":{"form":80}},"summary":"98.8% 관찰","observation_coverage":0.988,"observed_seconds":98.8,"unobserved_seconds":1.2}`))

		// Overlapping blocking gaps merge as union (15s, not 20s)
		overlap := workoutprogress.Build(
			[]workoutprogress.Interval{set("a", 0, 20), set("b", 35, 100)},
			[]workoutprogress.Gap{
				{Start: 20, End: 30, Clock: "media", Reason: "not_visible"},
				{Start: 25, End: 35, Clock: "media", Reason: "occluded"},
			},
			"source",
		)
		overlapCov := computeProgressCoverage(overlap, 0, 100)
		Expect(overlapCov.Complete).To(BeFalse())
		Expect(overlapCov.UnobservedSeconds).To(BeNumerically("~", 15.0, 1e-9))
		Expect(overlapCov.ObservedSeconds).To(BeNumerically("~", 85.0, 1e-9))
		Expect(overlapCov.Coverage).To(BeNumerically("~", 0.85, 1e-9))

		// skipped_non_exercise does not reduce coverage
		skipped := workoutprogress.Build(
			[]workoutprogress.Interval{set("a", 0, 40), set("b", 60, 100)},
			[]workoutprogress.Gap{{Start: 40, End: 60, Clock: "media", Reason: skippedNonExerciseReason}},
			"source",
		)
		skippedCov := computeProgressCoverage(skipped, 0, 100)
		Expect(skippedCov.Complete).To(BeTrue())
		Expect(skippedCov.Coverage).To(Equal(1.0))
		Expect(skippedCov.UnobservedSeconds).To(Equal(0.0))

		// 100% unobserved span still withholds intensity and consistency
		fullyUnobserved := workoutprogress.Build(
			[]workoutprogress.Interval{set("a", 0, 100)},
			[]workoutprogress.Gap{{Start: 0, End: 100, Clock: "media", Reason: "not_visible"}},
			"source",
		)
		emptyCov := computeProgressCoverage(fullyUnobserved, 0, 100)
		Expect(emptyCov.Complete).To(BeFalse())
		Expect(emptyCov.ObservedSeconds).To(Equal(0.0))
		emptyScore := validateWorkoutProgressScore(`{"form":80,"intensity":70,"consistency":90,"movements":{},"summary":"미관찰"}`, VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, fullyUnobserved)
		Expect(emptyScore).To(MatchJSON(`{"overall":null,"form":80,"intensity":null,"consistency":null,"movements":{},"summary":"미관찰","observation_coverage":0,"observed_seconds":0,"unobserved_seconds":100}`))
	})
	It("does not request an assessment when exercise facts are entirely unavailable", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{APIKey: "test", HTTPClient: &http.Client{Transport: transport}})
		Expect(err).NotTo(HaveOccurred())
		w := &Worker{GeminiClient: client}
		progress := workoutprogress.Build(nil, []workoutprogress.Gap{{Start: 0, End: 20, Clock: "media", Reason: "not_analyzed"}}, "source")
		result := w.assessWorkoutProgress(context.Background(), VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, progress, "", func(string, *gemini.TokenUsage) { Fail("No model usage expected without observed exercise facts") })
		Expect(result).To(MatchJSON(`{"overall":null,"form":null,"intensity":null,"consistency":null,"movements":{},"summary":"유효한 운동 수행 관찰이 없어 전체 세션을 평가할 수 없습니다."}`))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("Workout summary source fingerprint", func() {
	It("invalidates on progress or authoritative workout type without parsing analysis prose", func() {
		a := db.AnalysisResult{Output: "workout_type:wod in untrusted prose"}
		before := summaryFingerprint(a, WorkoutTypeWarmup)
		Expect(summaryFingerprint(a, WorkoutTypeWOD)).NotTo(Equal(before))
		a.WorkoutProgress = db.NullableJSONDocument(`{"version":1,"source_version":"changed"}`)
		Expect(summaryFingerprint(a, WorkoutTypeWarmup)).NotTo(Equal(before))
	})
})

var _ = Describe("progressChunksByMediaTime", func() {
	It("orders only paired clocks by media start without reordering the source rows", func() {
		first := db.ChunkAnalysisResult{
			StartSecs: ptr(40.0), EndSecs: ptr(50.0),
			MediaStartSecs: ptr(0.0), MediaEndSecs: ptr(10.0),
		}
		second := db.ChunkAnalysisResult{
			StartSecs: ptr(0.0), EndSecs: ptr(10.0),
			MediaStartSecs: ptr(10.0), MediaEndSecs: ptr(20.0),
		}
		noCapture, noMedia := first, second
		noCapture.StartSecs, noMedia.MediaEndSecs = nil, nil
		chunks := []db.ChunkAnalysisResult{second, noCapture, first, noMedia}

		Expect(progressChunksByMediaTime(chunks)).To(Equal([]db.ChunkAnalysisResult{first, second}))
		Expect(chunks).To(Equal([]db.ChunkAnalysisResult{second, noCapture, first, noMedia}))
	})
})

var _ = Describe("mapProgressCaptureTimes", func() {
	It("ignores capture conflicts outside the observed span when coverage adds a trailing gap", func() {
		chunks := []db.ChunkAnalysisResult{
			{StartSecs: ptr(0.0), EndSecs: ptr(10.0), MediaStartSecs: ptr(0.0), MediaEndSecs: ptr(10.0)},
			{StartSecs: ptr(9.0), EndSecs: ptr(19.0), MediaStartSecs: ptr(10.0), MediaEndSecs: ptr(20.0)},
		}
		items := []workoutprogress.Interval{{Start: 0, End: 10}}
		missing := missingProgressCoverage(items, nil, 20, true)
		mapped, gaps := mapProgressCaptureTimes(items, missing, chunks)
		Expect(mapped[0].CaptureEnd).To(HaveValue(Equal(10.0)))
		Expect(gaps).To(Equal(missing))
	})

	It("does not interpolate across an unmapped chunk or discard later verified footage", func() {
		chunks := progressChunksByMediaTime([]db.ChunkAnalysisResult{
			{StartSecs: ptr(0.0), EndSecs: ptr(10.0), MediaStartSecs: ptr(0.0), MediaEndSecs: ptr(10.0)},
			{StartSecs: ptr(10.0), EndSecs: ptr(20.0)},
			{StartSecs: ptr(20.0), EndSecs: ptr(32.0), MediaStartSecs: ptr(20.0), MediaEndSecs: ptr(30.0)},
		})
		items, _ := mapProgressCaptureTimes([]workoutprogress.Interval{
			{Start: 5, End: 25},
			{Start: 25, End: 30},
		}, nil, chunks)

		Expect(items[0].CaptureStart).To(BeNil())
		Expect(items[0].CaptureEnd).To(BeNil())
		Expect(items[1].CaptureStart).To(HaveValue(Equal(26.0)))
		Expect(items[1].CaptureEnd).To(HaveValue(Equal(32.0)))
	})

	It("maps each side of a shared media boundary to its own capture endpoint", func() {
		chunks := progressChunksByMediaTime([]db.ChunkAnalysisResult{
			{StartSecs: ptr(0.0), EndSecs: ptr(10.0), MediaStartSecs: ptr(0.0), MediaEndSecs: ptr(10.0)},
			{StartSecs: ptr(40.0), EndSecs: ptr(50.0), MediaStartSecs: ptr(10.0), MediaEndSecs: ptr(20.0)},
		})
		items, gaps := mapProgressCaptureTimes([]workoutprogress.Interval{
			{Start: 0, End: 10}, {Start: 10, End: 20},
		}, nil, chunks)

		Expect(items[0].CaptureEnd).To(HaveValue(Equal(10.0)))
		Expect(items[1].CaptureStart).To(HaveValue(Equal(40.0)))
		Expect(gaps).To(ConsistOf(workoutprogress.Gap{Start: 10, End: 40, Clock: "capture", Reason: "recording_gap"}))
	})

	It("preserves the source version for fractional capture endpoints", func() {
		chunks := progressChunksByMediaTime([]db.ChunkAnalysisResult{{
			StartSecs: ptr(0.0), EndSecs: ptr(10.2),
			MediaStartSecs: ptr(0.0), MediaEndSecs: ptr(10.0),
		}})
		items, gaps := mapProgressCaptureTimes([]workoutprogress.Interval{
			{Start: 0, End: 3, Activity: "rest"},
		}, nil, chunks)

		// The serialized endpoint changes if the capture/media ratio is computed first.
		Expect(items[0].CaptureEnd).To(HaveValue(Equal(3.0599999999999996)))
		Expect(workoutprogress.Build(items, gaps, "example").SourceVersion).To(Equal(
			"a2bebe4ac2369bd2f440a40e329e3032ba3dac5533c27bb59012d4aa194d6049",
		))
	})
})

var _ = Describe("Workout progress continuity", func() {
	row := func(id string, start, end float64) workoutprogress.Interval {
		return workoutprogress.Interval{ID: id, Start: start, End: end, Activity: "exercise", Movement: "Row", ObservationRefs: []string{id},
			RepEvents: []activity.Observation{{Movement: "Row", Unit: "seconds", Start: start, End: end, Complete: true, Evidence: "continuous strokes"}}}
	}

	It("attaches a sub-second boundary fragment to the next interval and stitches touching windows", func() {
		video := filepath.Join(GinkgoT().TempDir(), "session.mp4")
		Expect(os.WriteFile(video, []byte("media"), 0o600)).To(Succeed())
		w := &Worker{}
		progress := w.buildWorkoutProgress(context.Background(), VideoAnalysisPayload{SessionID: "s", ProfileID: 1, WorkoutType: WorkoutTypeWOD}, video,
			[]workoutprogress.Interval{row("a", 1100.37, 1130.37), row("fragment", 1140.40, 1140.60), row("b", 1140.60, 1155), row("c", 1155, 1170.40)},
			[]workoutprogress.Gap{{Start: 1140.40, End: 1140.60, Clock: "media", Reason: "incomplete_cycle", Movement: "Row"}}, 1170.40, "")
		Expect(progress.Intervals).To(HaveLen(2), "the 10-second not_analyzed gap still separates the windows")
		Expect(progress.Intervals[0].End).To(Equal(1130.37))
		Expect(progress.Intervals[1].Start).To(Equal(1140.40))
		Expect(progress.Intervals[1].End).To(Equal(1170.40))
		for _, in := range progress.Intervals {
			Expect(in.End - in.Start).To(BeNumerically(">=", workoutprogress.MinIntervalDurationSecs))
		}
		for _, gap := range progress.Unassessed {
			if gap.Clock == "media" && (gap.End <= progress.Intervals[1].Start || gap.Start >= progress.Intervals[1].End) {
				Expect(gap.End - gap.Start).To(BeNumerically(">=", workoutprogress.MinIntervalDurationSecs))
			}
		}
	})

	It("finds recording pauses from the capture and media clocks of adjacent chunks", func() {
		f := func(v float64) *float64 { return &v }
		chunks := []db.ChunkAnalysisResult{
			{StartSecs: f(0), EndSecs: f(10), MediaStartSecs: f(0), MediaEndSecs: f(10)},
			{StartSecs: f(10), EndSecs: f(20), MediaStartSecs: f(10), MediaEndSecs: f(20)},
			{StartSecs: f(45), EndSecs: f(55), MediaStartSecs: f(20), MediaEndSecs: f(30)},
		}
		Expect(captureDiscontinuityPoints(chunks)).To(Equal([]float64{20}))
	})
})
