package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/openai"
)

const (
	defaultPort              = "8080"
	defaultWorkerConcurrency = 5

	PreferredClientGemini = "gemini"
	PreferredClientOpenAI = "openai"

	DefaultGeminiBatchTimeout              = 20 * time.Minute
	maxGeminiBatchTimeout                  = 24 * time.Hour
	GeminiBatchTaskVideoSegment            = "video:segment"
	GeminiBatchTaskActivityReview          = "activity:review"
	OpenAIFrameGridTaskActivityReview      = "activity:review"
	OpenAIFrameGridTaskReanalysis          = "reanalysis"
	OpenAIFrameGridTaskChunkAnalysisWarmup = "chunk:analysis:warmup"
	OpenAIFrameGridTaskChunkAnalysis       = "chunk:analysis"

	WorkerModeAsynq                  = "asynq"
	WorkerModeHTTP                   = "http"
	WorkerModeMergeJob               = "merge_job"
	WorkerModePrepareAnalysisJob     = "prepare_analysis_job"
	CloudTasksTaskActivityReview     = "activity:review"
	CloudTasksTaskSensorTelemetry    = "sensor:telemetry"
	CloudTasksTaskAnalysisSummary    = "analysis:summary"
	CloudTasksTaskAnalysisEnrichment = "analysis:enrichment"
	CloudTasksTaskGenerateHardSub    = "hardsub:generate"
	CloudTasksTaskInjuryAnalysis     = "injury:analysis"
	CloudTasksTaskPrepareChunk       = "media:prepare_chunk"
	CloudTasksTaskPrepareAnalysis    = "media:prepare_analysis"
	CloudTasksTaskPass2Poll          = "video:pass2_poll"
	CloudTasksTaskPass2Segment       = "video:pass2_segment"
	CloudTasksTaskFinalize           = "video:finalize"
	CloudTasksTaskVideoAnalysis      = "video:analysis"
	CloudTasksTaskChunkAnalysis      = "chunk:analysis-with-session"
	CloudTasksTaskCoordinate         = "media:coordinate"
)

var defaultDevAllowedOrigins = []string{
	"http://localhost:3000",
	"http://127.0.0.1:3000",
}

type Common struct {
	AgenticHighlightsEnabled bool
	GeminiIncludeThoughts    bool   // GEMINI_INCLUDE_THOUGHTS — optional; stores Gemini thought summaries in gemini_thought_logs
	OpenAIAPIKey             string // OPENAI_API_KEY — optional; enables OpenAI text & image parsing
	OpenAIDefaultModel       string // OPENAI_DEFAULT_MODEL — default "gpt-6-luna"
	OpenAIReasoningModel     string // OPENAI_REASONING_MODEL — default "gpt-6.3-astra"
	OpenAIReasoningEffort    string // OPENAI_REASONING_EFFORT — default "medium" (low, medium, high, xhigh, max)
	PreferredClient          string // PREFERRED_CLIENT — "openai" or "gemini" (defaults to "openai" if OPENAI_API_KEY is set, else "gemini")
	DatabaseURL              string
	DBMaxOpenConns           int // DB_MAX_OPEN_CONNS — optional positive integer; defaults to 6 (server) / 6 (worker) within 18 budget (2*server + worker)
	DBMaxIdleConns           int // DB_MAX_IDLE_CONNS — optional positive integer; defaults to 2
	RedisURL                 string
	GCSBucketName            string
	AppEnv                   string

	CloudTasksEnabledTypes             []string // CLOUD_TASKS_ENABLED_TYPES — comma-separated task types routed to Cloud Tasks (e.g. "activity:review")
	CloudTasksQueuePath                string   // CLOUD_TASKS_QUEUE_PATH — projects/<project>/locations/<location>/queues/<queue>
	CloudTasksSensorQueuePath          string   // CLOUD_TASKS_SENSOR_QUEUE_PATH — dedicated sensor:telemetry queue
	CloudTasksSummaryQueuePath         string   // CLOUD_TASKS_SUMMARY_QUEUE_PATH — dedicated analysis:summary queue
	CloudTasksEnrichmentQueuePath      string   // CLOUD_TASKS_ENRICHMENT_QUEUE_PATH — dedicated analysis:enrichment queue
	CloudTasksHardSubQueuePath         string   // CLOUD_TASKS_HARDSUB_QUEUE_PATH — dedicated hardsub:generate queue
	CloudTasksInjuryAnalysisQueuePath  string   // CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH — dedicated injury:analysis queue
	CloudTasksPrepareChunkQueuePath    string   // CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH — dedicated media:prepare_chunk queue
	CloudTasksPrepareAnalysisQueuePath string   // CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH — dedicated media:prepare_analysis queue
	CloudTasksPass2PollQueuePath       string   // CLOUD_TASKS_PASS2_POLL_QUEUE_PATH — dedicated video:pass2_poll queue
	CloudTasksPass2SegmentQueuePath    string   // CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH — dedicated video:pass2_segment queue
	CloudTasksFinalizeQueuePath        string   // CLOUD_TASKS_FINALIZE_QUEUE_PATH — dedicated video:finalize queue
	CloudTasksVideoAnalysisQueuePath   string   // CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH — recording v1 analysis and batch submission
	CloudTasksChunkAnalysisQueuePath   string   // CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH — recording v1 live chunk analysis
	CloudTasksCoordinateQueuePath      string   // CLOUD_TASKS_COORDINATE_QUEUE_PATH — recording v1 coordination
	CloudTasksTargetURL                string   // CLOUD_TASKS_TARGET_URL — HTTP endpoint receiving Cloud Tasks dispatches
	CloudTasksServiceAccount           string   // CLOUD_TASKS_SERVICE_ACCOUNT — service account email for Cloud Tasks OIDC token
}

