package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	gcs "cloud.google.com/go/storage"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/cost"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	TypeVideoAnalysis            = "video:analysis"
	TypeChunkAnalysisWithSession = "chunk:analysis-with-session"
	TypeInjuryAnalysis           = "injury:analysis"
	TypeGenerateHighlight        = "highlight:generate"
	TypeVerifyHighlights         = "highlight:verify"
	TypeGenerateHardSub          = "hardsub:generate"
	TypeSensorTelemetry          = "sensor:telemetry"
	SensorQueueName              = "sensor"
	WorkoutTypeWOD               = "wod"
	WorkoutTypeWarmup            = "warmup"
	WorkoutTypeAccessory         = "accessory"
	WorkoutTypeCooldown          = "cooldown"
)

type contextKey string

const (
	retryCountContextKey contextKey = "retry_count"
	maxRetryContextKey   contextKey = "max_retry"
)

// WithRetryCount returns a context with an overridden retry count (primarily for tests).
func WithRetryCount(ctx context.Context, retryCount int) context.Context {
	return context.WithValue(ctx, retryCountContextKey, retryCount)
}

func getRetryCount(ctx context.Context) int {
	if count, ok := ctx.Value(retryCountContextKey).(int); ok {
		return count
	}
	if count, ok := asynq.GetRetryCount(ctx); ok {
		return count
	}
	return 0
}

// WithMaxRetry returns a context with an overridden max retry count (used by HTTP tasks and tests).
func WithMaxRetry(ctx context.Context, maxRetry int) context.Context {
	return context.WithValue(ctx, maxRetryContextKey, maxRetry)
}

func getMaxRetry(ctx context.Context, defaultMax int) int {
	if maxRetry, ok := ctx.Value(maxRetryContextKey).(int); ok {
		if maxRetry < 0 {
			return 0
		}
		return maxRetry
	}
	if maxRetry, ok := asynq.GetMaxRetry(ctx); ok {
		if maxRetry < 0 {
			return 0
		}
		return maxRetry
	}
	return defaultMax
}

// SensorTelemetryPayload is the minimal queue message for sensor processing.
type SensorTelemetryPayload struct {
	AnalysisResultID uint   `json:"analysis_result_id"`
	ProfileID        uint   `json:"profile_id"`
	RequestID        string `json:"request_id"`
	Version          int64  `json:"version"`
}

// NewSensorTelemetryTask constructs an asynq task for sensor telemetry processing with MaxRetry(0).
func NewSensorTelemetryTask(analysisResultID, profileID uint, requestID string, version int64) (*asynq.Task, error) {
	payload, err := json.Marshal(SensorTelemetryPayload{
		AnalysisResultID: analysisResultID,
		ProfileID:        profileID,
		RequestID:        requestID,
		Version:          version,
	})
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeSensorTelemetry, payload, asynq.MaxRetry(0), asynq.Queue(SensorQueueName)), nil
}

// VideoAnalysisPayload is reused by video analysis, chunk analysis, and merge chunks tasks.
type VideoAnalysisPayload struct {
	MediaRunID            uint  `json:"media_run_id,omitempty"`
	MediaDispatchVersion  int64 `json:"media_dispatch_version,omitempty"`
	RecordingChunkID      uint  `json:"recording_chunk_id,omitempty"`
	SourceGeneration      int64 `json:"source_generation,omitempty"`
	AnalysisPreparationID uint  `json:"analysis_preparation_id,omitempty"`

	SessionID         string
	FilePath          string
	WorkoutType       string
	Movements         []string
	Injuries          []string
	ProfileID         uint
	StartSecs         float64
	EndSecs           float64
	HeartRateBPM      int       `json:"heart_rate_bpm,omitempty"`     // BLE heart rate associated with the chunk; exact sample time is unavailable
	EnableTTS         bool      `json:"enable_tts,omitempty"`         // generate TTS narration in hardsub
	WODDescription    string    `json:"wod_description,omitempty"`    // user-supplied WOD descriptor (e.g. "Fran", "For Time: 5 rounds of...")
	WorkoutConfidence float64   `json:"workout_confidence,omitempty"` // client-side workout confidence index
	PipelineMode      string    `json:"pipeline_mode,omitempty"`
	MergeRequestedAt  time.Time `json:"merge_requested_at,omitempty"`
}

