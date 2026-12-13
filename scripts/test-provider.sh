#!/usr/bin/env sh
set -eu

# Run furl's full provider-backed test battery (including the 6-cell orthogonal
# encryption x signing x full/sparse reliability matrix!) against ANY object-
# storage backend:
#   Cloudflare R2:  ./scripts/test-provider.sh r2://my-test-bucket
#   AWS S3:         ./scripts/test-provider.sh s3://my-test-bucket
#   GCS:            ./scripts/test-provider.sh gs://my-test-bucket
#   Custom S3/MinIO: FURL_TEST_STORE_ENDPOINT=http://127.0.0.1:9000 FURL_TEST_S3_PATH_STYLE=1 \
#                    ./scripts/test-provider.sh s3://my-test-bucket
#
# Optional flags:
#   --matrix-only   Run ONLY the 6-cell orthogonal reliability matrix
#   --count N       Repeat the matrix N times (default: 1)
#   --perf          Also run FURL_PERF=1 ML checkpoint partial-mutation test
#
# Every test scopes itself to a unique random prefix (`furl-test-<hex>`) and
# deletes all created objects on teardown.

PERF=0
MATRIX_ONLY=0
COUNT=1
URI=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --perf) PERF=1 ;;
    --matrix-only) MATRIX_ONLY=1 ;;
    --count)
      shift
      if [ "$#" -eq 0 ]; then
        echo "--count requires an integer argument" >&2
        exit 2
      fi
      COUNT="$1"
      ;;
    --count=*)
      COUNT="${1#--count=}"
      ;;
    -h|--help)
      sed -n '3,19p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      if [ -z "$URI" ]; then
        URI="$1"
      else
        echo "unexpected argument: $1" >&2
        exit 2
      fi
      ;;
  esac
  shift
done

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

if [ -z "$URI" ]; then
  URI="${FURL_TEST_STORE_URI:-}"
fi
if [ -z "$URI" ]; then
  echo "usage: $0 [--matrix-only] [--count N] [--perf] <r2://bucket|s3://bucket|gs://bucket>" >&2
  exit 2
fi

export FURL_TEST_STORE_URI="$URI"

run_go() {
  if command -v mise >/dev/null 2>&1; then
    mise exec -- go "$@"
  else
    go "$@"
  fi
}

echo "==> Running provider battery against: ${FURL_TEST_STORE_URI} (matrix count=${COUNT})"

if [ "$MATRIX_ONLY" -eq 0 ]; then
  echo "==> 1/4: Store contract, conditional CAS, pagination & range reads (./internal/store)"
  CGO_ENABLED=1 run_go test -race -count=1 -timeout 15m -v ./internal/store/

  echo "==> 2/4: Remote integration, encryption, conflicts, diffs, chaos & 5-client simulators (./internal/repo)"
  CGO_ENABLED=1 run_go test -race -count=1 -timeout 25m -v \
    -run 'TestRemote|TestEncrypted|TestWatch|TestChaos|TestMultiClientRandomizedSimulator|TestTwoUserRemote|TestClean|TestCheck' \
    ./internal/repo/
fi

echo "==> 3/4: 6-cell Orthogonal Reliability Matrix (none|age|ssh) x (unsigned|signed) x (full+sparse) x ${COUNT}"
CGO_ENABLED=1 run_go test -race -count="${COUNT}" -timeout 30m -v \
  -run '^TestCoreEngineReliabilityMatrix$' \
  ./internal/repo/

if [ "$PERF" -eq 1 ]; then
  echo "==> 4/4: ML checkpoint partial-mutation perf test (FURL_PERF=1)"
  FURL_PERF=1 FURL_PERF_CHECKPOINT_MB="${FURL_PERF_CHECKPOINT_MB:-16}" \
    CGO_ENABLED=0 run_go test -count=1 -timeout 15m -v -run 'TestPerfMLCheckpointPartialMutation' ./internal/perf/
else
  echo "==> 4/4: Skipping FURL_PERF=1 (pass --perf to include ML checkpoint benchmark)"
fi

echo "==> PASS: full provider battery succeeded against ${FURL_TEST_STORE_URI}"
