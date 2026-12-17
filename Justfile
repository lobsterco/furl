# furl CLI developer recipes

set shell := ["bash", "-euo", "pipefail", "-c"]

# List available recipes
default:
    @just --list

# Build static zero-CGo furl binary
build:
    CGO_ENABLED=0 mise exec -- go build ./cmd/furl

# Run full repository verification suite (gofmt, build, vet, race tests)
check:
    @test -z "$(gofmt -l .)" || (echo "unformatted files:" && gofmt -l . && exit 1)
    CGO_ENABLED=0 mise exec -- go build -o /dev/null ./cmd/furl
    CGO_ENABLED=0 mise exec -- go vet ./...
    CGO_ENABLED=1 mise exec -- go test -race -count=1 ./...
