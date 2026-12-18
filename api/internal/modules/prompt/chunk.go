package prompt

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wod-strategist/api/internal/movement"
)

// Supported output languages for user-facing prompt prose.
const (
	OutputLanguageKo = "ko"
	OutputLanguageEn = "en"
)

// NormalizeOutputLanguage returns OutputLanguageEn for English tags and defaults to OutputLanguageKo.
func NormalizeOutputLanguage(lang string) string {
	normalized := strings.ToLower(strings.TrimSpace(lang))
	if normalized == OutputLanguageEn || strings.HasPrefix(normalized, "en-") {
		return OutputLanguageEn
	}
	return OutputLanguageKo
}

// ChunkAnalysisInput holds pre-fetched domain data required
// to assemble a chunk analysis prompt without performing database queries.
type ChunkAnalysisInput struct {
	WorkoutType               string
	FitnessLevel              string
	OutputLanguage            string
	WODDescription            string
	MovementHints             []string
	Injuries                  []string
	PersonalProfile           string
	AppearanceCues            []string
	HeartRateBPM              int
	HasPriorTravelingMovement bool
	TrackingPrompt            string
}

// ProfileSummary contains optional athlete profile attributes formatted into prompts.
type ProfileSummary struct {
	Gender       *string
	FitnessLevel string
	BirthYear    *int
	BirthMonth   *int
	BirthDay     *int
	HeightCm     *int
	WeightKg     *float64
}

type legacyAppearanceDoc struct {
	Appearance string            `json:"appearance,omitempty"`
	Persistent map[string]string `json:"persistent,omitempty"`
	Session    map[string]string `json:"session,omitempty"`
	Removable  []string          `json:"removable,omitempty"`
}

func isRecoveryWorkoutType(wt string) bool {
	switch strings.ToLower(strings.TrimSpace(wt)) {
	case "warmup", "cooldown":
		return true
	default:
		return false
	}
}

// BaseChunkAnalysis returns the shared system instructions for chunk video observation.
func BaseChunkAnalysis() string {
	return ChunkAnalysisPrompt + MovementEvidenceRulesPrompt + ObservationOnlyRulesPrompt + SpinalObservationRulesPrompt
}

// LevelPolicy returns the coaching policy prompt for the given fitness level.
func LevelPolicy(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "beginner":
		return LevelPolicyBeginner
	case "advanced":
		return LevelPolicyAdvanced
	default:
		return LevelPolicyIntermediate
	}
}

// ChunkOutputLanguageContract separates machine/canonical fields, concise English
// observation evidence, and user-facing prose strictly governed by OutputLanguage.
func ChunkOutputLanguageContract(lang string) string {
	var b strings.Builder
	b.WriteString(`

## Output Language Contract
- Canonical/machine fields (exercise_type, movement, target_state, activity_state, unit, reason, issue, frame_region, station): ALWAYS use Standard English / enum values.
- Observation evidence (movement_observations.events[].evidence): ALWAYS write concise English phrases (4-8 words max; e.g., "lifts bar floor to overhead lockout", "single jump rope hop"); never write full sentences, Korean prose, or repetitive filler.
- capture_assessment.advice: when needs_adjustment, ALWAYS provide both "ko" (natural Korean) and "en" (natural English); otherwise "".`)
	if NormalizeOutputLanguage(lang) == OutputLanguageEn {
		b.WriteString(`
- User-facing fields (coaching_feedback, observed_signals.form_issues_seen, capture_assessment.evidence): write strictly in natural, concise English matching the level tone; NEVER output Korean characters (only capture_assessment.advice.ko uses Korean when needs_adjustment).`)
	} else {
		b.WriteString(`
- User-facing fields (coaching_feedback, observed_signals.form_issues_seen, capture_assessment.evidence): write strictly in natural polite Korean (존댓말 ~요, ~세요, ~습니다; never 반말); NEVER write English prose in these fields (canonical English movement names allowed only when needed).`)
	}
	return b.String()
}

// FormatProfileSummary formats athlete attributes into a concise English prompt summary.
func FormatProfileSummary(p ProfileSummary) string {
	genderEn := "other"
	if p.Gender != nil {
		switch strings.ToLower(strings.TrimSpace(*p.Gender)) {
		case "male":
			genderEn = "male"
		case "female":
			genderEn = "female"
		}
	}

	levelEn := "intermediate"
	switch strings.ToLower(strings.TrimSpace(p.FitnessLevel)) {
	case "beginner":
		levelEn = "beginner"
	case "advanced":
		levelEn = "advanced"
	}

	if p.BirthYear != nil && p.BirthMonth != nil && p.BirthDay != nil &&
		p.HeightCm != nil && p.WeightKg != nil {
		return fmt.Sprintf("DOB: %04d-%02d-%02d, Gender: %s, Height: %dcm, Weight: %.1fkg, Fitness Level: %s",
			*p.BirthYear, *p.BirthMonth, *p.BirthDay,
			genderEn, *p.HeightCm, *p.WeightKg, levelEn)
	}

	return fmt.Sprintf("Gender: %s, Fitness Level: %s", genderEn, levelEn)
}

