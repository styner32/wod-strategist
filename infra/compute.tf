# Cloud Run Service Account
resource "google_service_account" "run_sa" {
  account_id   = "${var.app_name}-run-sa-${var.environment}"
  display_name = "Cloud Run Service Account"
}

# JWT signing secret in Secret Manager. Cloud Run reads it at startup via
# value_source, so the secret is not exposed in the service's env-var config
# (which is visible to anyone with roles/run.viewer). Same TF-state caveat as
# other secrets — to rotate without re-applying, add a new version manually.
resource "google_secret_manager_secret" "jwt_signing_secret" {
  secret_id = "${var.app_name}-jwt-signing-secret-${var.environment}"
  replication {
    auto {}
  }
}

resource "google_secret_manager_secret_version" "jwt_signing_secret" {
  secret      = google_secret_manager_secret.jwt_signing_secret.id
  secret_data = var.jwt_secret
}

resource "google_secret_manager_secret_iam_member" "jwt_signing_secret_accessor" {
  secret_id = google_secret_manager_secret.jwt_signing_secret.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.run_sa.email}"
}

locals {
  # Expose only the presence of a key to count. Terraform still stores secret_data in state.
  openai_enabled   = nonsensitive(trimspace(var.openai_api_key) != "")
  preferred_client = local.openai_enabled ? var.preferred_client : "gemini"
}

resource "google_secret_manager_secret" "openai_api_key" {
  count     = local.openai_enabled ? 1 : 0
  secret_id = "${var.app_name}-openai-api-key-${var.environment}"
  replication {
    auto {}
  }

  depends_on = [google_project_service.apis["secretmanager.googleapis.com"]]
}

resource "google_secret_manager_secret_version" "openai_api_key" {
  count       = local.openai_enabled ? 1 : 0
  secret      = google_secret_manager_secret.openai_api_key[count.index].id
  secret_data = trimspace(var.openai_api_key)

  lifecycle {
    create_before_destroy = true
  }
}

resource "google_secret_manager_secret_iam_member" "openai_api_key_accessor" {
  count     = local.openai_enabled ? 1 : 0
  secret_id = google_secret_manager_secret.openai_api_key[count.index].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.run_sa.email}"
}

