package controllers

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
)

func (ctl *Controller) ownsHardSubSession(c *gin.Context, sessionID string, profileID uint) bool {
	owner, ok := ctl.resolveFeedbackSession(c, sessionID)
	if !ok {
		return false
	}
	if owner != profileID {
		c.JSON(http.StatusForbidden, gin.H{"error": "not authorized for this session"})
		return false
	}
	return true
}

// GetHardSubStatus reads the latest attempt and any already published video in
// one snapshot. A failed regeneration can still have a playable older video.
func (ctl *Controller) GetHardSubStatus(c *gin.Context) {
	sessionID, ok := feedbackSessionID(c)
	if !ok {
		return
	}
	profileID, ok := ctl.validateProfileID(c)
	if !ok || !ctl.ownsHardSubSession(c, sessionID, profileID) {
		return
	}

	var analysis db.AnalysisResult
	err := ctl.db.WithContext(c.Request.Context()).
		Select("hardsub_processing", "available_videos").
		Where("profile_id = ? AND session_id = ?", profileID, sessionID).
		Limit(1).Find(&analysis).Error
	var state worker.HardSubProcessing
	if err == nil && len(analysis.HardSubProcessing) > 0 {
		err = json.Unmarshal(analysis.HardSubProcessing, &state)
	}
	if err != nil {
		logger.Log.Error("failed to read hardsub status", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read hardsub status"})
		return
	}
	if state.Status == "" {
		state.Status = "none"
	}

	response := gin.H{
		"status":            state.Status,
		"run_id":            state.RunID,
		"execution_backend": state.ExecutionBackend,
		"enable_tts":        state.EnableTTS,
		"available":         slices.Contains(analysis.AvailableVideos, "hardsubbed"),
	}
	if state.SafeError != "" {
		response["error"] = state.SafeError
	}
	c.JSON(http.StatusOK, response)
}

func (ctl *Controller) GenerateHardSub(c *gin.Context) {
	if ctl.queueClient == nil {
		logger.Log.Error("queue client is not configured")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "service not configured"})
		return
	}

	var req GenerateHardSubRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}

	req.SessionID = sanitizeIdentifier(req.SessionID)
	if req.SessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session_id is required"})
		return
	}
	if !isValidSessionID(req.SessionID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid session_id format"})
		return
	}
	if req.ProfileID == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}

	if !ctl.ownsHardSubSession(c, req.SessionID, req.ProfileID) {
		return
	}
	if !ctl.requireSessionProcessing(c, req.SessionID, req.ProfileID, true) {
		return
	}

	logger.Log.Info("Enqueuing hardsub generation",
		zap.String("session_id", req.SessionID),
		zap.Uint("profile_id", req.ProfileID))

	task, err := ctl.newGenerateHardSub(req.SessionID, req.ProfileID, req.EnableTTS)
	if err != nil {
		logger.Log.Error("failed to create hardsub task", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create task"})
		return
	}

	runID, err := worker.ScheduleHardSub(c.Request.Context(), ctl.db, ctl.queueClient, task)
	if errors.Is(err, worker.ErrHardSubAnalysisNotReady) {
		c.JSON(http.StatusConflict, gin.H{
			"error":      "a completed WOD analysis is required to generate subtitles",
			"error_code": "HARDSUB_ANALYSIS_NOT_READY",
		})
		return
	}
	if errors.Is(err, worker.ErrHardSubConflict) {
		c.JSON(http.StatusConflict, gin.H{
			"error":      "a hardsub job with a different narration setting is already active",
			"error_code": "HARDSUB_CONFLICT",
		})
		return
	}
	if err != nil {
		if writeSessionProcessingConflict(c, err) {
			return
		}
		logger.Log.Error("failed to enqueue hardsub task", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enqueue task"})
		return
	}

	c.JSON(http.StatusAccepted, GenerateHardSubResponse{
		Message:   "Hardsub generation started",
		TaskID:    runID,
		SessionID: req.SessionID,
	})
}
