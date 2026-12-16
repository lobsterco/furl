# `infra/` — Terraform for `furl.sh`

Self-contained Terraform root managing **`lobsterco-furl`** (dedicated GCP project isolated from Ocean) and **`furl.sh`** DNS on Cloudflare:

- **Google Cloud (`gcp.tf`):** Artifact Registry (`furl`), Cloud Run v2 (`furl-web`, public HTTPS, `/healthz` probes, scales to 0, `FURL_LATEST_RELEASE` and `FURL_HUB_URL` env vars), and optional Cloud Run domain mapping for `furl.sh`.
- **Hub (`hub.tf`):** Cloud SQL Postgres 17 (`furl-hub-pg`), Cloud Run v2 (`furl-hub`), Cloudflare R2 (`furl-hub-prod`), Secret Manager secret shells, and Cloudflare DNS/domain mapping for `hub.furl.sh`. See [Hub (`hub.furl.sh`)](#hub-hubfurlsh) below.
- **Keyless GitHub OIDC (`wif.tf`):** Workload Identity Pool & Provider restricted strictly to `lobsterco/furl`, with three least-privilege service accounts:
  - `furl-deployer` (`refs/heads/main` only) — builds/pushes `furl-web`/`furl-hub` images and updates Cloud Run in `deploy-web.yml` / `deploy-hub.yml`.
  - `furl-tf-plan` (read-only) — runs `terraform plan` on PRs in `terraform.yml`.
  - `furl-tf-apply` (`refs/heads/main` only) — runs `terraform apply` on pushes to `main` in `terraform.yml`.
- **Cloudflare DNS (`cloudflare.tf`):** manages `furl.sh` Google Search Console TXT verification, Cloud Run apex A/AAAA records, and Resend transactional email records for `mail.furl.sh` (DKIM, SPF CNAMEs, DMARC).
- **Uptime checks (`monitoring.tf`):** enables the Cloud Monitoring API and creates HTTPS uptime checks (60s interval, `/health`, expecting `ok`) for `https://furl.sh/health` and, when `enable_hub_service = true`, `https://hub.furl.sh/health`.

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

## Hub (`hub.furl.sh`)

`infra/hub.tf` manages the Hub control plane in three stages, gated by variables:

- **Stage 1 (`enable_hub`, default `true`):** Cloud SQL Postgres 17 instance `furl-hub-pg` (tier `hub_sql_tier` = `db-f1-micro`, Enterprise edition, `ZONAL`, 10 GB disk with autoresize, daily backups + point-in-time recovery with `retained_backups = 7`, maintenance window Sunday 09:00 UTC, deletion protection) and database `furl_hub`; runtime service account `furl-hub-runtime` with `roles/cloudsql.client` and Secret Manager accessors; deployer/tf-apply `roles/iam.serviceAccountUser` grants; Secret Manager secret shells (auto replication):
  - `furl-hub-database-url`
  - `furl-hub-secret-key`
  - `furl-hub-r2-access-key-id`
  - `furl-hub-r2-secret-access-key`
  - `furl-hub-resend-api-key`
  - `furl-hub-github-client-secret`
- **Cloudflare R2 (`manage_cloudflare_r2`, default `true`):** bucket `furl-hub-prod` (`hub_r2_bucket`, `Standard`, location hint `hub_r2_location` = `enam`) with a CORS policy allowing browser raw-range reads from `https://hub.furl.sh` (`Range`, `If-None-Match`, `Content-Type`).
- **Stage 2 (`enable_hub_service`, default `true`, after adding secret versions):** Cloud Run v2 service `furl-hub` with the Cloud SQL Unix socket mounted at `/cloudsql`, public invoker (`allUsers`), `/healthz` probes, and env vars `HUB_BASE_URL=https://hub.furl.sh`, `HUB_MARKETING_URL=https://furl.sh`, `HUB_STORAGE_URI=r2://furl-hub-prod`, `R2_ACCOUNT_ID`, `HUB_INVITE_ONLY=true`, `HUB_PRIVATE_ALPHA`, `HUB_ADMIN_EMAILS`, `HUB_EMAIL_FROM`, `DATABASE_URL` / `HUB_SECRET_KEY` / R2 keys from Secret Manager, plus optional Resend (`enable_hub_resend`) and GitHub OAuth (`enable_hub_github_oauth`) bindings. Also creates the `hub.furl.sh` Cloud Run domain mapping.
- **Stage 3 (`enable_hub_dns_records`, default `true`):** Cloudflare CNAME `hub.furl.sh -> ghs.googlehosted.com` (keep `hub_cloudflare_proxied = false` until Cloud Run issues its Google-managed TLS certificate).
- **Resend email (`cloudflare.tf`):** DKIM TXT `resend._domainkey.mail.furl.sh`, SPF delegation CNAMEs `rsend.mail.furl.sh` / `send.mail.furl.sh -> *.forge.rmta.net`, and DMARC `_dmarc.furl.sh`. The Hub sends from `hub_email_from` (`furl Hub <noreply@mail.furl.sh>`) using the `furl-hub-resend-api-key` secret.
- **GitHub OAuth:** set `hub_github_client_id` and add a version to the `furl-hub-github-client-secret` secret; the OAuth App callback URL is `https://hub.furl.sh/auth/github/callback`.

Populate each secret version before enabling Stage 2:

```sh
for name in furl-hub-database-url furl-hub-secret-key \
  furl-hub-r2-access-key-id furl-hub-r2-secret-access-key \
  furl-hub-resend-api-key furl-hub-github-client-secret; do
  echo -n "<value>" | gcloud secrets versions add "$name" --project=lobsterco-furl --data-file=-
done
```

`furl-web` receives `FURL_HUB_URL` (variable `hub_url`, default `https://hub.furl.sh`) so `https://furl.sh` renders its `Hub →` navbar CTA. Hub images are built from `Dockerfile.hub` (root `.dockerignore` keeps the build context scoped to Go sources) and rolled out by `deploy-hub.yml`, which smoke-checks both the Cloud Run URL and `https://hub.furl.sh/health`.
