// Package docs provides the curated documentation sections rendered at /docs.
package docs

// TableRow represents one row in an optional documentation table (for example
// the verified object-storage provider compatibility matrix).
type TableRow struct {
	Cells      []string
	Status     string // optional semantic pill rendered in the final column
	StatusTone string // "verified", "probe", "unsupported", "planned"
}

// Table is an optional structured table rendered inside a documentation Section.
type Table struct {
	Headers []string
	Rows    []TableRow
}

// Section is one block inside a documentation page.
type Section struct {
	Heading string
	Body    string
	Table   *Table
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
			Lead:  "Go from zero to a versioned repository in 10 seconds locally — no cloud credentials required — then point it at encrypted object storage or furl Hub when ready.",
			Order: 1,
			Sections: []Section{
				{
					Heading: "1. Install the static binary",
					Body:    "furl ships as one zero-CGo Go binary with no runtime dependencies. Install with the script or Go, and self-update later with furl update. Learn more at https://furl.sh and https://hub.furl.sh.",
					Lang:    "sh",
					Code: `curl -fsSL https://furl.sh/install.sh | sh
# or with Go 1.27+:
GOBIN="$HOME/.local/bin" CGO_ENABLED=0 go install github.com/lobsterco/furl/cmd/furl@latest

# keep the installed binary up to date:
furl update`,
				},
				{
					Heading: "2. 10-second local quickstart (no cloud credentials)",
					Body:    "Try furl entirely locally first. It respects .gitignore and .furlignore automatically, and ignores .git/ by default so you can adopt it safely alongside Git.",
					Lang:    "sh",
					Code: `mkdir demo && cd demo
echo 'hello furl' > notes.txt

furl init
furl status
furl commit "first snapshot"

# edit files, then inspect a visual semantic diff in your browser
echo 'second line' >> notes.txt
furl diff --web

# create a Copy-on-Write branch directory from HEAD
furl branch new exp-1`,
				},
				{
					Heading: "3. Branch, diff, and merge without conflict markers",
					Body:    "Every branch gets an instant Copy-on-Write directory (APFS clonefile / Linux FICLONE). Merge never writes <<<<<<< markers into your files. The furl cd shortcut needs the shell wrapper; enable it once below (or use furl branch new <name> and cd to the printed path).",
					Lang:    "sh",
					Code: `# Enable shell integration so furl cd can change directories (zsh; also bash, fish):
eval "$(furl shell-init zsh)"

furl cd --new exp-lr             # create branch + CoW dir and jump in (or: furl branch new exp-lr)
# edit train.py...
furl diff --web                  # opens visual semantic diff in your browser
furl commit "tune lr" -k lr=3e-4
furl cd main
furl merge exp-lr --incoming     # copies clean changes, stages conflict copies in .furl/merge/
furl commit "merge exp-lr"`,
				},
				{
					Heading: "4. Point it at a cloud bucket (R2, S3, or GCS)",
					Body:    "When you are ready to share or back up, bind a remote. furl never creates buckets and probes conditional-write support. Git identity and SSH signing keys are inherited automatically; commit signing with -S is optional.",
					Lang:    "sh",
					Code: `# Cloudflare R2 (see Cloud Storage Providers for AWS S3 and GCS):
export R2_ACCOUNT_ID="<32-hex-account-id>"
export R2_ACCESS_KEY_ID="<token-access-key-id>"
export R2_SECRET_ACCESS_KEY="<token-secret-access-key>"

# Bind the existing local demo/ repo to R2 and push:
furl remote add origin r2://my-bucket/my-project && furl push

# Or initialize a brand-new encrypted repo:
furl init r2://my-bucket/my-project --encrypt
furl status
furl commit "initial snapshot"
furl push

# Optional: enable SSH commit signing for this repo
furl identity set --signing-key ~/.ssh/id_ed25519.pub --sign
furl commit -S "signed snapshot"`,
				},
				{
					Heading: "5. furl Hub (hub.furl.sh) & furl diff --share",
					Body:    "hub.furl.sh is an optional collaboration control plane: host repos on Hub-managed zero-egress R2 with direct-to-blob presigned transfers, or connect an existing S3 / R2 / GCS bucket as BYOBS. Pull requests render the same 14 built-in semantic diff adapters as furl diff, and furl diff --share uploads a zero-signup visual diff link to hub.furl.sh/d/<id> with no account required (--ttl accepts 1h-30d). Authenticate with furl hub login, manage PRs with furl hub pr, and configure CI or GitHub mirroring with furl hub ci setup and furl hub mirror setup. Top-level furl login and furl pr remain compatibility aliases.",
					Lang:    "sh",
					Code: `furl hub login                               # device-code flow (or --token / --username)
furl hub whoami
furl hub pr ls
furl hub pr create --title "Tune LR" --head exp-lr --base main
furl hub pr view 1
furl hub pr merge 1 --delete-branch -y

furl hub ci setup --github owner/furl-ci --runner blacksmith-4vcpu-ubuntu-2404
furl hub mirror setup --github owner/repo

furl diff main exp-lr --share                # zero-signup link: https://hub.furl.sh/d/<id>
furl diff main exp-lr --share --ttl 7d --json`,
				},
			},
		},
		{
			Slug:  "providers",
			Title: "Cloud Storage Providers",
			Lead:  "furl talks directly to your own bucket using atomic conditional writes for lock-free refs, with zero servers required.",
			Order: 2,
			Sections: []Section{
				{
					Heading: "Verified Provider Compatibility Matrix",
					Body:    "Every verified provider below has been tested live against furl's 6-check compatibility probe (auth, create-once If-None-Match, CAS If-Match, byte-range reads, StartAfter pagination, cleanup) and our 60-test -race reliability battery (chaos recovery, age/SSH encryption, 5-client concurrent simulators, and the 6-cell encryption × signing × sparse matrix).",
					Table: &Table{
						Headers: []string{"Provider", "URI Scheme", "Conditional CAS", "Notes", "Status"},
						Rows: []TableRow{
							{Cells: []string{"Cloudflare R2", "r2:// or s3://", "If-None-Match / If-Match", "$0 egress · 6/6 probe + full battery"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"AWS S3", "s3://", "If-None-Match / If-Match", "Standard AWS SDK v2 chain · 60/60 battery"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"Google Cloud Storage", "gs://", "ifGenerationMatch", "Native GCS API (not S3-interop) · 60/60 battery"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"DigitalOcean Spaces", "s3://", "If-None-Match / If-Match", "Ceph RGW · 60/60 battery (258s)"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"Tigris", "s3://", "If-None-Match / If-Match", "Global S3 (t3.storage.dev) · 60/60 battery"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"MinIO (self-hosted)", "s3:// --path-style", "If-None-Match / If-Match", "On-prem & GPU clusters · 60/60 battery"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"RustFS (self-hosted)", "s3:// --path-style", "If-None-Match / If-Match", "CI default emulator on every PR"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"SeaweedFS (self-hosted)", "s3:// --path-style", "If-None-Match / If-Match", "Distributed Apache-2.0 S3 · 6/6 probe"}, Status: "Probe Pass", StatusTone: "probe"},
							{Cells: []string{"Local filesystem", "file://", "Atomic rename / lock", "Zero-network local & NFS testing"}, Status: "Verified", StatusTone: "verified"},
							{Cells: []string{"Backblaze B2", "s3://", "Unsupported (HTTP 501)", "S3 & native B2 APIs lack conditional PutObject"}, Status: "Unsupported", StatusTone: "unsupported"},
							{Cells: []string{"Garage (v2.0.0)", "s3:// --path-style", "Ignored (HTTP 200)", "Silently ignores If-None-Match and overwrites"}, Status: "Unsupported", StatusTone: "unsupported"},
							{Cells: []string{"Azure Blob Storage", "az:// (planned)", "If-Match / If-None-Match", "Requires native Azure backend (non-S3 API)"}, Status: "Planned", StatusTone: "planned"},
						},
					},
				},
				{
					Heading: "Verify any bucket in 2 seconds (furl remote probe)",
					Body:    "Before trusting a new S3-compatible provider, run furl remote probe. It checks auth, create-once, compare-and-swap (stale ETag & missing key), range reads, StartAfter cursor pagination, and cleans up all probe objects automatically.",
					Lang:    "sh",
					Code: `# Probe any S3-compatible endpoint directly (no repo required):
furl remote probe s3://my-bucket --endpoint https://t3.storage.dev
furl remote probe s3://my-bucket --endpoint http://127.0.0.1:9000 --path-style
furl remote probe r2://my-bucket --json`,
				},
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
					Code: `export AWS_REGION="us-east-2"
furl init s3://my-bucket/project
furl clone s3://my-bucket/project ./project`,
				},
				{
					Heading: "Google Cloud Storage (gs://)",
					Body:    "Uses the native GCS API with ifGenerationMatch preconditions (GCS's S3-interop API ignores If-Match/If-None-Match). Authenticates automatically via Application Default Credentials.",
					Lang:    "sh",
					Code: `gcloud auth application-default login
furl init gs://my-gcs-bucket/project
furl clone gs://my-gcs-bucket/project ./project`,
				},
				{
					Heading: "DigitalOcean Spaces & Tigris (s3:// + --endpoint)",
					Body:    "Both DigitalOcean Spaces and Tigris pass furl's full 60-test reliability battery via standard S3 credentials plus --endpoint.",
					Lang:    "sh",
					Code: `# DigitalOcean Spaces (match AWS_REGION to your Space region, e.g. sfo3 / nyc3):
export AWS_REGION="sfo3"
furl init s3://my-space/project --endpoint https://sfo3.digitaloceanspaces.com

# Tigris global object storage:
export AWS_REGION="auto"
furl init s3://my-tigris-bucket/project --endpoint https://t3.storage.dev`,
				},
				{
					Heading: "Self-Hosted S3 (MinIO, RustFS, SeaweedFS)",
					Body:    "For on-prem clusters, GPU boxes, or local development, pass --endpoint and --path-style. Avoid Garage v2.0.0 and Backblaze B2 until they enforce conditional PutObject preconditions.",
					Lang:    "sh",
					Code: `export AWS_REGION="us-east-1"
export AWS_ACCESS_KEY_ID="minioadmin"
export AWS_SECRET_ACCESS_KEY="minioadmin"

furl init s3://my-bucket/project --endpoint http://127.0.0.1:9000 --path-style`,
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
					Body:    "If .furl/views/default.view exists, clone, furl branch new (alias fork), and furl cd apply it automatically unless --full or --view is passed.",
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
					Body:    "Run furl diff on any commit, branch, or working tree. All 14 built-in adapters ship in the binary: text, json, csv/tsv, ipynb, parquet, sqlite, safetensors, npy/npz, image, svg, audio, archive, pdf, and binary. They automatically inspect Parquet schemas and row counts, Jupyter cells (stripping execution noise), SQLite tables, CSV/TSV rows, Safetensors and NumPy headers, images, SVG, audio metadata, archives, PDFs, JSON, and source code.",
					Lang:    "sh",
					Code: `furl diff                         # semantic diff against HEAD
furl diff main exp-lr             # compare two branches or commits
furl diff --stat                  # fast summary with zero blob downloads
furl diff --json                  # structured JSON output for scripts and agents
furl diff --web                   # opens side-by-side images, tables & code in your browser
furl diff --share                 # zero-signup share link on hub.furl.sh/d/<id>`,
				},
				{
					Heading: "Optional custom diff commands in .furl/diff.toml",
					Body:    "If your team has a proprietary internal file format, map a filename glob to an external plugin executable (or builtin:<name>) in the flat [adapters] table of .furl/diff.toml. External plugins are also discovered automatically as furl-diff-<ext> on PATH.",
					Lang:    "toml",
					Code: `# .furl/diff.toml
[adapters]
"*.myfmt" = "my-internal-differ"
"*.parquet" = "builtin:parquet"`,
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
