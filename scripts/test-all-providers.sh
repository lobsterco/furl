#!/usr/bin/env sh
set -eu

# Run furl's provider test battery across every configured provider in
# ${FURL_PROVIDERS_DIR:-$HOME/.config/furl/providers}/*.env, OR (with --from-env
# in CI) across whichever FURL_TEST_<PROVIDER>_* environment variables are set.
#
# Each provider runs in a clean, isolated subshell so credentials (AWS_*, R2_*,
# GOOGLE_APPLICATION_CREDENTIALS, FURL_TEST_*) never bleed between providers.
# When no providers are configured, exits 0 cleanly (no-op).
#
# Usage:
#   ./scripts/test-all-providers.sh [--matrix-only] [--count N] [--perf] [provider...]
#   ./scripts/test-all-providers.sh --from-env [--matrix-only] [--count N] [--perf]
#   ./scripts/test-all-providers.sh --list
#   ./scripts/test-all-providers.sh --init

PROVIDERS_DIR="${FURL_PROVIDERS_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/furl/providers}"
SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
PROVIDER_RUNNER="${SCRIPT_DIR}/test-provider.sh"

MATRIX_ONLY=0
PERF=0
COUNT=1
LIST_ONLY=0
INIT_TEMPLATES=0
FROM_ENV=0
SELECTED=""
TMP_ENV_DIR=""

cleanup() {
  if [ -n "$TMP_ENV_DIR" ] && [ -d "$TMP_ENV_DIR" ]; then
    rm -rf "$TMP_ENV_DIR"
  fi
}
trap cleanup EXIT

print_templates() {
  cat <<EOF
Store one chmod 600 .env file per provider inside:
  ${PROVIDERS_DIR}/

Examples:

# ${PROVIDERS_DIR}/r2.env
FURL_TEST_STORE_URI="r2://furl-test"
R2_ACCOUNT_ID="<32-hex-cloudflare-account-id>"
R2_ACCESS_KEY_ID="<r2-token-access-key-id>"
R2_SECRET_ACCESS_KEY="<r2-token-secret-access-key>"

# ${PROVIDERS_DIR}/gcs.env  (uses gcloud ADC or GOOGLE_APPLICATION_CREDENTIALS)
FURL_TEST_STORE_URI="gs://my-furl-gcs-test-bucket"

# ${PROVIDERS_DIR}/aws-s3.env
FURL_TEST_STORE_URI="s3://my-furl-s3-test-bucket"
AWS_REGION="us-east-1"
AWS_ACCESS_KEY_ID="<access-key>"
AWS_SECRET_ACCESS_KEY="<secret-key>"

# ${PROVIDERS_DIR}/tigris.env
FURL_TEST_STORE_URI="s3://my-furl-tigris-test-bucket"
FURL_TEST_STORE_ENDPOINT="https://fly.storage.tigris.dev"
AWS_REGION="auto"
AWS_ACCESS_KEY_ID="<tigris-access-key>"
AWS_SECRET_ACCESS_KEY="<tigris-secret-key>"

# ${PROVIDERS_DIR}/b2.env
FURL_TEST_STORE_URI="s3://my-furl-b2-test-bucket"
FURL_TEST_STORE_ENDPOINT="https://s3.us-west-004.backblazeb2.com"
AWS_REGION="us-west-004"
AWS_ACCESS_KEY_ID="<b2-key-id>"
AWS_SECRET_ACCESS_KEY="<b2-application-key>"
EOF
}

# Safely shell-quote a value as single-quoted POSIX string for generated .env files.
sh_quote() {
  printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
}

write_kv() {
  printf '%s=%s\n' "$1" "$(sh_quote "$2")"
}

