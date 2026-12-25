locals {
  alert_email_trimmed = trimspace(var.alert_email)
  alerts_enabled      = local.alert_email_trimmed != ""
  crash_metric_name   = "${replace(var.app_name, "-", "_")}_cloud_run_container_exits_${var.environment}"
}

resource "google_monitoring_notification_channel" "email" {
  count        = local.alerts_enabled ? 1 : 0
  display_name = "${var.app_name}-${var.environment}-alerts-email"
  type         = "email"

  labels = {
    email_address = local.alert_email_trimmed
  }

  depends_on = [google_project_service.apis["monitoring.googleapis.com"]]
}

resource "google_logging_metric" "cloud_run_container_exits" {
  count       = local.alerts_enabled ? 1 : 0
  name        = local.crash_metric_name
  description = "Counts abnormal Cloud Run container exits, OOMs, and startup failures across services, worker pools, and jobs."

  filter = <<-EOT
    (resource.type="cloud_run_revision" OR resource.type="cloud_run_worker_pool" OR resource.type="cloud_run_job")
    AND logName:"run.googleapis.com%2Fvarlog%2Fsystem"
    AND (
      (textPayload:"Container called exit(" AND NOT textPayload:"Container called exit(0)")
      OR textPayload:"Memory limit of"
      OR textPayload:"terminated because"
      OR textPayload:"failed to start"
    )
  EOT

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }

  depends_on = [google_project_service.apis["logging.googleapis.com"]]
}

resource "google_monitoring_alert_policy" "cloud_run_crash_loop" {
  count        = local.alerts_enabled ? 1 : 0
  display_name = "[${var.app_name}-${var.environment}] Cloud Run container crash loop (>=5 exits / 5m)"
  combiner     = "OR"
  severity     = "CRITICAL"

  notification_channels = [google_monitoring_notification_channel.email[0].name]

  alert_strategy {
    auto_close = "1800s"
  }

  conditions {
    display_name = "Cloud Run Service abnormal exits >= 5 in 5m"
    condition_threshold {
      filter          = "metric.type = \"logging.googleapis.com/user/${google_logging_metric.cloud_run_container_exits[0].name}\" AND resource.type = \"cloud_run_revision\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 4

      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = ["resource.label.service_name"]
      }

      trigger {
        count = 1
      }
    }
  }

  conditions {
    display_name = "Cloud Run Worker Pool abnormal exits >= 5 in 5m"
    condition_threshold {
      filter          = "metric.type = \"logging.googleapis.com/user/${google_logging_metric.cloud_run_container_exits[0].name}\" AND resource.type = \"cloud_run_worker_pool\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 4

      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = ["resource.label.worker_pool_name"]
      }

      trigger {
        count = 1
      }
    }
  }

  conditions {
    display_name = "Cloud Run Job abnormal exits >= 5 in 5m"
    condition_threshold {
      filter          = "metric.type = \"logging.googleapis.com/user/${google_logging_metric.cloud_run_container_exits[0].name}\" AND resource.type = \"cloud_run_job\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 4

      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = ["resource.label.job_name"]
      }

      trigger {
        count = 1
      }
    }
  }

  documentation {
    mime_type = "text/markdown"
    content   = <<-EOT
      Abnormal Cloud Run container exits/OOMs/startup failures reached >= 5 in 5 minutes.

      1. Check Cloud Run system logs (`run.googleapis.com/varlog/system` and `stderr`) for `exit(1)`, missing env vars, or OOM (`Memory limit of`).
      2. Confirm no retired Worker Pool was accidentally recreated:
         ```bash
         gcloud beta run worker-pools list --region=${var.region} --project=${var.project_id}
         ```
    EOT
  }

  depends_on = [
    google_project_service.apis["monitoring.googleapis.com"],
    google_logging_metric.cloud_run_container_exits,
  ]
}

