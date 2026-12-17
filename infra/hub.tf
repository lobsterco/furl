# Terraform resources for hub.furl.sh:
# - Stage 1 (`enable_hub = true`): GCP Cloud SQL Postgres 17 (lean control plane),
#   runtime service account + IAM, and Secret Manager secret shells.
# - Stage 2 (`enable_hub_service = true`, once secret versions are populated):
#   Cloud Run v2 service `furl-hub` backed by Cloudflare R2 + Cloud Run domain
#   mapping for `hub.furl.sh`.
# - Stage 3 (`enable_hub_dns_records = true`): Cloudflare DNS records for `hub.furl.sh`.

variable "enable_hub" {
  description = "Provision Cloud SQL Postgres 17, runtime SA, and Secret Manager secret shells for hub.furl.sh."
  type        = bool
  default     = true
}

variable "enable_hub_service" {
  description = "Provision Cloud Run v2 furl-hub and hub.furl.sh domain mapping (enable after populating the 4 Secret Manager secret versions)."
  type        = bool
  default     = true
}

variable "hub_domain" {
  description = "Subdomain served by furl-hub."
  type        = string
  default     = "hub.furl.sh"
}

variable "hub_initial_image" {
  description = "Bootstrap container image for Cloud Run furl-hub."
  type        = string
  default     = "us-central1-docker.pkg.dev/lobsterco-furl/furl/furl-hub:latest"
}

variable "hub_r2_bucket" {
  description = "Cloudflare R2 bucket name hosting managed Hub repositories (r2://<bucket>)."
  type        = string
  default     = "furl-hub-prod"
}

variable "hub_r2_account_id" {
  description = "Optional Cloudflare account ID for the Hub R2 bucket (auto-discovered from the furl.sh Cloudflare zone when empty)."
  type        = string
  default     = ""
}

variable "manage_cloudflare_r2" {
  description = "Manage the Cloudflare R2 bucket and CORS policy for hub.furl.sh in Terraform (requires Account: Workers R2 Storage: Edit on CLOUDFLARE_API_TOKEN)."
  type        = bool
  default     = true
}

variable "hub_r2_location" {
  description = "Best-effort Cloudflare R2 bucket location hint (enam, wnam, weur, eeur, apac, oc)."
  type        = string
  default     = "enam"
}

variable "hub_admin_emails" {
  description = "Comma-separated bootstrap admin emails (first signup bypasses invite gate and grants is_admin=true; verified GitHub OAuth emails also grant admin)."
  type        = string
  default     = "fivetentaylor@gmail.com,taylor@lobstercomputer.com"
}

variable "hub_sql_tier" {
  description = "Cloud SQL machine tier for the lean Hub control plane."
  type        = string
  default     = "db-f1-micro"
}

variable "hub_private_alpha" {
  description = "Require sign-in for all hub.furl.sh web pages and API routes (false allows public repos and OG unfurls while HUB_INVITE_ONLY gates signups)."
  type        = bool
  default     = false
}

variable "enable_hub_dns_records" {
  description = "Create Cloudflare DNS CNAME record for hub.furl.sh -> Cloud Run."
  type        = bool
  default     = true
}

variable "hub_cloudflare_proxied" {
  description = "Enable Cloudflare orange-cloud proxy for hub.furl.sh (keep false until Cloud Run finishes issuing its Google-managed TLS certificate)."
  type        = bool
  default     = false
}

variable "enable_hub_resend" {
  description = "Bind furl-hub-resend-api-key into Cloud Run furl-hub (enable after adding a version to Secret Manager secret furl-hub-resend-api-key)."
  type        = bool
  default     = true
}

variable "hub_email_from" {
  description = "Sender address for transactional Hub emails sent via Resend."
  type        = string
  default     = "furl Hub <noreply@mail.furl.sh>"
}

variable "enable_hub_github_oauth" {
  description = "Bind GitHub OAuth credentials into Cloud Run furl-hub (enable after setting hub_github_client_id and adding a version to furl-hub-github-client-secret)."
  type        = bool
  default     = true
}

variable "hub_github_client_id" {
  description = "GitHub OAuth App Client ID for hub.furl.sh."
  type        = string
  default     = "Ov23liLqzJT7ALm22lGA"
}

