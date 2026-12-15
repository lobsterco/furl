locals {
  required_apis = toset([
    "artifactregistry.googleapis.com",
    "cloudresourcemanager.googleapis.com",
    "iam.googleapis.com",
    "iamcredentials.googleapis.com",
    "orgpolicy.googleapis.com",
    "run.googleapis.com",
    "serviceusage.googleapis.com",
    "sts.googleapis.com",
  ])
}

resource "google_project_service" "apis" {
  for_each           = local.required_apis
  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# Docker image repository for furl-web.
resource "google_artifact_registry_repository" "furl" {
  project       = var.project_id
  location      = var.region
  repository_id = "furl"
  description   = "Container images for furl.sh"
  format        = "DOCKER"

  cleanup_policies {
    id     = "delete-old-unkept"
    action = "DELETE"
    condition {
      older_than = "2592000s" # 30 days
    }
  }

  cleanup_policies {
    id     = "keep-recent-10"
    action = "KEEP"
    most_recent_versions {
      keep_count = 10
    }
  }

  depends_on = [google_project_service.apis]
}

# Dedicated runtime identity for the furl-web Cloud Run service (zero extra roles
# until Cloud SQL Postgres is attached).
resource "google_service_account" "web_runtime" {
  project      = var.project_id
  account_id   = "furl-web-runtime"
  display_name = "furl-web Cloud Run runtime"

  depends_on = [google_project_service.apis]
}

resource "google_cloud_run_v2_service" "web" {
  project             = var.project_id
  name                = "furl-web"
  location            = var.region
  ingress             = "INGRESS_TRAFFIC_ALL"
  deletion_protection = false

  template {
    service_account                  = google_service_account.web_runtime.email
    max_instance_request_concurrency = 80
    timeout                          = "30s"

    scaling {
      min_instance_count = 0
      max_instance_count = 5
    }

    containers {
      image = var.initial_image

      ports {
        container_port = 8080
      }

      env {
        name  = "FURL_LATEST_RELEASE"
        value = var.latest_furl_release
      }

      env {
        name  = "FURL_HUB_URL"
        value = var.hub_url
      }

      resources {
        limits = {
          cpu    = "1"
          memory = "256Mi"
        }
        cpu_idle          = true
        startup_cpu_boost = true
      }

      startup_probe {
        http_get {
          path = "/healthz"
          port = 8080
        }
        initial_delay_seconds = 0
        period_seconds        = 2
        timeout_seconds       = 2
        failure_threshold     = 5
      }

      liveness_probe {
        http_get {
          path = "/healthz"
          port = 8080
        }
        period_seconds    = 30
        timeout_seconds   = 2
        failure_threshold = 3
      }
    }
  }

  lifecycle {
    # deploy-web.yml rolls out new immutable image digests on pushes to main
    # without creating Terraform drift.
    ignore_changes = [
      template[0].containers[0].image,
      client,
      client_version,
      scaling,
    ]
  }

  depends_on = [
    google_project_service.apis,
    google_artifact_registry_repository.furl,
  ]
}

# Allow public unauthenticated Cloud Run traffic (allUsers) on this isolated
# project only, overriding the org-level Domain Restricted Sharing policy.
resource "google_org_policy_policy" "allow_public_invoker" {
  name   = "projects/${var.project_id}/policies/iam.allowedPolicyMemberDomains"
  parent = "projects/${var.project_id}"

  spec {
    rules {
      allow_all = "TRUE"
    }
  }

  depends_on = [google_project_service.apis]
}

# Public HTTP access for furl.sh.
resource "google_cloud_run_v2_service_iam_member" "web_public" {
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_service.web.name
  role     = "roles/run.invoker"
  member   = "allUsers"

  depends_on = [google_org_policy_policy.allow_public_invoker]
}

# Custom apex domain mapping (enabled after Google Search Console TXT verification).
resource "google_cloud_run_domain_mapping" "apex" {
  count    = var.enable_domain_mapping ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = var.domain

  metadata {
    namespace = var.project_id
  }

  spec {
    route_name = google_cloud_run_v2_service.web.name
  }

  depends_on = [google_cloud_run_v2_service.web]
}