type Server struct {
	Common
	JWTSigningSecret         string
	GeminiAPIKey             string // GEMINI_API_KEY — optional; enables /parse-workout-image endpoint
	GeminiModel              string // GEMINI_MODEL — model snapshotted by manual recognition diagnoses
	Port                     string
	DevAllowedOrigins        []string
	WebOrigin                string // WEB_ORIGIN — production web app origin (e.g. https://app.wod-strategist.com)
	CookieDomain             string // COOKIE_DOMAIN — domain for auth cookie (e.g. .wod-strategist.com); empty = origin-only
	CookieSecure             bool   // COOKIE_SECURE — set Secure flag on cookie; default true in prod, false for local dev
	ChunkReanalysisEnabled   bool   // ENABLE_CHUNK_REANALYSIS — owner-only web debugging; default false
	SessionReanalysisEnabled bool   // ENABLE_SESSION_REANALYSIS — owner-only whole-workout debugging; default false
	// SESSION_REANALYSIS_DAILY_QUOTA — optional positive integer runs per profile per rolling 24h; 0 (unset) uses the controller default
	SessionReanalysisDailyQuota int64
}

type Worker struct {
	Common
	Concurrency                    int // WORKER_CONCURRENCY — max concurrent video tasks; defaults to 5
	GeminiAPIKey                   string
	GeminiModel                    string        // GEMINI_MODEL — default "gemini-4-carbon" (deep video analysis)
	GeminiThinkingLevel            string        // GEMINI_THINKING_LEVEL — default "HIGH"
	GeminiThinkingChunk            string        // GEMINI_THINKING_CHUNK — default "LOW"
	GeminiThinkingActivityReview   string        // GEMINI_THINKING_ACTIVITY_REVIEW — default "LOW"
	GeminiChunkFPS                 float64       // GEMINI_CHUNK_FPS — default 2.0; 0 omits explicit FPS metadata; otherwise [1, 24]
	GeminiWarmupPass2FPS           float64       // GEMINI_WARMUP_PASS2_FPS — default 2.0; valid range [1, 24]
	GeminiBatchEnabled             bool          // GEMINI_BATCH_ENABLED — enable Gemini Batch API (50% discount) for Pass 2 & activity review; default false
	GeminiBatchEnabledTasks        []string      // GEMINI_BATCH_ENABLED_TASKS — comma-separated subset of video:segment, activity:review, or "none"; unset/empty enables both
	GeminiBatchTimeout             time.Duration // GEMINI_BATCH_TIMEOUT — per-batch timeout as Go duration; default 20m
	OpenAIFrameGridTasks           []string      // OPENAI_FRAME_GRID_TASKS — comma-separated subset of activity:review, reanalysis, chunk:analysis:warmup, chunk:analysis, or "none"; default disabled
	OpenAIFrameGridModel           string        // OPENAI_FRAME_GRID_MODEL — default "gpt-6.2-sol"
	OpenAIFrameGridReasoningEffort string        // OPENAI_FRAME_GRID_REASONING_EFFORT — default "low" (low, medium, high, xhigh, max)

	WorkerMode                     string // WORKER_MODE — asynq (default), http, merge_job or prepare_analysis_job
	Port                           string // PORT — HTTP listen port in WORKER_MODE=http; defaults to "8080"
	MergeJobName                   string // MERGE_JOB_NAME — retain the full Job path while draining existing runs
	MergeJobEnabled                bool   // MERGE_JOB_ENABLED — route new merges to Cloud Run Jobs
	MergeRunID                     uint   // MERGE_RUN_ID — recording_media_runs.id
	MergeDispatchVersion           int64  // MERGE_DISPATCH_VERSION — reserved dispatch version
	PrepareAnalysisJobName         string // PREPARE_ANALYSIS_JOB_NAME — retain the full Job path while draining existing runs
	PrepareAnalysisJobEnabled      bool   // PREPARE_ANALYSIS_JOB_ENABLED — route oversized analysis encodings to Cloud Run Jobs
	PrepareAnalysisRunID           uint   // PREPARE_ANALYSIS_RUN_ID — recording_media_runs.id
	PrepareAnalysisPrepID          uint   // PREPARE_ANALYSIS_PREP_ID — analysis_video_preparations.id
	PrepareAnalysisDispatchVersion int64  // PREPARE_ANALYSIS_DISPATCH_VERSION — reserved dispatch version (starts at 0)
}

var loadEnvOnce sync.Once
var mergeJobPath = regexp.MustCompile(`^projects/[a-z0-9][a-z0-9.:-]*/locations/[a-z0-9-]+/jobs/[a-z][a-z0-9-]*$`)