variable "enable_hub_slack_oauth" {
  description = "Bind Slack OAuth credentials into Cloud Run furl-hub (enable after adding a version to furl-hub-slack-client-secret)."
  type        = bool
  default     = false
}

variable "hub_slack_client_id" {
  description = "Slack OAuth App Client ID for 1-click Add to Slack on hub.furl.sh."
  type        = string
  default     = "11240094211271.12934616375397"
}

locals {
  hub_cf_account_id = var.hub_r2_account_id != "" ? var.hub_r2_account_id : (
    var.manage_cloudflare_dns && var.cloudflare_zone_id == "" ? data.cloudflare_zone.furl[0].account.id : ""
  )

  hub_apis = var.enable_hub ? toset([
    "sqladmin.googleapis.com",
    "secretmanager.googleapis.com",
  ]) : toset([])

  hub_secret_names = var.enable_hub ? toset([
    "furl-hub-database-url",
    "furl-hub-secret-key",
    "furl-hub-r2-access-key-id",
    "furl-hub-r2-secret-access-key",
    "furl-hub-resend-api-key",
    "furl-hub-github-client-secret",
    "furl-hub-slack-client-secret",
  ]) : toset([])
}

resource "google_project_service" "hub_apis" {
  for_each           = local.hub_apis
  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

resource "google_service_account" "hub_runtime" {
  count        = var.enable_hub ? 1 : 0
  project      = var.project_id
  account_id   = "furl-hub-runtime"
  display_name = "furl-hub Cloud Run runtime"
  depends_on   = [google_project_service.apis]
}

resource "google_service_account_iam_member" "deployer_act_as_hub_runtime" {
  count              = var.enable_hub ? 1 : 0
  service_account_id = google_service_account.hub_runtime[0].name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.deployer.email}"
}

resource "google_service_account_iam_member" "tf_apply_act_as_hub_runtime" {
  count              = var.enable_hub ? 1 : 0
  service_account_id = google_service_account.hub_runtime[0].name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.tf_apply.email}"
}

resource "google_project_iam_member" "hub_cloudsql_client" {
  count   = var.enable_hub ? 1 : 0
  project = var.project_id
  role    = "roles/cloudsql.client"
  member  = "serviceAccount:${google_service_account.hub_runtime[0].email}"
}

resource "google_secret_manager_secret" "hub" {
  for_each  = local.hub_secret_names
  project   = var.project_id
  secret_id = each.value

  replication {
    auto {}
  }

  depends_on = [
    google_project_service.hub_apis,
    google_project_iam_member.tf_apply_roles,
  ]
}

resource "google_secret_manager_secret_iam_member" "hub_accessor" {
  for_each  = local.hub_secret_names
  project   = var.project_id
  secret_id = google_secret_manager_secret.hub[each.key].secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.hub_runtime[0].email}"
}

resource "google_sql_database_instance" "hub" {
  count               = var.enable_hub ? 1 : 0
  project             = var.project_id
  name                = "furl-hub-pg"
  region              = var.region
  database_version    = "POSTGRES_17"
  deletion_protection = true

  settings {
    tier              = var.hub_sql_tier
    edition           = "ENTERPRISE"
    availability_type = "ZONAL"
    disk_autoresize   = true
    disk_size         = 10

    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true

      backup_retention_settings {
        retained_backups = 7
      }
    }

    maintenance_window {
      day  = 7
      hour = 9
    }
  }

  depends_on = [
    google_project_service.hub_apis,
    google_project_iam_member.tf_apply_roles,
  ]
}

resource "google_sql_database" "hub" {
  count    = var.enable_hub ? 1 : 0
  project  = var.project_id
  instance = google_sql_database_instance.hub[0].name
  name     = "furl_hub"
}

resource "cloudflare_r2_bucket" "hub" {
  count         = var.enable_hub && var.manage_cloudflare_r2 ? 1 : 0
  account_id    = local.hub_cf_account_id
  name          = var.hub_r2_bucket
  location      = var.hub_r2_location
  storage_class = "Standard"
  force_destroy = false
}

