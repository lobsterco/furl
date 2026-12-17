variable "project_id" {
  description = "Dedicated GCP project ID hosting furl.sh."
  type        = string
  default     = "lobsterco-furl"
}

variable "region" {
  description = "Primary GCP region for Cloud Run and Artifact Registry."
  type        = string
  default     = "us-central1"
}

variable "github_repository" {
  description = "GitHub repository authorized via Workload Identity Federation (owner/repo)."
  type        = string
  default     = "lobsterco/furl"
}

variable "hub_github_repository" {
  description = "Private GitHub repository hosting furl-hub, infra, and web authorized via Workload Identity Federation (owner/repo)."
  type        = string
  default     = "lobsterco/furl-hub"
}

variable "domain" {
  description = "Apex domain served by furl-web."
  type        = string
  default     = "furl.sh"
}

variable "manage_cloudflare_dns" {
  description = "Manage Cloudflare DNS records for var.domain in this Terraform root."
  type        = bool
  default     = true
}

variable "cloudflare_zone_id" {
  description = "Optional Cloudflare zone ID for var.domain (auto-discovered by name when empty)."
  type        = string
  default     = ""
}

variable "google_site_verification_txt" {
  description = "Google Search Console TXT token (google-site-verification=...) for verifying furl.sh before enabling Cloud Run domain mapping."
  type        = string
  default     = ""
}

variable "enable_domain_mapping" {
  description = "Create Cloud Run domain mapping for furl.sh (enable after verifying domain ownership and adding furl-tf-apply as Verified Owner in Google Search Console)."
  type        = bool
  default     = true
}

variable "enable_apex_dns_records" {
  description = "Create Cloudflare A/AAAA DNS records from Cloud Run domain mapping status (enable after enable_domain_mapping has been applied so status.resource_records is known in state)."
  type        = bool
  default     = true
}

variable "cloudflare_proxied" {
  description = "Enable Cloudflare orange-cloud proxy once Cloud Run has issued its managed TLS certificate."
  type        = bool
  default     = true
}

variable "latest_furl_release" {
  description = "Default release tag embedded into https://furl.sh/install.sh."
  type        = string
  default     = "v0.5.1"
}

variable "hub_url" {
  description = "Hub base URL advertised in the furl.sh navbar CTA."
  type        = string
  default     = "https://hub.furl.sh"
}

variable "initial_image" {
  description = "Bootstrap container image for Cloud Run (subsequent deploys are managed by deploy-web.yml via image digest)."
  type        = string
  default     = "us-central1-docker.pkg.dev/lobsterco-furl/furl/furl-web:latest"
}
