package video_analysis

import (
	"encoding/json"

	"google.golang.org/genai"
)

// ChunkMaxOutputTokens bounds per-chunk Gemini generation (thinking + candidate tokens)
// to prevent unconstrained numeric repetition loops when response_schema is attached.
const ChunkMaxOutputTokens int32 = 4096

// ChunkMaxTimestampSecs bounds timestamps encoded in chunk-local structured outputs.
const ChunkMaxTimestampSecs = 600.0

// ActivityReviewMaxTimestampSecs bounds absolute media timestamps in post-recording
// activity:review outputs across multi-minute workout videos (up to 90m+ sessions).
const ActivityReviewMaxTimestampSecs = 86400.0

// ActivityReviewMaxOutputTokens bounds per-window activity:review Gemini generation
// (thinking + candidate tokens) while leaving headroom for dense 50s review windows.
const ActivityReviewMaxOutputTokens int32 = 8192

type structuredChunkResponse struct {
	HasExercise          *bool           `json:"has_exercise"`
	ExerciseType         string          `json:"exercise_type"`
	CoachingFeedback     string          `json:"coaching_feedback"`
	ObservedSignals      json.RawMessage `json:"observed_signals"`
	TargetPerson         json.RawMessage `json:"target_person"`
	CaptureAssessment    json.RawMessage `json:"capture_assessment"`
	MovementObservations json.RawMessage `json:"movement_observations"`
}

func cloneSchemaKeys(keys []string) []string {
	return append([]string(nil), keys...)
}

