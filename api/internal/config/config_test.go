package config_test

import (
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
)

func setEnv(name string, value string) {
	original, wasSet := os.LookupEnv(name)
	DeferCleanup(func() {
		if !wasSet {
			_ = os.Unsetenv(name)
			return
		}
		_ = os.Setenv(name, original)
	})

	Expect(os.Setenv(name, value)).To(Succeed())
}

const requiredCloudTaskTypes = "activity:review,sensor:telemetry,analysis:summary,analysis:enrichment,hardsub:generate,injury:analysis,media:prepare_chunk,media:prepare_analysis,video:pass2_poll,video:pass2_segment,video:finalize,video:analysis,chunk:analysis-with-session,media:coordinate"

const cloudQueuePrefix = "projects/p/locations/l/queues/"

func setCloudTasksEnv() {
	setEnv("CLOUD_TASKS_ENABLED_TYPES", requiredCloudTaskTypes)
	setEnv("CLOUD_TASKS_QUEUE_PATH", cloudQueuePrefix+"review")
	setEnv("CLOUD_TASKS_SENSOR_QUEUE_PATH", cloudQueuePrefix+"sensor")
	setEnv("CLOUD_TASKS_SUMMARY_QUEUE_PATH", cloudQueuePrefix+"summary")
	setEnv("CLOUD_TASKS_ENRICHMENT_QUEUE_PATH", cloudQueuePrefix+"enrichment")
	setEnv("CLOUD_TASKS_HARDSUB_QUEUE_PATH", cloudQueuePrefix+"hardsub")
	setEnv("CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH", cloudQueuePrefix+"injury")
	setEnv("CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH", cloudQueuePrefix+"prepare-chunk")
	setEnv("CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH", cloudQueuePrefix+"prepare-analysis")
	setEnv("CLOUD_TASKS_PASS2_POLL_QUEUE_PATH", cloudQueuePrefix+"pass2-poll")
	setEnv("CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH", cloudQueuePrefix+"pass2-segment")
	setEnv("CLOUD_TASKS_FINALIZE_QUEUE_PATH", cloudQueuePrefix+"finalize")
	setEnv("CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH", cloudQueuePrefix+"video-analysis")
	setEnv("CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH", cloudQueuePrefix+"chunk-analysis")
	setEnv("CLOUD_TASKS_COORDINATE_QUEUE_PATH", cloudQueuePrefix+"media-coordinate")
	setEnv("CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH", "")
	setEnv("CLOUD_TASKS_TARGET_URL", "https://worker-http.run.app/tasks")
	setEnv("CLOUD_TASKS_SERVICE_ACCOUNT", "run-sa@my-proj.iam.gserviceaccount.com")
}

