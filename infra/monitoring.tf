# Cloud Monitoring uptime checks for the public furl.sh and hub.furl.sh
# health endpoints.

resource "google_project_service" "monitoring" {
  project            = var.project_id
  service            = "monitoring.googleapis.com"
  disable_on_destroy = false
}

resource "google_monitoring_uptime_check_config" "web" {
  project      = var.project_id
  display_name = "${var.domain} /health"
  timeout      = "10s"
  period       = "60s"

  http_check {
    path         = "/health"
    port         = 443
    use_ssl      = true
    validate_ssl = true
  }

  monitored_resource {
    type = "uptime_url"
    labels = {
      project_id = var.project_id
      host       = var.domain
    }
  }

  content_matchers {
    content = "ok"
    matcher = "CONTAINS_STRING"
  }

  depends_on = [google_project_service.monitoring, google_project_iam_member.tf_apply_roles]
}

resource "google_monitoring_uptime_check_config" "hub" {
  count        = var.enable_hub_service ? 1 : 0
  project      = var.project_id
  display_name = "${var.hub_domain} /health"
  timeout      = "10s"
  period       = "60s"

  http_check {
    path         = "/health"
    port         = 443
    use_ssl      = true
    validate_ssl = true
  }

  monitored_resource {
    type = "uptime_url"
    labels = {
      project_id = var.project_id
      host       = var.hub_domain
    }
  }

  content_matchers {
    content = "ok"
    matcher = "CONTAINS_STRING"
  }

  depends_on = [google_project_service.monitoring, google_project_iam_member.tf_apply_roles]
}
