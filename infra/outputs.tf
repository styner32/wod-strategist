output "api_url" {
  value = google_cloud_run_v2_service.api.uri
}

output "artifact_registry_repo" {
  value = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.repo.name}"
}

output "db_instance_connection_name" {
  value = google_sql_database_instance.postgres.connection_name
}

output "vpc_connector" {
  value = google_vpc_access_connector.connector.id
}

output "worker_http_url" {
  value = google_cloud_run_v2_service.worker_http.uri
}

output "activity_review_queue_path" {
  value = "projects/${var.project_id}/locations/${var.region}/queues/${google_cloud_tasks_queue.activity_review.name}"
}

output "sensor_telemetry_queue_path" {
  value = google_cloud_tasks_queue.sensor_telemetry.id
}

output "analysis_summary_queue_path" {
  value = google_cloud_tasks_queue.analysis_summary.id
}

output "hardsub_generate_queue_path" {
  value = google_cloud_tasks_queue.hardsub_generate.id
}

output "media_prepare_chunk_queue_path" {
  value = google_cloud_tasks_queue.media_prepare_chunk.id
}

output "merge_job_name" {
  value = one(google_cloud_run_v2_job.media_merge[*].id)
}
