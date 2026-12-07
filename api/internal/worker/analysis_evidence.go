package worker

import (
	"context"
	"strings"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/modules/session"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/movement"
)

func (w *Worker) hasChunkTravelingPolicyContext(profileID uint, sessionID string, movements []string, wodDescription string) bool {
	if profileID == 0 || sessionID == "" {
		return false
	}

	if movement.HasTravelingPolicyContext(movements, wodDescription) {
		return true
	}
	var prev db.ChunkAnalysisResult
	if err := w.DB.Select("exercise_type", "observed_signals", "movement_observations").
		Where("profile_id = ? AND session_id = ? AND status = ?", profileID, sessionID, "COMPLETED").
		Order("id DESC").
		First(&prev).Error; err != nil {
		return false
	}
	_, detected := video_analysis.ClassifyChunkActivity(prev, WorkoutTypeWOD)
	return movement.IsTravelingPolicyMovement(detected) || movement.IsTravelingPolicyMovement(prev.ExerciseType)
}

func hasSegmentTravelingPolicyContext(p VideoAnalysisPayload, seg Segment) bool {
	if movement.IsTravelingPolicyMovement(seg.Type) || movement.PromoteDistanceLungeInWOD(seg.Type, p.WODDescription) != "" {
		return true
	}
	for _, cand := range segmentCandidateMovements(seg) {
		if movement.IsTravelingPolicyMovement(cand) || movement.PromoteDistanceLungeInWOD(cand, p.WODDescription) != "" {
			return true
		}
	}
	segType := strings.TrimSpace(seg.Type)
	if (isUnknownSegment(seg) || strings.EqualFold(segType, "Full Video")) &&
		movement.HasTravelingPolicyContext(p.Movements, p.WODDescription) {
		return true
	}
	return false
}

func hasLegacyTravelingPolicyContext(p VideoAnalysisPayload) bool {
	return movement.HasTravelingPolicyContext(p.Movements, p.WODDescription)
}

func hasActivityBatchTravelingPolicyContext(session db.Session, rows []db.ChunkAnalysisResult, indices []int) bool {
	sessionHasTraveling := movement.HasTravelingPolicyContext(movementHintsFromDocument(session.MovementHints), session.WODDescription)
	for _, idx := range indices {
		if idx < 0 || idx >= len(rows) {
			continue
		}
		row := rows[idx]
		_, detected := video_analysis.ClassifyChunkActivity(row, session.WorkoutType)
		if movement.IsTravelingPolicyMovement(detected) ||
			movement.IsTravelingPolicyMovement(row.ExerciseType) ||
			movement.PromoteDistanceLungeInWOD(detected, session.WODDescription) != "" ||
			movement.PromoteDistanceLungeInWOD(row.ExerciseType, session.WODDescription) != "" {
			return true
		}
		if sessionHasTraveling {
			trimmed := strings.TrimSpace(row.ExerciseType)
			if trimmed == "" || strings.EqualFold(trimmed, "unknown") {
				return true
			}
		}
	}
	return false
}

func movementHintsFromDocument(document db.JSONDocument) []string {
	hints, err := session.DecodeMovementHints(document)
	if err != nil || len(hints) == 0 {
		return nil
	}
	return hints
}

func (w *Worker) buildTargetPersonContext(profileID uint, sessionID string) string {
	if w == nil || w.DB == nil {
		return ""
	}
	cues := video_analysis.LoadAppearanceCues(context.Background(), w.DB, profileID, sessionID)
	return promptpkg.FormatTargetPersonContext(strings.Join(cues, ", "))
}

func resolveReanalysisModelWithDefault(raw string, defaultModel string) string {
	fallback := strings.TrimSpace(defaultModel)
	if fallback == "" {
		fallback = gemini.ModelCarbon4
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return fallback
	case "carbon", "carbon4", "gemini-4-carbon":
		return gemini.ModelCarbon4
	case "neon", "neon4", "gemini-4-neon":
		return gemini.ModelNeon4
	case "hydrogen", "hydrogen4", "gemini-4-hydrogen":
		return gemini.ModelHydrogen4
	default:
		return fallback
	}
}
