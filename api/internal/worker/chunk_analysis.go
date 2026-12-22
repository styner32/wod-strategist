package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/session"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"go.uber.org/zap"
)

type chunkAnalysisStage string

const (
	chunkAnalysisStagePrepare chunkAnalysisStage = "prepare"
	chunkAnalysisStageModel   chunkAnalysisStage = "model"
	chunkAnalysisStageParse   chunkAnalysisStage = "parse"
	chunkAnalysisStagePersist chunkAnalysisStage = "persist"
)

type chunkAnalysisStageError struct {
	stage chunkAnalysisStage
	err   error
}

func (e *chunkAnalysisStageError) Error() string { return e.err.Error() }
func (e *chunkAnalysisStageError) Unwrap() error { return e.err }

var chunkPersistRetryDelays = []time.Duration{100 * time.Millisecond, 250 * time.Millisecond}

func isRetryableChunkPersistError(ctx context.Context, err error) bool {
	if err == nil || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	if errors.Is(err, asynq.SkipRetry) || errors.Is(err, db.ErrSessionWorkCancelled) || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if strings.HasPrefix(pgErr.Code, "08") || pgErr.Code == "57P01" || pgErr.Code == "40001" {
			return true
		}
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"unexpected eof", "connection reset", "broken pipe", "bad connection", "connection refused"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func retryChunkPersist(ctx context.Context, op func() error) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = op()
		if err == nil || attempt >= len(chunkPersistRetryDelays) || !isRetryableChunkPersistError(ctx, err) {
			return err
		}
		delay := chunkPersistRetryDelays[attempt]
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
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

func (w *Worker) handleChunkAnalysisWithSessionTask(ctx context.Context, t *asynq.Task) error {
	var p VideoAnalysisWithSessionPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("json.Unmarshal failed: %v: %w", err, asynq.SkipRetry)
	}

	if _, err := session.ValidateCanonicalSessionID(p.SessionID, ""); err != nil {
		w.logger.Error("Invalid session ID", zap.String("session_id", p.SessionID), zap.Error(err))
		return fmt.Errorf("invalid session ID: %w", asynq.SkipRetry)
	}

	return w.processChunkAnalysis(ctx, p)
}

