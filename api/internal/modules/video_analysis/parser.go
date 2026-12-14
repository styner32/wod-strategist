package video_analysis

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
)

// ParseChunkOptions configures feature-gated parsing behavior for a chunk response.
type ParseChunkOptions struct {
	DurationSecs            float64
	CaptureFeedbackEnabled  bool
	ActivityCountingEnabled bool
}

// ParsedChunkAnalysis contains all structured fields and cleaned coaching text extracted from a Gemini chunk response.
type ParsedChunkAnalysis struct {
	ExerciseType         string
	Output               string
	ObservedSignals      string
	TargetCues           string
	TargetConfidence     float64
	CaptureAssessment    db.NullableJSONDocument
	MovementObservations db.NullableJSONDocument
}

var (
	fencedBlocksRegex  = regexp.MustCompile("(?is)```([a-zA-Z0-9_]*)\\s*\\n?(.*?)```")
	exerciseTagRegex   = regexp.MustCompile(`(?i)\[EXERCISE:\s*([^\]]+)\]`)
	noExerciseTagRegex = regexp.MustCompile(`(?i)\[NO_EXERCISE\]`)

	allowedVisualFatigueEvidenceTypes = map[string]struct{}{
		"rep_slowdown":         {},
		"cadence_loss":         {},
		"range_of_motion_loss": {},
		"form_breakdown":       {},
	}
)

type scannedChunkBlocks struct {
	observedSignals      []string
	targetPerson         []string
	captureAssessment    []string
	movementObservations []string
	cleanText            string
}

func parseStructuredChunkResponse(raw string, opts ParseChunkOptions) (ParsedChunkAnalysis, bool) {
	candidate := unwrapJSONFence(raw)
	if !strings.HasPrefix(candidate, "{") {
		return ParsedChunkAnalysis{}, false
	}

	var doc structuredChunkResponse
	if err := json.Unmarshal([]byte(candidate), &doc); err != nil || doc.HasExercise == nil {
		return ParsedChunkAnalysis{}, false
	}

	exerciseType := ""
	output := ""
	observedSignals := "{}"
	if *doc.HasExercise {
		exerciseType = strings.TrimSpace(doc.ExerciseType)
		output = strings.TrimSpace(doc.CoachingFeedback)
		if blocks := rawJSONBlocks(doc.ObservedSignals); len(blocks) > 0 {
			observedSignals = SanitizeObservedSignals(blocks[0])
		}
	}

	targetCues, targetConfidence := parseTargetPersonBlocks(rawJSONBlocks(doc.TargetPerson))

	parsed := ParsedChunkAnalysis{
		ExerciseType:     exerciseType,
		Output:           output,
		ObservedSignals:  observedSignals,
		TargetCues:       targetCues,
		TargetConfidence: targetConfidence,
	}
	if opts.CaptureFeedbackEnabled {
		parsed.CaptureAssessment = parseCaptureAssessmentBlocks(rawJSONBlocks(doc.CaptureAssessment))
	}
	if opts.ActivityCountingEnabled {
		parsed.MovementObservations = parseMovementObservationBlocks(rawJSONBlocks(doc.MovementObservations), opts.DurationSecs, exerciseType)
	}
	return parsed, true
}

// ErrMalformedStructuredChunkResponse indicates the model emitted a structured JSON
// envelope (often truncated, wrong root type, or missing required keys) rather than legacy plain-text output.
var ErrMalformedStructuredChunkResponse = errors.New("malformed structured chunk JSON response")

func unwrapJSONFence(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "```") && strings.HasSuffix(trimmed, "```") {
		if nl := strings.IndexByte(trimmed, '\n'); nl != -1 && nl < len(trimmed)-3 {
			tag := strings.TrimSpace(trimmed[3:nl])
			if tag == "" || strings.EqualFold(tag, "json") {
				return strings.TrimSpace(trimmed[nl+1 : len(trimmed)-3])
			}
		}
	}
	return trimmed
}

