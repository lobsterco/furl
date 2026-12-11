output "cloud_run_url" {
  description = "Default Cloud Run HTTPS URL for furl-web."
  value       = google_cloud_run_v2_service.web.uri
}

output "artifact_registry_repo" {
  description = "Docker repository path for furl-web images."
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.furl.repository_id}"
}

output "wif_provider_name" {
  description = "Full Workload Identity Provider resource name for GitHub Actions GCP_WIF_PROVIDER."
  value       = google_iam_workload_identity_pool_provider.github.name
}

output "deployer_service_account" {
  description = "Service account email for deploy-web.yml."
  value       = google_service_account.deployer.email
}

output "tf_plan_service_account" {
  description = "Read-only service account email for PR terraform plan."
  value       = google_service_account.tf_plan.email
}

output "tf_apply_service_account" {
  description = "Main-only service account email for terraform apply."
  value       = google_service_account.tf_apply.email
}
