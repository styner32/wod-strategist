package fatigue_test

import (
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/fatigue"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

func buildRepEvents(mov string, start float64, count int, step float64) []activity.Observation {
	events := make([]activity.Observation, 0, count)
	for i := 0; i < count; i++ {
		s := start + float64(i)*step
		e := s + step
		events = append(events, activity.Observation{
			Movement: mov,
			Unit:     "reps",
			Start:    s,
			End:      e,
			Complete: true,
			Evidence: fmt.Sprintf("%s rep %d", mov, i+1),
		})
	}
	return events
}

func buildTimedEvent(mov string, start, end float64) []activity.Observation {
	return []activity.Observation{
		{
			Movement: mov,
			Unit:     "seconds",
			Start:    start,
			End:      end,
			Complete: true,
			Evidence: fmt.Sprintf("%s continuous %.1fs", mov, end-start),
		},
	}
}

func buildProgressJSON(intervals ...workoutprogress.Interval) (workoutprogress.Progress, []byte) {
	prog := workoutprogress.Build(intervals, nil, "obs-test-source")
	raw, err := json.Marshal(prog)
	Expect(err).NotTo(HaveOccurred())
	return prog, raw
}

func makeRepInterval(id, mov string, start float64, reps int, step float64, load *workoutprogress.Load) workoutprogress.Interval {
	end := start + float64(reps)*step
	if end <= start {
		end = start + 10.0
	}
	return workoutprogress.Interval{
		ID:        id,
		Start:     start,
		End:       end,
		Activity:  "exercise",
		Movement:  mov,
		Load:      load,
		RepEvents: buildRepEvents(mov, start, reps, step),
	}
}

func confirmLoadRecord(progress workoutprogress.Progress, input workoutprogress.Confirmation) db.PerformanceRecord {
	GinkgoHelper()
	if input.Measurement == "" {
		input.Measurement = "set"
	}
	input.Technique = "unspecified"
	r, err := workoutprogress.Confirm(progress, input)
	Expect(err).NotTo(HaveOccurred())
	row := db.PerformanceRecord{
		IntervalID: r.IntervalID, SourceVersion: r.SourceVersion, Status: r.Status, Outcome: r.Outcome,
		Movement: r.Movement, StartSecs: r.Start, EndSecs: r.End, ElapsedSeconds: r.ElapsedSeconds,
		Reps: r.Reps, LoadKG: r.LoadKG, Measurement: r.Measurement,
	}
	if r.Load != nil {
		row.LoadBasis = &r.Load.Basis
	}
	return row
}

var _ = Describe("Observation-Based Session Muscle Loads", func() {
	Context("Confirmed media windows", func() {
		// Deadlift contributes 1.35 per rep to the posterior chain at its reference weight.
		It("counts a merged set once, ignoring superseded confirmations and their loads", func() {
			prog, raw := buildProgressJSON(
				makeRepInterval("a", "Deadlift", 0, 5, 2, nil),
				makeRepInterval("b", "Deadlift", 10, 5, 2, nil),
				makeRepInterval("c", "Deadlift", 20, 2, 2, nil),
			)
			merged := confirmLoadRecord(prog, workoutprogress.Confirmation{
				IntervalID: "a", Start: 0, End: 20, Reps: workoutprogress.IntPtr(10),
			})
			old := confirmLoadRecord(prog, workoutprogress.Confirmation{
				IntervalID: "b", Start: 10, End: 20, Reps: workoutprogress.IntPtr(4),
				Load: &workoutprogress.Load{Value: 160, Unit: "kg", Basis: "total"},
			})
			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw, ConfirmedRecords: []db.PerformanceRecord{old, merged},
			})
			Expect(ok).To(BeTrue())
			Expect(res.RawLoads[fatigue.GroupPosteriorChain]).To(Equal(16.2))
		})

		DescribeTable("preserves only completions outside a corrected (start,end] range",
			func(outcome string, reps *int, expected float64) {
				prog, raw := buildProgressJSON(
					makeRepInterval("a", "Deadlift", 0, 5, 2, nil),
					makeRepInterval("b", "Deadlift", 10, 5, 2, nil),
				)
				row := confirmLoadRecord(prog, workoutprogress.Confirmation{
					IntervalID: "a", Start: 4, End: 16, Outcome: outcome, Reps: reps,
				})
				res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
					WorkoutProgressJSON: raw, ConfirmedRecords: []db.PerformanceRecord{row},
				})
				Expect(ok).To(BeTrue())
				Expect(res.RawLoads[fatigue.GroupPosteriorChain]).To(Equal(expected))
			},
			Entry("merged rest", "rest", (*int)(nil), 5.4),
			Entry("rejected repetitions", "incomplete", (*int)(nil), 5.4),
			Entry("corrected repetitions", "completed", workoutprogress.IntPtr(2), 8.1),
		)

		It("does not invent duration for a residual slice with no remaining completions", func() {
			prog, raw := buildProgressJSON(makeRepInterval("a", "Deadlift", 0, 5, 2, nil))
			row := confirmLoadRecord(prog, workoutprogress.Confirmation{
				IntervalID: "a", Start: 1, End: 10, Outcome: "incomplete",
			})
			_, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw, ConfirmedRecords: []db.PerformanceRecord{row},
			})
			Expect(ok).To(BeFalse())
		})

		It("counts a synthetic confirmation in a gap-only timeline", func() {
			prog := workoutprogress.Build(nil, []workoutprogress.Gap{
				{Clock: "media", Start: 0, End: 10, Reason: "not_analyzed"},
			}, "gap")
			raw, err := json.Marshal(prog)
			Expect(err).NotTo(HaveOccurred())
			row := confirmLoadRecord(prog, workoutprogress.Confirmation{
				IntervalID: "unassessed-1", Start: 0, End: 10, Movement: "Deadlift", Reps: workoutprogress.IntPtr(4),
			})
			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw, ConfirmedRecords: []db.PerformanceRecord{row},
			})
			Expect(ok).To(BeTrue())
			Expect(res.CalculationVersion).To(Equal(3))
			Expect(res.RawLoads[fatigue.GroupPosteriorChain]).To(Equal(5.4))
		})

		It("clips timed events around partial rest and excludes rest within a confirmed window", func() {
			prog, raw := buildProgressJSON(
				workoutprogress.Interval{ID: "a", Start: 0, End: 40, Activity: "exercise", Movement: "Row", RepEvents: buildTimedEvent("Row", 5, 35)},
				workoutprogress.Interval{ID: "r", Start: 40, End: 60, Activity: "rest"},
				workoutprogress.Interval{ID: "b", Start: 60, End: 100, Activity: "exercise", Movement: "Row", RepEvents: buildTimedEvent("Row", 60, 100)},
			)
			rest := confirmLoadRecord(prog, workoutprogress.Confirmation{IntervalID: "a", Start: 10, End: 25, Outcome: "rest"})
			window := confirmLoadRecord(prog, workoutprogress.Confirmation{IntervalID: "b", Start: 30, End: 80, Measurement: "window"})
			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw, ConfirmedRecords: []db.PerformanceRecord{window, rest},
			})
			Expect(ok).To(BeTrue())
			// 5 + 5 seconds of original Row, 30 confirmed active seconds and 20s trailing.
			Expect(res.RawLoads[fatigue.GroupCardioMetabolic]).To(Equal(9.9))
		})

		It("uses confirmed elapsed time when capture and media durations differ", func() {
			prog, raw := buildProgressJSON(
				workoutprogress.Interval{ID: "a", Start: 0, End: 35, Activity: "exercise", Movement: "Row",
					CaptureStart: workoutprogress.Float64Ptr(10), CaptureEnd: workoutprogress.Float64Ptr(40)},
				workoutprogress.Interval{ID: "r", Start: 35, End: 40, Activity: "rest",
					CaptureStart: workoutprogress.Float64Ptr(40), CaptureEnd: workoutprogress.Float64Ptr(50)},
				workoutprogress.Interval{ID: "b", Start: 40, End: 75, Activity: "exercise", Movement: "Row",
					CaptureStart: workoutprogress.Float64Ptr(50), CaptureEnd: workoutprogress.Float64Ptr(80)},
			)
			row := confirmLoadRecord(prog, workoutprogress.Confirmation{IntervalID: "a", Start: 0, End: 75, Measurement: "window"})
			Expect(row.ElapsedSeconds).To(Equal(70.0))
			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw, ConfirmedRecords: []db.PerformanceRecord{row},
			})
			Expect(ok).To(BeTrue())
			Expect(res.RawLoads[fatigue.GroupCardioMetabolic]).To(Equal(9.9))
		})

		It("honors explicit no-load over another set, an observed candidate and the prescription", func() {
			prog, raw := buildProgressJSON(
				makeRepInterval("a", "Deadlift", 0, 5, 2, &workoutprogress.Load{Value: 160, Unit: "kg", Basis: "total"}),
				makeRepInterval("b", "Deadlift", 10, 5, 2, nil),
			)
			noLoad := confirmLoadRecord(prog, workoutprogress.Confirmation{IntervalID: "a", Start: 0, End: 10, Reps: workoutprogress.IntPtr(5)})
			heavy := confirmLoadRecord(prog, workoutprogress.Confirmation{
				IntervalID: "b", Start: 10, End: 20, Reps: workoutprogress.IntPtr(5),
				Load: &workoutprogress.Load{Value: 160, Unit: "kg", Basis: "total"},
			})
			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw, ConfirmedRecords: []db.PerformanceRecord{noLoad, heavy},
				NormalizedWorkoutJSON: `[{"movement":"Deadlift","weight_kg":160}]`,
			})
			Expect(ok).To(BeTrue())
			Expect(res.RawLoads[fatigue.GroupPosteriorChain]).To(Equal(16.2))
		})

		It("normalizes mixed total and per-implement loads before averaging in either order", func() {
			prog, raw := buildProgressJSON(
				makeRepInterval("a", "DB Box Step-up", 0, 5, 2, nil),
				makeRepInterval("b", "DB Box Step-up", 10, 5, 2, nil),
				makeRepInterval("c", "DB Box Step-up", 20, 5, 2, nil),
			)
			perSide := confirmLoadRecord(prog, workoutprogress.Confirmation{
				IntervalID: "a", Start: 0, End: 10, Reps: workoutprogress.IntPtr(5),
				Load: &workoutprogress.Load{Value: 15, Unit: "kg", Basis: "per_implement"},
			})
			total := confirmLoadRecord(prog, workoutprogress.Confirmation{
				IntervalID: "b", Start: 10, End: 20, Reps: workoutprogress.IntPtr(5),
				Load: &workoutprogress.Load{Value: 66.14, Unit: "lb", Basis: "total"},
			})
			baseline, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: raw})
			Expect(ok).To(BeTrue())
			for _, rows := range [][]db.PerformanceRecord{{total, perSide}, {perSide, total}} {
				res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
					WorkoutProgressJSON: raw, ConfirmedRecords: rows,
				})
				Expect(ok).To(BeTrue())
				Expect(res.RawLoads).To(Equal(baseline.RawLoads))
			}
		})
	})

	Context("Movement mechanical intensity tiers and volume scaling", func() {
		It("scores loaded Back Squat and Front Squat significantly higher than bodyweight Air Squat for the same rep count", func() {
			_, airRaw := buildProgressJSON(makeRepInterval("interval-1", "Air Squat", 0, 24, 2.0, nil))
			_, frontRaw := buildProgressJSON(makeRepInterval("interval-1", "Front Squat", 0, 24, 2.0, nil))
			_, backRaw := buildProgressJSON(makeRepInterval("interval-1", "Back Squat", 0, 24, 2.0, nil))

			airRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: airRaw})
			Expect(ok).To(BeTrue())
			Expect(airRes.CalculationVersion).To(Equal(3))
			Expect(airRes.RawLoads).NotTo(BeEmpty())

			frontRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: frontRaw})
			Expect(ok).To(BeTrue())
			Expect(frontRes.CalculationVersion).To(Equal(3))

			backRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: backRaw})
			Expect(ok).To(BeTrue())
			Expect(backRes.CalculationVersion).To(Equal(3))

			Expect(backRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", airRes.Loads[fatigue.GroupQuadsSquat]+10.0))
			Expect(frontRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", airRes.Loads[fatigue.GroupQuadsSquat]+10.0))
			Expect(frontRes.Loads[fatigue.GroupCoreMidline]).To(BeNumerically(">", backRes.Loads[fatigue.GroupCoreMidline]))
		})

		It("keeps light warmup reps low while scaling high-volume bodyweight sets realistically", func() {
			_, lightRaw := buildProgressJSON(makeRepInterval("interval-1", "Air Squat", 0, 6, 2.0, nil))
			_, highRaw := buildProgressJSON(makeRepInterval("interval-1", "Air Squat", 0, 125, 1.0, nil))

			lightRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: lightRaw})
			Expect(ok).To(BeTrue())
			Expect(lightRes.CalculationVersion).To(Equal(3))
			Expect(lightRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically("<", 10.0))

			highRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: highRaw})
			Expect(ok).To(BeTrue())
			Expect(highRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">=", 30.0))
			Expect(highRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically("<=", 55.0))
			Expect(highRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", lightRes.Loads[fatigue.GroupQuadsSquat]*5.0))
		})

		It("differentiates DB Box Step-up > Box Step-up, Squat Clean > Power Clean, and Handstand Push-up > Push-up", func() {
			_, bwStepRaw := buildProgressJSON(makeRepInterval("interval-1", "Box Step-up", 0, 20, 3.0, nil))
			_, dbStepRaw := buildProgressJSON(makeRepInterval("interval-1", "DB Box Step-up", 0, 20, 3.0, nil))
			_, pCleanRaw := buildProgressJSON(makeRepInterval("interval-1", "Power Clean", 0, 20, 3.0, nil))
			_, sCleanRaw := buildProgressJSON(makeRepInterval("interval-1", "Squat Clean", 0, 20, 3.0, nil))
			_, pushRaw := buildProgressJSON(makeRepInterval("interval-1", "Push-up", 0, 20, 2.0, nil))
			_, hspuRaw := buildProgressJSON(makeRepInterval("interval-1", "Handstand Push-up", 0, 20, 3.0, nil))

			bwStep, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: bwStepRaw})
			Expect(ok).To(BeTrue())
			dbStep, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: dbStepRaw})
			Expect(ok).To(BeTrue())
			Expect(dbStep.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", bwStep.Loads[fatigue.GroupQuadsSquat]))
			Expect(dbStep.Loads[fatigue.GroupUpperPullGrip]).To(BeNumerically(">", bwStep.Loads[fatigue.GroupUpperPullGrip]))

			pClean, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: pCleanRaw})
			Expect(ok).To(BeTrue())
			sClean, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: sCleanRaw})
			Expect(ok).To(BeTrue())
			Expect(sClean.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", pClean.Loads[fatigue.GroupQuadsSquat]))

			push, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: pushRaw})
			Expect(ok).To(BeTrue())
			hspu, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: hspuRaw})
			Expect(ok).To(BeTrue())
			Expect(hspu.Loads[fatigue.GroupShouldersPush]).To(BeNumerically(">", push.Loads[fatigue.GroupShouldersPush]))
		})

		It("uses true muscle profiles for newly added catalog movements like Split Jerk and Squat Clean", func() {
			_, splitRaw := buildProgressJSON(makeRepInterval("interval-1", "Split Jerk", 0, 15, 3.0, nil))
			_, squatCleanRaw := buildProgressJSON(makeRepInterval("interval-1", "Squat Clean", 0, 15, 3.0, nil))

			splitRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: splitRaw})
			Expect(ok).To(BeTrue())
			Expect(splitRes.CalculationVersion).To(Equal(3))
			Expect(splitRes.Loads[fatigue.GroupShouldersPush]).To(BeNumerically(">", splitRes.Loads[fatigue.GroupUpperPullGrip]*3.0))

			scRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: squatCleanRaw})
			Expect(ok).To(BeTrue())
			Expect(scRes.Loads[fatigue.GroupPosteriorChain]).To(BeNumerically(">=", 25.0))
			Expect(scRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">=", 25.0))
		})
	})

	Context("Non-load mobility, stretching, rest, and unknown intervals", func() {
		It("returns false when workout_progress only contains mobility, stretching, or Quadruped Hold intervals", func() {
			_, raw := buildProgressJSON(
				workoutprogress.Interval{ID: "i1", Start: 0, End: 17, Activity: "exercise", Movement: "Runner's Lunge", RepEvents: []activity.Observation{}},
				workoutprogress.Interval{ID: "i2", Start: 20, End: 60, Activity: "exercise", Movement: "Chest Stretch", RepEvents: []activity.Observation{}},
				workoutprogress.Interval{ID: "i3", Start: 65, End: 84, Activity: "exercise", Movement: "Quadruped Hold", RepEvents: []activity.Observation{}},
				workoutprogress.Interval{ID: "i4", Start: 90, End: 117, Activity: "exercise", Movement: "Mobility", RepEvents: []activity.Observation{}},
			)

			_, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				SessionScoreJSON:    "",
			})
			Expect(ok).To(BeFalse())
		})

		It("ignores non-load, rest, and unknown intervals in mixed sessions", func() {
			_, fsOnlyRaw := buildProgressJSON(makeRepInterval("interval-1", "Front Squat", 0, 12, 3.0, nil))
			_, mixedRaw := buildProgressJSON(
				makeRepInterval("interval-1", "Front Squat", 0, 12, 3.0, nil),
				workoutprogress.Interval{ID: "i2", Start: 40, End: 57, Activity: "exercise", Movement: "Runner's Lunge", RepEvents: []activity.Observation{}},
				workoutprogress.Interval{ID: "i3", Start: 60, End: 79, Activity: "exercise", Movement: "Quadruped Hold", RepEvents: []activity.Observation{}},
				workoutprogress.Interval{ID: "i4", Start: 80, End: 110, Activity: "rest", Movement: "", RepEvents: []activity.Observation{}},
				workoutprogress.Interval{ID: "i5", Start: 112, End: 132, Activity: "unknown", Movement: "", RepEvents: []activity.Observation{}},
			)

			fsOnly, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: fsOnlyRaw})
			Expect(ok).To(BeTrue())
			mixed, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: mixedRaw})
			Expect(ok).To(BeTrue())
			Expect(mixed.CalculationVersion).To(Equal(3))
			Expect(mixed.Loads).To(Equal(fsOnly.Loads))
			Expect(mixed.RawLoads).To(Equal(fsOnly.RawLoads))
		})
	})

	Context("Rep-based vs duration-based intervals", func() {
		It("calculates timed cardio (Row) from active duration seconds rather than single-event count", func() {
			_, rowRaw := buildProgressJSON(workoutprogress.Interval{
				ID:        "interval-1",
				Start:     0,
				End:       248,
				Activity:  "exercise",
				Movement:  "Row",
				RepEvents: buildTimedEvent("Row", 0, 248),
			})

			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: rowRaw})
			Expect(ok).To(BeTrue())
			Expect(res.CalculationVersion).To(Equal(3))
			Expect(res.Loads[fatigue.GroupCardioMetabolic]).To(BeNumerically(">=", 35.0))
			Expect(res.Loads[fatigue.GroupUpperPullGrip]).To(BeNumerically(">=", 30.0))
		})

		It("falls back to active duration when an exercise interval has zero rep_events", func() {
			_, raw := buildProgressJSON(
				workoutprogress.Interval{ID: "interval-1", Start: 0, End: 168, Activity: "exercise", Movement: "Sit-up", RepEvents: []activity.Observation{}},
				workoutprogress.Interval{ID: "interval-2", Start: 180, End: 312, Activity: "exercise", Movement: "Banded Run", RepEvents: []activity.Observation{}},
			)

			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: raw})
			Expect(ok).To(BeTrue())
			Expect(res.CalculationVersion).To(Equal(3))
			Expect(res.Loads[fatigue.GroupCoreMidline]).To(BeNumerically(">=", 20.0))
			Expect(res.Loads[fatigue.GroupCardioMetabolic]).To(BeNumerically(">=", 25.0))
		})
	})

	Context("User-confirmed performance_records (reps, outcome, and load priority)", func() {
		It("uses user-confirmed reps when matching interval_id and source_version", func() {
			prog, obs3Raw := buildProgressJSON(makeRepInterval("interval-1", "Power Clean", 0, 3, 2.0, nil))
			_, obs15Raw := buildProgressJSON(makeRepInterval("interval-1", "Power Clean", 0, 15, 2.0, nil))

			obs3Res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: obs3Raw})
			Expect(ok).To(BeTrue())
			obs15Res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: obs15Raw})
			Expect(ok).To(BeTrue())

			confirmedRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: obs3Raw,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: prog.SourceVersion,
						Status:        "confirmed",
						Outcome:       "completed",
						Movement:      "Power Clean",
						Reps:          workoutprogress.IntPtr(15),
					},
				},
			})
			Expect(ok).To(BeTrue())
			Expect(confirmedRes.CalculationVersion).To(Equal(3))
			Expect(confirmedRes.Loads[fatigue.GroupPosteriorChain]).To(BeNumerically(">", obs3Res.Loads[fatigue.GroupPosteriorChain]+10.0))
			Expect(confirmedRes.Loads).To(Equal(obs15Res.Loads))
			Expect(confirmedRes.RawLoads).To(Equal(obs15Res.RawLoads))
		})

		It("excludes an interval confirmed by the user as outcome=rest", func() {
			prog, raw := buildProgressJSON(makeRepInterval("interval-1", "Power Clean", 0, 10, 2.0, nil))

			_, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: prog.SourceVersion,
						Status:        "confirmed",
						Outcome:       "rest",
						Movement:      "Power Clean",
					},
				},
			})
			Expect(ok).To(BeFalse())

			_, pcOnlyRaw := buildProgressJSON(makeRepInterval("interval-2", "Power Clean", 40, 10, 2.0, nil))
			pcOnlyRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: pcOnlyRaw})
			Expect(ok).To(BeTrue())

			mixedProg, mixedRaw := buildProgressJSON(
				makeRepInterval("interval-1", "Squat Clean", 0, 10, 3.0, nil),
				makeRepInterval("interval-2", "Power Clean", 40, 10, 2.0, nil),
			)
			mixedWithRest, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: mixedRaw,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: mixedProg.SourceVersion,
						Status:        "confirmed",
						Outcome:       "rest",
						Movement:      "Squat Clean",
					},
				},
			})
			Expect(ok).To(BeTrue())
			Expect(mixedWithRest.CalculationVersion).To(Equal(3))
			Expect(mixedWithRest.Loads).To(Equal(pcOnlyRes.Loads))
		})

		It("scales load using confirmed performance_records load_kg (Priority 1) over default and normalized_workout", func() {
			prog, raw := buildProgressJSON(makeRepInterval("interval-1", "Thruster", 0, 32, 2.0, nil))

			defaultRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: raw})
			Expect(ok).To(BeTrue())

			lightRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				// NormalizedWorkout says 61.2kg, but confirmed performance record (20.4kg) must take Priority 1.
				NormalizedWorkoutJSON: `[{"movement":"Thruster","weight_kg":61.2}]`,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: prog.SourceVersion,
						Status:        "confirmed",
						Outcome:       "completed",
						Movement:      "Thruster",
						Reps:          workoutprogress.IntPtr(32),
						LoadKG:        workoutprogress.Float64Ptr(20.4),
						LoadBasis:     workoutprogress.StringPtr("total"),
					},
				},
			})
			Expect(ok).To(BeTrue())

			heavyRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: prog.SourceVersion,
						Status:        "confirmed",
						Outcome:       "completed",
						Movement:      "Thruster",
						Reps:          workoutprogress.IntPtr(32),
						LoadKG:        workoutprogress.Float64Ptr(61.2),
						LoadBasis:     workoutprogress.StringPtr("total"),
					},
				},
			})
			Expect(ok).To(BeTrue())

			Expect(lightRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically("<", defaultRes.Loads[fatigue.GroupQuadsSquat]))
			Expect(defaultRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically("<", heavyRes.Loads[fatigue.GroupQuadsSquat]))
			Expect(lightRes.Loads[fatigue.GroupShouldersPush]).To(BeNumerically("<", heavyRes.Loads[fatigue.GroupShouldersPush]))
		})

		It("propagates unambiguous same-session confirmed load_kg to other intervals of the same movement", func() {
			prog, raw := buildProgressJSON(
				makeRepInterval("interval-1", "Squat Clean", 0, 10, 3.0, nil),
				makeRepInterval("interval-2", "Squat Clean", 40, 10, 3.0, nil),
			)

			onlyOneConfirmedPartial, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: prog.SourceVersion,
						Status:        "confirmed",
						Outcome:       "completed",
						Movement:      "Squat Clean",
						LoadKG:        workoutprogress.Float64Ptr(80.0),
						LoadBasis:     workoutprogress.StringPtr("total"),
					},
				},
			})
			Expect(ok).To(BeTrue())

			bothConfirmed, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: prog.SourceVersion,
						Status:        "confirmed",
						Outcome:       "completed",
						Movement:      "Squat Clean",
						LoadKG:        workoutprogress.Float64Ptr(80.0),
						LoadBasis:     workoutprogress.StringPtr("total"),
					},
					{
						IntervalID:    "interval-2",
						SourceVersion: prog.SourceVersion,
						Status:        "confirmed",
						Outcome:       "completed",
						Movement:      "Squat Clean",
						LoadKG:        workoutprogress.Float64Ptr(80.0),
						LoadBasis:     workoutprogress.StringPtr("total"),
					},
				},
			})
			Expect(ok).To(BeTrue())
			Expect(onlyOneConfirmedPartial.Loads).To(Equal(bothConfirmed.Loads))
		})

		It("ignores stale source_version or non-confirmed performance_records", func() {
			prog, raw := buildProgressJSON(makeRepInterval("interval-1", "Power Clean", 0, 3, 2.0, nil))
			obsRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: raw})
			Expect(ok).To(BeTrue())

			staleRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{
					{
						IntervalID:    "interval-1",
						SourceVersion: "stale-source-version",
						Status:        "confirmed",
						Outcome:       "completed",
						Movement:      "Power Clean",
						Reps:          workoutprogress.IntPtr(30),
						LoadKG:        workoutprogress.Float64Ptr(100.0),
						LoadBasis:     workoutprogress.StringPtr(fatigue.LoadBasisTotal),
					},
					{
						IntervalID:    "interval-1",
						SourceVersion: prog.SourceVersion,
						Status:        "needs_confirmation",
						Outcome:       "completed",
						Movement:      "Power Clean",
						Reps:          workoutprogress.IntPtr(30),
						LoadKG:        workoutprogress.Float64Ptr(100.0),
						LoadBasis:     workoutprogress.StringPtr(fatigue.LoadBasisTotal),
					},
				},
			})
			Expect(ok).To(BeTrue())
			Expect(staleRes.Loads).To(Equal(obsRes.Loads))
			Expect(staleRes.RawLoads).To(Equal(obsRes.RawLoads))
		})
	})

	Context("Load fallback priority chain, basis normalization, and clamping", func() {
		It("uses interval.Load (Priority 2) over normalized_workout (Priority 3) when no confirmed record exists", func() {
			_, defaultRaw := buildProgressJSON(makeRepInterval("interval-1", "Back Squat", 0, 24, 3.0, nil))
			_, loadRaw := buildProgressJSON(makeRepInterval("interval-1", "Back Squat", 0, 24, 3.0, &workoutprogress.Load{
				Value: 225, Unit: "lb", Basis: "total", Status: "pending_confirmation",
			}))

			defaultRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: defaultRaw})
			Expect(ok).To(BeTrue())

			// NormalizedWorkout is intentionally light (20kg); interval.Load (225lb ~102kg) must take Priority 2.
			loadRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON:   loadRaw,
				NormalizedWorkoutJSON: `[{"movement":"Back Squat","weight_kg":20}]`,
			})
			Expect(ok).To(BeTrue())
			Expect(loadRes.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", defaultRes.Loads[fatigue.GroupQuadsSquat]))
		})

		It("uses unambiguous normalized_workout weight_kg (Priority 3) when performance_records and interval.Load are absent", func() {
			_, raw := buildProgressJSON(makeRepInterval("interval-1", "Deadlift", 0, 45, 2.0, nil))

			defaultRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: raw})
			Expect(ok).To(BeTrue())

			nwRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON:   raw,
				NormalizedWorkoutJSON: `[{"movement":"Deadlift","weight_raw":"225/155 lb","weight_kg":102.1}]`,
			})
			Expect(ok).To(BeTrue())
			Expect(nwRes.Loads[fatigue.GroupPosteriorChain]).To(BeNumerically(">", defaultRes.Loads[fatigue.GroupPosteriorChain]))
		})

		It("averages multiple weights for the same movement in normalized_workout", func() {
			_, raw := buildProgressJSON(makeRepInterval("interval-1", "Deadlift", 0, 45, 2.0, nil))

			defaultRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{WorkoutProgressJSON: raw})
			Expect(ok).To(BeTrue())

			multiRes, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON:   raw,
				NormalizedWorkoutJSON: `[{"movement":"Deadlift","weight_kg":100},{"movement":"Deadlift","weight_kg":140}]`,
			})
			Expect(ok).To(BeTrue())

			avg120Res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON:   raw,
				NormalizedWorkoutJSON: `[{"movement":"Deadlift","weight_kg":120}]`,
			})
			Expect(ok).To(BeTrue())

			Expect(multiRes.Loads).To(Equal(avg120Res.Loads))
			Expect(multiRes.Loads[fatigue.GroupPosteriorChain]).To(BeNumerically(">", defaultRes.Loads[fatigue.GroupPosteriorChain]))
		})

		It("clamps extreme load multipliers to [0.65, 1.40]", func() {
			prog, raw := buildProgressJSON(makeRepInterval("interval-1", "Back Squat", 0, 24, 3.0, nil))

			low2, _ := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: prog.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "Back Squat", LoadKG: workoutprogress.Float64Ptr(2.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
				}},
			})
			low5, _ := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: prog.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "Back Squat", LoadKG: workoutprogress.Float64Ptr(5.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
				}},
			})
			high200, _ := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: prog.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "Back Squat", LoadKG: workoutprogress.Float64Ptr(200.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
				}},
			})
			high400, _ := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: prog.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "Back Squat", LoadKG: workoutprogress.Float64Ptr(400.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
				}},
			})

			Expect(low2.Loads).To(Equal(low5.Loads))
			Expect(high200.Loads).To(Equal(high400.Loads))
			Expect(high200.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", low2.Loads[fatigue.GroupQuadsSquat]))
		})

		It("normalizes total vs per_implement basis consistently for single-implement and dual-implement movements", func() {
			wbProg, wbRaw := buildProgressJSON(makeRepInterval("interval-1", "Wallball Shot", 0, 50, 2.0, nil))
			wbTotal, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: wbRaw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: wbProg.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "Wallball Shot", LoadKG: workoutprogress.Float64Ptr(9.1), LoadBasis: workoutprogress.StringPtr("total"),
				}},
			})
			Expect(ok).To(BeTrue())
			wbPerImpl, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: wbRaw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: wbProg.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "Wallball Shot", LoadKG: workoutprogress.Float64Ptr(9.1), LoadBasis: workoutprogress.StringPtr("per_implement"),
				}},
			})
			Expect(ok).To(BeTrue())
			Expect(wbTotal.Loads).To(Equal(wbPerImpl.Loads))

			dbProg, dbRaw := buildProgressJSON(makeRepInterval("interval-1", "DB Box Step-up", 0, 40, 3.0, nil))
			dbPerImpl, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: dbRaw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: dbProg.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "DB Box Step-up", LoadKG: workoutprogress.Float64Ptr(22.7), LoadBasis: workoutprogress.StringPtr("per_implement"),
				}},
			})
			Expect(ok).To(BeTrue())
			dbTotal, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: dbRaw,
				ConfirmedRecords: []db.PerformanceRecord{{
					IntervalID: "interval-1", SourceVersion: dbProg.SourceVersion, Status: "confirmed", Outcome: "completed",
					Movement: "DB Box Step-up", LoadKG: workoutprogress.Float64Ptr(45.4), LoadBasis: workoutprogress.StringPtr("total"),
				}},
			})
			Expect(ok).To(BeTrue())
			Expect(dbTotal.Loads).To(Equal(dbPerImpl.Loads))
		})
	})

	Context("Partial-evidence WOD inclusion and legacy session_score fallback", func() {
		It("computes v3 observation loads even when session_score intensity is null (partial-evidence WOD)", func() {
			_, raw := buildProgressJSON(
				makeRepInterval("interval-1", "Squat Clean", 0, 22, 3.0, nil),
				makeRepInterval("interval-2", "Box Step-up", 70, 23, 3.0, nil),
			)

			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				SessionScoreJSON:    `{"evaluation_version":1,"intensity":null,"movements":{"Squat Clean":{"form":75},"Box Step-up":{"form":91}}}`,
			})
			Expect(ok).To(BeTrue())
			Expect(res.CalculationVersion).To(Equal(3))
			Expect(res.RawLoads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", 0.0))
			Expect(res.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", 30.0))
		})

		It("falls back to legacy v2 session_score when workout_progress is absent or invalid", func() {
			res, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: nil,
				SessionScoreJSON:    `{"intensity":70,"movements":{"Front Squat":{"form":85}}}`,
			})
			Expect(ok).To(BeTrue())
			Expect(res.CalculationVersion).To(Equal(2))
			Expect(res.Loads[fatigue.GroupQuadsSquat]).To(Equal(27.0))
			Expect(res.RawLoads).To(BeEmpty())

			_, ok = fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: []byte(`{invalid-json`),
				SessionScoreJSON:    `{"evaluation_version":1,"intensity":null,"movements":{"Front Squat":{"form":85}}}`,
			})
			Expect(ok).To(BeFalse())
		})
	})

	Context("High-volume jump-rope and Kettlebell scaling regression", func() {
		It("prevents Double-under + Double KB WODs from pegging non-primary muscles and scales confirmed 20kg per_implement loads above 1.0x", func() {
			prog, raw := buildProgressJSON(
				makeRepInterval("du-1", "Double-under", 0, 750, 0.55, nil),
				makeRepInterval("kbs-1", "Double Kettlebell Hang Power Snatch", 420, 25, 2.5, nil),
				makeRepInterval("kbc-1", "Double Kettlebell Hang Power Clean", 490, 25, 2.5, nil),
				makeRepInterval("kbf-1", "Kettlebell Front Rack Squat", 560, 25, 2.2, nil),
			)

			unweighted, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
			})
			Expect(ok).To(BeTrue())

			weighted, ok := fatigue.ComputeSessionMuscleLoadsFromInput(fatigue.SessionLoadInput{
				WorkoutProgressJSON: raw,
				ConfirmedRecords: []db.PerformanceRecord{
					confirmLoadRecord(prog, workoutprogress.Confirmation{
						IntervalID: "du-1", Start: 0, End: 412.5, Reps: workoutprogress.IntPtr(750),
					}),
					confirmLoadRecord(prog, workoutprogress.Confirmation{
						IntervalID: "kbs-1", Start: 420, End: 482.5, Reps: workoutprogress.IntPtr(25),
						Load: &workoutprogress.Load{Value: 20, Unit: "kg", Basis: "per_implement"},
					}),
					confirmLoadRecord(prog, workoutprogress.Confirmation{
						IntervalID: "kbc-1", Start: 490, End: 552.5, Reps: workoutprogress.IntPtr(25),
						Load: &workoutprogress.Load{Value: 20, Unit: "kg", Basis: "per_implement"},
					}),
					confirmLoadRecord(prog, workoutprogress.Confirmation{
						IntervalID: "kbf-1", Start: 560, End: 615.0, Reps: workoutprogress.IntPtr(25),
						Load: &workoutprogress.Load{Value: 20, Unit: "kg", Basis: "per_implement"},
					}),
				},
			})
			Expect(ok).To(BeTrue())
			Expect(weighted.CalculationVersion).To(Equal(3))

			// Primary groups (CardioMetabolic & QuadsSquat) should exceed secondary upper-body/posterior groups.
			Expect(weighted.Loads[fatigue.GroupCardioMetabolic]).To(BeNumerically(">", weighted.Loads[fatigue.GroupShouldersPush]))
			Expect(weighted.Loads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", weighted.Loads[fatigue.GroupShouldersPush]))
			Expect(weighted.Loads[fatigue.GroupShouldersPush]).To(BeNumerically("<", 75.0))
			Expect(weighted.Loads[fatigue.GroupUpperPullGrip]).To(BeNumerically("<", 75.0))
			Expect(weighted.Loads[fatigue.GroupPosteriorChain]).To(BeNumerically("<", 75.0))

			// Confirmed 20kg per_implement (vs RefKg 15kg) must increase raw KB strain over 1.0x unweighted baseline.
			Expect(weighted.RawLoads[fatigue.GroupPosteriorChain]).To(BeNumerically(">", unweighted.RawLoads[fatigue.GroupPosteriorChain]))
			Expect(weighted.RawLoads[fatigue.GroupQuadsSquat]).To(BeNumerically(">", unweighted.RawLoads[fatigue.GroupQuadsSquat]))
		})
	})
})