func InitServer() (Server, error) {
	loadEnvFile()

	appEnv := strings.TrimSpace(os.Getenv("APP_ENV"))
	if appEnv == "" {
		appEnv = "production"
	}
	openAIKey, openAIDefaultModel, openAIReasoningModel, openAIEffort, preferredClient := loadOpenAIConfig()

	cfg := Server{
		Common: Common{
			AgenticHighlightsEnabled: strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_AGENTIC_HIGHLIGHTS")), "true"),
			GeminiIncludeThoughts:    strings.EqualFold(strings.TrimSpace(os.Getenv("GEMINI_INCLUDE_THOUGHTS")), "true"),
			OpenAIAPIKey:             openAIKey,
			OpenAIDefaultModel:       openAIDefaultModel,
			OpenAIReasoningModel:     openAIReasoningModel,
			OpenAIReasoningEffort:    openAIEffort,
			PreferredClient:          preferredClient,
			DatabaseURL:              strings.TrimSpace(os.Getenv("DATABASE_URL")),
			RedisURL:                 strings.TrimSpace(os.Getenv("REDIS_URL")),
			GCSBucketName:            strings.TrimSpace(os.Getenv("GCS_BUCKET_NAME")),
			AppEnv:                   appEnv,
		},
		JWTSigningSecret:         strings.TrimSpace(os.Getenv("JWT_SIGNING_SECRET")),
		GeminiAPIKey:             strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		GeminiModel:              strings.TrimSpace(os.Getenv("GEMINI_MODEL")),
		Port:                     strings.TrimSpace(os.Getenv("PORT")),
		DevAllowedOrigins:        parseListEnv("DEV_ALLOWED_ORIGINS", defaultDevAllowedOrigins),
		WebOrigin:                strings.TrimSpace(os.Getenv("WEB_ORIGIN")),
		CookieDomain:             strings.TrimSpace(os.Getenv("COOKIE_DOMAIN")),
		CookieSecure:             !strings.EqualFold(strings.TrimSpace(os.Getenv("COOKIE_SECURE")), "false"),
		ChunkReanalysisEnabled:   strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_CHUNK_REANALYSIS")), "true"),
		SessionReanalysisEnabled: strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_SESSION_REANALYSIS")), "true"),
	}
	// Merge web origin into the CORS allowlist so the web SPA is always permitted.
	if cfg.WebOrigin != "" {
		cfg.DevAllowedOrigins = append(cfg.DevAllowedOrigins, cfg.WebOrigin)
	}
	if cfg.Port == "" {
		cfg.Port = defaultPort
	}
	if cfg.GeminiModel == "" {
		cfg.GeminiModel = gemini.ModelCarbon4
	}

	if err := validateRequired(
		requiredEnv("DATABASE_URL", cfg.DatabaseURL),
		requiredEnv("GCS_BUCKET_NAME", cfg.GCSBucketName),
		requiredEnv("JWT_SIGNING_SECRET", cfg.JWTSigningSecret),
	); err != nil {
		return Server{}, err
	}

	quota, quotaErr := parseOptionalPositiveInt("SESSION_REANALYSIS_DAILY_QUOTA")
	cfg.SessionReanalysisDailyQuota = quota
	dbMaxOpenConns, dbMaxOpenConnsErr := parsePositiveIntWithDefault("DB_MAX_OPEN_CONNS", db.DefaultServerMaxOpenConns)
	cfg.DBMaxOpenConns = dbMaxOpenConns
	dbMaxIdleConns, dbMaxIdleConnsErr := parsePositiveIntWithDefault("DB_MAX_IDLE_CONNS", db.DefaultMaxIdleConns)
	cfg.DBMaxIdleConns = dbMaxIdleConns

	cloudTasksErr := loadCloudTasksConfig(&cfg.Common)
	if err := validateValues(
		validatePort(cfg.Port),
		validateDatabaseURL(cfg.DatabaseURL),
		validateRedisURL(cfg.RedisURL),
		openai.ValidateReasoningEffort(cfg.OpenAIReasoningEffort),
		validatePreferredClient(cfg.PreferredClient),
		quotaErr,
		dbMaxOpenConnsErr,
		dbMaxIdleConnsErr,
		cloudTasksErr,
		validateZeroRedisCloudTasks(cfg.Common),
		validateCloudTasksConfig(cfg.Common, false),
	); err != nil {
		return Server{}, err
	}

	return cfg, nil
}