// BuildBaseChunkResponseSchema builds the core structured response schema
// without live-tracking boxes or capture/movement observations (used by
// chunk debug re-analysis, whose prompt requests target_person: null).
func BuildBaseChunkResponseSchema() *genai.Schema {
	observedSignalKeys := []string{
		"movement",
		"activity_state",
		"set_duration_s",
		"rep_count",
		"avg_cadence_s",
		"exertion_estimate",
		"form_issues_seen",
		"fatigue_visually_established",
		"fatigue_evidence_types",
		"fatigue_evidence",
	}
	targetPersonKeys := []string{"matched_cues", "ambiguous", "confidence"}
	rootKeys := []string{"has_exercise", "exercise_type", "coaching_feedback", "observed_signals", "target_person"}

	return &genai.Schema{
		Type:             genai.TypeObject,
		PropertyOrdering: cloneSchemaKeys(rootKeys),
		Required:         cloneSchemaKeys(rootKeys),
		Properties: map[string]*genai.Schema{
			"has_exercise":      {Type: genai.TypeBoolean},
			"exercise_type":     {Type: genai.TypeString},
			"coaching_feedback": {Type: genai.TypeString},
			"observed_signals": {
				Type:             genai.TypeObject,
				Nullable:         genai.Ptr(true),
				PropertyOrdering: cloneSchemaKeys(observedSignalKeys),
				Required:         cloneSchemaKeys(observedSignalKeys),
				Properties: map[string]*genai.Schema{
					"movement":                     {Type: genai.TypeString},
					"activity_state":               {Type: genai.TypeString, Enum: []string{"exercise", "walking", "rest_setup", "unknown"}},
					"set_duration_s":               {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(600.0)},
					"rep_count":                    {Type: genai.TypeInteger, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(200.0)},
					"avg_cadence_s":                {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(600.0)},
					"exertion_estimate":            {Type: genai.TypeString},
					"form_issues_seen":             {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
					"fatigue_visually_established": {Type: genai.TypeBoolean},
					"fatigue_evidence_types":       {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
					"fatigue_evidence":             {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
				},
			},
			"target_person": {
				Type:             genai.TypeObject,
				Nullable:         genai.Ptr(true),
				PropertyOrdering: cloneSchemaKeys(targetPersonKeys),
				Required:         cloneSchemaKeys(targetPersonKeys),
				Properties: map[string]*genai.Schema{
					"matched_cues": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
					"ambiguous":    {Type: genai.TypeBoolean},
					"confidence":   {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(1.0)},
				},
			},
		},
	}
}

// BuildChunkResponseSchema builds the full structured Gemini response_schema
// for live chunk analysis (including tracking boxes, capture assessment, and
// movement observations).
func BuildChunkResponseSchema() *genai.Schema {
	schema := BuildBaseChunkResponseSchema()

	boxKeys := []string{"t", "box_2d"}
	tp := schema.Properties["target_person"]
	tp.Properties["boxes"] = &genai.Schema{
		Type: genai.TypeArray,
		Items: &genai.Schema{
			Type:             genai.TypeObject,
			PropertyOrdering: cloneSchemaKeys(boxKeys),
			Required:         cloneSchemaKeys(boxKeys),
			Properties: map[string]*genai.Schema{
				"t":      {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(600.0)},
				"box_2d": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(1000.0)}},
			},
		},
	}
	tp.Properties["frame_region"] = &genai.Schema{Type: genai.TypeString, Nullable: genai.Ptr(true), Enum: []string{"left", "center", "right"}}
	tp.Properties["station"] = &genai.Schema{Type: genai.TypeString}
	tp.Required = append(tp.Required, "boxes", "frame_region", "station")
	tp.PropertyOrdering = append(tp.PropertyOrdering, "boxes", "frame_region", "station")

	caKeys := []string{"state", "issue", "evidence", "advice"}
	adviceKeys := []string{"ko", "en"}
	schema.Properties["capture_assessment"] = &genai.Schema{
		Type:             genai.TypeObject,
		PropertyOrdering: cloneSchemaKeys(caKeys),
		Required:         cloneSchemaKeys(caKeys),
		Properties: map[string]*genai.Schema{
			"state":    {Type: genai.TypeString, Enum: []string{"good", "needs_adjustment", "unknown"}},
			"issue":    {Type: genai.TypeString, Nullable: genai.Ptr(true), Enum: []string{"tilt", "viewpoint", "framing", "occlusion", "dark", "backlight"}},
			"evidence": {Type: genai.TypeString},
			"advice": {
				Type:             genai.TypeObject,
				PropertyOrdering: cloneSchemaKeys(adviceKeys),
				Required:         cloneSchemaKeys(adviceKeys),
				Properties: map[string]*genai.Schema{
					"ko": {Type: genai.TypeString},
					"en": {Type: genai.TypeString},
				},
			},
		},
	}
	schema.Properties["movement_observations"] = BuildMovementObservationsSchema(ChunkMaxTimestampSecs)
	schema.Required = append(schema.Required, "capture_assessment", "movement_observations")
	schema.PropertyOrdering = append(schema.PropertyOrdering, "capture_assessment", "movement_observations")

	return schema
}

// BuildMovementObservationsSchema builds the Gemini response_schema for an
// activity.Observations payload (omitting constant version, which activity.Decode
// defaults to 1). Non-positive maxTimestampSecs defaults to ChunkMaxTimestampSecs.
func BuildMovementObservationsSchema(maxTimestampSecs float64) *genai.Schema {
	if maxTimestampSecs <= 0 {
		maxTimestampSecs = ChunkMaxTimestampSecs
	}
	moKeys := []string{"target_state", "activity_state", "events", "unassessed"}
	eventKeys := []string{"movement", "unit", "start_secs", "end_secs", "complete", "evidence"}
	unassessedKeys := []string{"start_secs", "end_secs", "reason", "movement"}
	return &genai.Schema{
		Type:             genai.TypeObject,
		PropertyOrdering: cloneSchemaKeys(moKeys),
		Required:         cloneSchemaKeys(moKeys),
		Properties: map[string]*genai.Schema{
			"target_state":   {Type: genai.TypeString, Enum: []string{"identified", "ambiguous", "not_visible", "unknown"}},
			"activity_state": {Type: genai.TypeString, Enum: []string{"exercise", "rest", "unknown"}},
			"events": {
				Type: genai.TypeArray,
				Items: &genai.Schema{
					Type:             genai.TypeObject,
					PropertyOrdering: cloneSchemaKeys(eventKeys),
					Required:         cloneSchemaKeys(eventKeys),
					Properties: map[string]*genai.Schema{
						"movement":   {Type: genai.TypeString},
						"unit":       {Type: genai.TypeString, Enum: []string{"reps", "seconds"}},
						"start_secs": {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(maxTimestampSecs)},
						"end_secs":   {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(maxTimestampSecs)},
						"complete":   {Type: genai.TypeBoolean},
						"evidence":   {Type: genai.TypeString},
					},
				},
			},
			"unassessed": {
				Type: genai.TypeArray,
				Items: &genai.Schema{
					Type:             genai.TypeObject,
					PropertyOrdering: cloneSchemaKeys(unassessedKeys),
					Required:         cloneSchemaKeys(unassessedKeys),
					Properties: map[string]*genai.Schema{
						"start_secs": {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(maxTimestampSecs)},
						"end_secs":   {Type: genai.TypeNumber, Minimum: genai.Ptr(0.0), Maximum: genai.Ptr(maxTimestampSecs)},
						"reason":     {Type: genai.TypeString},
						"movement":   {Type: genai.TypeString, Nullable: genai.Ptr(true)},
					},
				},
			},
		},
	}
}
