# IAM permissions for the Cloud Run Service Account

# 1. Allow the Service Account to manage storage objects in the uploads bucket
resource "google_storage_bucket_iam_member" "run_sa_storage_admin" {
  bucket = google_storage_bucket.uploads.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.run_sa.email}"
}

# 2. Allow the Service Account to sign blobs (Required for Signed URLs)
# Granting at the Project level ensures the permission is correctly picked up by the Cloud Run runtime.
resource "google_project_iam_member" "run_sa_token_creator" {
  project = var.project_id
  role    = "roles/iam.serviceAccountTokenCreator"
  member  = "serviceAccount:${google_service_account.run_sa.email}"
}

# 3. Allow the Service Account to enqueue Cloud Tasks jobs and actAs itself for OIDC dispatch
resource "google_project_iam_member" "run_sa_cloudtasks_enqueuer" {
  project = var.project_id
  role    = "roles/cloudtasks.enqueuer"
  member  = "serviceAccount:${google_service_account.run_sa.email}"
}

resource "google_service_account_iam_member" "run_sa_self_act_as" {
  service_account_id = google_service_account.run_sa.name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.run_sa.email}"
}

# The API and HTTP worker share run_sa. Reconciliation only needs to know if a specific task exists.
resource "google_project_iam_custom_role" "task_lookup" {
  project     = var.project_id
  role_id     = "${replace(var.app_name, "-", "_")}_${replace(var.environment, "-", "_")}_task_get"
  title       = "Look up a named Cloud Task"
  permissions = ["cloudtasks.tasks.get"]
}

resource "google_cloud_tasks_queue_iam_member" "run_sa_task_lookup" {
  for_each = {
    activity_review        = google_cloud_tasks_queue.activity_review.name
    sensor_telemetry       = google_cloud_tasks_queue.sensor_telemetry.name
    analysis_summary       = google_cloud_tasks_queue.analysis_summary.name
    analysis_enrichment    = google_cloud_tasks_queue.analysis_enrichment.name
    hardsub_generate       = google_cloud_tasks_queue.hardsub_generate.name
    media_prepare_chunk    = google_cloud_tasks_queue.media_prepare_chunk.name
    media_prepare_analysis = google_cloud_tasks_queue.media_prepare_analysis.name
    pass2_poll             = google_cloud_tasks_queue.pass2_poll.name
    pass2_segment          = google_cloud_tasks_queue.pass2_segment.name
    video_finalize         = google_cloud_tasks_queue.video_finalize.name
    video_analysis         = google_cloud_tasks_queue.video_analysis.name
    chunk_analysis         = google_cloud_tasks_queue.chunk_analysis.name
    chunk_debug_reanalysis = google_cloud_tasks_queue.chunk_debug_reanalysis.name
    media_coordinate       = google_cloud_tasks_queue.media_coordinate.name
    injury_analysis        = google_cloud_tasks_queue.injury_analysis.name
  }
  project  = var.project_id
  location = var.region
  name     = each.value
  role     = google_project_iam_custom_role.task_lookup.name
  member   = "serviceAccount:${google_service_account.run_sa.email}"
}