func InitWorker() (Worker, error) {
	loadEnvFile()

	appEnv := strings.TrimSpace(os.Getenv("APP_ENV"))
	if appEnv == "" {
		appEnv = "production"
	}

	workerMode, workerModeErr := parseWorkerMode(os.Getenv("WORKER_MODE"))
	if workerMode == WorkerModeMergeJob {
		return initMergeJob(appEnv)
	}
	if workerMode == WorkerModePrepareAnalysisJob {
		return initPrepareAnalysisJob(appEnv)
	}

	model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	if model == "" {
		model = gemini.ModelCarbon4
	}

	thinkingLevel := strings.ToUpper(strings.TrimSpace(os.Getenv("GEMINI_THINKING_LEVEL")))
	if thinkingLevel == "" {
		thinkingLevel = "HIGH"
	}

	thinkingChunk := strings.ToUpper(strings.TrimSpace(os.Getenv("GEMINI_THINKING_CHUNK")))
	if thinkingChunk == "" {
		thinkingChunk = "LOW"
	}

	thinkingActivityReview := strings.ToUpper(strings.TrimSpace(os.Getenv("GEMINI_THINKING_ACTIVITY_REVIEW")))
	if thinkingActivityReview == "" {
		thinkingActivityReview = "LOW"
	}

	chunkFPS, chunkFPSErr := parseFPS("GEMINI_CHUNK_FPS", true)
	warmupPass2FPS, warmupPass2FPSErr := parseFPS("GEMINI_WARMUP_PASS2_FPS", false)
	batchTasks, batchTasksErr := parseGeminiBatchEnabledTasks(os.Getenv("GEMINI_BATCH_ENABLED_TASKS"))
	batchTimeout, batchTimeoutErr := parseGeminiBatchTimeout(os.Getenv("GEMINI_BATCH_TIMEOUT"))
	concurrency, concurrencyErr := parsePositiveIntWithDefault("WORKER_CONCURRENCY", defaultWorkerConcurrency)
	dbMaxOpenConns, dbMaxOpenConnsErr := parsePositiveIntWithDefault("DB_MAX_OPEN_CONNS", db.DefaultWorkerMaxOpenConns)
	dbMaxIdleConns, dbMaxIdleConnsErr := parsePositiveIntWithDefault("DB_MAX_IDLE_CONNS", db.DefaultMaxIdleConns)
	openAIKey, openAIDefaultModel, openAIReasoningModel, openAIEffort, preferredClient := loadOpenAIConfig()
	openAIFrameGridTasks, openAIFrameGridTasksErr := parseOpenAIFrameGridTasks(os.Getenv("OPENAI_FRAME_GRID_TASKS"))
	openAIFrameGridModel := strings.TrimSpace(os.Getenv("OPENAI_FRAME_GRID_MODEL"))
	if openAIFrameGridModel == "" {
		openAIFrameGridModel = openai.ModelGPT62Sol
	}
	openAIFrameGridEffort := strings.ToLower(strings.TrimSpace(os.Getenv("OPENAI_FRAME_GRID_REASONING_EFFORT")))
	if openAIFrameGridEffort == "" {
		openAIFrameGridEffort = openai.DefaultFrameGridReasoningEffort
	}
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = defaultPort
	}

	cfg := Worker{
		Common: Common{
			AgenticHighlightsEnabled: strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_AGENTIC_HIGHLIGHTS")), "true"),
			GeminiIncludeThoughts:    strings.EqualFold(strings.TrimSpace(os.Getenv("GEMINI_INCLUDE_THOUGHTS")), "true"),
			OpenAIAPIKey:             openAIKey,
			OpenAIDefaultModel:       openAIDefaultModel,
			OpenAIReasoningModel:     openAIReasoningModel,
			OpenAIReasoningEffort:    openAIEffort,
			PreferredClient:          preferredClient,
			DatabaseURL:              strings.TrimSpace(os.Getenv("DATABASE_URL")),
			DBMaxOpenConns:           dbMaxOpenConns,
			DBMaxIdleConns:           dbMaxIdleConns,
			RedisURL:                 strings.TrimSpace(os.Getenv("REDIS_URL")),
			GCSBucketName:            strings.TrimSpace(os.Getenv("GCS_BUCKET_NAME")),
			AppEnv:                   appEnv,
		},
		Concurrency:                    concurrency,
		GeminiAPIKey:                   strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		GeminiModel:                    model,
		GeminiThinkingLevel:            thinkingLevel,
		GeminiThinkingChunk:            thinkingChunk,
		GeminiThinkingActivityReview:   thinkingActivityReview,
		GeminiChunkFPS:                 chunkFPS,
		GeminiWarmupPass2FPS:           warmupPass2FPS,
		GeminiBatchEnabled:             strings.EqualFold(strings.TrimSpace(os.Getenv("GEMINI_BATCH_ENABLED")), "true"),
		GeminiBatchEnabledTasks:        batchTasks,
		GeminiBatchTimeout:             batchTimeout,
		OpenAIFrameGridTasks:           openAIFrameGridTasks,
		OpenAIFrameGridModel:           openAIFrameGridModel,
		OpenAIFrameGridReasoningEffort: openAIFrameGridEffort,
		WorkerMode:                     workerMode,
		Port:                           port,
	}

	if workerMode == WorkerModeAsynq || workerMode == WorkerModeHTTP {
		cfg.MergeJobName = strings.TrimSpace(os.Getenv("MERGE_JOB_NAME"))
		switch strings.ToLower(strings.TrimSpace(os.Getenv("MERGE_JOB_ENABLED"))) {
		case "true":
			cfg.MergeJobEnabled = true
		case "", "false":
		default:
			return Worker{}, fmt.Errorf("MERGE_JOB_ENABLED must be true or false")
		}
		if (cfg.MergeJobEnabled || cfg.MergeJobName != "") && !mergeJobPath.MatchString(cfg.MergeJobName) {
			return Worker{}, fmt.Errorf("MERGE_JOB_NAME must match projects/<project>/locations/<location>/jobs/<job>")
		}
		cfg.PrepareAnalysisJobName = strings.TrimSpace(os.Getenv("PREPARE_ANALYSIS_JOB_NAME"))
		switch strings.ToLower(strings.TrimSpace(os.Getenv("PREPARE_ANALYSIS_JOB_ENABLED"))) {
		case "true":
			cfg.PrepareAnalysisJobEnabled = true
		case "", "false":
		default:
			return Worker{}, fmt.Errorf("PREPARE_ANALYSIS_JOB_ENABLED must be true or false")
		}
		if (cfg.PrepareAnalysisJobEnabled || cfg.PrepareAnalysisJobName != "") && !mergeJobPath.MatchString(cfg.PrepareAnalysisJobName) {
			return Worker{}, fmt.Errorf("PREPARE_ANALYSIS_JOB_NAME must match projects/<project>/locations/<location>/jobs/<job>")
		}
	}

	requiredEnvs := []required{
		requiredEnv("DATABASE_URL", cfg.DatabaseURL),
		requiredEnv("GCS_BUCKET_NAME", cfg.GCSBucketName),
		requiredEnv("GEMINI_API_KEY", cfg.GeminiAPIKey),
	}
	if workerMode == WorkerModeAsynq {
		requiredEnvs = append(requiredEnvs, requiredEnv("REDIS_URL", cfg.RedisURL))
	}
	if err := validateRequired(requiredEnvs...); err != nil {
		return Worker{}, err
	}

	cloudTasksErr := loadCloudTasksConfig(&cfg.Common)
	if err := validateValues(
		validateDatabaseURL(cfg.DatabaseURL),
		validateRedisURL(cfg.RedisURL),
		validateThinkingLevel("GEMINI_THINKING_LEVEL", cfg.GeminiThinkingLevel),
		validateThinkingLevel("GEMINI_THINKING_CHUNK", cfg.GeminiThinkingChunk),
		validateThinkingLevel("GEMINI_THINKING_ACTIVITY_REVIEW", cfg.GeminiThinkingActivityReview),
		openai.ValidateReasoningEffort(cfg.OpenAIReasoningEffort),
		validateOpenAIFrameGridReasoningEffort(cfg.OpenAIFrameGridReasoningEffort),
		validatePreferredClient(cfg.PreferredClient),
		chunkFPSErr,
		concurrencyErr,
		dbMaxOpenConnsErr,
		dbMaxIdleConnsErr,
		warmupPass2FPSErr,
		batchTasksErr,
		batchTimeoutErr,
		openAIFrameGridTasksErr,
		workerModeErr,
		validatePort(cfg.Port),
		cloudTasksErr,
		validateZeroRedisWorker(cfg),
		validateCloudTasksConfig(cfg.Common, cfg.WorkerMode == WorkerModeHTTP),
	); err != nil {
		return Worker{}, err
	}

	return cfg, nil
}

