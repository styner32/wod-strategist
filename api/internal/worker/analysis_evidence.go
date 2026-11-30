package worker

import (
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

	if profileID == 0 && sessionID != "" {
		var sess db.Session
		if err := w.DB.Where("session_id = ?", sessionID).First(&sess).Error; err == nil {
			profileID = sess.ProfileID
		}
	}

	var parts []string

	if profileID != 0 {
		var profile db.Profile
		if err := w.DB.First(&profile, profileID).Error; err == nil {
			if len(profile.Appearance) > 0 {
				if text := promptpkg.ExtractAppearanceText(profile.Appearance); text != "" {
					parts = append(parts, text)
				}
			}
		}
	}

	if sessionID != "" {
		var hint db.SessionAppearanceHint
		if err := w.DB.Where("session_id = ?", sessionID).First(&hint).Error; err == nil {
			if len(hint.Hints) > 0 {
				if text := promptpkg.ExtractAppearanceText(hint.Hints); text != "" {
					parts = append(parts, text)
				}
			}
		}
	}

	merged := strings.Join(parts, ", ")
	return promptpkg.FormatTargetPersonContext(merged)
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
	case "argon", "argon4", "gemini-4-argon":
		return gemini.ModelArgon4
	case "hydrogen", "hydrogen4", "gemini-4-hydrogen":
		return gemini.ModelHydrogen4
	case "pro", "gemini-pro", "pro31", "gemini-3.1-pro-preview":
		return gemini.ModelPro31Preview
	case "flash", "flash38", "flash36", "flash35", "gemini-3.5-flash", "gemini-3.6-flash", "gemini-3.8-flash":
		return gemini.ModelFlash38
	case "flash37", "gemini-3.7-flash":
		return gemini.ModelFlash37
	case "flash35-lite", "gemini-3.5-flash-lite":
		return gemini.ModelFlash35Lite
	default:
		return fallback
	}
}
