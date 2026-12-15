package workoutprogress

import (
	"encoding/json"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"time"
)

func cleanCycle(start, end float64) activity.Observation {
	return activity.Observation{Movement: "Power Clean", Unit: "reps", Start: start, End: end, Complete: true, Evidence: "bar moves from floor to front rack"}
}
func exercise(start, end float64, events ...activity.Observation) Interval {
	return Interval{Start: start, End: end, Activity: "exercise", Movement: "Power Clean", ObservationRefs: []string{"segment-1"}, RepEvents: events}
}

var _ = Describe("ObservedTotals", func() {
	It("combines repeated sets and counts only observed time for timed movements", func() {
		progress := Build([]Interval{
			exercise(0, 5, cleanCycle(1, 3)),
			{Start: 5, End: 10, Activity: "rest"},
			{
				Start: 10, End: 30, Activity: "exercise", Movement: "Row",
				RepEvents: []activity.Observation{
					{Movement: "Row", Unit: "seconds", Start: 11, End: 17.5, Complete: true, Evidence: "pulls"},
					{Movement: "Row", Unit: "seconds", Start: 20, End: 26, Complete: true, Evidence: "pulls"},
				},
			},
			exercise(30, 35, cleanCycle(31, 33)),
		}, nil, "video")
		totals, complete := progress.ObservedTotals(0, 35)
		Expect(complete).To(BeTrue())
		Expect(totals).To(Equal([]activity.Total{
			{Movement: "Power Clean", Unit: "reps", Count: 2},
			{Movement: "Row", Unit: "seconds", Seconds: 12.5},
		}))
	})

	It("owns reps by completion, clips timed work and ignores gaps outside the WOD", func() {
		progress := Build([]Interval{
			exercise(0, 10, cleanCycle(1, 3), cleanCycle(4, 6)),
			{
				Start: 10, End: 30, Activity: "exercise", Movement: "Row",
				RepEvents: []activity.Observation{
					{Movement: "Row", Unit: "seconds", Start: 11, End: 28, Complete: true, Evidence: "pulls"},
				},
			},
			exercise(30, 35, cleanCycle(31, 33)),
		}, []Gap{{Clock: "media", Start: 35, End: 40, Reason: "out_of_frame"}}, "video")
		totals, complete := progress.ObservedTotals(3, 20)
		Expect(complete).To(BeTrue())
		Expect(totals).To(Equal([]activity.Total{
			{Movement: "Power Clean", Unit: "reps", Count: 1},
			{Movement: "Row", Unit: "seconds", Seconds: 9},
		}))
	})

	DescribeTable("retains observations but prevents incomplete totals from replacing a review",
		func(other Interval) {
			progress := Build([]Interval{exercise(0, 5, cleanCycle(1, 3)), other}, nil, "video")
			totals, complete := progress.ObservedTotals(0, 10)
			Expect(complete).To(BeFalse())
			Expect(totals).To(Equal([]activity.Total{{Movement: "Power Clean", Unit: "reps", Count: 1}}))
		},
		Entry("no counted events", exercise(5, 10)),
		Entry("unidentified activity", Interval{Start: 5, End: 10, Activity: "unknown"}),
	)
})