// ExtractAppearanceText normalizes structured or plain appearance JSON into descriptive text.
func ExtractAppearanceText(raw []byte) string {
	if len(raw) == 0 || string(raw) == "{}" || string(raw) == "null" {
		return ""
	}

	var doc legacyAppearanceDoc
	if err := json.Unmarshal(raw, &doc); err == nil {
		if strings.TrimSpace(doc.Appearance) != "" {
			return strings.TrimSpace(doc.Appearance)
		}

		var parts []string
		for _, key := range []string{"top", "bottom"} {
			if v, ok := doc.Session[key]; ok && strings.TrimSpace(v) != "" {
				parts = append(parts, strings.TrimSpace(v))
			}
		}
		for _, key := range []string{"shoes", "hair", "build"} {
			if v, ok := doc.Persistent[key]; ok && strings.TrimSpace(v) != "" {
				parts = append(parts, strings.TrimSpace(v))
			}
		}
		for _, item := range doc.Removable {
			if strings.TrimSpace(item) != "" {
				parts = append(parts, strings.TrimSpace(item))
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, ", ")
		}
	}

	var strVal string
	if err := json.Unmarshal(raw, &strVal); err == nil && strings.TrimSpace(strVal) != "" {
		return strings.TrimSpace(strVal)
	}

	s := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "[") && !strings.HasPrefix(s, "\"") && s != "" {
		return s
	}

	return ""
}

// BuildWODContext returns a concise English prompt section describing the WOD when wodDescription is set.
func BuildWODContext(wodDescription string) string {
	if strings.TrimSpace(wodDescription) == "" {
		return ""
	}

	const individualMovementsPrefix = "individual movements: "
	if strings.HasPrefix(strings.ToLower(wodDescription), individualMovementsPrefix) {
		movementText := strings.TrimSpace(wodDescription[len(individualMovementsPrefix):])
		return fmt.Sprintf(`

## Candidate Movement Hints (User Input, Non-Exclusive)
- User-entered candidates only; appearance in video is not guaranteed.
- Identify unlisted movements when visually evident, and exclude listed movements if not visible.
%s`, movementText)
	}

	var sb strings.Builder
	sb.WriteString("\n\n## User WOD Description (Plan Context, Not Visual Proof)\n")
	sb.WriteString(wodDescription)
	sb.WriteString(`
- May include planned or accessory movements not visible in this clip.
- Prioritize direct visual evidence on target person and keep plan context separate from observation.`)

	lowerDesc := strings.ToLower(wodDescription)
	switch {
	case strings.Contains(lowerDesc, "for time") && containsRoundsPattern(lowerDesc):
		rounds := extractRoundsHint(wodDescription)
		sb.WriteString(fmt.Sprintf(`
- For Time (multi-round) — track intensity and form consistency across rounds.
- %sNever assume fatigue from round number alone; compare only directly visible changes.`, rounds))
	case strings.Contains(lowerDesc, "for time"):
		sb.WriteString(`
- For Time — focus on execution intensity and pacing.`)
	case strings.Contains(lowerDesc, "amrap"):
		sb.WriteString(`
- AMRAP — focus on completed rounds/reps and pace sustainability.`)
	case strings.Contains(lowerDesc, "emom"):
		sb.WriteString(`
- EMOM — focus on movement quality per interval and interval completion.
- Weight form highest.`)
	case strings.Contains(lowerDesc, "1rm") || strings.Contains(lowerDesc, "max") || strings.Contains(lowerDesc, "skill"):
		sb.WriteString(`
- Strength/Skill WOD — prioritize form over pace.`)
	default:
		sb.WriteString(`
- Apply evaluation criteria suited to the WOD format.`)
	}
	sb.WriteString("\n")
	return sb.String()
}

func containsRoundsPattern(s string) bool {
	return strings.Contains(s, "round") || strings.Contains(s, "라운드") || strings.Contains(s, "rds") || strings.Contains(s, "rnd")
}

func extractRoundsHint(description string) string {
	lowerDesc := strings.ToLower(description)
	for _, suffix := range []string{" rounds", " rds", " rnds", " 라운드"} {
		trimmedSuffix := strings.TrimSpace(suffix)
		for _, n := range []string{"3", "4", "5", "6", "7", "8", "9", "10"} {
			if strings.Contains(lowerDesc, n+suffix) ||
				strings.Contains(lowerDesc, n+" "+trimmedSuffix) {
				if trimmedSuffix == "라운드" {
					return n + " rounds — "
				}
				return n + suffix + " — "
			}
		}
	}
	return ""
}

// NormalizeMovementHintsForWOD promotes distance-based lunges to their walking variants.
func NormalizeMovementHintsForWOD(movements []string, wodDescription string) []string {
	if len(movements) == 0 || strings.TrimSpace(wodDescription) == "" {
		return movements
	}
	var copied []string
	for i, m := range movements {
		promoted := movement.PromoteDistanceLungeInWOD(m, wodDescription)
		if promoted != "" && promoted != m {
			if copied == nil {
				copied = make([]string, len(movements))
				copy(copied, movements)
			}
			copied[i] = promoted
		}
	}
	if copied != nil {
		return copied
	}
	return movements
}