// VideoAnalysisWithSessionPayload is used when session_id is available (when user has selected a session to upload)
type VideoAnalysisWithSessionPayload struct {
	RecordingChunkID uint  `json:"recording_chunk_id,omitempty"`
	SourceGeneration int64 `json:"source_generation,omitempty"`

	SessionID         string
	FilePath          string
	ProfileID         uint
	StartSecs         float64
	EndSecs           float64
	HeartRateBPM      int     `json:"heart_rate_bpm,omitempty"`     // BLE heart rate associated with the chunk; exact sample time is unavailable
	EnableTTS         bool    `json:"enable_tts,omitempty"`         // generate TTS narration in hardsub
	WorkoutConfidence float64 `json:"workout_confidence,omitempty"` // client-side workout confidence index
}

// HighlightObservation is an exact, evidence-backed moment inside a padded
// playback event. Observation ranges are never expanded merely to satisfy the
// playback-duration contract.
type HighlightObservation struct {
	Start      string   `json:"start"`
	End        string   `json:"end"`
	Type       string   `json:"type"` // positive_form, form_issue, fatigue_onset, technique_event
	Reason     string   `json:"reason"`
	Confidence *float64 `json:"confidence,omitempty"`
	Verified   *bool    `json:"verified,omitempty"`
}

// HighlightSegment is the backward-compatible playback event shared between
// video analysis, verification, reel generation, and clients. The legacy flat
// fields remain populated while v2 events also preserve exact observations.
type HighlightSegment struct {
	Version      int                    `json:"version,omitempty"`
	Start        string                 `json:"start"`                // padded playback start, e.g. "0:15"
	End          string                 `json:"end"`                  // padded playback end, e.g. "0:28"
	Type         string                 `json:"type"`                 // best_form, worst_form, fatigue_point, mixed_form, key_moment
	Movement     string                 `json:"movement,omitempty"`   // which exercise (e.g. "Snatch", "Pull-up")
	Reason       string                 `json:"reason"`               // backward-compatible event summary
	Confidence   *float64               `json:"confidence,omitempty"` // flat evidence input only; v2 keeps this per observation
	Tags         []string               `json:"tags,omitempty"`
	Observations []HighlightObservation `json:"observations,omitempty"`
}

// StorageClient is the minimal interface over storage.Client used by handlers.
type StorageClient interface {
	DownloadFile(ctx context.Context, gcsURI, destPath string) error
	DownloadFileWithGeneration(ctx context.Context, gcsURI string, generation int64, destPath string) error
	UploadFromFile(ctx context.Context, localPath, objectName string) (string, error)
	ListObjects(ctx context.Context, prefix string) ([]string, error)
	ObjectAttrs(ctx context.Context, objectName string) (*gcs.ObjectAttrs, error)
	NewReaderWithGeneration(ctx context.Context, objectName string, gen int64) (io.ReadCloser, error)
	BucketName() string
}