func isStructuredJSONArrayPrefix(s string) bool {
	if !strings.HasPrefix(s, "[") {
		return false
	}
	rest := strings.TrimSpace(s[1:])
	if rest == "" {
		return true
	}
	switch rest[0] {
	case ']', '{', '[', '"', '-':
		return true
	default:
		if rest[0] >= '0' && rest[0] <= '9' {
			return true
		}
		return strings.HasPrefix(rest, "true") || strings.HasPrefix(rest, "false") || strings.HasPrefix(rest, "null")
	}
}

func isStructuredJSONBodyPrefix(body string) bool {
	cleaned := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(body), "```"))
	return strings.HasPrefix(cleaned, "{") || isStructuredJSONArrayPrefix(cleaned) || cleaned == "null"
}

func looksLikeStructuredJSON(raw string) bool {
	candidate := unwrapJSONFence(raw)
	if strings.HasPrefix(candidate, "{") || isStructuredJSONArrayPrefix(candidate) || candidate == "null" {
		return true
	}
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "```") {
		return false
	}
	if nl := strings.IndexByte(trimmed, '\n'); nl != -1 {
		tag := strings.TrimSpace(trimmed[3:nl])
		if tag == "" || strings.EqualFold(tag, "json") {
			return isStructuredJSONBodyPrefix(trimmed[nl+1:])
		}
		return false
	}
	after := strings.TrimSpace(trimmed[3:])
	if len(after) >= 4 && strings.EqualFold(after[:4], "json") &&
		(len(after) == 4 || after[4] == ' ' || after[4] == '\t' || after[4] == '\r' || after[4] == '{' || after[4] == '[') {
		after = strings.TrimSpace(after[4:])
	}
	return isStructuredJSONBodyPrefix(after)
}

func rawJSONBlocks(raw json.RawMessage) []string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return []string{trimmed}
}

// ParseChunkResponseStrict parses a Gemini chunk response and rejects malformed
// or truncated structured JSON outputs instead of falling back to legacy plain-text output.
func ParseChunkResponseStrict(raw string, opts ParseChunkOptions) (ParsedChunkAnalysis, error) {
	if parsed, ok := parseStructuredChunkResponse(raw, opts); ok {
		return parsed, nil
	}
	if looksLikeStructuredJSON(raw) {
		return ParsedChunkAnalysis{}, ErrMalformedStructuredChunkResponse
	}
	return ParseChunkResponse(raw, opts), nil
}

// ParseChunkResponse parses a raw Gemini chunk analysis response in a single pass.
func ParseChunkResponse(raw string, opts ParseChunkOptions) ParsedChunkAnalysis {
	// new structured response parser that combine all tokenized blocks into a single parsed response
	if parsed, ok := parseStructuredChunkResponse(raw, opts); ok {
		return parsed
	}

	blocks := scanFencedBlocks(raw)
	exerciseType, cleanOutput := extractExerciseTag(blocks.cleanText)

	observedSignals := "{}"
	if len(blocks.observedSignals) > 0 {
		observedSignals = SanitizeObservedSignals(blocks.observedSignals[0])
	}

	targetCues, targetConfidence := parseTargetPersonBlocks(blocks.targetPerson)

	parsed := ParsedChunkAnalysis{
		ExerciseType:     exerciseType,
		Output:           cleanOutput,
		ObservedSignals:  observedSignals,
		TargetCues:       targetCues,
		TargetConfidence: targetConfidence,
	}

	if opts.CaptureFeedbackEnabled {
		parsed.CaptureAssessment = parseCaptureAssessmentBlocks(blocks.captureAssessment)
	}
	if opts.ActivityCountingEnabled {
		parsed.MovementObservations = parseMovementObservationBlocks(blocks.movementObservations, opts.DurationSecs, exerciseType)
	}

	return parsed
}