resource "cloudflare_r2_bucket_cors" "hub" {
  count       = var.enable_hub && var.manage_cloudflare_r2 ? 1 : 0
  account_id  = local.hub_cf_account_id
  bucket_name = cloudflare_r2_bucket.hub[0].name

  rules = [
    {
      id = "hub-browser-range-reads"
      allowed = {
        origins = ["https://${var.hub_domain}"]
        methods = ["GET", "HEAD"]
        headers = ["Range", "If-None-Match", "Content-Type"]
      }
      expose_headers  = ["ETag", "Content-Length", "Content-Range", "Accept-Ranges"]
      max_age_seconds = 3600
    }
  ]
}

resource "google_cloud_run_v2_service" "hub" {
  count               = var.enable_hub && var.enable_hub_service ? 1 : 0
  project             = var.project_id
  name                = "furl-hub"
  location            = var.region
  ingress             = "INGRESS_TRAFFIC_ALL"
  deletion_protection = false

  template {
    service_account                  = google_service_account.hub_runtime[0].email
    max_instance_request_concurrency = 80
    timeout                          = "60s"

    scaling {
      min_instance_count = 0
      max_instance_count = 10
    }

    volumes {
      name = "cloudsql"
      cloud_sql_instance {
        instances = [google_sql_database_instance.hub[0].connection_name]
      }
    }

    containers {
      image = var.hub_initial_image

      ports {
        container_port = 8080
      }

      volume_mounts {
        name       = "cloudsql"
        mount_path = "/cloudsql"
      }

      env {
        name  = "HUB_BASE_URL"
        value = "https://${var.hub_domain}"
      }
      env {
        name  = "HUB_MARKETING_URL"
        value = "https://${var.domain}"
      }
      env {
        name  = "HUB_STORAGE_URI"
        value = "r2://${var.hub_r2_bucket}"
      }
      env {
        name  = "R2_ACCOUNT_ID"
        value = local.hub_cf_account_id
      }
      env {
        name  = "HUB_INVITE_ONLY"
        value = "true"
      }
      env {
        name  = "HUB_PRIVATE_ALPHA"
        value = tostring(var.hub_private_alpha)
      }
      env {
        name  = "HUB_ADMIN_EMAILS"
        value = var.hub_admin_emails
      }
      env {
        name  = "HUB_EMAIL_FROM"
        value = var.hub_email_from
      }
      dynamic "env" {
        for_each = var.enable_hub_resend ? [1] : []
        content {
          name = "HUB_RESEND_API_KEY"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.hub["furl-hub-resend-api-key"].secret_id
              version = "latest"
            }
          }
        }
      }
      dynamic "env" {
        for_each = var.enable_hub_github_oauth ? [1] : []
        content {
          name  = "HUB_GITHUB_CLIENT_ID"
          value = var.hub_github_client_id
        }
      }
      dynamic "env" {
        for_each = var.enable_hub_github_oauth ? [1] : []
        content {
          name = "HUB_GITHUB_CLIENT_SECRET"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.hub["furl-hub-github-client-secret"].secret_id
              version = "latest"
            }
          }
        }
      }
      dynamic "env" {
        for_each = var.enable_hub_slack_oauth ? [1] : []
        content {
          name  = "HUB_SLACK_CLIENT_ID"
          value = var.hub_slack_client_id
        }
      }
      dynamic "env" {
        for_each = var.enable_hub_slack_oauth ? [1] : []
        content {
          name = "HUB_SLACK_CLIENT_SECRET"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.hub["furl-hub-slack-client-secret"].secret_id
              version = "latest"
            }
          }
        }
      }
      env {
        name = "DATABASE_URL"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.hub["furl-hub-database-url"].secret_id
            version = "latest"
          }
        }
      }
      env {
        name = "HUB_SECRET_KEY"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.hub["furl-hub-secret-key"].secret_id
            version = "latest"
          }
        }
      }
      env {
        name = "R2_ACCESS_KEY_ID"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.hub["furl-hub-r2-access-key-id"].secret_id
            version = "latest"
          }
        }
      }
      env {
        name = "R2_SECRET_ACCESS_KEY"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.hub["furl-hub-r2-secret-access-key"].secret_id
            version = "latest"
          }
        }
      }

      resources {
        limits = {
          cpu    = "1"
          memory = "1Gi"
        }
        cpu_idle          = true
        startup_cpu_boost = true
      }

      startup_probe {
        http_get {
          path = "/healthz"
          port = 8080
        }
        period_seconds    = 2
        timeout_seconds   = 2
        failure_threshold = 10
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
    ignore_changes = [
      template[0].containers[0].image,
      client,
      client_version,
      scaling,
    ]
  }

  depends_on = [
    google_project_service.hub_apis,
    google_project_iam_member.hub_cloudsql_client,
    google_secret_manager_secret_iam_member.hub_accessor,
    google_service_account_iam_member.tf_apply_act_as_hub_runtime,
    google_sql_database.hub,
  ]
}