# API Service
resource "google_cloud_run_v2_service" "api" {
  name     = "${var.app_name}-api-${var.environment}"
  location = var.region
  ingress  = "INGRESS_TRAFFIC_ALL"

  template {
    service_account                  = google_service_account.run_sa.email
    max_instance_request_concurrency = 20

    scaling {
      max_instance_count = 2
    }

    vpc_access {
      connector = google_vpc_access_connector.connector.id
      egress    = "PRIVATE_RANGES_ONLY"
    }

    containers {
      # Use a placeholder image initially so `terraform apply` works.
      # User must build/push the real image later.
      image = "${var.region}-docker.pkg.dev/${var.project_id}/${var.app_name}-repo-${var.environment}/api:latest"

      resources {
        limits = {
          memory = "512Mi"
          cpu    = "1"
        }
      }

      ports {
        container_port = 8080
      }

      env {
        name  = "DATABASE_URL"
        value = "postgres://appuser:${var.db_password}@${google_sql_database_instance.postgres.private_ip_address}:5432/${google_sql_database.database.name}?sslmode=disable"
      }
      env {
        name  = "REDIS_URL"
        value = "${google_redis_instance.cache.host}:${google_redis_instance.cache.port}"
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
        name = "JWT_SIGNING_SECRET"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.jwt_signing_secret.secret_id
            version = "latest"
          }
        }
      }
      env {
        name  = "WEB_ORIGIN"
        value = "https://${var.domain_name}"
      }
      env {
        name  = "COOKIE_DOMAIN"
        value = var.domain_name
      }
      env {
        name  = "APP_ENV"
        value = "production"
      }
      env {
        name  = "DB_MAX_OPEN_CONNS"
        value = "5"
      }
      env {
        name  = "CLOUD_TASKS_ENABLED_TYPES"
        value = var.cloud_tasks_enabled_types
      }
      env {
        name  = "CLOUD_TASKS_QUEUE_PATH"
        value = "projects/${var.project_id}/locations/${var.region}/queues/${google_cloud_tasks_queue.activity_review.name}"
      }
      env {
        name  = "CLOUD_TASKS_SENSOR_QUEUE_PATH"
        value = google_cloud_tasks_queue.sensor_telemetry.id
      }
      env {
        name  = "CLOUD_TASKS_SUMMARY_QUEUE_PATH"
        value = google_cloud_tasks_queue.analysis_summary.id
      }
      env {
        name  = "CLOUD_TASKS_ENRICHMENT_QUEUE_PATH"
        value = google_cloud_tasks_queue.analysis_enrichment.id
      }
      env {
        name  = "CLOUD_TASKS_HARDSUB_QUEUE_PATH"
        value = google_cloud_tasks_queue.hardsub_generate.id
      }
      env {
        name  = "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH"
        value = google_cloud_tasks_queue.media_prepare_chunk.id
      }
      env {
        name  = "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH"
        value = google_cloud_tasks_queue.pass2_poll.id
      }
      env {
        name  = "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH"
        value = google_cloud_tasks_queue.pass2_segment.id
      }
      env {
        name  = "CLOUD_TASKS_FINALIZE_QUEUE_PATH"
        value = google_cloud_tasks_queue.video_finalize.id
      }
      env {
        name  = "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH"
        value = google_cloud_tasks_queue.video_analysis.id
      }
      env {
        name  = "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH"
        value = google_cloud_tasks_queue.chunk_analysis.id
      }
      env {
        name  = "CLOUD_TASKS_COORDINATE_QUEUE_PATH"
        value = google_cloud_tasks_queue.media_coordinate.id
      }
      env {
        name  = "CLOUD_TASKS_TARGET_URL"
        value = "${google_cloud_run_v2_service.worker_http.uri}/tasks"
      }
      env {
        name  = "CLOUD_TASKS_SERVICE_ACCOUNT"
        value = google_service_account.run_sa.email
      }
      env {
        name  = "ENABLE_CHUNK_REANALYSIS"
        value = tostring(var.enable_chunk_reanalysis)
      }
      env {
        name  = "ENABLE_AGENTIC_HIGHLIGHTS"
        value = tostring(var.enable_agentic_highlights)
      }
      env {
        name  = "ENABLE_SESSION_REANALYSIS"
        value = tostring(var.enable_session_reanalysis)
      }
    }
  }

  depends_on = [
    google_sql_database_instance.postgres,
    google_redis_instance.cache,
    google_secret_manager_secret_version.jwt_signing_secret,
    google_secret_manager_secret_iam_member.jwt_signing_secret_accessor,
    google_secret_manager_secret_iam_member.openai_api_key_accessor,
  ]
}

