# Periodic recovery sweep on the scale-to-zero HTTP worker.
resource "google_cloud_scheduler_job" "worker_recovery" {
  name             = "${var.app_name}-worker-recovery-${var.environment}"
  description      = "Trigger bounded recovery sweep on worker_http for sensor, recording media, enrichment, hardsub, and injury analysis"
  region           = var.region
  schedule         = "* * * * *"
  time_zone        = "UTC"
  attempt_deadline = "60s"

  retry_config {
    retry_count = 0
  }

  http_target {
    http_method = "POST"
    uri         = "${google_cloud_run_v2_service.worker_http.uri}/internal/recover"

    oidc_token {
      service_account_email = google_service_account.run_sa.email
      audience              = google_cloud_run_v2_service.worker_http.uri
    }
  }

  depends_on = [
    google_project_service.apis,
    google_cloud_run_v2_service.worker_http,
    google_cloud_run_v2_service_iam_member.worker_http_invoker,
    google_cloud_tasks_queue_iam_member.run_sa_task_lookup,
  ]
}
