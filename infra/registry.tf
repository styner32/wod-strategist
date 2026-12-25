# Artifact Registry
resource "google_artifact_registry_repository" "repo" {
  location               = var.region
  repository_id          = "${var.app_name}-repo-${var.environment}"
  description            = "Docker repository for ${var.app_name}"
  format                 = "DOCKER"
  cleanup_policy_dry_run = false

  cleanup_policies {
    id     = "keep-latest-tag"
    action = "KEEP"
    condition {
      tag_state    = "TAGGED"
      tag_prefixes = ["latest"]
    }
  }

  cleanup_policies {
    id     = "keep-recent-versions"
    action = "KEEP"
    most_recent_versions {
      keep_count            = 5
      package_name_prefixes = ["api", "worker", "migrate"]
    }
  }

  cleanup_policies {
    id     = "delete-untagged-7d"
    action = "DELETE"
    condition {
      tag_state  = "UNTAGGED"
      older_than = "604800s" # 7 days
    }
  }

  cleanup_policies {
    id     = "delete-old-tagged-14d"
    action = "DELETE"
    condition {
      tag_state  = "TAGGED"
      older_than = "1209600s" # 14 days
    }
  }

  depends_on = [google_project_service.apis]
}
