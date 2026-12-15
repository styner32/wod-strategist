package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func decodeStrictJSONObject[T any](reader io.Reader, maxBytes int64) (T, error) {
	var request T
	decoder := json.NewDecoder(io.LimitReader(reader, maxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return request, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		var zero T
		return zero, errors.New("request body must contain one JSON object")
	}
	return request, nil
}

func (ctl *Controller) listSessionVideoObjects(ctx context.Context, profileID uint, sessionID string) ([]string, error) {
	objects, err := ctl.storageClient.ListObjects(ctx, fmt.Sprintf("videos/%d/%s/", profileID, sessionID))
	if err != nil {
		return nil, err
	}
	if selectSessionVideoObject(objects, true) != "" {
		return objects, nil
	}
	legacy, err := ctl.storageClient.ListObjects(ctx, "videos/"+sessionID+"_")
	if err != nil {
		return nil, err
	}
	return append(objects, legacy...), nil
}

func selectSessionVideoObject(objects []string, preferAnalysis bool) string {
	best := ""
	bestScore := 0
	for _, object := range objects {
		base := strings.ToLower(filepath.Base(object))
		score := 0
		switch {
		case base == "analysis.mp4":
			if preferAnalysis {
				score = 110
			} else {
				score = 80
			}
		case base == "merged.mp4":
			if preferAnalysis {
				score = 100
			} else {
				score = 110
			}
		case strings.Contains(base, "_merged_") && strings.HasSuffix(base, ".mp4"):
			score = 95
		case strings.Contains(base, "_encoded") && strings.HasSuffix(base, ".mp4"):
			score = 70
		}
		if score > bestScore {
			best = object
			bestScore = score
		}
	}
	return best
}

func lockReanalysisProfileAndSession(tx *gorm.DB, sessionID string, profileID uint) error {
	var lockedProfile db.Profile
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&lockedProfile, profileID).Error; err != nil {
		return err
	}
	return lockActiveSession(tx, sessionID, profileID)
}

func countActiveChunkReanalyses(tx *gorm.DB, sessionID string, profileID uint) (int64, error) {
	var count int64
	err := tx.Model(&db.ChunkReanalysisRun{}).
		Where("session_id = ? AND profile_id = ? AND status IN ?", sessionID, profileID,
			[]string{db.ChunkReanalysisStatusQueued, db.ChunkReanalysisStatusRunning}).
		Count(&count).Error
	return count, err
}

func countActiveSessionReanalyses(tx *gorm.DB, sessionID string, profileID uint) (int64, error) {
	var count int64
	err := tx.Model(&db.SessionReanalysisRun{}).
		Where("session_id = ? AND profile_id = ? AND status IN ?", sessionID, profileID,
			[]string{db.SessionReanalysisStatusQueued, db.SessionReanalysisStatusRunning}).
		Count(&count).Error
	return count, err
}

func countRecentReanalyses(tx *gorm.DB, model any, profileID uint, window time.Duration) (int64, error) {
	var count int64
	err := tx.Model(model).
		Where("profile_id = ? AND created_at >= ?", profileID, time.Now().Add(-window)).
		Count(&count).Error
	return count, err
}

func (ctl *Controller) ensureQueuedReanalysisTask(
	ctx context.Context,
	model any,
	runID uint,
	status *string,
	taskID *string,
	queuedStatus string,
	buildTask func(uint) (*asynq.Task, error),
	maxRetry int,
	timeout time.Duration,
) error {
	if *status != queuedStatus {
		return nil
	}
	if *taskID == "" {
		candidate := uuid.NewString()
		result := ctl.db.WithContext(ctx).Model(model).
			Where("id = ? AND task_id = ''", runID).Update("task_id", candidate)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			*taskID = candidate
		} else {
			var row struct {
				TaskID string `gorm:"column:task_id"`
				Status string `gorm:"column:status"`
			}
			if err := ctl.db.WithContext(ctx).Model(model).Select("task_id", "status").Where("id = ?", runID).Take(&row).Error; err != nil {
				return err
			}
			*taskID = row.TaskID
			*status = row.Status
		}
		if *status != queuedStatus {
			return nil
		}
	}

	task, err := buildTask(runID)
	if err != nil {
		return err
	}
	_, err = ctl.queueClient.Enqueue(task,
		asynq.TaskID(*taskID),
		asynq.MaxRetry(maxRetry),
		asynq.Timeout(timeout))
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}

func (ctl *Controller) markQueuedReanalysisEnqueueFailed(
	ctx context.Context,
	model any,
	runID uint,
	queuedStatus string,
	failedStatus string,
	safeError string,
) {
	now := time.Now().UTC()
	_ = ctl.db.WithContext(ctx).Model(model).
		Where("id = ? AND status = ?", runID, queuedStatus).
		Updates(map[string]any{
			"status":       failedStatus,
			"safe_error":   safeError,
			"completed_at": now,
		}).Error
}

func isUniqueConstraintConflict(err error, indexName string) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "23505") || strings.Contains(message, "duplicate key") ||
		strings.Contains(message, indexName)
}
