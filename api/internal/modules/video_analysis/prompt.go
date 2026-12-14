package video_analysis

import (
	"context"
	"strings"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/modules/session"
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
	sess *db.Session,
	priorChunks []db.ChunkAnalysisResult,
	heartRateBPM int,
	opts ChunkAnalysisOptions,
	trackingPrompt string,
) prompt.ChunkAnalysisInput {
	hints, _ := session.DecodeMovementHints(sess.MovementHints)
	hasPriorTraveling := false
	normalizedHints := prompt.NormalizeMovementHintsForWOD(hints, sess.WODDescription)
	if !movement.HasTravelingPolicyContext(normalizedHints, sess.WODDescription) {
		hasPriorTraveling = hasPriorTravelingMovement(priorChunks)
	}
	var injuries []string
	if profile.Injuries != nil && strings.TrimSpace(*profile.Injuries) != "" {
		injuries = []string{*profile.Injuries}
	}
	return prompt.ChunkAnalysisInput{
		WorkoutType:    sess.WorkoutType,
		FitnessLevel:   profile.FitnessLevel,
		WODDescription: sess.WODDescription,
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
		AppearanceCues:            loadAppearanceCues(ctx, dbConn, profile, sess.SessionID),
		HeartRateBPM:              heartRateBPM,
		HasPriorTravelingMovement: hasPriorTraveling,
		TrackingContinuityEnabled: opts.TrackingContinuityEnabled,
		CaptureFeedbackEnabled:    opts.CaptureFeedbackEnabled,
		ActivityCountingEnabled:   opts.ActivityCountingEnabled,
		TrackingPrompt:            trackingPrompt,
	}
}

// LoadAppearanceCues resolves persistent profile and session appearance cues from DB.
func LoadAppearanceCues(ctx context.Context, dbConn *gorm.DB, profileID uint, sessionID string) []string {
	if dbConn == nil {
		return nil
	}
	if profileID == 0 && sessionID != "" {
		var sess db.Session
		if err := dbConn.WithContext(ctx).Where("session_id = ?", sessionID).First(&sess).Error; err == nil {
			profileID = sess.ProfileID
		}
	}
	var profile *db.Profile
	if profileID != 0 {
		var loaded db.Profile
		if err := dbConn.WithContext(ctx).First(&loaded, profileID).Error; err == nil {
			profile = &loaded
		}
	}
	return loadAppearanceCues(ctx, dbConn, profile, sessionID)
}

func loadAppearanceCues(ctx context.Context, dbConn *gorm.DB, profile *db.Profile, sessionID string) []string {
	var cues []string
	if profile != nil {
		if text := prompt.ExtractAppearanceText(profile.Appearance); text != "" {
			cues = append(cues, text)
		}
	}
	if dbConn != nil && sessionID != "" {
		var hint db.SessionAppearanceHint
		if err := dbConn.WithContext(ctx).Where("session_id = ?", sessionID).First(&hint).Error; err == nil {
			if text := prompt.ExtractAppearanceText(hint.Hints); text != "" {
				cues = append(cues, text)
			}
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
