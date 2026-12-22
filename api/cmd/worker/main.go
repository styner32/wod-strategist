package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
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
	"google.golang.org/api/cloudtasks/v2"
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
	ctx := context.Background()
	process := "worker"
	if cfg.WorkerMode == config.WorkerModeMergeJob {
		// Leave time for failure publication before Cloud Run's 60-minute cutoff.
		signalCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		jobCtx, cancel := context.WithTimeout(signalCtx, 58*time.Minute)
		defer cancel()
		ctx = jobCtx
		process = cfg.WorkerMode
	}

	// Initialize Database
	dbConn, err := db.ConnectWithPool(cfg.DatabaseURL, db.PoolConfig{
		MaxOpenConns: cfg.DBMaxOpenConns,
		MaxIdleConns: cfg.DBMaxIdleConns,
	})
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	poolCtx, cancelPoolReporter := context.WithCancel(ctx)
	defer cancelPoolReporter()
	if sqlDB, sqlErr := dbConn.DB(); sqlErr == nil {
		defer sqlDB.Close()
		db.StartPoolStatsReporter(poolCtx, sqlDB, logger.Log, process, db.PoolStatsReportInterval)
	}
	storageClient, err := storage.NewClient(ctx, cfg.GCSBucketName)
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

	// Initialize Redis Connection for Asynq
	redisAddr := cfg.RedisURL
	redisOpt := asynq.RedisClientOpt{Addr: redisAddr, DB: 5} // Use DB 5 for Asynq tasks

	logger.Log.Info("Redis connection established", zap.String("redis_addr", redisAddr))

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

	// Create the Asynq client for Redis-owned work.
	redisQueueClient := asynq.NewClient(redisOpt)
	defer redisQueueClient.Close()

	var queueClient worker.QueueClient = redisQueueClient
	// Recovery and in-flight enrichment runs outlive their producer flags.
	if len(cfg.CloudTasksEnabledTypes) > 0 || cfg.CloudTasksSensorQueuePath != "" ||
		cfg.CloudTasksSummaryQueuePath != "" || cfg.CloudTasksEnrichmentQueuePath != "" ||
		cfg.CloudTasksHardSubQueuePath != "" || cfg.CloudTasksPrepareChunkQueuePath != "" ||
		cfg.CloudTasksPass2PollQueuePath != "" || cfg.CloudTasksPass2SegmentQueuePath != "" ||
		cfg.CloudTasksFinalizeQueuePath != "" || cfg.CloudTasksVideoAnalysisQueuePath != "" ||
		cfg.CloudTasksChunkAnalysisQueuePath != "" || cfg.CloudTasksCoordinateQueuePath != "" {
		ctService, ctErr := cloudtasks.NewService(context.Background())
		if ctErr != nil {
			logger.Log.Error("Failed to create Cloud Tasks client; Cloud Tasks-enabled tasks will fail explicitly", zap.Error(ctErr))
		}
		queueClient = worker.NewRoutingQueueClient(redisQueueClient, ctService, worker.CloudTasksConfig{
			EnabledTypes:           cfg.CloudTasksEnabledTypes,
			QueuePath:              cfg.CloudTasksQueuePath,
			SensorQueuePath:        cfg.CloudTasksSensorQueuePath,
			SummaryQueuePath:       cfg.CloudTasksSummaryQueuePath,
			EnrichmentQueuePath:    cfg.CloudTasksEnrichmentQueuePath,
			HardSubQueuePath:       cfg.CloudTasksHardSubQueuePath,
			PrepareChunkQueuePath:  cfg.CloudTasksPrepareChunkQueuePath,
			Pass2PollQueuePath:     cfg.CloudTasksPass2PollQueuePath,
			Pass2SegmentQueuePath:  cfg.CloudTasksPass2SegmentQueuePath,
			FinalizeQueuePath:      cfg.CloudTasksFinalizeQueuePath,
			VideoAnalysisQueuePath: cfg.CloudTasksVideoAnalysisQueuePath,
			ChunkAnalysisQueuePath: cfg.CloudTasksChunkAnalysisQueuePath,
			CoordinateQueuePath:    cfg.CloudTasksCoordinateQueuePath,
			TargetURL:              cfg.CloudTasksTargetURL,
			ServiceAccount:         cfg.CloudTasksServiceAccount,
			Logger:                 logger.Log,
		})
		logger.Log.Info("Cloud Tasks routing configured",
			zap.Strings("enabled_types", cfg.CloudTasksEnabledTypes),
			zap.String("queue_path", cfg.CloudTasksQueuePath),
			zap.String("sensor_queue_path", cfg.CloudTasksSensorQueuePath),
			zap.String("summary_queue_path", cfg.CloudTasksSummaryQueuePath),
			zap.String("enrichment_queue_path", cfg.CloudTasksEnrichmentQueuePath),
			zap.String("hardsub_queue_path", cfg.CloudTasksHardSubQueuePath),
			zap.String("prepare_chunk_queue_path", cfg.CloudTasksPrepareChunkQueuePath),
			zap.String("pass2_poll_queue_path", cfg.CloudTasksPass2PollQueuePath),
			zap.String("pass2_segment_queue_path", cfg.CloudTasksPass2SegmentQueuePath),
			zap.String("finalize_queue_path", cfg.CloudTasksFinalizeQueuePath),
			zap.String("video_analysis_queue_path", cfg.CloudTasksVideoAnalysisQueuePath),
			zap.String("chunk_analysis_queue_path", cfg.CloudTasksChunkAnalysisQueuePath),
			zap.String("coordinate_queue_path", cfg.CloudTasksCoordinateQueuePath),
			zap.Bool("has_target_url", cfg.CloudTasksTargetURL != ""))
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
	w.QueueInspector = asynq.NewInspector(redisOpt)
	defer w.QueueInspector.Close()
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

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	// Previously routed merges still need the Job client after producer rollback.
	if cfg.MergeJobName != "" {
		w.MergeJobClient, err = run.NewService(ctx)
		if err != nil {
			return fmt.Errorf("create Cloud Run Jobs client: %w", err)
		}
		w.MergeJobName = cfg.MergeJobName
		w.MergeJobEnabled = cfg.MergeJobEnabled
	}

	if cfg.WorkerMode == config.WorkerModeHTTP {
		runHTTPWorker(cfg, w, quit)
		logger.Log.Info("Worker exiting")
		return nil
	}

	runAsynqWorker(cfg, redisOpt, w, queueClient, quit)
	logger.Log.Info("Worker exiting")
	return nil
}

func runHTTPWorker(cfg config.Worker, w *worker.Worker, quit <-chan os.Signal) {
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

func runAsynqWorker(cfg config.Worker, redisOpt asynq.RedisClientOpt, w *worker.Worker, queueClient worker.QueueClient, quit <-chan os.Signal) {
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
