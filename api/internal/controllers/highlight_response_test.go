package controllers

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

var _ = Describe("normalizeHighlightResultsForResponse session fatigue", func() {
	It("populates session fatigue with session score", func() {
		results := []db.AnalysisResult{
			{
				SessionID:    "WOD-20260904-01TESTSESSION01",
				Status:       "COMPLETED",
				SessionScore: `{"intensity":85,"movements":{"Thruster":{"reps":45},"Pull-up":{"reps":30}}}`,
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 0)
		Expect(normalized).To(HaveLen(1))

		fatigueRes := normalized[0].SessionFatigue
		Expect(fatigueRes).NotTo(BeNil())

		Expect(fatigueRes.OverallScore).To(BeNumerically(">", 0))
		Expect(fatigueRes.OverallScore).To(BeNumerically("<=", 100))
		Expect(fatigueRes.State).NotTo(BeEmpty())
		Expect(fatigueRes.StateKO).NotTo(BeEmpty())

		for _, g := range fatigue.AllMuscleGroups {
			score, ok := fatigueRes.Muscles[g]
			Expect(ok).To(BeTrue(), "expected muscle group %q in Muscles map", g)
			Expect(score).To(BeNumerically(">=", 0))
			Expect(score).To(BeNumerically("<=", 100))
		}

		// Thrusters + Pull-ups should heavily load shoulders and quads
		Expect(fatigueRes.Muscles[fatigue.GroupShouldersPush]).To(BeNumerically(">", 0))
		Expect(fatigueRes.Muscles[fatigue.GroupQuadsSquat]).To(BeNumerically(">", 0))
	})

	It("falls back to output when session score is empty", func() {
		results := []db.AnalysisResult{
			{
				SessionID:    "WOD-20260904-01FALLBACK01",
				Status:       "COMPLETED",
				SessionScore: "",
				Output: "Analysis report.\n```score\n" +
					`{"overall":80,"form":75,"intensity":80,"consistency":70,"movements":{"Deadlift":{"form":75,"intensity":80}}}` +
					"\n```\n",
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 0)
		Expect(normalized[0].SessionFatigue).NotTo(BeNil())

		fatigueRes := normalized[0].SessionFatigue
		Expect(fatigueRes.Muscles[fatigue.GroupPosteriorChain]).To(BeNumerically(">", 0))
	})

	It("leaves session fatigue nil for incomplete or empty results", func() {
		results := []db.AnalysisResult{
			{
				SessionID: "WOD-20260904-01FAILED01",
				Status:    "FAILED",
				Output:    "Video failed",
			},
			{
				SessionID: "WOD-20260904-01PENDING01",
				Status:    "PENDING",
			},
			{
				SessionID: "WOD-20260904-01EMPTY01",
				Status:    "COMPLETED",
				Output:    "No score here",
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 0)
		for _, res := range normalized {
			Expect(res.SessionFatigue).To(BeNil(), "result %s expected SessionFatigue to be nil", res.SessionID)
		}
	})

	It("marks schema v1 status as insufficient_evidence when movements are absent", func() {
		results := []db.AnalysisResult{
			{
				SessionID: "WOD-20260904-01EMPTY01",
				Status:    "COMPLETED",
				Output:    "No movements here",
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 1)
		Expect(normalized[0].SessionFatigue).NotTo(BeNil())
		Expect(normalized[0].SessionFatigue.Status).To(Equal("insufficient_evidence"))
		Expect(normalized[0].SessionFatigue.Guidance).To(BeNil())
	})

	It("populates schema v1 guidance when available", func() {
		results := []db.AnalysisResult{
			{
				SessionID:    "WOD-20260904-01AVAILABLE01",
				Status:       "COMPLETED",
				SessionScore: `{"intensity":85,"movements":{"Thruster":{"reps":45},"Pull-up":{"reps":30}}}`,
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 1)
		Expect(normalized[0].SessionFatigue).NotTo(BeNil())
		fatigueRes := normalized[0].SessionFatigue
		Expect(fatigueRes.Status).To(Equal("available"))
		Expect(fatigueRes.Guidance).NotTo(BeNil())
		Expect(fatigueRes.Guidance.StateCode).To(Equal(fatigueRes.State))
		Expect(fatigueRes.Guidance.TextKO).NotTo(BeEmpty())
		Expect(fatigueRes.Guidance.TextEN).NotTo(BeEmpty())
	})

	It("rejects stale sensor summary", func() {
		// If sensor version in summary does not match row's SensorVersion, summary must NOT be used
		results := []db.AnalysisResult{
			{
				SessionID:        "WOD-20260904-01STALE01",
				Status:           "COMPLETED",
				SessionScore:     `{"intensity":70,"movements":{"Row":{"meters":1000}}}`,
				SensorVersion:    2,
				SensorState:      db.SensorStateCompleted,
				SensorProcessing: db.JSONDocument(`{"request_id":"req-new","target_generation":"100"}`),
				SensorSummary:    db.JSONDocument(`{"version":1,"request_id":"req-old","source_generation":"99","calculation_version":1,"quality":{"valid_hr":true,"is_complete":true},"hr_bonus":15.0}`),
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 1)
		fatigueRes := normalized[0].SessionFatigue
		Expect(fatigueRes).NotTo(BeNil())
		Expect(fatigueRes.HeartRateAdjusted).To(BeFalse())
		Expect(fatigueRes.SensorStatus).To(Equal("none"))
	})

	It("applies cardiovascular floor under high heart rate", func() {
		results := []db.AnalysisResult{
			{
				SessionID:        "WOD-20261007-01M4A0BYQYDW8KGMMCSK4ZFJZB",
				Status:           "COMPLETED",
				SessionScore:     `{"intensity":70,"movements":{"Power Clean":{"reps":52}}}`,
				SensorVersion:    1,
				SensorState:      db.SensorStateCompleted,
				SensorProcessing: db.JSONDocument(`{"request_id":"req-hr","target_generation":"1"}`),
				SensorSummary: db.JSONDocument(`{
					"version": 1,
					"request_id": "req-hr",
					"source_generation": "1",
					"calculation_version": 1,
					"quality": {"valid_hr": true, "is_complete": true},
					"metrics": {
						"hr": {
							"valid_hr": true,
							"weighted_mean_bpm": 158.0,
							"peak_bpm": 170,
							"zones": {
								"z4_ratio": 0.35,
								"z5_ratio": 0.24
							}
						}
					}
				}`),
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 1)
		fatigueRes := normalized[0].SessionFatigue
		Expect(fatigueRes).NotTo(BeNil())
		Expect(fatigueRes.HeartRateAdjusted).To(BeTrue())
		Expect(fatigueRes.OverallScore).To(BeNumerically(">=", 40))
		Expect(fatigueRes.State).NotTo(Equal("fresh"))
	})

	It("populates v3 observation-based fatigue when WorkoutProgress exists even if session_score intensity is null", func() {
		scEvents := make([]activity.Observation, 0, 22)
		for i := 0; i < 22; i++ {
			scEvents = append(scEvents, activity.Observation{
				Movement: "Squat Clean", Unit: "reps", Start: float64(i * 3), End: float64(i*3 + 3),
				Complete: true, Evidence: fmt.Sprintf("rep %d", i+1),
			})
		}
		stepEvents := make([]activity.Observation, 0, 20)
		for i := 0; i < 20; i++ {
			stepEvents = append(stepEvents, activity.Observation{
				Movement: "Box Step-up", Unit: "reps", Start: float64(70 + i*3), End: float64(70 + i*3 + 3),
				Complete: true, Evidence: fmt.Sprintf("step %d", i+1),
			})
		}
		prog := workoutprogress.Build([]workoutprogress.Interval{
			{ID: "interval-1", Start: 0, End: 66, Activity: "exercise", Movement: "Squat Clean", RepEvents: scEvents},
			{ID: "interval-2", Start: 70, End: 130, Activity: "exercise", Movement: "Box Step-up", RepEvents: stepEvents},
		}, nil, "ctrl-obs-src")
		rawProg, err := json.Marshal(prog)
		Expect(err).NotTo(HaveOccurred())

		results := []db.AnalysisResult{
			{
				SessionID:       "WOD-20261209-01PARTIALV3TEST",
				Status:          "COMPLETED",
				WorkoutProgress: db.NullableJSONDocument(rawProg),
				SessionScore:    `{"evaluation_version":1,"intensity":null,"movements":{"Squat Clean":{"form":80},"Box Step-up":{"form":90}}}`,
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 1)
		fatigueRes := normalized[0].SessionFatigue
		Expect(fatigueRes).NotTo(BeNil())
		Expect(fatigueRes.Status).To(Equal("available"))
		Expect(fatigueRes.LoadCalculationVersion).To(Equal(3))
		Expect(fatigueRes.OverallScore).To(BeNumerically(">", 0))
		Expect(fatigueRes.Muscles[fatigue.GroupQuadsSquat]).To(BeNumerically(">", 25))
	})

	It("uses transient FatigueWorkoutProgress and ConfirmedRecords (reps + load) even after raw WorkoutProgress is cleared", func() {
		events := make([]activity.Observation, 0, 5)
		for i := 0; i < 5; i++ {
			events = append(events, activity.Observation{
				Movement: "Thruster", Unit: "reps", Start: float64(i * 2), End: float64(i*2 + 2),
				Complete: true, Evidence: fmt.Sprintf("rep %d", i+1),
			})
		}
		prog := workoutprogress.Build([]workoutprogress.Interval{
			{ID: "interval-1", Start: 0, End: 60, Activity: "exercise", Movement: "Thruster", RepEvents: events},
		}, nil, "ctrl-transient-src")
		rawProg, err := json.Marshal(prog)
		Expect(err).NotTo(HaveOccurred())

		lightRes := db.AnalysisResult{
			SessionID:    "WOD-20261209-01TRANSIENT01",
			Status:       "COMPLETED",
			SessionScore: `{"evaluation_version":1,"intensity":null,"movements":{"Thruster":{"form":85}}}`,
		}
		lightRes.SetFatigueWorkoutProgress(db.NullableJSONDocument(rawProg))
		lightRes.SetConfirmedRecords([]db.PerformanceRecord{
			{
				IntervalID: "interval-1", SourceVersion: prog.SourceVersion, Status: "confirmed", Outcome: "completed",
				Movement: "Thruster", Reps: workoutprogress.IntPtr(5),
				LoadKG: workoutprogress.Float64Ptr(20.4), LoadBasis: workoutprogress.StringPtr("total"),
			},
		})

		heavyRes := db.AnalysisResult{
			SessionID:    "WOD-20261209-01TRANSIENT02",
			Status:       "COMPLETED",
			SessionScore: `{"evaluation_version":1,"intensity":null,"movements":{"Thruster":{"form":85}}}`,
		}
		heavyRes.SetFatigueWorkoutProgress(db.NullableJSONDocument(rawProg))
		heavyRes.SetConfirmedRecords([]db.PerformanceRecord{
			{
				IntervalID: "interval-1", SourceVersion: prog.SourceVersion, Status: "confirmed", Outcome: "completed",
				Movement: "Thruster", Reps: workoutprogress.IntPtr(25),
				LoadKG: workoutprogress.Float64Ptr(61.2), LoadBasis: workoutprogress.StringPtr("total"),
			},
		})

		normalized := normalizeHighlightResultsForResponseWithSchema([]db.AnalysisResult{lightRes, heavyRes}, 1)
		Expect(normalized[0].SessionFatigue.LoadCalculationVersion).To(Equal(3))
		Expect(normalized[1].SessionFatigue.LoadCalculationVersion).To(Equal(3))
		Expect(normalized[1].SessionFatigue.OverallScore).To(BeNumerically(">", normalized[0].SessionFatigue.OverallScore))
		Expect(normalized[1].SessionFatigue.Muscles[fatigue.GroupQuadsSquat]).To(BeNumerically(">", normalized[0].SessionFatigue.Muscles[fatigue.GroupQuadsSquat]))
	})

	It("keeps LoadCalculationVersion 2 for legacy results without WorkoutProgress", func() {
		results := []db.AnalysisResult{
			{
				SessionID:    "WOD-20260904-01LEGACYV2",
				Status:       "COMPLETED",
				SessionScore: `{"intensity":75,"movements":{"Thruster":{"reps":30}}}`,
			},
		}

		normalized := normalizeHighlightResultsForResponseWithSchema(results, 1)
		Expect(normalized[0].SessionFatigue).NotTo(BeNil())
		Expect(normalized[0].SessionFatigue.LoadCalculationVersion).To(Equal(2))
	})
})
