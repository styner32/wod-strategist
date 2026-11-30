package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/session"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"go.uber.org/zap"
)

func NewChunkAnalysisTask(sessionID, filePath, workoutType string, movements []string, injuries []string, profileID uint, startSecs, endSecs float64, heartRateBPM int, wodDescription string, workoutConfidence float64) (*asynq.Task, error) {
	payload := VideoAnalysisPayload{
		SessionID:         sessionID,
		FilePath:          filePath,
		WorkoutType:       NormalizeWorkoutType(workoutType),
		Movements:         movements,
		Injuries:          injuries,
		ProfileID:         profileID,
		StartSecs:         startSecs,
		EndSecs:           endSecs,
		HeartRateBPM:      heartRateBPM,
		WODDescription:    wodDescription,
		WorkoutConfidence: workoutConfidence,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeChunkAnalysis, data), nil
}

func NewChunkAnalysisWithSessionTask(sessionID, filePath string, profileID uint, startSecs, endSecs float64, heartRateBPM int, workoutConfidence float64) (*asynq.Task, error) {
	payload := VideoAnalysisWithSessionPayload{
		SessionID:         sessionID,
		FilePath:          filePath,
		ProfileID:         profileID,
		StartSecs:         startSecs,
		EndSecs:           endSecs,
		HeartRateBPM:      heartRateBPM,
		WorkoutConfidence: workoutConfidence,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeChunkAnalysisWithSession, data), nil
}

type chunkAnalysisRequest struct {
	SessionID               string
	FilePath                string
	ProfileID               uint
	SourceGeneration        int64
	StartSecs               float64
	EndSecs                 float64
	HeartRateBPM            int
	WorkoutConfidence       float64
	ValidateLegacySessionID bool
	RefreshPayload          *VideoAnalysisPayload
	LogLabel                string
}

func (w *Worker) handleChunkAnalysisTask(ctx context.Context, t *asynq.Task) error {
	var p VideoAnalysisPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("json.Unmarshal failed: %v: %w", err, asynq.SkipRetry)
	}

	return w.processChunkAnalysis(ctx, chunkAnalysisRequest{
		SessionID:               p.SessionID,
		FilePath:                p.FilePath,
		ProfileID:               p.ProfileID,
		SourceGeneration:        p.SourceGeneration,
		StartSecs:               p.StartSecs,
		EndSecs:                 p.EndSecs,
		HeartRateBPM:            p.HeartRateBPM,
		WorkoutConfidence:       p.WorkoutConfidence,
		ValidateLegacySessionID: true,
		RefreshPayload:          &p,
		LogLabel:                "chunk analysis",
	})
}

func (w *Worker) handleChunkAnalysisWithSessionTask(ctx context.Context, t *asynq.Task) error {
	var p VideoAnalysisWithSessionPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("json.Unmarshal failed: %v: %w", err, asynq.SkipRetry)
	}

	if _, err := session.ValidateCanonicalSessionID(p.SessionID, ""); err != nil {
		w.logger.Error("Invalid session ID", zap.String("session_id", p.SessionID), zap.Error(err))
		return fmt.Errorf("invalid session ID: %w", asynq.SkipRetry)
	}

	return w.processChunkAnalysis(ctx, chunkAnalysisRequest{
		SessionID:               p.SessionID,
		FilePath:                p.FilePath,
		ProfileID:               p.ProfileID,
		SourceGeneration:        p.SourceGeneration,
		StartSecs:               p.StartSecs,
		EndSecs:                 p.EndSecs,
		HeartRateBPM:            p.HeartRateBPM,
		WorkoutConfidence:       p.WorkoutConfidence,
		ValidateLegacySessionID: false,
		LogLabel:                "chunk analysis with session",
	})
}