resource "google_monitoring_alert_policy" "retired_worker_pool_activity" {
  count        = local.alerts_enabled && !var.enable_redis_fallback ? 1 : 0
  display_name = "[${var.app_name}-${var.environment}] Retired Cloud Run Worker Pool created or updated"
  combiner     = "OR"
  severity     = "CRITICAL"

  notification_channels = [google_monitoring_notification_channel.email[0].name]

  conditions {
    display_name = "Cloud Run Worker Pool create or update audit log"
    condition_matched_log {
      filter = <<-EOT
        protoPayload.serviceName="run.googleapis.com"
        AND (
          protoPayload.methodName="google.cloud.run.v2.WorkerPools.CreateWorkerPool"
          OR protoPayload.methodName="google.cloud.run.v2.WorkerPools.UpdateWorkerPool"
        )
      EOT

      label_extractors = {
        method    = "EXTRACT(protoPayload.methodName)"
        resource  = "EXTRACT(protoPayload.resourceName)"
        principal = "EXTRACT(protoPayload.authenticationInfo.principalEmail)"
      }
    }
  }

  alert_strategy {
    auto_close = "1800s"
    notification_rate_limit {
      period = "300s"
    }
  }

  documentation {
    mime_type = "text/markdown"
    content   = <<-EOT
      A Cloud Run Worker Pool was created or updated while Zero-Redis (`enable_redis_fallback = false`) is active.
      The legacy `wod-strategist-worker-dev` pool is retired; recreating it with empty env vars causes a 2-second crash loop and runaway instance-based billing.

      Check and remove immediately:
      ```bash
      gcloud beta run worker-pools list --region=${var.region} --project=${var.project_id}
      gcloud beta run worker-pools delete <WORKER_POOL_NAME> --region=${var.region} --project=${var.project_id}
      ```
    EOT
  }

  depends_on = [google_project_service.apis["monitoring.googleapis.com"]]
}

resource "google_monitoring_alert_policy" "cloud_run_daily_cpu_spike" {
  count        = local.alerts_enabled ? 1 : 0
  display_name = "[${var.app_name}-${var.environment}] Daily Cloud Run CPU usage spike (24h)"
  combiner     = "OR"
  severity     = "WARNING"

  notification_channels = [google_monitoring_notification_channel.email[0].name]

  alert_strategy {
    auto_close = "86400s"
  }

  conditions {
    display_name = "Cloud Run Services 24h CPU allocation > ${var.alert_daily_cloud_run_vcpu_seconds} vCPU-s"
    condition_threshold {
      filter          = "metric.type = \"run.googleapis.com/container/cpu/allocation_time\" AND resource.type = \"cloud_run_revision\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = var.alert_daily_cloud_run_vcpu_seconds

      aggregations {
        alignment_period     = "86400s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
      }

      trigger {
        count = 1
      }
    }
  }

  conditions {
    display_name = "Cloud Run Jobs 24h CPU allocation > 10000 vCPU-s"
    condition_threshold {
      filter          = "metric.type = \"run.googleapis.com/container/cpu/allocation_time\" AND resource.type = \"cloud_run_job\""
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = 10000

      aggregations {
        alignment_period     = "86400s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
      }

      trigger {
        count = 1
      }
    }
  }

  documentation {
    mime_type = "text/markdown"
    content   = <<-EOT
      24-hour rolling Cloud Run CPU allocation exceeded the normal baseline (~16,000 vCPU-s/day even with a 50-minute WOD).

      Check Cloud Run metrics and logs for retry storms, runaway jobs, or unexpected traffic spikes.
      Adjust `alert_daily_cloud_run_vcpu_seconds` in `infra/terraform.tfvars` if baseline traffic grows.
    EOT
  }

  depends_on = [google_project_service.apis["monitoring.googleapis.com"]]
}

resource "google_monitoring_alert_policy" "gemini_daily_requests_spike" {
  count        = local.alerts_enabled ? 1 : 0
  display_name = "[${var.app_name}-${var.environment}] Daily Gemini API generation requests spike (24h)"
  combiner     = "OR"
  severity     = "WARNING"

  notification_channels = [google_monitoring_notification_channel.email[0].name]

  alert_strategy {
    auto_close = "86400s"
  }

  conditions {
    display_name = "Gemini API 24h GenerateContent requests > ${var.alert_daily_gemini_generate_requests}"
    condition_threshold {
      filter          = "metric.type = \"serviceruntime.googleapis.com/api/request_count\" AND resource.type = \"consumed_api\" AND resource.labels.service = \"generativelanguage.googleapis.com\" AND resource.labels.method = ends_with(\"GenerateContent\")"
      duration        = "0s"
      comparison      = "COMPARISON_GT"
      threshold_value = var.alert_daily_gemini_generate_requests

      aggregations {
        alignment_period     = "86400s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
      }

      trigger {
        count = 1
      }
    }
  }

  documentation {
    mime_type = "text/markdown"
    content   = <<-EOT
      24-hour rolling Gemini API generation requests (`GenerateContent`, `StreamGenerateContent`, `BatchGenerateContent`) exceeded the normal baseline (40-100 requests/day).

      1. Check `token_usages` and `worker_http` logs for retry loops or runaway polling.
      2. If migrating OpenAI chunk tasks to Gemini later, raise `alert_daily_gemini_generate_requests` in `infra/terraform.tfvars` (e.g., 600-800).
    EOT
  }

  depends_on = [google_project_service.apis["monitoring.googleapis.com"]]
}
