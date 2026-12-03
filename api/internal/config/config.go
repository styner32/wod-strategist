package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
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

	DefaultGeminiBatchTimeout     = 20 * time.Minute
	maxGeminiBatchTimeout         = 24 * time.Hour
	GeminiBatchTaskVideoSegment   = "video:segment"
	GeminiBatchTaskActivityReview = "activity:review"

	WorkerModeAsynq              = "asynq"
	WorkerModeHTTP               = "http"
	CloudTasksTaskActivityReview = "activity:review"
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
	OpenAIReasoningModel     string // OPENAI_REASONING_MODEL — default "gpt-6.2-astra"
	OpenAIReasoningEffort    string // OPENAI_REASONING_EFFORT — default "medium" (low, medium, high, xhigh, max)
	PreferredClient          string // PREFERRED_CLIENT — "openai" or "gemini" (defaults to "openai" if OPENAI_API_KEY is set, else "gemini")
	DatabaseURL              string
	DBMaxOpenConns           int // DB_MAX_OPEN_CONNS — optional positive integer; defaults to 6 (server) / 6 (worker) within 18 budget (2*server + worker)
	DBMaxIdleConns           int // DB_MAX_IDLE_CONNS — optional positive integer; defaults to 2
	RedisURL                 string
	GCSBucketName            string
	AppEnv                   string
	CloudTasksEnabledTypes   []string // CLOUD_TASKS_ENABLED_TYPES — comma-separated task types routed to Cloud Tasks (e.g. "activity:review")
	CloudTasksQueuePath      string   // CLOUD_TASKS_QUEUE_PATH — projects/<project>/locations/<location>/queues/<queue>
	CloudTasksTargetURL      string   // CLOUD_TASKS_TARGET_URL — HTTP endpoint receiving Cloud Tasks dispatches
	CloudTasksServiceAccount string   // CLOUD_TASKS_SERVICE_ACCOUNT — service account email for Cloud Tasks OIDC token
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
	// HISTORY_SUMMARY_CACHE_ENABLED — reuse stored sessions.activity_summary in GET /history; default true, "false" disables
	HistorySummaryCacheEnabled bool
	// SESSION_REANALYSIS_DAILY_QUOTA — optional positive integer runs per profile per rolling 24h; 0 (unset) uses the controller default
	SessionReanalysisDailyQuota int64
}

type Worker struct {
	CaptureFeedbackEnabled    bool
	ContextualCoachingEnabled bool
	ActivityCountingEnabled   bool
	// TrackingContinuityEnabled — ENABLE_TRACKING_CONTINUITY. Chunk analysis
	// receives the tracked person marked in previous frames (Tracking channel
	// only). "true"/"false" override; unset defaults to on outside production.
	TrackingContinuityEnabled bool
	// ACTIVITY_REVIEW_WINDOW_RETRY_ENABLED — durable per-window retry & media reuse; default true, "false" disables
	ActivityReviewWindowRetryEnabled bool
	// PASS2_REST_FALLBACK_SPLIT_ENABLED — guarded rest-interval splitting in mergeChunkFallbackObservations; default true, "false" disables
	Pass2RestFallbackSplitEnabled bool
	// WORKER_MEDIA_CPU_SLOTS_ENABLED — 1 live chunk + 1 shared FFmpeg CPU slot isolation; default true, "false" disables
	MediaCPUSlotsEnabled bool
	Common
	Concurrency          int // WORKER_CONCURRENCY — max concurrent video tasks; defaults to 5
	GeminiAPIKey         string
	GeminiModel                  string  // GEMINI_MODEL — default "gemini-4-carbon" (deep video analysis)
	GeminiThinkingLevel          string  // GEMINI_THINKING_LEVEL — default "HIGH"
	GeminiThinkingChunk          string  // GEMINI_THINKING_CHUNK — default "LOW"
	GeminiThinkingActivityReview string  // GEMINI_THINKING_ACTIVITY_REVIEW — default "LOW"
	GeminiChunkFPS               float64 // GEMINI_CHUNK_FPS — default 2.0; valid range [1, 24]
	GeminiWarmupPass2FPS float64 // GEMINI_WARMUP_PASS2_FPS — default 2.0; valid range [1, 24]
	GeminiThinkingBudget    *int32        // GEMINI_THINKING_BUDGET — optional token count
	GeminiBatchEnabled      bool          // GEMINI_BATCH_ENABLED — enable Gemini Batch API (50% discount) for Pass 2 & activity review; default false
	GeminiBatchEnabledTasks []string      // GEMINI_BATCH_ENABLED_TASKS — comma-separated subset of video:segment, activity:review, or "none"; unset/empty enables both
	GeminiBatchTimeout      time.Duration // GEMINI_BATCH_TIMEOUT — per-batch timeout as Go duration; default 20m
	UseCache                bool          // GEMINI_USE_CACHE — enable context caching for long videos
	PipelineMode         string  // PIPELINE_MODE — legacy, optimized, compare

	WorkerMode string // WORKER_MODE — "asynq" (default) or "http" (Cloud Run HTTP worker)
	Port       string // PORT — HTTP listen port in WORKER_MODE=http; defaults to "8080"
}

