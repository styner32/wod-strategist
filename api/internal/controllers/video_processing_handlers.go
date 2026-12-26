package controllers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wod-strategist/api/internal/logger"
	"go.uber.org/zap"
)

func (ctl *Controller) Upload(c *gin.Context) {
	sessionID := trimRequiredString(c.PostForm("session_id"))
	if sessionID == "" {
		logger.Log.Error("session_id is required")
		c.JSON(http.StatusBadRequest, gin.H{"error": "session_id is required"})
		return
	}
	if !isValidSessionID(sessionID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid session_id format"})
		return
	}

	profileID, err := ctl.resolveLegacyUploadProfile(c.Request.Context(), sessionID, c.PostForm("profile_id"))
	if err != nil {
		switch {
		case errors.Is(err, errLegacyUploadProfileRequired):
			c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		case errors.Is(err, errLegacyUploadProfileInvalid):
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid profile_id"})
		case errors.Is(err, errLegacyUploadProfileMissing):
			c.JSON(http.StatusBadRequest, gin.H{"error": "profile not found"})
		case errors.Is(err, errLegacyUploadProfileMismatch):
			c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id does not match session"})
		default:
			logger.Log.Error("failed to resolve legacy upload profile", zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve profile"})
		}
		return
	}
	if !ctl.assertOwnsProfile(c, profileID) {
		return
	}
	if !ctl.requireSessionProcessing(c, sessionID, profileID, true) {
		return
	}
	if _, err := c.FormFile("file"); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file is required"})
		return
	}
	featurePaused(c, "direct video upload is paused; please record via the mobile app")
}

// @Summary      Generate Highlight
// @Description  Highlight generation is paused.
// @Tags         highlight
// @Accept       json
// @Produce      json
// @Param        request body GenerateHighlightRequest true "Session ID and options"
// @Failure      400 {object} ErrorResponse
// @Failure      409 {object} map[string]string "FEATURE_PAUSED"
// @Failure      500 {object} ErrorResponse
// @Router       /generate-highlight [post]
func (ctl *Controller) GenerateHighlight(c *gin.Context) {
	var req GenerateHighlightRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		logger.Log.Error("failed to bind JSON", zap.Error(err))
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

	if !ctl.assertOwnsProfile(c, req.ProfileID) {
		return
	}
	if !ctl.requireSessionProcessing(c, req.SessionID, req.ProfileID, true) {
		return
	}
	featurePaused(c, "highlight generation is temporarily paused")
}

// @Summary      Verify Highlights
// @Description  Highlight verification is paused.
// @Tags         highlight
// @Accept       json
// @Produce      json
// @Param        request body VerifyHighlightsRequest true "Session ID"
// @Failure      400 {object} ErrorResponse
// @Failure      409 {object} map[string]string "FEATURE_PAUSED"
// @Failure      500 {object} ErrorResponse
// @Router       /verify-highlights [post]
func (ctl *Controller) VerifyHighlights(c *gin.Context) {
	var req VerifyHighlightsRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		logger.Log.Error("failed to bind JSON", zap.Error(err))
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

	if !ctl.assertOwnsSession(c, req.SessionID) {
		return
	}
	if !ctl.requireSessionProcessing(c, req.SessionID, 0, true) {
		return
	}
	featurePaused(c, "highlight verification is temporarily paused")
}

// @Summary      Retry Analysis
// @Description  Resumes failed recording work from its saved checkpoints. Legacy direct uploads are paused.
// @Tags         analysis
// @Accept       json
// @Produce      json
// @Param        request body RetryAnalysisRequest true "Session and profile"
// @Success      202 {object} MergeChunksResponse
// @Failure      400 {object} ErrorResponse
// @Failure      409 {object} map[string]string
// @Failure      500 {object} ErrorResponse
// @Router       /retry-analysis [post]
func (ctl *Controller) RetryAnalysis(c *gin.Context) {
	if ctl.queueClient == nil {
		logger.Log.Error("queue client is not configured")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "service not configured"})
		return
	}

	var req RetryAnalysisRequest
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

	if !ctl.assertOwnsProfile(c, req.ProfileID) {
		return
	}
	if !ctl.requireSessionProcessing(c, req.SessionID, req.ProfileID, true) {
		return
	}
	if ctl.handleRecordingMediaRetry(c, req.SessionID, req.ProfileID) {
		return
	}
	featurePaused(c, "legacy video analysis retry is paused")
}
