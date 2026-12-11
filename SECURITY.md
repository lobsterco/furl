# Security Policy

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

Instead, use **GitHub Private Vulnerability Reporting** on this repository:
[https://github.com/lobsterco/furl/security/advisories/new](https://github.com/lobsterco/furl/security/advisories/new)

We will acknowledge your report within 72 hours and work with you on a coordinated fix and disclosure timeline.

## Scope

We are particularly interested in reports affecting:

- **At-rest encryption (`internal/crypto`):** keyed BLAKE3 chunk IDs, XChaCha20-Poly1305 AEAD with per-object random nonces and AAD, envelope key wrapping (`age` X25519 and SSH Ed25519/RSA recipients), and key rotation/revocation semantics.
- **Commit signing (`internal/crypto/sign.go`):** OpenSSH `SSHSIG` verification, `allowed_signers` enforcement, and `furl verify` / `furl check` integrity checks.
- **Path & workspace safety (`internal/repo`, `internal/workspace`):** path traversal, symlink escapes during materialization or diffing, and sparse-view delete safety.
- **Installer & web viewer (`furl.sh/install.sh`, `internal/diff/render_web.go`):** SHA-256 verification, CSP/XSS isolation for untrusted SVG/notebook/HTML diff assets, and local `--web` server origin binding.

## Supported Versions

Security fixes are applied to the latest `v0.x` release on `main`.
