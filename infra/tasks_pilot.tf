# Cloud Tasks queues and shared scale-to-zero Cloud Run HTTP worker
# Six deliveries include the initial request. The worker claims each execution
# in the DB and acknowledges recorded failures for manual recovery.

resource "google_cloud_tasks_queue" "activity_review" {
  name     = "${var.app_name}-activity-review-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 5
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [
    google_project_service.apis,
  ]
}

resource "google_cloud_tasks_queue" "sensor_telemetry" {
  name     = "${var.app_name}-sensor-telemetry-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "analysis_summary" {
  name     = "${var.app_name}-analysis-summary-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "analysis_enrichment" {
  name     = "${var.app_name}-analysis-enrichment-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "hardsub_generate" {
  name     = "${var.app_name}-hardsub-generate-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 1
    max_concurrent_dispatches = 2
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "media_prepare_chunk" {
  name     = "${var.app_name}-media-prepare-chunk-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 5
    # One live FFmpeg lane per HTTP worker.
    max_concurrent_dispatches = 2
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "pass2_poll" {
  name     = "${var.app_name}-pass2-poll-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "pass2_segment" {
  name     = "${var.app_name}-pass2-segment-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    # Allow one full set of parallel Pass 2 windows.
    max_concurrent_dispatches = 5
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "video_finalize" {
  name     = "${var.app_name}-video-finalize-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "video_analysis" {
  name     = "${var.app_name}-video-analysis-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "chunk_analysis" {
  name     = "${var.app_name}-chunk-analysis-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 5
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "media_coordinate" {
  name     = "${var.app_name}-media-coordinate-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 5
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "media_prepare_analysis" {
  name     = "${var.app_name}-media-prepare-analysis-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 5
    max_concurrent_dispatches = 4
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "injury_analysis" {
  name     = "${var.app_name}-injury-analysis-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 1
    max_concurrent_dispatches = 2
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

resource "google_cloud_tasks_queue" "chunk_debug_reanalysis" {
  name     = "${var.app_name}-chunk-debug-reanalysis-${var.environment}"
  location = var.region

  rate_limits {
    max_dispatches_per_second = 2
    max_concurrent_dispatches = 2
  }

  retry_config {
    max_attempts  = 6
    min_backoff   = "10s"
    max_backoff   = "120s"
    max_doublings = 3
  }

  depends_on = [google_project_service.apis]
}

locals {
  cloud_only_task_types = toset([
    "activity:review", "sensor:telemetry", "analysis:summary", "analysis:enrichment",
    "hardsub:generate", "injury:analysis", "media:prepare_chunk", "media:prepare_analysis",
    "video:pass2_poll", "video:pass2_segment", "video:finalize", "video:analysis",
    "chunk:analysis-with-session", "media:coordinate",
  ])
  enabled_task_types = toset([for name in split(",", var.cloud_tasks_enabled_types) : trimspace(name) if trimspace(name) != ""])
  cloud_tasks_queue_env = [
    { name = "CLOUD_TASKS_ENABLED_TYPES", value = var.cloud_tasks_enabled_types },
    { name = "CLOUD_TASKS_QUEUE_PATH", value = "projects/${var.project_id}/locations/${var.region}/queues/${google_cloud_tasks_queue.activity_review.name}" },
    { name = "CLOUD_TASKS_SENSOR_QUEUE_PATH", value = google_cloud_tasks_queue.sensor_telemetry.id },
    { name = "CLOUD_TASKS_SUMMARY_QUEUE_PATH", value = google_cloud_tasks_queue.analysis_summary.id },
    { name = "CLOUD_TASKS_ENRICHMENT_QUEUE_PATH", value = google_cloud_tasks_queue.analysis_enrichment.id },
    { name = "CLOUD_TASKS_HARDSUB_QUEUE_PATH", value = google_cloud_tasks_queue.hardsub_generate.id },
    { name = "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH", value = google_cloud_tasks_queue.media_prepare_chunk.id },
    { name = "CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH", value = google_cloud_tasks_queue.media_prepare_analysis.id },
    { name = "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH", value = google_cloud_tasks_queue.pass2_poll.id },
    { name = "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH", value = google_cloud_tasks_queue.pass2_segment.id },
    { name = "CLOUD_TASKS_FINALIZE_QUEUE_PATH", value = google_cloud_tasks_queue.video_finalize.id },
    { name = "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH", value = google_cloud_tasks_queue.video_analysis.id },
    { name = "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH", value = google_cloud_tasks_queue.chunk_analysis.id },
    { name = "CLOUD_TASKS_CHUNK_DEBUG_REANALYSIS_QUEUE_PATH", value = google_cloud_tasks_queue.chunk_debug_reanalysis.id },
    { name = "CLOUD_TASKS_COORDINATE_QUEUE_PATH", value = google_cloud_tasks_queue.media_coordinate.id },
    { name = "CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH", value = google_cloud_tasks_queue.injury_analysis.id },
  ]
}

resource "google_cloud_run_v2_service" "worker_http" {
  name     = "${var.app_name}-worker-http-${var.environment}"
  location = var.region
  ingress  = "INGRESS_TRAFFIC_ALL"

  lifecycle {
    precondition {
      condition     = var.enable_redis_fallback || (var.merge_job_enabled && var.prepare_analysis_job_enabled && length(setsubtract(local.cloud_only_task_types, local.enabled_task_types)) == 0)
      error_message = "To disable Redis, enable both media Jobs and configure cloud_tasks_enabled_types with all 14 supported task types."
    }
    precondition {
      condition     = !var.merge_job_enabled || local.merge_job_provisioned
      error_message = "Set merge_job_image_tag to a published worker image tag before enabling merge_job_enabled."
    }
    precondition {
      condition     = !var.prepare_analysis_job_enabled || local.merge_job_provisioned
      error_message = "Set merge_job_image_tag to a published worker image tag before enabling prepare_analysis_job_enabled."
    }
    ignore_changes = [
      client,
      client_version,
      scaling,
    ]
  }

  template {
    # Overlap AI and storage calls while allowing space for videos in /tmp.
    service_account                  = google_service_account.run_sa.email
    timeout                          = "1800s"
    max_instance_request_concurrency = 4

    scaling {
      min_instance_count = 0
      max_instance_count = 2
    }

    vpc_access {
      network_interfaces {
        network    = google_compute_network.vpc.name
        subnetwork = google_compute_subnetwork.subnet.name
      }
      egress = "PRIVATE_RANGES_ONLY"
    }

    containers {
      image = "${var.region}-docker.pkg.dev/${var.project_id}/${var.app_name}-repo-${var.environment}/worker:latest"

      resources {
        limits = {
          memory = "8Gi"
          cpu    = "2"
        }
        cpu_idle = true
      }

      ports {
        container_port = 8080
      }

      startup_probe {
        # Allow 30s for DB startup retries plus client initialization and HTTP startup.
        initial_delay_seconds = 0
        timeout_seconds       = 2
        period_seconds        = 5
        failure_threshold     = 12

        http_get {
          path = "/health"
          port = 8080
        }
      }

      env {
        name  = "APP_ENV"
        value = "production"
      }
      env {
        name  = "WORKER_MODE"
        value = "http"
      }
      env {
        name  = "DB_MAX_OPEN_CONNS"
        value = "2"
      }
      env {
        name  = "DB_MAX_IDLE_CONNS"
        value = "1"
      }
      dynamic "env" {
        for_each = local.cloud_tasks_queue_env
        content {
          name  = env.value.name
          value = env.value.value
        }
      }
      dynamic "env" {
        for_each = local.media_job_env
        content {
          name  = env.key
          value = env.value
        }
      }
      env {
        name  = "CLOUD_TASKS_SERVICE_ACCOUNT"
        value = google_service_account.run_sa.email
      }
      env {
        name  = "DATABASE_URL"
        value = "postgres://appuser:${var.db_password}@${google_sql_database_instance.postgres.private_ip_address}:5432/${google_sql_database.database.name}?sslmode=disable"
      }
      dynamic "env" {
        for_each = var.enable_redis_fallback ? [google_redis_instance.cache[0]] : []
        content {
          name  = "REDIS_URL"
          value = "${env.value.host}:${env.value.port}"
        }
      }
      env {
        name  = "GEMINI_API_KEY"
        value = var.gemini_api_key
      }
      dynamic "env" {
        for_each = google_secret_manager_secret.openai_api_key
        content {
          name = "OPENAI_API_KEY"
          value_source {
            secret_key_ref {
              secret  = env.value.secret_id
              version = google_secret_manager_secret_version.openai_api_key[env.key].version
            }
          }
        }
      }
      env {
        name  = "PREFERRED_CLIENT"
        value = local.preferred_client
      }
      env {
        name  = "OPENAI_FRAME_GRID_TASKS"
        value = var.openai_frame_grid_tasks
      }
      env {
        name  = "OPENAI_FRAME_GRID_MODEL"
        value = var.openai_frame_grid_model
      }
      env {
        name  = "OPENAI_FRAME_GRID_REASONING_EFFORT"
        value = var.openai_frame_grid_reasoning_effort
      }
      env {
        name  = "GCS_BUCKET_NAME"
        value = google_storage_bucket.uploads.name
      }
      env {
        name  = "GEMINI_MODEL"
        value = var.gemini_model
      }
      env {
        name  = "GEMINI_INCLUDE_THOUGHTS"
        value = tostring(var.gemini_include_thoughts)
      }
      env {
        name  = "GEMINI_THINKING_CHUNK"
        value = var.gemini_thinking_chunk
      }
      env {
        name  = "GEMINI_THINKING_LEVEL"
        value = var.gemini_thinking_level
      }
      env {
        name  = "GEMINI_THINKING_ACTIVITY_REVIEW"
        value = var.gemini_thinking_activity_review
      }
      env {
        name  = "GEMINI_CHUNK_FPS"
        value = var.gemini_chunk_fps
      }
      env {
        name  = "GEMINI_WARMUP_PASS2_FPS"
        value = var.gemini_warmup_pass2_fps
      }
      env {
        name  = "GEMINI_BATCH_ENABLED"
        value = tostring(var.enable_gemini_batch)
      }
      env {
        name  = "GEMINI_BATCH_ENABLED_TASKS"
        value = var.gemini_batch_enabled_tasks
      }
      env {
        name  = "GEMINI_BATCH_TIMEOUT"
        value = var.gemini_batch_timeout
      }
      env {
        name  = "ENABLE_AGENTIC_HIGHLIGHTS"
        value = tostring(var.enable_agentic_highlights)
      }
    }
  }

  depends_on = [
    google_project_service.apis,
    google_sql_database_instance.postgres,
    google_redis_instance.cache,
    google_cloud_tasks_queue_iam_member.run_sa_task_lookup,
    google_cloud_run_v2_job_iam_member.merge_launcher,
    google_cloud_run_v2_job_iam_member.prepare_analysis_launcher,
    google_secret_manager_secret_iam_member.openai_api_key_accessor,
  ]
}

resource "google_cloud_run_v2_service_iam_member" "worker_http_invoker" {
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_service.worker_http.name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.run_sa.email}"
}
