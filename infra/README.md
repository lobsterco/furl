# `infra/` — Terraform for `furl.sh`

Self-contained Terraform root managing **`lobsterco-furl`** (dedicated GCP project isolated from Ocean) and **`furl.sh`** DNS on Cloudflare:

- **Google Cloud (`gcp.tf`):** Artifact Registry (`furl`), Cloud Run v2 (`furl-web`, public HTTPS, `/healthz` probes, scales to 0), and optional Cloud Run domain mapping for `furl.sh`.
- **Keyless GitHub OIDC (`wif.tf`):** Workload Identity Pool & Provider restricted strictly to `lobsterco/furl`, with three least-privilege service accounts:
  - `furl-deployer` (`refs/heads/main` only) — builds/pushes `furl-web` images and updates Cloud Run in `deploy-web.yml`.
  - `furl-tf-plan` (read-only) — runs `terraform plan` on PRs in `terraform.yml`.
  - `furl-tf-apply` (`refs/heads/main` only) — runs `terraform apply` on pushes to `main` in `terraform.yml`.
- **Cloudflare DNS (`cloudflare.tf`):** manages `furl.sh` Google Search Console TXT verification and Cloud Run apex A/AAAA records.

## One-time bootstrap (takes ~3 minutes)

After this bootstrap, **all future infra and web deploys run automatically in GitHub Actions** with zero GCP keys and only one `furl.sh`-scoped Cloudflare token in GitHub Secrets.

### 1. Create the dedicated GCP project & Terraform state bucket

```sh
# Find your billing account ID:
gcloud billing accounts list

# Create the isolated project and link billing:
gcloud projects create lobsterco-furl --name="furl"
gcloud billing projects link lobsterco-furl --billing-account="<BILLING_ACCOUNT_ID>"

# Create the versioned GCS Terraform state bucket:
gcloud storage buckets create gs://lobsterco-furl-tfstate \
  --project=lobsterco-furl \
  --location=us-central1 \
  --uniform-bucket-level-access
gcloud storage buckets update gs://lobsterco-furl-tfstate --versioning
```

### 2. Push the initial `furl-web` image & run the first `terraform apply`

```sh
# Enable Artifact Registry and push the bootstrap container image:
gcloud services enable artifactregistry.googleapis.com --project=lobsterco-furl
gcloud artifacts repositories create furl \
  --project=lobsterco-furl --location=us-central1 --repository-format=docker || true
gcloud auth configure-docker us-central1-docker.pkg.dev --quiet
docker build --platform linux/amd64 -t us-central1-docker.pkg.dev/lobsterco-furl/furl/furl-web:latest ./web
docker push us-central1-docker.pkg.dev/lobsterco-furl/furl/furl-web:latest

# Import the bootstrap Artifact Registry repo into Terraform and apply:
cd infra
export CLOUDFLARE_API_TOKEN="<zone-scoped-furl.sh-dns-token>"
mise exec -- terraform init
mise exec -- terraform import google_artifact_registry_repository.furl projects/lobsterco-furl/locations/us-central1/repositories/furl
mise exec -- terraform apply
```

### 3. Configure GitHub Actions secret & repo variables (one time)

```sh
# One scoped Cloudflare token (Zone:Read + Zone:DNS:Edit for furl.sh ONLY):
gh secret set CLOUDFLARE_API_TOKEN --repo lobsterco/furl

# Non-secret GCP Workload Identity Provider resource name from `terraform output -raw wif_provider_name`:
gh variable set GCP_WIF_PROVIDER --repo lobsterco/furl --body "$(cd infra && mise exec -- terraform output -raw wif_provider_name)"
```

### 4. Verify `furl.sh` and turn on custom domain mapping

1. In [Google Search Console](https://search.google.com/search-console) (or `gcloud domains verify furl.sh`), copy the `google-site-verification=...` TXT token.
2. Set `google_site_verification_txt` in `infra/variables.tf` (or `infra/terraform.tfvars`), push to `main` so `terraform.yml` creates the TXT record in Cloudflare, and click **Verify** in Google Search Console.
3. In Google Search Console (**Settings → Users and permissions → Add user** or Webmaster Central), add `furl-tf-apply@lobsterco-furl.iam.gserviceaccount.com` as a **Verified Owner** of `furl.sh` (Google domain verification is per-principal, so the Terraform apply SA must be listed as an owner).
4. Set `enable_domain_mapping = true` and push to `main` — Cloud Run creates the domain mapping and populates its target A/AAAA records in state.
5. Set `enable_apex_dns_records = true` and push to `main` — Terraform reads the mapped A/AAAA records from state and writes them into Cloudflare DNS.
6. Once `https://furl.sh` serves a valid TLS cert (~5–15 min), flip `cloudflare_proxied = true` (and set Cloudflare SSL mode to **Full (Strict)**) for edge CDN + DDoS protection.
