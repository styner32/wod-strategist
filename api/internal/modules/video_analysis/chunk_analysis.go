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
	"go.uber.org/zap"
	"google.golang.org/genai"
	"gorm.io/gorm"
)

var ErrInvalidFilePath = errors.New("invalid file path")
var ErrProfileNotFound = errors.New("profile not found")
var ErrSessionNotFound = errors.New("session not found")
var ErrInvalidSessionProfile = errors.New("session belongs to another profile")
var ErrChunkAnalysisEmpty = errors.New("chunk analysis is empty")

// TODO: Remove ChunkStorageClient and ChunkGeminiClient and accept concrete
// *storage.Client and *gemini.Client directly once worker session cancellation
// fencing (sessionWorkStorage / sessionWorkGemini) moves to an HTTP RoundTripper.
type ChunkStorageClient interface {
	DownloadFile(ctx context.Context, gcsURI, destPath string) error
	DownloadFileWithGeneration(ctx context.Context, gcsURI string, generation int64, destPath string) error
	UploadFromFile(ctx context.Context, localPath, objectName string) (string, error)
	BucketName() string
}

type ChunkGeminiClient interface {
	AnalyzeChunkVideo(ctx context.Context, filePath, prompt, model string) (string, string, *gemini.TokenUsage, error)
	AnalyzeChunkVideoWithImages(ctx context.Context, filePath, prompt, model string, images [][]byte) (string, string, *gemini.TokenUsage, error)
	DeleteFile(ctx context.Context, name string) error
}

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
	storageClient ChunkStorageClient,
	geminiClient ChunkGeminiClient,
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

	var analysis string
	var geminiFile string
	var usage *gemini.TokenUsage

	if len(trackingImages) > 0 {
		analysis, geminiFile, usage, err = geminiClient.AnalyzeChunkVideoWithImages(
			gemini.WithResponseSchema(ctx, BuildChunkResponseSchema(opts)),
			localFilePath,
			chunkPrompt,
			gemini.ModelHydrogen4,
			trackingImages,
		)
	} else {
		analysis, geminiFile, usage, err = geminiClient.AnalyzeChunkVideo(
			gemini.WithResponseSchema(ctx, BuildChunkResponseSchema(opts)),
			localFilePath,
			chunkPrompt,
			gemini.ModelHydrogen4,
		)
	}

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

	if analysis == "" {
		logger.Log.Warn("Chunk analysis returned empty output", zap.String("session_id", session.SessionID), zap.String("file_path", filePath))
		return "", nil, usage, ErrChunkAnalysisEmpty
	}

	return analysis, motionScore, usage, nil
}

func BuildChunkResponseSchema(opts ChunkAnalysisOptions) *genai.Schema {
	schema := &genai.Schema{
		Type:     genai.TypeObject,
		Required: []string{"has_exercise", "exercise_type", "coaching_feedback"},
		Properties: map[string]*genai.Schema{
			"has_exercise":      {Type: genai.TypeBoolean},
			"exercise_type":     {Type: genai.TypeString},
			"coaching_feedback": {Type: genai.TypeString},
			"observed_signals": {Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
				"movement":                     {Type: genai.TypeString},
				"activity_state":               {Type: genai.TypeString, Enum: []string{"exercise", "walking", "rest_setup", "unknown"}},
				"set_duration_s":               {Type: genai.TypeNumber},
				"rep_count":                    {Type: genai.TypeInteger},
				"avg_cadence_s":                {Type: genai.TypeNumber},
				"exertion_estimate":            {Type: genai.TypeString},
				"form_issues_seen":             {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
				"fatigue_visually_established": {Type: genai.TypeBoolean},
				"fatigue_evidence_types":       {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
				"fatigue_evidence":             {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
			}},
			"target_person": {Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
				"matched_cues": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeString}},
				"ambiguous":    {Type: genai.TypeBoolean},
				"confidence":   {Type: genai.TypeNumber},
			}},
		},
	}

	if opts.TrackingContinuityEnabled {
		schema.Properties["target_person"].Properties["boxes"] = &genai.Schema{Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{
			"t":      {Type: genai.TypeNumber},
			"box_2d": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeNumber}},
		}}}
		schema.Properties["target_person"].Properties["frame_region"] = &genai.Schema{Type: genai.TypeString, Nullable: genai.Ptr(true), Enum: []string{"left", "center", "right"}}
		schema.Properties["target_person"].Properties["station"] = &genai.Schema{Type: genai.TypeString}
	}

	if opts.CaptureFeedbackEnabled {
		schema.Properties["capture_assessment"] = &genai.Schema{Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
			"state":    {Type: genai.TypeString, Enum: []string{"good", "needs_adjustment", "unknown"}},
			"issue":    {Type: genai.TypeString, Nullable: genai.Ptr(true), Enum: []string{"tilt", "viewpoint", "framing", "occlusion", "dark", "backlight"}},
			"evidence": {Type: genai.TypeString},
			"advice": {Type: genai.TypeObject, Properties: map[string]*genai.Schema{
				"ko": {Type: genai.TypeString},
				"en": {Type: genai.TypeString},
			}},
		}}
	}

	if opts.ActivityCountingEnabled {
		schema.Properties["movement_observations"] = &genai.Schema{Type: genai.TypeObject, Nullable: genai.Ptr(true), Properties: map[string]*genai.Schema{
			"version":        {Type: genai.TypeInteger},
			"target_state":   {Type: genai.TypeString, Enum: []string{"identified", "ambiguous", "not_visible", "unknown"}},
			"activity_state": {Type: genai.TypeString, Enum: []string{"exercise", "rest", "unknown"}},
			"events": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{
				"movement":   {Type: genai.TypeString},
				"unit":       {Type: genai.TypeString, Enum: []string{"reps", "seconds"}},
				"start_secs": {Type: genai.TypeNumber},
				"end_secs":   {Type: genai.TypeNumber},
				"complete":   {Type: genai.TypeBoolean},
				"evidence":   {Type: genai.TypeString},
			}}},
			"unassessed": {Type: genai.TypeArray, Items: &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{
				"start_secs": {Type: genai.TypeNumber},
				"end_secs":   {Type: genai.TypeNumber},
				"reason":     {Type: genai.TypeString},
				"movement":   {Type: genai.TypeString},
			}}},
		}}
	}

	return schema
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
