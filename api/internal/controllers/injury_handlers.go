package controllers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
)

type ResumeInjuryAnalysisRequest struct {
	ProfileID     uint   `json:"profile_id"`
	ExpectedRunID string `json:"expected_run_id"`
}

func (ctl *Controller) ownsInjurySession(c *gin.Context, sessionID string, profileID uint) bool {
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

// GetInjuryAnalysisStatus returns the latest durable injury analysis attempt and
// whether appended injury output is currently available on the parent WOD row.
func (ctl *Controller) GetInjuryAnalysisStatus(c *gin.Context) {
	sessionID, ok := feedbackSessionID(c)
	if !ok {
		return
	}
	profileID, ok := ctl.validateProfileID(c)
	if !ok || !ctl.ownsInjurySession(c, sessionID, profileID) {
		return
	}

	var analysis db.AnalysisResult
	err := ctl.db.WithContext(c.Request.Context()).
		Select("injury_processing", "injury_output").
		Where("profile_id = ? AND session_id = ? AND analysis_type = ?", profileID, sessionID, db.AnalysisTypeWOD).
		Limit(1).Find(&analysis).Error
	var state worker.InjuryProcessing
	if err == nil && len(analysis.InjuryProcessing) > 0 {
		err = json.Unmarshal(analysis.InjuryProcessing, &state)
	}
	if err != nil {
		logger.Log.Error("failed to read injury analysis status", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read injury analysis status"})
		return
	}
	if state.Status == "" {
		state.Status = "none"
	}

	injuries := state.Injuries
	if injuries == nil {
		injuries = []string{}
	}
	response := gin.H{
		"status":            state.Status,
		"run_id":            state.RunID,
		"execution_backend": state.ExecutionBackend,
		"available":         strings.TrimSpace(analysis.InjuryOutput) != "",
		"injuries":          injuries,
	}
	if state.SafeError != "" {
		response["error"] = state.SafeError
	}
	c.JSON(http.StatusOK, response)
}

// ResumeInjuryAnalysis starts a new injury analysis attempt for a completed WOD row
// that already carries injury inputs, or returns the active run ID idempotently.
func (ctl *Controller) ResumeInjuryAnalysis(c *gin.Context) {
	if ctl.queueClient == nil {
		logger.Log.Error("queue client is not configured")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "service not configured"})
		return
	}
	sessionID, ok := feedbackSessionID(c)
	if !ok {
		return
	}
	var req ResumeInjuryAnalysisRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if raw := strings.TrimSpace(c.Query("profile_id")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || parsed == 0 || (req.ProfileID != 0 && req.ProfileID != uint(parsed)) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or conflicting profile_id"})
			return
		}
		req.ProfileID = uint(parsed)
	}
	if req.ProfileID == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return
	}
	if !ctl.ownsInjurySession(c, sessionID, req.ProfileID) {
		return
	}
	if !ctl.requireSessionProcessing(c, sessionID, req.ProfileID, true) {
		return
	}

	runID, err := worker.ResumeInjuryAnalysis(c.Request.Context(), ctl.db, ctl.queueClient, req.ProfileID, sessionID, req.ExpectedRunID)
	if errors.Is(err, worker.ErrInjuryAnalysisStale) {
		c.JSON(http.StatusConflict, gin.H{
			"error":      "injury analysis changed since the last status check",
			"error_code": "INJURY_ANALYSIS_STALE",
		})
		return
	}
	if errors.Is(err, worker.ErrInjuryAnalysisNotReady) {
		c.JSON(http.StatusConflict, gin.H{
			"error":      "a completed WOD analysis is required to resume injury analysis",
			"error_code": "INJURY_ANALYSIS_NOT_READY",
		})
		return
	}
	if errors.Is(err, worker.ErrInjuryNotApplicable) {
		c.JSON(http.StatusConflict, gin.H{
			"error":      "no injury analysis inputs are recorded for this session",
			"error_code": "INJURY_NOT_APPLICABLE",
		})
		return
	}
	if err != nil {
		if writeSessionProcessingConflict(c, err) {
			return
		}
		logger.Log.Error("failed to resume injury analysis", zap.String("session_id", sessionID), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enqueue task"})
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"message":    "Injury analysis started",
		"task_id":    runID,
		"session_id": sessionID,
	})
}
