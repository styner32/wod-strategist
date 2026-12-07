package video_analysis

import (
	"fmt"
	"reflect"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/genai"
)

var _ = Describe("BuildChunkResponseSchema", func() {
	It("builds the minimal core schema with required fields and omits disabled feature sections", func() {
		schema := BuildChunkResponseSchema(ChunkAnalysisOptions{})
		Expect(schema).NotTo(BeNil())
		Expect(schema.Type).To(Equal(genai.TypeObject))
		Expect(schema.Required).To(ConsistOf("has_exercise", "exercise_type", "coaching_feedback", "observed_signals", "target_person"))
		Expect(schema.PropertyOrdering).To(Equal([]string{"has_exercise", "exercise_type", "coaching_feedback", "observed_signals", "target_person"}))

		schema.Required[0] = "mutated"
		Expect(schema.PropertyOrdering[0]).To(Equal("has_exercise"))
		schema.Required[0] = "has_exercise"

		Expect(schema.Properties).To(HaveKey("has_exercise"))
		Expect(schema.Properties["has_exercise"].Type).To(Equal(genai.TypeBoolean))
		Expect(schema.Properties).To(HaveKey("exercise_type"))
		Expect(schema.Properties["exercise_type"].Type).To(Equal(genai.TypeString))
		Expect(schema.Properties).To(HaveKey("coaching_feedback"))
		Expect(schema.Properties["coaching_feedback"].Type).To(Equal(genai.TypeString))

		obsSignals := schema.Properties["observed_signals"]
		Expect(obsSignals).NotTo(BeNil())
		Expect(obsSignals.Type).To(Equal(genai.TypeObject))
		Expect(obsSignals.Nullable).NotTo(BeNil())
		Expect(*obsSignals.Nullable).To(BeTrue())
		Expect(obsSignals.Properties).To(HaveKey("movement"))
		Expect(obsSignals.Properties).To(HaveKey("activity_state"))
		Expect(obsSignals.Properties["activity_state"].Enum).To(ConsistOf("exercise", "walking", "rest_setup", "unknown"))
		Expect(obsSignals.Properties).To(HaveKey("set_duration_s"))
		Expect(obsSignals.Properties).To(HaveKey("rep_count"))
		Expect(obsSignals.Properties).To(HaveKey("avg_cadence_s"))
		Expect(obsSignals.Properties).To(HaveKey("exertion_estimate"))
		Expect(obsSignals.Properties).To(HaveKey("form_issues_seen"))
		Expect(obsSignals.Properties).To(HaveKey("fatigue_visually_established"))
		Expect(obsSignals.Properties).To(HaveKey("fatigue_evidence_types"))
		Expect(obsSignals.Properties).To(HaveKey("fatigue_evidence"))

		tp := schema.Properties["target_person"]
		Expect(tp).NotTo(BeNil())
		Expect(tp.Type).To(Equal(genai.TypeObject))
		Expect(tp.Nullable).NotTo(BeNil())
		Expect(*tp.Nullable).To(BeTrue())
		Expect(tp.Properties).To(HaveKey("matched_cues"))
		Expect(tp.Properties).To(HaveKey("ambiguous"))
		Expect(tp.Properties).To(HaveKey("confidence"))
		Expect(tp.Properties).NotTo(HaveKey("boxes"))
		Expect(tp.Properties).NotTo(HaveKey("frame_region"))
		Expect(tp.Properties).NotTo(HaveKey("station"))

		Expect(schema.Properties).NotTo(HaveKey("capture_assessment"))
		Expect(schema.Properties).NotTo(HaveKey("movement_observations"))
	})

	It("adds tracking box, frame_region, and station properties when TrackingContinuityEnabled is true", func() {
		schema := BuildChunkResponseSchema(ChunkAnalysisOptions{TrackingContinuityEnabled: true})
		tp := schema.Properties["target_person"]
		Expect(tp).NotTo(BeNil())
		Expect(tp.Properties).To(HaveKey("boxes"))
		Expect(tp.Properties["boxes"].Type).To(Equal(genai.TypeArray))
		Expect(tp.Properties["boxes"].Items).NotTo(BeNil())
		Expect(tp.Properties["boxes"].Items.Type).To(Equal(genai.TypeObject))
		Expect(tp.Properties["boxes"].Items.Properties).To(HaveKey("t"))
		Expect(tp.Properties["boxes"].Items.Properties["t"].Type).To(Equal(genai.TypeNumber))
		Expect(tp.Properties["boxes"].Items.Properties).To(HaveKey("box_2d"))
		Expect(tp.Properties["boxes"].Items.Properties["box_2d"].Type).To(Equal(genai.TypeArray))
		Expect(tp.Properties["boxes"].Items.Properties["box_2d"].Items).NotTo(BeNil())
		Expect(tp.Properties["boxes"].Items.Properties["box_2d"].Items.Type).To(Equal(genai.TypeNumber))

		Expect(tp.Properties).To(HaveKey("frame_region"))
		Expect(tp.Properties["frame_region"].Type).To(Equal(genai.TypeString))
		Expect(tp.Properties["frame_region"].Nullable).NotTo(BeNil())
		Expect(*tp.Properties["frame_region"].Nullable).To(BeTrue())
		Expect(tp.Properties["frame_region"].Enum).To(ConsistOf("left", "center", "right"))

		Expect(tp.Properties).To(HaveKey("station"))
		Expect(tp.Properties["station"].Type).To(Equal(genai.TypeString))
	})

	It("includes capture_assessment schema only when CaptureFeedbackEnabled is true", func() {
		schema := BuildChunkResponseSchema(ChunkAnalysisOptions{CaptureFeedbackEnabled: true})
		Expect(schema.Required).To(ContainElement("capture_assessment"))
		ca := schema.Properties["capture_assessment"]
		Expect(ca).NotTo(BeNil())
		Expect(ca.Type).To(Equal(genai.TypeObject))
		Expect(ca.Nullable).To(BeNil())
		Expect(ca.Required).To(ConsistOf("state", "issue", "evidence", "advice"))
		Expect(ca.PropertyOrdering).To(Equal([]string{"state", "issue", "evidence", "advice"}))

		Expect(ca.Properties["state"]).NotTo(BeNil())
		Expect(ca.Properties["state"].Enum).To(ConsistOf("good", "needs_adjustment", "unknown"))
		Expect(ca.Properties["issue"]).NotTo(BeNil())
		Expect(ca.Properties["issue"].Nullable).NotTo(BeNil())
		Expect(*ca.Properties["issue"].Nullable).To(BeTrue())
		Expect(ca.Properties["issue"].Enum).To(ConsistOf("tilt", "viewpoint", "framing", "occlusion", "dark", "backlight"))
		Expect(ca.Properties["evidence"]).NotTo(BeNil())
		Expect(ca.Properties["evidence"].Type).To(Equal(genai.TypeString))

		advice := ca.Properties["advice"]
		Expect(advice).NotTo(BeNil())
		Expect(advice.Properties["ko"]).NotTo(BeNil())
		Expect(advice.Properties["ko"].Type).To(Equal(genai.TypeString))
		Expect(advice.Properties["en"]).NotTo(BeNil())
		Expect(advice.Properties["en"].Type).To(Equal(genai.TypeString))
	})

	It("includes movement_observations schema only when ActivityCountingEnabled is true", func() {
		schema := BuildChunkResponseSchema(ChunkAnalysisOptions{ActivityCountingEnabled: true})
		Expect(schema.Required).To(ContainElement("movement_observations"))
		mo := schema.Properties["movement_observations"]
		Expect(mo).NotTo(BeNil())
		Expect(mo.Type).To(Equal(genai.TypeObject))
		Expect(mo.Nullable).To(BeNil())
		Expect(mo.Required).To(ConsistOf("target_state", "activity_state", "events", "unassessed"))
		Expect(mo.PropertyOrdering).To(Equal([]string{"target_state", "activity_state", "events", "unassessed"}))

		Expect(mo.Properties).NotTo(HaveKey("version"))
		Expect(mo.Properties["target_state"]).NotTo(BeNil())
		Expect(mo.Properties["target_state"].Enum).To(ConsistOf("identified", "ambiguous", "not_visible", "unknown"))
		Expect(mo.Properties["activity_state"]).NotTo(BeNil())
		Expect(mo.Properties["activity_state"].Enum).To(ConsistOf("exercise", "rest", "unknown"))

		events := mo.Properties["events"]
		Expect(events).NotTo(BeNil())
		Expect(events.Type).To(Equal(genai.TypeArray))
		Expect(events.Items).NotTo(BeNil())
		Expect(events.Items.Properties).To(HaveKey("movement"))
		Expect(events.Items.Properties).To(HaveKey("unit"))
		Expect(events.Items.Properties["unit"].Enum).To(ConsistOf("reps", "seconds"))
		Expect(events.Items.Properties).To(HaveKey("start_secs"))
		Expect(events.Items.Properties).To(HaveKey("end_secs"))
		Expect(events.Items.Properties).To(HaveKey("complete"))
		Expect(events.Items.Properties).To(HaveKey("evidence"))

		unassessed := mo.Properties["unassessed"]
		Expect(unassessed).NotTo(BeNil())
		Expect(unassessed.Type).To(Equal(genai.TypeArray))
		Expect(unassessed.Items).NotTo(BeNil())
		Expect(unassessed.Items.Properties).To(HaveKey("start_secs"))
		Expect(unassessed.Items.Properties).To(HaveKey("end_secs"))
		Expect(unassessed.Items.Properties).To(HaveKey("reason"))
		Expect(unassessed.Items.Properties).To(HaveKey("movement"))
		Expect(unassessed.Items.Properties["movement"].Nullable).NotTo(BeNil())
		Expect(*unassessed.Items.Properties["movement"].Nullable).To(BeTrue())
	})

	It("satisfies all Gemini response_schema invariants under every feature flag combination", func() {
		var assertValidGeminiSchema func(path string, s *genai.Schema)
		assertValidGeminiSchema = func(path string, s *genai.Schema) {
			if s == nil {
				return
			}
			for i, v := range s.Enum {
				Expect(v).NotTo(BeEmpty(), "empty enum at %s[%d]", path, i)
			}
			if s.Type == genai.TypeObject && len(s.Properties) > 0 {
				expectedKeys := make([]string, 0, len(s.Properties))
				for k := range s.Properties {
					expectedKeys = append(expectedKeys, k)
				}
				Expect(s.Required).To(HaveLen(len(expectedKeys)), "required length mismatch at %s", path)
				Expect(s.Required).To(ConsistOf(expectedKeys), "required keys mismatch at %s", path)
				Expect(s.PropertyOrdering).To(HaveLen(len(expectedKeys)), "propertyOrdering length mismatch at %s", path)
				Expect(s.PropertyOrdering).To(ConsistOf(expectedKeys), "propertyOrdering keys mismatch at %s", path)
			}
			if s.Type == genai.TypeInteger || s.Type == genai.TypeNumber {
				Expect(s.Minimum).NotTo(BeNil(), "missing minimum at %s", path)
				Expect(s.Maximum).NotTo(BeNil(), "missing maximum at %s", path)
				Expect(*s.Minimum).To(BeNumerically("<=", *s.Maximum), "invalid bounds at %s", path)
			}
			for k, child := range s.Properties {
				assertValidGeminiSchema(path+"."+k, child)
			}
			assertValidGeminiSchema(path+"[]", s.Items)
			for i, sub := range s.AnyOf {
				assertValidGeminiSchema(fmt.Sprintf("%s.anyOf[%d]", path, i), sub)
			}
		}

		for _, opts := range []ChunkAnalysisOptions{
			{},
			{TrackingContinuityEnabled: true},
			{CaptureFeedbackEnabled: true},
			{ActivityCountingEnabled: true},
			{
				TrackingContinuityEnabled: true,
				CaptureFeedbackEnabled:    true,
				ActivityCountingEnabled:   true,
				ContextualCoachingEnabled: true,
			},
		} {
			assertValidGeminiSchema("root", BuildChunkResponseSchema(opts))
		}
	})

	It("keeps BuildChunkResponseSchema top-level keys aligned with structuredChunkResponse JSON tags", func() {
		full := BuildChunkResponseSchema(ChunkAnalysisOptions{
			TrackingContinuityEnabled: true,
			CaptureFeedbackEnabled:    true,
			ActivityCountingEnabled:   true,
		})

		schemaKeys := make([]string, 0, len(full.Properties))
		for key := range full.Properties {
			schemaKeys = append(schemaKeys, key)
		}

		rt := reflect.TypeOf(structuredChunkResponse{})
		structKeys := make([]string, 0, rt.NumField())
		for i := range rt.NumField() {
			tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
			if tag == "" || tag == "-" {
				continue
			}
			structKeys = append(structKeys, tag)
		}

		Expect(schemaKeys).To(ConsistOf(structKeys))
	})

	It("builds standalone movement_observations schema for activity review and defaults non-positive maxTimestampSecs", func() {
		reviewSchema := BuildMovementObservationsSchema(ActivityReviewMaxTimestampSecs)
		Expect(reviewSchema).NotTo(BeNil())
		Expect(reviewSchema.Type).To(Equal(genai.TypeObject))
		Expect(reviewSchema.Required).To(ConsistOf("target_state", "activity_state", "events", "unassessed"))
		Expect(reviewSchema.PropertyOrdering).To(Equal([]string{"target_state", "activity_state", "events", "unassessed"}))
		Expect(reviewSchema.Properties).NotTo(HaveKey("version"))

		// Verify independent Required/PropertyOrdering slices.
		reviewSchema.Required[0] = "mutated"
		Expect(reviewSchema.PropertyOrdering[0]).To(Equal("target_state"))
		reviewSchema.Required[0] = "target_state"

		events := reviewSchema.Properties["events"].Items
		Expect(events).NotTo(BeNil())
		Expect(*events.Properties["start_secs"].Minimum).To(Equal(0.0))
		Expect(*events.Properties["start_secs"].Maximum).To(Equal(ActivityReviewMaxTimestampSecs))
		Expect(*events.Properties["end_secs"].Minimum).To(Equal(0.0))
		Expect(*events.Properties["end_secs"].Maximum).To(Equal(ActivityReviewMaxTimestampSecs))

		unassessed := reviewSchema.Properties["unassessed"].Items
		Expect(unassessed).NotTo(BeNil())
		Expect(*unassessed.Properties["start_secs"].Minimum).To(Equal(0.0))
		Expect(*unassessed.Properties["start_secs"].Maximum).To(Equal(ActivityReviewMaxTimestampSecs))
		Expect(*unassessed.Properties["end_secs"].Minimum).To(Equal(0.0))
		Expect(*unassessed.Properties["end_secs"].Maximum).To(Equal(ActivityReviewMaxTimestampSecs))
		Expect(unassessed.Properties["movement"].Nullable).NotTo(BeNil())
		Expect(*unassessed.Properties["movement"].Nullable).To(BeTrue())

		defaultSchema := BuildMovementObservationsSchema(0)
		Expect(*defaultSchema.Properties["events"].Items.Properties["start_secs"].Maximum).To(Equal(ChunkMaxTimestampSecs))
		Expect(*defaultSchema.Properties["unassessed"].Items.Properties["end_secs"].Maximum).To(Equal(ChunkMaxTimestampSecs))
	})
})