// GeminiClient is the minimal interface over gemini.Client used by handlers.
type GeminiClient interface {
	// File-upload based analysis (used by chunk analysis, legacy path)
	AnalyzeVideo(ctx context.Context, filePath, prompt string) (string, string, *gemini.TokenUsage, error)
	AnalyzeChunkVideo(ctx context.Context, filePath, prompt, model string) (string, string, *gemini.TokenUsage, error)
	AnalyzeChunkVideoWithImages(ctx context.Context, filePath, prompt, model string, images [][]byte) (string, string, *gemini.TokenUsage, error)
	DeleteFile(ctx context.Context, name string) error
	FileExists(ctx context.Context, name string) (bool, error)
	FileVideoDuration(ctx context.Context, name string) (time.Duration, bool, error)
	GenerateWorkoutMusic(ctx context.Context, model, prompt, outputPath string) (*gemini.TokenUsage, error)

	// Two-pass analysis: upload → index (Flash) → per-segment analysis (Pro)
	UploadVideo(ctx context.Context, filePath string) (*gemini.UploadResult, error)
	UploadVideoWithObserver(ctx context.Context, filePath string, onUploaded func(*gemini.UploadResult) error) (*gemini.UploadResult, error)
	IndexVideo(ctx context.Context, fileURI, mimeType, prompt string) (string, *gemini.TokenUsage, error)
	AnalyzeSegment(ctx context.Context, fileURI, mimeType string, start, end time.Duration, prompt string) (string, *gemini.TokenUsage, error)
	AnalyzeSegmentWithModel(ctx context.Context, fileURI, mimeType string, start, end time.Duration, prompt, model string) (string, *gemini.TokenUsage, error)
	AnalyzeSegmentWithModelAndImages(ctx context.Context, fileURI, mimeType string, start, end time.Duration, prompt, model string, images [][]byte) (string, *gemini.TokenUsage, error)
	AnalyzeFrameGridsWithModel(ctx context.Context, images [][]byte, mimeType, prompt, model string) (string, *gemini.TokenUsage, error)

	AnalyzeHighlightAgentic(ctx context.Context, fileURI, mimeType, prompt string) gemini.StreamComparisonResult

	// Lightweight Flash model query (e.g. verification)
	QueryVideoFlash(ctx context.Context, fileURI, mimeType, prompt string) (string, *gemini.TokenUsage, error)

	// Text parsing
	ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error)

	// TTS: generate speech audio from text using gemini-3.1-flash-tts-preview.
	// Writes a WAV file (24kHz, 16-bit mono) to outputPath.
	GenerateSpeech(ctx context.Context, text, voiceName, outputPath string) (*gemini.TokenUsage, error)
}

type segmentBatchGeminiClient interface {
	AnalyzeSegmentsBatch(ctx context.Context, model string, requests []gemini.BatchSegmentRequest) ([]gemini.BatchSegmentResult, error)
}

type frameGridBatchGeminiClient interface {
	AnalyzeFrameGridsBatch(ctx context.Context, model string, requests []gemini.BatchFrameGridRequest) ([]gemini.BatchSegmentResult, error)
}

type frameGridAsyncBatchGeminiClient interface {
	SubmitFrameGridsBatch(ctx context.Context, model string, requests []gemini.BatchFrameGridRequest) (*gemini.BatchJobStatus, error)
	PollBatchJob(ctx context.Context, model, jobName string, expectedCount int) (*gemini.BatchJobStatus, error)
	CancelBatchJob(ctx context.Context, jobName string) error
}

