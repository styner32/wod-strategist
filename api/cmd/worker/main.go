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

	"github.com/hibiken/asynq"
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

	// Initialize optional Redis Connection for Asynq (omitted in zero-Redis HTTP mode).
	// Keep fallbackQueue untyped-nil when disabled so RoutingQueueClient never holds a typed nil.
	var redisOpt asynq.RedisClientOpt
	var fallbackQueue worker.QueueClient
	var queueClient worker.QueueClient
	var queueInspector *asynq.Inspector
	if cfg.RedisURL != "" {
		redisOpt = asynq.RedisClientOpt{Addr: cfg.RedisURL, DB: 5} // Use DB 5 for Asynq tasks
		logger.Log.Info("Redis connection established", zap.String("redis_addr", cfg.RedisURL))
		redisQueueClient := asynq.NewClient(redisOpt)
		defer redisQueueClient.Close()
		fallbackQueue = redisQueueClient
		queueClient = redisQueueClient
		queueInspector = asynq.NewInspector(redisOpt)
		defer queueInspector.Close()
	} else {
		logger.Log.Info("Starting HTTP worker without Redis (Cloud Tasks only)")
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

	// The worker also reconciles sensor and hardsub deliveries after rollback.
	if cfg.RequiresCloudTasksDispatch() ||
		cfg.CloudTasksQueuePaths[worker.TypeSensorTelemetry] != "" ||
		cfg.CloudTasksQueuePaths[worker.TypeGenerateHardSub] != "" {
		queueClient = worker.NewCloudTasksRouter(clientCtx, fallbackQueue, cfg.Common, logger.Log)
	}

	if dbConn == nil {
		logger.Log.Fatal("Database connection is required")
	}
	if storageClient == nil {
		logger.Log.Fatal("Storage client is required")
	}
	if geminiClient == nil {
		logger.Log.Fatal("Gemini client is required")
	}
	if queueClient == nil {
		logger.Log.Fatal("Queue client is required")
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
	w.QueueInspector = queueInspector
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

	// Previously routed media Jobs still need the Job client after producer rollback.
	if cfg.MergeJobName != "" || cfg.PrepareAnalysisJobName != "" {
		w.MergeJobClient, err = run.NewService(clientCtx)
		if err != nil {
			return fmt.Errorf("create Cloud Run Jobs client: %w", err)
		}
		w.MergeJobName = cfg.MergeJobName
		w.MergeJobEnabled = cfg.MergeJobEnabled
		w.PrepareAnalysisJobName = cfg.PrepareAnalysisJobName
		w.PrepareAnalysisJobEnabled = cfg.PrepareAnalysisJobEnabled
	}

	if cfg.WorkerMode == config.WorkerModeHTTP {
		runHTTPWorker(cfg, w, ctx.Done())
		logger.Log.Info("Worker exiting")
		return nil
	}

	runAsynqWorker(cfg, redisOpt, w, queueClient, ctx.Done())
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
		zap.Bool("merge_job_enabled", cfg.MergeJobEnabled),
		zap.Bool("has_merge_job_name", cfg.MergeJobName != ""),
		zap.Bool("prepare_analysis_job_enabled", cfg.PrepareAnalysisJobEnabled),
		zap.Bool("has_prepare_analysis_job_name", cfg.PrepareAnalysisJobName != ""),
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

func runAsynqWorker(cfg config.Worker, redisOpt asynq.RedisClientOpt, w *worker.Worker, queueClient worker.QueueClient, quit <-chan struct{}) {
	srv := asynq.NewServer(
		redisOpt,
		asynq.Config{
			Concurrency: cfg.Concurrency,
			// Drain pre-split polls while keeping new stages off older workers.
			Queues: map[string]int{
				"default":                            1,
				worker.LegacyRecordingPass2QueueName: 1,
				worker.RecordingPass2QueueName:       1,
			},
		},
	)
	sensorSrv := asynq.NewServer(
		redisOpt,
		asynq.Config{
			Concurrency: 1,
			Queues: map[string]int{
				worker.SensorQueueName: 1,
			},
		},
	)
	chunkMediaSrv := asynq.NewServer(redisOpt, asynq.Config{
		Concurrency: 1,
		Queues:      map[string]int{worker.RecordingChunkQueueName: 1},
	})
	sessionMediaSrv := asynq.NewServer(redisOpt, asynq.Config{
		Concurrency: 1,
		Queues:      map[string]int{worker.RecordingSessionQueueName: 1},
	})

	mux := asynq.NewServeMux()
	mux.HandleFunc(worker.TypeAnalysisEnrichment, w.HandleAnalysisEnrichmentTask)
	mux.HandleFunc(worker.TypeVideoAnalysis, w.HandleVideoAnalysisTask)
	mux.HandleFunc(worker.TypeRecordingPass2Poll, w.HandleVideoAnalysisTask)
	mux.HandleFunc(worker.TypeRecordingPass2Segment, w.HandleVideoAnalysisTask)
	mux.HandleFunc(worker.TypeRecordingFinalize, w.HandleVideoAnalysisTask)
	mux.HandleFunc(worker.TypeChunkAnalysisWithSession, w.HandleChunkAnalysisWithSessionTask)
	mux.HandleFunc(worker.TypeActivityReview, w.HandleActivityReviewTask)
	mux.HandleFunc(worker.TypeInjuryAnalysis, w.HandleInjuryAnalysisTask)
	mux.HandleFunc(worker.TypeGenerateHighlight, w.HandleGenerateHighlightTask)
	mux.HandleFunc(worker.TypeVerifyHighlights, w.HandleVerifyHighlightsTask)
	mux.HandleFunc(worker.TypeGenerateHardSub, w.HandleGenerateHardSubTask)
	mux.HandleFunc(worker.TypeChunkDebugReanalysis, w.HandleChunkDebugReanalysisTask)
	mux.HandleFunc(worker.TypeSessionDebugReanalysis, w.HandleSessionDebugReanalysisTask)
	mux.HandleFunc(worker.TypeRecognitionReview, w.HandleRecognitionReviewTask)
	mux.HandleFunc(worker.TypeCoordinateRecordingMedia, w.HandleCoordinateRecordingMediaTask)

	chunkMediaMux := asynq.NewServeMux()
	chunkMediaMux.HandleFunc(worker.TypePrepareRecordingChunk, w.HandlePrepareRecordingChunkTask)
	sessionMediaMux := asynq.NewServeMux()
	sessionMediaMux.HandleFunc(worker.TypeMergeRecordingMedia, w.HandleMergeRecordingMediaTask)
	sessionMediaMux.HandleFunc(worker.TypePrepareAnalysisVideo, w.HandlePrepareAnalysisVideoTask)

	sensorMux := asynq.NewServeMux()
	sensorMux.HandleFunc(worker.TypeSensorTelemetry, w.HandleSensorTelemetryTask)

	recoveryCtx, cancelRecovery := context.WithCancel(context.Background())
	defer cancelRecovery()
	recoveryMgr := worker.NewSensorRecoveryManager(w.DB, queueClient, logger.Log)
	go recoveryMgr.Start(recoveryCtx, 10*time.Second)
	go w.RunEnrichmentRecovery(recoveryCtx)
	go w.RunHardSubRecovery(recoveryCtx)
	go w.RunInjuryRecovery(recoveryCtx)
	go w.RunRecordingMediaRecovery(recoveryCtx)

	logger.Log.Info("Starting worker server",
		zap.String("worker_mode", cfg.WorkerMode),
		zap.Int("concurrency", cfg.Concurrency),
		zap.Int("db_max_open_conns", cfg.DBMaxOpenConns),
		zap.String("gemini_thinking_activity_review", cfg.GeminiThinkingActivityReview),
		zap.Bool("gemini_batch_enabled", cfg.GeminiBatchEnabled),
		zap.Strings("gemini_batch_enabled_tasks", cfg.GeminiBatchEnabledTasks),
		zap.Duration("gemini_batch_timeout", cfg.GeminiBatchTimeout),
		zap.Strings("openai_frame_grid_tasks", cfg.OpenAIFrameGridTasks),
		zap.String("openai_frame_grid_model", cfg.OpenAIFrameGridModel),
		zap.String("openai_frame_grid_reasoning_effort", cfg.OpenAIFrameGridReasoningEffort),
		zap.Bool("merge_job_enabled", cfg.MergeJobEnabled),
		zap.Bool("has_merge_job_name", cfg.MergeJobName != ""),
		zap.Bool("prepare_analysis_job_enabled", cfg.PrepareAnalysisJobEnabled),
		zap.Bool("has_prepare_analysis_job_name", cfg.PrepareAnalysisJobName != ""),
	)

	go func() {
		if err := srv.Run(mux); err != nil {
			logger.Log.Fatal("could not run asynq video server", zap.Error(err))
		}
	}()
	go func() {
		if err := sensorSrv.Run(sensorMux); err != nil {
			logger.Log.Fatal("could not run asynq sensor server", zap.Error(err))
		}
	}()
	go func() {
		if err := chunkMediaSrv.Run(chunkMediaMux); err != nil {
			logger.Log.Fatal("could not run recording chunk media server", zap.Error(err))
		}
	}()
	go func() {
		if err := sessionMediaSrv.Run(sessionMediaMux); err != nil {
			logger.Log.Fatal("could not run recording session media server", zap.Error(err))
		}
	}()

	<-quit
	logger.Log.Info("Shutting down worker...")

	cancelRecovery()
	chunkMediaSrv.Shutdown()
	sessionMediaSrv.Shutdown()
	sensorSrv.Shutdown()
	srv.Shutdown()
}