func scanFencedBlocks(raw string) scannedChunkBlocks {
	matches := fencedBlocksRegex.FindAllStringSubmatchIndex(raw, -1)
	if len(matches) == 0 {
		return scannedChunkBlocks{cleanText: raw}
	}

	var result scannedChunkBlocks
	var sb strings.Builder
	cursor := 0

	for _, idx := range matches {
		// idx[0]:idx[1] = full block, idx[2]:idx[3] = tag, idx[4]:idx[5] = body
		tag := strings.ToLower(strings.TrimSpace(raw[idx[2]:idx[3]]))
		body := strings.TrimSpace(raw[idx[4]:idx[5]])

		strip := true
		switch tag {
		case "observed_signals":
			result.observedSignals = append(result.observedSignals, body)
		case "target_person":
			result.targetPerson = append(result.targetPerson, body)
		case "capture_assessment":
			result.captureAssessment = append(result.captureAssessment, body)
		case "movement_observations":
			result.movementObservations = append(result.movementObservations, body)
		case "", "json":
			if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
				switch {
				case strings.Contains(body, `"movement"`):
					result.observedSignals = append(result.observedSignals, body)
				case strings.Contains(body, `"matched_cues"`) || strings.Contains(body, `"boxes"`):
					result.targetPerson = append(result.targetPerson, body)
				default:
					strip = false
				}
			} else {
				strip = false
			}
		default:
			strip = false
		}

		if strip {
			sb.WriteString(raw[cursor:idx[0]])
			cursor = idx[1]
		}
	}

	sb.WriteString(raw[cursor:])
	result.cleanText = sb.String()
	return result
}

func extractExerciseTag(text string) (string, string) {
	var exercise string
	if !noExerciseTagRegex.MatchString(text) {
		if match := exerciseTagRegex.FindStringSubmatch(text); len(match) > 1 {
			exercise = strings.TrimSpace(match[1])
		}
	}

	cleaned := exerciseTagRegex.ReplaceAllString(text, "")
	cleaned = noExerciseTagRegex.ReplaceAllString(cleaned, "")
	return exercise, strings.TrimSpace(cleaned)
}

// SanitizeObservedSignals validates observed_signals JSON and removes non-visual or non-exercise fatigue claims.
func SanitizeObservedSignals(raw string) string {
	var values map[string]any
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return "{}"
	}

	movement, _ := values["movement"].(string)
	activityState, _ := values["activity_state"].(string)
	fatigueEstablished, _ := values["fatigue_visually_established"].(bool)

	if IsNonExerciseMovement(movement) || IsExplicitNonExerciseActivity(activityState) || strings.EqualFold(strings.TrimSpace(activityState), "unknown") {
		clearFatigueSignals(values)
	} else if fatigueEstablished {
		evidenceTypes := AllowedFatigueEvidenceTypes(values["fatigue_evidence_types"])
		evidence := visualFatigueEvidence(values["fatigue_evidence"])
		if len(evidenceTypes) == 0 || len(evidence) == 0 {
			clearFatigueSignals(values)
		} else {
			values["fatigue_evidence_types"] = evidenceTypes
			values["fatigue_evidence"] = evidence
		}
	} else if _, present := values["fatigue_visually_established"]; present {
		clearFatigueSignals(values)
	}

	clean, err := json.Marshal(values)
	if err != nil {
		return "{}"
	}
	return string(clean)
}

func clearFatigueSignals(values map[string]any) {
	values["fatigue_visually_established"] = false
	values["fatigue_evidence_types"] = []string{}
	values["fatigue_evidence"] = []string{}
}

func visualFatigueEvidence(value any) []string {
	result := make([]string, 0)
	for _, evidence := range stringSlice(value) {
		normalized := strings.ToLower(evidence)
		if strings.Contains(normalized, "bpm") ||
			strings.Contains(normalized, "heart rate") ||
			strings.Contains(normalized, "heartrate") ||
			strings.Contains(normalized, "심박") {
			continue
		}
		result = append(result, evidence)
	}
	return result
}