// A merge Job runs a single reserved dispatch using only the DB and storage.
func initMergeJob(appEnv string) (Worker, error) {
	cfg := Worker{
		WorkerMode: WorkerModeMergeJob,
		Common: Common{
			AppEnv:        appEnv,
			DatabaseURL:   strings.TrimSpace(os.Getenv("DATABASE_URL")),
			GCSBucketName: strings.TrimSpace(os.Getenv("GCS_BUCKET_NAME")),
		},
	}
	if err := validateRequired(
		requiredEnv("DATABASE_URL", cfg.DatabaseURL),
		requiredEnv("GCS_BUCKET_NAME", cfg.GCSBucketName),
		requiredEnv("MERGE_RUN_ID", os.Getenv("MERGE_RUN_ID")),
		requiredEnv("MERGE_DISPATCH_VERSION", os.Getenv("MERGE_DISPATCH_VERSION")),
	); err != nil {
		return Worker{}, err
	}
	runID, runIDErr := parsePositiveIntWithDefault("MERGE_RUN_ID", 0)
	version, versionErr := parseOptionalPositiveInt("MERGE_DISPATCH_VERSION")
	maxOpen, openErr := parsePositiveIntWithDefault("DB_MAX_OPEN_CONNS", 1)
	maxIdle, idleErr := parsePositiveIntWithDefault("DB_MAX_IDLE_CONNS", 1)
	if err := validateValues(validateDatabaseURL(cfg.DatabaseURL), runIDErr, versionErr, openErr, idleErr); err != nil {
		return Worker{}, err
	}
	if maxOpen != 1 || maxIdle != 1 {
		return Worker{}, fmt.Errorf("merge_job requires DB_MAX_OPEN_CONNS and DB_MAX_IDLE_CONNS to be 1")
	}
	cfg.DBMaxOpenConns, cfg.DBMaxIdleConns = maxOpen, maxIdle
	cfg.MergeRunID = uint(runID)
	cfg.MergeDispatchVersion = version
	return cfg, nil
}

// A prepare_analysis Job runs a single reserved dispatch using only the DB and storage.
// Unlike merges, analysis_video_preparations.dispatch_version starts at 0.
func initPrepareAnalysisJob(appEnv string) (Worker, error) {
	cfg := Worker{
		WorkerMode: WorkerModePrepareAnalysisJob,
		Common: Common{
			AppEnv:        appEnv,
			DatabaseURL:   strings.TrimSpace(os.Getenv("DATABASE_URL")),
			GCSBucketName: strings.TrimSpace(os.Getenv("GCS_BUCKET_NAME")),
		},
	}
	if err := validateRequired(
		requiredEnv("DATABASE_URL", cfg.DatabaseURL),
		requiredEnv("GCS_BUCKET_NAME", cfg.GCSBucketName),
		requiredEnv("PREPARE_ANALYSIS_RUN_ID", os.Getenv("PREPARE_ANALYSIS_RUN_ID")),
		requiredEnv("PREPARE_ANALYSIS_PREP_ID", os.Getenv("PREPARE_ANALYSIS_PREP_ID")),
		requiredEnv("PREPARE_ANALYSIS_DISPATCH_VERSION", os.Getenv("PREPARE_ANALYSIS_DISPATCH_VERSION")),
	); err != nil {
		return Worker{}, err
	}
	runID, runIDErr := parsePositiveIntWithDefault("PREPARE_ANALYSIS_RUN_ID", 0)
	prepID, prepIDErr := parsePositiveIntWithDefault("PREPARE_ANALYSIS_PREP_ID", 0)
	version, versionErr := parseNonNegativeInt("PREPARE_ANALYSIS_DISPATCH_VERSION")
	maxOpen, openErr := parsePositiveIntWithDefault("DB_MAX_OPEN_CONNS", 1)
	maxIdle, idleErr := parsePositiveIntWithDefault("DB_MAX_IDLE_CONNS", 1)
	if err := validateValues(validateDatabaseURL(cfg.DatabaseURL), runIDErr, prepIDErr, versionErr, openErr, idleErr); err != nil {
		return Worker{}, err
	}
	if maxOpen != 1 || maxIdle != 1 {
		return Worker{}, fmt.Errorf("prepare_analysis_job requires DB_MAX_OPEN_CONNS and DB_MAX_IDLE_CONNS to be 1")
	}
	cfg.DBMaxOpenConns, cfg.DBMaxIdleConns = maxOpen, maxIdle
	cfg.PrepareAnalysisRunID = uint(runID)
	cfg.PrepareAnalysisPrepID = uint(prepID)
	cfg.PrepareAnalysisDispatchVersion = version
	return cfg, nil
}

