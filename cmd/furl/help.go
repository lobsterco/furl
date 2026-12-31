package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Flag registration helpers bind an optional 1-letter short flag and a long
// flag to the same backing variable so printFlagSetUsage can group them onto
// a single `-n, --new` line.
func boolFlag(fs *flag.FlagSet, p *bool, short, long string, def bool, usage string) {
	if short != "" {
		fs.BoolVar(p, short, def, usage)
	}
	if long != "" {
		fs.BoolVar(p, long, def, usage)
	}
}

func stringFlag(fs *flag.FlagSet, p *string, short, long, def, usage string) {
	if short != "" {
		fs.StringVar(p, short, def, usage)
	}
	if long != "" {
		fs.StringVar(p, long, def, usage)
	}
}

func intFlag(fs *flag.FlagSet, p *int, short, long string, def int, usage string) {
	if short != "" {
		fs.IntVar(p, short, def, usage)
	}
	if long != "" {
		fs.IntVar(p, long, def, usage)
	}
}

func varFlag(fs *flag.FlagSet, v flag.Value, short, long, usage string) {
	if short != "" {
		fs.Var(v, short, usage)
	}
	if long != "" {
		fs.Var(v, long, usage)
	}
}

const hiddenFlagMarker = "hidden: "

// hiddenBoolFlag registers a bool flag that is accepted for compatibility but
// omitted from generated help output.
func hiddenBoolFlag(fs *flag.FlagSet, p *bool, long, usage string) {
	fs.BoolVar(p, long, false, hiddenFlagMarker+usage)
}

type cmdHelpSpec struct {
	Synopsis string
	Summary  string
	Examples []string
}

