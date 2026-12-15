package controllers

import (
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

var _ = Describe("applyWODActivityTotals", func() {
	var session db.Session
	var result db.AnalysisResult

	review := func() activity.Summary {
		return activity.Summary{
			Available:       true,
			SourceVersion:   "chunks",
			MediaGeneration: "42",
			ReviewState:     "partial",
			Movements: []activity.Total{
				{Movement: "Clean & Jerk", Unit: "reps", Count: 14},
				{Movement: "Power Clean", Unit: "reps", Count: 13},
				{Movement: "Push Jerk", Unit: "reps", Count: 9},
				{Movement: "Power Snatch", Unit: "reps", Count: 2},
				{Movement: "Push Press", Unit: "reps", Count: 1},
			},
			Unassessed: []activity.Gap{{ChunkID: 7, Clock: "media", Reason: "incomplete_cycle"}},
			Reviews:    []activity.ReviewedChunk{{ChunkID: 7, State: "completed"}},
		}
	}

	grace := func(extra ...workoutprogress.Gap) db.NullableJSONDocument {
		bout := workoutprogress.Interval{
			Start:    20,
			End:      300,
			Activity: "exercise",
			Movement: "Clean & Jerk",
		}
		for i := range 28 {
			start := float64(20 + i*10)
			bout.RepEvents = append(bout.RepEvents, activity.Observation{
				Movement: bout.Movement,
				Unit:     "reps",
				Start:    start,
				End:      start + 3,
				Complete: true,
				Evidence: "clean to overhead lockout",
			})
		}
		gaps := []workoutprogress.Gap{{Clock: "media", Start: 0, End: 20, Reason: "skipped_non_exercise"}}
		raw, err := json.Marshal(workoutprogress.Build([]workoutprogress.Interval{bout}, append(gaps, extra...), "video"))
		Expect(err).NotTo(HaveOccurred())
		return raw
	}

	BeforeEach(func() {
		session = db.Session{ProfileID: 10, WorkoutType: "wod"}
		result = db.AnalysisResult{
			ProfileID:       session.ProfileID,
			AnalysisType:    db.AnalysisTypeWOD,
			Status:          "COMPLETED",
			WorkoutProgress: grace(),
			SessionScore: `{
				"evaluation_version": 1,
				"evidence_status": "complete",
				"wod_start": {"status": "confirmed", "seconds": 20, "end_seconds": 300}
			}`,
		}
	})

	DescribeTable("uses the 28 observed Grace cycles without changing review evidence or state",
		func(history bool) {
			summary, expected := review(), review()
			if history {
				result.SetFatigueWorkoutProgress(result.WorkoutProgress)
				result.WorkoutProgress = nil
				summary.Reviews, expected.Reviews = []activity.ReviewedChunk{}, []activity.ReviewedChunk{}
			}
			applyWODActivityTotals(&summary, &session, &result)
			expected.Movements = []activity.Total{{Movement: "Clean & Jerk", Unit: "reps", Count: 28}}
			expected.TotalsSource = "workout_progress"
			Expect(summary).To(Equal(expected))
		},
		Entry("GET activity-summary", false),
		Entry("compact history", true),
	)

	expectReviewUnchanged := func() {
		summary := review()
		applyWODActivityTotals(&summary, &session, &result)
		Expect(summary).To(Equal(review()))
	}

	It("keeps the review without a valid WOD score", func() {
		result.SessionScore = "{}"
		expectReviewUnchanged()
	})

	It("keeps the review when the WOD score marks coverage as partial", func() {
		result.SessionScore = strings.Replace(result.SessionScore, "complete", "partial", 1)
		expectReviewUnchanged()
	})

	It("keeps the review when progress has a gap despite a complete score", func() {
		result.WorkoutProgress = grace(workoutprogress.Gap{
			Clock:  "media",
			Start:  69,
			End:    70,
			Reason: "incomplete_cycle",
		})
		expectReviewUnchanged()
	})

	It("keeps the review for a warmup", func() {
		session.WorkoutType = "warmup"
		expectReviewUnchanged()
	})
})
