# furl & hub.furl.sh developer recipes

set shell := ["bash", "-euo", "pipefail", "-c"]

# List available recipes
default:
    @just --list

# One-time setup: trust mkcert local CA, generate furl.dev certs, add /etc/hosts entry
dev-setup:
    bash scripts/dev-setup.sh

# Start Postgres 17 + RustFS, run migrations, pick smart port/TLS, and live-reload furl-hub with air
dev:
    bash scripts/dev.sh

# Start furl-hub dev server over plain HTTP (skips TLS)
dev-http:
    FURL_DEV_HTTP=1 bash scripts/dev.sh

# Stop shared local dev containers (Postgres, RustFS, 443 TLS relay)
dev-down:
    docker compose -f docker-compose.hub.yml --profile https-443 down

# Wipe local dev Postgres & RustFS volumes cleanly
dev-reset:
    docker compose -f docker-compose.hub.yml --profile https-443 down -v

# List available dev seeds (e.g. multiformat-pr, cross-pr-graph, merge-torture)
seed-list:
    bash scripts/seed.sh list

# Load one or more dev data seeds into local Hub (e.g. `just seed multiformat-pr` or `just seed all`)
seed +args="list":
    bash scripts/seed.sh {{args}}

# Create a local dev invite code (e.g. `just invite 5 "reef team"`)
invite uses="1" note="local dev":
    DATABASE_URL="${DATABASE_URL:-postgres://furl:furl_dev_password@127.0.0.1:5433/furl_hub?sslmode=disable}" \
      HUB_BASE_URL="${HUB_BASE_URL:-https://hub.furl.dev}" \
      CGO_ENABLED=0 mise exec -- go run ./cmd/furl-hub invite create --uses "{{uses}}" --note "{{note}}"

# Build both static zero-CGo binaries (furl + furl-hub)
build:
    CGO_ENABLED=0 mise exec -- go build ./cmd/furl
    CGO_ENABLED=0 mise exec -- go build ./cmd/furl-hub

# Run full repository verification suite (gofmt, build, vet, race tests)
check:
    @test -z "$(gofmt -l .)" || (echo "unformatted files:" && gofmt -l . && exit 1)
    CGO_ENABLED=0 mise exec -- go build -o /dev/null ./cmd/furl
    CGO_ENABLED=0 mise exec -- go build -o /dev/null ./cmd/furl-hub
    CGO_ENABLED=0 mise exec -- go vet ./...
    CGO_ENABLED=0 mise exec -- go test -race -count=1 ./...
