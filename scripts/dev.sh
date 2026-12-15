#!/usr/bin/env bash
# Starts the full local furl dev stack:
# - Shared Postgres 17 + RustFS (S3/R2 emulator)
# - Primary worktree: Caddy on :443 routing https://furl.dev -> furl-web (:8081)
#   and https://hub.furl.dev -> furl-hub (:8443)
# - Additional concurrent worktrees: deterministic ports with native mkcert TLS
#   at https://hub.furl.dev:<port> and https://furl.dev:<port+1>
# - Live reload via `air` for both furl-hub and furl-web.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

COMPOSE_FILE="$ROOT_DIR/docker-compose.hub.yml"
CERT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/furl/dev-certs"
CERT_FILE="$CERT_DIR/furl.dev.pem"
KEY_FILE="$CERT_DIR/furl.dev-key.pem"
export FURL_DEV_CERT_DIR="$CERT_DIR"

export DATABASE_URL="${DATABASE_URL:-postgres://furl:furl_dev_password@127.0.0.1:5433/furl_hub?sslmode=disable}"
export HUB_STORAGE_URI="${HUB_STORAGE_URI:-s3://furl-hub-dev}"
export HUB_STORAGE_ENDPOINT="${HUB_STORAGE_ENDPOINT:-http://127.0.0.1:9000}"
export HUB_STORAGE_PATH_STYLE="${HUB_STORAGE_PATH_STYLE:-true}"
export AWS_ACCESS_KEY_ID="${AWS_ACCESS_KEY_ID:-rustfsadmin}"
export AWS_SECRET_ACCESS_KEY="${AWS_SECRET_ACCESS_KEY:-rustfsadmin}"
export AWS_REGION="${AWS_REGION:-us-east-1}"
export HUB_SECRET_KEY="${HUB_SECRET_KEY:-furl-local-dev-secret-key-change-in-prod-32b}"
export HUB_INVITE_ONLY="${HUB_INVITE_ONLY:-true}"
export HUB_PRIVATE_ALPHA="${HUB_PRIVATE_ALPHA:-false}"
export HUB_DEV_AUTH="${HUB_DEV_AUTH:-true}"
export HUB_ADMIN_HANDLE="${HUB_ADMIN_HANDLE:-taylor}"
export HUB_ADMIN_EMAIL="${HUB_ADMIN_EMAIL:-taylor@furl.dev}"
export HUB_ADMIN_PASSWORD="${HUB_ADMIN_PASSWORD:-changeme123}"

# Ensure mise tools (go, air, mkcert) are available.
if ! mise which air >/dev/null 2>&1 || ! mise which mkcert >/dev/null 2>&1; then
  echo "==> Installing mise dev tools (air, mkcert)..."
  mise install
fi

port_in_use() {
  local p="$1"
  python3 - "$p" <<'PY' >/dev/null 2>&1
import errno, socket, sys
port = int(sys.argv[1])
c = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
c.settimeout(0.2)
try:
    if c.connect_ex(("127.0.0.1", port)) == 0:
        sys.exit(0)  # active listener
finally:
    c.close()
if port >= 1024:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        s.bind(("127.0.0.1", port))
    except OSError as e:
        if e.errno == errno.EADDRINUSE:
            sys.exit(0)
    finally:
        s.close()
sys.exit(1)  # free
PY
}

pick_free_port_from() {
  local p="$1"
  while port_in_use "$p"; do
    p=$((p + 1))
    if [ "$p" -ge 30000 ]; then
      p=20000
    fi
  done
  printf '%d' "$p"
}

pick_secondary_base_port() {
  local hash base
  hash="$(printf '%s' "$ROOT_DIR" | cksum | awk '{print $1}')"
  base=$((20000 + (hash % 9900)))
  pick_free_port_from "$base"
}

echo "==> Starting Postgres 17 + RustFS (shared across worktrees)..."
docker compose -f "$COMPOSE_FILE" up -d --remove-orphans postgres rustfs

echo "==> Waiting for Postgres..."
for _ in $(seq 1 30); do
  if docker compose -f "$COMPOSE_FILE" exec -T postgres pg_isready -U furl -d furl_hub >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done

