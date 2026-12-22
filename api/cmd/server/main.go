// @title           WOD Strategist API
// @version         1.0
// @description     API for WOD Strategist application.

// @host      localhost:8088
// @BasePath  /api/v1
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	// The alpine runtime image has no zoneinfo; wod-training-load accepts any IANA zone.
	_ "time/tzdata"

	"github.com/hibiken/asynq"
	_ "github.com/wod-strategist/api/docs"
	"github.com/wod-strategist/api/internal/auth"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/openai"
	"github.com/wod-strategist/api/internal/server"
	"github.com/wod-strategist/api/internal/storage"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
)

var GitCommit = "dev"

func main() {
	cfg, err := config.InitServer()
	if err != nil {
		log.Fatalf("failed to initialize config: %v", err)
	}

	// Initialize Logger
	if err := logger.Init(cfg.AppEnv); err != nil {
		log.Fatalf("failed to initialize logger: %v", err)
	}
	defer logger.Sync()

	// Initialize Database
	dbConn, err := db.ConnectWithPool(cfg.DatabaseURL, db.PoolConfig{
		MaxOpenConns: cfg.DBMaxOpenConns,
		MaxIdleConns: cfg.DBMaxIdleConns,
	})
	if err != nil {
		logger.Log.Fatal("Failed to connect to database", zap.Error(err))
	}
	poolCtx, cancelPoolReporter := context.WithCancel(context.Background())
	defer cancelPoolReporter()
	if sqlDB, sqlErr := dbConn.DB(); sqlErr == nil {
		defer sqlDB.Close()
		db.StartPoolStatsReporter(poolCtx, sqlDB, logger.Log, "api", db.PoolStatsReportInterval)
	}

	// Initialize Redis Connection for Asynq Client
	redisAddr := cfg.RedisURL

	logger.Log.Info("Redis connection established", zap.String("redis_addr", redisAddr))

	redisOpt := asynq.RedisClientOpt{Addr: redisAddr, DB: 5} // Use DB 5 for Asynq tasks
	client := asynq.NewClient(redisOpt)
	defer client.Close()

	var queueClient controllers.QueueClient = client
	// Outstanding Cloud Tasks can still need reconciliation after rollback.
	if len(cfg.CloudTasksEnabledTypes) > 0 || cfg.CloudTasksQueuePath != "" ||
		cfg.CloudTasksSummaryQueuePath != "" || cfg.CloudTasksEnrichmentQueuePath != "" ||
		cfg.CloudTasksHardSubQueuePath != "" || cfg.CloudTasksPrepareChunkQueuePath != "" ||
		cfg.CloudTasksPass2PollQueuePath != "" || cfg.CloudTasksPass2SegmentQueuePath != "" ||
		cfg.CloudTasksFinalizeQueuePath != "" || cfg.CloudTasksVideoAnalysisQueuePath != "" ||
		cfg.CloudTasksChunkAnalysisQueuePath != "" || cfg.CloudTasksCoordinateQueuePath != "" {
		ctService, ctErr := cloudtasks.NewService(context.Background())
		if ctErr != nil {
			logger.Log.Error("Failed to create Cloud Tasks client for API; Cloud Tasks-enabled tasks will fail explicitly", zap.Error(ctErr))
		}
		queueClient = worker.NewRoutingQueueClient(client, ctService, worker.CloudTasksConfig{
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
		logger.Log.Info("Cloud Tasks routing configured for API",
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

	// Initialize Storage Client
	storageClient, err := storage.NewClient(context.Background(), cfg.GCSBucketName)
	if err != nil {
		logger.Log.Fatal("Failed to create storage client", zap.Error(err))
	}

	// Initialize optional OpenAI (primary) and Gemini (fallback) clients for image & text parsing.
	// If neither key is set, endpoints fall back to deterministic handling or 503.
	var geminiImageFallback openai.ImageParser
	var geminiTextFallback openai.TextParser
	if cfg.GeminiAPIKey != "" {
		geminiClient, geminiErr := gemini.NewClientWithOptions(context.Background(), logger.Log, gemini.Options{
			APIKey:          cfg.GeminiAPIKey,
			Model:           gemini.DefaultLightModel,
			IncludeThoughts: cfg.GeminiIncludeThoughts,
		})
		if geminiErr != nil {
			logger.Log.Warn("Failed to create Gemini client for image/text parsing", zap.Error(geminiErr))
		} else {
			geminiImageFallback = geminiClient
			geminiTextFallback = geminiClient
			logger.Log.Info("Gemini image/text parser initialized (" + gemini.DefaultLightModel + ")")
		}
	}

	var openaiClient *openai.Client
	if cfg.OpenAIAPIKey != "" {
		oc, openaiErr := openai.NewClient(logger.Log, openai.Options{
			APIKey:          cfg.OpenAIAPIKey,
			DefaultModel:    cfg.OpenAIDefaultModel,
			ReasoningModel:  cfg.OpenAIReasoningModel,
			ReasoningEffort: cfg.OpenAIReasoningEffort,
		})
		if openaiErr != nil {
			logger.Log.Warn("Failed to create OpenAI client for image/text parsing", zap.Error(openaiErr))
		} else {
			openaiClient = oc
			logger.Log.Info("OpenAI image/text parser initialized",
				zap.String("default_model", openaiClient.DefaultModel()),
				zap.String("reasoning_model", openaiClient.ReasoningModel()))
		}
	}

	preferOpenAI := strings.EqualFold(cfg.PreferredClient, config.PreferredClientOpenAI)
	imageParser := openai.NewRoutedImageParser(openaiClient, geminiImageFallback, preferOpenAI, logger.Log)
	textParser := openai.NewRoutedTextParser(openaiClient, true, geminiTextFallback, preferOpenAI, logger.Log)

	if dbConn == nil {
		logger.Log.Fatal("Database connection is required")
	}
	if client == nil {
		logger.Log.Fatal("Queue client is required")
	}
	if storageClient == nil {
		logger.Log.Fatal("Storage client is required")
	}

	handlers, err := controllers.New(controllers.Config{
		DB:                      dbConn,
		QueueClient:             queueClient,
		AnalysisResults:         controllers.NewGormAnalysisResultRepository(dbConn),
		Profiles:                controllers.NewGormProfileRepository(dbConn),
		HighlightResults:        controllers.NewGormHighlightResultRepository(dbConn),
		StorageClient:           storageClient,
		ImageParser:             imageParser,
		TextParser:              textParser,
		BucketName:              cfg.GCSBucketName,
		GitCommit:               GitCommit,
		EnableChunkReanalysis:   cfg.ChunkReanalysisEnabled,
		EnableSessionReanalysis: cfg.SessionReanalysisEnabled,
		RecognitionReviewModel:  cfg.GeminiModel,
		EnableAgenticHighlights: cfg.AgenticHighlightsEnabled,

		SessionReanalysisDailyQuota: cfg.SessionReanalysisDailyQuota,
	})
	if err != nil {
		logger.Log.Fatal("Failed to create controller", zap.Error(err))
	}

	// Initialize Auth Service
	authSvc := auth.NewService(dbConn, []byte(cfg.JWTSigningSecret))
	authHandlers := controllers.NewAuthController(authSvc, dbConn, controllers.CookieConfig{
		Domain: cfg.CookieDomain,
		Secure: cfg.CookieSecure,
		MaxAge: 30 * 24 * 60 * 60, // 30 days, matching auth.TokenTTL
	})

	// Setup Router
	r, err := server.SetupRouter(cfg.AppEnv, cfg.DevAllowedOrigins, handlers, authHandlers, authSvc)
	if err != nil {
		logger.Log.Fatal("Failed to setup router", zap.Error(err))
	}
	port := cfg.Port

	srv := &http.Server{
		Addr:    ":" + port,
		Handler: r,
	}

	// Initializing the server in a goroutine so that
	// it won't block the graceful shutdown handling below
	go func() {
		logger.Log.Info("Starting server", zap.String("port", port))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Log.Fatal("listen: %s\n", zap.Error(err))
		}
	}()

	// Wait for interrupt signal to gracefully shutdown the server with
	// a timeout of 5 seconds.
	quit := make(chan os.Signal, 1)
	// kill (no param) default send syscall.SIGTERM
	// kill -2 is syscall.SIGINT
	// kill -9 is syscall.SIGKILL but can't be caught, so don't need to add it
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	logger.Log.Info("Shutting down server...")

	// The context is used to inform the server it has 5 seconds to finish
	// the request it is currently handling
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Log.Fatal("Server forced to shutdown:", zap.Error(err))
	}

	logger.Log.Info("Server exiting")
}