var _ = Describe("Independent workout progress", func() {
	It("preserves reappearing movement, load change and clock mapping without inventing rest", func() {
		first := exercise(10, 20, cleanCycle(11, 13))
		first.Load = &Load{Value: 135, Unit: "lb", Basis: "total"}
		second := exercise(30, 45, cleanCycle(31, 33))
		second.Load = &Load{Value: 155, Unit: "lb", Basis: "total"}
		captureStart, captureEnd := 50.0, 65.0
		second.CaptureStart = &captureStart
		second.CaptureEnd = &captureEnd
		p := Build([]Interval{second, first}, []Gap{{Start: 20, End: 30, Clock: "media", Reason: "camera_gap"}}, "video-v1")
		Expect(p.Intervals).To(HaveLen(2))
		Expect(p.Unassessed).To(HaveLen(1))
		Expect(p.Intervals[0].Load.Status).To(Equal("pending_confirmation"))
		Expect(p.Intervals[1].Load.Value).To(Equal(155.0))
		Expect(*p.Intervals[1].CaptureStart).To(Equal(50.0))
		Expect(p.Intervals[0].RepEvents).To(HaveLen(1))
		raw, err := json.Marshal(p)
		Expect(err).NotTo(HaveOccurred())
		decoded, err := Decode(raw)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded).To(Equal(p))
	})
	It("owns a cycle once at its completion boundary and records incomplete evidence", func() {
		partial := cleanCycle(15, 18)
		partial.Complete = false
		p := Build([]Interval{exercise(0, 10, cleanCycle(8, 10)), exercise(10, 20, cleanCycle(8, 10), cleanCycle(12, 14), partial)}, nil, "video")
		Expect(p.Intervals[0].RepEvents).To(HaveLen(1))
		Expect(p.Intervals[1].RepEvents).To(HaveLen(1))
		Expect(p.Unassessed).To(ContainElement(Gap{Start: 15, End: 18, Clock: "media", Reason: "incomplete_cycle", Movement: "Power Clean"}))
	})
	It("withholds overlapping evidence while preserving qualitative unknown movement", func() {
		unknown := exercise(20, 30, cleanCycle(21, 23))
		unknown.Movement = "Uncatalogued mobility"
		unknown.RepEvents[0].Movement = unknown.Movement
		unknown.ROMObservations = []Observation{{Start: 20, End: 30, Evidence: "controlled depth increases"}}
		p := Build([]Interval{exercise(0, 10, cleanCycle(2, 6)), exercise(5, 15, cleanCycle(6, 8)), unknown}, nil, "video")
		Expect(p.Intervals).To(HaveLen(2))
		Expect(p.Intervals[0].RepEvents).To(BeEmpty())
		Expect(p.Intervals[1].Movement).To(Equal("Uncatalogued mobility"))
		Expect(p.Intervals[1].ROMObservations).To(HaveLen(1))
		Expect(p.Intervals[1].RepEvents).To(BeEmpty())
	})
	It("does not mutate original observations or include assessment text in its source", func() {
		input := []Interval{exercise(10, 20, cleanCycle(11, 13))}
		input[0].Load = &Load{Value: 135, Unit: "lb", Basis: "total"}
		before, _ := json.Marshal(input)
		p := Build(input, nil, "same-video")
		after, _ := json.Marshal(input)
		Expect(after).To(Equal(before))
		Expect(Build(input, nil, "same-video").SourceVersion).To(Equal(p.SourceVersion))
		p.Intervals[0].RepEvents[0].Evidence = "changed"
		Expect(input[0].RepEvents[0].Evidence).To(Equal("bar moves from floor to front rack"))
		Expect(Build(input, nil, "different-video").SourceVersion).NotTo(Equal(p.SourceVersion))
	})
	It("does not accept repetitions during claimed rest or malformed stored progress", func() {
		in := exercise(0, 10, cleanCycle(1, 3))
		in.Activity = "rest"
		p := Build([]Interval{in}, nil, "video")
		Expect(p.Intervals[0].Activity).To(Equal("unknown"))
		Expect(p.Intervals[0].RepEvents).To(BeEmpty())
		for _, raw := range []string{`null`, `{}`, `{"version":2,"clock":"media","source_version":"v","intervals":[],"unassessed":[]}`} {
			_, err := Decode([]byte(raw))
			Expect(err).To(HaveOccurred())
		}
	})
})

