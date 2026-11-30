package controllers

import (
	"context"
	"fmt"
	"strings"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/session"
	"gorm.io/gorm"
)

// persistSessionMovementHints dual-writes movement input for sessions created
// by newer clients. A nil slice means an older caller omitted the field and
// leaves existing hints untouched. Legacy sessions without a sessions row are
// intentionally left unchanged.
func persistSessionMovementHints(ctx context.Context, database *gorm.DB, sessionID string, profileID uint, movements []string) error {
	if movements == nil {
		return nil
	}

	document, err := session.MovementHintsDocument(movements)
	if err != nil {
		return err
	}

	result := database.WithContext(ctx).
		Model(&db.Session{}).
		Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		Update("movement_hints", document)
	if result.Error != nil {
		return fmt.Errorf("persist session movement hints: %w", result.Error)
	}
	return nil
}

func persistSessionWODDescription(ctx context.Context, database *gorm.DB, sessionID string, profileID uint, wodDescription string) error {
	trimmed := strings.TrimSpace(wodDescription)
	if trimmed == "" || database == nil {
		return nil
	}
	result := database.WithContext(ctx).
		Model(&db.Session{}).
		Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		Update("wod_description", trimmed)
	if result.Error != nil {
		return fmt.Errorf("persist session wod description: %w", result.Error)
	}
	return nil
}