# Materialize temporary chmod-600 .env files for any providers whose CI env vars
# are configured, skipping unconfigured ones cleanly.
build_env_provider_dir() {
  TMP_ENV_DIR="$(mktemp -d "${TMPDIR:-/tmp}/furl-ci-providers.XXXXXX")"
  chmod 700 "$TMP_ENV_DIR"

  # 1. Cloudflare R2
  if [ -n "${FURL_TEST_R2_URI:-}" ] && [ -n "${FURL_TEST_R2_ACCESS_KEY_ID:-}" ] && [ -n "${FURL_TEST_R2_SECRET_ACCESS_KEY:-}" ] && { [ -n "${FURL_TEST_R2_ACCOUNT_ID:-}" ] || [ -n "${FURL_TEST_R2_ENDPOINT:-}" ]; }; then
    {
      write_kv FURL_TEST_STORE_URI "$FURL_TEST_R2_URI"
      write_kv R2_ACCESS_KEY_ID "$FURL_TEST_R2_ACCESS_KEY_ID"
      write_kv R2_SECRET_ACCESS_KEY "$FURL_TEST_R2_SECRET_ACCESS_KEY"
      [ -n "${FURL_TEST_R2_ACCOUNT_ID:-}" ] && write_kv R2_ACCOUNT_ID "$FURL_TEST_R2_ACCOUNT_ID"
      [ -n "${FURL_TEST_R2_ENDPOINT:-}" ] && write_kv R2_ENDPOINT "$FURL_TEST_R2_ENDPOINT"
    } > "${TMP_ENV_DIR}/r2.env"
    chmod 600 "${TMP_ENV_DIR}/r2.env"
  fi

  # 2. Google Cloud Storage (requires GOOGLE_APPLICATION_CREDENTIALS from WIF or local ADC file)
  if [ -n "${FURL_TEST_GCS_URI:-}" ] && { [ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" ] || [ -f "${HOME}/.config/gcloud/application_default_credentials.json" ]; }; then
    {
      write_kv FURL_TEST_STORE_URI "$FURL_TEST_GCS_URI"
      [ -n "${GOOGLE_APPLICATION_CREDENTIALS:-}" ] && write_kv GOOGLE_APPLICATION_CREDENTIALS "$GOOGLE_APPLICATION_CREDENTIALS"
    } > "${TMP_ENV_DIR}/gcs.env"
    chmod 600 "${TMP_ENV_DIR}/gcs.env"
  fi

  # 3. AWS S3
  if [ -n "${FURL_TEST_AWS_URI:-}" ] && [ -n "${FURL_TEST_AWS_ACCESS_KEY_ID:-}" ] && [ -n "${FURL_TEST_AWS_SECRET_ACCESS_KEY:-}" ]; then
    {
      write_kv FURL_TEST_STORE_URI "$FURL_TEST_AWS_URI"
      write_kv AWS_REGION "${FURL_TEST_AWS_REGION:-us-east-1}"
      write_kv AWS_ACCESS_KEY_ID "$FURL_TEST_AWS_ACCESS_KEY_ID"
      write_kv AWS_SECRET_ACCESS_KEY "$FURL_TEST_AWS_SECRET_ACCESS_KEY"
    } > "${TMP_ENV_DIR}/aws-s3.env"
    chmod 600 "${TMP_ENV_DIR}/aws-s3.env"
  fi

  # 4. Tigris
  if [ -n "${FURL_TEST_TIGRIS_URI:-}" ] && [ -n "${FURL_TEST_TIGRIS_ACCESS_KEY_ID:-}" ] && [ -n "${FURL_TEST_TIGRIS_SECRET_ACCESS_KEY:-}" ]; then
    {
      write_kv FURL_TEST_STORE_URI "$FURL_TEST_TIGRIS_URI"
      write_kv FURL_TEST_STORE_ENDPOINT "${FURL_TEST_TIGRIS_ENDPOINT:-https://fly.storage.tigris.dev}"
      write_kv AWS_REGION "auto"
      write_kv AWS_ACCESS_KEY_ID "$FURL_TEST_TIGRIS_ACCESS_KEY_ID"
      write_kv AWS_SECRET_ACCESS_KEY "$FURL_TEST_TIGRIS_SECRET_ACCESS_KEY"
    } > "${TMP_ENV_DIR}/tigris.env"
    chmod 600 "${TMP_ENV_DIR}/tigris.env"
  fi

  # 5. Backblaze B2
  if [ -n "${FURL_TEST_B2_URI:-}" ] && [ -n "${FURL_TEST_B2_ENDPOINT:-}" ] && [ -n "${FURL_TEST_B2_ACCESS_KEY_ID:-}" ] && [ -n "${FURL_TEST_B2_SECRET_ACCESS_KEY:-}" ]; then
    {
      write_kv FURL_TEST_STORE_URI "$FURL_TEST_B2_URI"
      write_kv FURL_TEST_STORE_ENDPOINT "$FURL_TEST_B2_ENDPOINT"
      write_kv AWS_REGION "${FURL_TEST_B2_REGION:-us-west-004}"
      write_kv AWS_ACCESS_KEY_ID "$FURL_TEST_B2_ACCESS_KEY_ID"
      write_kv AWS_SECRET_ACCESS_KEY "$FURL_TEST_B2_SECRET_ACCESS_KEY"
    } > "${TMP_ENV_DIR}/b2.env"
    chmod 600 "${TMP_ENV_DIR}/b2.env"
  fi

  # 6. Custom S3-compatible endpoint (MinIO, Ceph, Garage, OCI, Wasabi, Hetzner, etc.)
  if [ -n "${FURL_TEST_CUSTOM_S3_URI:-}" ] && [ -n "${FURL_TEST_CUSTOM_S3_ENDPOINT:-}" ] && [ -n "${FURL_TEST_CUSTOM_S3_ACCESS_KEY_ID:-}" ] && [ -n "${FURL_TEST_CUSTOM_S3_SECRET_ACCESS_KEY:-}" ]; then
    {
      write_kv FURL_TEST_STORE_URI "$FURL_TEST_CUSTOM_S3_URI"
      write_kv FURL_TEST_STORE_ENDPOINT "$FURL_TEST_CUSTOM_S3_ENDPOINT"
      write_kv AWS_REGION "${FURL_TEST_CUSTOM_S3_REGION:-us-east-1}"
      write_kv AWS_ACCESS_KEY_ID "$FURL_TEST_CUSTOM_S3_ACCESS_KEY_ID"
      write_kv AWS_SECRET_ACCESS_KEY "$FURL_TEST_CUSTOM_S3_SECRET_ACCESS_KEY"
      [ -n "${FURL_TEST_CUSTOM_S3_PATH_STYLE:-}" ] && write_kv FURL_TEST_S3_PATH_STYLE "$FURL_TEST_CUSTOM_S3_PATH_STYLE"
    } > "${TMP_ENV_DIR}/custom-s3.env"
    chmod 600 "${TMP_ENV_DIR}/custom-s3.env"
  fi

  PROVIDERS_DIR="$TMP_ENV_DIR"
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --matrix-only) MATRIX_ONLY=1 ;;
    --perf) PERF=1 ;;
    --list) LIST_ONLY=1 ;;
    --init) INIT_TEMPLATES=1 ;;
    --from-env) FROM_ENV=1 ;;
    --count)
      shift
      if [ "$#" -eq 0 ]; then
        echo "--count requires a positive integer argument" >&2
        exit 2
      fi
      COUNT="$1"
      ;;
    --count=*)
      COUNT="${1#--count=}"
      ;;
    -h|--help)
      sed -n '3,16p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    -*)
      echo "unknown option: $1" >&2
      exit 2
      ;;
    *)
      if [ -z "$SELECTED" ]; then
        SELECTED="$1"
      else
        SELECTED="${SELECTED}
