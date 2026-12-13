#!/usr/bin/env bash
# One-time local HTTPS setup for https://furl.dev (and *.furl.dev) using mkcert.
set -euo pipefail

CERT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/furl/dev-certs"
CERT_FILE="$CERT_DIR/furl.dev.pem"
KEY_FILE="$CERT_DIR/furl.dev-key.pem"

echo "==> Ensuring mise tools (go, air, mkcert) are installed..."
mise install

echo "==> Installing mkcert local root CA (may prompt for your password once)..."
mise exec -- mkcert -install

mkdir -p "$CERT_DIR"
echo "==> Generating local TLS certs in $CERT_DIR for furl.dev, *.furl.dev, localhost..."
mise exec -- mkcert \
  -cert-file "$CERT_FILE" \
  -key-file "$KEY_FILE" \
  furl.dev "*.furl.dev" localhost 127.0.0.1 ::1

if grep -qE '(^|[[:space:]])furl\.dev([[:space:]]|$)' /etc/hosts && \
   grep -qE '(^|[[:space:]])hub\.furl\.dev([[:space:]]|$)' /etc/hosts; then
  echo "==> /etc/hosts already has furl.dev and hub.furl.dev"
else
  echo "==> Adding furl.dev and hub.furl.dev to /etc/hosts (requires sudo)..."
  printf '\n# furl local dev\n127.0.0.1 furl.dev hub.furl.dev\n' | sudo tee -a /etc/hosts >/dev/null
fi

echo ""
echo "Local dev TLS setup complete!"
echo "  Cert: $CERT_FILE"
echo "  Key:  $KEY_FILE"
echo "Run 'just dev' to start furl-hub at https://furl.dev"
