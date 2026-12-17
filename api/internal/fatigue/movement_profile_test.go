package fatigue_test

import (
	"math"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/fatigue"
	"github.com/wod-strategist/api/internal/movement"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

var _ = Describe("SaturateMuscleScore", func() {
	It("returns 0 for non-positive, NaN, or Inf inputs", func() {
		Expect(fatigue.SaturateMuscleScore(0, 75)).To(Equal(0.0))
		Expect(fatigue.SaturateMuscleScore(-10, 75)).To(Equal(0.0))
		Expect(fatigue.SaturateMuscleScore(50, 0)).To(Equal(0.0))
		Expect(fatigue.SaturateMuscleScore(math.NaN(), 75)).To(Equal(0.0))
		Expect(fatigue.SaturateMuscleScore(math.Inf(1), 75)).To(Equal(0.0))
	})

	It("applies 100*(1 - exp(-raw/k)) rounded to 1 decimal place", func() {
		Expect(fatigue.SaturateMuscleScore(75, 75)).To(BeNumerically("~", 63.2, 0.2))
		Expect(fatigue.SaturateMuscleScore(120, 120)).To(BeNumerically("~", 63.2, 0.2))
		Expect(fatigue.SaturateMuscleScore(25, 75)).To(BeNumerically("~", 28.3, 0.2))
	})

	It("increases monotonically and never exceeds 100", func() {
		low := fatigue.SaturateMuscleScore(15, 75)
		mid := fatigue.SaturateMuscleScore(75, 75)
		high := fatigue.SaturateMuscleScore(200, 75)
		Expect(low).To(BeNumerically(">", 0.0))
		Expect(mid).To(BeNumerically(">", low))
		Expect(high).To(BeNumerically(">", mid))
		Expect(fatigue.SaturateMuscleScore(1000, 75)).To(BeNumerically("<=", 100.0))
	})
})

var _ = Describe("GetMovementProfile and catalog additions", func() {
	It("returns distinct mechanical intensity tiers across movements", func() {
		air := fatigue.GetMovementProfile("Air Squat")
		push := fatigue.GetMovementProfile("Push-up")
		dbStep := fatigue.GetMovementProfile("DB Box Step-up")
		back := fatigue.GetMovementProfile("Back Squat")
		sc := fatigue.GetMovementProfile("Squat Clean")

		Expect(air.StrainPerRep).To(BeNumerically(">", 0.0))
		Expect(push.StrainPerRep).To(BeNumerically(">", air.StrainPerRep))
		Expect(dbStep.StrainPerRep).To(BeNumerically(">", push.StrainPerRep))
		Expect(back.StrainPerRep).To(BeNumerically(">", dbStep.StrainPerRep))
		Expect(sc.StrainPerRep).To(BeNumerically(">", back.StrainPerRep))
	})

	It("marks timed cardio as TimedOnly and assigns reference load basis", func() {
		for _, mov := range []string{"Row", "Run", "Banded Run"} {
			prof := fatigue.GetMovementProfile(mov)
			Expect(prof.TimedOnly).To(BeTrue(), mov)
			Expect(prof.StrainPerMin).To(BeNumerically(">=", 11.0), mov)
		}

		wb := fatigue.GetMovementProfile("Wallball Shot")
		Expect(wb.RefBasis).To(Equal(fatigue.LoadBasisTotal))
		Expect(wb.RefKg).To(BeNumerically(">", 0.0))

		dbStep := fatigue.GetMovementProfile("DB Box Step-up")
		Expect(dbStep.RefBasis).To(Equal(fatigue.LoadBasisPerImplement))
		Expect(dbStep.RefKg).To(BeNumerically(">", 0.0))
	})

	It("returns zero profile for non-load mobility movements including Quadruped Hold", func() {
		Expect(fatigue.IsNonLoadMovement("Quadruped Hold")).To(BeTrue())
		for _, mov := range []string{
			"Runner's Lunge",
			"Quadruped Hold",
			"Chest Stretch",
			"Mobility",
			"Banded Hip Mobilization",
			"Banded Ankle Mobilization",
		} {
			Expect(fatigue.IsNonLoadMovement(mov)).To(BeTrue(), mov)
			Expect(fatigue.GetMovementProfile(mov)).To(Equal(fatigue.MovementLoadProfile{}), mov)
		}
	})

	It("keeps jump-rope StrainPerRep aligned with high cadence instead of rep-based bodyweight exercises", func() {
		su := fatigue.GetMovementProfile("Single-under")
		du := fatigue.GetMovementProfile("Double-under")
		cross := fatigue.GetMovementProfile("Crossover")
		air := fatigue.GetMovementProfile("Air Squat")

		Expect(su.StrainPerRep).To(BeNumerically(">", 0.0))
		Expect(su.StrainPerRep).To(BeNumerically("<", du.StrainPerRep))
		Expect(du.StrainPerRep).To(BeNumerically("<", cross.StrainPerRep))
		Expect(cross.StrainPerRep).To(BeNumerically("<", air.StrainPerRep))

		// 100 Double-unders (~1 min at ~100 reps/min) should stay on the same order of magnitude as 1 min * StrainPerMin (14.0).
		_, duStrain, ok := fatigue.ComputeIntervalRawStrain(
			makeRepInterval("du-1", "Double-under", 0, 100, 0.6, nil),
			fatigue.ConfirmedRecordIndex{},
			nil,
			nil,
		)
		Expect(ok).To(BeTrue())
		Expect(duStrain).To(BeNumerically("~", 12.0, 0.1))
	})

	It("resolves Kettlebell compound lifts and Goblet Squat to Tier 4 weighted profiles", func() {
		for _, mov := range []string{
			"Double Kettlebell Hang Power Snatch",
			"Double Kettlebell Hang Power Clean",
			"Kettlebell Front Rack Squat",
		} {
			prof := fatigue.GetMovementProfile(mov)
			Expect(prof.StrainPerRep).To(BeNumerically("~", 1.10, 0.01), mov)
			Expect(prof.RefKg).To(Equal(15.0), mov)
			Expect(prof.RefBasis).To(Equal(fatigue.LoadBasisPerImplement), mov)
		}

		goblet := fatigue.GetMovementProfile("Goblet Squat")
		Expect(goblet.StrainPerRep).To(BeNumerically("~", 0.95, 0.01))
		Expect(goblet.RefKg).To(Equal(20.0))
		Expect(goblet.RefBasis).To(Equal(fatigue.LoadBasisTotal))
	})

	It("adds missing catalog weights (Split Jerk, Squat Clean) and falls back to default for unknown movements", func() {
		sj := fatigue.GetMovementWeights("Split Jerk")
		Expect(sj.ShouldersPush).To(BeNumerically(">=", 0.8))

		sc := fatigue.GetMovementWeights("Squat Clean")
		Expect(sc.QuadsSquat).To(BeNumerically(">=", 0.8))
		Expect(sc.PosteriorChain).To(BeNumerically(">=", 0.8))

		unknown := fatigue.GetMovementProfile("Some Unknown Exercise")
		Expect(unknown.StrainPerRep).To(BeNumerically("~", 0.65, 0.1))
		Expect(unknown.TimedOnly).To(BeFalse())
	})
})

var _ = Describe("ComputeLoadFactor", func() {
	thrusterProf := fatigue.MovementLoadProfile{
		StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 43.0, RefBasis: fatigue.LoadBasisTotal,
	}
	backSquatProf := fatigue.MovementLoadProfile{
		StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: fatigue.LoadBasisTotal,
	}
	wallballProf := fatigue.MovementLoadProfile{
		StrainPerRep: 0.65, StrainPerMin: 15.0, RefKg: 9.0, RefBasis: fatigue.LoadBasisTotal,
	}
	dbStepProf := fatigue.MovementLoadProfile{
		StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: fatigue.LoadBasisPerImplement,
	}
	airSquatProf := fatigue.MovementLoadProfile{
		StrainPerRep: 0.35, StrainPerMin: 8.0, RefKg: 0,
	}

	It("returns 1.0 when loadKg <= 0 or profile RefKg <= 0", func() {
		Expect(fatigue.ComputeLoadFactor(0, "", backSquatProf, nil)).To(Equal(1.0))
		Expect(fatigue.ComputeLoadFactor(-10, "", backSquatProf, nil)).To(Equal(1.0))
		Expect(fatigue.ComputeLoadFactor(100, "", airSquatProf, nil)).To(Equal(1.0))
	})

	It("scales external loads relative to RefKg", func() {
		light := fatigue.ComputeLoadFactor(20.4, fatigue.LoadBasisTotal, thrusterProf, nil)
		rx := fatigue.ComputeLoadFactor(43.0, fatigue.LoadBasisTotal, thrusterProf, nil)
		heavy := fatigue.ComputeLoadFactor(61.2, fatigue.LoadBasisTotal, thrusterProf, nil)

		Expect(light).To(BeNumerically("~", 0.69, 0.03))
		Expect(rx).To(Equal(1.0))
		Expect(heavy).To(BeNumerically("~", 1.19, 0.03))
	})

	It("clamps extreme multipliers to [MinLoadMultiplier, MaxLoadMultiplier]", func() {
		Expect(fatigue.ComputeLoadFactor(2.0, fatigue.LoadBasisTotal, backSquatProf, nil)).To(Equal(fatigue.MinLoadMultiplier))
		Expect(fatigue.ComputeLoadFactor(5.0, fatigue.LoadBasisTotal, backSquatProf, nil)).To(Equal(fatigue.MinLoadMultiplier))
		Expect(fatigue.ComputeLoadFactor(200.0, fatigue.LoadBasisTotal, backSquatProf, nil)).To(Equal(fatigue.MaxLoadMultiplier))
		Expect(fatigue.ComputeLoadFactor(400.0, fatigue.LoadBasisTotal, backSquatProf, nil)).To(Equal(fatigue.MaxLoadMultiplier))
	})

	It("normalizes total vs per_implement basis consistently", func() {
		wbTotal := fatigue.ComputeLoadFactor(9.1, fatigue.LoadBasisTotal, wallballProf, nil)
		wbPerImpl := fatigue.ComputeLoadFactor(9.1, fatigue.LoadBasisPerImplement, wallballProf, nil)
		Expect(wbTotal).To(Equal(wbPerImpl))

		dbPerImpl := fatigue.ComputeLoadFactor(22.7, fatigue.LoadBasisPerImplement, dbStepProf, nil)
		dbTotal := fatigue.ComputeLoadFactor(45.4, fatigue.LoadBasisTotal, dbStepProf, nil)
		Expect(dbPerImpl).To(BeNumerically("~", dbTotal, 0.001))
		Expect(dbPerImpl).To(BeNumerically(">", 1.0))
	})
})

var _ = Describe("ResolveNormalizedWorkoutLoads", func() {
	It("returns empty map for empty or invalid JSON", func() {
		Expect(fatigue.ResolveNormalizedWorkoutLoads("")).To(BeEmpty())
		Expect(fatigue.ResolveNormalizedWorkoutLoads("[]")).To(BeEmpty())
		Expect(fatigue.ResolveNormalizedWorkoutLoads("{bad")).To(BeEmpty())
	})

	It("extracts unambiguous canonical weights and skips entries without weight_kg", func() {
		got := fatigue.ResolveNormalizedWorkoutLoads(`[{"movement":"Deadlift","weight_raw":"225/155 lb","weight_kg":102.1},{"movement":"Box Jump"}]`)
		Expect(got).To(HaveLen(1))
		Expect(got[movement.NormalizeKey("Deadlift")]).To(BeNumerically("~", 102.1, 0.01))
	})

	It("averages multiple weights for the same movement", func() {
		got := fatigue.ResolveNormalizedWorkoutLoads(`[{"movement":"Deadlift","weight_kg":60},{"movement":"Deadlift","weight_kg":100},{"movement":"Deadlift","weight_kg":50},{"movement":"Power Clean","weight_kg":60},{"movement":"Power Clean","weight_kg":60}]`)
		Expect(got[movement.NormalizeKey("Deadlift")]).To(BeNumerically("~", 70.0, 0.01))
		Expect(got[movement.NormalizeKey("Power Clean")]).To(BeNumerically("~", 60.0, 0.01))
	})
})

var _ = Describe("IndexConfirmedRecords", func() {
	It("indexes confirmed records matching sourceVersion into ByIntervalID and ByMovementLoad", func() {
		idx := fatigue.IndexConfirmedRecords([]db.PerformanceRecord{
			{
				IntervalID: "interval-1", SourceVersion: "src-v1", Status: "confirmed", Outcome: "completed",
				Movement: "Squat Clean", Reps: workoutprogress.IntPtr(10),
				LoadKG: workoutprogress.Float64Ptr(61.2), LoadBasis: workoutprogress.StringPtr("total"),
			},
		}, "src-v1")

		Expect(idx.ByIntervalID).To(HaveKey("interval-1"))
		load, ok := idx.ByMovementLoad[movement.NormalizeKey("Squat Clean")]
		Expect(ok).To(BeTrue())
		Expect(load.KG).To(BeNumerically("~", 61.2, 0.01))
		Expect(load.Basis).To(Equal("total"))
	})

	It("ignores records with mismatched sourceVersion, empty sourceVersion, or non-confirmed status", func() {
		records := []db.PerformanceRecord{
			{
				IntervalID: "interval-1", SourceVersion: "stale-hash", Status: "confirmed", Outcome: "completed",
				Movement: "Power Clean", LoadKG: workoutprogress.Float64Ptr(60.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
			},
			{
				IntervalID: "interval-2", SourceVersion: "src-v1", Status: "needs_confirmation", Outcome: "completed",
				Movement: "Power Clean", LoadKG: workoutprogress.Float64Ptr(60.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
			},
			{
				IntervalID: "interval-empty", SourceVersion: "", Status: "confirmed", Outcome: "completed",
				Movement: "Power Clean", LoadKG: workoutprogress.Float64Ptr(60.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
			},
		}

		idx := fatigue.IndexConfirmedRecords(records, "src-v1")
		Expect(idx.ByIntervalID).To(BeEmpty())
		Expect(idx.ByMovementLoad).To(BeEmpty())

		emptySrc := fatigue.IndexConfirmedRecords(records, "")
		Expect(emptySrc.ByIntervalID).To(BeEmpty())
		Expect(emptySrc.ByMovementLoad).To(BeEmpty())
	})

	It("keeps outcome=rest in ByIntervalID for skipping while excluding rest and averaging multiple weights in ByMovementLoad", func() {
		idx := fatigue.IndexConfirmedRecords([]db.PerformanceRecord{
			{
				IntervalID: "interval-rest", SourceVersion: "src-v1", Status: "confirmed", Outcome: "rest",
				Movement: "Power Clean", LoadKG: workoutprogress.Float64Ptr(99.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
			},
			{
				IntervalID: "interval-a", SourceVersion: "src-v1", Status: "confirmed", Outcome: "completed",
				Movement: "Squat Clean", LoadKG: workoutprogress.Float64Ptr(60.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
			},
			{
				IntervalID: "interval-b", SourceVersion: "src-v1", Status: "confirmed", Outcome: "completed",
				Movement: "Squat Clean", LoadKG: workoutprogress.Float64Ptr(80.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
			},
			{
				IntervalID: "interval-ok", SourceVersion: "src-v1", Status: "confirmed", Outcome: "completed",
				Movement: "Front Squat", LoadKG: workoutprogress.Float64Ptr(70.0), LoadBasis: workoutprogress.StringPtr(fatigue.LoadBasisTotal),
			},
		}, "src-v1")

		Expect(idx.ByIntervalID).To(HaveKey("interval-rest"))
		Expect(idx.ByMovementLoad).NotTo(HaveKey(movement.NormalizeKey("Power Clean")))

		scLoad, ok := idx.ByMovementLoad[movement.NormalizeKey("Squat Clean")]
		Expect(ok).To(BeTrue())
		Expect(scLoad.KG).To(BeNumerically("~", 70.0, 0.01))
		Expect(scLoad.Basis).To(Equal(fatigue.LoadBasisTotal))

		fsLoad, ok := idx.ByMovementLoad[movement.NormalizeKey("Front Squat")]
		Expect(ok).To(BeTrue())
		Expect(fsLoad.KG).To(BeNumerically("~", 70.0, 0.01))
	})
})

var _ = Describe("ComputeIntervalRawStrain", func() {
	emptyConfirmed := fatigue.ConfirmedRecordIndex{
		ByIntervalID:   map[string]db.PerformanceRecord{},
		ByMovementLoad: map[string]fatigue.ResolvedLoad{},
	}

	It("computes higher raw strain for Back Squat than Air Squat at equal reps", func() {
		airIn := makeRepInterval("interval-1", "Air Squat", 0, 24, 2.0, nil)
		backIn := makeRepInterval("interval-1", "Back Squat", 0, 24, 2.0, nil)

		airMov, airStrain, ok := fatigue.ComputeIntervalRawStrain(airIn, emptyConfirmed, nil, nil)
		Expect(ok).To(BeTrue())
		Expect(airMov).To(Equal("Air Squat"))

		backMov, backStrain, ok := fatigue.ComputeIntervalRawStrain(backIn, emptyConfirmed, nil, nil)
		Expect(ok).To(BeTrue())
		Expect(backMov).To(Equal("Back Squat"))
		Expect(backStrain).To(BeNumerically(">", airStrain+20.0))
	})

	It("computes duration strain for TimedOnly movements and 0-rep intervals", func() {
		rowIn := workoutprogress.Interval{
			ID: "interval-1", Start: 0, End: 248, Activity: "exercise", Movement: "Row",
			RepEvents: buildTimedEvent("Row", 0, 248),
		}
		sitIn := workoutprogress.Interval{
			ID: "interval-2", Start: 0, End: 168, Activity: "exercise", Movement: "Sit-up",
			RepEvents: []activity.Observation{},
		}

		_, rowStrain, ok := fatigue.ComputeIntervalRawStrain(rowIn, emptyConfirmed, nil, nil)
		Expect(ok).To(BeTrue())
		Expect(rowStrain).To(BeNumerically(">", 40.0))

		_, sitStrain, ok := fatigue.ComputeIntervalRawStrain(sitIn, emptyConfirmed, nil, nil)
		Expect(ok).To(BeTrue())
		Expect(sitStrain).To(BeNumerically(">", 20.0))
	})

	It("returns ok=false for rest, unknown, and non-load intervals", func() {
		for _, in := range []workoutprogress.Interval{
			{ID: "r1", Start: 0, End: 30, Activity: "rest"},
			{ID: "u1", Start: 0, End: 30, Activity: "unknown"},
			{ID: "m1", Start: 0, End: 20, Activity: "exercise", Movement: "Quadruped Hold"},
			{ID: "m2", Start: 0, End: 17, Activity: "exercise", Movement: "Runner's Lunge"},
		} {
			_, _, ok := fatigue.ComputeIntervalRawStrain(in, emptyConfirmed, nil, nil)
			Expect(ok).To(BeFalse(), in.ID)
		}
	})

	It("applies confirmed ByIntervalID overrides for reps, zero-rep skip, and outcome=rest", func() {
		in := makeRepInterval("interval-1", "Power Clean", 0, 3, 2.0, nil)
		_, baseStrain, ok := fatigue.ComputeIntervalRawStrain(in, emptyConfirmed, nil, nil)
		Expect(ok).To(BeTrue())

		// Confirmed 15 reps overrides 3 observed reps -> 5x strain
		repOverride := fatigue.ConfirmedRecordIndex{
			ByIntervalID: map[string]db.PerformanceRecord{
				"interval-1": {ID: 1, IntervalID: "interval-1", Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Reps: workoutprogress.IntPtr(15)},
			},
			ByMovementLoad: map[string]fatigue.ResolvedLoad{},
		}
		_, got15, ok := fatigue.ComputeIntervalRawStrain(in, repOverride, nil, nil)
		Expect(ok).To(BeTrue())
		Expect(got15).To(BeNumerically("~", baseStrain*5.0, 0.1))

		// Confirmed 0 reps must NOT fall back to duration
		zeroOverride := fatigue.ConfirmedRecordIndex{
			ByIntervalID: map[string]db.PerformanceRecord{
				"interval-1": {ID: 2, IntervalID: "interval-1", Status: "confirmed", Outcome: "completed", Movement: "Power Clean", Reps: workoutprogress.IntPtr(0)},
			},
			ByMovementLoad: map[string]fatigue.ResolvedLoad{},
		}
		_, _, ok = fatigue.ComputeIntervalRawStrain(in, zeroOverride, nil, nil)
		Expect(ok).To(BeFalse())

		// Confirmed outcome=rest skips interval
		restOverride := fatigue.ConfirmedRecordIndex{
			ByIntervalID: map[string]db.PerformanceRecord{
				"interval-1": {ID: 3, IntervalID: "interval-1", Status: "confirmed", Outcome: "rest", Movement: "Power Clean"},
			},
			ByMovementLoad: map[string]fatigue.ResolvedLoad{},
		}
		_, _, ok = fatigue.ComputeIntervalRawStrain(in, restOverride, nil, nil)
		Expect(ok).To(BeFalse())
	})

	It("resolves 4-tier load priority: confirmed interval > confirmed movement > interval.Load > normalizedLoads > 1.0x", func() {
		baseIn := makeRepInterval("interval-1", "Back Squat", 0, 10, 3.0, nil)
		withInLoad := makeRepInterval("interval-1", "Back Squat", 0, 10, 3.0, &workoutprogress.Load{
			Value: 100, Unit: "kg", Basis: "total", Status: "pending_confirmation",
		})
		normHeavy := map[string]float64{movement.NormalizeKey("Back Squat"): 100.0}
		normLight := map[string]float64{movement.NormalizeKey("Back Squat"): 25.0}

		// Tier 4 vs Tier 3
		_, sDefault, ok := fatigue.ComputeIntervalRawStrain(baseIn, emptyConfirmed, nil, nil)
		Expect(ok).To(BeTrue())
		_, sNormLight, ok := fatigue.ComputeIntervalRawStrain(baseIn, emptyConfirmed, normLight, nil)
		Expect(ok).To(BeTrue())
		Expect(sNormLight).To(BeNumerically("<", sDefault))

		// Tier 2 (interval.Load 100kg) beats Tier 3 (normLight 25kg)
		_, sTier2, ok := fatigue.ComputeIntervalRawStrain(withInLoad, emptyConfirmed, normLight, nil)
		Expect(ok).To(BeTrue())
		Expect(sTier2).To(BeNumerically(">", sDefault))

		// Tier 1b (same-session confirmed movement 25kg) beats Tier 2 (interval.Load 100kg)
		movConfirmed := fatigue.ConfirmedRecordIndex{
			ByIntervalID:   map[string]db.PerformanceRecord{},
			ByMovementLoad: map[string]fatigue.ResolvedLoad{movement.NormalizeKey("Back Squat"): {KG: 25.0, Basis: "total"}},
		}
		_, sTier1b, ok := fatigue.ComputeIntervalRawStrain(withInLoad, movConfirmed, normHeavy, nil)
		Expect(ok).To(BeTrue())
		Expect(sTier1b).To(Equal(sNormLight))

		// Tier 1a (confirmed interval 100kg) beats Tier 1b (25kg)
		idConfirmed := fatigue.ConfirmedRecordIndex{
			ByIntervalID: map[string]db.PerformanceRecord{
				"interval-1": {IntervalID: "interval-1", Status: "confirmed", Outcome: "completed", Movement: "Back Squat", LoadKG: workoutprogress.Float64Ptr(100.0), LoadBasis: workoutprogress.StringPtr("total")},
			},
			ByMovementLoad: map[string]fatigue.ResolvedLoad{movement.NormalizeKey("Back Squat"): {KG: 25.0, Basis: "total"}},
		}
		_, sTier1a, ok := fatigue.ComputeIntervalRawStrain(baseIn, idConfirmed, normLight, nil)
		Expect(ok).To(BeTrue())
		Expect(sTier1a).To(Equal(sTier2))
	})
})
