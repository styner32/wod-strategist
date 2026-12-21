package activity

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
)

func observationJSON(events ...Observation) db.NullableJSONDocument {
	raw, err := json.Marshal(Observations{DurationSecs: 10, Version: 1, TargetState: "identified", ActivityState: "exercise", Events: events, Unassessed: []Interval{}})
	Expect(err).NotTo(HaveOccurred())
	return raw
}

func cycle(start, end float64) Observation {
	return Observation{Movement: "Air Squat", Unit: "reps", Start: start, End: end, Complete: true, Evidence: "descends and stands"}
}
func source(id uint, start, end float64) db.ChunkAnalysisResult {
	return db.ChunkAnalysisResult{ID: id, ProfileID: 1, SessionID: "s", FilePath: string(rune('a' + id)), Status: "COMPLETED", StartSecs: &start, EndSecs: &end, MediaStartSecs: &start, MediaEndSecs: &end, MovementObservations: observationJSON(cycle(1, 3))}
}

var _ = Describe("Decode", func() {
	It("ignores zero-duration in-window unassessed point timestamps while preserving valid events", func() {
		raw, err := json.Marshal(Observations{
			Version: Version, TargetState: "identified", ActivityState: "exercise",
			Events: []Observation{cycle(40, 42)},
			Unassessed: []Interval{
				{Start: 39.5, End: 39.5, Reason: "unreadable_frame"},
				{Start: 50, End: 52, Reason: "occlusion"},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		doc, err := Decode(raw, 29.5, 79.5)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(Equal([]Observation{cycle(40, 42)}))
		Expect(doc.Unassessed).To(Equal([]Interval{{Start: 50, End: 52, Reason: "occlusion"}}))

		startPointRaw := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "rest",
			"events": [],
			"unassessed": [{"start_secs": 574.53, "end_secs": 574.53, "reason": "unreadable_frame"}]
		}`)
		startDoc, err := Decode(startPointRaw, 574.533333, 624.066667)
		Expect(err).NotTo(HaveOccurred())
		Expect(startDoc.Unassessed).To(BeEmpty())

		endPointRaw := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "rest",
			"events": [],
			"unassessed": [{"start_secs": 826.60, "end_secs": 826.60, "reason": "unreadable_frame"}]
		}`)
		endDoc, err := Decode(endPointRaw, 812.233333, 826.599999)
		Expect(err).NotTo(HaveOccurred())
		Expect(endDoc.Unassessed).To(BeEmpty())

		exerciseOnlyPointRaw := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "exercise",
			"events": [],
			"unassessed": [{"start_secs": 39.5, "end_secs": 39.5, "reason": "unreadable_frame"}]
		}`)
		exerciseDoc, err := Decode(exerciseOnlyPointRaw, 29.5, 79.5)
		Expect(err).NotTo(HaveOccurred())
		Expect(exerciseDoc.Events).To(BeEmpty())
		Expect(exerciseDoc.Unassessed).To(Equal([]Interval{{Start: 29.5, End: 79.5, Reason: "no_countable_evidence"}}))
	})

	It("rejects unassessed entries with missing start_secs or end_secs so omitted bounds never pass as rest", func() {
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{
				name: "missing both bounds with occlusion",
				raw:  `{"target_state":"identified","activity_state":"rest","events":[],"unassessed":[{"reason":"occlusion"}]}`,
			},
			{
				name: "missing both bounds with unreadable_frame",
				raw:  `{"target_state":"identified","activity_state":"rest","events":[],"unassessed":[{"reason":"unreadable_frame"}]}`,
			},
			{
				name: "missing start_secs",
				raw:  `{"target_state":"identified","activity_state":"rest","events":[],"unassessed":[{"end_secs":5,"reason":"occlusion"}]}`,
			},
			{
				name: "missing end_secs",
				raw:  `{"target_state":"identified","activity_state":"rest","events":[],"unassessed":[{"start_secs":1,"reason":"occlusion"}]}`,
			},
		} {
			doc, err := Decode([]byte(tc.raw), 0, 10)
			Expect(err).To(MatchError(ContainSubstring("missing_bounds=true")), tc.name)
			Expect(doc.Unassessed).To(Equal([]Interval{{Start: 0, End: 10, Reason: "invalid_gap"}}), tc.name)
		}
	})

	DescribeTable("reports the offending unassessed interval without accepting its evidence",
		func(start, end float64, reason, expected string) {
			raw, err := json.Marshal(Observations{
				Version: Version, TargetState: "identified", ActivityState: "exercise",
				Events: []Observation{cycle(40, 42)},
				Unassessed: []Interval{
					{Start: 29.5, End: 29.75, Reason: "unreadable_frame"},
					{Start: start, End: end, Reason: reason},
				},
			})
			Expect(err).NotTo(HaveOccurred())

			doc, err := Decode(raw, 29.5, 79.5)
			Expect(err).To(MatchError(ContainSubstring("invalid unassessed interval")))
			Expect(err.Error()).To(ContainSubstring("unassessed[1]"))
			Expect(err.Error()).To(ContainSubstring("window=[29.5,79.5]"))
			Expect(err.Error()).To(ContainSubstring(expected))
			Expect(err.Error()).NotTo(ContainSubstring("private text"))
			Expect(doc.Events).To(BeEmpty())
			Expect(doc.Unassessed).To(Equal([]Interval{{Start: 29.5, End: 79.5, Reason: "invalid_gap"}}))
		},
		Entry("reversed", 39.75, 39.5, "private text", "start_secs=39.75 end_secs=39.5"),
		Entry("before context", 29.4, 29.75, "private text", "start_secs=29.4"),
		Entry("past context", 79.25, 79.6, "private text", "end_secs=79.6"),
		Entry("no reason", 39.5, 39.75, "", "missing_reason=true"),
		Entry("single timestamp target_not_visible", 41.0, 41.0, "target_not_visible", "start_secs=41 end_secs=41"),
		Entry("single timestamp occlusion", 41.0, 41.0, "occlusion", "start_secs=41 end_secs=41"),
		Entry("single timestamp incomplete_cycle", 41.0, 41.0, "incomplete_cycle", "start_secs=41 end_secs=41"),
		Entry("single timestamp outside context", 10.0, 10.0, "unreadable_frame", "start_secs=10 end_secs=10"),
		Entry("single timestamp with no reason", 39.5, 39.5, "", "missing_reason=true"),
		Entry("whitespace reason", 39.5, 39.75, "   ", "missing_reason=true"),
	)
})

var _ = Describe("Movement evidence and accumulation", func() {
	It("assigns a boundary completion once and clips timed activity", func() {
		doc, err := Decode(observationJSON(cycle(8, 10), cycle(11, 13)), 0, 20)
		Expect(err).NotTo(HaveOccurred())
		firstOwned := Own(doc, 0, 10)
		secondOwned := Own(doc, 10, 20)
		Expect(firstOwned.Events).To(HaveLen(1))
		Expect(firstOwned.DurationSecs).To(Equal(10.0))
		Expect(secondOwned.Events).To(HaveLen(1))
		Expect(secondOwned.DurationSecs).To(Equal(10.0))
		timed, err := Decode(observationJSON(Observation{"Run", "seconds", 2, 18, true, "continuous running"}), 0, 20)
		Expect(err).NotTo(HaveOccurred())
		Expect(Own(timed, 0, 10).Events[0].End).To(Equal(10.0))
		Expect(Own(timed, 10, 20).Events[0].Start).To(Equal(10.0))

		walkingLunge, err := Decode(observationJSON(Observation{"Dumbbell Walking Overhead Lunge", "seconds", 1, 14, true, "continuous walking overhead lunge"}), 0, 20)
		Expect(err).NotTo(HaveOccurred())
		Expect(walkingLunge.Events).To(HaveLen(1))
		Expect(walkingLunge.Events[0].Movement).To(Equal("DB Overhead Walking Lunge"))
		Expect(Own(walkingLunge, 0, 10).Events[0].End).To(Equal(10.0))
		Expect(Own(walkingLunge, 10, 20).Events[0].Start).To(Equal(10.0))

		stationaryLunge, err := Decode(observationJSON(Observation{"Dumbbell Overhead Lunge", "reps", 1, 3, true, "in-place overhead lunge"}), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(stationaryLunge.Events).To(HaveLen(1))
		Expect(stationaryLunge.Events[0].Movement).To(Equal("DB Overhead Lunge"))

		bbj, err := Decode(observationJSON(Observation{"Burpee Broad Jump", "reps", 2, 6, true, "burpee and forward broad jump"}), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(bbj.Events).To(HaveLen(1))
		Expect(bbj.Events[0].Movement).To(Equal("Burpee Broad Jump"))
	})
	It("builds clean rest observations via ConfirmedRest", func() {
		rest := ConfirmedRest(10.0)
		Expect(rest.DurationSecs).To(Equal(10.0))
		Expect(rest.Version).To(Equal(Version))
		Expect(rest.TargetState).To(Equal("identified"))
		Expect(rest.ActivityState).To(Equal("rest"))
		Expect(rest.Events).To(BeEmpty())
		Expect(rest.Unassessed).To(BeEmpty())
		Expect(ConfirmedRest(-5).DurationSecs).To(Equal(0.0))
	})
	It("never counts a partial cycle or supplies a default estimate", func() {
		partial := cycle(8, 10)
		partial.Complete = false
		doc, err := Decode(observationJSON(partial), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(BeEmpty())
		Expect(doc.Unassessed).To(HaveLen(1))
		Expect(doc.Unassessed[0].Movement).To(Equal("Air Squat"))
		Expect(doc.Unassessed[0].Reason).To(Equal("incomplete_cycle"))
		row := source(1, 0, 10)
		row.MovementObservations = nil
		row.ObservedSignals = `{"movement":"Air Squat","rep_count":99}`
		summary := Build([]db.ChunkAnalysisResult{row}, nil)
		Expect(summary.Available).To(BeFalse())
		Expect(summary.Movements).To(BeEmpty())
	})
	DescribeTable("rejects unsafe evidence", func(raw string, expectedErrSubstr string) {
		doc, err := Decode([]byte(raw), 0, 10)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(expectedErrSubstr))
		Expect(doc.Events).To(BeEmpty())
	},
		Entry("malformed", "not json", "malformed json"),
		Entry("missing arrays", `{"version":1,"target_state":"identified","activity_state":"exercise"}`, "missing required arrays (events_nil=true, unassessed_nil=true)"),
		Entry("explicit version 0", `{"version":0,"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[]}`, "unsupported version 0"),
		Entry("explicit wrong version", `{"version":2,"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[]}`, "unsupported version 2"),
		Entry("negative interval", `{"version":1,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":-1,"end_secs":2,"complete":true,"evidence":"squat"}],"unassessed":[]}`, "invalid or overlapping event"),
	)
	It("reports invalid Decode interval bounds", func() {
		doc, err := Decode([]byte(`{"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`), 10, 10)
		Expect(err).To(MatchError(ContainSubstring("invalid interval")))
		Expect(doc.Unassessed).To(HaveLen(1))
	})
	It("defaults omitted version to activity.Version", func() {
		doc, err := Decode([]byte(`{"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":1.0,"end_secs":3.0,"complete":true,"evidence":"squat"}],"unassessed":[]}`), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Version).To(Equal(Version))
		Expect(doc.Events).To(HaveLen(1))
		Expect(doc.Events[0].Movement).To(Equal("Air Squat"))
	})
	It("does not count overlapping events, unknown movements or unobservable repetitions", func() {
		_, err := Decode(observationJSON(cycle(1, 4), cycle(3, 6)), 0, 10)
		Expect(err).To(HaveOccurred())
		event := cycle(1, 3)
		event.Movement = "Invented Squat"
		doc, err := Decode(observationJSON(event), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(BeEmpty())
		Expect(doc.Unassessed).NotTo(BeEmpty())
		Expect(doc.Unassessed[0].Movement).To(Equal("Invented Squat"))
		Expect(doc.Unassessed[0].Reason).To(Equal("unsupported_movement_or_unit"))

		doc, err = Decode([]byte(`{"version":1,"target_state":"ambiguous","activity_state":"exercise","events":[{"movement":"Clean & Jerk","unit":"reps","start_secs":1.0,"end_secs":3.0,"complete":true,"evidence":"c&j"}],"unassessed":[]}`), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.TargetState).To(Equal("ambiguous"))
		Expect(doc.Unassessed).NotTo(BeEmpty())
		Expect(doc.Unassessed[0].Reason).To(Equal("unassessable_target_or_activity"))
		Expect(doc.Unassessed[0].Movement).To(Equal("Clean & Jerk"))

		notVisible, err := Decode([]byte(`{"version":1,"target_state":"not_visible","activity_state":"unknown","events":[],"unassessed":[]}`), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(notVisible.TargetState).To(Equal("not_visible"))
		Expect(notVisible.Unassessed).To(HaveLen(1))
		Expect(notVisible.Unassessed[0].Reason).To(Equal("target_not_visible"))

		rowUnclear := source(4, 0, 10)
		rowUnclear.ExerciseType = "Push Jerk"
		rowUnclear.MovementObservations = []byte(`{"version":1,"target_state":"ambiguous","activity_state":"exercise","events":[],"unassessed":[]}`)
		summaryWithEx := Build([]db.ChunkAnalysisResult{rowUnclear}, nil)
		Expect(summaryWithEx.Unassessed).NotTo(BeEmpty())
		Expect(summaryWithEx.Unassessed[0].Movement).To(Equal("Push Jerk"))
	})
	It("builds media-bounded out-of-frame observations via ConfirmedNotVisible", func() {
		row0 := source(1, 0, 10)
		rowA := source(2, 10, 20)
		rowA.ExerciseType = ""
		rowA.MovementObservations = []byte(`{"version":1,"duration_secs":10,"target_state":"not_visible","activity_state":"unknown","events":[],"unassessed":[]}`)
		rowB := source(3, 20, 30)
		rowB.ExerciseType = ""
		rowB.MovementObservations = []byte(`{"version":1,"duration_secs":10,"target_state":"not_visible","activity_state":"unknown","events":[],"unassessed":[]}`)
		rows := []db.ChunkAnalysisResult{row0, rowA, rowB}

		doc0, err := Decode(observationJSON(cycle(2, 5)), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		stored := Build(rows, nil)
		stored.ReviewState = "partial"
		stored.Reviews = []ReviewedChunk{
			{ChunkID: row0.ID, State: "completed", Observations: doc0},
			{ChunkID: rowA.ID, State: "completed", Observations: ConfirmedNotVisible(10, 20, false)},
			{ChunkID: rowB.ID, State: "completed", Observations: ConfirmedNotVisible(20, 30, true)},
		}
		built := Build(rows, &stored)
		Expect(built.Movements).To(HaveLen(1))
		Expect(built.Movements[0].Count).To(Equal(1))
		Expect(built.Unassessed).To(HaveLen(2))
		Expect(built.Unassessed[0].Clock).To(Equal("media"))
		Expect(*built.Unassessed[0].Start).To(Equal(10.0))
		Expect(*built.Unassessed[0].End).To(Equal(20.0))
		Expect(built.Unassessed[0].Reason).To(Equal("target_not_visible"))
		Expect(built.Unassessed[1].Clock).To(Equal("media"))
		Expect(*built.Unassessed[1].Start).To(Equal(20.0))
		Expect(*built.Unassessed[1].End).To(Equal(30.0))
		Expect(built.Unassessed[1].Reason).To(Equal("target_not_visible_sensor_active"))
		Expect(ConfirmedNotVisible(20, 10, false).DurationSecs).To(Equal(0.0))
	})
	It("accepts canonical aliases and plurals for recognized movements", func() {
		rowing := Observation{Movement: "Rowing", Unit: "seconds", Start: 1, End: 9, Complete: true, Evidence: "rowing on machine"}
		doc, err := Decode(observationJSON(rowing), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(HaveLen(1))
		Expect(doc.Events[0].Movement).To(Equal("Row"))

		dus := Observation{Movement: "Double Unders", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "jump rope double unders"}
		doc, err = Decode(observationJSON(dus), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(HaveLen(1))
		Expect(doc.Events[0].Movement).To(Equal("Double-under"))

		deadlifts := Observation{Movement: "Deadlifts", Unit: "reps", Start: 5, End: 8, Complete: true, Evidence: "deadlift rep"}
		doc, err = Decode(observationJSON(deadlifts), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(HaveLen(1))
		Expect(doc.Events[0].Movement).To(Equal("Deadlift"))

		dbStepOver := Observation{Movement: "Dumbbell Box Step-Over", Unit: "reps", Start: 1, End: 4, Complete: true, Evidence: "steps up and over box holding dumbbells"}
		sandbagStepOver := Observation{Movement: "Sandbag Box Step-over", Unit: "reps", Start: 5, End: 9, Complete: true, Evidence: "steps over box with sandbag"}
		doc, err = Decode(observationJSON(dbStepOver, sandbagStepOver), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Unassessed).To(BeEmpty())
		Expect(doc.Events).To(HaveLen(2))
		Expect(doc.Events[0].Movement).To(Equal("DB Box Step-over"))
		Expect(doc.Events[1].Movement).To(Equal("Sandbag Box Step-over"))
	})
	It("preserves unspecified variants as gaps instead of counting a specific subtype", func() {
		for _, raw := range []string{"Snatch", "Muscle-up", "Dips", "Squats", "Press", "Jump Rope"} {
			event := cycle(1, 3)
			event.Movement = raw
			row := source(1, 0, 10)
			row.MovementObservations = observationJSON(event)
			summary := Build([]db.ChunkAnalysisResult{row}, nil)
			Expect(summary.Movements).To(BeEmpty(), raw)
			Expect(summary.Unassessed).To(HaveLen(1), raw)
			Expect(summary.Unassessed[0].Movement).To(Equal(raw))
			Expect(summary.Unassessed[0].Reason).To(Equal("unsupported_movement_or_unit"))
		}
	})
	It("deduplicates retries and includes observations older than the coaching window", func() {
		first, last := source(1, 0, 10), source(2, 70, 80)
		duplicate := first
		duplicate.ID = 3
		summary := Build([]db.ChunkAnalysisResult{last, duplicate, first}, nil)
		Expect(summary.Movements).To(HaveLen(1))
		Expect(summary.Movements[0].Count).To(Equal(2))
		Expect(summary.Unassessed).To(HaveLen(1))
		Expect(summary.SourceVersion).To(Equal(Build([]db.ChunkAnalysisResult{first, last}, nil).SourceVersion))
	})
	It("keeps distinct variants and multiple movements in one chunk", func() {
		a, b := cycle(1, 3), cycle(4, 6)
		a.Movement = "Power Clean"
		b.Movement = "Squat Clean"
		row := source(1, 0, 10)
		row.MovementObservations = observationJSON(a, b)
		summary := Build([]db.ChunkAnalysisResult{row}, nil)
		Expect(summary.Movements).To(HaveLen(2))
	})
	It("replaces provisional counts and ignores reviews of superseded sources", func() {
		row := source(1, 0, 10)
		rows := []db.ChunkAnalysisResult{row}
		stored := Build(rows, nil)
		doc, err := Decode(observationJSON(cycle(1, 3), cycle(4, 6)), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		stored.ReviewState = "completed"
		stored.Reviews = []ReviewedChunk{{row.ID, "completed", doc}}
		Expect(Build(rows, &stored).Movements[0].Count).To(Equal(2))
		Expect(Build(rows, &stored).Movements[0].Count).To(Equal(2))
		rows[0].MovementObservations = observationJSON(cycle(2, 4))
		Expect(Build(rows, &stored).ReviewState).To(Equal("provisional"))
		Expect(Build(rows, &stored).Movements[0].Count).To(Equal(1))
	})
	It("does not count conflicting sources or bridge capture downtime", func() {
		first, second := source(1, 0, 10), source(2, 9, 20)
		Expect(Build([]db.ChunkAnalysisResult{first, second}, nil).Movements).To(BeEmpty())
		start := 11.0
		second.StartSecs = &start
		media := 10.0
		second.MediaStartSecs = &media
		Expect(Adjacent(first, second)).To(BeFalse())
	})
	It("recovers unassessed intervals whose movement is now recognized in the canonical catalog", func() {
		rawJSON := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "exercise",
			"events": [],
			"unassessed": [
				{"start_secs": 1.5, "end_secs": 4.8, "reason": "unsupported_movement_or_unit", "movement": "Hang Power Clean"},
				{"start_secs": 5.5, "end_secs": 8.0, "reason": "unsupported_movement_or_unit", "movement": "Hang Power Clean"}
			]
		}`)
		doc, err := Decode(rawJSON, 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(HaveLen(2))
		Expect(doc.Events[0].Movement).To(Equal("Hang Power Clean"))
		Expect(doc.Events[1].Movement).To(Equal("Hang Power Clean"))
		Expect(doc.Unassessed).To(BeEmpty())
	})

	It("clamps small IEEE-754 and 2-decimal frame-grid rounding drift at window boundaries while rejecting out-of-tolerance or negative bounds", func() {
		// WOD Row 2-decimal frame-grid rounding at winStart (574.5333333333328 -> 574.53).
		wodWinStart, wodWinEnd := 574.5333333333328, 624.066666666666
		wodDoc, err := Decode(
			observationJSON(Observation{
				Movement: "Row",
				Unit:     "seconds",
				Start:    574.53,
				End:      615.03,
				Complete: true,
				Evidence: "continuous rowing",
			}),
			wodWinStart,
			wodWinEnd,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(wodDoc.Events).To(HaveLen(1))
		Expect(wodDoc.Events[0].Start).To(Equal(wodWinStart))
		Expect(wodDoc.Events[0].End).To(Equal(615.03))
		owned := Own(wodDoc, 584.4333333333328, 614.1333333333328)
		Expect(owned.Events).To(HaveLen(1))
		Expect(owned.Events[0].Start).To(Equal(584.4333333333328))
		Expect(owned.Events[0].End).To(Equal(614.1333333333328))

		// WARMUP IEEE-754 drift at winStart (138.70000000000002 -> 138.70).
		warmupWinStart, warmupWinEnd := 138.70000000000002, 188.20000000000005
		warmupDoc, err := Decode(
			observationJSON(Observation{
				Movement: "Air Squat",
				Unit:     "reps",
				Start:    138.70,
				End:      141.00,
				Complete: true,
				Evidence: "squat cycle",
			}),
			warmupWinStart,
			warmupWinEnd,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(warmupDoc.Events).To(HaveLen(1))
		Expect(warmupDoc.Events[0].Start).To(Equal(warmupWinStart))

		// WOD & WARMUP last-window IEEE-754 drift at winEnd on unassessed intervals.
		wodLastRaw := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "rest",
			"events": [],
			"unassessed": [{"start_secs": 825.73, "end_secs": 826.6, "reason": "target_out_of_frame"}]
		}`)
		wodLastEnd := 826.5999999999989
		wodLastDoc, err := Decode(wodLastRaw, 812.2333333333322, wodLastEnd)
		Expect(err).NotTo(HaveOccurred())
		Expect(wodLastDoc.Unassessed).To(HaveLen(1))
		Expect(wodLastDoc.Unassessed[0].End).To(Equal(wodLastEnd))

		warmupLastRaw := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "exercise",
			"events": [],
			"unassessed": [{"start_secs": 1059.85, "end_secs": 1061.0, "reason": "target_not_visible"}]
		}`)
		warmupLastEnd := 1060.9999999999984
		warmupLastDoc, err := Decode(warmupLastRaw, 1040.0999999999983, warmupLastEnd)
		Expect(err).NotTo(HaveOccurred())
		Expect(warmupLastDoc.Unassessed).To(HaveLen(1))
		Expect(warmupLastDoc.Unassessed[0].End).To(Equal(warmupLastEnd))

		// Reject out-of-tolerance drift and negative timestamps.
		_, err = Decode(observationJSON(Observation{Movement: "Air Squat", Unit: "reps", Start: 138.70 - 0.1, End: 141.0, Complete: true, Evidence: "out of tolerance start"}), 138.70, 188.20)
		Expect(err).To(HaveOccurred())
		_, err = Decode(observationJSON(Observation{Movement: "Air Squat", Unit: "reps", Start: 185.0, End: 188.20 + 0.1, Complete: true, Evidence: "out of tolerance end"}), 138.70, 188.20)
		Expect(err).To(HaveOccurred())
		_, err = Decode(observationJSON(Observation{Movement: "Air Squat", Unit: "reps", Start: -0.01, End: 2.0, Complete: true, Evidence: "negative start"}), 0, 10)
		Expect(err).To(HaveOccurred())
		_, err = Decode([]byte(`{"version":1,"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[{"start_secs":185.0,"end_secs":188.30,"reason":"target_not_visible"}]}`), 138.70, 188.20)
		Expect(err).To(HaveOccurred())
	})

	DescribeTable("keeps observations with the wrong unit unassessed", func(movement, unit string, complete bool) {
		event := Observation{Movement: movement, Unit: unit, Start: 1, End: 4, Complete: complete, Evidence: "visible movement"}
		doc, err := Decode(observationJSON(event), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Events).To(BeEmpty())
		Expect(doc.Unassessed).To(ConsistOf(Interval{Start: 1, End: 4, Movement: movement, Reason: "unit_mismatch"}))
	},
		Entry("incomplete Bar-Facing Burpee in seconds", "Bar-Facing Burpee", "seconds", false),
		Entry("completed Burpee Over Bar in seconds", "Burpee Over Bar", "seconds", true),
		Entry("run in repetitions", "Run", "reps", true),
	)

	It("counts Bar-Facing Burpee and Burpee Over Bar repetitions cleanly", func() {
		doc, err := Decode(
			observationJSON(
				Observation{Movement: "Bar-Facing Burpee", Unit: "reps", Start: 1, End: 4, Complete: true, Evidence: "burpee facing bar and jump over"},
				Observation{Movement: "Lateral Burpees Over Bar", Unit: "reps", Start: 5, End: 8, Complete: true, Evidence: "lateral burpee over barbell"},
			),
			0,
			10,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Unassessed).To(BeEmpty())
		Expect(doc.Events).To(HaveLen(2))
		Expect(doc.Events[0].Movement).To(Equal("Bar-Facing Burpee"))
		Expect(doc.Events[1].Movement).To(Equal("Burpee Over Bar"))
	})

	It("accepts boundary-truncated continuous seconds observations when complete is false and clips cleanly via Own", func() {
		partialRow := Observation{
			Movement: "Row",
			Unit:     "seconds",
			Start:    0,
			End:      20,
			Complete: false,
			Evidence: "continuous rowing across chunk boundary",
		}
		doc, err := Decode(observationJSON(partialRow), 0, 20)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Unassessed).To(BeEmpty())
		Expect(doc.Events).To(HaveLen(1))
		Expect(doc.Events[0].Complete).To(BeTrue())

		first := Own(doc, 0, 10)
		second := Own(doc, 10, 20)
		Expect(first.Events).To(HaveLen(1))
		Expect(first.Events[0].Start).To(Equal(0.0))
		Expect(first.Events[0].End).To(Equal(10.0))
		Expect(second.Events).To(HaveLen(1))
		Expect(second.Events[0].Start).To(Equal(10.0))
		Expect(second.Events[0].End).To(Equal(20.0))

		// Verify reps with complete=false still records incomplete_cycle.
		partialRep := Observation{
			Movement: "Air Squat",
			Unit:     "reps",
			Start:    8,
			End:      10,
			Complete: false,
			Evidence: "descended without standing",
		}
		repDoc, err := Decode(observationJSON(partialRep), 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(repDoc.Events).To(BeEmpty())
		Expect(repDoc.Unassessed).To(HaveLen(1))
		Expect(repDoc.Unassessed[0].Reason).To(Equal("incomplete_cycle"))
	})

	It("aligns and validates unsupported_movement_or_unit intervals before promoting them", func() {
		winStart, winEnd := 138.70000000000002, 188.20
		driftRaw := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "exercise",
			"events": [],
			"unassessed": [{"start_secs": 138.70, "end_secs": 141.0, "reason": "unsupported_movement_or_unit", "movement": "Hang Power Clean"}]
		}`)
		doc, err := Decode(driftRaw, winStart, winEnd)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Unassessed).To(BeEmpty())
		Expect(doc.Events).To(HaveLen(1))
		Expect(doc.Events[0].Movement).To(Equal("Hang Power Clean"))
		Expect(doc.Events[0].Start).To(Equal(winStart))

		outOfToleranceRaw := []byte(`{
			"version": 1,
			"target_state": "identified",
			"activity_state": "exercise",
			"events": [],
			"unassessed": [{"start_secs": 138.60, "end_secs": 141.0, "reason": "unsupported_movement_or_unit", "movement": "Hang Power Clean"}]
		}`)
		_, err = Decode(outOfToleranceRaw, 138.70, winEnd)
		Expect(err).To(HaveOccurred())
	})

	Describe("Phase 2: media-clock boundary repetition deduplication", func() {
		makeReviewedDoc := func(events ...Observation) Observations {
			return Observations{
				Version:       Version,
				DurationSecs:  10,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events:        events,
				Unassessed:    []Interval{},
			}
		}

		It("deduplicates overlapping media-clock reps of the same movement across adjacent reviewed chunks", func() {
			row1 := source(1, 380, 390)
			row2 := source(2, 390, 400)
			row3 := source(3, 400, 410)
			rows := []db.ChunkAnalysisResult{row1, row2, row3}

			stored := Build(rows, nil)
			stored.ReviewState = "completed"
			stored.Reviews = []ReviewedChunk{
				{
					ChunkID: row1.ID,
					State:   "completed",
					Observations: makeReviewedDoc(
						Observation{Movement: "Deadlift", Unit: "reps", Start: 389.0, End: 390.0, Complete: true, Evidence: "boundary rep in chunk 1"},
					),
				},
				{
					ChunkID: row2.ID,
					State:   "completed",
					Observations: makeReviewedDoc(
						Observation{Movement: "Deadlift", Unit: "reps", Start: 389.0, End: 390.2, Complete: true, Evidence: "duplicate boundary rep seen in chunk 2"},
						Observation{Movement: "Deadlift", Unit: "reps", Start: 392.0, End: 394.0, Complete: true, Evidence: "distinct mid-chunk rep"},
						Observation{Movement: "Deadlift", Unit: "reps", Start: 398.5, End: 400.0, Complete: true, Evidence: "trailing boundary rep in chunk 2"},
					),
				},
				{
					ChunkID: row3.ID,
					State:   "completed",
					Observations: makeReviewedDoc(
						Observation{Movement: "Deadlift", Unit: "reps", Start: 399.0, End: 400.5, Complete: true, Evidence: "duplicate trailing boundary rep in chunk 3"},
					),
				},
			}

			built := Build(rows, &stored)
			Expect(built.Movements).To(HaveLen(1))
			Expect(built.Movements[0].Movement).To(Equal("Deadlift"))
			Expect(built.Movements[0].Count).To(Equal(3))
		})

		It("preserves touching or barely-overlapping distinct media-clock reps and never deduplicates chunk-local provisional events", func() {
			// Subcase A: touching reps and minor <=10% boundary timestamp jitter stay distinct.
			row1 := source(1, 380, 390)
			row2 := source(2, 390, 400)
			rows := []db.ChunkAnalysisResult{row1, row2}

			stored := Build(rows, nil)
			stored.ReviewState = "completed"
			stored.Reviews = []ReviewedChunk{
				{
					ChunkID: row1.ID,
					State:   "completed",
					Observations: makeReviewedDoc(
						Observation{Movement: "Deadlift", Unit: "reps", Start: 385.5, End: 387.5, Complete: true, Evidence: "rep 1"},
						Observation{Movement: "Deadlift", Unit: "reps", Start: 387.5, End: 389.8, Complete: true, Evidence: "touching rep 2"},
					),
				},
				{
					ChunkID: row2.ID,
					State:   "completed",
					Observations: makeReviewedDoc(
						Observation{Movement: "Deadlift", Unit: "reps", Start: 389.6, End: 391.6, Complete: true, Evidence: "distinct rep 3 with minor boundary jitter"},
						Observation{Movement: "Deadlift", Unit: "reps", Start: 391.6, End: 393.6, Complete: true, Evidence: "touching rep 4"},
					),
				},
			}

			built := Build(rows, &stored)
			Expect(built.Movements).To(HaveLen(1))
			Expect(built.Movements[0].Movement).To(Equal("Deadlift"))
			Expect(built.Movements[0].Count).To(Equal(4))

			// Subcase B: provisional (clock == "chunk") events with identical chunk-local timestamps must never deduplicate.
			provA := source(10, 0, 10)
			provB := source(11, 10, 20)
			provisional := Build([]db.ChunkAnalysisResult{provA, provB}, nil)
			Expect(provisional.Movements).To(HaveLen(1))
			Expect(provisional.Movements[0].Movement).To(Equal("Air Squat"))
			Expect(provisional.Movements[0].Count).To(Equal(2))

			// Subcase C: different movements overlapping in media clock are both preserved.
			storedDiff := Build(rows, nil)
			storedDiff.ReviewState = "completed"
			storedDiff.Reviews = []ReviewedChunk{
				{
					ChunkID: row1.ID,
					State:   "completed",
					Observations: makeReviewedDoc(
						Observation{Movement: "Deadlift", Unit: "reps", Start: 388.5, End: 390.0, Complete: true, Evidence: "last deadlift"},
					),
				},
				{
					ChunkID: row2.ID,
					State:   "completed",
					Observations: makeReviewedDoc(
						Observation{Movement: "Handstand Push-up", Unit: "reps", Start: 388.8, End: 390.2, Complete: true, Evidence: "quick transition HSPU"},
					),
				},
			}

			builtDiff := Build(rows, &storedDiff)
			Expect(builtDiff.Movements).To(ConsistOf(
				Total{Movement: "Deadlift", Unit: "reps", Count: 1},
				Total{Movement: "Handstand Push-up", Unit: "reps", Count: 1},
			))
		})
	})
})