resource "google_cloud_run_v2_job" "hub_migrate" {
  count               = var.enable_hub && var.enable_hub_service ? 1 : 0
  project             = var.project_id
  name                = "furl-hub-migrate"
  location            = var.region
  deletion_protection = false

  template {
    task_count = 1

    template {
      service_account = google_service_account.hub_runtime[0].email
      max_retries     = 0
      timeout         = "120s"

      volumes {
        name = "cloudsql"
        cloud_sql_instance {
          instances = [google_sql_database_instance.hub[0].connection_name]
        }
      }

      containers {
        image = var.hub_initial_image
        args  = ["migrate"]

        volume_mounts {
          name       = "cloudsql"
          mount_path = "/cloudsql"
        }

        env {
          name = "DATABASE_URL"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.hub["furl-hub-database-url"].secret_id
              version = "latest"
            }
          }
        }

        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }
      }
    }
  }

  lifecycle {
    ignore_changes = [
      template[0].template[0].containers[0].image,
      client,
      client_version,
    ]
  }

  depends_on = [
    google_project_service.hub_apis,
    google_project_iam_member.hub_cloudsql_client,
    google_secret_manager_secret_iam_member.hub_accessor,
    google_service_account_iam_member.tf_apply_act_as_hub_runtime,
    google_sql_database.hub,
  ]
}

resource "google_cloud_run_v2_service_iam_member" "hub_public" {
  count    = var.enable_hub && var.enable_hub_service ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_service.hub[0].name
  role     = "roles/run.invoker"
  member   = "allUsers"

  depends_on = [google_org_policy_policy.allow_public_invoker]
}

resource "google_cloud_run_domain_mapping" "hub" {
  count    = var.enable_hub && var.enable_hub_service ? 1 : 0
  project  = var.project_id
  location = var.region
  name     = var.hub_domain

  metadata {
    namespace = var.project_id
  }

  spec {
    route_name = google_cloud_run_v2_service.hub[0].name
  }

  depends_on = [google_cloud_run_v2_service.hub]
}

resource "cloudflare_dns_record" "cloud_run_hub" {
  count   = var.enable_hub && var.enable_hub_service && var.manage_cloudflare_dns && var.enable_hub_dns_records ? 1 : 0
  zone_id = local.cf_zone_id
  name    = var.hub_domain
  type    = "CNAME"
  content = "ghs.googlehosted.com"
  ttl     = var.hub_cloudflare_proxied ? 1 : 300
  proxied = var.hub_cloudflare_proxied
  comment = "Managed by furl/infra Terraform -> Cloud Run furl-hub"

  depends_on = [google_cloud_run_domain_mapping.hub]
}

output "hub_cloud_run_url" {
  description = "Default Cloud Run HTTPS URL for furl-hub (when enable_hub_service = true)."
  value       = var.enable_hub && var.enable_hub_service ? google_cloud_run_v2_service.hub[0].uri : ""
}

output "hub_cloudsql_connection_name" {
  description = "Cloud SQL connection name for furl-hub Postgres 17 (when enable_hub = true)."
  value       = var.enable_hub ? google_sql_database_instance.hub[0].connection_name : ""
}

output "hub_r2_bucket" {
  description = "Cloudflare R2 bucket name managed for hub.furl.sh."
  value       = var.enable_hub && var.manage_cloudflare_r2 ? cloudflare_r2_bucket.hub[0].name : var.hub_r2_bucket
}

output "hub_r2_account_id" {
  description = "Cloudflare account ID hosting the Hub R2 bucket."
  value       = var.enable_hub ? local.hub_cf_account_id : ""
}
