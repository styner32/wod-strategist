locals {
  merge_job_provisioned = trimspace(var.merge_job_image_tag) != ""
  media_job_container_env = [
    { name = "APP_ENV", value = "production" },
    { name = "DATABASE_URL", value = "postgres://appuser:${var.db_password}@${google_sql_database_instance.postgres.private_ip_address}:5432/${google_sql_database.database.name}?sslmode=disable" },
    { name = "DB_MAX_OPEN_CONNS", value = "1" },
    { name = "DB_MAX_IDLE_CONNS", value = "1" },
    { name = "GCS_BUCKET_NAME", value = google_storage_bucket.uploads.name },
  ]
  media_job_env = local.merge_job_provisioned ? {
    MERGE_JOB_NAME               = google_cloud_run_v2_job.media_merge[0].id
    MERGE_JOB_ENABLED            = tostring(var.merge_job_enabled)
    PREPARE_ANALYSIS_JOB_NAME    = google_cloud_run_v2_job.media_prepare_analysis[0].id
    PREPARE_ANALYSIS_JOB_ENABLED = tostring(var.prepare_analysis_job_enabled)
  } : {}
}

resource "google_service_account" "merge_job" {
  count        = local.merge_job_provisioned ? 1 : 0
  account_id   = "${var.app_name}-merge-${var.environment}"
  display_name = "Recording media merge job"
}

resource "google_storage_bucket_iam_member" "merge_job_objects" {
  count  = local.merge_job_provisioned ? 1 : 0
  bucket = google_storage_bucket.uploads.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.merge_job[0].email}"
}

resource "google_cloud_run_v2_job" "media_merge" {
  count    = local.merge_job_provisioned ? 1 : 0
  name     = "${var.app_name}-media-merge-${var.environment}"
  location = var.region

  template {
    # The recording run owns admission across executions. Each execution handles one merge.
    task_count  = 1
    parallelism = 1

    template {
      service_account = google_service_account.merge_job[0].email
      timeout         = "3600s"
      max_retries     = 0

      vpc_access {
        network_interfaces {
          network    = google_compute_network.vpc.name
          subnetwork = google_compute_subnetwork.subnet.name
        }
        egress = "PRIVATE_RANGES_ONLY"
      }

      containers {
        name  = "merge"
        image = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.repo.repository_id}/worker:${trimspace(var.merge_job_image_tag)}"
        resources {
          limits = {
            cpu    = "2"
            memory = "8Gi"
          }
        }

        env {
          name  = "WORKER_MODE"
          value = "merge_job"
        }
        dynamic "env" {
          for_each = local.media_job_container_env
          content {
            name  = env.value.name
            value = env.value.value
          }
        }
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
    google_project_service.apis["run.googleapis.com"],
    google_storage_bucket_iam_member.merge_job_objects,
  ]
}

resource "google_cloud_run_v2_job" "media_prepare_analysis" {
  count    = local.merge_job_provisioned ? 1 : 0
  name     = "${var.app_name}-media-prepare-analysis-${var.environment}"
  location = var.region

  template {
    # Share the four-slot media Job pool with merges. Each execution handles one encoding.
    task_count  = 1
    parallelism = 1

    template {
      service_account = google_service_account.merge_job[0].email
      timeout         = "2700s"
      max_retries     = 0

      vpc_access {
        network_interfaces {
          network    = google_compute_network.vpc.name
          subnetwork = google_compute_subnetwork.subnet.name
        }
        egress = "PRIVATE_RANGES_ONLY"
      }

      containers {
        name  = "prepare-analysis"
        image = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.repo.repository_id}/worker:${trimspace(var.merge_job_image_tag)}"
        resources {
          limits = {
            cpu    = "2"
            memory = "8Gi"
          }
        }

        env {
          name  = "WORKER_MODE"
          value = "prepare_analysis_job"
        }
        dynamic "env" {
          for_each = local.media_job_container_env
          content {
            name  = env.value.name
            value = env.value.value
          }
        }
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
    google_project_service.apis["run.googleapis.com"],
    google_storage_bucket_iam_member.merge_job_objects,
  ]
}

resource "google_project_iam_custom_role" "merge_launcher" {
  count       = local.merge_job_provisioned ? 1 : 0
  project     = var.project_id
  role_id     = "${replace(var.app_name, "-", "_")}_${replace(var.environment, "-", "_")}_run_merge"
  title       = "Launch recording media merges"
  permissions = ["run.jobs.run", "run.jobs.runWithOverrides"]
}

resource "google_cloud_run_v2_job_iam_member" "merge_launcher" {
  count    = local.merge_job_provisioned ? 1 : 0
  project  = var.project_id
  location = google_cloud_run_v2_job.media_merge[0].location
  name     = google_cloud_run_v2_job.media_merge[0].name
  role     = google_project_iam_custom_role.merge_launcher[0].name
  member   = "serviceAccount:${google_service_account.run_sa.email}"
}

resource "google_cloud_run_v2_job_iam_member" "prepare_analysis_launcher" {
  count    = local.merge_job_provisioned ? 1 : 0
  project  = var.project_id
  location = google_cloud_run_v2_job.media_prepare_analysis[0].location
  name     = google_cloud_run_v2_job.media_prepare_analysis[0].name
  role     = google_project_iam_custom_role.merge_launcher[0].name
  member   = "serviceAccount:${google_service_account.run_sa.email}"
}
