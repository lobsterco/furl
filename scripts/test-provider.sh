#!/usr/bin/env sh
set -eu

# Run furl's full provider-backed test battery against ANY object-storage backend:
#   Cloudflare R2:  ./scripts/test-provider.sh r2://my-test-bucket
#   AWS S3:         ./scripts/test-provider.sh s3://my-test-bucket
#   GCS:            ./scripts/test-provider.sh gs://my-test-bucket
#   Custom S3/MinIO: FURL_TEST_STORE_ENDPOINT=http://127.0.0.1:9000 FURL_TEST_S3_PATH_STYLE=1 \
#                    ./scripts/test-provider.sh s3://my-test-bucket
#
# Optional flags:
#   --perf          Also run FURL_PERF=1 ML checkpoint partial-mutation test
#
# Every test scopes itself to a unique random prefix (`furl-test-<hex>`) and
# deletes all created objects on teardown.

PERF=0
URI=""
for arg in "$@"; do
  case "$arg" in
    --perf) PERF=1 ;;
    -h|--help)
      sed -n '3,16p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      if [ -z "$URI" ]; then
        URI="$arg"
      else
        echo "unexpected argument: $arg" >&2
        exit 2
      fi
      ;;
  esac
done

if [ -z "$URI" ]; then
  URI="${FURL_TEST_STORE_URI:-}"
fi
if [ -z "$URI" ]; then
  echo "usage: $0 [--perf] <r2://bucket|s3://bucket|gs://bucket>" >&2
  exit 2
fi

export FURL_TEST_STORE_URI="$URI"

echo "==> Running full provider test battery against: ${FURL_TEST_STORE_URI}"
echo "==> 1/3: Store contract, conditional CAS, pagination & range reads (./internal/store)"
CGO_ENABLED=1 mise exec -- go test -race -count=1 -timeout 15m -v ./internal/store/

echo "==> 2/3: Remote integration, encryption, remote/<branch> & header-only diffs, chaos & 5-client simulators (./internal/repo)"
CGO_ENABLED=1 mise exec -- go test -race -count=1 -timeout 20m -v \
  -run 'TestRemote|TestEncrypted|TestWatch|TestChaos|TestMultiClientRandomizedSimulator|TestClean|TestCheck' \
  ./internal/repo/

if [ "$PERF" -eq 1 ]; then
  echo "==> 3/3: ML checkpoint partial-mutation perf test (FURL_PERF=1)"
  FURL_PERF=1 FURL_PERF_CHECKPOINT_MB="${FURL_PERF_CHECKPOINT_MB:-16}" \
    CGO_ENABLED=0 mise exec -- go test -count=1 -timeout 15m -v -run 'TestPerfMLCheckpointPartialMutation' ./internal/perf/
else
  echo "==> 3/3: Skipping FURL_PERF=1 (pass --perf to include ML checkpoint benchmark)"
fi

echo "==> PASS: full provider battery succeeded against ${FURL_TEST_STORE_URI}"