var _ = Describe("InitServer", func() {
	BeforeEach(func() {
		setEnv("DATABASE_URL", "postgresql://user:pass@localhost:5432/wod_dev?sslmode=disable")
		setCloudTasksEnv()
		setEnv("GCS_BUCKET_NAME", "uploads-bucket")
		setEnv("JWT_SIGNING_SECRET", "test-jwt-siging-secret")
	})

	It("snapshots the deep-analysis model for manual recognition diagnoses", func() {
		setEnv("GEMINI_MODEL", "")
		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GeminiModel).To(Equal(gemini.ModelCarbon4))

		setEnv("GEMINI_MODEL", "  gemini-4-hydrogen  ")
		cfg, err = config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GeminiModel).To(Equal(gemini.ModelHydrogen4))
	})

	It("keeps Agentic highlights disabled by default and enables only an explicit true value", func() {
		setEnv("ENABLE_AGENTIC_HIGHLIGHTS", "")
		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.AgenticHighlightsEnabled).To(BeFalse())
		setEnv("ENABLE_AGENTIC_HIGHLIGHTS", "true")
		cfg, err = config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.AgenticHighlightsEnabled).To(BeTrue())
	})
	It("keeps GEMINI_INCLUDE_THOUGHTS disabled by default and enables an explicit true value", func() {
		setEnv("GEMINI_INCLUDE_THOUGHTS", "")
		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GeminiIncludeThoughts).To(BeFalse())
		setEnv("GEMINI_INCLUDE_THOUGHTS", "TrUe")
		cfg, err = config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GeminiIncludeThoughts).To(BeTrue())
	})
	It("returns config with the default port when PORT is unset", func() {
		setEnv("PORT", "")

		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DatabaseURL).To(Equal("postgresql://user:pass@localhost:5432/wod_dev?sslmode=disable"))
		Expect(cfg.GCSBucketName).To(Equal("uploads-bucket"))
		Expect(cfg.Port).To(Equal("8080"))
		Expect(cfg.DevAllowedOrigins).To(ContainElements("http://localhost:3000", "http://127.0.0.1:3000"))
	})

	It("uses an explicit port", func() {
		setEnv("PORT", "9090")

		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Port).To(Equal("9090"))
	})

	It("keeps chunk re-analysis disabled unless explicitly enabled", func() {
		setEnv("ENABLE_CHUNK_REANALYSIS", "")

		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.ChunkReanalysisEnabled).To(BeFalse())
	})

	It("enables chunk re-analysis from an explicit true value", func() {
		setEnv("ENABLE_CHUNK_REANALYSIS", "TrUe")

		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.ChunkReanalysisEnabled).To(BeTrue())
	})

	It("keeps session re-analysis disabled unless explicitly enabled", func() {
		setEnv("ENABLE_SESSION_REANALYSIS", "")

		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.SessionReanalysisEnabled).To(BeFalse())
	})

	It("enables session re-analysis from an explicit true value", func() {
		setEnv("ENABLE_SESSION_REANALYSIS", "TrUe")

		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.SessionReanalysisEnabled).To(BeTrue())
	})

	It("leaves the session re-analysis quota to the controller default when unset and parses an explicit value", func() {
		setEnv("SESSION_REANALYSIS_DAILY_QUOTA", "")
		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.SessionReanalysisDailyQuota).To(BeZero())

		setEnv("SESSION_REANALYSIS_DAILY_QUOTA", " 7 ")
		cfg, err = config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.SessionReanalysisDailyQuota).To(Equal(int64(7)))
	})

	DescribeTable("rejects an invalid session re-analysis quota at startup",
		func(value string) {
			setEnv("SESSION_REANALYSIS_DAILY_QUOTA", value)
			_, err := config.InitServer()
			Expect(err).To(MatchError(ContainSubstring("SESSION_REANALYSIS_DAILY_QUOTA must be a positive integer")))
		},
		Entry("non-numeric", "20x"),
		Entry("zero", "0"),
		Entry("negative", "-3"),
	)

	It("defaults server DB_MAX_OPEN_CONNS to 6 and DB_MAX_IDLE_CONNS to 2 and accepts explicit positive integers", func() {
		setEnv("DB_MAX_OPEN_CONNS", "")
		setEnv("DB_MAX_IDLE_CONNS", "")
		cfg, err := config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DBMaxOpenConns).To(Equal(db.DefaultServerMaxOpenConns))
		Expect(cfg.DBMaxIdleConns).To(Equal(db.DefaultMaxIdleConns))

		setEnv("DB_MAX_OPEN_CONNS", " 14 ")
		setEnv("DB_MAX_IDLE_CONNS", " 4 ")
		cfg, err = config.InitServer()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DBMaxOpenConns).To(Equal(14))
		Expect(cfg.DBMaxIdleConns).To(Equal(4))
	})

	DescribeTable("rejects invalid server DB pool values at startup",
		func(envName, value string) {
			setEnv(envName, value)
			_, err := config.InitServer()
			Expect(err).To(MatchError(ContainSubstring(envName + " must be a positive integer")))
		},
		Entry("non-numeric open", "DB_MAX_OPEN_CONNS", "abc"),
		Entry("zero open", "DB_MAX_OPEN_CONNS", "0"),
		Entry("negative open", "DB_MAX_OPEN_CONNS", "-1"),
		Entry("non-numeric idle", "DB_MAX_IDLE_CONNS", "abc"),
		Entry("zero idle", "DB_MAX_IDLE_CONNS", "0"),
		Entry("negative idle", "DB_MAX_IDLE_CONNS", "-1"),
	)

	It("returns an error listing all missing required variables", func() {
		setEnv("DATABASE_URL", "")
		setEnv("GCS_BUCKET_NAME", "")
		setEnv("JWT_SIGNING_SECRET", "")

		_, err := config.InitServer()
		Expect(err).To(MatchError("missing required environment variables: DATABASE_URL, GCS_BUCKET_NAME, JWT_SIGNING_SECRET"))
	})

	Context("value validation", func() {
		It("rejects a non-numeric PORT", func() {
			setEnv("PORT", "banana")

			_, err := config.InitServer()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("PORT must be a number"))
		})

		It("rejects PORT 0", func() {
			setEnv("PORT", "0")

			_, err := config.InitServer()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("PORT must be between 1 and 65535"))
		})

		It("rejects PORT above 65535", func() {
			setEnv("PORT", "70000")

			_, err := config.InitServer()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("PORT must be between 1 and 65535"))
		})

		It("rejects a DATABASE_URL without postgres prefix", func() {
			setEnv("DATABASE_URL", "mysql://localhost/db")

			_, err := config.InitServer()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DATABASE_URL must start with postgres:// or postgresql://"))
		})

		It("accepts DATABASE_URL with postgres:// prefix", func() {
			setEnv("DATABASE_URL", "postgres://user:pass@localhost:5432/db")

			cfg, err := config.InitServer()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.DatabaseURL).To(Equal("postgres://user:pass@localhost:5432/db"))
		})

		It("collects multiple validation errors", func() {
			setEnv("PORT", "abc")
			setEnv("DATABASE_URL", "mysql://localhost/db")

			_, err := config.InitServer()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("PORT must be a number"))
			Expect(err.Error()).To(ContainSubstring("DATABASE_URL must start with"))
		})
	})

	Context("AppEnv", func() {
		It("defaults to production when APP_ENV is unset", func() {
			setEnv("APP_ENV", "")

			cfg, err := config.InitServer()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.AppEnv).To(Equal("production"))
		})

		It("uses the value of APP_ENV when set", func() {
			setEnv("APP_ENV", "development")

			cfg, err := config.InitServer()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.AppEnv).To(Equal("development"))
		})

		It("parses explicit development CORS origins", func() {
			setEnv("DEV_ALLOWED_ORIGINS", "http://localhost:3000, https://qa.example.com ")

			cfg, err := config.InitServer()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.DevAllowedOrigins).To(Equal([]string{"http://localhost:3000", "https://qa.example.com"}))
		})
	})

	Context("CloudTasks", func() {
		It("requires the 14 core tasks and accepts optional manual chunk reanalysis", func() {
			cfg, err := config.InitServer()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.CloudTasksEnabledTypes).To(HaveLen(14))
			Expect(cfg.CloudTasksQueuePaths).To(HaveLen(14))

			setEnv("CLOUD_TASKS_ENABLED_TYPES", requiredCloudTaskTypes+",chunk:debug-reanalysis")
			setEnv("CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH", cloudQueuePrefix+"chunk-debug")
			cfg, err = config.InitServer()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.CloudTasksEnabledTypes).To(HaveLen(15))
			Expect(cfg.CloudTasksQueuePaths[config.CloudTasksTaskChunkDebugReanalysis]).To(Equal(cloudQueuePrefix + "chunk-debug"))
		})

		DescribeTable("checks producer settings before accepting uploads", func(missing string) {
			setEnv("CLOUD_TASKS_ENABLED_TYPES", requiredCloudTaskTypes+",chunk:debug-reanalysis")
			setEnv("CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH", cloudQueuePrefix+"chunk-debug")
			setEnv(missing, "")
			_, err := config.InitServer()
			Expect(err).To(MatchError(ContainSubstring(missing)))
		},
			Entry("activity queue", "CLOUD_TASKS_QUEUE_PATH"),
			Entry("summary queue", "CLOUD_TASKS_SUMMARY_QUEUE_PATH"),
			Entry("enrichment queue", "CLOUD_TASKS_ENRICHMENT_QUEUE_PATH"),
			Entry("hard-sub queue", "CLOUD_TASKS_HARDSUB_QUEUE_PATH"),
			Entry("injury analysis queue", "CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH"),
			Entry("chunk preparation queue", "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH"),
			Entry("analysis preparation queue", "CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH"),
			Entry("Pass 2 poll queue", "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH"),
			Entry("Pass 2 segment queue", "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH"),
			Entry("video finalization queue", "CLOUD_TASKS_FINALIZE_QUEUE_PATH"),
			Entry("recording analysis queue", "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH"),
			Entry("chunk analysis queue", "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH"),
			Entry("chunk debug reanalysis queue", "CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH"),
			Entry("coordinate queue", "CLOUD_TASKS_COORDINATE_QUEUE_PATH"),
			Entry("OIDC service account", "CLOUD_TASKS_SERVICE_ACCOUNT"),
			Entry("target URL", "CLOUD_TASKS_TARGET_URL"),
		)

		DescribeTable("rejects shared queues even when optional chunk reanalysis is paused", func(first, second string) {
			setEnv(first, cloudQueuePrefix+"shared")
			setEnv(second, cloudQueuePrefix+"shared")
			_, err := config.InitServer()
			Expect(err).To(MatchError(ContainSubstring("must use a separate queue")))
		},
			Entry("activity review and sensor", "CLOUD_TASKS_QUEUE_PATH", "CLOUD_TASKS_SENSOR_QUEUE_PATH"),
			Entry("summary and enrichment", "CLOUD_TASKS_SUMMARY_QUEUE_PATH", "CLOUD_TASKS_ENRICHMENT_QUEUE_PATH"),
			Entry("chunk preparation and poll", "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH", "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH"),
			Entry("poll and segment", "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH", "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH"),
			Entry("poll and finalizer", "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH", "CLOUD_TASKS_FINALIZE_QUEUE_PATH"),
			Entry("finalizer and analysis", "CLOUD_TASKS_FINALIZE_QUEUE_PATH", "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH"),
			Entry("chunk preparation and analysis", "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH", "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH"),
			Entry("chunk analysis and coordinate", "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH", "CLOUD_TASKS_COORDINATE_QUEUE_PATH"),
			Entry("prepare chunk and prepare analysis", "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH", "CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH"),
			Entry("hardsub and injury analysis", "CLOUD_TASKS_HARDSUB_QUEUE_PATH", "CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH"),
			Entry("chunk analysis and chunk debug reanalysis", "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH", "CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH"),
		)

		DescribeTable("rejects invalid Cloud Tasks settings", func(name, value string) {
			setEnv(name, value)
			_, err := config.InitServer()
			Expect(err).To(MatchError(ContainSubstring(name)))
		},
			Entry("empty list", "CLOUD_TASKS_ENABLED_TYPES", ""),
			Entry("disabled", "CLOUD_TASKS_ENABLED_TYPES", "none"),
			Entry("partial list", "CLOUD_TASKS_ENABLED_TYPES", "activity:review"),
			Entry("unknown type", "CLOUD_TASKS_ENABLED_TYPES", requiredCloudTaskTypes+",video:segment"),
			Entry("malformed queue", "CLOUD_TASKS_QUEUE_PATH", "bad"),
			Entry("malformed optional queue", "CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH", "bad"),
			Entry("malformed URL", "CLOUD_TASKS_TARGET_URL", "/tasks"),
		)
	})
})

