package controllers

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wod-strategist/api/internal/worker"
)

// GetProcessingCapabilities lets clients skip direct uploads before creating
// a session or transferring a video. Each creation endpoint still checks its queue.
func (ctl *Controller) GetProcessingCapabilities(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"legacy_processing_enabled": ctl.queueClient != nil && !worker.RedisQueueDisabled(ctl.queueClient),
		"chunk_reanalysis_enabled":  ctl.enableChunkReanalysis && ctl.canEnqueueTaskType(worker.TypeChunkDebugReanalysis),
	})
}