func parseNonNegativeInt(name string) (int64, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer, got %q", name, raw)
	}
	return value, nil
}

// --- presence validation ---

type required struct {
	name  string
	value string
}

func requiredEnv(name, value string) required {
	return required{name: name, value: value}
}

func validateRequired(requiredEnvs ...required) error {
	missing := make([]string, 0, len(requiredEnvs))
	for _, env := range requiredEnvs {
		if strings.TrimSpace(env.value) == "" {
			missing = append(missing, env.name)
		}
	}

	if len(missing) == 0 {
		return nil
	}

	return fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
}

// --- value validation ---

func validateValues(errs ...error) error {
	var problems []string
	for _, err := range errs {
		if err != nil {
			problems = append(problems, err.Error())
		}
	}

	if len(problems) == 0 {
		return nil
	}

	return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
}

func validatePort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("PORT must be a number, got %q", port)
	}
	if n < 1 || n > 65535 {
		return fmt.Errorf("PORT must be between 1 and 65535, got %d", n)
	}
	return nil
}

func validateDatabaseURL(url string) error {
	if !strings.HasPrefix(url, "postgres://") && !strings.HasPrefix(url, "postgresql://") {
		return fmt.Errorf("DATABASE_URL must start with postgres:// or postgresql://, got %q", url)
	}
	return nil
}

func validateRedisURL(url string) error {
	if url == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(url)
	if err != nil {
		return fmt.Errorf("REDIS_URL must be in host:port format, got %q", url)
	}
	if host == "" {
		return fmt.Errorf("REDIS_URL host must not be empty")
	}
	if port == "" {
		return fmt.Errorf("REDIS_URL port must not be empty")
	}
	return nil
}

// parseOptionalPositiveInt returns 0 when name is unset.
func parseOptionalPositiveInt(name string) (int64, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", name, raw)
	}
	return value, nil
}

func parsePositiveIntWithDefault(name string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", name, raw)
	}
	return value, nil
}

// parseFPS defaults to 2.0 FPS when unset.
// When allowZero is true, 0 is valid and means omit explicit FPS metadata.
// Every other value must be in [1, 24].
func parseFPS(name string, allowZero bool) (float64, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 2.0, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	outOfRange := value < 1 || value > 24
	if allowZero && value == 0 && !math.Signbit(value) {
		outOfRange = false
	}
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || outOfRange {
		if allowZero {
			return 0, fmt.Errorf("%s must be 0 or between 1 and 24, got %q", name, raw)
		}
		return 0, fmt.Errorf("%s must be between 1 and 24, got %q", name, raw)
	}
	return value, nil
}

func validateThinkingLevel(name, level string) error {
	switch level {
	case "HIGH", "MEDIUM", "LOW":
		return nil
	default:
		return fmt.Errorf("invalid %s %q: must be one of HIGH, MEDIUM, LOW", name, level)
	}
}

// --- env file loading ---

func loadEnvFile() {
	loadEnvOnce.Do(func() {
		_ = godotenv.Load()
	})
}

func parseListEnv(name string, fallback []string) []string {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return append([]string(nil), fallback...)
	}

	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value != "" {
			values = append(values, value)
		}
	}

	if len(values) == 0 {
		return append([]string(nil), fallback...)
	}

	return values
}

func loadOpenAIConfig() (apiKey, defaultModel, reasoningModel, effort, preferred string) {
	apiKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	defaultModel = strings.TrimSpace(os.Getenv("OPENAI_DEFAULT_MODEL"))
	if defaultModel == "" {
		defaultModel = openai.ModelGPT6Luna
	}
	reasoningModel = strings.TrimSpace(os.Getenv("OPENAI_REASONING_MODEL"))
	if reasoningModel == "" {
		reasoningModel = openai.ModelGPT63Astra
	}
	effort = strings.ToLower(strings.TrimSpace(os.Getenv("OPENAI_REASONING_EFFORT")))
	if effort == "" {
		effort = openai.DefaultReasoningEffort
	}
	preferred = strings.ToLower(strings.TrimSpace(os.Getenv("PREFERRED_CLIENT")))
	if preferred == "" {
		if apiKey != "" {
			preferred = PreferredClientOpenAI
		} else {
			preferred = PreferredClientGemini
		}
	}
	return apiKey, defaultModel, reasoningModel, effort, preferred
}

func validatePreferredClient(preferred string) error {
	switch strings.ToLower(strings.TrimSpace(preferred)) {
	case PreferredClientGemini, PreferredClientOpenAI:
		return nil
	default:
		return fmt.Errorf("invalid PREFERRED_CLIENT %q: must be one of %s, %s", preferred, PreferredClientGemini, PreferredClientOpenAI)
	}
}

func parseGeminiBatchEnabledTasks(raw string) ([]string, error) {
	defaultAndAllowed := []string{GeminiBatchTaskVideoSegment, GeminiBatchTaskActivityReview}
	return parseTaskListEnv("GEMINI_BATCH_ENABLED_TASKS", raw, defaultAndAllowed, defaultAndAllowed)
}

func parseOpenAIFrameGridTasks(raw string) ([]string, error) {
	allowed := []string{
		OpenAIFrameGridTaskActivityReview,
		OpenAIFrameGridTaskReanalysis,
		OpenAIFrameGridTaskChunkAnalysisWarmup,
		OpenAIFrameGridTaskChunkAnalysis,
	}
	return parseTaskListEnv("OPENAI_FRAME_GRID_TASKS", raw, []string{}, allowed)
}