func (w *Worker) processChunkAnalysis(ctx context.Context, req chunkAnalysisRequest) error {
	if handled, err := w.resumeLiveChunk(ctx, VideoAnalysisPayload{
		ProfileID: req.ProfileID,
		SessionID: req.SessionID,
		FilePath:  req.FilePath,
	}); handled {
		return err
	}

	profile, sess, err := video_analysis.ValidateChunkData(ctx, w.DB, req.ProfileID, req.SessionID, req.FilePath)
	if err != nil {
		if isChunkValidationError(err) {
			return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
		}
		return fmt.Errorf("failed to validate chunk data: %w", err)
	}

	retryCount := getRetryCount(ctx)
	w.logger.Info("Processing "+req.LogLabel,
		zap.String("session_id", req.SessionID),
		zap.String("file_path", req.FilePath),
		zap.Int("retry_count", int(retryCount)))

	if retryCount >= 3 {
		w.logger.Error("Max retries reached for "+req.LogLabel+". Marking chunk as FAILED.",
			zap.String("session_id", req.SessionID),
			zap.String("file_path", req.FilePath))
		return w.markChunkAsFailed(ctx, req.SessionID, req.FilePath,
			req.ProfileID, req.StartSecs, req.EndSecs,
			req.HeartRateBPM, req.WorkoutConfidence)
	}

	if req.ValidateLegacySessionID {
		if err := validateSessionID(req.SessionID); err != nil {
			w.logger.Error("Invalid session ID", zap.String("session_id", req.SessionID))
			return fmt.Errorf("invalid session ID: %w", asynq.SkipRetry)
		}
	}

	localFilePath, err := createTempFile("chunk", ".mp4")
	if err != nil {
		return err
	}
	defer func() {
		os.Remove(localFilePath)
	}()

	analysis, motionScore, usage, err := video_analysis.AnalyzeChunkVideo(
		ctx,
		w.DB,
		w.MediaRunner,
		w.StorageClient,
		w.GeminiClient,
		profile, sess,
		localFilePath, req.FilePath,
		req.SourceGeneration, req.StartSecs,
		req.HeartRateBPM, video_analysis.ChunkAnalysisOptions{
			TrackingContinuityEnabled: w.TrackingContinuityEnabled,
			CaptureFeedbackEnabled:    w.CaptureFeedbackEnabled,
			ActivityCountingEnabled:   w.ActivityCountingEnabled,
		})

	// Save token usage regardless of analysis outcome.
	if usage != nil {
		w.saveTokenUsage(req.SessionID, req.ProfileID, "chunk:analysis", usage)
	}

	if err != nil {
		if isChunkValidationError(err) {
			return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
		}
		if errors.Is(err, video_analysis.ErrChunkAnalysisEmpty) {
			w.logger.Warn("Chunk analysis returned empty output",
				zap.String("session_id", req.SessionID),
				zap.String("file_path", req.FilePath),
				zap.Int("retry_count", int(retryCount)))
			return fmt.Errorf("chunk analysis is empty")
		}
		w.logger.Error("Chunk analysis failed",
			zap.Error(err),
			zap.String("session_id", req.SessionID),
			zap.String("file_path", req.FilePath),
			zap.Int("retry_count", int(retryCount)))
		return fmt.Errorf("failed to analyze chunk video: %w", err)
	}

	duration := 0.0
	if w.ActivityCountingEnabled {
		duration = w.MediaRunner.ProbeVideoDuration(ctx, localFilePath)
	}

	parsed := video_analysis.ParseChunkResponse(analysis, video_analysis.ParseChunkOptions{
		DurationSecs:            duration,
		CaptureFeedbackEnabled:  w.CaptureFeedbackEnabled,
		ActivityCountingEnabled: w.ActivityCountingEnabled,
	})

	chunkResult := &db.ChunkAnalysisResult{
		SessionID:            req.SessionID,
		FilePath:             req.FilePath,
		ExerciseType:         parsed.ExerciseType,
		Status:               "COMPLETED",
		Output:               parsed.Output,
		ObservedSignals:      parsed.ObservedSignals,
		HeartRateBPM:         req.HeartRateBPM,
		WorkoutConfidence:    req.WorkoutConfidence,
		TargetConfidence:     parsed.TargetConfidence,
		TargetCues:           parsed.TargetCues,
		CaptureAssessment:    parsed.CaptureAssessment,
		MovementObservations: parsed.MovementObservations,
		MotionScore:          motionScore,
		SkipReason:           "",
	}
	chunkResult.ProfileID = req.ProfileID
	if req.StartSecs > 0 || req.EndSecs > 0 {
		chunkResult.StartSecs = &req.StartSecs
		chunkResult.EndSecs = &req.EndSecs
	}

	if err := w.persistChunkAnalysisResult(ctx, chunkResult); err != nil {
		return fmt.Errorf("failed to save chunk analysis result: %w", err)
	}
	// Tracking channel for the next chunk; never fails this chunk.
	if w.TrackingContinuityEnabled {
		video_analysis.SaveTrackingReference(ctx, w.DB, w.MediaRunner, w.StorageClient, localFilePath, chunkResult)
	}

	refreshPayload := VideoAnalysisPayload{
		SessionID:      req.SessionID,
		ProfileID:      req.ProfileID,
		WorkoutType:    sess.WorkoutType,
		WODDescription: sess.WODDescription,
		Movements:      movementHintsFromDocument(sess.MovementHints),
	}
	if req.RefreshPayload != nil {
		refreshPayload = *req.RefreshPayload
	}
	if err := w.refreshLiveActivity(ctx, refreshPayload, chunkResult); err != nil {
		return err
	}
	// Bounded recent-window coaching is a separate post-observation result.
	w.addContextualCoaching(ctx, chunkResult)

	w.logger.Info("Chunk analysis completed",
		zap.String("session_id", req.SessionID),
		zap.String("detected_exercise", parsed.ExerciseType),
		zap.String("observed_signals", parsed.ObservedSignals))
	return nil
}

func isChunkValidationError(err error) bool {
	return errors.Is(err, video_analysis.ErrInvalidFilePath) ||
		errors.Is(err, video_analysis.ErrProfileNotFound) ||
		errors.Is(err, video_analysis.ErrSessionNotFound) ||
		errors.Is(err, video_analysis.ErrInvalidSessionProfile)
}

func (w *Worker) markChunkAsFailed(ctx context.Context, sessionID string, filePath string, profileID uint, startSecs, endSecs float64, heartRateBPM int, workoutConfidence float64) error {
	chunkFailed := &db.ChunkAnalysisResult{
		SessionID:         sessionID,
		FilePath:          filePath,
		Status:            "FAILED",
		Output:            "Chunk analysis failed after max retries.",
		HeartRateBPM:      heartRateBPM,
		WorkoutConfidence: workoutConfidence,
	}
	chunkFailed.ProfileID = profileID
	if startSecs > 0 || endSecs > 0 {
		chunkFailed.StartSecs = &startSecs
		chunkFailed.EndSecs = &endSecs
	}
	w.failedLiveObservations(chunkFailed)
	if err := w.persistChunkAnalysisResult(ctx, chunkFailed); err != nil {
		return fmt.Errorf("failed to record failed chunk analysis result: %w", err)
	}
	if err := w.refreshLiveActivity(ctx, VideoAnalysisPayload{ProfileID: profileID, SessionID: sessionID}, chunkFailed); err != nil {
		return err
	}

	return asynq.SkipRetry
}