$1"
      fi
      ;;
  esac
  shift
done

if [ "$INIT_TEMPLATES" -eq 1 ]; then
  print_templates
  exit 0
fi

case "$COUNT" in
  ''|*[!0-9]*)
    echo "--count requires a positive integer argument (got: $COUNT)" >&2
    exit 2
    ;;
esac
if [ "$COUNT" -lt 1 ]; then
  echo "--count requires a positive integer argument (got: $COUNT)" >&2
  exit 2
fi

if [ "$FROM_ENV" -eq 1 ]; then
  build_env_provider_dir
fi

if [ ! -d "$PROVIDERS_DIR" ]; then
  echo "No provider configs found in ${PROVIDERS_DIR} (no-op; run '$0 --init' for templates)."
  exit 0
fi

# Collect provider .env files.
FILES=""
if [ -n "$SELECTED" ]; then
  OLD_IFS="$IFS"
  IFS='
'
  set -f
  for name in $SELECTED; do
    set +f
    f="${PROVIDERS_DIR}/${name%.env}.env"
    if [ ! -f "$f" ]; then
      IFS="$OLD_IFS"
      echo "provider config not found: $f" >&2
      exit 2
    fi
    FILES="${FILES:+${FILES}
}${f}"
    set -f
  done
  set +f
  IFS="$OLD_IFS"