echo "==> Waiting for RustFS & ensuring bucket 'furl-hub-dev' exists..."
bucket_ok=0
for _ in $(seq 1 30); do
  if CGO_ENABLED=0 mise exec -- go run ./scripts/s3mkbucket -endpoint "$HUB_STORAGE_ENDPOINT" -bucket furl-hub-dev >/dev/null 2>&1; then
    bucket_ok=1
    break
  fi
  sleep 0.5
done
if [ "$bucket_ok" -ne 1 ]; then
  echo "error: RustFS did not become ready at $HUB_STORAGE_ENDPOINT" >&2
  exit 1
fi

# Parse optional `--seed <name[,name2]|all>` flag early (fail fast on missing value);
# actual seeding runs after HUB_BASE_URL is resolved so printed links match the active port.
SEED_SPEC="${FURL_DEV_SEED:-}"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --seed)
      shift
      if [ "$#" -eq 0 ] || [ -z "${1:-}" ]; then
        echo "error: --seed requires a seed name or 'all' (run 'just seed-list')" >&2
        exit 1
      fi
      SEED_SPEC="$1"
      ;;
    --seed=*)
      SEED_SPEC="${1#--seed=}"
      if [ -z "$SEED_SPEC" ]; then
        echo "error: --seed= requires a seed name or 'all' (run 'just seed-list')" >&2
        exit 1
      fi
      ;;
    *)
      echo "error: unknown option '$1' (supported: --seed <name|all>)" >&2
      exit 1
      ;;
  esac
  shift || true
done

echo "==> Running Postgres migrations..."
CGO_ENABLED=0 mise exec -- go run ./cmd/furl-hub migrate

# Prepare local mkcert TLS certificates.
USE_TLS=0
HAS_HOST=0
if [ "${FURL_DEV_HTTP:-0}" != "1" ]; then
  if [ -f "$CERT_FILE" ] && [ -f "$KEY_FILE" ]; then
    USE_TLS=1
  else
    echo "==> Generating local mkcert certs in $CERT_DIR..."
    mkdir -p "$CERT_DIR"
    if mise exec -- mkcert -cert-file "$CERT_FILE" -key-file "$KEY_FILE" furl.dev "*.furl.dev" localhost 127.0.0.1 ::1 >/dev/null 2>&1; then
      USE_TLS=1
    fi
  fi
fi

if grep -qE '(^|[[:space:]])furl\.dev([[:space:]]|$)' /etc/hosts 2>/dev/null && \
   grep -qE '(^|[[:space:]])hub\.furl\.dev([[:space:]]|$)' /etc/hosts 2>/dev/null; then
  HAS_HOST=1
fi

WEB_HOST="127.0.0.1"
HUB_HOST="127.0.0.1"
if [ "$HAS_HOST" -eq 1 ]; then
  WEB_HOST="furl.dev"
  HUB_HOST="hub.furl.dev"
fi

PRIMARY_HUB_PORT=8443
PRIMARY_WEB_PORT=8081
MODE_LABEL="primary"
USING_CADDY=0
HUB_PORT=""
WEB_PORT=""
WEB_URL=""

if [ "$USE_TLS" -eq 1 ]; then
  if ! port_in_use "$PRIMARY_HUB_PORT" && ! port_in_use "$PRIMARY_WEB_PORT"; then
    HUB_PORT="$PRIMARY_HUB_PORT"
    WEB_PORT="$PRIMARY_WEB_PORT"
    MODE_LABEL="primary"
    if [ "$HAS_HOST" -eq 1 ]; then
      caddy_running="$(docker compose -f "$COMPOSE_FILE" --profile https-443 ps -q caddy 2>/dev/null || true)"
      if [ -n "$caddy_running" ] || ! port_in_use 443; then
        if docker compose -f "$COMPOSE_FILE" --profile https-443 up -d caddy >/dev/null 2>&1; then
          USING_CADDY=1
        fi
      fi
    fi
    if [ "$USING_CADDY" -eq 1 ]; then
      # Caddy terminates TLS on :443 and reverse-proxies plain HTTP to :8443 and :8081.
      unset HUB_TLS_CERT HUB_TLS_KEY FURL_TLS_CERT FURL_TLS_KEY || true
      export HUB_BASE_URL="https://hub.furl.dev"
      export HUB_MARKETING_URL="https://furl.dev"
      WEB_URL="https://furl.dev"
    else
      # Port 443 taken by another service; serve native TLS directly on 8443/8081.
      export HUB_TLS_CERT="$CERT_FILE"
      export HUB_TLS_KEY="$KEY_FILE"
      export FURL_TLS_CERT="$CERT_FILE"
      export FURL_TLS_KEY="$KEY_FILE"
      export HUB_BASE_URL="https://${HUB_HOST}:${HUB_PORT}"
      export HUB_MARKETING_URL="https://${WEB_HOST}:${WEB_PORT}"
      WEB_URL="https://${WEB_HOST}:${WEB_PORT}"
    fi
  else
    HUB_PORT="$(pick_secondary_base_port)"
    WEB_PORT="$(pick_free_port_from $((HUB_PORT + 1)))"
    MODE_LABEL="secondary worktree"
    export HUB_TLS_CERT="$CERT_FILE"
    export HUB_TLS_KEY="$KEY_FILE"
    export FURL_TLS_CERT="$CERT_FILE"
    export FURL_TLS_KEY="$KEY_FILE"
    export HUB_BASE_URL="https://${HUB_HOST}:${HUB_PORT}"
    export HUB_MARKETING_URL="https://${WEB_HOST}:${WEB_PORT}"
    WEB_URL="https://${WEB_HOST}:${WEB_PORT}"
  fi