# Worker Pool (for background tasks)
resource "google_cloud_run_v2_worker_pool" "worker" {
  provider     = google-beta
  name         = "${var.app_name}-worker-${var.environment}"
  location     = var.region
  launch_stage = "BETA"

  lifecycle {
    precondition {
      condition     = !var.merge_job_enabled || local.merge_job_provisioned
      error_message = "Set merge_job_image_tag to a published worker image tag before enabling merge_job_enabled."
    }
  }

  scaling {
    manual_instance_count = 1
  }

  template {
    service_account = google_service_account.run_sa.email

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
      }

      env {
        name  = "DATABASE_URL"
        value = "postgres://appuser:${var.db_password}@${google_sql_database_instance.postgres.private_ip_address}:5432/${google_sql_database.database.name}?sslmode=disable"
      }
      env {
        name  = "REDIS_URL"
        value = "${google_redis_instance.cache.host}:${google_redis_instance.cache.port}"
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
      env {
        name  = "CLOUD_TASKS_ENABLED_TYPES"
        value = var.cloud_tasks_enabled_types
      }
      env {
        name  = "CLOUD_TASKS_QUEUE_PATH"
        value = "projects/${var.project_id}/locations/${var.region}/queues/${google_cloud_tasks_queue.activity_review.name}"
      }
      env {
        name  = "CLOUD_TASKS_SENSOR_QUEUE_PATH"
        value = google_cloud_tasks_queue.sensor_telemetry.id
      }
      env {
        name  = "CLOUD_TASKS_SUMMARY_QUEUE_PATH"
        value = google_cloud_tasks_queue.analysis_summary.id
      }
      env {
        name  = "CLOUD_TASKS_ENRICHMENT_QUEUE_PATH"
        value = google_cloud_tasks_queue.analysis_enrichment.id
      }
      env {
        name  = "CLOUD_TASKS_HARDSUB_QUEUE_PATH"
        value = google_cloud_tasks_queue.hardsub_generate.id
      }
      env {
        name  = "CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH"
        value = google_cloud_tasks_queue.media_prepare_chunk.id
      }
      env {
        name  = "CLOUD_TASKS_PASS2_POLL_QUEUE_PATH"
        value = google_cloud_tasks_queue.pass2_poll.id
      }
      env {
        name  = "CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH"
        value = google_cloud_tasks_queue.pass2_segment.id
      }
      env {
        name  = "CLOUD_TASKS_FINALIZE_QUEUE_PATH"
        value = google_cloud_tasks_queue.video_finalize.id
      }
      env {
        name  = "CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH"
        value = google_cloud_tasks_queue.video_analysis.id
      }
      env {
        name  = "CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH"
        value = google_cloud_tasks_queue.chunk_analysis.id
      }
      env {
        name  = "CLOUD_TASKS_COORDINATE_QUEUE_PATH"
        value = google_cloud_tasks_queue.media_coordinate.id
      }
      env {
        name  = "CLOUD_TASKS_TARGET_URL"
        value = "${google_cloud_run_v2_service.worker_http.uri}/tasks"
      }
      env {
        name  = "CLOUD_TASKS_SERVICE_ACCOUNT"
        value = google_service_account.run_sa.email
      }
      # Keep two DB connections available while job-owned runs drain on rollback.
      dynamic "env" {
        for_each = local.merge_job_provisioned ? {
          DB_MAX_OPEN_CONNS = "4"
          MERGE_JOB_NAME    = google_cloud_run_v2_job.media_merge[0].id
          MERGE_JOB_ENABLED = tostring(var.merge_job_enabled)
        } : {}
        content {
          name  = env.key
          value = env.value
        }
      }
    }
  }

  depends_on = [
    google_sql_database_instance.postgres,
    google_redis_instance.cache,
    google_cloud_run_v2_job_iam_member.merge_launcher,
    google_secret_manager_secret_iam_member.openai_api_key_accessor,
  ]
}

# Migration Job
resource "google_cloud_run_v2_job" "migrate" {
  name         = "${var.app_name}-migrate-${var.environment}"
  location     = var.region
  launch_stage = "BETA"

  template {
    template {
      service_account = google_service_account.run_sa.email
      vpc_access {
        connector = google_vpc_access_connector.connector.id
        egress    = "PRIVATE_RANGES_ONLY"
      }

      containers {
        image = "${var.region}-docker.pkg.dev/${var.project_id}/${var.app_name}-repo-${var.environment}/migrate:latest"
        args  = ["-database", "postgres://appuser:${var.db_password}@${google_sql_database_instance.postgres.private_ip_address}:5432/${google_sql_database.database.name}?sslmode=disable", "up"]
      }
    }
  }

  depends_on = [
    google_sql_database_instance.postgres
  ]
}

# Public access for API
resource "google_cloud_run_service_iam_member" "public_access" {
  service  = google_cloud_run_v2_service.api.name
  location = google_cloud_run_v2_service.api.location
  role     = "roles/run.invoker"
  member   = "allUsers"
}