var _ = Describe("Confirmed performance benchmark math", func() {
	It("reports observed rest and before/after cycle duration without physiological recovery estimates", func() {
		p := Build([]Interval{exercise(0, 20, cleanCycle(1, 3), cleanCycle(6, 8), cleanCycle(12, 14)), {Start: 20, End: 40, Activity: "rest", ObservationRefs: []string{"rest"}}, exercise(40, 60, cleanCycle(44, 47), cleanCycle(49, 52))}, nil, "video")
		before, _ := json.Marshal(p)
		input := Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(5), Measurement: "window", Technique: "singles"}
		r, err := Confirm(p, input)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Outcome).To(Equal("completed"))
		Expect(r.RestComparisons).To(HaveLen(1))
		rest := r.RestComparisons[0]
		Expect(rest.RestStart).To(Equal(20.0))
		Expect(rest.RestEnd).To(Equal(40.0))
		Expect(*rest.RestElapsedSeconds).To(Equal(20.0))
		Expect(*rest.BeforeMedianCycleSeconds).To(Equal(2.0))
		Expect(*rest.AfterMedianCycleSeconds).To(Equal(3.0))
		Expect(*rest.CycleChangePercent).To(Equal(50.0))
		envelope, err := json.Marshal(map[string]any{"version": p.Version, "clock": p.Clock, "interval_id": input.IntervalID, "start_secs": input.Start, "end_secs": input.End, "source_version": p.SourceVersion, "intervals": p.Intervals, "unassessed": p.Unassessed})
		Expect(err).NotTo(HaveOccurred())
		Expect(RestComparisonsFromCandidate(envelope, r)).To(Equal(r.RestComparisons))
		r.Reps = IntPtr(6)
		mismatch := RestComparisonsFromCandidate(envelope, r)
		Expect(mismatch).To(HaveLen(1))
		Expect(*mismatch[0].RestElapsedSeconds).To(Equal(20.0))
		Expect(mismatch[0].BeforeMedianCycleSeconds).To(BeNil())
		Expect(mismatch[0].AfterMedianCycleSeconds).To(BeNil())
		Expect(mismatch[0].CycleChangePercent).To(BeNil())
		r.Measurement = "set"
		Expect(RestComparisonsFromCandidate(envelope, r)).To(BeEmpty())
		r.Measurement = "window"
		r.SourceVersion = "different-source"
		Expect(RestComparisonsFromCandidate(envelope, r)).To(BeEmpty())
		after, _ := json.Marshal(p)
		Expect(after).To(Equal(before))
	})
	It("keeps uncertain post-rest cycle changes null while preserving verified rest elapsed", func() {
		p := Build([]Interval{exercise(0, 20, cleanCycle(1, 3)), {Start: 20, End: 40, Activity: "rest", ObservationRefs: []string{"rest"}}, exercise(40, 60, cleanCycle(44, 47))}, nil, "video")
		input := Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(2), Measurement: "window", Technique: "singles"}
		for i := range p.Intervals {
			start, end := float64(i*40), float64((i+1)*40)
			p.Intervals[i].CaptureStart = &start
			p.Intervals[i].CaptureEnd = &end
		}
		r, err := Confirm(p, input)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.RestComparisons).To(HaveLen(1))
		Expect(*r.RestComparisons[0].RestElapsedSeconds).To(Equal(40.0))
		Expect(r.RestComparisons[0].CycleChangePercent).To(BeNil())
		Expect(r.RestComparisons[0].BeforeMedianCycleSeconds).To(BeNil())
		for i := range p.Intervals {
			p.Intervals[i].CaptureStart = nil
			p.Intervals[i].CaptureEnd = nil
		}
		p.Unassessed = append(p.Unassessed, Gap{Start: 45, End: 46, Clock: "media", Reason: "incomplete_cycle"})
		r, err = Confirm(p, input)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.RestComparisons[0].CycleChangePercent).To(BeNil())
		Expect(*r.RestComparisons[0].RestElapsedSeconds).To(Equal(20.0))
	})
	It("confirms a real 60-second repeated-movement window including observed rest", func() {
		p := Build([]Interval{exercise(0, 20, cleanCycle(1, 3), cleanCycle(6, 8), cleanCycle(12, 14)), {Start: 20, End: 40, Activity: "rest", ObservationRefs: []string{"rest"}}, exercise(40, 60, cleanCycle(44, 46), cleanCycle(49, 51))}, nil, "video")
		input := Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(5), Load: &Load{Value: 135, Unit: "lb", Basis: "total"}, Measurement: "window", Technique: "singles"}
		r, err := Confirm(p, input)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ElapsedSeconds).To(Equal(60.0))
		Expect(*r.RepsPerMinute).To(Equal(5.0))
		Expect(*r.RateBasis).To(Equal("actual_60_second_window"))
		Expect(*r.MedianCycleSeconds).To(Equal(2.0))
		start, end, ok := WindowBounds(p, p.Intervals[0].ID)
		Expect(ok).To(BeTrue())
		Expect(start).To(Equal(0.0))
		Expect(end).To(Equal(60.0))
		input.Measurement = "set"
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		input.Measurement = "window"
		input.Reps = IntPtr(6)
		r, err = Confirm(p, input)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.MedianCycleSeconds).To(BeNil())
	})
	It("rejects cross-window unknown activity, other movement, coverage holes and load changes", func() {
		base := []Interval{exercise(0, 20, cleanCycle(1, 3)), {Start: 20, End: 40, Activity: "rest", ObservationRefs: []string{"rest"}}, exercise(40, 60, cleanCycle(44, 46))}
		p := Build(base, nil, "video")
		input := Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(2), Measurement: "window", Technique: "singles"}
		p.Intervals[1].Activity = "unknown"
		_, err := Confirm(p, input)
		Expect(err).To(HaveOccurred())
		p = Build(base, nil, "video")
		p.Intervals[2].Movement = "Double-under"
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		p = Build(base, nil, "video")
		p.Intervals[1].End = 35
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		p = Build(base, nil, "video")
		p.Unassessed = append(p.Unassessed, Gap{Start: 25, End: 35, Clock: "media", Reason: "not_visible"})
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		p = Build(base, nil, "video")
		p.Intervals[0].Load = &Load{Value: 135, Unit: "lb", Basis: "total"}
		p.Intervals[2].Load = &Load{Value: 155, Unit: "lb", Basis: "total"}
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
	})
	It("requires contiguous capture mapping across repeated exercise and observed rest", func() {
		p := Build([]Interval{exercise(0, 20, cleanCycle(1, 3)), {Start: 20, End: 40, Activity: "rest", ObservationRefs: []string{"rest"}}, exercise(40, 60, cleanCycle(44, 46))}, nil, "video")
		for i := range p.Intervals {
			a, b := float64(i*40), float64((i+1)*40)
			p.Intervals[i].CaptureStart = &a
			p.Intervals[i].CaptureEnd = &b
		}
		input := Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(2), Measurement: "window", Technique: "singles"}
		r, err := Confirm(p, input)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ElapsedSeconds).To(Equal(120.0))
		Expect(*r.RepsPerMinute).To(Equal(1.0))
		Expect(r.MedianCycleSeconds).To(BeNil())
		input.End = 50
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		input.End = 60
		p.Intervals[2].CaptureStart = nil
		p.Intervals[2].CaptureEnd = nil
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		start, end := 81.0, 121.0
		p.Intervals[2].CaptureStart = &start
		p.Intervals[2].CaptureEnd = &end
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
	})
	It("withholds a subwindow whose rounded clock endpoints cannot establish positive elapsed", func() {
		p := Build([]Interval{exercise(0, 20, cleanCycle(1, 3))}, nil, "video")
		start, end := 0.0, 19.995
		p.Intervals[0].CaptureStart = &start
		p.Intervals[0].CaptureEnd = &end
		_, err := Confirm(p, Confirmation{IntervalID: p.Intervals[0].ID, Start: 19.999, End: 20, Reps: IntPtr(1), Measurement: "window", Technique: "singles"})
		Expect(err).To(HaveOccurred())
	})
	It("distinguishes a true 60-second window from normalized rate and preserves load", func() {
		p := Build([]Interval{exercise(0, 60, cleanCycle(1, 3), cleanCycle(5, 9), cleanCycle(12, 18))}, nil, "video")
		r, err := Confirm(p, Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(3), Load: &Load{Value: 135, Unit: "lb", Basis: "total"}, Measurement: "window", Technique: "singles"})
		Expect(err).NotTo(HaveOccurred())
		Expect(*r.RepsPerMinute).To(Equal(3.0))
		Expect(*r.RateBasis).To(Equal("actual_60_second_window"))
		Expect(*r.LoadKG).To(Equal(61.2))
		Expect(r.Load.Value).To(Equal(135.0))
		Expect(*r.MedianCycleSeconds).To(Equal(4.0))
		r, err = Confirm(p, Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 30, Reps: IntPtr(3), Load: nil, Measurement: "set", Technique: "singles"})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Load).To(BeNil())
		Expect(*r.RepsPerMinute).To(Equal(6.0))
		Expect(*r.RateBasis).To(Equal("normalized_per_minute"))
	})
	It("withholds median speed when manual count differs and rejects unavailable windows", func() {
		p := Build([]Interval{exercise(0, 60, cleanCycle(1, 3))}, nil, "video")
		r, err := Confirm(p, Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(5), Measurement: "window", Technique: "unspecified"})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.MedianCycleSeconds).To(BeNil())
		p.Unassessed = append(p.Unassessed, Gap{Start: 10, End: 20, Clock: "media", Reason: "camera_gap"})
		_, err = Confirm(p, Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(5), Measurement: "window", Technique: "unspecified"})
		Expect(err).To(HaveOccurred())
		_, err = Confirm(p, Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 61, Reps: IntPtr(5), Measurement: "window", Technique: "singles"})
		Expect(err).To(HaveOccurred())
	})
	It("never normalizes away recording pauses and uses verified elapsed capture time", func() {
		p := Build([]Interval{exercise(0, 60, cleanCycle(1, 3))}, nil, "video")
		start, end := 0.0, 120.0
		p.Intervals[0].CaptureStart = &start
		p.Intervals[0].CaptureEnd = &end
		input := Confirmation{IntervalID: p.Intervals[0].ID, Start: 0, End: 60, Reps: IntPtr(5), Measurement: "window", Technique: "singles"}
		r, err := Confirm(p, input)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ElapsedSeconds).To(Equal(120.0))
		Expect(*r.RepsPerMinute).To(Equal(2.5))
		Expect(*r.RateBasis).To(Equal("normalized_per_minute"))
		Expect(r.MedianCycleSeconds).To(BeNil())
		input.End = 30
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		input.End = 60
		p.Unassessed = append(p.Unassessed, Gap{Start: 40, End: 100, Clock: "capture", Reason: "recording_gap"})
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
		p.Intervals[0].CaptureStart = nil
		p.Intervals[0].CaptureEnd = nil
		_, err = Confirm(p, input)
		Expect(err).To(HaveOccurred())
	})
	It("compares latest same-condition record and reports 3 to 5 as 66.7 percent", func() {
		day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		next := day.Add(24 * time.Hour)
		load := &Load{Value: 135, Unit: "lb", Basis: "total", Status: "confirmed"}
		base := Record{ID: 1, SessionID: "old", Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Load: load, LoadKG: Kilograms(load), Start: 0, End: 60, Reps: IntPtr(3), RepsPerMinute: Float64Ptr(3), Measurement: "window", Technique: "singles", WorkoutPrescription: "Grace", PerformedAt: &day}
		current := base
		current.ID = 2
		current.SessionID = "new"
		current.Reps = IntPtr(5)
		current.RepsPerMinute = Float64Ptr(5)
		current.PerformedAt = &next
		out := Comparisons([]Record{current, base})
		Expect(out).To(HaveLen(1))
		Expect(out[0].Kind).To(Equal("direct"))
		Expect(*out[0].RateChangePercent).To(BeNumerically("~", 66.666666, 0.0001))
		Expect(out[0].HeavierLoadKG).To(BeNil())
		Expect(Best([]Record{base, current})[0].ID).To(Equal(uint(2)))
		current.WorkoutPrescription = "Different WOD"
		out = Comparisons([]Record{current, base})
		Expect(out[0].Kind).To(Equal("reference"))
		Expect(out[0].RateChangePercent).To(BeNil())
		Expect(out[0].ConditionDifferences).To(ContainElement("workout_prescription"))
		current.WorkoutPrescription = "Grace"
		current.Technique = "unspecified"
		out = Comparisons([]Record{current, base})
		Expect(out[0].Kind).To(Equal("reference"))
		Expect(out[0].ConditionDifferences).To(ContainElement("unknown_technique"))
	})
	It("separates equal-rep heavier load from speed and never compares unknown workout time", func() {
		day := time.Now()
		next := day.Add(time.Hour)
		load := &Load{Value: 60, Unit: "kg", Basis: "total", Status: "confirmed"}
		base := Record{ID: 1, SessionID: "old", Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Load: load, LoadKG: Kilograms(load), Start: 0, End: 60, Reps: IntPtr(3), RepsPerMinute: Float64Ptr(3), Measurement: "window", Technique: "singles", WorkoutPrescription: "Grace", PerformedAt: &day}
		current := base
		current.ID = 2
		current.PerformedAt = &next
		current.Load = &Load{Value: 65, Unit: "kg", Basis: "total"}
		current.LoadKG = Kilograms(current.Load)
		out := Comparisons([]Record{current, base})
		Expect(out[0].RateChangePercent).To(BeNil())
		Expect(*out[0].HeavierLoadKG).To(Equal(5.0))
		current.Load.Basis = "per_implement"
		out = Comparisons([]Record{current, base})
		Expect(out[0].HeavierLoadKG).To(BeNil())
		Expect(out[0].ConditionDifferences).To(ContainElement("load_basis"))
		current.PerformedAt = nil
		Expect(Comparisons([]Record{current, base})).To(BeEmpty())
	})
	It("retains heavier-load progress even when a same-load pace baseline exists", func() {
		day := time.Now()
		later := day.Add(time.Hour)
		latest := later.Add(time.Hour)
		light := &Load{Value: 60, Unit: "kg", Basis: "total", Status: "confirmed"}
		heavy := &Load{Value: 65, Unit: "kg", Basis: "total", Status: "confirmed"}
		base := Record{ID: 1, SessionID: "light", Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Load: light, LoadKG: Kilograms(light), Start: 0, End: 60, Reps: IntPtr(5), RepsPerMinute: Float64Ptr(5), Measurement: "window", Technique: "singles", WorkoutPrescription: "Grace", PerformedAt: &day}
		pace := base
		pace.ID = 2
		pace.SessionID = "heavy-prior"
		pace.Load = heavy
		pace.LoadKG = Kilograms(heavy)
		pace.Reps = IntPtr(3)
		pace.RepsPerMinute = Float64Ptr(3)
		pace.PerformedAt = &later
		current := pace
		current.ID = 3
		current.SessionID = "current"
		current.Reps = IntPtr(5)
		current.RepsPerMinute = Float64Ptr(5)
		current.PerformedAt = &latest
		out := Comparisons([]Record{current, pace, base})
		Expect(out[0].BaselineRecordID).To(Equal(uint(2)))
		Expect(out[0].Kind).To(Equal("direct"))
		Expect(*out[0].HeavierLoadKG).To(Equal(5.0))
		Expect(*out[0].HeavierLoadBaselineRecordID).To(Equal(uint(1)))
		Expect(*out[0].RateChangePercent).To(BeNumerically("~", 66.666666, 0.0001))
	})
	It("directly compares faster equal-rep sets while different rep sets remain reference", func() {
		day := time.Now()
		next := day.Add(time.Hour)
		load := &Load{Value: 60, Unit: "kg", Basis: "total", Status: "confirmed"}
		base := Record{ID: 1, SessionID: "old", Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Load: load, LoadKG: Kilograms(load), Start: 0, End: 60, ElapsedSeconds: 60, Reps: IntPtr(5), RepsPerMinute: Float64Ptr(5), Measurement: "set", Technique: "singles", WorkoutPrescription: "5 power cleans", PerformedAt: &day}
		current := base
		current.ID = 2
		current.SessionID = "new"
		current.PerformedAt = &next
		current.End = 30
		current.ElapsedSeconds = 30
		current.RepsPerMinute = Float64Ptr(10)
		out := Comparisons([]Record{current, base})
		Expect(out[0].Kind).To(Equal("direct"))
		Expect(*out[0].RateChangePercent).To(Equal(100.0))
		current.Load = &Load{Value: 65, Unit: "kg", Basis: "total"}
		current.LoadKG = Kilograms(current.Load)
		out = Comparisons([]Record{current, base})
		Expect(*out[0].HeavierLoadKG).To(Equal(5.0))
		Expect(out[0].RateChangePercent).To(BeNil())
		current.Reps = IntPtr(6)
		out = Comparisons([]Record{current, base})
		Expect(out[0].Kind).To(Equal("reference"))
		Expect(out[0].ConditionDifferences).To(ContainElement("reps"))
		Expect(out[0].HeavierLoadKG).To(BeNil())
	})
	It("confirms a continuous set split across 10-second segment boundaries, capture mappings, and unanalyzed tail segments", func() {
		p := Build(
			[]Interval{
				exercise(0, 9, cleanCycle(1, 3), cleanCycle(5, 7)),
				exercise(11, 20, cleanCycle(12, 14), cleanCycle(16, 18)),
			},
			[]Gap{{Start: 9, End: 11, Clock: "media", Reason: "incomplete_cycle", Movement: "Power Clean"}},
			"video",
		)
		r, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[0].ID,
			Start:       0,
			End:         20,
			Reps:        IntPtr(10),
			Load:        &Load{Value: 135, Unit: "lb", Basis: "total"},
			Measurement: "set",
			Technique:   "touch_and_go",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ElapsedSeconds).To(Equal(20.0))
		Expect(*r.Reps).To(Equal(10))
		Expect(*r.RepsPerMinute).To(Equal(30.0))
		Expect(r.Measurement).To(Equal("set"))

		capStart, capEnd := 113.0, 120.0
		seg := exercise(113, 120, cleanCycle(114, 116), cleanCycle(117, 119))
		seg.CaptureStart = &capStart
		seg.CaptureEnd = &capEnd
		tailProgress := Build(
			[]Interval{seg},
			[]Gap{{Start: 120, End: 130, Clock: "media", Reason: "not_analyzed"}},
			"video-113-125",
		)
		r2, err := Confirm(tailProgress, Confirmation{
			IntervalID:  tailProgress.Intervals[0].ID,
			Start:       113,
			End:         125,
			Reps:        IntPtr(10),
			Load:        &Load{Value: 135, Unit: "lb", Basis: "total"},
			Measurement: "set",
			Technique:   "unspecified",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(r2.ElapsedSeconds).To(Equal(12.0))
		Expect(*r2.Reps).To(Equal(10))
		Expect(*r2.RepsPerMinute).To(Equal(50.0))
	})
	It("confirms a merged contiguous set across two movements under whichever movement interval ID is selected", func() {
		sc := Interval{Start: 10, End: 13, Activity: "exercise", Movement: "Squat Clean", ObservationRefs: []string{"chunk:1"}, RepEvents: []activity.Observation{cleanCycle(10, 13)}}
		fs := Interval{Start: 13, End: 25, Activity: "exercise", Movement: "Front Squat", ObservationRefs: []string{"chunk:2"}, RepEvents: []activity.Observation{cleanCycle(13, 16), cleanCycle(16, 19), cleanCycle(19, 22), cleanCycle(22, 25)}}
		p := Build([]Interval{sc, fs}, nil, "video-sc-fs")

		asFrontSquat, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[1].ID,
			Start:       10,
			End:         25,
			Reps:        IntPtr(5),
			Load:        &Load{Value: 135, Unit: "lb", Basis: "total"},
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(asFrontSquat.Movement).To(Equal("Front Squat"))
		Expect(asFrontSquat.Start).To(Equal(10.0))
		Expect(asFrontSquat.End).To(Equal(25.0))
		Expect(asFrontSquat.ElapsedSeconds).To(Equal(15.0))
		Expect(*asFrontSquat.Reps).To(Equal(5))

		asSquatClean, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[0].ID,
			Start:       10,
			End:         25,
			Reps:        IntPtr(5),
			Load:        &Load{Value: 135, Unit: "lb", Basis: "total"},
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(asSquatClean.Movement).To(Equal("Squat Clean"))
		Expect(asSquatClean.ElapsedSeconds).To(Equal(15.0))
	})
	It("handles explicit incomplete, rest, and optional-count completed outcomes while rejecting zero reps", func() {
		incompleteObs := cleanCycle(11, 14)
		incompleteObs.Complete = false
		lungeInterval := Interval{
			Start:           30,
			End:             45,
			Activity:        "exercise",
			Movement:        "DB Overhead Walking Lunge",
			ObservationRefs: []string{"segment-lunge"},
			RepEvents: []activity.Observation{
				{Movement: "DB Overhead Walking Lunge", Unit: "seconds", Start: 30, End: 45, Complete: true, Evidence: "continuous overhead walking lunge"},
			},
		}
		p := Build([]Interval{exercise(10, 20, incompleteObs), lungeInterval}, nil, "video-outcomes")

		// Zero and negative reps are strictly rejected for completed confirmations.
		for _, badReps := range []int{0, -1} {
			_, err := Confirm(p, Confirmation{
				IntervalID:  p.Intervals[0].ID,
				Outcome:     "completed",
				Start:       10,
				End:         20,
				Reps:        IntPtr(badReps),
				Load:        nil,
				Measurement: "set",
				Technique:   "singles",
			})
			Expect(err).To(HaveOccurred())
		}

		// Explicit incomplete preserves movement + attempted load with null reps/rate.
		incompleteRec, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[0].ID,
			Outcome:     "incomplete",
			Start:       10,
			End:         20,
			Reps:        nil,
			Load:        &Load{Value: 102.5, Unit: "kg", Basis: "total"},
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(incompleteRec.Outcome).To(Equal("incomplete"))
		Expect(incompleteRec.Movement).To(Equal("Power Clean"))
		Expect(incompleteRec.Reps).To(BeNil())
		Expect(incompleteRec.RepsPerMinute).To(BeNil())
		Expect(incompleteRec.RateBasis).To(BeNil())
		Expect(incompleteRec.MedianCycleSeconds).To(BeNil())
		Expect(incompleteRec.RestComparisons).To(BeEmpty())
		Expect(incompleteRec.Load).NotTo(BeNil())
		Expect(*incompleteRec.LoadKG).To(Equal(102.5))

		_, err = Confirm(p, Confirmation{
			IntervalID:  p.Intervals[0].ID,
			Outcome:     "incomplete",
			Start:       10,
			End:         20,
			Reps:        IntPtr(0),
			Load:        nil,
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).To(HaveOccurred())

		// Explicit rest reclassifies an observed exercise interval to rest/transition.
		restRec, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[0].ID,
			Outcome:     "rest",
			Start:       10,
			End:         20,
			Reps:        nil,
			Load:        nil,
			Measurement: "set",
			Technique:   "unspecified",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(restRec.Outcome).To(Equal("rest"))
		Expect(restRec.Movement).To(Equal(""))
		Expect(restRec.Reps).To(BeNil())
		Expect(restRec.Load).To(BeNil())
		Expect(restRec.LoadKG).To(BeNil())
		Expect(restRec.RepsPerMinute).To(BeNil())
		Expect(restRec.RateBasis).To(BeNil())

		_, err = Confirm(p, Confirmation{
			IntervalID:  p.Intervals[0].ID,
			Outcome:     "rest",
			Movement:    "Power Clean",
			Start:       10,
			End:         20,
			Measurement: "set",
			Technique:   "unspecified",
		})
		Expect(err).To(HaveOccurred())

		// Duration/walking movement can be confirmed BOTH without count (reps == nil) AND with count (reps >= 1).
		lungeNoCount, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[1].ID,
			Outcome:     "completed",
			Start:       30,
			End:         45,
			Reps:        nil,
			Load:        &Load{Value: 22.5, Unit: "kg", Basis: "per_implement"},
			Measurement: "set",
			Technique:   "unspecified",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(lungeNoCount.Outcome).To(Equal("completed"))
		Expect(lungeNoCount.Movement).To(Equal("DB Overhead Walking Lunge"))
		Expect(lungeNoCount.ElapsedSeconds).To(Equal(15.0))
		Expect(lungeNoCount.Reps).To(BeNil())
		Expect(lungeNoCount.RepsPerMinute).To(BeNil())
		Expect(lungeNoCount.RateBasis).To(BeNil())
		Expect(*lungeNoCount.LoadKG).To(Equal(22.5))

		lungeWithCount, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[1].ID,
			Outcome:     "completed",
			Start:       30,
			End:         45,
			Reps:        IntPtr(12),
			Load:        &Load{Value: 22.5, Unit: "kg", Basis: "per_implement"},
			Measurement: "set",
			Technique:   "unspecified",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(*lungeWithCount.Reps).To(Equal(12))
		Expect(*lungeWithCount.RepsPerMinute).To(Equal(48.0))
		Expect(*lungeWithCount.RateBasis).To(Equal("normalized_per_minute"))

		rowConfirmed, err := Confirm(p, Confirmation{
			IntervalID:  "unassessed-60-90",
			Outcome:     "completed",
			Movement:    "Row",
			Start:       60,
			End:         90,
			Reps:        nil,
			Load:        nil,
			Measurement: "set",
			Technique:   "unspecified",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(rowConfirmed.Movement).To(Equal("Row"))
		Expect(rowConfirmed.Reps).To(BeNil())

		// Non-countable outcomes (incomplete, rest, completed with null reps) are excluded from Comparisons and Best.
		day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		next := day.Add(time.Hour)
		for _, nonComparable := range []*Record{&incompleteRec, &restRec, &lungeNoCount} {
			nonComparable.ID = 1
			nonComparable.SessionID = "s-non-comp"
			nonComparable.WorkoutPrescription = "Grace"
			nonComparable.PerformedAt = &day
		}

		validRec := Record{
			ID:                  2,
			SessionID:           "s-valid",
			Status:              "confirmed",
			Outcome:             "completed",
			Movement:            "Power Clean",
			Start:               0,
			End:                 30,
			ElapsedSeconds:      30,
			Reps:                IntPtr(5),
			RepsPerMinute:       Float64Ptr(10),
			RateBasis:           StringPtr("normalized_per_minute"),
			Measurement:         "set",
			Technique:           "singles",
			WorkoutPrescription: "Grace",
			PerformedAt:         &next,
		}

		Expect(Comparisons([]Record{validRec, incompleteRec, restRec, lungeNoCount})).To(BeEmpty())
		Expect(Comparisons([]Record{incompleteRec, restRec, lungeNoCount})).To(BeEmpty())
		best := Best([]Record{incompleteRec, restRec, lungeNoCount, validRec})
		Expect(best).To(HaveLen(1))
		Expect(best[0].ID).To(Equal(uint(2)))
		Expect(Best([]Record{incompleteRec, restRec, lungeNoCount})).To(BeEmpty())
	})
	It("supersedes a narrower overlapping same-session confirmation when a merged record covers the span", func() {
		day := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
		sub := Record{
			ID:          10,
			SessionID:   "WOD-20260930-01M3QZH8TPXYMBGP9ER5W6SMBB",
			IntervalID:  "seg-488",
			Status:      "confirmed",
			Outcome:     "completed",
			Movement:    "Power Clean",
			Start:       488,
			End:         490,
			Reps:        IntPtr(1),
			PerformedAt: &day,
			ConfirmedAt: day,
		}
		merged := Record{
			ID:          11,
			SessionID:   "WOD-20260930-01M3QZH8TPXYMBGP9ER5W6SMBB",
			IntervalID:  "seg-490",
			Status:      "confirmed",
			Outcome:     "completed",
			Movement:    "Clean & Jerk",
			Start:       488,
			End:         491.8,
			Reps:        IntPtr(1),
			PerformedAt: &day,
			ConfirmedAt: day.Add(time.Minute),
		}
		active := ActiveRecords([]Record{sub, merged})
		Expect(active).To(HaveLen(1))
		Expect(active[0].ID).To(Equal(uint(11)))
		Expect(active[0].Movement).To(Equal("Clean & Jerk"))
	})
	It("allows overriding an interval movement and confirming an unassessed set window when movement is explicitly supplied", func() {
		p := Build(
			[]Interval{exercise(260, 270, cleanCycle(262, 265))},
			[]Gap{{Start: 250, End: 260, Clock: "media", Reason: "incomplete_cycle", Movement: "Power Clean"}},
			"video",
		)
		overridden, err := Confirm(p, Confirmation{
			IntervalID:  p.Intervals[0].ID,
			Movement:    "Clean and Jerk",
			Start:       260,
			End:         270,
			Reps:        IntPtr(1),
			Load:        &Load{Value: 135, Unit: "lb", Basis: "total"},
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(overridden.Movement).To(Equal("Clean & Jerk"))
		Expect(*overridden.Reps).To(Equal(1))

		gapConfirmed, err := Confirm(p, Confirmation{
			IntervalID:  "unassessed-250-260",
			Movement:    "클린앤저크",
			Start:       255.5,
			End:         258.0,
			Reps:        IntPtr(1),
			Load:        &Load{Value: 135, Unit: "lb", Basis: "total"},
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(gapConfirmed.IntervalID).To(Equal("unassessed-250-260"))
		Expect(gapConfirmed.Movement).To(Equal("Clean & Jerk"))
		Expect(gapConfirmed.ElapsedSeconds).To(Equal(2.5))
		Expect(*gapConfirmed.Reps).To(Equal(1))

		shuttleConfirmed, err := Confirm(p, Confirmation{
			IntervalID:  "unassessed-470-480",
			Movement:    "Shuttle Run",
			Start:       470.1,
			End:         480.1,
			Reps:        IntPtr(2),
			Load:        nil,
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(shuttleConfirmed.Movement).To(Equal("Shuttle Run"))
		Expect(*shuttleConfirmed.Reps).To(Equal(2))

		customConfirmed, err := Confirm(p, Confirmation{
			IntervalID:  "unassessed-500-510",
			Movement:    "Sandbag Clean",
			Start:       500,
			End:         510,
			Reps:        IntPtr(3),
			Load:        &Load{Value: 100, Unit: "lb", Basis: "total"},
			Measurement: "set",
			Technique:   "singles",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(customConfirmed.Movement).To(Equal("Sandbag Clean"))
		Expect(*customConfirmed.Reps).To(Equal(3))
	})

	Describe("SummarizeConfirmation", func() {
		It("marks performance missing until all displayable exercise intervals are confirmed", func() {
			p := Build([]Interval{
				exercise(0, 10, cleanCycle(1, 3)),
				{ID: "rest-1", Start: 10, End: 20, Activity: "rest", ObservationRefs: []string{"s-1"}},
				exercise(20, 30, cleanCycle(21, 23)),
				{ID: "short-1", Start: 35, End: 35.4, Activity: "exercise", Movement: "Power Clean", ObservationRefs: []string{"s-1"}},
			}, []Gap{{Start: 40, End: 50, Clock: "media", Reason: "camera_gap"}}, "video-summary")

			empty := SummarizeConfirmation(p, nil)
			Expect(empty).To(Equal(ConfirmationSummary{
				ExerciseIntervalCount:  2,
				ConfirmedIntervalCount: 0,
				NeedsConfirmationCount: 0,
				PerformanceMissing:     true,
			}))

			partial := SummarizeConfirmation(p, []Record{
				{ID: 1, SessionID: "s1", IntervalID: p.Intervals[0].ID, SourceVersion: p.SourceVersion, Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Start: 0, End: 10},
			})
			Expect(partial).To(Equal(ConfirmationSummary{
				ExerciseIntervalCount:  2,
				ConfirmedIntervalCount: 1,
				NeedsConfirmationCount: 0,
				PerformanceMissing:     true,
			}))

			// Merged window covering 0..30 confirms both exercise intervals; unassessed gap does not block completion.
			merged := SummarizeConfirmation(p, []Record{
				{ID: 2, SessionID: "s1", IntervalID: p.Intervals[0].ID, SourceVersion: p.SourceVersion, Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Start: 0, End: 30},
			})
			Expect(merged).To(Equal(ConfirmationSummary{
				ExerciseIntervalCount:  2,
				ConfirmedIntervalCount: 2,
				NeedsConfirmationCount: 0,
				PerformanceMissing:     false,
			}))
		})

		It("flags stale source_version records as needs_confirmation and completes sessions with zero exercise intervals", func() {
			p := Build([]Interval{
				exercise(0, 10, cleanCycle(1, 3)),
			}, nil, "video-v2")

			stale := SummarizeConfirmation(p, []Record{
				{ID: 10, SessionID: "s1", IntervalID: p.Intervals[0].ID, SourceVersion: "old-source-v1", Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Start: 0, End: 10},
			})
			Expect(stale).To(Equal(ConfirmationSummary{
				ExerciseIntervalCount:  1,
				ConfirmedIntervalCount: 0,
				NeedsConfirmationCount: 1,
				PerformanceMissing:     true,
			}))

			restOnly := Build([]Interval{
				{ID: "rest-only", Start: 0, End: 15, Activity: "rest", ObservationRefs: []string{"s-1"}},
			}, []Gap{{Start: 15, End: 25, Clock: "media", Reason: "not_analyzed"}}, "video-rest")
			Expect(SummarizeConfirmation(restOnly, nil)).To(Equal(ConfirmationSummary{
				ExerciseIntervalCount:  0,
				ConfirmedIntervalCount: 0,
				NeedsConfirmationCount: 0,
				PerformanceMissing:     false,
			}))
		})
	})
})