else
  unset HUB_TLS_CERT HUB_TLS_KEY FURL_TLS_CERT FURL_TLS_KEY || true
  if ! port_in_use 8080 && ! port_in_use 8081; then
    HUB_PORT=8080
    WEB_PORT=8081
    MODE_LABEL="primary (http)"
  else
    HUB_PORT="$(pick_secondary_base_port)"
    WEB_PORT="$(pick_free_port_from $((HUB_PORT + 1)))"
    MODE_LABEL="secondary worktree (http)"
  fi
  export HUB_BASE_URL="http://${HUB_HOST}:${HUB_PORT}"
  export HUB_MARKETING_URL="http://${WEB_HOST}:${WEB_PORT}"
  WEB_URL="http://${WEB_HOST}:${WEB_PORT}"
fi

if [ -n "$SEED_SPEC" ]; then
  echo "==> Loading dev seed(s): $SEED_SPEC"
  CGO_ENABLED=0 mise exec -- go run ./cmd/furl-hub seed "$SEED_SPEC"
fi

echo ""
echo "================================================================"
echo "  furl local dev stack ($MODE_LABEL)"
echo "  Marketing:  $WEB_URL   (furl-web :$WEB_PORT)"
echo "  Hub:        $HUB_BASE_URL   (furl-hub :$HUB_PORT)"
echo "  Worktree:   $ROOT_DIR"
echo "  Admin:      $HUB_ADMIN_HANDLE / $HUB_ADMIN_PASSWORD"
echo "  Postgres:   127.0.0.1:5433 (furl_hub)"
echo "  RustFS:     $HUB_STORAGE_ENDPOINT (console: http://127.0.0.1:9001)"
echo "  CLI login:  furl hub login $HUB_BASE_URL"
if [ "$HAS_HOST" -ne 1 ]; then
  echo ""
  echo "  Tip: run 'just dev-setup' once to trust mkcert CA & map furl.dev + hub.furl.dev in /etc/hosts!"
fi
echo "================================================================"
echo ""

mkdir -p "$ROOT_DIR/tmp/web"

WEB_PID=""
HUB_PID=""
cleanup() {
  [ -n "$WEB_PID" ] && kill -TERM "$WEB_PID" 2>/dev/null || true
  [ -n "$HUB_PID" ] && kill -TERM "$HUB_PID" 2>/dev/null || true
  wait "$WEB_PID" 2>/dev/null || true
  wait "$HUB_PID" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

# Start furl-web (marketing & docs) in background with air live reload.
# Unset DATABASE_URL for furl-web so it uses its lightweight in-memory store.
(
  cd "$ROOT_DIR/web"
  unset DATABASE_URL
  export PORT="$WEB_PORT"
  export FURL_HUB_URL="$HUB_BASE_URL"
  exec mise exec -- air -c "$ROOT_DIR/.air.web.toml"
) &
WEB_PID=$!

# Start furl-hub with air live reload.
(
  export PORT="$HUB_PORT"
  exec mise exec -- air -c "$ROOT_DIR/.air.toml"
) &
HUB_PID=$!

wait "$HUB_PID"
