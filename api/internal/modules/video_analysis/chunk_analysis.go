package video_analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/storage"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var ErrInvalidFilePath = errors.New("invalid file path")
var ErrProfileNotFound = errors.New("profile not found")
var ErrSessionNotFound = errors.New("session not found")
var ErrInvalidSessionProfile = errors.New("session belongs to another profile")
var ErrChunkAnalysisEmpty = errors.New("chunk analysis is empty")

func ValidateChunkData(ctx context.Context, dbConn *gorm.DB, profileID uint, sessionID string, filePath string) (*db.Profile, *db.Session, error) {
	if !strings.HasPrefix(filePath, "gs://") {
		return nil, nil, ErrInvalidFilePath
	}

	var profile db.Profile
	if err := dbConn.WithContext(ctx).Where("id = ?", profileID).First(&profile).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Log.Error("No profile found", zap.Uint("profile_id", profileID))
			return nil, nil, ErrProfileNotFound
		}
		logger.Log.Error("Failed to load profile", zap.Uint("profile_id", profileID))
		return nil, nil, err
	}

	var session db.Session
	if err := dbConn.WithContext(ctx).Where("session_id = ?", sessionID).First(&session).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Log.Error("No session found", zap.String("session_id", sessionID))
			return nil, nil, ErrSessionNotFound
		}
		logger.Log.Error("Failed to load session", zap.String("session_id", sessionID))
		return nil, nil, err
	}

	if session.ProfileID != profileID {
		logger.Log.Error("Session belongs to another profile", zap.String("session_id", sessionID), zap.Uint("profile_id", profileID))
		return nil, nil, ErrInvalidSessionProfile
	}

	return &profile, &session, nil
}

func loadCompletedPriorChunks(ctx context.Context, dbConn *gorm.DB, profileID uint, sessionID, filePath string) []db.ChunkAnalysisResult {
	var rows []db.ChunkAnalysisResult
	if err := dbConn.WithContext(ctx).
		Where("session_id = ? AND profile_id = ? AND status = ? AND file_path <> ? AND start_secs IS NOT NULL AND end_secs IS NOT NULL",
			sessionID, profileID, "COMPLETED", filePath).
		Order("start_secs ASC, id ASC").
		Find(&rows).Error; err != nil {
		logger.Log.Warn("failed to load completed prior chunks", zap.String("session_id", sessionID), zap.Uint("profile_id", profileID), zap.Error(err))
		return nil
	}
	return rows
}

func AnalyzeChunkVideo(
	ctx context.Context,
	dbConn *gorm.DB,
	mediaRunner *media.Runner,
	storageClient *storage.Client,
	geminiClient *gemini.Client,
	profile *db.Profile,
	session *db.Session,
	localFilePath string,
	filePath string,
	sourceGeneration int64,
	startSecs float64,
	heartRateBPM int,
	opts ChunkAnalysisOptions,
) (string, *float64, *gemini.TokenUsage, error) {
	err := storageClient.DownloadFileWithGeneration(ctx, filePath, sourceGeneration, localFilePath)
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to download chunk file from GCS: %w", err)
	}

	waitMotionScore := startMotionProbe(ctx, mediaRunner, localFilePath)
	defer waitMotionScore()

	var priorChunks []db.ChunkAnalysisResult
	if startSecs > 0 {
		priorChunks = loadCompletedPriorChunks(ctx, dbConn, profile.ID, session.SessionID, filePath)
	}

	trackingPrompt, trackingImages := BuildTrackingInputs(ctx, storageClient, priorChunks, TrackingInputParams{
		Enabled:      opts.TrackingContinuityEnabled,
		WorkoutType:  session.WorkoutType,
		CaptureStart: startSecs,
	})

	chunkPrompt := prompt.BuildChunkAnalysis(
		buildChunkPromptInput(ctx, dbConn, profile, session, priorChunks, heartRateBPM, opts, trackingPrompt),
	)

	callCtx := gemini.WithMaxOutputTokens(
		gemini.WithResponseSchema(ctx, BuildChunkResponseSchema(opts)),
		ChunkMaxOutputTokens,
	)

	analysis, geminiFile, usage, err := geminiClient.AnalyzeChunkVideo(
		callCtx,
		localFilePath,
		chunkPrompt,
		gemini.ModelHydrogen4,
		trackingImages,
	)

	if geminiFile != "" {
		defer func() {
			geminiClient.DeleteFile(ctx, geminiFile)
		}()
	}

	if err != nil {
		logger.Log.Error("Failed to analyze chunk video", zap.Error(err), zap.String("session_id", session.SessionID), zap.String("file_path", filePath))
		return "", nil, usage, err
	}

	motionScore := waitMotionScore()

	if strings.TrimSpace(analysis) == "" {
		logger.Log.Warn("Chunk analysis returned empty output", zap.String("session_id", session.SessionID), zap.String("file_path", filePath))
		return "", nil, usage, ErrChunkAnalysisEmpty
	}

	return analysis, motionScore, usage, nil
}

func startMotionProbe(ctx context.Context, runner *media.Runner, path string) func() *float64 {
	var (
		score *float64
		wg    sync.WaitGroup
	)

	wg.Go(func() {
		s, err := runner.ProbeMotionScore(ctx, path)
		if err != nil {
			logger.Log.Warn("motion probe failed", zap.Error(err))
			return
		}
		score = &s
	})

	return func() *float64 {
		wg.Wait()
		return score
	}
}
