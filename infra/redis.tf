# Cloud Memorystore (Redis)
moved {
  from = google_redis_instance.cache
  to   = google_redis_instance.cache[0]
}

resource "google_redis_instance" "cache" {
  count          = var.enable_redis_fallback ? 1 : 0
  name           = "${var.app_name}-redis-${var.environment}"
  tier           = "BASIC"
  memory_size_gb = 1
  region         = var.region

  authorized_network = google_compute_network.vpc.id
  connect_mode       = "PRIVATE_SERVICE_ACCESS"

  redis_version = "REDIS_7_0"

  depends_on = [google_service_networking_connection.private_vpc_connection]
}