var loadEnvOnce sync.Once

func InitServer() (Server, error) {
	loadEnvFile()

	appEnv := strings.TrimSpace(os.Getenv("APP_ENV"))
	if appEnv == "" {
		appEnv = "production"
	}
	openAIKey, openAIDefaultModel, openAIReasoningModel, openAIEffort, preferredClient := loadOpenAIConfig()
	cloudTasksEnabledTypes, cloudTasksQueuePath, cloudTasksTargetURL, cloudTasksServiceAccount, cloudTasksErr := loadCloudTasksConfig()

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
			CloudTasksEnabledTypes:   cloudTasksEnabledTypes,
			CloudTasksQueuePath:      cloudTasksQueuePath,
			CloudTasksTargetURL:      cloudTasksTargetURL,
			CloudTasksServiceAccount: cloudTasksServiceAccount,
		},
		JWTSigningSecret:           strings.TrimSpace(os.Getenv("JWT_SIGNING_SECRET")),
		GeminiAPIKey:               strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		GeminiModel:                strings.TrimSpace(os.Getenv("GEMINI_MODEL")),
		Port:                       strings.TrimSpace(os.Getenv("PORT")),
		DevAllowedOrigins:          parseListEnv("DEV_ALLOWED_ORIGINS", defaultDevAllowedOrigins),
		WebOrigin:                  strings.TrimSpace(os.Getenv("WEB_ORIGIN")),
		CookieDomain:               strings.TrimSpace(os.Getenv("COOKIE_DOMAIN")),
		CookieSecure:               !strings.EqualFold(strings.TrimSpace(os.Getenv("COOKIE_SECURE")), "false"),
		ChunkReanalysisEnabled:     strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_CHUNK_REANALYSIS")), "true"),
		SessionReanalysisEnabled:   strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_SESSION_REANALYSIS")), "true"),
		HistorySummaryCacheEnabled: defaultTrueFlag(os.Getenv("HISTORY_SUMMARY_CACHE_ENABLED")),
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
		requiredEnv("REDIS_URL", cfg.RedisURL),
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
		validateCloudTasksQueuePath(cfg.CloudTasksQueuePath),
		validateCloudTasksTargetURL(cfg.CloudTasksTargetURL),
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

	pMode := strings.TrimSpace(os.Getenv("PIPELINE_MODE"))
	if pMode == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("GEMINI_USE_CACHE")), "true") {
			pMode = "optimized"
		} else {
			pMode = "legacy"
		}
	} else if pMode != "legacy" && pMode != "optimized" && pMode != "compare" {
		pMode = "legacy"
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

	var thinkingBudget *int32
	if rawBudget := strings.TrimSpace(os.Getenv("GEMINI_THINKING_BUDGET")); rawBudget != "" {
		if b, err := strconv.ParseInt(rawBudget, 10, 32); err == nil && (b >= 0 || b == -1) {
			val := int32(b)
			thinkingBudget = &val
		}
	}

	chunkFPS, chunkFPSErr := parseFPS("GEMINI_CHUNK_FPS")
	warmupPass2FPS, warmupPass2FPSErr := parseFPS("GEMINI_WARMUP_PASS2_FPS")
	batchTasks, batchTasksErr := parseGeminiBatchEnabledTasks(os.Getenv("GEMINI_BATCH_ENABLED_TASKS"))
	batchTimeout, batchTimeoutErr := parseGeminiBatchTimeout(os.Getenv("GEMINI_BATCH_TIMEOUT"))
	concurrency, concurrencyErr := parsePositiveIntWithDefault("WORKER_CONCURRENCY", defaultWorkerConcurrency)
	dbMaxOpenConns, dbMaxOpenConnsErr := parsePositiveIntWithDefault("DB_MAX_OPEN_CONNS", db.DefaultWorkerMaxOpenConns)
	dbMaxIdleConns, dbMaxIdleConnsErr := parsePositiveIntWithDefault("DB_MAX_IDLE_CONNS", db.DefaultMaxIdleConns)
	openAIKey, openAIDefaultModel, openAIReasoningModel, openAIEffort, preferredClient := loadOpenAIConfig()
	workerMode, workerModeErr := parseWorkerMode(os.Getenv("WORKER_MODE"))
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = defaultPort
	}
	cloudTasksEnabledTypes, cloudTasksQueuePath, cloudTasksTargetURL, cloudTasksServiceAccount, cloudTasksErr := loadCloudTasksConfig()

	cfg := Worker{
		CaptureFeedbackEnabled:           strings.EqualFold(os.Getenv("ENABLE_CAPTURE_FEEDBACK"), "true"),
		ContextualCoachingEnabled:        strings.EqualFold(os.Getenv("ENABLE_CONTEXTUAL_COACHING"), "true"),
		ActivityCountingEnabled:          strings.EqualFold(os.Getenv("ENABLE_ACTIVITY_COUNTING"), "true"),
		TrackingContinuityEnabled:        trackingContinuityEnabled(os.Getenv("ENABLE_TRACKING_CONTINUITY")),
		ActivityReviewWindowRetryEnabled: defaultTrueFlag(os.Getenv("ACTIVITY_REVIEW_WINDOW_RETRY_ENABLED")),
		Pass2RestFallbackSplitEnabled:    defaultTrueFlag(os.Getenv("PASS2_REST_FALLBACK_SPLIT_ENABLED")),
		MediaCPUSlotsEnabled:             defaultTrueFlag(os.Getenv("WORKER_MEDIA_CPU_SLOTS_ENABLED")),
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
			CloudTasksEnabledTypes:   cloudTasksEnabledTypes,
			CloudTasksQueuePath:      cloudTasksQueuePath,
			CloudTasksTargetURL:      cloudTasksTargetURL,
			CloudTasksServiceAccount: cloudTasksServiceAccount,
		},
		Concurrency:          concurrency,
		GeminiAPIKey:         strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		GeminiModel:                  model,
		GeminiThinkingLevel:          thinkingLevel,
		GeminiThinkingChunk:          thinkingChunk,
		GeminiThinkingActivityReview: thinkingActivityReview,
		GeminiChunkFPS:               chunkFPS,
		GeminiThinkingBudget:    thinkingBudget,
		GeminiWarmupPass2FPS:    warmupPass2FPS,
		GeminiBatchEnabled:      strings.EqualFold(strings.TrimSpace(os.Getenv("GEMINI_BATCH_ENABLED")), "true"),
		GeminiBatchEnabledTasks: batchTasks,
		GeminiBatchTimeout:      batchTimeout,
		UseCache:                strings.EqualFold(strings.TrimSpace(os.Getenv("GEMINI_USE_CACHE")), "true"),
		PipelineMode:         pMode,
		WorkerMode:               workerMode,
		Port:                     port,
	}

	if err := validateRequired(
		requiredEnv("DATABASE_URL", cfg.DatabaseURL),
		requiredEnv("REDIS_URL", cfg.RedisURL),
		requiredEnv("GCS_BUCKET_NAME", cfg.GCSBucketName),
		requiredEnv("GEMINI_API_KEY", cfg.GeminiAPIKey),
	); err != nil {
		return Worker{}, err
	}

	if err := validateValues(
		validateDatabaseURL(cfg.DatabaseURL),
		validateRedisURL(cfg.RedisURL),
		validateThinkingLevel("GEMINI_THINKING_LEVEL", cfg.GeminiThinkingLevel),
		validateThinkingLevel("GEMINI_THINKING_CHUNK", cfg.GeminiThinkingChunk),
		validateThinkingLevel("GEMINI_THINKING_ACTIVITY_REVIEW", cfg.GeminiThinkingActivityReview),
		openai.ValidateReasoningEffort(cfg.OpenAIReasoningEffort),
		validatePreferredClient(cfg.PreferredClient),
		chunkFPSErr,
		concurrencyErr,
		dbMaxOpenConnsErr,
		dbMaxIdleConnsErr,
		warmupPass2FPSErr,
		batchTasksErr,
		batchTimeoutErr,
		workerModeErr,
		validatePort(cfg.Port),
		cloudTasksErr,
		validateCloudTasksQueuePath(cfg.CloudTasksQueuePath),
		validateCloudTasksTargetURL(cfg.CloudTasksTargetURL),
	); err != nil {
		return Worker{}, err
	}

	return cfg, nil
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

