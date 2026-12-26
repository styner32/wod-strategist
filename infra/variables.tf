variable "project_id" {
  description = "The Google Cloud Project ID"
  type        = string
}

variable "region" {
  description = "The Google Cloud region to deploy to"
  type        = string
  default     = "asia-northeast3"
}

variable "app_name" {
  description = "The name of the application"
  type        = string
  default     = "wod-strategist"
}

variable "environment" {
  description = "The deployment environment (e.g., dev, prod)"
  type        = string
  default     = "dev"
}

variable "cloud_sql_tier" {
  description = "Cloud SQL machine tier. Resize separately after the previous HTTP worker revision drains."
  type        = string
  default     = "db-g1-small"
  nullable    = false
}

variable "db_password" {
  description = "The password for the PostgreSQL database user"
  type        = string
  sensitive   = true
}

variable "gemini_api_key" {
  description = "API Key for Gemini AI"
  type        = string
  sensitive   = true
}

variable "gemini_model" {
  description = "Default Gemini model for deep video analysis. Lightweight Gemini calls use Helium."
  type        = string
  default     = "gemini-4-carbon"
}

variable "gemini_thinking_chunk" {
  description = "Thinking level for short chunk video analysis (LOW, MEDIUM, HIGH)"
  type        = string
  default     = "LOW"
}

variable "gemini_thinking_level" {
  description = "Thinking level for full video / segment analysis (HIGH, MEDIUM, LOW)"
  type        = string
  default     = "MEDIUM"
}

variable "gemini_thinking_activity_review" {
  description = "Thinking level for post-recording activity:review rep counting (LOW, MEDIUM, HIGH)"
  type        = string
  default     = "LOW"
}

variable "gemini_chunk_fps" {
  description = "Optional FPS override for short chunk video analysis (empty string uses worker default 2.0; 0 omits explicit FPS metadata; otherwise 1..24)"
  type        = string
  default     = ""
}

variable "gemini_warmup_pass2_fps" {
  description = "Optional FPS override for lightweight WARMUP Pass 2 segments (empty string uses worker default 2.0; valid range 1..24)"
  type        = string
  default     = ""
}

variable "gemini_include_thoughts" {
  description = "Request Gemini thought summaries and persist them to gemini_thought_logs (requires migration 000059)"
  type        = bool
  default     = true
}

variable "enable_gemini_batch" {
  description = "Enable Gemini Batch API (50% discount) for Pass 2 segment analysis and activity review with automatic synchronous fallback"
  type        = bool
  default     = true
}

variable "gemini_batch_enabled_tasks" {
  description = "Comma-separated list of eligible tasks allowed to use Gemini Batch API (video:segment, activity:review, or none)"
  type        = string
  default     = "video:segment,activity:review"
}

variable "gemini_batch_timeout" {
  description = "Per-batch Gemini Batch API timeout as a Go duration (e.g. 20m; must be > 0 and <= 24h)"
  type        = string
  default     = "20m"
}

variable "openai_api_key" {
  description = "Optional OpenAI API key. Leave empty to use Gemini only."
  type        = string
  sensitive   = true
  default     = ""
  nullable    = false
}

variable "preferred_client" {
  description = "Preferred AI provider for supported capabilities such as text and image parsing (openai or gemini)"
  type        = string
  default     = "openai"
}

variable "openai_frame_grid_tasks" {
  description = "Comma-separated list of Frame-Grid tasks routed to OpenAI (activity:review, reanalysis, chunk:analysis:warmup, chunk:analysis, or none)"
  type        = string
  default     = "none"
}

variable "openai_frame_grid_model" {
  description = "OpenAI model used for Frame-Grid tasks (e.g. gpt-6.2-sol, gpt-6-luna, gpt-6.2-astra, gpt-6.3-astra)"
  type        = string
  default     = "gpt-6.2-sol"
}

variable "openai_frame_grid_reasoning_effort" {
  description = "OpenAI reasoning effort for Frame-Grid tasks (low, medium, high, xhigh, max)"
  type        = string
  default     = "low"
}

