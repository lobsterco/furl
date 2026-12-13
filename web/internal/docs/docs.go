// Package docs provides the curated documentation sections rendered at /docs.
package docs

// Section is one block inside a documentation page.
type Section struct {
	Heading string
	Body    string
	Code    string
	Lang    string
}

// Page is one documentation article.
type Page struct {
	Slug     string
	Title    string
	Lead     string
	Order    int
	Sections []Section
}

// All returns the ordered documentation pages for furl.sh/docs.
func All() []Page {
	return []Page{
		{
			Slug:  "quickstart",
			Title: "Quickstart",
			Lead:  "Go from zero to an encrypted, object-storage-backed repository in 60 seconds.",
			Order: 1,
			Sections: []Section{
				{
					Heading: "1. Install the static binary",
					Body:    "furl ships as one zero-CGo Go binary with no runtime dependencies.",
					Lang:    "sh",
					Code: `curl -fsSL https://furl.sh/install.sh | sh
# or with Go 1.27+:
GOBIN="$HOME/.local/bin" CGO_ENABLED=0 go install github.com/lobsterco/furl/cmd/furl@latest

# Optional: enable 'furl cd <branch>' in your shell
eval "$(furl shell-init zsh)"   # or: bash, fish`,
				},
				{
					Heading: "2. Initialize inside any directory",
					Body:    "furl respects .gitignore and .furlignore automatically, and ignores .git/ by default so you can adopt it safely alongside Git.",
					Lang:    "sh",
					Code: `cd my-project
furl init r2://my-bucket/my-project --encrypt
furl status
furl commit -S "initial snapshot"
furl push`,
				},
				{
					Heading: "3. Branch, diff, and merge without conflict markers",
					Body:    "Every branch gets an instant Copy-on-Write directory (APFS clonefile / Linux FICLONE). Merge never writes <<<<<<< markers into your files.",
					Lang:    "sh",
					Code: `furl cd --new exp-lr             # or: furl branch new exp-lr (shorthand: -n)
# edit train.py...
furl diff --web                  # opens visual semantic diff in your browser
furl commit "tune lr" -k lr=3e-4
furl cd main
furl merge exp-lr --incoming     # copies clean changes, stages conflict copies in .furl/merge/
furl commit "merge exp-lr"`,
				},
			},
		},
		{
			Slug:  "providers",
			Title: "Cloud Storage Providers",
			Lead:  "furl talks directly to your own bucket using conditional writes for atomic refs, with zero servers required.",
			Order: 2,
			Sections: []Section{
				{
					Heading: "Cloudflare R2 (r2://)",
					Body:    "First-class r2:// URIs resolve R2_* environment variables without clobbering existing AWS_* credentials, set region=auto, and persist the account endpoint in .furl/repo.json.",
					Lang:    "sh",
					Code: `export R2_ACCOUNT_ID="<32-hex-account-id>"
export R2_ACCESS_KEY_ID="<token-access-key-id>"
export R2_SECRET_ACCESS_KEY="<token-secret-access-key>"

furl init r2://my-bucket/project --encrypt
furl clone r2://my-bucket/project ./project`,
				},
				{
					Heading: "AWS S3 (s3://)",
					Body:    "Uses the standard AWS SDK v2 credential chain (profiles, SSO, STS, IAM roles, or AWS_* environment variables) and native S3 If-None-Match / If-Match conditional PUTs.",
					Lang:    "sh",
					Code: `export AWS_REGION="us-east-1"
furl init s3://my-bucket/project
# Custom S3-compatible endpoints (RustFS, MinIO, B2):
furl init s3://my-bucket/project --endpoint http://127.0.0.1:9000 --path-style`,
				},
				{
					Heading: "Google Cloud Storage (gs://)",
					Body:    "Uses the native GCS API with ifGenerationMatch preconditions (GCS's S3-interop API ignores If-Match/If-None-Match). Authenticates automatically via Application Default Credentials.",
					Lang:    "sh",
					Code: `gcloud auth application-default login
furl init gs://my-gcs-bucket/project
furl clone gs://my-gcs-bucket/project ./project`,
				},
			},
		},
		{
			Slug:  "sparse-views",
			Title: "Sparse Views & Large Data",
			Lead:  "Version terabytes of weights alongside source code while materializing only what each machine needs.",
			Order: 3,
			Sections: []Section{
				{
					Heading: "Define versioned views in .furl/views/",
					Body:    "If .furl/views/default.view exists, clone, branch fork, and furl cd apply it automatically unless --full or --view is passed.",
					Lang:    "text",
					Code: `# .furl/views/default.view
src/**
configs/**
.furl/views/**
!weights/**`,
				},
				{
					Heading: "Track ignored Git data via .furlignore",
					Body:    "furl evaluates .gitignore first and .furlignore second in every directory, so a negation in .furlignore tracks large assets that Git ignores.",
					Lang:    "text",
					Code: `# .gitignore
node_modules/
weights/

# .furlignore
!weights/`,
				},
				{
					Heading: "Hydrate, evict, and delete remotely",
					Body:    "Unmaterialized files are carried forward untouched on commit and never treated as deletions.",
					Lang:    "sh",
					Code: `furl ls                           # [local] / [remote] / [mixed] per directory
furl fetch weights/ckpt-04.bin    # download only one checkpoint
furl evict weights/ckpt-04.bin    # free local disk, keep in repository
furl rm weights/old-ckpt.bin      # delete [remote] file with zero downloads`,
				},
			},
		},
		{
			Slug:  "security",
			Title: "Encryption & Commit Signing",
			Lead:  "Zero-knowledge bucket encryption with age/SSH keys and cryptographic commit provenance via ssh-agent.",
			Order: 4,
			Sections: []Section{
				{
					Heading: "At-rest envelope encryption (--encrypt)",
					Body:    "A random 32-byte master key is split via BLAKE3 DeriveKey into domain-separated subkeys: keyed BLAKE3 chunk IDs (preserving intra-repo dedup without leaking plaintext hashes) and XChaCha20-Poly1305 with fresh 24-byte nonces and AAD binding across chunks, packs, indexes, manifests, snapshots, and push events.",
					Lang:    "sh",
					Code: `furl init r2://my-bucket/secret-proj --encrypt
furl key ls
furl key add ~/.ssh/teammate_ed25519.pub --label alice
furl key add age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p --label gpu-ci
furl key rm alice`,
				},
				{
					Heading: "OpenSSH SSHSIG commit signing",
					Body:    "Signs the canonical snapshot payload using your ssh-agent (1Password, Touch ID, YubiKey, or ~/.ssh/id_ed25519). Tracked .furl/allowed_signers (and Git's gpg.ssh.allowedSignersFile) verify trust.",
					Lang:    "sh",
					Code: `furl identity set --global --sign
furl commit -S "verified checkpoint"
furl verify HEAD
furl log --show-signature -n 5`,
				},
			},
		},
		{
			Slug:  "diffs",
			Title: "Built-in Semantic Diffs",
			Lead:  "Rich diff views for datasets, notebooks, databases, images, and code ship right inside the furl binary.",
			Order: 5,
			Sections: []Section{
				{
					Heading: "Terminal, JSON, and visual --web diffs",
					Body:    "Run furl diff on any commit, branch, or working tree. Built-in adapters automatically inspect Parquet schemas and row counts, Jupyter cells (stripping execution noise), SQLite tables, CSV/TSV files, images, and source code.",
					Lang:    "sh",
					Code: `furl diff                         # semantic diff against HEAD
furl diff main exp-lr             # compare two branches or commits
furl diff --stat                  # fast summary with zero blob downloads
furl diff --json                  # structured JSON output for scripts and agents
furl diff --web                   # opens side-by-side images, tables & code in your browser`,
				},
				{
					Heading: "Optional custom diff commands in .furl/diff.toml",
					Body:    "If your team has a proprietary internal file format, you can still wire a custom local executable per extension in .furl/diff.toml.",
					Lang:    "toml",
					Code: `[adapters.myformat]
command = ["my-internal-differ"]
extensions = [".myfmt"]`,
				},
			},
		},
		{
			Slug:  "migrating-from-git",
			Title: "Migrating from Git",
			Lead:  "Run furl alongside Git today to replace Git LFS and DVC, or import full Git history losslessly (and export back any time).",
			Order: 6,
			Sections: []Section{
				{
					Heading: "1. Coexistence mode: drop Git LFS and DVC without leaving GitHub",
					Body:    "Initialize furl right inside an existing Git repository. Add --alongside-git to exclude .furl/ from git status automatically, punch holes in .gitignore with .furlignore for large weights or datasets, and install optional Git hooks so every git commit is mirrored into furl.",
					Lang:    "sh",
					Code: `cd my-existing-git-repo
furl init r2://my-bucket/my-project --alongside-git

# Let Git keep ignoring weights/, while furl tracks them natively:
echo '!weights/**' >> .furlignore
echo '!data/*.parquet' >> .furlignore

# Optional: auto-mirror every git commit (tagged with git_sha) and push
furl git hooks install --push
furl git hooks status`,
				},
				{
					Heading: "2. Full Git history + Git LFS import",
					Body:    "Import complete Git commit DAGs (branches, tags, multi-parent and octopus merges, orphan roots, executable bits, and symlinks) into furl. Pass --resolve-lfs to dereference Git LFS pointers directly into native FastCDC packs, or --incremental for ongoing CI mirroring.",
					Lang:    "sh",
					Code: `mkdir my-furl-repo && cd my-furl-repo
furl init r2://my-bucket/my-project --encrypt
furl import git ../my-git-repo --resolve-lfs
furl check --deep
furl push

# Ongoing incremental sync from Git (skips already-imported git_sha commits):
furl import git ../my-git-repo --incremental`,
				},
				{
					Heading: "3. Zero lock-in: export back to Git",
					Body:    "Export any furl branch or full history back into a Git repository via git fast-import, preserving exact commit DAGs and tree hashes. Use --max-file-size to exclude multi-GB model weights when exporting code back to Git.",
					Lang:    "sh",
					Code: `furl export git ./exported-git
furl export git ./code-only-git --max-file-size 50MiB`,
				},
			},
		},
	}
}

// Get finds one documentation page by slug.
func Get(slug string) (Page, bool) {
	for _, p := range All() {
		if p.Slug == slug {
			return p, true
		}
	}
	return Page{}, false
}