// QueueClient is the minimal interface over asynq.Client used by handlers.
type QueueClient interface {
	Enqueue(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

// OpenAIClient handles synchronous text-only generation for lightweight (Luna)
// and heavy-reasoning (Astra) tasks, preserving token usage accounting.
type OpenAIClient interface {
	ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error)
	ParseTextReasoning(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error)
}

type PipelineMode string

const (
	PipelineModeLegacy    PipelineMode = "legacy"    // 기존 동작 그대로
	PipelineModeOptimized PipelineMode = "optimized" // 개선 경로만
	PipelineModeCompare   PipelineMode = "compare"   // 둘 다 실행, 결과·메트릭 별도 저장
)

// Worker holds all dependencies shared across task handlers.
type Worker struct {
	AgenticHighlightsEnabled  bool
	CaptureFeedbackEnabled    bool
	ContextualCoachingEnabled bool
	ActivityCountingEnabled   bool
	// TrackingContinuityEnabled hands the tracked person (marked reference
	// images, location, activity hint) to the next chunk. Tracking channel only.
	TrackingContinuityEnabled bool
	// Rollback feature switches (nil defaults to true so struct-literal unit tests
	// and NewWorker both enable improved paths unless explicitly set to false).
	ActivityReviewWindowRetryEnabled *bool
	Pass2RestFallbackSplitEnabled    *bool
	MediaCPUSlotsEnabled             *bool

	DB                     *gorm.DB
	StorageClient          StorageClient
	BucketName             string
	GeminiClient           GeminiClient
	OpenAIClient           OpenAIClient
	PreferredClient        string
	QueueClient            QueueClient
	MediaRunner            *media.Runner
	QueueInspector         *asynq.Inspector
	UseCache                    bool            // enable context caching for long video analysis
	PipelineMode                PipelineMode
	WarmupPass2FPS              float64         // FPS used for lightweight WARMUP Pass 2 segments; 0 defaults to 2.0
	ActivityReviewThinkingLevel string          // thinking level for activity:review; empty defaults to "LOW"
	GeminiBatchEnabled          bool            // enable Gemini Batch API (50% discount) for Pass 2 & activity review
	GeminiBatchEnabledTasks map[string]bool // optional per-task allow-list; nil defaults to all eligible tasks when GeminiBatchEnabled is true
	GeminiBatchTimeout      time.Duration   // optional per-batch timeout; 0 defaults to 20 minutes
	logger                     *zap.Logger
	stretchHistoryRevision     *int64
	activityReviewSleep        func(context.Context, time.Duration) error
	activityReviewBatchPollDelay func(pollCount int) time.Duration
}

func BoolPtr(v bool) *bool {
	return &v
}

func (w *Worker) activityReviewWindowRetryEnabled() bool {
	if w == nil || w.ActivityReviewWindowRetryEnabled == nil {
		return true
	}
	return *w.ActivityReviewWindowRetryEnabled
}

func (w *Worker) pass2RestFallbackSplitEnabled() bool {
	if w == nil || w.Pass2RestFallbackSplitEnabled == nil {
		return true
	}
	return *w.Pass2RestFallbackSplitEnabled
}

func (w *Worker) mediaCPUSlotsEnabled() bool {
	if w == nil || w.MediaCPUSlotsEnabled == nil {
		return true
	}
	return *w.MediaCPUSlotsEnabled
}

const (
	defaultGeminiBatchTimeout            = 20 * time.Minute
	defaultActivityReviewThinkingLevel   = "LOW"
	GeminiBatchTaskVideoSegment          = "video:segment"
	GeminiBatchTaskActivityReview        = "activity:review"
)

func (w *Worker) activityReviewThinkingLevel() string {
	if w != nil {
		if level := strings.ToUpper(strings.TrimSpace(w.ActivityReviewThinkingLevel)); level != "" {
			return level
		}
	}
	return defaultActivityReviewThinkingLevel
}

func (w *Worker) geminiBatchTimeout() time.Duration {
	if w == nil || w.GeminiBatchTimeout <= 0 {
		return defaultGeminiBatchTimeout
	}
	return w.GeminiBatchTimeout
}

func (w *Worker) geminiBatchEnabledForTask(task string) bool {
	if w == nil || !w.GeminiBatchEnabled {
		return false
	}
	if w.GeminiBatchEnabledTasks == nil {
		return true
	}
	return w.GeminiBatchEnabledTasks[task]
}

func (w *Worker) segmentBatchClient() (segmentBatchGeminiClient, bool) {
	if !w.geminiBatchEnabledForTask(GeminiBatchTaskVideoSegment) || w.GeminiClient == nil {
		return nil, false
	}
	if sw, ok := w.GeminiClient.(*sessionWorkGemini); ok {
		if _, innerOK := sw.GeminiClient.(segmentBatchGeminiClient); !innerOK {
			return nil, false
		}
		return sw, true
	}
	bc, ok := w.GeminiClient.(segmentBatchGeminiClient)
	return bc, ok
}

func (w *Worker) frameGridBatchClient() (frameGridBatchGeminiClient, bool) {
	if !w.geminiBatchEnabledForTask(GeminiBatchTaskActivityReview) || w.GeminiClient == nil {
		return nil, false
	}
	if sw, ok := w.GeminiClient.(*sessionWorkGemini); ok {
		if _, innerOK := sw.GeminiClient.(frameGridBatchGeminiClient); !innerOK {
			return nil, false
		}
		return sw, true
	}
	bc, ok := w.GeminiClient.(frameGridBatchGeminiClient)
	return bc, ok
}

func (w *Worker) frameGridAsyncBatchClient() (frameGridAsyncBatchGeminiClient, bool) {
	if !w.geminiBatchEnabledForTask(GeminiBatchTaskActivityReview) || w.GeminiClient == nil {
		return nil, false
	}
	if sw, ok := w.GeminiClient.(*sessionWorkGemini); ok {
		if _, innerOK := sw.GeminiClient.(frameGridAsyncBatchGeminiClient); !innerOK {
			return nil, false
		}
		return sw, true
	}
	bc, ok := w.GeminiClient.(frameGridAsyncBatchGeminiClient)
	return bc, ok
}

// activityReviewBatchPoller intentionally ignores GeminiBatchEnabled / GeminiBatchEnabledTasks
// so already-submitted in-flight batch jobs drain cleanly if the flag is disabled mid-flight.
func (w *Worker) activityReviewBatchPoller() (frameGridAsyncBatchGeminiClient, bool) {
	if w == nil || w.GeminiClient == nil {
		return nil, false
	}
	if sw, ok := w.GeminiClient.(*sessionWorkGemini); ok {
		if _, innerOK := sw.GeminiClient.(frameGridAsyncBatchGeminiClient); !innerOK {
			return nil, false
		}
		return sw, true
	}
	bc, ok := w.GeminiClient.(frameGridAsyncBatchGeminiClient)
	return bc, ok
}

func NewWorker(db *gorm.DB, storageClient StorageClient, bucketName string, geminiClient GeminiClient, queueClient QueueClient, log *zap.Logger) *Worker {
	if log == nil {
		log = zap.NewNop()
	}
	return &Worker{
		ActivityReviewWindowRetryEnabled: BoolPtr(true),
		Pass2RestFallbackSplitEnabled:    BoolPtr(true),
		MediaCPUSlotsEnabled:             BoolPtr(true),
		DB:                               db,
		StorageClient:                    storageClient,
		BucketName:                       bucketName,
		GeminiClient:                     geminiClient,
		QueueClient:                      queueClient,
		MediaRunner:                      media.NewRunner(true, log),
		logger:                           log,
	}
}

// saveTokenUsage persists a Gemini API token usage record to the DB.
// Silently logs errors — token tracking should never block the main workflow.
func (w *Worker) saveTokenUsage(sessionID string, profileID uint, taskType string, usage *gemini.TokenUsage) {
	w.saveTokenUsageForRequest(sessionID, profileID, taskType, "", usage)
}

func (w *Worker) saveTokenUsageForRequest(sessionID string, profileID uint, taskType, requestKey string, usage *gemini.TokenUsage) {
	if err := cost.RecordUsage(w.accountingDB(), sessionID, profileID, 0, taskType, requestKey, usage); err != nil {
		w.logger.Error("Failed to save token usage", zap.String("session_id", sessionID), zap.String("task_type", taskType), zap.Error(err))
	}
}

// Validate ensures required worker dependencies are configured before starting task servers.
func (w *Worker) Validate() error {
	if w == nil || w.GeminiClient == nil {
		return errors.New("worker requires a non-nil GeminiClient")
	}
	if w.StorageClient == nil {
		return errors.New("worker requires a non-nil StorageClient")
	}
	return nil
}

func (w *Worker) parseText(ctx context.Context, prompt string, onFallbackUsage ...func(*gemini.TokenUsage)) (string, *gemini.TokenUsage, error) {
	return w.callTextClient(ctx, false, prompt, onFallbackUsage...)
}

func (w *Worker) parseTextReasoning(ctx context.Context, prompt string, onFallbackUsage ...func(*gemini.TokenUsage)) (string, *gemini.TokenUsage, error) {
	return w.callTextClient(ctx, true, prompt, onFallbackUsage...)
}

func (w *Worker) callOpenAIText(ctx context.Context, reasoning bool, prompt string) (string, *gemini.TokenUsage, error) {
	if reasoning {
		return w.OpenAIClient.ParseTextReasoning(ctx, prompt)
	}
	return w.OpenAIClient.ParseText(ctx, prompt)
}

func notifyFallbackUsage(usage *gemini.TokenUsage, observers []func(*gemini.TokenUsage)) {
	if usage == nil || len(observers) == 0 || observers[0] == nil {
		return
	}
	observers[0](usage)
}

func (w *Worker) callTextClient(ctx context.Context, reasoning bool, prompt string, onFallbackUsage ...func(*gemini.TokenUsage)) (string, *gemini.TokenUsage, error) {
	if w == nil {
		return "", nil, errors.New("worker is nil")
	}
	preferOpenAI := strings.EqualFold(strings.TrimSpace(w.PreferredClient), "openai") && w.OpenAIClient != nil
	if preferOpenAI {
		text, usage, err := w.callOpenAIText(ctx, reasoning, prompt)
		if err == nil {
			return text, usage, nil
		}
		if ctx.Err() != nil || errors.Is(err, db.ErrSessionWorkCancelled) {
			return text, usage, err
		}
		notifyFallbackUsage(usage, onFallbackUsage)
		if w.logger != nil {
			w.logger.Warn("OpenAI text parsing failed, falling back to Gemini",
				zap.Bool("reasoning", reasoning),
				zap.Error(err))
		}
		return w.GeminiClient.ParseText(ctx, prompt)
	}

	text, usage, err := w.GeminiClient.ParseText(ctx, prompt)
	if err == nil {
		return text, usage, nil
	}
	if ctx.Err() != nil || errors.Is(err, db.ErrSessionWorkCancelled) || w.OpenAIClient == nil {
		return text, usage, err
	}
	notifyFallbackUsage(usage, onFallbackUsage)
	if w.logger != nil {
		w.logger.Warn("Gemini text parsing failed, falling back to OpenAI",
			zap.Bool("reasoning", reasoning),
			zap.Error(err))
	}
	return w.callOpenAIText(ctx, reasoning, prompt)
}

func NormalizeWorkoutType(wt string) string {
	switch strings.ToLower(strings.TrimSpace(wt)) {
	case WorkoutTypeWarmup:
		return WorkoutTypeWarmup
	case WorkoutTypeAccessory:
		return WorkoutTypeAccessory
	case WorkoutTypeCooldown:
		return WorkoutTypeCooldown
	default:
		return WorkoutTypeWOD
	}
}

// sessionIDWorkoutTypePattern reads the type prefix of current
// ({TYPE}-YYYYMMDD-{ULID}) and legacy (P{id}-{TYPE}-YYYY-MM-DD-HH-MM) session IDs.
var sessionIDWorkoutTypePattern = regexp.MustCompile(`^(?i)(?:P[0-9]+-)?(WOD|WARMUP|ACCESSORY|COOLDOWN)-`)

// workoutTypeFromSessionID returns the workout type encoded in a session ID,
// or "" when the ID carries none.
func workoutTypeFromSessionID(sessionID string) string {
	match := sessionIDWorkoutTypePattern.FindStringSubmatch(strings.TrimSpace(sessionID))
	if match == nil {
		return ""
	}
	return NormalizeWorkoutType(match[1])
}

func IsValidWorkoutType(wt string) bool {
	switch strings.ToLower(strings.TrimSpace(wt)) {
	case WorkoutTypeWOD, WorkoutTypeWarmup, WorkoutTypeAccessory, WorkoutTypeCooldown:
		return true
	default:
		return false
	}
}

func IsRecoveryWorkoutType(wt string) bool {
	norm := NormalizeWorkoutType(wt)
	return norm == WorkoutTypeWarmup || norm == WorkoutTypeCooldown
}

func (w *Worker) resolveSessionWorkoutType(ctx context.Context, sessionID, payloadType string) string {
	if w.DB != nil && strings.TrimSpace(sessionID) != "" {
		var s db.Session
		if err := w.DB.WithContext(ctx).Select("workout_type").Where("session_id = ?", sessionID).First(&s).Error; err == nil && s.WorkoutType != "" {
			return NormalizeWorkoutType(s.WorkoutType)
		}
	}
	return NormalizeWorkoutType(payloadType)
}

// resolveSessionWODDescription falls back to the stored description of the
// same profile's session; legacy IDs without a profile prefix can repeat
// across profiles.
func (w *Worker) resolveSessionWODDescription(ctx context.Context, sessionID string, profileID uint, payloadWOD string) string {
	if trimmed := strings.TrimSpace(payloadWOD); trimmed != "" {
		return trimmed
	}
	if w.DB != nil && strings.TrimSpace(sessionID) != "" {
		var s db.Session
		if err := w.DB.WithContext(ctx).Select("wod_description").Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&s).Error; err == nil {
			if trimmed := strings.TrimSpace(s.WODDescription); trimmed != "" {
				return trimmed
			}
		}
		var ar db.AnalysisResult
		if err := w.DB.WithContext(ctx).Select("wod_description").Where("session_id = ? AND profile_id = ?", sessionID, profileID).Order("created_at DESC, id DESC").First(&ar).Error; err == nil {
			if trimmed := strings.TrimSpace(ar.WODDescription); trimmed != "" {
				return trimmed
			}
		}
	}
	return strings.TrimSpace(payloadWOD)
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

// createTempDir creates a temporary directory with a kernel-generated random name
// in os.TempDir(). The prefix is used for human readability in debug logs.
// The caller is responsible for removing the directory when done.
func createTempDir(prefix string) (string, error) {
	dir, err := os.MkdirTemp("", prefix+"-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp dir: %w", err)
	}
	return dir, nil
}