// parseFPS defaults to 2.0 FPS when unset and accepts a number in [1, 24].
func parseFPS(name string) (float64, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 2.0, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || (value < 1 || value > 24) {
		return 0, fmt.Errorf("%s must be between 1 and 24, got %q", name, raw)
	}
	return value, nil
}

func validateThinkingLevel(name, level string) error {
	switch level {
	case "HIGH", "MEDIUM", "LOW":
		return nil
	case "MINIMAL":
		return fmt.Errorf("%s %q is not supported by Gemini 4 Hydrogen (use LOW, MEDIUM, or HIGH)", name, level)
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

// trackingContinuityEnabled defaults to true and honours an explicit "false"
// kill-switch so chunk analysis records target boxes and reference frames unless
// disabled via environment configuration.
func trackingContinuityEnabled(raw string) bool {
	return defaultTrueFlag(raw)
}

// defaultTrueFlag defaults to true and honours an explicit "false" rollback switch.
func defaultTrueFlag(raw string) bool {
	return !strings.EqualFold(strings.TrimSpace(raw), "false")
}

func loadOpenAIConfig() (apiKey, defaultModel, reasoningModel, effort, preferred string) {
	apiKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	defaultModel = strings.TrimSpace(os.Getenv("OPENAI_DEFAULT_MODEL"))
	if defaultModel == "" {
		defaultModel = openai.ModelGPT6Luna
	}
	reasoningModel = strings.TrimSpace(os.Getenv("OPENAI_REASONING_MODEL"))
	if reasoningModel == "" {
		reasoningModel = openai.ModelGPT62Astra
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

func loadCloudTasksConfig() ([]string, string, string, string, error) {
	enabledTypes, err := parseCloudTasksEnabledTypes(os.Getenv("CLOUD_TASKS_ENABLED_TYPES"))
	return enabledTypes,
		strings.TrimSpace(os.Getenv("CLOUD_TASKS_QUEUE_PATH")),
		strings.TrimSpace(os.Getenv("CLOUD_TASKS_TARGET_URL")),
		strings.TrimSpace(os.Getenv("CLOUD_TASKS_SERVICE_ACCOUNT")),
		err
}

func parseCloudTasksEnabledTypes(raw string) ([]string, error) {
	return parseTaskListEnv("CLOUD_TASKS_ENABLED_TYPES", raw, []string{}, []string{CloudTasksTaskActivityReview})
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
	case WorkerModeAsynq, WorkerModeHTTP:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid WORKER_MODE %q: must be one of %s, %s", raw, WorkerModeAsynq, WorkerModeHTTP)
	}
}

func validateCloudTasksQueuePath(raw string) error {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "/")
	if len(parts) != 6 || parts[0] != "projects" || parts[1] == "" || parts[2] != "locations" || parts[3] == "" || parts[4] != "queues" || parts[5] == "" {
		return fmt.Errorf("CLOUD_TASKS_QUEUE_PATH must match projects/<project>/locations/<location>/queues/<queue>, got %q", raw)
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
