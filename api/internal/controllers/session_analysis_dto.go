package controllers

import (
	"time"

	"github.com/wod-strategist/api/internal/db"
)

type SessionAnalysisResultResponse struct {
	db.AnalysisResult
	WorkoutType string `json:"workout_type"`
}

type ChunkPreparationStatus struct {
	Total                         int    `json:"total"`
	NativeReady                   int    `json:"native_ready"`
	CloudTasksReady               int    `json:"cloud_tasks_ready"`
	RedisReady                    int    `json:"redis_ready"`
	AICloudTasks                  int    `json:"ai_cloud_tasks"`
	AIRedis                       int    `json:"ai_redis"`
	CoordinateExecutionBackend          string `json:"coordinate_execution_backend,omitempty"`
	MergeExecutionBackend               string `json:"merge_execution_backend,omitempty"`
	AnalysisPreparationExecutionBackend string `json:"analysis_preparation_execution_backend,omitempty"`
	VideoAnalysisExecutionBackend       string `json:"video_analysis_execution_backend,omitempty"`
	Pass2PollExecutionBackend     string `json:"pass2_poll_execution_backend,omitempty"`
	Pass2SegmentExecutionBackend  string `json:"pass2_segment_execution_backend,omitempty"`
	FinalizeExecutionBackend      string `json:"finalize_execution_backend,omitempty"`
	CanRetry                      bool   `json:"can_retry"`
	RetryPending                  bool   `json:"retry_pending,omitempty"`
	RetryStage                    string `json:"retry_stage,omitempty"`
}

type SessionAnalysisResponse struct {
	ChunkPreparation            *ChunkPreparationStatus        `json:"chunk_preparation,omitempty"`
	SessionID                   string                         `json:"session_id"`
	WODDescription              string                         `json:"wod_description,omitempty"`
	Analysis                    *SessionAnalysisResultResponse `json:"analysis"`
	Chunks                      []db.ChunkAnalysisResult       `json:"chunks"`
	Feedback                    []db.AnalysisFeedback          `json:"feedback"`
	MovementHints               []string                       `json:"movement_hints"`
	AdditionalObservedMovements []string                       `json:"additional_observed_movements"`
	CorrectionsUpdatedAt        *time.Time                     `json:"corrections_updated_at"`
}