// lookupProfileString returns a human-readable profile string for the given profile ID.
func (w *Worker) lookupProfileString(profileID uint) string {
	personalProfile := "생년월일: 1984년 10월 17일, 성별: 남, 키: 164cm, 몸무게: 72kg, 피트니스 레벨: 중급"
	if profileID > 0 && w.DB != nil {
		var profile db.Profile
		if err := w.DB.First(&profile, profileID).Error; err == nil {
			personalProfile = w.getDetailFromProfile(&profile)
		} else {
			w.logger.Warn("Profile not found, using default", zap.Uint("profile_id", profileID), zap.Error(err))
		}
	}
	return personalProfile
}

func (w *Worker) getDetailFromProfile(profile *db.Profile) string {
	if profile == nil {
		return ""
	}
	return promptpkg.FormatProfileSummary(promptpkg.ProfileSummary{
		Gender:       profile.Gender,
		FitnessLevel: profile.FitnessLevel,
		BirthYear:    profile.BirthYear,
		BirthMonth:   profile.BirthMonth,
		BirthDay:     profile.BirthDay,
		HeightCm:     profile.HeightCm,
		WeightKg:     profile.WeightKg,
	})
}

// lookupFitnessLevel returns the fitness level for the given profile ID.
// Defaults to "intermediate" if profile is not found or DB is unavailable.
func (w *Worker) lookupFitnessLevel(profileID uint) string {
	if profileID > 0 && w.DB != nil {
		var profile db.Profile
		if err := w.DB.First(&profile, profileID).Error; err == nil && profile.FitnessLevel != "" {
			return profile.FitnessLevel
		}
	}
	return "intermediate"
}