func (w *Worker) processChunkAnalysis(ctx context.Context, p VideoAnalysisWithSessionPayload) error {
	if handled, err := w.resumeLiveChunk(ctx, VideoAnalysisPayload{
		ProfileID: p.ProfileID,
		SessionID: p.SessionID,
		FilePath:  p.FilePath,
	}); handled {
		return err
	}

	profile, sess, err := video_analysis.ValidateChunkData(ctx, w.DB, p.ProfileID, p.SessionID, p.FilePath)
	if err != nil {
		if isChunkValidationError(err) {
			return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
		}
		return &chunkAnalysisStageError{stage: chunkAnalysisStagePrepare, err: fmt.Errorf("failed to validate chunk data: %w", err)}
	}

	retryCount := getRetryCount(ctx)
	w.logger.Info("Processing chunk analysis with session",
		zap.String("session_id", p.SessionID),
		zap.String("file_path", p.FilePath),
		zap.Int("retry_count", int(retryCount)))

	if retryCount >= 3 {
		w.logger.Error("Max retries reached for chunk analysis with session. Marking chunk as FAILED.",
			zap.String("session_id", p.SessionID),
			zap.String("file_path", p.FilePath))
		return w.markChunkAsFailed(ctx, p)
	}

	localFilePath, err := createTempFile("chunk", ".mp4")
	if err != nil {
		return &chunkAnalysisStageError{stage: chunkAnalysisStagePrepare, err: err}
	}
	defer func() {
		os.Remove(localFilePath)
	}()

	prepared, err := video_analysis.PrepareChunkInputs(
		ctx,
		w.DB,
		w.MediaRunner,
		w.StorageClient,
		profile, sess,
		localFilePath, p.FilePath,
		p.SourceGeneration, p.StartSecs,
		p.HeartRateBPM,
	)
	if err != nil {
		w.logger.Error("Chunk analysis preparation failed",
			zap.Error(err),
			zap.String("session_id", p.SessionID),
			zap.String("file_path", p.FilePath),
			zap.Int("retry_count", int(retryCount)))
		return &chunkAnalysisStageError{stage: chunkAnalysisStagePrepare, err: fmt.Errorf("failed to analyze chunk video: %w", err)}
	}
	defer prepared.WaitMotionScore()

	var probedDuration float64
	analysis, usage, err := w.analyzeChunkWithFrameGridOrGeminiSplit(
		ctx,
		p.SessionID,
		p.ProfileID,
		sess.WorkoutType,
		localFilePath,
		prepared.StaticPrompt,
		prepared.Prompt,
		prepared.TrackingImages,
		&probedDuration,
	)

	// Save token usage regardless of analysis outcome.
	if usage != nil {
		requestKey := ""
		if p.MediaDispatchVersion > 0 {
			requestKey = chunkAnalysisTaskID(p)
		}
		w.saveTokenUsageForRequest(p.SessionID, p.ProfileID, "chunk:analysis", requestKey, usage)
	}

	if err != nil {
		if errors.Is(err, video_analysis.ErrChunkAnalysisEmpty) {
			w.logger.Warn("Chunk analysis returned empty output",
				zap.String("session_id", p.SessionID),
				zap.String("file_path", p.FilePath),
				zap.Int("retry_count", int(retryCount)))
			return &chunkAnalysisStageError{stage: chunkAnalysisStageModel, err: fmt.Errorf("%w", video_analysis.ErrChunkAnalysisEmpty)}
		}
		w.logger.Error("Chunk analysis failed",
			zap.Error(err),
			zap.String("session_id", p.SessionID),
			zap.String("file_path", p.FilePath),
			zap.Int("retry_count", int(retryCount)))
		return &chunkAnalysisStageError{stage: chunkAnalysisStageModel, err: fmt.Errorf("failed to analyze chunk video: %w", err)}
	}

	motionScore := prepared.WaitMotionScore()

	duration := probedDuration
	if duration <= 0 {
		duration = w.effectiveMediaRunner().ProbeVideoDuration(ctx, localFilePath)
	}

	parsed, err := video_analysis.ParseChunkResponseStrict(analysis, video_analysis.ParseChunkOptions{
		DurationSecs: duration,
	})
	if err != nil {
		w.logger.Warn("Chunk analysis returned malformed structured response",
			zap.Error(err),
			zap.String("session_id", p.SessionID),
			zap.String("file_path", p.FilePath),
			zap.Int("retry_count", int(retryCount)))
		return &chunkAnalysisStageError{stage: chunkAnalysisStageParse, err: fmt.Errorf("failed to parse chunk analysis response: %w", err)}
	}

	chunkResult := &db.ChunkAnalysisResult{
		SessionID:            p.SessionID,
		FilePath:             p.FilePath,
		ExerciseType:         parsed.ExerciseType,
		Status:               "COMPLETED",
		Output:               parsed.Output,
		ObservedSignals:      parsed.ObservedSignals,
		HeartRateBPM:         p.HeartRateBPM,
		WorkoutConfidence:    p.WorkoutConfidence,
		TargetConfidence:     parsed.TargetConfidence,
		TargetCues:           parsed.TargetCues,
		CaptureAssessment:    parsed.CaptureAssessment,
		MovementObservations: parsed.MovementObservations,
		MotionScore:          motionScore,
		SkipReason:           "",
	}

	chunkResult.ProfileID = p.ProfileID
	if p.StartSecs > 0 || p.EndSecs > 0 {
		chunkResult.StartSecs = &p.StartSecs
		chunkResult.EndSecs = &p.EndSecs
	}

	if err := retryChunkPersist(ctx, func() error {
		return w.persistChunkAnalysisResult(ctx, chunkResult)
	}); err != nil {
		return &chunkAnalysisStageError{stage: chunkAnalysisStagePersist, err: fmt.Errorf("failed to save chunk analysis result: %w", err)}
	}
	// Tracking channel for the next chunk; never fails this chunk.
	video_analysis.SaveTrackingReference(ctx, w.DB, w.MediaRunner, w.StorageClient, localFilePath, chunkResult)

	if err := retryChunkPersist(ctx, func() error {
		return w.refreshLiveActivity(ctx, chunkResult)
	}); err != nil {
		return &chunkAnalysisStageError{stage: chunkAnalysisStagePersist, err: err}
	}
	// Bounded recent-window coaching is a separate post-observation result.
	w.addContextualCoaching(ctx, chunkResult)

	w.logger.Info("Chunk analysis completed",
		zap.String("session_id", p.SessionID),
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

func failedChunkAnalysisResult(p VideoAnalysisWithSessionPayload, message string) *db.ChunkAnalysisResult {
	chunkFailed := &db.ChunkAnalysisResult{
		SessionID:         p.SessionID,
		ProfileID:         p.ProfileID,
		FilePath:          p.FilePath,
		Status:            "FAILED",
		Output:            message,
		HeartRateBPM:      p.HeartRateBPM,
		WorkoutConfidence: p.WorkoutConfidence,
	}
	if p.StartSecs > 0 || p.EndSecs > 0 {
		chunkFailed.StartSecs = &p.StartSecs
		chunkFailed.EndSecs = &p.EndSecs
	}
	failedLiveObservations(chunkFailed)
	return chunkFailed
}

func (w *Worker) markChunkAsFailed(ctx context.Context, p VideoAnalysisWithSessionPayload) error {
	chunkFailed := failedChunkAnalysisResult(p, "Chunk analysis failed after max retries.")
	if err := w.persistChunkAnalysisResult(ctx, chunkFailed); err != nil {
		return fmt.Errorf("failed to record failed chunk analysis result: %w", err)
	}
	if err := w.refreshLiveActivity(ctx, chunkFailed); err != nil {
		return err
	}

	return asynq.SkipRetry
}
