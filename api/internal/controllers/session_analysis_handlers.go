package controllers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/logger"
	sessionpkg "github.com/wod-strategist/api/internal/modules/session"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// GetSessionAnalysis returns the immutable production analysis together with
// every production chunk and the user's currently active corrections. It is a
// web-only aggregate and does not change the legacy array-shaped endpoints.
func (ctl *Controller) GetSessionAnalysis(c *gin.Context) {
	sessionID, ok := feedbackSessionID(c)
	if !ok {
		return
	}
	profileID, ok := ctl.resolveFeedbackSession(c, sessionID)
	if !ok {
		return
	}

	ctx := c.Request.Context()
	var session db.Session
	sessionFound := true
	if err := ctl.db.WithContext(ctx).
		Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			sessionFound = false
		} else {
			logger.Log.Error("load session analysis metadata failed", zap.String("session_id", sessionID), zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
	}

	var analysis db.AnalysisResult
	hasAnalysis := true
	if err := ctl.db.WithContext(ctx).
		Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		Order("created_at DESC, id DESC").
		First(&analysis).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			hasAnalysis = false
		} else {
			logger.Log.Error("load session analysis result failed", zap.String("session_id", sessionID), zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
	}

	chunks := make([]db.ChunkAnalysisResult, 0)
	if err := ctl.db.WithContext(ctx).
		Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		Order("COALESCE(media_start_secs, start_secs) ASC NULLS LAST, created_at ASC, id ASC").
		Find(&chunks).Error; err != nil {
		logger.Log.Error("load session analysis chunks failed", zap.String("session_id", sessionID), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	chunks = db.FilterRedundantSplitChunks(chunks)

	history := make([]db.AnalysisFeedback, 0)
	if err := ctl.db.WithContext(ctx).
		Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		Order("created_at DESC, id DESC").
		Find(&history).Error; err != nil {
		logger.Log.Error("load session analysis feedback failed", zap.String("session_id", sessionID), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	activeFeedback := latestActiveFeedback(history)

	movementHints := make([]string, 0)
	workoutType := ""
	wodDescription := strings.TrimSpace(analysis.WODDescription)
	if sessionFound {
		var err error
		movementHints, err = sessionpkg.DecodeMovementHints(session.MovementHints)
		if err != nil {
			logger.Log.Error("decode session movement hints failed", zap.String("session_id", sessionID), zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
		workoutType = session.WorkoutType
		if wodDescription == "" {
			wodDescription = strings.TrimSpace(session.WODDescription)
		}
	}

	var analysisResponse *SessionAnalysisResultResponse
	if hasAnalysis {
		if strings.TrimSpace(analysis.WODDescription) == "" && wodDescription != "" {
			analysis.WODDescription = wodDescription
		}
		analysis.HighlightSegments = normalizeHighlightJSONForResponse(analysis.HighlightSegments)
		ctl.attachConfirmedPerformanceRecords(ctx, &analysis)
		populateSessionFatigueWithSchema(&analysis, workoutLoadSchemaVersion(c))
		analysisResponse = &SessionAnalysisResultResponse{
			AnalysisResult: analysis,
			WorkoutType:    workoutType,
		}
	}

	var correctionsUpdatedAt *time.Time
	if len(activeFeedback) > 0 {
		updatedAt := activeFeedback[0].CreatedAt
		correctionsUpdatedAt = &updatedAt
	}

	preparation, err := chunkPreparationStatus(ctl.db.WithContext(ctx), profileID, sessionID, &analysis, worker.RedisQueueDisabled(ctl.queueClient))
	if err != nil {
		logger.Log.Error("load chunk preparation failed", zap.String("session_id", sessionID), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, SessionAnalysisResponse{
		ChunkPreparation:            preparation,
		SessionID:                   sessionID,
		WODDescription:              wodDescription,
		Analysis:                    analysisResponse,
		Chunks:                      chunks,
		Feedback:                    activeFeedback,
		MovementHints:               movementHints,
		AdditionalObservedMovements: additionalObservedMovements(chunks, movementHints),
		CorrectionsUpdatedAt:        correctionsUpdatedAt,
	})
}

// Both the retry button and the retry transaction require the same pinned
// artifact that the recording coordinator will dispatch.
const readyRecordingAnalysisSQL = `av.run_id = r.id AND r.merged_generation > 0
	AND av.source_object = r.merged_object AND av.source_generation = r.merged_generation
	AND av.preset_version = ? AND av.state = 'READY'
	AND av.output_object <> '' AND av.output_generation > 0`

// Count AI claims per source, independently of native and normalized outputs.
// Older workers left the backend empty and cannot satisfy a live routing check.
func chunkPreparationStatus(conn *gorm.DB, profileID uint, sessionID string, analysis *db.AnalysisResult, cloudOnly bool) (*ChunkPreparationStatus, error) {
	var status ChunkPreparationStatus
	err := conn.Raw(`
		SELECT COUNT(*) AS total,
		       COUNT(*) FILTER (WHERE p.state = 'READY' AND p.profile_key = 'native') AS native_ready,
		       COUNT(*) FILTER (WHERE p.state = 'READY' AND p.execution_backend = 'cloud_tasks') AS cloud_tasks_ready,
		       COUNT(*) FILTER (WHERE p.state = 'READY' AND p.execution_backend = 'redis') AS redis_ready,
		       (SELECT COUNT(*) FROM recording_chunks c WHERE c.run_id = r.id AND c.ai_execution_backend = 'cloud_tasks') AS ai_cloud_tasks,
		       (SELECT COUNT(*) FROM recording_chunks c WHERE c.run_id = r.id AND c.ai_execution_backend = 'redis') AS ai_redis,
		       r.coordinate_execution_backend,
		       r.merge_execution_backend,
		       COALESCE((SELECT avp.execution_backend FROM analysis_video_preparations avp
		                 WHERE avp.run_id = r.id AND r.merged_generation > 0
		                   AND avp.source_object = r.merged_object AND avp.source_generation = r.merged_generation
		                   AND avp.preset_version = ?
		                 ORDER BY avp.id DESC LIMIT 1), '') AS analysis_preparation_execution_backend,
		       r.video_analysis_execution_backend,
		       r.pass2_poll_execution_backend, r.pass2_segment_execution_backend, r.finalize_execution_backend,
		       r.failed_stage AS retry_stage,
		       av.pass2_batch IS NOT NULL OR av.pass2_cleanup IS NOT NULL OR
		           (r.failed_stage = 'redis' AND EXISTS (SELECT 1 FROM analysis_video_preparations p2
		               WHERE p2.run_id = r.id AND (p2.pass2_batch IS NOT NULL OR p2.pass2_cleanup IS NOT NULL))) AS retry_pending,
		       r.state = 'FAILED' AND r.manifest_hash <> '' AND (
		           r.failed_stage = 'redis'
		           OR (r.failed_stage = 'chunk_preparation' AND BOOL_OR((p.use_cloud_tasks OR ?) AND p.state = 'FAILED'))
		           OR (r.failed_stage = 'analysis_preparation' AND r.merged_generation > 0)
		           OR (r.failed_stage = 'merge' AND (r.merge_backend = ? OR ?))
		           OR (r.failed_stage = 'analysis' AND av.id IS NOT NULL)
		           OR (r.failed_stage = 'chunk_analysis' AND av.id IS NOT NULL AND NOT r.analysis_dispatched
		               AND EXISTS (SELECT 1 FROM recording_chunks c WHERE c.run_id = r.id AND `+db.FailedCloudChunkAnalysisSQL+`))
		       ) AS can_retry
		  FROM recording_media_runs r JOIN chunk_media_preparations p ON p.run_id = r.id
		  LEFT JOIN analysis_video_preparations av ON r.failed_stage IN ('analysis', 'chunk_analysis') AND `+readyRecordingAnalysisSQL+`
		 WHERE r.profile_id = ? AND r.session_id = ? AND r.version = ?
		 GROUP BY r.id, av.id`, worker.RecordingAnalysisPreset, cloudOnly, db.MergeBackendCloudRunJobs, cloudOnly, worker.RecordingAnalysisPreset, profileID, sessionID, db.RecordingMediaVersion).Scan(&status).Error
	if err != nil || status.Total == 0 {
		return nil, err
	}
	eligible := status.CanRetry && analysis.Status == "FAILED" &&
		analysis.ArchivedAt == nil && analysis.AutomaticProcessingCancelledAt == nil
	status.RetryPending = eligible && status.RetryPending
	status.CanRetry = eligible && !status.RetryPending
	if !status.CanRetry {
		status.RetryStage = ""
	}
	return &status, nil
}

func additionalObservedMovements(chunks []db.ChunkAnalysisResult, movementHints []string) []string {
	excluded := make(map[string]struct{}, len(movementHints))
	for _, hint := range movementHints {
		excluded[strings.ToLower(strings.TrimSpace(hint))] = struct{}{}
	}

	observed := make([]string, 0)
	seen := make(map[string]struct{})
	for _, chunk := range chunks {
		if !strings.EqualFold(chunk.Status, "COMPLETED") {
			continue
		}
		movement := strings.TrimSpace(chunk.ExerciseType)
		key := strings.ToLower(movement)
		if isAggregateNonExerciseMovement(key) {
			continue
		}
		if _, isHint := excluded[key]; isHint {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		observed = append(observed, movement)
	}
	return observed
}

func isAggregateNonExerciseMovement(value string) bool {
	normalized := strings.NewReplacer("_", " ", "-", " ", "/", " ").Replace(value)
	normalized = strings.Join(strings.Fields(normalized), " ")
	switch normalized {
	case "", "unknown", "walk", "walking", "rest", "setup", "rest setup", "recovery", "not exercise", "no exercise", "noexercise", "none", "n a":
		return true
	default:
		return false
	}
}