// parseTimestampToSeconds accepts the media-timeline formats used by analysis
// output: H:MM:SS, M:SS, and plain seconds, with optional fractions.
func parseTimestampToSeconds(ts string) (float64, error) {
	duration, ok := parseSegmentTimestamp(ts)
	if !ok {
		return 0, fmt.Errorf("invalid timestamp format: %s", ts)
	}
	return duration.Seconds(), nil
}

// randomHex returns a cryptographically random hex string of n bytes (2n hex chars).
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// maxAnalysisVideoSizeBytes is the threshold above which the merge worker
// creates an analysis-grade re-encode before sending to Gemini.
// Set lower than maxAnalysisFileSizeBytes to give the re-encode room to shrink.
const maxAnalysisVideoSizeBytes = 1000 << 20 // 1000 MiB

// formatFileSizeWorker returns a human-readable file size string.
func formatFileSizeWorker(bytes int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
	)
	switch {
	case bytes >= GB:
		return fmt.Sprintf("%.2f GB", float64(bytes)/float64(GB))
	case bytes >= MB:
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// runFFmpegAnalysisEncode creates a smaller analysis-grade video from the input.
// Uses CRF 28 (vs 23 for user-facing) and scales to 720p to reduce file size
// while preserving enough visual quality for Gemini pose analysis.
func runFFmpegAnalysisEncode(ctx context.Context, log *zap.Logger, inputPath, outputPath string) error {
	_, err := runMediaExec(ctx, "analysis_encode", func(execCtx context.Context) error {
		args := []string{
			"-i", inputPath,
			"-vf", "scale=720:-2,fps=30",
			"-c:v", "libx264", "-preset", "ultrafast", "-crf", "28",
			"-c:a", "aac", "-b:a", "64k",
			"-movflags", "+faststart",
			"-y",
			outputPath,
		}

		if mediaThreadsLimited(execCtx) {
			args = append(args[:len(args)-1], "-threads", "1", outputPath)
			args = append([]string{"-v", "error", "-nostdin", "-xerror"}, limitMediaCommandThreads(execCtx, args)...)
			return consumeMediaOutput(exec.CommandContext(execCtx, "ffmpeg", args...), func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
		}
		log.Info("Running FFmpeg analysis re-encode", zap.Strings("args", args))

		cmd := exec.CommandContext(execCtx, "ffmpeg", args...)
		output, runErr := cmd.CombinedOutput()
		if runErr != nil {
			log.Error("FFmpeg analysis re-encode failed", zap.Error(runErr), zap.String("output", string(output)))
			return fmt.Errorf("ffmpeg analysis encode: %s: %w", string(output), runErr)
		}
		log.Info("FFmpeg analysis re-encode completed", zap.String("output_path", outputPath))
		return nil
	})
	return err
}

// recordStageMetrics persists per-stage pipeline metrics for variant comparison.
// Never blocks the main workflow (saveTokenUsage와 동일 정책).
func (w *Worker) recordStageMetrics(sessionID string, profileID uint,
	stage, variant string, apiCalls, skippedCalls int, uploadBytes int64, elapsed time.Duration) {
	if w.DB == nil {
		return
	}
	rec := &db.PipelineStageMetric{
		SessionID:    sessionID,
		ProfileID:    profileID,
		Stage:        stage,
		Variant:      variant,
		APICalls:     apiCalls,
		SkippedCalls: skippedCalls,
		UploadBytes:  uploadBytes,
		DurationMs:   elapsed.Milliseconds(),
	}
	if err := w.accountingDB().Create(rec).Error; err != nil {
		w.logger.Error("Failed to save stage metrics", zap.Error(err))
	}
}

func (w *Worker) accountingDB() *gorm.DB {
	if w.DB == nil {
		return nil
	}
	ctx := w.DB.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return w.DB.WithContext(context.WithoutCancel(ctx))
}
