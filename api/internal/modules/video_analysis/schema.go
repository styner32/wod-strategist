package video_analysis

import (
	"encoding/json"

	"google.golang.org/genai"
)

type structuredChunkResponse struct {
	HasExercise          *bool           `json:"has_exercise"`
	ExerciseType         string          `json:"exercise_type"`
	CoachingFeedback     string          `json:"coaching_feedback"`
	ObservedSignals      json.RawMessage `json:"observed_signals"`
	TargetPerson         json.RawMessage `json:"target_person"`
	CaptureAssessment    json.RawMessage `json:"capture_assessment"`
	MovementObservations json.RawMessage `json:"movement_observations"`
}

func BuildChunkResponseSchema(opts ChunkAnalysisOptions) *genai.Schema {
	schema := &genai.Schema{
		Type:     genai.TypeObject,
		Required: []string{"has_exercise", "exercise_type", "coaching_feedback"},
		Properties: map[string]*genai.Schema{
			"has_exercise":      {Type: genai.TypeBoolean},
			"exercise_type":     {Type: genai.TypeString},
			"coaching_feedback": {Type: genai.TypeString},
			"observed_signals": {Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
				"movement":                     {Type: genai.TypeString},
				"activity_state":               {Type: genai.TypeString, Enum: []string{"exercise", "walking", "rest_setup", "unknown"}},
				"set_duration_s":               {Type: genai.TypeNumber},
				"rep_count":                    {Type: genai.TypeInteger},
				"avg_cadence_s":                {Type: genai.TypeNumber},
				"exertion_estimate":            {Type: genai.TypeString},
				"form_issues_seen":             {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
				"fatigue_visually_established": {Type: genai.TypeBoolean},
				"fatigue_evidence_types":       {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
				"fatigue_evidence":             {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
			}},
			"target_person": {Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
				"matched_cues": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
				"ambiguous":    {Type: genai.TypeBoolean},
				"confidence":   {Type: genai.TypeNumber},
			}},
		},
	}

	if opts.TrackingContinuityEnabled {
		schema.Properties["target_person"].Properties["boxes"] = &genai.Schema{Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{
			"t":      {Type: genai.TypeNumber},
			"box_2d": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeNumber}},
		}}}
		schema.Properties["target_person"].Properties["frame_region"] = &genai.Schema{Type: genai.TypeString, Nullable: genai.Ptr(true), Enum: []string{"left", "center", "right"}}
		schema.Properties["target_person"].Properties["station"] = &genai.Schema{Type: genai.TypeString}
	}

	if opts.CaptureFeedbackEnabled {
		schema.Properties["capture_assessment"] = &genai.Schema{Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
			"state":    {Type: genai.TypeString, Enum: []string{"good", "needs_adjustment", "unknown"}},
			"issue":    {Type: genai.TypeString, Nullable: genai.Ptr(true), Enum: []string{"tilt", "viewpoint", "framing", "occlusion", "dark", "backlight"}},
			"evidence": {Type: genai.TypeString},
			"advice": {Type: genai.TypeObject, Properties: map[string]*genai.Schema{
				"ko": {Type: genai.TypeString},
				"en": {Type: genai.TypeString},
			}},
		}}
	}

	if opts.ActivityCountingEnabled {
		schema.Properties["movement_observations"] = &genai.Schema{Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
			"version":        {Type: genai.TypeInteger},
			"target_state":   {Type: genai.TypeString, Enum: []string{"identified", "ambiguous", "not_visible", "unknown"}},
			"activity_state": {Type: genai.TypeString, Enum: []string{"exercise", "rest", "unknown"}},
			"events": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{
				"movement":   {Type: genai.TypeString},
				"unit":       {Type: genai.TypeString, Enum: []string{"reps", "seconds"}},
				"start_secs": {Type: genai.TypeNumber},
				"end_secs":   {Type: genai.TypeNumber},
				"complete":   {Type: genai.TypeBoolean},
				"evidence":   {Type: genai.TypeString},
			}}},
			"unassessed": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{
				"start_secs": {Type: genai.TypeNumber},
				"end_secs":   {Type: genai.TypeNumber},
				"reason":     {Type: genai.TypeString},
				"movement":   {Type: genai.TypeString},
			}}},
		}}
	}

	return schema
}
