# Keyless GitHub Actions -> Google Cloud trust via Workload Identity Federation.
# Zero long-lived GCP JSON keys are ever created or stored in GitHub Secrets.

resource "google_iam_workload_identity_pool" "github" {
  project                   = var.project_id
  workload_identity_pool_id = "github-actions"
  display_name              = "GitHub Actions"
  description               = "OIDC trust pool for ${var.github_repository}"

  depends_on = [google_project_service.apis]
}

resource "google_iam_workload_identity_pool_provider" "github" {
  project                            = var.project_id
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github-oidc"
  display_name                       = "GitHub OIDC"

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }

  attribute_mapping = {
    "google.subject"           = "assertion.sub"
    "attribute.repository"     = "assertion.repository"
    "attribute.ref"            = "assertion.ref"
    "attribute.repository_ref" = "assertion.repository + ':' + assertion.ref"
    "attribute.actor"          = "assertion.actor"
    "attribute.event_name"     = "assertion.event_name"
  }

  # Hard gate at the provider level: only tokens minted for authorized repos (never pull_request_target) are accepted.
  attribute_condition = "(assertion.repository == '${var.github_repository}' || assertion.repository == '${var.hub_github_repository}') && assertion.event_name != 'pull_request_target'"
}

# 1. App deployer SA — used by deploy-web.yml and deploy-hub.yml on pushes to main.
resource "google_service_account" "deployer" {
  project      = var.project_id
  account_id   = "furl-deployer"
  display_name = "furl-web GitHub Actions deployer"

  depends_on = [google_project_service.apis]
}

resource "google_service_account_iam_member" "deployer_wif_main" {
  service_account_id = google_service_account.deployer.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_ref/${var.github_repository}:refs/heads/main"
}

resource "google_service_account_iam_member" "deployer_wif_main_hub" {
  service_account_id = google_service_account.deployer.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_ref/${var.hub_github_repository}:refs/heads/main"
}

resource "google_artifact_registry_repository_iam_member" "deployer_ar_writer" {
  project    = var.project_id
  location   = var.region
  repository = google_artifact_registry_repository.furl.name
  role       = "roles/artifactregistry.writer"
  member     = "serviceAccount:${google_service_account.deployer.email}"
}

resource "google_project_iam_member" "deployer_run_developer" {
  project = var.project_id
  role    = "roles/run.developer"
  member  = "serviceAccount:${google_service_account.deployer.email}"
}

resource "google_service_account_iam_member" "deployer_act_as_runtime" {
  service_account_id = google_service_account.web_runtime.name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.deployer.email}"
}

# 2. Terraform plan SA — read-only, usable from pull requests in lobsterco/furl.
resource "google_service_account" "tf_plan" {
  project      = var.project_id
  account_id   = "furl-tf-plan"
  display_name = "furl Terraform plan (read-only)"

  depends_on = [google_project_service.apis]
}

resource "google_service_account_iam_member" "tf_plan_wif" {
  service_account_id = google_service_account.tf_plan.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository/${var.github_repository}"
}

resource "google_service_account_iam_member" "tf_plan_wif_hub" {
  service_account_id = google_service_account.tf_plan.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository/${var.hub_github_repository}"
}

resource "google_project_iam_member" "tf_plan_viewer" {
  project = var.project_id
  role    = "roles/viewer"
  member  = "serviceAccount:${google_service_account.tf_plan.email}"
}

resource "google_project_iam_member" "tf_plan_iam_reviewer" {
  project = var.project_id
  role    = "roles/iam.securityReviewer"
  member  = "serviceAccount:${google_service_account.tf_plan.email}"
}

resource "google_project_iam_member" "tf_plan_orgpolicy_viewer" {
  project = var.project_id
  role    = "roles/orgpolicy.policyViewer"
  member  = "serviceAccount:${google_service_account.tf_plan.email}"
}

resource "google_storage_bucket_iam_member" "tf_plan_state_read" {
  bucket = "${var.project_id}-tfstate"
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.tf_plan.email}"
}

# 3. Terraform apply SA — strictly restricted to pushes on refs/heads/main.
resource "google_service_account" "tf_apply" {
  project      = var.project_id
  account_id   = "furl-tf-apply"
  display_name = "furl Terraform apply (main only)"

  depends_on = [google_project_service.apis]
}

resource "google_service_account_iam_member" "tf_apply_wif_main" {
  service_account_id = google_service_account.tf_apply.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_ref/${var.github_repository}:refs/heads/main"
}

resource "google_service_account_iam_member" "tf_apply_wif_main_hub" {
  service_account_id = google_service_account.tf_apply.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_ref/${var.hub_github_repository}:refs/heads/main"
}

resource "google_project_iam_member" "tf_apply_roles" {
  for_each = toset([
    "roles/artifactregistry.admin",
    "roles/cloudsql.admin",
    "roles/iam.securityAdmin",
    "roles/iam.serviceAccountAdmin",
    "roles/iam.workloadIdentityPoolAdmin",
    "roles/monitoring.editor",
    "roles/orgpolicy.policyViewer",
    "roles/run.admin",
    "roles/secretmanager.admin",
    "roles/serviceusage.serviceUsageAdmin",
  ])
  project = var.project_id
  role    = each.value
  member  = "serviceAccount:${google_service_account.tf_apply.email}"
}

resource "google_service_account_iam_member" "tf_apply_act_as_runtime" {
  service_account_id = google_service_account.web_runtime.name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.tf_apply.email}"
}

resource "google_storage_bucket_iam_member" "tf_apply_state_admin" {
  bucket = "${var.project_id}-tfstate"
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.tf_apply.email}"
}