// AllowedFatigueEvidenceTypes filters raw JSON fatigue_evidence_types values to supported visual evidence tags.
func AllowedFatigueEvidenceTypes(value any) []string {
	var allowed []string
	seen := make(map[string]struct{})
	for _, candidate := range stringSlice(value) {
		normalized := strings.ToLower(strings.TrimSpace(candidate))
		if _, ok := allowedVisualFatigueEvidenceTypes[normalized]; !ok {
			continue
		}
		if _, duplicate := seen[normalized]; duplicate {
			continue
		}
		seen[normalized] = struct{}{}
		allowed = append(allowed, normalized)
	}
	return allowed
}

func stringSlice(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}

	result := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			continue
		}
		text = strings.TrimSpace(text)
		if text != "" {
			result = append(result, text)
		}
	}
	return result
}

func parseTargetPersonBlocks(blocks []string) (string, float64) {
	if len(blocks) == 0 {
		return "{}", 0.5
	}

	seen := make(map[string]struct{}, len(blocks))
	var merged TargetPersonOutput
	parsedAny := false

	for _, raw := range blocks {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}

		var candidate TargetPersonOutput
		if err := json.Unmarshal([]byte(trimmed), &candidate); err != nil {
			continue
		}
		if !parsedAny {
			merged = candidate
			parsedAny = true
			continue
		}
		if len(candidate.MatchedCues) > 0 {
			merged.MatchedCues = candidate.MatchedCues
		}
		if candidate.Ambiguous {
			merged.Ambiguous = true
		}
		if candidate.Confidence > 0 {
			merged.Confidence = candidate.Confidence
		}
		if boxes := validTrackingBoxes(candidate.Boxes); len(boxes) > 0 {
			merged.Boxes = boxes
		}
		if candidate.FrameRegion != "" {
			merged.FrameRegion = candidate.FrameRegion
		}
		if candidate.Station != "" {
			merged.Station = candidate.Station
		}
	}

	if !parsedAny {
		return "{}", 0.5
	}

	conf := merged.Confidence
	if conf < 0.0 {
		conf = 0.0
	}
	if conf > 1.0 {
		conf = 1.0
	}
	if merged.Ambiguous && conf > 0.5 {
		conf = 0.5
	}

	if merged.MatchedCues == nil {
		merged.MatchedCues = []string{}
	}
	merged.Confidence = conf
	merged.Boxes = validTrackingBoxes(merged.Boxes)
	merged.FrameRegion = SanitizeTrackingLabel(merged.FrameRegion)
	merged.Station = SanitizeTrackingLabel(merged.Station)
	merged.ReferenceImage = ""

	cleanedJSON, err := json.Marshal(merged)
	if err != nil {
		return "{}", conf
	}
	return string(cleanedJSON), conf
}

func parseCaptureAssessmentBlocks(blocks []string) db.NullableJSONDocument {
	camera := activity.CaptureAssessment{State: "unknown"}
	for _, body := range blocks {
		var candidate activity.CaptureAssessment
		if json.Unmarshal([]byte(body), &candidate) != nil {
			continue
		}
		switch candidate.State {
		case "good":
			camera = activity.CaptureAssessment{State: "good"}
		case "needs_adjustment":
			switch candidate.Issue {
			case "tilt", "viewpoint", "framing", "occlusion", "dark", "backlight":
				if strings.TrimSpace(candidate.Evidence) != "" &&
					strings.TrimSpace(candidate.Advice.KO) != "" &&
					strings.TrimSpace(candidate.Advice.EN) != "" &&
					len([]rune(candidate.Advice.KO)) <= 240 &&
					len([]rune(candidate.Advice.EN)) <= 400 {
					camera = candidate
				}
			}
		}
	}
	raw, _ := json.Marshal(camera)
	return raw
}

func parseMovementObservationBlocks(blocks []string, duration float64, exerciseType string) db.NullableJSONDocument {
	observations := activity.Unknown(0, duration, "missing_observations")
	for _, body := range blocks {
		observations, _ = activity.Decode([]byte(body), 0, duration)
	}
	if IsNonExerciseMovement(exerciseType) && observations.ActivityState == "exercise" {
		observations = activity.Unknown(0, duration, "conflicting_exercise_state")
	}
	raw, _ := json.Marshal(observations)
	return raw
}