variable "jwt_secret" {
  description = "Secret key for signing JWT tokens"
  type        = string
  sensitive   = true
}

variable "domain_name" {
  description = "Apex domain served via Cloudflare"
  type        = string
  default     = "formbuddy.fit"
}

variable "cloudflare_api_token" {
  description = "Cloudflare API token with Zone:DNS:Edit scoped to the domain"
  type        = string
  sensitive   = true
}

variable "cloudflare_zone_id" {
  description = "Cloudflare zone ID for the domain"
  type        = string
}

variable "admin_cidr" {
  description = "CIDR for Cloud SQL authorized network (admin home IP)"
  type        = string
  default     = "49.172.61.41/32"
}

variable "enable_chunk_reanalysis" {
  description = "Enable exact-interval chunk re-analysis features (default false for safety and quota control)"
  type        = bool
  default     = false
}

variable "enable_session_reanalysis" {
  description = "Enable session re-analysis features (default false for safety and quota control)"
  type        = bool
  default     = false
}

variable "enable_agentic_highlights" {
  description = "Enable paid Agentic highlight observations. Migrations 000052-000053 must be applied before the API/worker rollout regardless of this flag."
  type        = bool
  default     = false
}

variable "cloud_tasks_enabled_types" {
  description = "Comma-separated subset of activity:review, sensor:telemetry, analysis:summary, analysis:enrichment, hardsub:generate, injury:analysis, media:prepare_chunk, media:prepare_analysis, video:pass2_poll, video:pass2_segment, video:finalize, video:analysis, chunk:analysis-with-session, chunk:debug-reanalysis and media:coordinate routed to Cloud Tasks. The media:prepare_analysis flag covers recording v1 analysis video preparations <= 1000 MiB (oversized files use the prepare_analysis Cloud Run Job when enabled). The video:analysis flag covers recording v1 initial analysis and batch submissions. The chunk:analysis-with-session flag covers recording v1 live chunk analysis. The chunk:debug-reanalysis flag routes manual single/batch chunk debug re-analysis. The media:coordinate flag covers recording v1 coordination and media Job launching from worker_http. The injury:analysis flag covers post-completion injury supplement analysis via durable outbox. Legacy analysis uses Redis Asynq. Empty or none sends new runs to Redis Asynq."
  type        = string
  default     = ""
}

variable "merge_job_image_tag" {
  description = "Worker image tag to provision the media merge job. Use the short commit SHA and keep it set while draining job-owned runs."
  type        = string
  default     = ""
  nullable    = false
}

variable "merge_job_enabled" {
  description = "Route new recording merges to the provisioned Cloud Run job."
  type        = bool
  default     = false
  nullable    = false
}

variable "prepare_analysis_job_enabled" {
  description = "Route oversized (> 1000 MiB) recording analysis video encodings to the provisioned Cloud Run job."
  type        = bool
  default     = false
  nullable    = false
}

variable "enable_redis_fallback" {
  description = "Provision Memorystore Redis and the Asynq worker pool, and inject REDIS_URL into api and worker_http. Setting false destroys both resources, retires unfinished Redis work, and requires all Cloud Tasks types and both media Jobs."
  type        = bool
  default     = true
  nullable    = false
}

variable "alert_email" {
  description = "Email address for Cloud Monitoring alert notifications. Leave empty to disable alert policies."
  type        = string
  default     = ""
  nullable    = false
}

variable "alert_daily_cloud_run_vcpu_seconds" {
  description = "24-hour rolling Cloud Run service CPU allocation threshold (vCPU-seconds) that triggers a usage spike alert."
  type        = number
  default     = 40000
  nullable    = false
}

variable "alert_daily_gemini_generate_requests" {
  description = "24-hour rolling Gemini API GenerateContent/StreamGenerateContent/BatchGenerateContent request count threshold that triggers a usage spike alert."
  type        = number
  default     = 300
  nullable    = false
}
