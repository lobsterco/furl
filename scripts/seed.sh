#!/usr/bin/env bash
# Runs furl-hub dev data seeds against the local dev Postgres + RustFS stack.
#
# Usage:
#   ./scripts/seed.sh list
#   ./scripts/seed.sh multiformat-pr
#   ./scripts/seed.sh cross-pr-graph merge-torture
#   ./scripts/seed.sh all
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

if [ "$#" -eq 0 ] || [ "$1" = "list" ] || [ "$1" = "ls" ] || [ "$1" = "help" ] || [ "$1" = "-h" ] || [ "$1" = "--help" ]; then
  exec env CGO_ENABLED=0 mise exec -- go run ./cmd/furl-hub seed "${@:-list}"
fi

COMPOSE_FILE="$ROOT_DIR/docker-compose.hub.yml"

export DATABASE_URL="${DATABASE_URL:-postgres://furl:furl_dev_password@127.0.0.1:5433/furl_hub?sslmode=disable}"
export HUB_STORAGE_URI="${HUB_STORAGE_URI:-s3://furl-hub-dev}"
export HUB_STORAGE_ENDPOINT="${HUB_STORAGE_ENDPOINT:-http://127.0.0.1:9000}"
export HUB_STORAGE_PATH_STYLE="${HUB_STORAGE_PATH_STYLE:-true}"
export AWS_ACCESS_KEY_ID="${AWS_ACCESS_KEY_ID:-rustfsadmin}"
export AWS_SECRET_ACCESS_KEY="${AWS_SECRET_ACCESS_KEY:-rustfsadmin}"
export AWS_REGION="${AWS_REGION:-us-east-1}"
export HUB_BASE_URL="${HUB_BASE_URL:-https://hub.furl.dev}"
export HUB_ADMIN_HANDLE="${HUB_ADMIN_HANDLE:-taylor}"

# Ensure both local Postgres & RustFS containers are running and ready.
running_services="$(docker compose -f "$COMPOSE_FILE" ps --services --filter status=running 2>/dev/null || true)"
if ! printf '%s\n' "$running_services" | grep -qx 'postgres' || \
   ! printf '%s\n' "$running_services" | grep -qx 'rustfs'; then
  echo "==> Starting local Postgres 17 + RustFS..."
  docker compose -f "$COMPOSE_FILE" up -d --remove-orphans postgres rustfs >/dev/null
fi

pg_ok=0
for _ in $(seq 1 30); do
  if docker compose -f "$COMPOSE_FILE" exec -T postgres pg_isready -U furl -d furl_hub >/dev/null 2>&1; then
    pg_ok=1
    break
  fi
  sleep 0.5
done
if [ "$pg_ok" -ne 1 ]; then
  echo "error: Postgres did not become ready on 127.0.0.1:5433" >&2
  exit 1
fi

if [[ "$HUB_STORAGE_URI" == s3://* ]]; then
  bucket="${HUB_STORAGE_URI#s3://}"
  bucket="${bucket%%/*}"
  bucket_ok=0
  for _ in $(seq 1 30); do
    if CGO_ENABLED=0 mise exec -- go run ./scripts/s3mkbucket -endpoint "$HUB_STORAGE_ENDPOINT" -bucket "$bucket" >/dev/null 2>&1; then
      bucket_ok=1
      break
    fi
    sleep 0.5
  done
  if [ "$bucket_ok" -ne 1 ]; then
    echo "error: RustFS did not become ready at $HUB_STORAGE_ENDPOINT (bucket $bucket)" >&2
    exit 1
  fi
fi

exec env CGO_ENABLED=0 mise exec -- go run ./cmd/furl-hub seed "$@"
