package video_analysis

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/movement"
	"gorm.io/gorm"
)

type ChunkAnalysisOptions struct {
	TrackingContinuityEnabled bool
	CaptureFeedbackEnabled    bool
	ActivityCountingEnabled   bool
	ContextualCoachingEnabled bool
}

func buildChunkPromptInput(
	ctx context.Context,
	dbConn *gorm.DB,
	profile *db.Profile,
	session *db.Session,
	priorChunks []db.ChunkAnalysisResult,
	heartRateBPM int,
	opts ChunkAnalysisOptions,
	trackingPrompt string,
) prompt.ChunkAnalysisInput {
	hints := parseMovementHints(session.MovementHints)
	hasPriorTraveling := false
	normalizedHints := prompt.NormalizeMovementHintsForWOD(hints, session.WODDescription)
	if !movement.HasTravelingPolicyContext(normalizedHints, session.WODDescription) {
		hasPriorTraveling = hasPriorTravelingMovement(priorChunks)
	}
	var injuries []string
	if profile.Injuries != nil && strings.TrimSpace(*profile.Injuries) != "" {
		injuries = []string{*profile.Injuries}
	}
	return prompt.ChunkAnalysisInput{
		WorkoutType:    session.WorkoutType,
		FitnessLevel:   profile.FitnessLevel,
		WODDescription: session.WODDescription,
		MovementHints:  hints,
		Injuries:       injuries,
		PersonalProfile: prompt.FormatProfileSummary(prompt.ProfileSummary{
			Gender:       profile.Gender,
			FitnessLevel: profile.FitnessLevel,
			BirthYear:    profile.BirthYear,
			BirthMonth:   profile.BirthMonth,
			BirthDay:     profile.BirthDay,
			HeightCm:     profile.HeightCm,
			WeightKg:     profile.WeightKg,
		}),
		AppearanceCues:            loadAppearanceCues(ctx, dbConn, profile, session.SessionID),
		HeartRateBPM:              heartRateBPM,
		HasPriorTravelingMovement: hasPriorTraveling,
		TrackingContinuityEnabled: opts.TrackingContinuityEnabled,
		CaptureFeedbackEnabled:    opts.CaptureFeedbackEnabled,
		ActivityCountingEnabled:   opts.ActivityCountingEnabled,
		TrackingPrompt:            trackingPrompt,
	}
}
func loadAppearanceCues(ctx context.Context, dbConn *gorm.DB, profile *db.Profile, sessionID string) []string {
	var cues []string
	if text := prompt.ExtractAppearanceText(profile.Appearance); text != "" {
		cues = append(cues, text)
	}
	var hint db.SessionAppearanceHint
	if err := dbConn.WithContext(ctx).Where("session_id = ?", sessionID).First(&hint).Error; err == nil {
		if text := prompt.ExtractAppearanceText(hint.Hints); text != "" {
			cues = append(cues, text)
		}
	}
	return cues
}

func hasPriorTravelingMovement(priorChunks []db.ChunkAnalysisResult) bool {
	if len(priorChunks) == 0 {
		return false
	}
	latest := priorChunks[len(priorChunks)-1]
	for _, chunk := range priorChunks {
		if chunk.ID > latest.ID {
			latest = chunk
		}
	}
	_, detected := ClassifyChunkActivity(latest, "wod")
	return movement.IsTravelingPolicyMovement(detected) || movement.IsTravelingPolicyMovement(latest.ExerciseType)
}

func parseMovementHints(doc db.JSONDocument) []string {
	if len(doc) == 0 {
		return nil
	}
	var hints []string
	if err := json.Unmarshal(doc, &hints); err != nil {
		return nil
	}
	result := make([]string, 0, len(hints))
	seen := make(map[string]struct{}, len(hints))
	for _, hint := range hints {
		hint = strings.TrimSpace(hint)
		key := strings.ToLower(hint)
		if hint == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, hint)
	}
	return result
}