// BuildMovementHintsContext formats candidate workout movements as non-exclusive hints.
func BuildMovementHintsContext(movements []string) string {
	if len(movements) == 0 {
		return ""
	}

	return fmt.Sprintf(`

## Candidate Movement Hints (User Input, Non-Exclusive)
- User-entered candidates only; appearance in video is not guaranteed.
- Identify unlisted movements when clearly visible; omit listed movements if unseen in video.
%s`, strings.Join(movements, ", "))
}

// FormatTargetPersonContext formats athlete appearance cues for target-person identification.
func FormatTargetPersonContext(merged string) string {
	merged = strings.TrimSpace(merged)

	var sb strings.Builder
	sb.WriteString("\n\n## Target Person Confirmation\n")
	if merged != "" {
		sb.WriteString("[Visual Cues] — Use to confirm the target person.\n")
		sb.WriteString(fmt.Sprintf("- %s\n\n", merged))

		sb.WriteString(`Identification rules:
- Prioritize persistent cues (top, bottom, shoes, build); removable gear (bag, towel, outer layer) may be removed or moved.
- If exactly one person matches persistent cues, analyze only that person.
- If zero people match persistent cues (off-frame, blind spot, occluded), NEVER substitute a bystander in frame center or foreground; stop searching and return not_visible / has_exercise: false / unassessed.
- Only when 2+ similar candidates appear simultaneously, use the largest sustained central figure as a tie-breaker and record ambiguity.`)
	} else {
		sb.WriteString(`[Visual Cues] None provided.
- Identify the primary exerciser positioned in foreground or frame center as target.
- Ignore bystanders, spotters, or people walking through background.`)
	}

	return sb.String()
}

// BuildHeartRateContext appends optional BLE heart rate reference instructions.
func BuildHeartRateContext(heartRateBPM int) string {
	if heartRateBPM <= 0 {
		return ""
	}

	return fmt.Sprintf(`

## Chunk Heart Rate Reference
- Received HR: %d bpm (exact sample timing unknown).
- Reference fact only: never use HR to infer fatigue, strength, intensity, or form-change cause, and never mention HR numbers in coaching_feedback.`, heartRateBPM)
}

func nonEmptyTrimmed(values []string) []string {
	var out []string
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// BuildChunkAnalysis assembles the complete prompt for a single chunk analysis request,
// ordering static rules first, then session context, then per-chunk dynamic inputs for prefix caching.
func BuildChunkAnalysis(in ChunkAnalysisInput) string {
	staticPrefix, dynamicSuffix := BuildChunkAnalysisSplit(in)
	return staticPrefix + dynamicSuffix
}

// BuildChunkAnalysisSplit returns the session-stable static prefix and per-chunk dynamic
// suffix separately so multimodal callers (e.g. OpenAI explicit prompt caching) can cache
// staticPrefix across all chunks of a session while keeping staticPrefix + dynamicSuffix
// byte-for-byte identical to BuildChunkAnalysis.
func BuildChunkAnalysisSplit(in ChunkAnalysisInput) (staticPrefix, dynamicSuffix string) {
	var sb strings.Builder
	sb.WriteString(BaseChunkAnalysis())

	if isRecoveryWorkoutType(in.WorkoutType) {
		sb.WriteString(RecoveryChunkPolicyPrompt)
	} else {
		sb.WriteString(LevelPolicy(in.FitnessLevel))
	}

	sb.WriteString(ObservedSignalsPrompt)
	sb.WriteString(IndependentSegmentPolicyPrompt)
	sb.WriteString(ObservationOnlyOutputCheckPrompt)
	sb.WriteString(CaptureAssessmentPrompt)
	sb.WriteString(MovementObservationPrompt)
	sb.WriteString(ChunkOutputLanguageContract(in.OutputLanguage))

	if wod := BuildWODContext(in.WODDescription); wod != "" {
		sb.WriteString(wod)
	}

	hints := NormalizeMovementHintsForWOD(in.MovementHints, in.WODDescription)
	sb.WriteString(BuildMovementHintsContext(hints))
	if in.HasPriorTravelingMovement || movement.HasTravelingPolicyContext(hints, in.WODDescription) {
		sb.WriteString(TravelingMovementPolicyPrompt)
	}

	if injuries := nonEmptyTrimmed(in.Injuries); len(injuries) > 0 {
		sb.WriteString(fmt.Sprintf("\n\n## Known Injuries\n%s\n(Warn immediately if visible posture places this area at risk.)", strings.Join(injuries, ", ")))
	}

	if profile := strings.TrimSpace(in.PersonalProfile); profile != "" {
		sb.WriteString(fmt.Sprintf("\n\n## Athlete Profile\n%s", profile))
	}

	cues := nonEmptyTrimmed(in.AppearanceCues)
	sb.WriteString(FormatTargetPersonContext(strings.Join(cues, ", ")))

	var dyn strings.Builder
	dyn.WriteString(BuildHeartRateContext(in.HeartRateBPM))
	dyn.WriteString(in.TrackingPrompt)

	return sb.String(), dyn.String()
}