func validateOpenAIFrameGridReasoningEffort(effort string) error {
	if err := openai.ValidateReasoningEffort(effort); err != nil {
		return fmt.Errorf("invalid OPENAI_FRAME_GRID_REASONING_EFFORT %q: must be one of low, medium, high, xhigh, max", effort)
	}
	return nil
}

func loadCloudTasksConfig(cfg *Common) error {
	enabledTypes, err := parseCloudTasksEnabledTypes(os.Getenv("CLOUD_TASKS_ENABLED_TYPES"))
	cfg.CloudTasksEnabledTypes = enabledTypes
	cfg.CloudTasksQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_QUEUE_PATH"))
	cfg.CloudTasksSensorQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_SENSOR_QUEUE_PATH"))
	cfg.CloudTasksSummaryQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_SUMMARY_QUEUE_PATH"))
	cfg.CloudTasksEnrichmentQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_ENRICHMENT_QUEUE_PATH"))
	cfg.CloudTasksHardSubQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_HARDSUB_QUEUE_PATH"))
	cfg.CloudTasksInjuryAnalysisQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH"))
	cfg.CloudTasksPrepareChunkQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH"))
	cfg.CloudTasksPrepareAnalysisQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH"))
	cfg.CloudTasksPass2PollQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_PASS2_POLL_QUEUE_PATH"))
	cfg.CloudTasksPass2SegmentQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH"))
	cfg.CloudTasksFinalizeQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_FINALIZE_QUEUE_PATH"))
	cfg.CloudTasksVideoAnalysisQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH"))
	cfg.CloudTasksChunkAnalysisQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH"))
	cfg.CloudTasksCoordinateQueuePath = strings.TrimSpace(os.Getenv("CLOUD_TASKS_COORDINATE_QUEUE_PATH"))
	cfg.CloudTasksTargetURL = strings.TrimSpace(os.Getenv("CLOUD_TASKS_TARGET_URL"))
	cfg.CloudTasksServiceAccount = strings.TrimSpace(os.Getenv("CLOUD_TASKS_SERVICE_ACCOUNT"))
	return err
}

var allCloudTasksTypes = []string{
	CloudTasksTaskActivityReview, CloudTasksTaskSensorTelemetry,
	CloudTasksTaskAnalysisSummary, CloudTasksTaskAnalysisEnrichment,
	CloudTasksTaskGenerateHardSub, CloudTasksTaskInjuryAnalysis, CloudTasksTaskPrepareChunk,
	CloudTasksTaskPrepareAnalysis,
	CloudTasksTaskPass2Poll, CloudTasksTaskPass2Segment,
	CloudTasksTaskFinalize, CloudTasksTaskVideoAnalysis,
	CloudTasksTaskChunkAnalysis, CloudTasksTaskCoordinate,
}

func parseCloudTasksEnabledTypes(raw string) ([]string, error) {
	return parseTaskListEnv("CLOUD_TASKS_ENABLED_TYPES", raw, []string{}, allCloudTasksTypes)
}

func validateZeroRedisCloudTasks(cfg Common) error {
	if cfg.RedisURL != "" {
		return nil
	}
	var missing []string
	for _, taskType := range allCloudTasksTypes {
		if !slices.Contains(cfg.CloudTasksEnabledTypes, taskType) {
			missing = append(missing, taskType)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("REDIS_URL is required unless all Cloud Tasks types are enabled (missing: %s)", strings.Join(missing, ", "))
	}
	return nil
}

func validateZeroRedisWorker(cfg Worker) error {
	if cfg.WorkerMode != WorkerModeHTTP || cfg.RedisURL != "" {
		return nil
	}
	var errs []error
	if err := validateZeroRedisCloudTasks(cfg.Common); err != nil {
		errs = append(errs, err)
	}
	if !cfg.MergeJobEnabled {
		errs = append(errs, fmt.Errorf("MERGE_JOB_ENABLED must be true when REDIS_URL is unset in http mode"))
	}
	if !cfg.PrepareAnalysisJobEnabled {
		errs = append(errs, fmt.Errorf("PREPARE_ANALYSIS_JOB_ENABLED must be true when REDIS_URL is unset in http mode"))
	}
	if len(errs) == 0 {
		return nil
	}
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		parts = append(parts, err.Error())
	}
	return fmt.Errorf("%s", strings.Join(parts, "; "))
}

func parseTaskListEnv(envName, raw string, defaultTasks, allowedTasks []string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return append([]string(nil), defaultTasks...), nil
	}

	allowed := make(map[string]bool, len(allowedTasks))
	for _, t := range allowedTasks {
		allowed[t] = true
	}

	parts := strings.Split(trimmed, ",")
	seen := make(map[string]bool, len(parts))
	tasks := make([]string, 0, len(parts))
	hasNone := false
	for _, part := range parts {
		token := strings.ToLower(strings.TrimSpace(part))
		if token == "" {
			continue
		}
		if token == "none" {
			hasNone = true
			continue
		}
		if !allowed[token] {
			return nil, fmt.Errorf("%s contains unsupported task %q (allowed: %s, or none)", envName, token, strings.Join(allowedTasks, ", "))
		}
		if !seen[token] {
			seen[token] = true
			tasks = append(tasks, token)
		}
	}

	if hasNone {
		if len(tasks) > 0 {
			return nil, fmt.Errorf(`%s cannot combine "none" with other tasks`, envName)
		}
		return []string{}, nil
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("%s must specify %s, or none", envName, strings.Join(allowedTasks, ", "))
	}
	return tasks, nil
}

func parseWorkerMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return WorkerModeAsynq, nil
	}
	switch mode {
	case WorkerModeAsynq, WorkerModeHTTP, WorkerModeMergeJob, WorkerModePrepareAnalysisJob:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid WORKER_MODE %q: must be one of %s, %s, %s, %s", raw, WorkerModeAsynq, WorkerModeHTTP, WorkerModeMergeJob, WorkerModePrepareAnalysisJob)
	}
}

// RequiresCloudTasksDispatch includes queues whose reserved runs can publish
// follow-up tasks even after their producer flag is disabled.
func (cfg Common) RequiresCloudTasksDispatch() bool {
	return len(cfg.CloudTasksEnabledTypes) > 0 || cfg.CloudTasksSummaryQueuePath != "" ||
		cfg.CloudTasksEnrichmentQueuePath != "" || cfg.CloudTasksPrepareChunkQueuePath != "" ||
		cfg.CloudTasksPrepareAnalysisQueuePath != "" ||
		cfg.CloudTasksPass2PollQueuePath != "" || cfg.CloudTasksPass2SegmentQueuePath != "" ||
		cfg.CloudTasksFinalizeQueuePath != "" || cfg.CloudTasksVideoAnalysisQueuePath != "" ||
		cfg.CloudTasksChunkAnalysisQueuePath != "" || cfg.CloudTasksCoordinateQueuePath != "" ||
		cfg.CloudTasksInjuryAnalysisQueuePath != ""
}

func validateCloudTasksConfig(cfg Common, httpWorker bool) error {
	queues := []struct{ taskType, envName, path string }{
		{CloudTasksTaskActivityReview, "CLOUD_TASKS_QUEUE_PATH", cfg.CloudTasksQueuePath},
		{CloudTasksTaskSensorTelemetry, "CLOUD_TASKS_SENSOR_QUEUE_PATH", cfg.CloudTasksSensorQueuePath},
		{CloudTasksTaskAnalysisSummary, "CLOUD_TASKS_SUMMARY_QUEUE_PATH", cfg.CloudTasksSummaryQueuePath},
		{CloudTasksTaskAnalysisEnrichment, "CLOUD_TASKS_ENRICHMENT_QUEUE_PATH", cfg.CloudTasksEnrichmentQueuePath},
		{CloudTasksTaskGenerateHardSub, "CLOUD_TASKS_HARDSUB_QUEUE_PATH", cfg.CloudTasksHardSubQueuePath},
		{CloudTasksTaskInjuryAnalysis, "CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH", cfg.CloudTasksInjuryAnalysisQueuePath},
		{CloudTasksTaskPrepareChunk, "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH", cfg.CloudTasksPrepareChunkQueuePath},
		{CloudTasksTaskPrepareAnalysis, "CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH", cfg.CloudTasksPrepareAnalysisQueuePath},
		{CloudTasksTaskPass2Poll, "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH", cfg.CloudTasksPass2PollQueuePath},
		{CloudTasksTaskPass2Segment, "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH", cfg.CloudTasksPass2SegmentQueuePath},
		{CloudTasksTaskFinalize, "CLOUD_TASKS_FINALIZE_QUEUE_PATH", cfg.CloudTasksFinalizeQueuePath},
		{CloudTasksTaskVideoAnalysis, "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH", cfg.CloudTasksVideoAnalysisQueuePath},
		{CloudTasksTaskChunkAnalysis, "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH", cfg.CloudTasksChunkAnalysisQueuePath},
		{CloudTasksTaskCoordinate, "CLOUD_TASKS_COORDINATE_QUEUE_PATH", cfg.CloudTasksCoordinateQueuePath},
	}
	seen := make(map[string]string, len(queues))
	for _, queue := range queues {
		if queue.path == "" {
			if slices.Contains(cfg.CloudTasksEnabledTypes, queue.taskType) {
				return fmt.Errorf("%s is required when %s is enabled", queue.envName, queue.taskType)
			}
			continue
		}
		if err := validateCloudTasksQueuePath(queue.envName, queue.path); err != nil {
			return err
		}
		if previous, ok := seen[queue.path]; ok {
			return fmt.Errorf("%s must use a separate queue from %s", queue.envName, previous)
		}
		seen[queue.path] = queue.envName
	}
	if cfg.RequiresCloudTasksDispatch() {
		if cfg.CloudTasksServiceAccount == "" {
			return fmt.Errorf("CLOUD_TASKS_SERVICE_ACCOUNT is required for OIDC dispatch")
		}
		// The HTTP worker derives its own URL from the first incoming delivery.
		if !httpWorker && cfg.CloudTasksTargetURL == "" {
			return fmt.Errorf("CLOUD_TASKS_TARGET_URL is required for Cloud Tasks producers")
		}
	}
	return validateCloudTasksTargetURL(cfg.CloudTasksTargetURL)
}

func validateCloudTasksQueuePath(envName, raw string) error {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "/")
	if len(parts) != 6 || parts[0] != "projects" || parts[1] == "" || parts[2] != "locations" || parts[3] == "" || parts[4] != "queues" || parts[5] == "" {
		return fmt.Errorf("%s must match projects/<project>/locations/<location>/queues/<queue>, got %q", envName, raw)
	}
	return nil
}

func validateCloudTasksTargetURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("CLOUD_TASKS_TARGET_URL must be a valid http:// or https:// URL, got %q", raw)
	}
	return nil
}

func parseGeminiBatchTimeout(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultGeminiBatchTimeout, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("GEMINI_BATCH_TIMEOUT must be a valid duration (e.g. 20m), got %q: %w", raw, err)
	}
	if d <= 0 || d > maxGeminiBatchTimeout {
		return 0, fmt.Errorf("GEMINI_BATCH_TIMEOUT must be > 0 and <= 24h, got %s", d)
	}
	return d, nil
}