else
  for f in "${PROVIDERS_DIR}"/*.env; do
    [ -f "$f" ] || continue
    FILES="${FILES:+${FILES}
}${f}"
  done
fi

if [ -z "$FILES" ]; then
  if [ "$FROM_ENV" -eq 1 ]; then
    echo "No cloud provider secrets/variables configured in environment (no-op)."
  else
    echo "No provider .env files found in ${PROVIDERS_DIR} (no-op; run '$0 --init' for templates)."
  fi
  exit 0
fi

if [ "$LIST_ONLY" -eq 1 ]; then
  echo "Configured providers in ${PROVIDERS_DIR}:"
  OLD_IFS="$IFS"
  IFS='
'
  set -f
  for f in $FILES; do
    set +f
    base="$(basename "$f" .env)"
    uri="$(awk -F= '/^[[:space:]]*(export[[:space:]]+)?FURL_TEST_STORE_URI=/{sub(/^[[:space:]]*(export[[:space:]]+)?FURL_TEST_STORE_URI=/,""); gsub(/^["'\'']|["'\'']$/,""); print; exit}' "$f")"
    printf "  %-14s %s\n" "$base" "${uri:-<FURL_TEST_STORE_URI unset>}"
    set -f
  done
  set +f
  IFS="$OLD_IFS"
  exit 0
fi

LOG_DIR="$(mktemp -d "${TMPDIR:-/tmp}/furl-providers.XXXXXX")"
SUMMARY_FILE="${LOG_DIR}/summary.tsv"
: > "$SUMMARY_FILE"

FAILED=0
RAN=0
SKIPPED=0

OLD_IFS="$IFS"
IFS='
'
set -f
for env_file in $FILES; do
  set +f
  IFS="$OLD_IFS"
  name="$(basename "$env_file" .env)"
  log_file="${LOG_DIR}/${name}.log"
  start_ts="$(date +%s)"

  echo "================================================================"
  echo "==> Provider: ${name}"
  echo "================================================================"

  # Run in a clean subshell with active `set -e` so provider credentials never
  # cross-contaminate and failing commands inside .env abort immediately.
  set +e
  (
    set -eu
    unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_ACCESS_KEY AWS_SECRET_KEY AWS_SESSION_TOKEN AWS_REGION AWS_DEFAULT_REGION AWS_PROFILE AWS_DEFAULT_PROFILE AWS_ROLE_ARN AWS_WEB_IDENTITY_TOKEN_FILE AWS_ROLE_SESSION_NAME AWS_ENDPOINT_URL AWS_ENDPOINT_URL_S3
    unset R2_ACCOUNT_ID R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY R2_ENDPOINT CLOUDFLARE_ACCOUNT_ID
    unset FURL_TEST_STORE_URI FURL_TEST_STORE_ENDPOINT FURL_TEST_S3_ENDPOINT FURL_TEST_S3_PATH_STYLE FURL_TEST_STORE_REGION
    unset GOOGLE_APPLICATION_CREDENTIALS STORAGE_EMULATOR_HOST

    set -a
    # shellcheck disable=SC1090
    . "$env_file"
    set +a

    if [ -z "${FURL_TEST_STORE_URI:-}" ]; then
      echo "Skipping ${name}: FURL_TEST_STORE_URI is empty"
      exit 3
    fi

    set -- --count "$COUNT"
    if [ "$MATRIX_ONLY" -eq 1 ]; then
      set -- "$@" --matrix-only
    fi
    if [ "$PERF" -eq 1 ]; then
      set -- "$@" --perf
    fi
    "$PROVIDER_RUNNER" "$@" "$FURL_TEST_STORE_URI"
  ) >"$log_file" 2>&1
  status=$?
  set -e

  end_ts="$(date +%s)"
  elapsed=$((end_ts - start_ts))

  if [ "$status" -eq 0 ]; then
    RAN=$((RAN + 1))
    printf "%s\tPASS\t%ss\t%s\n" "$name" "$elapsed" "$log_file" >> "$SUMMARY_FILE"
    echo "==> PASS: ${name} (${elapsed}s)"
  elif [ "$status" -eq 3 ]; then
    SKIPPED=$((SKIPPED + 1))
    printf "%s\tSKIP\t%ss\t%s\n" "$name" "$elapsed" "$log_file" >> "$SUMMARY_FILE"
    echo "==> SKIP: ${name} (missing URI)"
  else
    RAN=$((RAN + 1))
    FAILED=$((FAILED + 1))
    printf "%s\tFAIL\t%ss\t%s\n" "$name" "$elapsed" "$log_file" >> "$SUMMARY_FILE"
    echo "==> FAIL: ${name} (${elapsed}s) — tail of ${log_file}:"
    tail -n 25 "$log_file"
  fi
  IFS='
'
  set -f
done
set +f
IFS="$OLD_IFS"

echo ""
echo "================== Provider Matrix Scorecard =================="
printf "%-14s %-6s %-8s %s\n" "PROVIDER" "STATUS" "TIME" "LOG"
while IFS='	' read -r p st tm lg; do
  printf "%-14s %-6s %-8s %s\n" "$p" "$st" "$tm" "$lg"
done < "$SUMMARY_FILE"
echo "==============================================================="
echo "ran=${RAN} skipped=${SKIPPED} failed=${FAILED}"

if [ "$FAILED" -gt 0 ]; then
  exit 1
fi
