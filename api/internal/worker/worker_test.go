package worker

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
)

var _ = Describe("workoutTypeFromSessionID", func() {
	DescribeTable("reads the type prefix of current and legacy session IDs",
		func(sessionID, want string) {
			Expect(workoutTypeFromSessionID(sessionID)).To(Equal(want))
		},
		Entry("current warmup", "WARMUP-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF", WorkoutTypeWarmup),
		Entry("current wod", "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF", WorkoutTypeWOD),
		Entry("legacy warmup", "P12-WARMUP-2025-03-01-08-00", WorkoutTypeWarmup),
		Entry("legacy cooldown lowercase", "p7-cooldown-2025-02-01-07-30", WorkoutTypeCooldown),
		Entry("legacy accessory without profile", "ACCESSORY-2025-01-01-10-00", WorkoutTypeAccessory),
		Entry("legacy wod", "P3-WOD-2025-01-01-10-00", WorkoutTypeWOD),
		Entry("no type prefix", "session-hints", ""),
		Entry("type word later in the ID", "split-WARMUP-session", ""),
	)
})

var _ = Describe("getDetailFromProfile", func() {
	var w *Worker

	BeforeEach(func() {
		w = &Worker{}
	})

	It("returns empty string for a nil profile", func() {
		Expect(w.getDetailFromProfile(nil)).To(Equal(""))
	})

	It("formats full profile attributes when birthdate, height, and weight are present", func() {
		birthYear, birthMonth, birthDay := 1995, 3, 15
		heightCm := 168
		weightKg := 58.5
		gender := "female"

		detail := w.getDetailFromProfile(&db.Profile{
			BirthYear:    &birthYear,
			BirthMonth:   &birthMonth,
			BirthDay:     &birthDay,
			Gender:       &gender,
			HeightCm:     &heightCm,
			WeightKg:     &weightKg,
			FitnessLevel: "advanced",
		})
		Expect(detail).To(Equal("DOB: 1995-03-15, Gender: female, Height: 168cm, Weight: 58.5kg, Fitness Level: advanced"))
	})

	It("falls back to gender and fitness level when body metrics are missing", func() {
		gender := "male"

		detail := w.getDetailFromProfile(&db.Profile{
			Gender:       &gender,
			FitnessLevel: "beginner",
		})
		Expect(detail).To(Equal("Gender: male, Fitness Level: beginner"))
	})
})
