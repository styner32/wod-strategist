package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/openai"
	"github.com/wod-strategist/api/internal/storage"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"google.golang.org/api/run/v2"
)

func main() {
	cfg, err := config.InitWorker()
	if err != nil {
		log.Fatalf("failed to initialize config: %v", err)
	}

	// Initialize Logger
	if err := logger.Init(cfg.AppEnv); err != nil {
		log.Fatalf("failed to initialize logger: %v", err)
	}
	defer logger.Sync()

	if err := runWorker(cfg); err != nil {
		logger.Log.Fatal("Worker failed", zap.String("worker_mode", cfg.WorkerMode), zap.Error(err))
	}
}

func runWorker(cfg config.Worker) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Service clients must remain usable while in-flight work drains on shutdown.
	clientCtx := context.Background()
	process := "worker"
	if cfg.WorkerMode == config.WorkerModeMergeJob || cfg.WorkerMode == config.WorkerModePrepareAnalysisJob {
		// Leave time for failure publication before Cloud Run's timeout cutoff (60m merge, 45m prepare_analysis).
		deadline := 58 * time.Minute
		if cfg.WorkerMode == config.WorkerModePrepareAnalysisJob {
			deadline = 43 * time.Minute
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deadline)
		defer cancel()
		clientCtx = ctx
		process = cfg.WorkerMode
	}

	// Initialize Database
	dbConn, err := db.ConnectWithPoolContext(ctx, cfg.DatabaseURL, db.PoolConfig{
		MaxOpenConns:       cfg.DBMaxOpenConns,
		MaxIdleConns:       cfg.DBMaxIdleConns,
		ConnectRetryBudget: db.DefaultStartupConnectBudget,
	})
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	if sqlDB, sqlErr := dbConn.DB(); sqlErr == nil {
		defer sqlDB.Close()
		db.StartPoolStatsReporter(ctx, sqlDB, logger.Log, process, db.PoolStatsReportInterval)
	}
	storageClient, err := storage.NewClient(clientCtx, cfg.GCSBucketName)
	if err != nil {
		return fmt.Errorf("create storage client: %w", err)
	}
	if cfg.WorkerMode == config.WorkerModeMergeJob {
		logger.Log.Info("Starting recording merge job",
			zap.Uint("run_id", cfg.MergeRunID),
			zap.Int64("dispatch_version", cfg.MergeDispatchVersion))
		w := worker.NewWorker(dbConn, storageClient, cfg.GCSBucketName, nil, nil, logger.Log)
		return w.RunMergeJob(ctx, cfg.MergeRunID, cfg.MergeDispatchVersion)
	}
	if cfg.WorkerMode == config.WorkerModePrepareAnalysisJob {
		logger.Log.Info("Starting recording analysis preparation job",
			zap.Uint("run_id", cfg.PrepareAnalysisRunID),
			zap.Uint("preparation_id", cfg.PrepareAnalysisPrepID),
			zap.Int64("dispatch_version", cfg.PrepareAnalysisDispatchVersion))
		w := worker.NewWorker(dbConn, storageClient, cfg.GCSBucketName, nil, nil, logger.Log)
		return w.RunPrepareAnalysisJob(ctx, cfg.PrepareAnalysisRunID, cfg.PrepareAnalysisPrepID, cfg.PrepareAnalysisDispatchVersion)
	}

	geminiClient, err := gemini.NewClientWithOptions(context.Background(), logger.Log, gemini.Options{
		APIKey:             cfg.GeminiAPIKey,
		Model:              cfg.GeminiModel,
		ThinkingLevel:      cfg.GeminiThinkingLevel,
		ThinkingLevelChunk: cfg.GeminiThinkingChunk,
		ChunkFPS:           cfg.GeminiChunkFPS,
		IncludeThoughts:    cfg.GeminiIncludeThoughts,
	})
	if err != nil {
		logger.Log.Fatal("Failed to create gemini client", zap.Error(err))
	}

	queueClient := worker.NewCloudTasksRouter(clientCtx, cfg.Common, logger.Log)

	if dbConn == nil {
		logger.Log.Fatal("Database connection is required")
	}
	if storageClient == nil {
		logger.Log.Fatal("Storage client is required")
	}
	if geminiClient == nil {
		logger.Log.Fatal("Gemini client is required")
	}

	w := worker.NewWorker(dbConn, storageClient, cfg.GCSBucketName, geminiClient, queueClient, logger.Log)
	w.PreferredClient = cfg.PreferredClient
	if cfg.OpenAIAPIKey != "" {
		openaiClient, openaiErr := openai.NewClient(logger.Log, openai.Options{
			APIKey:          cfg.OpenAIAPIKey,
			DefaultModel:    cfg.OpenAIDefaultModel,
			ReasoningModel:  cfg.OpenAIReasoningModel,
			ReasoningEffort: cfg.OpenAIReasoningEffort,
		})
		if openaiErr != nil {
			logger.Log.Warn("Failed to create OpenAI client; continuing with Gemini only", zap.Error(openaiErr))
		} else {
			w.OpenAIClient = openaiClient
			logger.Log.Info("OpenAI client initialized",
				zap.String("preferred_client", w.PreferredClient),
				zap.String("default_model", openaiClient.DefaultModel()),
				zap.String("reasoning_model", openaiClient.ReasoningModel()))
		}
	}
	if strings.EqualFold(w.PreferredClient, config.PreferredClientOpenAI) && w.OpenAIClient == nil {
		logger.Log.Warn("PREFERRED_CLIENT=openai requested without active OpenAI client; falling back to Gemini")
	}
	if err := w.Validate(); err != nil {
		logger.Log.Fatal("Worker validation failed", zap.Error(err))
	}
	w.MediaRunner = media.NewRunner(true, logger.Log)
	w.AgenticHighlightsEnabled = cfg.AgenticHighlightsEnabled
	w.ChunkFPS = cfg.GeminiChunkFPS
	w.WarmupPass2FPS = cfg.GeminiWarmupPass2FPS
	w.ActivityReviewThinkingLevel = cfg.GeminiThinkingActivityReview
	w.GeminiBatchEnabled = cfg.GeminiBatchEnabled
	w.GeminiBatchEnabledTasks = make(map[string]bool, len(cfg.GeminiBatchEnabledTasks))
	for _, task := range cfg.GeminiBatchEnabledTasks {
		w.GeminiBatchEnabledTasks[task] = true
	}
	w.GeminiBatchTimeout = cfg.GeminiBatchTimeout
	w.OpenAIFrameGridTasks = make(map[string]bool, len(cfg.OpenAIFrameGridTasks))
	for _, task := range cfg.OpenAIFrameGridTasks {
		w.OpenAIFrameGridTasks[task] = true
	}
	w.OpenAIFrameGridModel = cfg.OpenAIFrameGridModel
	w.OpenAIFrameGridReasoningEffort = cfg.OpenAIFrameGridReasoningEffort

	w.MergeJobClient, err = run.NewService(clientCtx)
	if err != nil {
		return fmt.Errorf("create Cloud Run Jobs client: %w", err)
	}
	w.MergeJobName = cfg.MergeJobName
	w.PrepareAnalysisJobName = cfg.PrepareAnalysisJobName

	runHTTPWorker(cfg, w, ctx.Done())
	logger.Log.Info("Worker exiting")
	return nil
}

func runHTTPWorker(cfg config.Worker, w *worker.Worker, quit <-chan struct{}) {
	httpSrv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           w.NewHTTPTaskHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      35 * time.Minute,
	}

	logger.Log.Info("Starting HTTP worker server",
		zap.String("port", cfg.Port),
		zap.Strings("cloud_tasks_enabled_types", cfg.CloudTasksEnabledTypes),
		zap.String("gemini_thinking_activity_review", cfg.GeminiThinkingActivityReview),
		zap.Bool("gemini_batch_enabled", cfg.GeminiBatchEnabled),
		zap.Duration("gemini_batch_timeout", cfg.GeminiBatchTimeout),
		zap.Strings("openai_frame_grid_tasks", cfg.OpenAIFrameGridTasks),
		zap.String("openai_frame_grid_model", cfg.OpenAIFrameGridModel),
		zap.String("openai_frame_grid_reasoning_effort", cfg.OpenAIFrameGridReasoningEffort),
	)

	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Log.Fatal("could not run HTTP worker server", zap.Error(err))
		}
	}()

	<-quit
	logger.Log.Info("Shutting down HTTP worker...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Log.Warn("HTTP worker shutdown error", zap.Error(err))
	}
}