var commandHelp = map[string]cmdHelpSpec{
	"init": {
		Synopsis: "furl init [remote-uri] [dir] [flags]",
		Summary:  "Initialize a furl repository in place or in dir, optionally bound to a remote URI (r2://, s3://, gs://, file://, or https:// Hub). A bare path is always treated as a directory; local-folder remotes require file://. Remote init verifies conditional writes on custom endpoints (known providers skip the probe) and rolls back cleanly on failure.",
		Examples: []string{
			"furl init                                      # local-only repository in current dir",
			"furl init ./project                            # local-only repository in ./project",
			"furl init r2://my-bucket/proj --encrypt        # Cloudflare R2 with age/SSH encryption",
			"furl init gs://my-bucket/proj --sign           # GCS with required SSH commit signing",
			"furl init s3://my-bucket/proj --no-gitignore   # ignore .gitignore rules",
			"furl init file:///tmp/furl-remote ./project    # local folder remote in ./project",
		},
	},
	"clone": {
		Synopsis: "furl clone <remote> [dir] [flags]",
		Summary:  "Clone a remote repository into [dir] (defaults to a new subdirectory named after the repo, like `git clone`; pass `.` to clone into the current directory). Checks out main by default, or the only remote branch when main is absent. Applies .furl/views/default.view automatically unless --all-paths, --view, or --only is given. Clones keep the current snapshot locally by default; pass `--depth N` (tip=1, 0 = all reachable ancestors), optionally with `--all-refs` (all branches/tags) and `--metadata-only` (no history file content), to fetch selected history into the durable local store too.",
		Examples: []string{
			"furl clone https://hub.furl.sh/org/ml-workbench",
			"furl clone r2://my-bucket/proj --view code",
			"furl clone gs://my-bucket/proj ./custom-dir --all-paths",
			"furl clone s3://my-bucket/proj . --branch exp-1",
			"furl clone r2://my-bucket/proj --depth 10",
			"furl clone r2://my-bucket/proj --depth 0 --metadata-only",
		},
	},
	"remote": {
		Synopsis: "furl remote [ls|add|set|rename|default|rm|probe] [flags]",
		Summary:  "List, manage, or probe named object-storage remotes (default: origin). Named remotes can be passed to `push`, `pull`, `watch`, `check`, `clean`, and `<remote>/<branch>` refs.",
		Examples: []string{
			"furl remote                                    # list configured remotes",
			"furl remote add r2 r2://my-bucket/proj         # add a second remote",
			"furl remote set origin s3://new-bucket/proj    # update a remote URI or flags",
			"furl remote probe                              # verify default remote compatibility",
			"furl remote probe s3://my-bucket/test          # probe any bucket URI directly",
			"furl remote default r2                         # switch default remote",
			"furl remote rename r2 public                   # rename a remote",
			"furl remote rm public -y                       # remove a remote",
		},
	},
	"remote add": {
		Synopsis: "furl remote add <name> <uri> [flags]",
		Summary:  "Register a new named remote (r2://, s3://, gs://, or file://). Pass -d/--default to make it the default remote.",
		Examples: []string{
			"furl remote add origin r2://my-bucket/proj",
			"furl remote add mirror gs://my-gcs-bucket/proj",
			"furl remote add s3 s3://my-bucket/proj --endpoint http://127.0.0.1:9000 --path-style",
		},
	},
	"remote set": {
		Synopsis: "furl remote set <name> [uri] [flags]",
		Summary:  "Update the URI, endpoint, path-style, or default status of an existing remote.",
		Examples: []string{
			"furl remote set origin r2://new-bucket/proj",
			"furl remote set origin --endpoint https://custom.r2.endpoint --path-style",
			"furl remote set mirror --default",
		},
	},
	"remote rename": {
		Synopsis: "furl remote rename <old> <new>",
		Summary:  "Rename a configured remote.",
		Examples: []string{
			"furl remote rename origin upstream",
		},
	},
	"remote rm": {
		Synopsis: "furl remote rm <name> [-y|--yes]",
		Summary:  "Remove a configured remote from .furl/repo.json (does not delete objects from the bucket). Prompts for confirmation unless -y/--yes is passed.",
		Examples: []string{
			"furl remote rm mirror",
			"furl remote rm mirror -y",
		},
	},
	"remote default": {
		Synopsis: "furl remote default <name>",
		Summary:  "Set the default remote used when no remote name is passed to push, pull, watch, or remote/<branch>.",
		Examples: []string{
			"furl remote default r2",
		},
	},
	"remote probe": {
		Synopsis: "furl remote probe [name|uri] [flags]",
		Summary:  "Run a live 6-step compatibility probe (auth/bucket, If-None-Match create-once, If-Match CAS, byte-range read, StartAfter offset list, and Delete cleanup) against a configured remote or any bucket URI (works outside a repository too).",
		Examples: []string{
			"furl remote probe",
			"furl remote probe origin",
			"furl remote probe s3://my-bucket/probe --endpoint https://s3.us-east-005.backblazeb2.com",
			"furl remote probe r2://my-bucket/probe --json",
		},
	},
	"push": {
		Synopsis: "furl push [remote] [--force-tags]",
		Summary:  "Upload immutable packs, manifests, and snapshots, then atomically fast-forward the remote branch ref using conditional writes. Pass a remote name to push/mirror to a non-default remote. New local tags are added; if a local tag points at a different snapshot than the remote tag, push fails unless --force-tags is passed (or the remote tag is removed with `furl tag rm <name> --remote`).",
		Examples: []string{
			"furl push                        # push to default remote (origin)",
			"furl push r2                     # push/mirror to named remote 'r2'",
			"furl push --force-tags           # overwrite remote tags moved locally with --force",
		},
	},
	"pull": {
		Synopsis: "furl pull [remote]",
		Summary:  "Fast-forward the current branch from the default (or named) remote. If histories diverged, leaves HEAD untouched and directs you to `furl merge <remote>/<branch>`.",
		Examples: []string{
			"furl pull                        # pull from default remote",
			"furl pull r2                     # pull from named remote 'r2'",
		},
	},
	"status": {
		Synopsis: "furl status [paths...] [flags]",
		Summary:  "Show uncommitted working-tree changes, active sparse view, and any in-progress merge conflicts (with base/theirs paths). Paths resolve relative to the current directory. Pass --short/-s or --porcelain for machine-readable `<code> <path>` lines (A/M/D/C/U).",
		Examples: []string{
			"furl status",
			"furl status .                # scope to current subdirectory",
			"furl status --json",
		},
	},
	"commit": {
		Synopsis: "furl commit <message> [paths...] [flags]",
		Summary:  "Record a snapshot of the working tree (no staging area). Pass paths to commit only selected files/directories while leaving other edits on disk. A clean-tree no-op exits nonzero with `nothing to commit`.",
		Examples: []string{
			`furl commit "tune learning rate" -k lr=3e-4`,
			`furl commit -S "signed checkpoint"           # sign with SSH key / ssh-agent`,
			`furl commit "fleet fix" .                    # commit only current subdirectory`,
		},
	},
	"diff": {
		Synopsis: "furl diff [from] [to] [paths...] [flags]",
		Summary:  "Compare working tree against HEAD, or compare two branches/snapshots using built-in semantic adapters (text, parquet, csv, ipynb, sqlite, images).",
		Examples: []string{
			"furl diff                        # working tree vs HEAD",
			"furl diff src/                   # working tree vs HEAD under src/",
			"furl diff main exp-1             # compare two branches",
			"furl diff remote/main            # compare working tree against remote/main",
			"furl diff main exp-1 data/       # compare two branches under data/",
			"furl diff --stat                 # fast summary with zero blob downloads",
			"furl diff --download             # fetch large (>50 MiB) remote blobs for full diff",
			"furl diff --web                  # open visual diff viewer in browser",
			"furl diff --share                # upload zero-signup share link to hub.furl.sh/d/<id>",
			"furl diff --share --hub https://hub.furl.sh --ttl 7d",
		},
	},
	"log": {
		Synopsis: "furl log [ref] [path] [flags]",
		Summary:  "Show commit history, newest first. Optionally start from [ref] and/or filter to commits that changed [path] (or a directory prefix via --path).",
		Examples: []string{
			"furl log",
			"furl log main --path src/train.py",
			"furl log -n 10 --show-signature",
			"furl log --json",
		},
	},
	"merge": {
		Synopsis: "furl merge <ref> [flags] | furl merge --resolve <paths...> | furl merge --abort [-y]",
		Summary:  "Merge <ref> into the current branch via the lowest common ancestor. Clean merges apply incoming changes and auto-commit a two-parent merge commit. Conflicted merges leave conflict files at ours (no markers), keep clean base/theirs copies under .furl/merge/<ref>/, and block other mutations until every conflict is accepted with `--resolve` (which auto-commits the last one) or rolled back with `--abort` (prompts unless `-y/--yes`). Because furl has no staging area, that final auto-commit snapshots the whole working tree.",
		Examples: []string{
			"furl merge main --dry-run         # preview incoming changes & conflicts",
			"furl merge main                   # apply + auto-commit, or enter conflict resolution",
			"furl merge main -m \"land exp\"     # custom merge commit message",
			"furl cat src/shared.py --from main --out src/shared.py",
			"furl merge --resolve src/shared.py  # accept current disk contents",
			"furl merge --resolve .            # accept all remaining conflicts",
			"furl merge --abort -y             # discard pending merge and restore HEAD (non-interactive)",
		},
	},
	"ls": {
		Synopsis: "furl ls [dir] [flags]",
		Summary:  "List immediate entries in the current directory (or dir) with [local], [remote], or [mixed] tags and sizes. Use -R for a recursive listing.",
		Examples: []string{
			"furl ls",
			"furl ls services/fleet",
			"furl ls -R weights/",
			"furl ls --ref main --json",
		},
	},
	"tree": {
		Synopsis: "furl tree [dir] [flags]",
		Summary:  "Display an indented directory tree for the current directory (or dir) annotated with [local] / [remote] status.",
		Examples: []string{
			"furl tree --depth 2",
			"furl tree src/ --ref main",
		},
	},
	"cat": {
		Synopsis: "furl cat <path> [--ref REF|--from REF] [--out FILE]",
		Summary:  "Print a file's contents from a snapshot (default HEAD) directly to stdout, or write it atomically with --out (preserving executable mode or symlink target). Works for sparse/evicted remote files too.",
		Examples: []string{
			"furl cat README.md",
			"furl cat src/train.py --ref main",
			"furl cat src/train.py --from main --out src/train.py",
			"furl cat weights/metrics.json --ref v1.0 > metrics.json",
		},
	},
	"fetch": {
		Synopsis: "furl fetch [paths...] [--view name]... [--all-paths] [-f|--force] | furl fetch --ref <ref>... [--depth N] [--metadata-only]",
		Summary:  "Without history selectors (--ref/--all-refs/--depth/--metadata-only), materialize current-HEAD paths/globs/directories or views onto local disk without clobbering local edits (refuses existing files unless --force). With history selectors, copy selected history metadata and content into the durable local store without touching the working tree: paths/views scope the files (default: active view), `--depth N` counts ancestry levels from the ref (tip=1; merge parents at the same level both count; 0 = all reachable ancestors), `--all-refs` walks all branches/tags, and `--metadata-only` omits file content. Remote-only refs cache a local tracking pointer (no local branch/worktree is created).",
		Examples: []string{
			"furl fetch weights/ckpt-04.safetensors",
			"furl fetch --view eval",
			"furl fetch --all-paths",
			"furl fetch weights/ckpt-04.safetensors --force",
			"furl fetch --ref v1.0 old/weights.bin",
			"furl fetch --ref main --depth 0 src/ --metadata-only",
			"furl fetch --ref main --depth 10 --all-paths",
			"furl fetch --all-refs --depth 1",
		},
	},
	"evict": {
		Synopsis: "furl evict <path|glob> [flags]",
		Summary:  "Remove local copies from disk to reclaim space while keeping the files tracked in the repository as [remote].",
		Examples: []string{
			"furl evict weights/",
			"furl evict weights/ckpt-04.safetensors --force",
		},
	},
	"rm": {
		Synopsis: "furl rm <path|glob> [flags]",
		Summary:  "Mark [local] or [remote] tracked files for deletion in the next commit (remote files are deleted with zero downloads).",
		Examples: []string{
			"furl rm weights/old-ckpt.bin",
			"furl rm scratch.txt --force",
		},
	},
	"restore": {
		Synopsis: "furl restore <paths...> [flags]",
		Summary:  "Discard local modifications/deletions back to HEAD, or copy exact file contents from --from <ref> without recording a merge parent.",
		Examples: []string{
			"furl restore AGENTS.md",
			"furl restore .                         # discard all changes in current dir",
			"furl restore --from main src/train.py  # cherry-pick file bytes from main",
		},
	},
	"reset": {
		Synopsis: "furl reset <ref> [--soft] [-f|--force] [-y|--yes] [--json]",
		Summary:  "Move the current local branch ref to <ref> (such as `remote/main` or an earlier commit hash). By default updates the working tree (requiring a clean tree unless -f/--force is given; --force also removes untracked files); pass --soft to keep working-tree files on disk intact. Prompts for confirmation unless -y/--yes is passed.",
		Examples: []string{
			"furl reset remote/main                 # rewind local main back to remote/main",
			"furl reset HEAD~1                      # step back one commit",
			"furl reset remote/main --soft          # undo local commits, keep edits on disk",
			"furl reset 33bc38cd7370 -f -y          # reset to short hash and discard edits",
		},
	},
	"tag": {
		Synopsis: "furl tag [ls|create|rm] [flags]",
		Summary:  "List, create, and delete repository tags. Tags are stored as one packed ref map, so listing and syncing thousands of tags takes one object read. `furl tag <name> [ref]` is shorthand for `furl tag create <name> [ref]` when <name> is not one of ls, create, rm, or help. Pulls/clones never overwrite existing local tags; push adds missing tags and fails on remote/local conflicts unless --force-tags is passed. `furl tag rm --remote` deletes a tag on a remote.",
		Examples: []string{
			"furl tag                                  # list local tags (alias: furl tag ls)",
			"furl tag create v1.0                      # tag HEAD as v1.0",
			"furl tag v1.0                             # shorthand: tag HEAD as v1.0",
			"furl tag create v1.0 exp-1 --force        # move an existing tag",
			"furl tag ls --remote --json               # list default remote tags as JSON",
			"furl tag ls --remote origin               # list tags on a named remote",
			"furl tag rm v1.0                          # delete a local tag (alias: delete)",
		},
	},
	"tag ls": {
		Synopsis: "furl tag [ls|list] [--remote [name]] [--json]",
		Summary:  "List local tags sorted by name, or list tags on the default remote (--remote) or a named remote (--remote <name>).",
		Examples: []string{
			"furl tag ls",
			"furl tag ls --json",
			"furl tag ls --remote",
			"furl tag ls --remote origin --json",
		},
	},
	"tag create": {
		Synopsis: "furl tag create <name> [ref] [-f|--force]",
		Summary:  "Create a local tag pointing at ref (default HEAD). Fails if the tag already exists unless -f/--force is passed. Shorthand: `furl tag <name> [ref]`.",
		Examples: []string{
			"furl tag create v1.0",
			"furl tag create release/1.0 main",
			"furl tag create v1.0 --force",
		},
	},
	"tag rm": {
		Synopsis: "furl tag rm <name> [--remote [name]] [-y|--yes]",
		Summary:  "Delete a local tag ref (aliases: remove, delete), or delete the tag on a remote with --remote [name]. Prompts for confirmation unless -y/--yes is passed.",
		Examples: []string{
			"furl tag rm v1.0 -y",
			"furl tag rm v1.0 --remote -y",
			"furl tag rm v1.0 --remote origin -y",
		},
	},
	"check": {
		Synopsis: "furl check [remote] [flags]",
		Summary:  "Verify reachability of all branches, snapshots, manifests, and commit signatures. Pass --remote (or a named remote) to verify a remote bucket, and --deep to verify BLAKE3 digests of every chunk.",
		Examples: []string{
			"furl check",
			"furl check --deep --remote",
			"furl check --deep r2",
		},
	},
	"clean": {
		Synopsis: "furl clean [remote] [flags]",
		Summary:  "Clear the local read-through chunk cache (--cache) or garbage-collect unreferenced objects older than the safety grace window (default 24h). Pass --remote (or a named remote) to clean a remote bucket.",
		Examples: []string{
			"furl clean --cache",
			"furl clean --remote --dry-run",
			"furl clean r2 --dry-run",
			"furl clean --older-than 48h",
		},
	},
	"compact": {
		Synopsis: "furl compact [remote] [flags]",
		Summary:  "Delta/dictionary-pack cold history metadata packs with geometric pack-size progression. Live commit packs stay full-member; cold packs are combined into bounded output packs with bounded delta chains, a cumulative compacted index supersedes the inputs, and replaced packs/indexes are deleted after the index is durable (resumable after crashes). Local storage by default; pass --remote or a named remote for a bucket. --all also compacts hot/tip packs.",
		Examples: []string{
			"furl compact",
			"furl compact --all",
			"furl compact r2 --json",
		},
	},
	"reindex": {
		Synopsis: "furl reindex [remote] [flags]",
		Summary:  "Rebuild the packed-history metadata index from physical pack footers in the current sharded index format. Used to migrate a bucket after a clean-start index format bump: it never reads old index documents and never rewrites packs or logical metadata. Publishes one cumulative index superseding every existing index object, then deletes the old indexes (resumable; --keep-old keeps them). Local storage by default; pass --remote or a named remote for a bucket.",
		Examples: []string{
			"furl reindex --dry-run",
			"furl reindex --remote",
			"furl reindex r2 --json",
		},
	},
	"backfill": {
		Synopsis: "furl backfill [remote] [flags]",
		Summary:  "Batch-add or upgrade derived immutable accelerator sidecars (dir indexes, binary leaf accelerators, compact commit-log window chunks) for a local repo or remote bucket. Never rewrites canonical VCS objects; safe, idempotent, and resumable.",
		Examples: []string{
			"furl backfill --dry-run",
			"furl backfill --remote",
			"furl backfill r2 --all-snapshots",
			"furl backfill --remote --only dirs,locs --jobs 16 --json",
		},
	},
	"branch": {
		Synopsis: "furl branch [ls|create|new|cd|switch|drop|delete] [flags]",
		Summary:  "List branches and active worktrees, or manage branch refs and immutable worktrees (1 branch = at most 1 worktree; only the primary checkout can switch). Branch listing checks dirty worktrees in parallel; pass --no-dirty to skip those scans for faster output.",
		Examples: []string{
			"furl branch                      # list branches & worktrees",
			"furl branch --no-dirty           # fast list without dirty-state scans",
			"furl branch create exp-1         # create branch ref only (no worktree)",
			"furl branch new exp-1            # create branch + CoW worktree",
			"furl branch cd exp-1             # print/jump to branch worktree",
			"furl branch switch main          # switch primary checkout to main",
			"furl branch switch exp-1 --drop  # drop exp-1's clean worktree, switch root",
			"furl branch drop exp-1           # remove worktree, keep branch ref",
			"furl branch delete exp-1 -y      # delete branch ref (+ non-current worktree)",
		},
	},
	"branch create": {
		Synopsis: "furl branch create <name> [--from <ref>]",
		Summary:  "Create a local branch ref at HEAD (or --from <ref>) without creating a worktree. Refuses names that already exist locally, on the default remote, or in a live checkout; use `furl branch switch <name>` in the primary checkout or `furl branch new <name>` for a worktree.",
		Examples: []string{
			"furl branch create exp-1",
			"furl branch create exp-1 --from main",
			"furl branch create exp-1 && furl branch switch exp-1",
		},
	},
	"branch new": {
		Synopsis: "furl branch new <name> [flags]",
		Summary:  "Create a branch ref and an immutable CoW worktree at .furl/work/<name> from HEAD (or --from <ref>). Refuses existing local/remote names, live checkouts, and non-empty or non-directory target paths.",
		Examples: []string{
			"furl branch new exp-1",
			"furl branch new exp-1 --from main --view code",
		},
	},
	"branch switch": {
		Synopsis: "furl branch switch <ref> [--drop [--force]] [-y] [flags]",
		Summary:  "Switch the primary checkout in-place to an existing branch or detached snapshot. Requires a clean primary tree and only works in the primary checkout. If the target branch is open in a worktree, refuses unless --drop removes that clean worktree (keeping the branch ref); --force requires --drop, discards uncommitted changes in that target worktree only, and prompts unless -y/--yes is passed.",
		Examples: []string{
			"furl branch switch main",
			"furl branch switch 73d18f0c          # detached snapshot inspection",
			"furl branch switch exp-1 --drop      # drop clean exp-1 worktree, switch root",
			"furl branch switch exp-1 --drop --force -y",
		},
	},
	"branch drop": {
		Synopsis: "furl branch drop <name> [--force] [-y]",
		Summary:  "Remove a non-current worktree directory while keeping the local branch ref. Refuses the current checkout and branches open in the primary checkout; --force discards uncommitted changes in the removed worktree.",
		Examples: []string{
			"furl branch drop exp-1",
			"furl branch drop exp-1 --force -y",
		},
	},
	"branch delete": {
		Synopsis: "furl branch delete <name> [--force] [-y]",
		Summary:  "Delete a local branch ref and remove its non-current worktree if present. Refuses the current checkout and refuses while the branch is open in the primary or another worktree; --force only discards changes in the removed non-current worktree.",
		Examples: []string{
			"furl branch delete exp-1 -y",
			"furl branch delete exp-1 --force -y",
		},
	},
	"branch rm": {
		Synopsis: "furl branch rm <name> [flags]  (legacy alias for drop/delete)",
		Summary:  "Legacy alias: without -D removes a non-current worktree (`branch drop`); with -D / --delete-branch deletes the branch ref and its non-current worktree (`branch delete`). Never removes the current checkout or a branch ref still open elsewhere.",
		Examples: []string{
			"furl branch rm exp-1",
			"furl branch rm exp-1 -D --force",
		},
	},
	"cd": {
		Synopsis: "furl cd [branch] [--new] [flags]",
		Summary:  "Jump to a branch checkout directory (requires `eval \"$(furl shell-init zsh|bash|fish)\"`). Without arguments, jumps to the primary repo root.",
		Examples: []string{
			"furl cd --new exp-1              # create branch + worktree and cd into it (-n shorthand)",
			"furl cd main                     # jump back to main",
			"furl cd                          # jump to primary repo root",
		},
	},
	"shell-init": {
		Synopsis: "furl shell-init <zsh|bash|fish>",
		Summary:  "Print the shell wrapper function that enables `furl cd` and `furl branch cd` to change your shell's working directory.",
		Examples: []string{
			`eval "$(furl shell-init zsh)"`,
			`eval "$(furl shell-init bash)"`,
			`furl shell-init fish | source`,
		},
	},
	"key": {
		Synopsis: "furl key <ls|gen|add|rm> [flags]",
		Summary:  "Manage age (X25519) and SSH (Ed25519/RSA) recipient keys for encrypted repositories.",
		Examples: []string{
			"furl key ls",
			"furl key gen",
			"furl key add ~/.ssh/alice_ed25519.pub --label alice",
			"furl key rm alice",
		},
	},
	"key gen": {
		Synopsis: "furl key gen [--out path]",
		Summary:  "Generate a new X25519 age private key file (default ~/.config/furl/keys.txt).",
		Examples: []string{"furl key gen", "furl key gen --out ~/.config/furl/work.age"},
	},
	"key ls": {
		Synopsis: "furl key ls [--json]",
		Summary:  "List authorized recipient keys wrapping this encrypted repository's master key.",
		Examples: []string{"furl key ls", "furl key ls --json"},
	},
	"key add": {
		Synopsis: "furl key add <pubkey|file> [--label name]",
		Summary:  "Wrap the repository master key for another age1... or SSH public key.",
		Examples: []string{"furl key add ~/.ssh/bob_ed25519.pub --label bob"},
	},
	"key rm": {
		Synopsis: "furl key rm <id|label> [-f|--force] [-y|--yes]",
		Summary:  "Revoke a recipient key file from the repository (prompts unless -y/--yes is passed; refuses removing the last key without -f/--force).",
		Examples: []string{"furl key rm bob", "furl key rm bob -y"},
	},
	"verify": {
		Synopsis: "furl verify [ref] [--json]",
		Summary:  "Verify the OpenSSH SSHSIG signature on HEAD (or ref) against .furl/allowed_signers and configured allowed signers.",
		Examples: []string{"furl verify", "furl verify HEAD --json", "furl verify main"},
	},
	"identity": {
		Synopsis: "furl identity [ls|set|unset] [flags]",
		Summary:  "Inspect or update your author name, email, and OpenSSH commit-signing configuration. Automatically falls back to Git identity and SSH signing key unless overridden locally (.furl/local.toml) or globally (~/.config/furl/config.toml).",
		Examples: []string{
			"furl identity                                                  # show effective identity & sources",
			`furl identity set --name "Taylor" --email taylor@example.com   # set repo-local identity`,
			"furl identity set -g --signing-key ~/.ssh/id_ed25519.pub -S    # enable global SSH commit signing",
			"furl identity unset --email                                    # revert to global/Git email",
		},
	},
	"identity set": {
		Synopsis: "furl identity set [flags]",
		Summary:  "Validate and update author identity or SSH commit-signing settings in .furl/local.toml (or ~/.config/furl/config.toml with -g/--global).",
		Examples: []string{
			`furl identity set --name "Taylor Sather" --email taylor@example.com`,
			"furl identity set --global --signing-key ~/.ssh/id_ed25519.pub --sign",
			"furl identity set --allowed-signers ~/.ssh/allowed_signers",
		},
	},
	"identity unset": {
		Synopsis: "furl identity unset [flags]",
		Summary:  "Remove one or more author/signing overrides from .furl/local.toml (or ~/.config/furl/config.toml with -g/--global) so they fall back cleanly.",
		Examples: []string{
			"furl identity unset --email --signing-key",
			"furl identity unset --global --sign",
		},
	},
	"ignore": {
		Synopsis: "furl ignore [ls|set|unset|check] [flags]",
		Summary:  "Inspect or update .gitignore / global excludes behavior, or test whether specific paths are ignored by active .furlignore and .gitignore rules.",
		Examples: []string{
			"furl ignore                                # show effective ignore policy & sources",
			"furl ignore check build/app.o src/main.go  # test whether paths are ignored",
			"furl ignore set --no-gitignore             # ignore .gitignore in this repo",
			"furl ignore set -g --excludes-file ~/.gitignore_global",
		},
	},
	"ignore set": {
		Synopsis: "furl ignore set [flags]",
		Summary:  "Update .gitignore integration or the global excludes file path in .furl/local.toml (or ~/.config/furl/config.toml with -g/--global).",
		Examples: []string{
			"furl ignore set --no-gitignore",
			"furl ignore set --global --excludes-file ~/.gitignore_global",
		},
	},
	"ignore unset": {
		Synopsis: "furl ignore unset [flags]",
		Summary:  "Remove ignore overrides from .furl/local.toml (or ~/.config/furl/config.toml with -g/--global).",
		Examples: []string{
			"furl ignore unset --gitignore",
		},
	},
	"ignore check": {
		Synopsis: "furl ignore check <paths...> [--json]",
		Summary:  "Report whether each path is ignored or tracked under the active .furlignore, .gitignore, and global exclude rules.",
		Examples: []string{
			"furl ignore check node_modules/pkg.js src/train.py",
		},
	},
	"settings": {
		Synopsis: "furl settings [--json]",
		Summary:  "Read-only unified dump of all effective repository, remote, identity, and ignore settings (with provenance and config file paths). To change values, use `furl identity`, `furl remote`, `furl ignore`, or `furl key`.",
		Examples: []string{
			"furl settings",
			"furl settings --json",
		},
	},
	"watch": {
		Synopsis: "furl watch [remote] [flags]",
		Summary:  "Poll watermarked push events from the default (or named) remote bucket using cursor-based listing (StartAfter on S3/R2, StartOffset on GCS). Filter with repeatable --branch globs and run a shell command per matched event with --exec (event fields exposed as FURL_EVENT_* env vars; hook output goes to stderr when --json is set). With --exec the cursor advances only after every matched hook succeeds, so failed hooks are retried at-least-once (including across --once/restarts). Delivery stops at the first failing hook and retries the same events on the next poll, so later events wait for it to succeed.",
		Examples: []string{
			"furl watch --once --json",
			"furl watch r2 --once --json",
			"furl watch --interval 5s --cursor ~/.cache/furl-watch.json",
			"furl watch --branch 'exp/*' --exec 'echo $FURL_EVENT_BRANCH $FURL_EVENT_AFTER'",
		},
	},
	"hub": {
		Synopsis: "furl hub <login|logout|whoami|pr|repo|branch|key|token|status|diff|ci|mirror|linear|slack|webhook> [args...]",
		Summary:  "Interact with a furl Hub server: authentication, repositories, branches, SSH signing keys, repo-scoped API tokens, commit statuses, pull requests, diff shares, GitHub Actions / Blacksmith CI, GitHub-to-Hub mirroring, and Linear/Slack/webhook integrations. Core VCS commands (init, clone, commit, push, pull, merge, diff, watch) work standalone against raw S3/R2/GCS/file buckets without Hub.",
		Examples: []string{
			"furl hub login https://hub.furl.sh",
			"furl hub whoami",
			"furl hub logout",
			"furl hub repo ls",
			"furl hub repo create reef --private",
			"furl hub repo view taylor/reef",
			"furl hub repo rename reef-v2 --repo taylor/reef",
			"furl hub repo rm taylor/reef --yes",
			"furl hub branch ls",
			"furl hub branch create exp --from main",
			"furl hub branch rm exp",
			"furl hub key ls",
			"furl hub key add laptop ~/.ssh/id_ed25519.pub",
			"furl hub status set ci/unit success --description \"all green\"",
			"furl hub status ls",
			"furl hub pr ls",
			"furl hub pr create --title \"FP8 cosine schedule\" --head exp --base main",
			"furl hub pr view 1",
			"furl hub pr close 1",
			"furl hub pr reopen 1",
			"furl hub pr merge 1 --delete-branch -y",
			"furl hub diff share main exp --ttl 7d",
			"furl hub ci setup --github owner/furl-ci --runner blacksmith-4vcpu-ubuntu-2404",
			"furl hub mirror setup --github owner/repo",
		},
	},
	"login": {
		Synopsis: "furl hub login [host] [--token <tok> | --username <handle> [--password <pw>]]",
		Summary:  "Authenticate the CLI against a furl Hub host (default hub.furl.sh) with a personal access token, username/password, or browser device flow. Also available as `furl login`.",
		Examples: []string{
			"furl hub login https://hub.furl.sh",
			"furl hub login --token furl_pat_...",
			"furl hub login --username taylor",
		},
	},
	"logout": {
		Synopsis: "furl hub logout [host]",
		Summary:  "Remove saved credentials for a furl Hub host (default hub.furl.sh). Also available as `furl logout`.",
		Examples: []string{
			"furl hub logout",
			"furl hub logout https://hub.furl.sh",
		},
	},
	"whoami": {
		Synopsis: "furl hub whoami [host] [--json]",
		Summary:  "Verify and display the authenticated furl Hub user. Also available as `furl whoami`.",
		Examples: []string{
			"furl hub whoami",
			"furl hub whoami --json",
		},
	},
	"hub repo": {
		Synopsis: "furl hub repo <ls|create|view|rename|rm> [args...]",
		Summary:  "List, create, inspect, rename, or delete repositories hosted on a furl Hub server using the Hub API.",
		Examples: []string{
			"furl hub repo ls",
			"furl hub repo ls --json",
			"furl hub repo create reef --description \"Reef experiments\" --private",
			"furl hub repo view taylor/reef",
			"furl hub repo rename reef-v2 --repo taylor/reef",
			"furl hub repo rm taylor/reef --yes",
		},
	},
	"hub repo ls": {
		Synopsis: "furl hub repo ls [--host URL] [--json]",
		Summary:  "List repositories hosted on a furl Hub server with owner, visibility, storage mode, and description.",
		Examples: []string{
			"furl hub repo ls",
			"furl hub repo ls --host http://localhost:8080 --json",
		},
	},
	"hub repo create": {
		Synopsis: "furl hub repo create <name> [--host URL] [--description TEXT] [--public|--private] [--json]",
		Summary:  "Create a new Hub repository owned by the authenticated user (starts private unless --public is given).",
		Examples: []string{
			"furl hub repo create reef",
			"furl hub repo create reef --description \"Reef experiments\" --public --json",
			"furl hub repo create reef --host http://localhost:8080",
		},
	},
	"hub repo view": {
		Synopsis: "furl hub repo view <owner/repo> [--host URL] [--json]",
		Summary:  "Show repository metadata and its clone remote URI.",
		Examples: []string{
			"furl hub repo view taylor/reef",
			"furl hub repo view taylor/reef --json",
		},
	},
	"hub repo rename": {
		Synopsis: "furl hub repo rename <new-name> [--repo OWNER/REPO] [--remote NAME] [--hub URL] [--json]",
		Summary:  "Rename a Hub repository (admin access required). Uses --repo or the current checkout's configured Hub remote to resolve the target repository.",
		Examples: []string{
			"furl hub repo rename reef-v2 --repo taylor/reef",
			"furl hub repo rename reef-v2 --remote hub --json",
		},
	},
	"hub repo rm": {
		Synopsis: "furl hub repo rm <owner/repo> --yes [--hub URL] [--json]",
		Summary:  "Permanently delete a Hub repository (admin access required). Requires an explicit <owner/repo> argument and -y/--yes confirmation. Managed storage objects are cleaned up; BYOBS bucket contents are never deleted.",
		Examples: []string{
			"furl hub repo rm taylor/reef --yes",
			"furl hub repo rm taylor/reef -y --json",
		},
	},
	"hub branch": {
		Synopsis: "furl hub branch <ls|create|rm> [args...]",
		Summary:  "List, create, and delete branches on a Hub repository (write access required for mutations). Target a repository with --repo, or use the current checkout's configured Hub remote.",
		Examples: []string{
			"furl hub branch ls",
			"furl hub branch ls --repo taylor/reef --json",
			"furl hub branch create exp --from main --repo taylor/reef",
			"furl hub branch rm exp --remote hub",
		},
	},
	"hub branch ls": {
		Synopsis: "furl hub branch ls [--repo OWNER/REPO] [--remote NAME] [--hub URL] [--json]",
		Summary:  "List branches on a Hub repository with snapshot hash, updated time/author, and default/protected flags.",
		Examples: []string{
			"furl hub branch ls",
			"furl hub branch ls --repo taylor/reef --json",
		},
	},
	"hub branch create": {
		Synopsis: "furl hub branch create <name> [--from BRANCH] [--repo OWNER/REPO] [--remote NAME] [--hub URL] [--json]",
		Summary:  "Create a branch on a Hub repository from another branch (defaults to the repository's default branch). Branch protection rules are enforced server-side.",
		Examples: []string{
			"furl hub branch create exp",
			"furl hub branch create exp --from main --repo taylor/reef",
		},
	},
	"hub branch rm": {
		Synopsis: "furl hub branch rm <name> [-y|--yes] [--repo OWNER/REPO] [--remote NAME] [--hub URL] [--json]",
		Summary:  "Delete a branch on a Hub repository. Prompts for confirmation unless -y/--yes is passed. The default branch and protected branches cannot be deleted.",
		Examples: []string{
			"furl hub branch rm exp -y",
			"furl hub branch rm exp --repo taylor/reef -y --json",
		},
	},
	"hub key": {
		Synopsis: "furl hub key <ls|add|rm> [args...]",
		Summary:  "List, add, and remove SSH signing keys registered on your furl Hub account.",
		Examples: []string{
			"furl hub key ls",
			"furl hub key ls --json",
			"furl hub key add laptop ~/.ssh/id_ed25519.pub",
			"furl hub key add desktop \"ssh-ed25519 AAAA... desktop@example\"",
			"furl hub key rm key_abc123",
		},
	},
	"hub key ls": {
		Synopsis: "furl hub key ls [--host URL] [--json]",
		Summary:  "List SSH signing keys registered on your furl Hub account.",
		Examples: []string{
			"furl hub key ls",
			"furl hub key ls --host http://localhost:8080 --json",
		},
	},
	"hub key add": {
		Synopsis: "furl hub key add <title> <pubkey-or-file> [--host URL] [--json]",
		Summary:  "Register an SSH signing public key on your furl Hub account from a literal OpenSSH public key or a .pub file path (including ~/ paths). Private keys and invalid keys are rejected locally before any network call.",
		Examples: []string{
			"furl hub key add laptop ~/.ssh/id_ed25519.pub",
			"furl hub key add desktop \"ssh-ed25519 AAAA... desktop@example\"",
		},
	},
	"hub key rm": {
		Synopsis: "furl hub key rm <id> [-y|--yes] [--host URL] [--json]",
		Summary:  "Delete an SSH signing key registered on your furl Hub account. Prompts for confirmation unless -y/--yes is passed.",
		Examples: []string{
			"furl hub key rm key_abc123 -y",
		},
	},
	"hub status": {
		Synopsis: "furl hub status <ls|set> [args...]",
		Summary:  "List or set commit statuses on a Hub repository (uses the saved Hub token or FURL_HUB_TOKEN).",
		Examples: []string{
			"furl hub status ls",
			"furl hub status set ci/unit success --description \"all green\"",
		},
	},
	"hub status ls": {
		Synopsis: "furl hub status ls [snapshot] [--remote name] [--json]",
		Summary:  "List commit statuses for snapshot (default HEAD) on the configured Hub remote.",
		Examples: []string{
			"furl hub status ls",
			"furl hub status ls main --remote origin --json",
		},
	},
	"hub status set": {
		Synopsis: "furl hub status set <context> <state> [snapshot] [--description TEXT] [--url URL] [--remote name] [--json]",
		Summary:  "Record a commit status where state is one of pending, success, failure, or error. Snapshot defaults to HEAD.",
		Examples: []string{
			"furl hub status set ci/unit success",
			"furl hub status set ci/unit failure --description \"2 tests failed\" --url https://ci.example/run/1",
		},
	},
	"hub diff": {
		Synopsis: "furl hub diff share [diff args...]",
		Summary:  "Hub-scoped diff helpers; `furl hub diff share` is an alias for `furl diff --share`.",
		Examples: []string{
			"furl hub diff share main exp --ttl 7d",
			"furl hub diff share --json --ttl 24h",
		},
	},
	"hub diff share": {
		Synopsis: "furl hub diff share [a] [b] [paths...] [--hub URL] [--ttl DURATION] [--json]",
		Summary:  "Upload a diff report to furl Hub and print a shareable URL (same behavior as `furl diff --share`).",
		Examples: []string{
			"furl hub diff share",
			"furl hub diff share main exp --ttl 7d",
			"furl hub diff share main exp --hub https://hub.furl.sh --json",
		},
	},
	"hub token": {
		Synopsis: "furl hub token <ls|create|revoke> [args...]",
		Summary:  "List, mint, or revoke furl Hub API tokens. Supports single-repository scoping (--repo owner/repo) and least-privilege scopes (repo:write, ci, repo:read). Token revoke prompts unless -y/--yes is passed.",
		Examples: []string{
			"furl hub token ls",
			"furl hub token create ocean-mirror --repo taylor/ocean --scope repo:write",
			"furl hub token create ocean-ci --repo taylor/ocean --scope ci",
			"furl hub token revoke tok_... -y",
		},
	},
	"hub ci": {
		Synopsis: "furl hub ci <setup|ls|test|rm> [args...]",
		Summary:  "Configure, list, test, or remove GitHub Actions / Blacksmith CI repository_dispatch integrations for a furl Hub repository.",
		Examples: []string{
			"furl hub ci setup --github owner/furl-ci --runner blacksmith-4vcpu-ubuntu-2404",
			"furl hub ci ls",
			"furl hub ci test <integration-id>",
			"furl hub ci rm <integration-id>",
		},
	},
	"hub linear": {
		Synopsis: "furl hub linear <setup|status|rm> [args...]",
		Summary:  "Configure, inspect, or remove the Linear integration for a furl Hub repository. Auto-discovers workspace and team keys when given a Linear API key (LINEAR_API_KEY or --api-key).",
		Examples: []string{
			"furl hub linear setup --repo owner/repo",
			"furl hub linear setup --repo owner/repo --workspace acme --teams ENG,OPS",
			"furl hub linear status --repo owner/repo",
			"furl hub linear rm --repo owner/repo",
		},
	},
	"hub slack": {
		Synopsis: "furl hub slack <setup|ls|test|rm> [args...]",
		Summary:  "Configure, list, test, or remove Slack Block Kit notifications for a furl Hub repository. Omit --url on setup to launch the 1-click Slack channel picker in your browser.",
		Examples: []string{
			"furl hub slack setup --repo owner/repo",
			"furl hub slack setup --repo owner/repo --url https://hooks.slack.com/services/... --name \"#eng-alerts\"",
			"furl hub slack ls --repo owner/repo",
			"furl hub slack test <integration-id>",
			"furl hub slack rm <integration-id>",
		},
	},
	"hub webhook": {
		Synopsis: "furl hub webhook <setup|ls|test|rm> [args...]",
		Summary:  "Configure, list, test, or remove custom signed JSON webhooks (X-Furl-Signature-256) for a furl Hub repository.",
		Examples: []string{
			"furl hub webhook setup --repo owner/repo --url https://hooks.example.com/furl --name build-trigger",
			"furl hub webhook ls --repo owner/repo",
			"furl hub webhook test <integration-id>",
			"furl hub webhook rm <integration-id>",
		},
	},
	"hub ci setup": {
		Synopsis: "furl hub ci setup --github <owner/repo> [--repo <owner/repo>] [--hub URL] [--runner LABEL] [--command CMD] [--view NAME] [--branch GLOB] [--github-token PAT | --use-gh-token] [--hub-token TOK] [--create-repo] [--pr | --write-local] [--dry-run] [--no-test] [--json]",
		Summary:  "Configure a GitHub Actions / Blacksmith CI workflow, store the FURL_HUB_TOKEN secret via stdin, register a github_actions integration on Hub, and fire a test repository_dispatch. Automatically opens a PR on protected default branches (or pass --pr / --write-local).",
		Examples: []string{
			"furl hub ci setup --github owner/furl-ci --runner blacksmith-4vcpu-ubuntu-2404",
			"furl hub ci setup --github owner/furl-ci --use-gh-token --create-repo",
			"furl hub ci setup --github owner/furl-ci --pr",
			"furl hub ci setup --github owner/furl-ci --dry-run",
		},
	},
	"hub mirror": {
		Synopsis: "furl hub mirror <setup> [args...]",
		Summary:  "Set up one-way GitHub → furl Hub mirroring via a GitHub Actions workflow.",
		Examples: []string{
			"furl hub mirror setup --github owner/repo",
			"furl hub mirror setup --help",
		},
	},
	"hub mirror setup": {
		Synopsis: "furl hub mirror setup --github <owner/repo> [--repo <owner/repo>] [--hub URL] [--branch NAME] [--runner LABEL] [--hub-token TOK] [--pr | --write-local] [--dry-run] [--json]",
		Summary:  "Configure a GitHub Actions workflow that checks out the GitHub repo, installs furl, imports Git history incrementally, and pushes to a furl Hub repository. Stores FURL_HUB_TOKEN via stdin using the gh CLI and automatically opens a PR on protected default branches.",
		Examples: []string{
			"furl hub mirror setup --github owner/repo",
			"furl hub mirror setup --github owner/repo --branch main --runner ubuntu-latest",
			"furl hub mirror setup --github owner/repo --pr",
			"furl hub mirror setup --github owner/repo --dry-run",
		},
	},
	"pr": {
		Synopsis: "furl hub pr [ls|list|create|view|comment|review|reviews|merge|close|reopen] [flags]",
		Summary:  "List, open, inspect, comment on, review, close, reopen, and merge pull requests on a configured furl Hub remote (uses the saved Hub token or FURL_HUB_TOKEN). Also accessible via the `furl pr` shortcut.",
		Examples: []string{
			"furl hub pr                          # list open pull requests",
			"furl hub pr ls --state all --json",
			"furl hub pr create --title \"Add training script\" --head feat-model --base main",
			"furl hub pr view 1",
			"furl hub pr comment 1 Looks good to me",
			"furl hub pr review 1 --approve -m \"Looks good\"",
			"furl hub pr reviews 1",
			"furl hub pr close 1",
			"furl hub pr reopen 1",
			"furl hub pr merge 1 --delete-branch -y",
		},
	},
	"pr ls": {
		Synopsis: "furl hub pr [ls|list] [--state open|merged|closed|all] [--remote name] [--json]",
		Summary:  "List pull requests on the repository's configured furl Hub remote.",
		Examples: []string{
			"furl hub pr ls",
			"furl hub pr ls --state all",
			"furl hub pr list --state merged --json",
		},
	},
	"pr create": {
		Synopsis: "furl hub pr create --title \"...\" [--body \"...\"] [--head branch] [--base main] [--remote name] [--json]",
		Summary:  "Open a pull request on the Hub. --head defaults to the current checkout branch and --base defaults to the branch's tracked stack parent (recorded by `furl branch new`/`create`), falling back to main.",
		Examples: []string{
			"furl hub pr create --title \"Add training script\"",
			"furl hub pr create --title \"Fix loss\" --body \"Details\" --head fix/loss --base main",
			"furl pr create --title \"Add loader\"   # base inferred from local stack parent",
		},
	},
	"pr edit": {
		Synopsis: "furl hub pr edit <number> [--title T] [--body B] [--base BRANCH] [--remote name] [--json]",
		Summary:  "Update an open pull request's title, description, and/or base branch (retarget stacked PRs).",
		Examples: []string{
			"furl pr edit 11 --base main",
			"furl pr edit 11 --title \"New title\" --body \"Updated description\"",
		},
	},
	"stack": {
		Synopsis: "furl stack [ls|list|parent|sync|submit] [flags]",
		Summary:  "Manage stacked branches locally and on furl Hub. Local parent relationships are stored in .furl/stack.json (never uploaded).",
		Examples: []string{
			"furl stack ls",
			"furl stack sync",
			"furl stack submit --yes",
			"furl stack parent feat/ingest --set feat/schema",
		},
	},
	"stack ls": {
		Synopsis: "furl stack ls [--json]",
		Summary:  "Show the local branch stack as an indented tree with current-branch marker, short hashes, and needs-sync badges.",
		Examples: []string{
			"furl stack ls",
			"furl stack ls --json",
		},
	},
	"stack parent": {
		Synopsis: "furl stack parent [<branch>] [--set PARENT | --unset] [--json]",
		Summary:  "Inspect or manually set/clear a branch's tracked parent in .furl/stack.json.",
		Examples: []string{
			"furl stack parent",
			"furl stack parent feat/ingest --set feat/schema",
			"furl stack parent feat/ingest --unset",
		},
	},
	"stack sync": {
		Synopsis: "furl stack sync [--branch NAME] [--json]",
		Summary:  "Merge parent branch updates forward into stacked branches bottom-up using append-only 2-parent merge snapshots (never force-push). Refuses dirty checkouts and stops cleanly on conflicts.",
		Examples: []string{
			"furl stack sync",
			"furl stack sync --branch feat/ingest",
			"furl stack sync --json",
		},
	},
	"stack submit": {
		Synopsis: "furl stack submit [--remote NAME] [--yes] [--json]",
		Summary:  "Push every stacked branch bottom-up and ensure an open pull request exists for each branch targeting its parent branch.",
		Examples: []string{
			"furl stack submit --yes",
			"furl stack submit --remote origin --yes --json",
		},
	},
	"pr view": {
		Synopsis: "furl hub pr view <number> [--remote name] [--json]",
		Summary:  "Show pull request details, merge status, and comments.",
		Examples: []string{
			"furl hub pr view 1",
			"furl hub pr view 1 --json",
		},
	},
	"pr comment": {
		Synopsis: "furl hub pr comment <number> <body...> [--remote name] [--json]",
		Summary:  "Add a comment to a pull request.",
		Examples: []string{
			"furl hub pr comment 1 Looks good to me",
			"furl hub pr comment 1 --json \"Ship it\"",
		},
	},
	"pr review": {
		Synopsis: "furl hub pr review <number> (--approve | --request-changes | --comment) [-m BODY] [--remote name] [--json]",
		Summary:  "Submit a review verdict on a pull request (approved, changes_requested, or commented). Exactly one of --approve, --request-changes, or --comment is required.",
		Examples: []string{
			"furl hub pr review 1 --approve",
			"furl pr review 1 --approve -m \"Ship it\"",
			"furl hub pr review 1 --request-changes -m \"Please add tests\"",
			"furl hub pr review 1 --comment -m \"Question about the retry loop\"",
		},
	},
	"pr reviews": {
		Synopsis: "furl hub pr reviews <number> [--remote name] [--json]",
		Summary:  "List reviews on a pull request with the latest-per-reviewer verdict summary.",
		Examples: []string{
			"furl hub pr reviews 1",
			"furl pr reviews 1 --json",
		},
	},
	"pr merge": {
		Synopsis: "furl hub pr merge <number> [--delete-branch] [-y|--yes] [--remote name] [--json]",
		Summary:  "Merge an open pull request via the Hub API (respects write role and branch protection rules). Prompts for confirmation unless -y/--yes is passed.",
		Examples: []string{
			"furl hub pr merge 1",
			"furl hub pr merge 1 --delete-branch -y",
		},
	},
	"pr close": {
		Synopsis: "furl hub pr close <number> [--remote name] [--json]",
		Summary:  "Close an open pull request via the Hub API.",
		Examples: []string{
			"furl hub pr close 1",
			"furl pr close 1 --remote origin --json",
		},
	},
	"pr reopen": {
		Synopsis: "furl hub pr reopen <number> [--remote name] [--json]",
		Summary:  "Reopen a closed pull request via the Hub API.",
		Examples: []string{
			"furl hub pr reopen 1",
			"furl pr reopen 1 --remote origin",
		},
	},
	"import": {
		Synopsis: "furl import git <git-dir> [flags]",
		Summary:  "Import full commit history from an external VCS into the current furl repository.",
		Examples: []string{
			"furl import git ../my-git-repo",
			"furl import git ../my-git-repo --resolve-lfs",
			"furl import git ../my-git-repo --incremental",
		},
	},
	"import git": {
		Synopsis: "furl import git <git-dir> [flags]",
		Summary:  "Import Git commits, branches, tags, multi-parent merges, modes, and symlinks into furl. Supports --resolve-lfs for Git LFS pointers and --incremental for ongoing mirroring.",
		Examples: []string{
			"furl import git ../my-git-repo",
			"furl import git ../my-git-repo --resolve-lfs",
			"furl import git ../my-git-repo --branch main --incremental",
		},
	},
	"export": {
		Synopsis: "furl export git <out-dir> [flags]",
		Summary:  "Export furl history into an external VCS format.",
		Examples: []string{
			"furl export git ./exported-git",
			"furl export git ./exported-git --max-file-size 50MiB",
		},
	},
	"export git": {
		Synopsis: "furl export git <out-dir> [flags]",
		Summary:  "Export furl branches, tags, commit DAG, authors, modes, and symlinks into a Git repository via `git fast-import`.",
		Examples: []string{
			"furl export git ./exported-git",
			"furl export git ./exported-git --max-file-size 50MiB",
			"furl export git ./exported.git --bare",
		},
	},
	"git": {
		Synopsis: "furl git hooks [status|install|rm] [flags]",
		Summary:  "Manage Git coexistence helpers when running furl alongside an existing Git repository.",
		Examples: []string{
			"furl git hooks status",
			"furl git hooks install --push",
			"furl git hooks rm -y",
		},
	},
	"update": {
		Synopsis: "furl update [--check] [--version TAG] [--force] [--json]",
		Summary:  "Self-update the furl binary from GitHub Releases. Downloads the platform tarball and checksums.txt, verifies the SHA-256 digest, smoke-tests the new binary, and atomically replaces the running executable (resolving symlinks so existing links keep working).",
		Examples: []string{
			"furl update                            # update to the latest release",
			"furl update --check                    # report whether an update is available",
			"furl update --version v0.4.0           # install a specific release tag",
			"furl update --force                    # reinstall even when already on the target version",
			"furl update --check --json             # machine-readable update status",
		},
	},
	"mcp": {
		Synopsis: "furl mcp [--dir PATH]",
		Summary:  "Run a Model Context Protocol (MCP) server over stdio (newline-delimited JSON-RPC 2.0) exposing furl repository status, log, manifest listing, semantic diff, commit, and Hub pull-request tools to AI agents. Diagnostics go to stderr; stdout carries only JSON-RPC.",
		Examples: []string{
			"furl mcp --dir .                         # start the stdio MCP server",
			`claude mcp add furl -- furl mcp          # Claude Code CLI registration`,
			`{"command": "furl", "args": ["mcp"]}     # Claude Code / Cursor MCP server entry`,
			`Claude Code / Cursor .mcp.json: {"mcpServers": {"furl": {"command": "furl", "args": ["mcp"]}}}`,
			`OpenCode opencode.json: {"mcp": {"furl": {"type": "local", "command": ["furl", "mcp"]}}}`,
		},
	},
	"git hooks": {
		Synopsis: "furl git hooks [status|install|rm] [flags]",
		Summary:  "Install, inspect, or remove furl-managed Git coexistence hooks (post-commit mirroring + optional pre-push) and .git/info/exclude entry.",
		Examples: []string{
			"furl git hooks status",
			"furl git hooks install",
			"furl git hooks install --push",
			"furl git hooks rm -y",
		},
	},
}

