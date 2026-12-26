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
      network_interfaces {
        network    = google_compute_network.vpc.name
        subnetwork = google_compute_subnetwork.subnet.name
      }
      egress = "PRIVATE_RANGES_ONLY"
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
        cpu_idle          = true
        startup_cpu_boost = true
      }

      ports {
        container_port = 8080
      }

      env {
        name  = "DATABASE_URL"
        value = "postgres://appuser:${var.db_password}@${google_sql_database_instance.postgres.private_ip_address}:5432/${google_sql_database.database.name}?sslmode=disable"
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
      dynamic "env" {
        for_each = local.cloud_tasks_queue_env
        content {
          name  = env.value.name
          value = env.value.value
        }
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

  lifecycle {
    ignore_changes = [
      client,
      client_version,
      scaling,
    ]
  }

  depends_on = [
    google_sql_database_instance.postgres,
    google_secret_manager_secret_version.jwt_signing_secret,
    google_secret_manager_secret_iam_member.jwt_signing_secret_accessor,
    google_secret_manager_secret_iam_member.openai_api_key_accessor,
  ]
}

# Migration Job
resource "google_cloud_run_v2_job" "migrate" {
  name     = "${var.app_name}-migrate-${var.environment}"
  location = var.region

  template {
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
        image = "${var.region}-docker.pkg.dev/${var.project_id}/${var.app_name}-repo-${var.environment}/migrate:latest"
        args  = ["-database", "postgres://appuser:${var.db_password}@${google_sql_database_instance.postgres.private_ip_address}:5432/${google_sql_database.database.name}?sslmode=disable", "up"]
      }
    }
  }

  lifecycle {
    ignore_changes = [
      client,
      client_version,
    ]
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
