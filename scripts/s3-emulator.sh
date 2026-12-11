#!/usr/bin/env bash
# Start or stop a persistent RustFS S3 emulator for manual furl testing.
#
#   ./scripts/s3-emulator.sh start [data-dir]
#   ./scripts/s3-emulator.sh stop
#   ./scripts/s3-emulator.sh status
#
# It prints the endpoint and credentials to export. Tests start their own
# throwaway instance and do not use this script.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if command -v mise >/dev/null 2>&1; then
  GO=(mise exec -- go)
else
  GO=(go)
fi

IMAGE="${FURL_S3_EMULATOR_IMAGE:-rustfs/rustfs:1.0.3}"
NAME="${FURL_S3_EMULATOR_NAME:-furl-s3-emulator}"
ACCESS_KEY="${FURL_S3_EMULATOR_ACCESS_KEY:-furltest}"
SECRET_KEY="${FURL_S3_EMULATOR_SECRET_KEY:-furltestsecret}"
PORT="${FURL_S3_EMULATOR_PORT:-9000}"
BUCKET="${FURL_S3_EMULATOR_BUCKET:-furl}"

cmd="${1:-start}"
case "$cmd" in
  start)
    data_dir="${2:-${FURL_S3_EMULATOR_DATA:-$(mktemp -d "${TMPDIR:-/tmp}/furl-s3-data-XXXXXX")}}"
    mkdir -p "$data_dir"
    docker pull "$IMAGE" >/dev/null
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    docker run -d --name "$NAME" \
      -p "127.0.0.1:${PORT}:9000" \
      -v "${data_dir}:/data" \
      -e "RUSTFS_ACCESS_KEY=${ACCESS_KEY}" \
      -e "RUSTFS_SECRET_KEY=${SECRET_KEY}" \
      "$IMAGE" >/dev/null
    printf 'waiting for RustFS'
    for _ in $(seq 1 60); do
      if curl -fsS -o /dev/null "http://127.0.0.1:${PORT}/" 2>/dev/null \
         || [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:${PORT}/" || true)" = "403" ]; then
        printf '\n'
        break
      fi
      printf '.'
      sleep 0.5
    done

    # Create the bucket furl will use. furl never creates buckets itself, so a
    # typo in a bucket name cannot silently provision one.
    AWS_ACCESS_KEY_ID="$ACCESS_KEY" \
    AWS_SECRET_ACCESS_KEY="$SECRET_KEY" \
    AWS_REGION=us-east-1 \
      "${GO[@]}" run ./scripts/s3mkbucket \
        -endpoint "http://127.0.0.1:${PORT}" \
        -bucket "$BUCKET" >/dev/null

    cat <<EOF
RustFS is running (data: ${data_dir})

  export AWS_ACCESS_KEY_ID=${ACCESS_KEY}
  export AWS_SECRET_ACCESS_KEY=${SECRET_KEY}
  export AWS_REGION=us-east-1

  furl init s3://${BUCKET}/my-project --endpoint http://127.0.0.1:${PORT} --path-style
EOF
    ;;
  stop)
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    echo "stopped $NAME"
    ;;
  status)
    docker ps --filter "name=${NAME}" --format '{{.Names}}  {{.Status}}  {{.Ports}}'
    ;;
  *)
    echo "usage: $0 {start [data-dir]|stop|status}" >&2
    exit 2
    ;;
esac