func printFlagSetUsage(w io.Writer, name string, fs *flag.FlagSet) {
	spec, ok := commandHelp[name]
	if ok {
		fmt.Fprintf(w, "usage: %s\n", spec.Synopsis)
		if spec.Summary != "" {
			fmt.Fprintf(w, "\n%s\n", spec.Summary)
		}
		if len(spec.Examples) > 0 {
			fmt.Fprintln(w, "\nExamples:")
			for _, ex := range spec.Examples {
				fmt.Fprintf(w, "  %s\n", ex)
			}
		}
	} else {
		fmt.Fprintf(w, "usage: furl %s [flags]\n", name)
	}

	type flagGroup struct {
		short    string
		long     string
		typeName string
		usage    string
		defVal   string
		isBool   bool
	}
	byVal := map[flag.Value]*flagGroup{}
	var groups []*flagGroup
	fs.VisitAll(func(f *flag.Flag) {
		if strings.HasPrefix(f.Usage, hiddenFlagMarker) {
			return
		}
		g, ok := byVal[f.Value]
		if !ok {
			tn, unq := flag.UnquoteUsage(f)
			g = &flagGroup{
				typeName: tn,
				usage:    unq,
				defVal:   f.DefValue,
				isBool:   tn == "",
			}
			byVal[f.Value] = g
			groups = append(groups, g)
		}
		if len(f.Name) == 1 {
			g.short = f.Name
		} else {
			g.long = f.Name
		}
	})
	if len(groups) > 0 {
		sort.Slice(groups, func(i, j int) bool {
			ki := groups[i].long
			if ki == "" {
				ki = groups[i].short
			}
			kj := groups[j].long
			if kj == "" {
				kj = groups[j].short
			}
			return ki < kj
		})
		fmt.Fprintln(w, "\nFlags:")
		labels := make([]string, len(groups))
		maxW := 0
		for i, g := range groups {
			var spec string
			switch {
			case g.short != "" && g.long != "":
				spec = fmt.Sprintf("-%s, --%s", g.short, g.long)
			case g.short != "":
				spec = fmt.Sprintf("-%s", g.short)
			default:
				spec = fmt.Sprintf("    --%s", g.long)
			}
			if g.typeName != "" {
				spec += " " + g.typeName
			}
			labels[i] = spec
			if len(spec) > maxW {
				maxW = len(spec)
			}
		}
		for i, g := range groups {
			line := fmt.Sprintf("  %-*s  %s", maxW, labels[i], g.usage)
			if !g.isBool && g.defVal != "" && g.defVal != "0" && g.defVal != "false" {
				line += fmt.Sprintf(" (default %s)", g.defVal)
			}
			fmt.Fprintln(w, line)
		}
	}
}

func printCommandHelpTo(w io.Writer, name string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	if name == "branch" || name == "key" || name == "remote" || name == "identity" || name == "ignore" {
		fs.Bool("json", false, "emit JSON")
	}
	if name == "branch" {
		fs.Bool("no-dirty", false, "skip dirty-state scans")
	}
	if name == "tag" {
		fs.String("remote", "", "list tags on a remote instead of local (optional name)")
		fs.Bool("json", false, "emit JSON")
	}
	printFlagSetUsage(w, name, fs)
}

func isHelpArg(s string) bool {
	return s == "help" || s == "-h" || s == "--help"
}

// normalizeSubcommandHelp translates `<cmd> help` (single positional "help") to
// `--help` so `furl diff help` and `furl diff -h` behave identically.
func normalizeSubcommandHelp(args []string) []string {
	if len(args) == 1 && args[0] == "help" {
		return []string{"--help"}
	}
	return args
}

// isErrHelp identifies flag.ErrHelp so help exits 0 cleanly without error output.
func isErrHelp(err error) bool {
	return errors.Is(err, flag.ErrHelp)
}