var _ = Describe("InitWorker", func() {
	BeforeEach(func() {
		setEnv("WORKER_MODE", "")
		setEnv("MERGE_JOB_NAME", "projects/p/locations/l/jobs/media-merge")
		setEnv("MERGE_JOB_ENABLED", "true")
		setEnv("PREPARE_ANALYSIS_JOB_NAME", "projects/p/locations/l/jobs/media-prepare-analysis")
		setEnv("PREPARE_ANALYSIS_JOB_ENABLED", "true")
		setEnv("DATABASE_URL", "postgresql://user:pass@localhost:5432/wod_dev?sslmode=disable")
		setCloudTasksEnv()
		setEnv("GCS_BUCKET_NAME", "uploads-bucket")
		setEnv("GEMINI_API_KEY", "gemini-key")
		setEnv("GEMINI_WARMUP_PASS2_FPS", "")
	})

	It("returns the validated worker config", func() {
		cfg, err := config.InitWorker()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DatabaseURL).To(Equal("postgresql://user:pass@localhost:5432/wod_dev?sslmode=disable"))
		Expect(cfg.GCSBucketName).To(Equal("uploads-bucket"))
		Expect(cfg.GeminiAPIKey).To(Equal("gemini-key"))
		Expect(cfg.MergeJobName).To(Equal("projects/p/locations/l/jobs/media-merge"))
		Expect(cfg.PrepareAnalysisJobName).To(Equal("projects/p/locations/l/jobs/media-prepare-analysis"))
	})

	It("returns an error when a required worker variable is missing", func() {
		setEnv("GEMINI_API_KEY", "")

		_, err := config.InitWorker()
		Expect(err).To(MatchError("missing required environment variables: GEMINI_API_KEY"))
	})

	Context("Cloud Run merge Job", func() {
		BeforeEach(func() {
			setEnv("WORKER_MODE", " merge_job ")
			setEnv("MERGE_RUN_ID", "23")
			setEnv("MERGE_DISPATCH_VERSION", "4")
			setEnv("DB_MAX_OPEN_CONNS", "")
			setEnv("DB_MAX_IDLE_CONNS", "")
			setEnv("GEMINI_API_KEY", "")
		})

		It("only configures the reserved merge with a single DB connection", func() {
			setEnv("PORT", "unused")
			setEnv("CLOUD_TASKS_ENABLED_TYPES", "invalid")
			setEnv("OPENAI_API_KEY", "unused")
			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.WorkerMode).To(Equal(config.WorkerModeMergeJob))
			Expect(cfg.MergeRunID).To(Equal(uint(23)))
			Expect(cfg.MergeDispatchVersion).To(Equal(int64(4)))
			Expect(cfg.DBMaxOpenConns).To(Equal(1))
			Expect(cfg.DBMaxIdleConns).To(Equal(1))
			Expect(cfg.GCSBucketName).To(Equal("uploads-bucket"))
			Expect(cfg.OpenAIAPIKey).To(BeEmpty())
			Expect(cfg.CloudTasksEnabledTypes).To(BeEmpty())
		})

		DescribeTable("rejects invalid merge inputs before opening the DB", func(name, value string) {
			setEnv(name, value)
			_, err := config.InitWorker()
			Expect(err).To(MatchError(ContainSubstring(name)))
		},
			Entry("missing run", "MERGE_RUN_ID", ""),
			Entry("nonpositive run", "MERGE_RUN_ID", "0"),
			Entry("invalid run", "MERGE_RUN_ID", "abc"),
			Entry("missing version", "MERGE_DISPATCH_VERSION", ""),
			Entry("negative version", "MERGE_DISPATCH_VERSION", "-1"),
			Entry("overflowed version", "MERGE_DISPATCH_VERSION", "9223372036854775808"),
			Entry("missing bucket", "GCS_BUCKET_NAME", ""),
			Entry("missing DB", "DATABASE_URL", ""),
			Entry("invalid DB", "DATABASE_URL", "sqlite:///tmp/wod"),
			Entry("excess connections", "DB_MAX_OPEN_CONNS", "2"),
			Entry("invalid idle limit", "DB_MAX_IDLE_CONNS", "0"),
		)
	})

	Context("Cloud Run prepare_analysis Job", func() {
		BeforeEach(func() {
			setEnv("WORKER_MODE", " prepare_analysis_job ")
			setEnv("PREPARE_ANALYSIS_RUN_ID", "23")
			setEnv("PREPARE_ANALYSIS_PREP_ID", "45")
			setEnv("PREPARE_ANALYSIS_DISPATCH_VERSION", "0")
			setEnv("DB_MAX_OPEN_CONNS", "")
			setEnv("DB_MAX_IDLE_CONNS", "")
			setEnv("GEMINI_API_KEY", "")
		})

		It("accepts dispatch_version 0 and configures a single DB connection", func() {
			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.WorkerMode).To(Equal(config.WorkerModePrepareAnalysisJob))
			Expect(cfg.PrepareAnalysisRunID).To(Equal(uint(23)))
			Expect(cfg.PrepareAnalysisPrepID).To(Equal(uint(45)))
			Expect(cfg.PrepareAnalysisDispatchVersion).To(Equal(int64(0)))
			Expect(cfg.DBMaxOpenConns).To(Equal(1))
			Expect(cfg.DBMaxIdleConns).To(Equal(1))
		})

		DescribeTable("rejects invalid prepare_analysis Job inputs", func(name, value string) {
			setEnv(name, value)
			_, err := config.InitWorker()
			Expect(err).To(MatchError(ContainSubstring(name)))
		},
			Entry("missing run", "PREPARE_ANALYSIS_RUN_ID", ""),
			Entry("nonpositive run", "PREPARE_ANALYSIS_RUN_ID", "0"),
			Entry("missing prep", "PREPARE_ANALYSIS_PREP_ID", ""),
			Entry("nonpositive prep", "PREPARE_ANALYSIS_PREP_ID", "0"),
			Entry("missing version", "PREPARE_ANALYSIS_DISPATCH_VERSION", ""),
			Entry("negative version", "PREPARE_ANALYSIS_DISPATCH_VERSION", "-1"),
			Entry("excess connections", "DB_MAX_OPEN_CONNS", "2"),
			Entry("invalid idle limit", "DB_MAX_IDLE_CONNS", "0"),
		)
	})

	DescribeTable("requires both media jobs for the HTTP worker", func(key, value string) {
		setEnv(key, value)
		_, err := config.InitWorker()
		Expect(err).To(MatchError(ContainSubstring(key)))
	},
		Entry("missing merge job", "MERGE_JOB_NAME", ""),
		Entry("merge job with query", "MERGE_JOB_NAME", "projects/p/locations/l/jobs/merge?invalid"),
		Entry("merge disabled", "MERGE_JOB_ENABLED", "false"),
		Entry("invalid merge flag", "MERGE_JOB_ENABLED", "yes"),
		Entry("missing prepare job", "PREPARE_ANALYSIS_JOB_NAME", ""),
		Entry("wrong resource type", "PREPARE_ANALYSIS_JOB_NAME", "projects/p/locations/l/queues/prepare"),
		Entry("prepare disabled", "PREPARE_ANALYSIS_JOB_ENABLED", "false"),
		Entry("invalid prepare flag", "PREPARE_ANALYSIS_JOB_ENABLED", "yes"),
	)

	Context("value validation", func() {
		It("rejects an invalid DATABASE_URL", func() {
			setEnv("DATABASE_URL", "sqlite:///tmp/test.db")

			_, err := config.InitWorker()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DATABASE_URL must start with postgres:// or postgresql://"))
		})
	})

	Context("AppEnv", func() {
		It("defaults to production", func() {
			setEnv("APP_ENV", "")

			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.AppEnv).To(Equal("production"))
		})
	})

	Context("GeminiModel and ThinkingConfig", func() {
		It("defaults to ModelCarbon4, HIGH thinking level, and LOW chunk thinking level", func() {
			setEnv("GEMINI_MODEL", "")
			setEnv("GEMINI_THINKING_LEVEL", "")
			setEnv("GEMINI_THINKING_CHUNK", "")
			setEnv("GEMINI_INCLUDE_THOUGHTS", "")

			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.GeminiModel).To(Equal(gemini.ModelCarbon4))
			Expect(cfg.GeminiThinkingLevel).To(Equal("HIGH"))
			Expect(cfg.GeminiThinkingChunk).To(Equal("LOW"))
			Expect(cfg.GeminiIncludeThoughts).To(BeFalse())

			setEnv("GEMINI_INCLUDE_THOUGHTS", "true")
			cfgWithThoughts, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgWithThoughts.GeminiIncludeThoughts).To(BeTrue())
		})

		It("defaults GEMINI_BATCH_ENABLED to false and accepts true", func() {
			setEnv("GEMINI_BATCH_ENABLED", "")
			setEnv("GEMINI_BATCH_ENABLED_TASKS", "")
			setEnv("GEMINI_BATCH_TIMEOUT", "")

			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.GeminiBatchEnabled).To(BeFalse())
			Expect(cfg.GeminiBatchEnabledTasks).To(Equal([]string{
				config.GeminiBatchTaskVideoSegment,
				config.GeminiBatchTaskActivityReview,
			}))
			Expect(cfg.GeminiBatchTimeout).To(Equal(20 * time.Minute))

			setEnv("GEMINI_BATCH_ENABLED", "true")
			cfgEnabled, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgEnabled.GeminiBatchEnabled).To(BeTrue())
		})

		It("parses GEMINI_BATCH_ENABLED_TASKS subsets, normalization, and none", func() {
			setEnv("GEMINI_BATCH_ENABLED_TASKS", "video:segment")
			cfgSegOnly, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgSegOnly.GeminiBatchEnabledTasks).To(Equal([]string{config.GeminiBatchTaskVideoSegment}))

			setEnv("GEMINI_BATCH_ENABLED_TASKS", "activity:review")
			cfgActOnly, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgActOnly.GeminiBatchEnabledTasks).To(Equal([]string{config.GeminiBatchTaskActivityReview}))

			setEnv("GEMINI_BATCH_ENABLED_TASKS", " VIDEO:SEGMENT , activity:review , video:segment ")
			cfgBoth, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgBoth.GeminiBatchEnabledTasks).To(Equal([]string{
				config.GeminiBatchTaskVideoSegment,
				config.GeminiBatchTaskActivityReview,
			}))

			setEnv("GEMINI_BATCH_ENABLED_TASKS", "none")
			cfgNone, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgNone.GeminiBatchEnabledTasks).To(Equal([]string{}))
		})

		It("rejects invalid GEMINI_BATCH_ENABLED_TASKS values", func() {
			for _, invalid := range []string{"chunk:analysis", "none,video:segment", ","} {
				setEnv("GEMINI_BATCH_ENABLED_TASKS", invalid)
				_, err := config.InitWorker()
				Expect(err).To(HaveOccurred(), "expected error for %q", invalid)
			}
		})

		It("parses valid GEMINI_BATCH_TIMEOUT values and rejects out-of-range or invalid durations", func() {
			setEnv("GEMINI_BATCH_TIMEOUT", "10m")
			cfg10m, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg10m.GeminiBatchTimeout).To(Equal(10 * time.Minute))

			setEnv("GEMINI_BATCH_TIMEOUT", "90s")
			cfg90s, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg90s.GeminiBatchTimeout).To(Equal(90 * time.Second))

			for _, invalid := range []string{"0s", "-5m", "25h", "invalid"} {
				setEnv("GEMINI_BATCH_TIMEOUT", invalid)
				_, err := config.InitWorker()
				Expect(err).To(HaveOccurred(), "expected error for %q", invalid)
			}
		})

		It("accepts custom model, thinking level, and chunk thinking level", func() {
			setEnv("GEMINI_MODEL", "gemini-4-hydrogen")
			setEnv("GEMINI_THINKING_LEVEL", "MEDIUM")
			setEnv("GEMINI_THINKING_CHUNK", "MEDIUM")

			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.GeminiModel).To(Equal(gemini.ModelHydrogen4))
			Expect(cfg.GeminiThinkingLevel).To(Equal("MEDIUM"))
			Expect(cfg.GeminiThinkingChunk).To(Equal("MEDIUM"))
		})

		It("rejects unsupported MINIMAL thinking level", func() {
			setEnv("GEMINI_THINKING_CHUNK", "MINIMAL")
			_, err := config.InitWorker()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be one of HIGH, MEDIUM, LOW"))
		})

		It("rejects invalid thinking level strings", func() {
			setEnv("GEMINI_THINKING_LEVEL", "SUPER_HIGH")
			_, err := config.InitWorker()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be one of HIGH, MEDIUM, LOW"))
		})

		It("defaults GEMINI_THINKING_ACTIVITY_REVIEW to LOW and accepts MEDIUM or HIGH while rejecting invalid levels", func() {
			setEnv("GEMINI_THINKING_ACTIVITY_REVIEW", "")
			cfgDefault, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgDefault.GeminiThinkingActivityReview).To(Equal("LOW"))

			setEnv("GEMINI_THINKING_ACTIVITY_REVIEW", " medium ")
			cfgMedium, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgMedium.GeminiThinkingActivityReview).To(Equal("MEDIUM"))

			setEnv("GEMINI_THINKING_ACTIVITY_REVIEW", "HIGH")
			cfgHigh, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgHigh.GeminiThinkingActivityReview).To(Equal("HIGH"))

			setEnv("GEMINI_THINKING_ACTIVITY_REVIEW", "MINIMAL")
			_, err = config.InitWorker()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be one of HIGH, MEDIUM, LOW"))

			setEnv("GEMINI_THINKING_ACTIVITY_REVIEW", "ULTRA")
			_, err = config.InitWorker()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("GEMINI_THINKING_ACTIVITY_REVIEW"))
			Expect(err.Error()).To(ContainSubstring("must be one of HIGH, MEDIUM, LOW"))
		})

		It("defaults GEMINI_CHUNK_FPS to 2.0, accepts [1, 24], and treats 0 as omit-FPS", func() {
			setEnv("GEMINI_CHUNK_FPS", "")
			cfgDefault, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgDefault.GeminiChunkFPS).To(Equal(2.0))

			setEnv("GEMINI_CHUNK_FPS", " 3.5 ")
			cfgCustom, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgCustom.GeminiChunkFPS).To(Equal(3.5))

			setEnv("GEMINI_CHUNK_FPS", "0")
			cfgOmit, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgOmit.GeminiChunkFPS).To(Equal(0.0))
		})

		DescribeTable("rejects invalid GEMINI_CHUNK_FPS values at startup",
			func(value string) {
				setEnv("GEMINI_CHUNK_FPS", value)
				_, err := config.InitWorker()
				Expect(err).To(MatchError(ContainSubstring("GEMINI_CHUNK_FPS must be 0 or between 1 and 24")))
			},
			Entry("negative", "-1"),
			Entry("negative zero", "-0"),
			Entry("below 1", "0.5"),
			Entry("above 24", "25"),
			Entry("non-numeric", "bad"),
			Entry("NaN", "NaN"),
			Entry("Inf", "Inf"),
		)

		It("defaults GEMINI_WARMUP_PASS2_FPS to 2.0 and accepts configured values within [1, 24]", func() {
			setEnv("GEMINI_WARMUP_PASS2_FPS", "")
			cfgDefault, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgDefault.GeminiWarmupPass2FPS).To(Equal(2.0))

			setEnv("GEMINI_WARMUP_PASS2_FPS", "1")
			cfgOne, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgOne.GeminiWarmupPass2FPS).To(Equal(1.0))

			setEnv("GEMINI_WARMUP_PASS2_FPS", " 3.5 ")
			cfgCustom, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgCustom.GeminiWarmupPass2FPS).To(Equal(3.5))
		})

		DescribeTable("rejects invalid GEMINI_WARMUP_PASS2_FPS values at startup",
			func(value string) {
				setEnv("GEMINI_WARMUP_PASS2_FPS", value)
				_, err := config.InitWorker()
				Expect(err).To(MatchError(ContainSubstring("GEMINI_WARMUP_PASS2_FPS must be between 1 and 24")))
			},
			Entry("zero", "0"),
			Entry("negative", "-1"),
			Entry("below 1", "0.5"),
			Entry("above 24", "25"),
			Entry("non-numeric", "bad"),
			Entry("NaN", "NaN"),
		)

		It("defaults DB_MAX_OPEN_CONNS to 6, and DB_MAX_IDLE_CONNS to 2", func() {
			setEnv("DB_MAX_OPEN_CONNS", "")
			setEnv("DB_MAX_IDLE_CONNS", "")
			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.DBMaxOpenConns).To(Equal(db.DefaultWorkerMaxOpenConns))
			Expect(cfg.DBMaxIdleConns).To(Equal(db.DefaultMaxIdleConns))

			setEnv("DB_MAX_OPEN_CONNS", " 8 ")
			setEnv("DB_MAX_IDLE_CONNS", " 3 ")
			cfgCustom, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgCustom.DBMaxOpenConns).To(Equal(8))
			Expect(cfgCustom.DBMaxIdleConns).To(Equal(3))
		})

		DescribeTable("rejects invalid worker DB pool values at startup",
			func(envName, value string) {
				setEnv(envName, value)
				_, err := config.InitWorker()
				Expect(err).To(MatchError(ContainSubstring(envName + " must be a positive integer")))
			},
			Entry("zero db pool", "DB_MAX_OPEN_CONNS", "0"),
			Entry("negative db pool", "DB_MAX_OPEN_CONNS", "-4"),
			Entry("zero db idle pool", "DB_MAX_IDLE_CONNS", "0"),
			Entry("negative db idle pool", "DB_MAX_IDLE_CONNS", "-2"),
		)

		It("defaults OpenAI models and reasoning effort and honors overrides while rejecting none", func() {
			setEnv("OPENAI_API_KEY", "")
			setEnv("OPENAI_DEFAULT_MODEL", "")
			setEnv("OPENAI_REASONING_MODEL", "")
			setEnv("OPENAI_REASONING_EFFORT", "")
			setEnv("PREFERRED_CLIENT", "")
			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.OpenAIDefaultModel).To(Equal("gpt-6-luna"))
			Expect(cfg.OpenAIReasoningModel).To(Equal("gpt-6.3-astra"))
			Expect(cfg.OpenAIReasoningEffort).To(Equal("medium"))
			Expect(cfg.PreferredClient).To(Equal("gemini"))

			setEnv("OPENAI_API_KEY", "sk-override")
			setEnv("OPENAI_DEFAULT_MODEL", "gpt-6.2-sol")
			setEnv("OPENAI_REASONING_MODEL", "gpt-6.2-astra")
			setEnv("OPENAI_REASONING_EFFORT", "HIGH")
			cfgCustom, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgCustom.OpenAIAPIKey).To(Equal("sk-override"))
			Expect(cfgCustom.OpenAIDefaultModel).To(Equal("gpt-6.2-sol"))
			Expect(cfgCustom.OpenAIReasoningModel).To(Equal("gpt-6.2-astra"))
			Expect(cfgCustom.OpenAIReasoningEffort).To(Equal("high"))
			Expect(cfgCustom.PreferredClient).To(Equal("openai"))

			setEnv("PREFERRED_CLIENT", "GEMINI")
			cfgGeminiPreferred, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgGeminiPreferred.PreferredClient).To(Equal("gemini"))

			setEnv("JWT_SIGNING_SECRET", "test-secret")
			srvGeminiPreferred, err := config.InitServer()
			Expect(err).NotTo(HaveOccurred())
			Expect(srvGeminiPreferred.PreferredClient).To(Equal("gemini"))

			setEnv("PREFERRED_CLIENT", "claude")
			_, err = config.InitWorker()
			Expect(err).To(MatchError(ContainSubstring("PREFERRED_CLIENT")))
			_, err = config.InitServer()
			Expect(err).To(MatchError(ContainSubstring("PREFERRED_CLIENT")))

			setEnv("PREFERRED_CLIENT", "")
			setEnv("OPENAI_REASONING_EFFORT", "none")
			_, err = config.InitWorker()
			Expect(err).To(MatchError(ContainSubstring("OPENAI_REASONING_EFFORT")))
		})

		It("defaults OPENAI_FRAME_GRID_TASKS to disabled, model to gpt-6.2-sol, and effort to low while honoring overrides", func() {
			setEnv("OPENAI_FRAME_GRID_TASKS", "")
			setEnv("OPENAI_FRAME_GRID_MODEL", "")
			setEnv("OPENAI_FRAME_GRID_REASONING_EFFORT", "")

			cfgDefault, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgDefault.OpenAIFrameGridTasks).To(BeEmpty())
			Expect(cfgDefault.OpenAIFrameGridModel).To(Equal("gpt-6.2-sol"))
			Expect(cfgDefault.OpenAIFrameGridReasoningEffort).To(Equal("low"))

			setEnv("OPENAI_FRAME_GRID_TASKS", " ACTIVITY:REVIEW , reanalysis , chunk:analysis:warmup , activity:review ")
			setEnv("OPENAI_FRAME_GRID_MODEL", " gpt-6-luna ")
			setEnv("OPENAI_FRAME_GRID_REASONING_EFFORT", " MEDIUM ")
			cfgCustom, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgCustom.OpenAIFrameGridTasks).To(Equal([]string{
				config.OpenAIFrameGridTaskActivityReview,
				config.OpenAIFrameGridTaskReanalysis,
				config.OpenAIFrameGridTaskChunkAnalysisWarmup,
			}))
			Expect(cfgCustom.OpenAIFrameGridModel).To(Equal("gpt-6-luna"))
			Expect(cfgCustom.OpenAIFrameGridReasoningEffort).To(Equal("medium"))

			setEnv("OPENAI_FRAME_GRID_TASKS", "chunk:analysis")
			cfgFullChunk, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgFullChunk.OpenAIFrameGridTasks).To(Equal([]string{config.OpenAIFrameGridTaskChunkAnalysis}))

			setEnv("OPENAI_FRAME_GRID_TASKS", "none")
			cfgNone, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfgNone.OpenAIFrameGridTasks).To(BeEmpty())
		})

		DescribeTable("rejects invalid OpenAI Frame-Grid config at startup",
			func(envName, value, substr string) {
				setEnv(envName, value)
				_, err := config.InitWorker()
				Expect(err).To(MatchError(ContainSubstring(substr)))
			},
			Entry("unsupported task", "OPENAI_FRAME_GRID_TASKS", "video:segment", "OPENAI_FRAME_GRID_TASKS"),
			Entry("none combined with task", "OPENAI_FRAME_GRID_TASKS", "none,reanalysis", "OPENAI_FRAME_GRID_TASKS"),
			Entry("empty comma list", "OPENAI_FRAME_GRID_TASKS", ",", "OPENAI_FRAME_GRID_TASKS"),
			Entry("effort none", "OPENAI_FRAME_GRID_REASONING_EFFORT", "none", "OPENAI_FRAME_GRID_REASONING_EFFORT"),
			Entry("effort invalid", "OPENAI_FRAME_GRID_REASONING_EFFORT", "ultra", "OPENAI_FRAME_GRID_REASONING_EFFORT"),
		)
	})

	Context("WorkerMode and CloudTasks", func() {
		It("defaults to HTTP on port 8080 and derives its target from the incoming delivery", func() {
			setEnv("PORT", "")
			setEnv("CLOUD_TASKS_TARGET_URL", "")
			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.WorkerMode).To(Equal(config.WorkerModeHTTP))
			Expect(cfg.Port).To(Equal("8080"))
			Expect(cfg.CloudTasksTargetURL).To(BeEmpty())
			Expect(cfg.CloudTasksEnabledTypes).To(HaveLen(14))
			Expect(cfg.CloudTasksQueuePaths).To(HaveLen(14))
		})

		It("normalizes routing settings and keeps the optional queue available for recovery", func() {
			setEnv("WORKER_MODE", " HTTP ")
			setEnv("PORT", "9090")
			setEnv("CLOUD_TASKS_ENABLED_TYPES", " ACTIVITY:REVIEW , "+requiredCloudTaskTypes)
			setEnv("CLOUD_TASKS_PASS2_POLL_QUEUE_PATH", " "+cloudQueuePrefix+"pass2-poll ")
			setEnv("CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH", cloudQueuePrefix+"chunk-debug")
			cfg, err := config.InitWorker()
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.WorkerMode).To(Equal(config.WorkerModeHTTP))
			Expect(cfg.Port).To(Equal("9090"))
			Expect(cfg.CloudTasksEnabledTypes).To(HaveLen(14))
			Expect(cfg.CloudTasksEnabledTypes).NotTo(ContainElement(config.CloudTasksTaskChunkDebugReanalysis))
			Expect(cfg.CloudTasksQueuePaths[config.CloudTasksTaskPass2Poll]).To(Equal(cloudQueuePrefix + "pass2-poll"))
			Expect(cfg.CloudTasksQueuePaths[config.CloudTasksTaskChunkDebugReanalysis]).To(Equal(cloudQueuePrefix + "chunk-debug"))
			Expect(cfg.CloudTasksTargetURL).To(Equal("https://worker-http.run.app/tasks"))
			Expect(cfg.CloudTasksServiceAccount).To(Equal("run-sa@my-proj.iam.gserviceaccount.com"))
		})

		DescribeTable("rejects invalid worker mode or Cloud Tasks settings",
			func(envName, value, substr string) {
				setEnv(envName, value)
				_, err := config.InitWorker()
				Expect(err).To(MatchError(ContainSubstring(substr)))
			},
			Entry("retired worker mode", "WORKER_MODE", "asynq", "WORKER_MODE"),
			Entry("missing OIDC service account", "CLOUD_TASKS_SERVICE_ACCOUNT", "", "CLOUD_TASKS_SERVICE_ACCOUNT"),
			Entry("partial task list", "CLOUD_TASKS_ENABLED_TYPES", "activity:review", "sensor:telemetry"),
			Entry("invalid WORKER_MODE", "WORKER_MODE", "grpc", "WORKER_MODE"),
			Entry("invalid PORT", "PORT", "abc", "PORT"),
			Entry("unsupported Cloud Tasks type", "CLOUD_TASKS_ENABLED_TYPES", "video:segment", "CLOUD_TASKS_ENABLED_TYPES"),
			Entry("none combined with Cloud Tasks type", "CLOUD_TASKS_ENABLED_TYPES", "none,activity:review", "CLOUD_TASKS_ENABLED_TYPES"),
			Entry("malformed queue path", "CLOUD_TASKS_QUEUE_PATH", "projects/p/queues/q", "CLOUD_TASKS_QUEUE_PATH"),
			Entry("malformed poll queue", "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH", "projects/p/queues/q", "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH"),
			Entry("malformed segment queue", "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH", "projects/p/queues/q", "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH"),
			Entry("malformed finalize queue", "CLOUD_TASKS_FINALIZE_QUEUE_PATH", "projects/p/queues/q", "CLOUD_TASKS_FINALIZE_QUEUE_PATH"),
			Entry("malformed video analysis queue", "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH", "projects/p/queues/q", "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH"),
			Entry("malformed chunk analysis queue", "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH", "projects/p/queues/q", "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH"),
			Entry("malformed coordinate queue", "CLOUD_TASKS_COORDINATE_QUEUE_PATH", "projects/p/queues/q", "CLOUD_TASKS_COORDINATE_QUEUE_PATH"),
			Entry("invalid target URL scheme", "CLOUD_TASKS_TARGET_URL", "ftp://worker/tasks", "CLOUD_TASKS_TARGET_URL"),
			Entry("missing target URL host", "CLOUD_TASKS_TARGET_URL", "/tasks", "CLOUD_TASKS_TARGET_URL"),
		)
	})
})
