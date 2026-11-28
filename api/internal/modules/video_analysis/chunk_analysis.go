package video_analysis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/modules/prompt"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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

var sceneScoreRegex = regexp.MustCompile(`lavfi\.scene_score=([\d.]+)`)

type sessionWorkContextKey struct{}
type sessionPublicationTransactionKey struct{}
type sessionWorkGuard struct {
	database     *gorm.DB
	sessionID    string
	profileID    uint
	automatic    bool
	stillCurrent func(context.Context) (bool, error)
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func withSessionPublication(ctx context.Context, dbConn *gorm.DB, profileID uint, sessionID string, fn func(*gorm.DB) error) error {
	guard, manual := ctx.Value(sessionWorkContextKey{}).(*sessionWorkGuard)
	if !manual || guard.automatic {
		return db.WithSessionAutomaticWork(ctx, dbConn, profileID, sessionID, func(tx *gorm.DB) error {
			// A leased automatic stage can be superseded independently of archive.
			// Recheck its token while the session fence prevents another claimant
			// from replacing it between this check and the publication.
			if guard != nil && guard.stillCurrent != nil {
				current, err := guard.stillCurrent(context.WithValue(ctx, sessionPublicationTransactionKey{}, tx))
				if err != nil {
					return err
				}
				if !current {
					return db.ErrSessionWorkCancelled
				}
			}
			return fn(tx)
		})
	}
	return dbConn.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var parent db.AnalysisResult
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("session_id = ?", sessionID).First(&parent).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && (parent.ArchivedAt != nil || (profileID != 0 && parent.ProfileID != profileID)) {
			return db.ErrSessionWorkCancelled
		}
		//if err = guard.allowed(ctx); err != nil {
		//return err
		//}
		return fn(tx)
	})
}

func isNonExerciseMovement(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.NewReplacer("_", " ", "-", " ", "/", " ", "[", " ", "]", " ").Replace(normalized)
	normalized = strings.Join(strings.Fields(normalized), " ")

	switch normalized {
	case "", "walk", "walking", "rest", "setup", "rest setup", "recovery", "not exercise", "no exercise", "noexercise", "unknown":
		return true
	}

	return strings.HasPrefix(normalized, "rest ") ||
		strings.HasPrefix(normalized, "setup ") ||
		strings.HasPrefix(normalized, "recovery ")
}

func stripJSONFence(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		if i := strings.Index(raw, "\n"); i >= 0 {
			raw = raw[i+1:]
		}
		raw = strings.TrimSuffix(strings.TrimSpace(raw), "```")
	}
	return strings.TrimSpace(raw)
}

// createTempFile creates a temporary file with a kernel-generated random name
// in os.TempDir(). The prefix is used for human readability in debug logs.
// The caller is responsible for removing the file when done.
func createTempFile(prefix, ext string) (string, error) {
	f, err := os.CreateTemp("", prefix+"-*"+ext)
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	path := f.Name()
	f.Close()
	return path, nil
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
	profileID uint,
	sessionID string,
	localFilePath string,
	filePath string,
	sourceGeneration int64,
	startSecs float64,
	heartRateBPM int,
	opts ChunkAnalysisOptions,
) (string, *float64, *gemini.TokenUsage, error) {
	profile, session, err := ValidateChunkData(ctx, dbConn, profileID, sessionID, filePath)
	if err != nil {
		return "", nil, nil, err
	}

	err = storageClient.DownloadFileWithGeneration(ctx, filePath, sourceGeneration, localFilePath)
	if err != nil {
		return "", nil, nil, fmt.Errorf(": %w", err)
	}

	waitMotionScore := startMotionProbe(ctx, mediaRunner, localFilePath)
	defer waitMotionScore()

	var priorChunks []db.ChunkAnalysisResult
	if startSecs > 0 {
		priorChunks = loadCompletedPriorChunks(ctx, dbConn, profileID, sessionID, filePath)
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
			ctx,
			localFilePath,
			chunkPrompt,
			gemini.ModelHydrogen4,
			trackingImages,
		)
	} else {
		analysis, geminiFile, usage, err = geminiClient.AnalyzeChunkVideo(ctx, localFilePath, chunkPrompt, gemini.ModelHydrogen4)
	}

	if geminiFile != "" {
		defer func() {
			geminiClient.DeleteFile(ctx, geminiFile)
		}()
	}

	if err != nil {
		logger.Log.Error("Failed to analyze chunk video", zap.Error(err), zap.String("session_id", sessionID), zap.String("file_path", filePath))
		return "", nil, usage, err
	}

	motionScore := waitMotionScore()

	if analysis == "" {
		logger.Log.Warn("Chunk analysis returned empty output", zap.String("session_id", sessionID), zap.String("file_path", filePath))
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
