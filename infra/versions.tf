terraform {
  required_version = ">= 1.10.0"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.30"
    }
    cloudflare = {
      source  = "cloudflare/cloudflare"
      version = "~> 5.5"
    }
  }

  backend "gcs" {
    bucket = "lobsterco-furl-tfstate"
    prefix = "furl-sh"
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

# Reads CLOUDFLARE_API_TOKEN from the environment (zone-scoped to furl.sh).
provider "cloudflare" {}
