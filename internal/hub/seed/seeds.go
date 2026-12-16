package seed

import (
	"context"
	"fmt"
	"os"
)

func init() {
	Register(Seed{
		Name:    "multiformat-pr",
		Summary: "13+ format semantic diff mega-PR + conflicting, merged, and failing-CI PRs (ml-workbench)",
		Details: "Creates taylor/ml-workbench with all built-in diff formats (Python, JSON, CSV column-union, Parquet, SQLite, PNG, SVG, WAV, Jupyter .ipynb, Safetensors, NPZ, ZIP, tar.gz, PDF), rich Markdown PR descriptions, threaded @mention comments, and CI statuses.",
		Tags:    []string{"prs", "diffs", "multiformat", "ci"},
		Run:     seedMultiformatPR,
	})
	Register(Seed{
		Name:    "cross-pr-graph",
		Summary: "Two repos with stacked PR chains, cross-PR & cross-repo references, @mentions, and superseded PRs",
		Details: "Creates taylor/furl-core and taylor/furl-studio with stacked branches (#1 -> #2 -> #3), cross-repo references (taylor/furl-core#1), superseded/closed PRs, and multi-reviewer discussion threads.",
		Tags:    []string{"prs", "cross-refs", "stacked", "multi-repo"},
		Run:     seedCrossPRGraph,
	})
	Register(Seed{
		Name:    "branch-protection",
		Summary: "Protected main + signed release/* rules, real SSHSIG commits, and admin/write/read collaborator matrix",
		Details: "Creates taylor/release-vault with require_pr on main, require_signed on release/* (including a genuinely SSHSIG-signed snapshot), unprotected exp/*, and alice/bob/carol role assignments.",
		Tags:    []string{"security", "branch-rules", "signing", "roles"},
		Run:     seedBranchProtection,
	})
	Register(Seed{
		Name:    "large-tree",
		Summary: "80+ file nested monorepo with sparse views and multi-service refactor PRs",
		Details: "Creates taylor/monorepo-atlas with deeply nested Go/Python/TypeScript/dataset directories, .furl/views/ sparse view specs, and a broad cross-service refactor PR with adds, edits, and deletions.",
		Tags:    []string{"tree", "views", "scale"},
		Run:     seedLargeTree,
	})
	Register(Seed{
		Name:    "stacked-pr",
		Summary: "3-PR native stack (feat/schema -> feat/ingest -> feat/eval) with a 2-parent sync merge and concurrent main tweak",
		Details: "Creates taylor/stacked-ml-pipeline with main (M1 baseline + M2 concurrent README tweak), PR #1 feat/schema -> main (schema/events_v2.sql + config.json + review fix), PR #2 feat/ingest -> feat/schema (ingest/loader.py + data/sample.csv plus a 2-parent merge-forward sync pulling A3 in), and PR #3 feat/eval -> feat/ingest (eval/benchmark.py + eval/report.md).",
		Tags:    []string{"prs", "stacked", "sync", "merge"},
		Run:     seedStackedPR,
	})
	Register(Seed{
		Name:    "stacked-tree",
		Summary: "4-PR fan-out stacked tree (main <- #1 feat/core <- {#2 feat/ingest <- #4 feat/metrics, #3 feat/eval})",
		Details: "Creates taylor/stacked-tree-demo demonstrating a non-linear stacked PR tree where #2 and #3 both branch off #1, and #4 stacks on top of #2.",
		Tags:    []string{"prs", "stacked", "tree"},
		Run:     seedStackedTree,
	})
	Register(Seed{
		Name:    "merge-torture",
		Summary: "5 targeted PRs for every 3-way web merge edge case (FF, diverged clean, conflicts, file/dir collision, empty)",
		Details: "Creates taylor/merge-lab with five open PRs designed to exercise fast-forward merge, non-conflicting diverged 3-way merge, text+JSON+binary conflicts, file-vs-directory collision, and identical-tree edge case.",
		Tags:    []string{"merge", "conflicts", "edge-cases"},
		Run:     seedMergeTorture,
	})
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// --- Seed 1: multiformat-pr ---

func seedMultiformatPR(ctx context.Context, env *Env) (*Result, error) {
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		return nil, err
	}

	rb, err := env.RecreateRepo(ctx, team.Owner, "ml-workbench",
		"Multimodal training workbench showcasing all 13+ semantic diff formats, sparse views, and PR workflows",
		"public",
	)
	if err != nil {
		return nil, err
	}
	if err := rb.AddCollaborator(ctx, team.Alice, "admin"); err != nil {
		return nil, err
	}
	if err := rb.AddCollaborator(ctx, team.Bob, "write"); err != nil {
		return nil, err
	}
	if err := rb.AddCollaborator(ctx, team.Carol, "read"); err != nil {
		return nil, err
	}

	parquetV1, err := makeParquetBytes(false)
	if err != nil {
		return nil, err
	}
	parquetV2, err := makeParquetBytes(true)
	if err != nil {
		return nil, err
	}
	sqliteV1, err := makeSQLiteBytes(false)
	if err != nil {
		return nil, err
	}
	sqliteV2, err := makeSQLiteBytes(true)
	if err != nil {
		return nil, err
	}
	pngV1, err := makeLossCurvePNG(0)
	if err != nil {
		return nil, err
	}
	pngV2, err := makeLossCurvePNG(1)
	if err != nil {
		return nil, err
	}
	pngAlt, err := makeLossCurvePNG(2)
	if err != nil {
		return nil, err
	}
	wavV1 := makeWAVBytes(440.0, 0.5)
	wavV2 := makeWAVBytes(587.33, 0.75)
	nbV1, err := makeNotebookBytes(pngV1, wavV1, false)
	if err != nil {
		return nil, err
	}
	nbV2, err := makeNotebookBytes(pngV2, wavV2, true)
	if err != nil {
		return nil, err
	}
	stV1, err := makeSafetensorsBytes(false)
	if err != nil {
		return nil, err
	}
	stV2, err := makeSafetensorsBytes(true)
	if err != nil {
		return nil, err
	}
	npzV1, err := makeNPZBytes(false)
	if err != nil {
		return nil, err
	}
	npzV2, err := makeNPZBytes(true)
	if err != nil {
		return nil, err
	}
	zipV1, err := makeZipBytes(map[string]string{
		"README.txt":   "furl ml-workbench bundle v1\n",
		"bin/eval.sh":  "#!/bin/sh\necho eval v1\n",
		"legacy.flags": "old_mode=true\n",
	})
	if err != nil {
		return nil, err
	}
	zipV2, err := makeZipBytes(map[string]string{
		"README.txt":    "furl ml-workbench bundle v2 (FP8 + FastCDC)\n",
		"bin/eval.sh":   "#!/bin/sh\necho eval v2 --fp8\n",
		"checksums.txt": "blake3:deadbeef  bin/eval.sh\n",
	})
	if err != nil {
		return nil, err
	}
	tgzV1, err := makeTarGzBytes(map[string]string{
		"manifest.txt": "release=v1\n",
		"run.sh":       "#!/bin/sh\necho v1\n",
	})
	if err != nil {
		return nil, err
	}
	tgzV2, err := makeTarGzBytes(map[string]string{
		"manifest.txt": "release=v2-fp8\n",
		"run.sh":       "#!/bin/sh\necho v2\n",
		"metrics.json": "{\"wer\":0.051}\n",
	})
	if err != nil {
		return nil, err
	}
	pdfV1 := makePDFBytes(false)
	pdfV2 := makePDFBytes(true)

	// Commit 0: initial skeleton on main.
	baseV0 := FileTree{}.
		SetString("README.md", "# ML Workbench\n\nMultimodal speech + vision experiments tracked in `furl`.\n").
		SetString("src/train.py", "import math\n\ndef train(lr=1e-3, epochs=10):\n    for e in range(epochs):\n        loss = math.exp(-e * lr * 100)\n        print(f'epoch={e} loss={loss:.4f}')\n")
	s0, err := rb.Commit(ctx, "main", team.Owner, "chore: initial ml-workbench repository", nil, baseV0)
	if err != nil {
		return nil, err
	}

	// Branch & merged PR #1 (historical baseline): add all 13+ format v1 datasets + sparse views!
	v1Tree := baseV0.Clone().
		SetString(".furl/views/code.view", "src/**\nconfigs/**\nREADME.md\n").
		SetString(".furl/views/datasets.view", "data/**\nmetrics/**\nstate/**\n").
		SetString("configs/hyperparams.json", "{\n  \"model\": {\"name\": \"furl-7b\", \"dtype\": \"bf16\", \"context_len\": 4096},\n  \"optimizer\": {\"lr\": 0.001, \"weight_decay\": 0.01, \"betas\": [0.9, 0.95]},\n  \"seed\": 42\n}\n").
		SetString("metrics/eval.csv", "epoch,train_loss,val_loss,acc,legacy_flag\n1,1.42,1.51,0.61,true\n2,0.98,1.04,0.74,true\n3,0.64,0.71,0.83,false\n").
		Set("data/eval.parquet", parquetV1).
		Set("state/runs.sqlite", sqliteV1).
		Set("figures/loss_curve.png", pngV1).
		SetString("brand/mascot.svg", seedSVGV1).
		Set("audio/chime.wav", wavV1).
		Set("notebooks/experiment.ipynb", nbV1).
		Set("weights/model.safetensors", stV1).
		Set("tensors/embeddings.npz", npzV1).
		Set("dist/bundle.zip", zipV1).
		Set("releases/artifact.tar.gz", tgzV1).
		Set("paper/report.pdf", pdfV1)

	sV1Branch, err := rb.Commit(ctx, "feat/v1-baseline-datasets", team.Alice, "feat: add v1 multimodal datasets, checkpoints, and sparse views", []string{s0}, v1Tree, CommitOptions{
		Meta: map[string]string{"stage": "baseline", "dtype": "bf16"},
	})
	if err != nil {
		return nil, err
	}
	owner := team.Owner.Handle
	prMerged, err := rb.OpenPR(ctx, team.Alice,
		"Bootstrap v1 baseline datasets, checkpoints, and sparse views",
		fmt.Sprintf("Seeds the BF16 baseline across all 13 artifact formats plus `.furl/views/code.view` and `.furl/views/datasets.view`.\n\ncc @%s @bob", owner),
		"feat/v1-baseline-datasets", "main", "merged historical baseline",
	)
	if err != nil {
		return nil, err
	}
	if err := rb.SetStatus(ctx, sV1Branch, "ci/unit", "success", "42 tests passed", "https://ci.furl.dev/runs/101", team.CIBot); err != nil {
		return nil, err
	}
	// Advance main to sV1Branch & mark merged.
	if err := rb.SetBranch(ctx, "main", sV1Branch, team.Owner); err != nil {
		return nil, err
	}
	if err := rb.MarkPRMerged(ctx, prMerged, sV1Branch, team.Owner); err != nil {
		return nil, err
	}

	// Branch for PR #2 (open, mergeable mega-PR across ALL 13+ semantic formats!).
	v2Tree := v1Tree.Clone().
		SetString("README.md", "# ML Workbench\n\nMultimodal speech + vision experiments tracked in `furl`.\n\n## Latest Run\n\n| Variant | Dtype | Val Loss | WER |\n|---|---|---:|---:|\n| Baseline | BF16 | 0.710 | 8.4% |\n| **Cosine Warmup** | **FP8** | **0.410** | **5.1%** |\n").
		SetString("src/train.py", "import math\n\ndef train(lr=3e-4, epochs=25, warmup=5):\n    for e in range(epochs):\n        scale = min(1.0, (e + 1) / warmup)\n        loss = math.exp(-e * lr * scale * 100)\n        print(f'epoch={e} lr={lr*scale:.6f} loss={loss:.4f}')\n").
		// Reordered JSON keys + nested mutations + new field.
		SetString("configs/hyperparams.json", "{\n  \"seed\": 42,\n  \"optimizer\": {\"betas\": [0.9, 0.99], \"lr\": 0.0003, \"weight_decay\": 0.01, \"warmup_steps\": 500},\n  \"model\": {\"context_len\": 16384, \"dtype\": \"fp8\", \"name\": \"furl-7b\"}\n}\n").
		// CSV column-union diff: dropped `legacy_flag`, added `wer`, modified epoch 3, added epoch 4!
		SetString("metrics/eval.csv", "epoch,train_loss,val_loss,acc,wer\n1,1.42,1.51,0.61,0.112\n2,0.98,1.04,0.74,0.089\n3,0.59,0.65,0.86,0.064\n4,0.41,0.48,0.91,0.051\n").
		Set("data/eval.parquet", parquetV2).
		Set("state/runs.sqlite", sqliteV2).
		Set("figures/loss_curve.png", pngV2).
		SetString("brand/mascot.svg", seedSVGV2).
		Set("audio/chime.wav", wavV2).
		Set("notebooks/experiment.ipynb", nbV2).
		Set("weights/model.safetensors", stV2).
		Set("tensors/embeddings.npz", npzV2).
		Set("dist/bundle.zip", zipV2).
		Set("releases/artifact.tar.gz", tgzV2).
		Set("paper/report.pdf", pdfV2)

	sV2Step1, err := rb.Commit(ctx, "feat/fp8-cosine-multimodal", team.Alice, "feat: switch down_proj to FP8 and add cosine warmup", []string{sV1Branch}, v2Tree, CommitOptions{
		Meta: map[string]string{"lr": "3e-4", "dtype": "fp8", "wer": "0.051"},
	})
	if err != nil {
		return nil, err
	}
	prMega, err := rb.OpenPR(ctx, team.Alice,
		"FP8 cosine schedule + multimodal eval suite (all 13+ semantic diff formats)",
		fmt.Sprintf("## Summary\n\nUpgrades our BF16 baseline (from #1) to an **FP8 cosine warmup** schedule, cutting validation loss from `0.71` → `0.41` and WER from `8.4%%` → `5.1%%`.\n\n### Formats Exercised in This Diff\n- [x] **Code & Markdown:** `src/train.py`, `README.md`\n- [x] **JSON & CSV (column-union):** `configs/hyperparams.json`, `metrics/eval.csv`\n- [x] **Parquet & SQLite:** `data/eval.parquet`, `state/runs.sqlite`\n- [x] **Visual & Audio:** `figures/loss_curve.png`, `brand/mascot.svg`, `audio/chime.wav`\n- [x] **Notebooks & ML Tensors:** `notebooks/experiment.ipynb`, `weights/model.safetensors`, `tensors/embeddings.npz`\n- [x] **Archives & PDF:** `dist/bundle.zip`, `releases/artifact.tar.gz`, `paper/report.pdf`\n\nRelated: supersedes optimizer tweaks in #3 and unblocks sparse kernel benchmarks in #4.\n\ncc @%s @bob @carol", owner),
		"feat/fp8-cosine-multimodal", "main", "open — 13+ format semantic diff showcase",
	)
	if err != nil {
		return nil, err
	}
	if err := rb.SetStatus(ctx, sV2Step1, "ci/unit", "success", "All 118 unit tests passed", "https://ci.furl.dev/runs/201", team.CIBot); err != nil {
		return nil, err
	}
	if err := rb.SetStatus(ctx, sV2Step1, "ci/eval-gate", "success", "WER 5.1% beats 7.0% threshold", "https://ci.furl.dev/runs/202", team.CIBot); err != nil {
		return nil, err
	}
	if err := rb.SetStatus(ctx, sV2Step1, "ci/parquet-schema", "success", "Backward-compatible column addition: category", "https://ci.furl.dev/runs/203", team.CIBot); err != nil {
		return nil, err
	}

	// Advance main by 1 non-conflicting commit so PR #2 is a real diverged 3-way mergeable PR,
	// AND PR #3 below will conflict with main!
	mainDivergedTree := v1Tree.Clone().
		SetString("CHANGELOG.md", "# Changelog\n\n## Unreleased\n- Documented BF16 baseline metrics from #1.\n").
		SetString("configs/conflict_target.json", "{\n  \"batch_size\": 64,\n  \"grad_clip\": 1.0,\n  \"owner\": \"main\"\n}\n")
	sMain2, err := rb.Commit(ctx, "main", team.Owner, "docs: add CHANGELOG and default batch_size config on main", []string{sV1Branch}, mainDivergedTree)
	if err != nil {
		return nil, err
	}
	// Also keep PR #2's base snapshot aligned to main's latest commit? No, leave BaseSnapshot at sV1Branch
	// so live head/base comparison shows the true diverged 3-way merge against current main (sMain2)!

	// PR #3 (open, CONFLICTING with main on configs/conflict_target.json and CHANGELOG.md!).
	conflictTree := v1Tree.Clone().
		SetString("CHANGELOG.md", "# Changelog\n\n## Unreleased\n- Retuned batch_size=128 and indigo loss curve palette.\n").
		SetString("configs/conflict_target.json", "{\n  \"batch_size\": 128,\n  \"grad_clip\": 0.5,\n  \"owner\": \"bob-sweep\"\n}\n").
		Set("figures/loss_curve.png", pngAlt)
	sConflict, err := rb.Commit(ctx, "exp/palette-and-batch-sweep", team.Bob, "exp: retune batch_size=128 and indigo loss curve", []string{sV1Branch}, conflictTree)
	if err != nil {
		return nil, err
	}
	prConflict, err := rb.OpenPR(ctx, team.Bob,
		"Retune batch_size=128 and indigo loss curve palette (conflicts with main)",
		fmt.Sprintf("Intentionally touches `CHANGELOG.md` and `configs/conflict_target.json` from before `main` added them, so you can exercise Hub's conflict detection banner.\n\nWait on #2 before rebasing this branch. @alice @%s", owner),
		"exp/palette-and-batch-sweep", "main", "open — merge conflict against main",
	)
	if err != nil {
		return nil, err
	}
	if err := rb.SetStatus(ctx, sConflict, "ci/unit", "success", "Unit tests passed", "https://ci.furl.dev/runs/205", team.CIBot); err != nil {
		return nil, err
	}

	// PR #4 (open, WIP with failing + pending CI checks).
	wipTree := mainDivergedTree.Clone().
		SetString("src/sparse_attn.py", "def block_sparse_attn(q, k, v, block_size=64):\n    # TODO: handle sequence lengths not divisible by block_size\n    raise NotImplementedError('kernel WIP')\n")
	sWIP, err := rb.Commit(ctx, "exp/sparse-attention-wip", team.Bob, "wip: prototype block-sparse attention kernel", []string{sMain2}, wipTree)
	if err != nil {
		return nil, err
	}
	prWIP, err := rb.OpenPR(ctx, team.Bob,
		"Experimental block-sparse attention kernel (WIP)",
		"Early prototype building on the FP8 layout in #2.\n\n### Remaining Work\n- [x] Scaffold `src/sparse_attn.py`\n- [ ] Fix non-multiple-of-64 padding failure in `ci/cuda-bench`\n\ncc @alice",
		"exp/sparse-attention-wip", "main", "open — failing + pending CI checks",
	)
	if err != nil {
		return nil, err
	}
	if err := firstErr(
		rb.SetStatus(ctx, sWIP, "ci/cuda-bench", "failure", "NotImplementedError on seq_len=4100", "https://ci.furl.dev/runs/209", team.CIBot),
		rb.SetStatus(ctx, sWIP, "ci/eval-suite", "pending", "Waiting for H100 runner...", "https://ci.furl.dev/runs/210", team.CIBot),
		rb.Comment(ctx, prMega, team.Bob, "Awesome gains @alice! The Safetensors diff clearly shows `layers.0.mlp.down_proj` moving to `F8_E4M3` and the SQLite diff caught the new `checkpoints` table automatically. Once this lands I'll rebase #3 and #4."),
		rb.Comment(ctx, prMega, team.Carol, fmt.Sprintf("Checked the `data/eval.parquet` schema diff and `metrics/eval.csv` column-union table — `wer` dropped across every split. LGTM from eval side! @%s ready to merge whenever you are.", owner)),
		rb.Comment(ctx, prConflict, team.Alice, "@bob heads up: `main` also created `configs/conflict_target.json` — let's merge #2 first, then resolve this conflict locally with `furl merge main`."),
		rb.Comment(ctx, prWIP, team.Alice, "Marking this blocked on `ci/cuda-bench` — ping @bob once padding works."),
		rb.ProtectBranch(ctx, "main", true, false, false),
		rb.Star(ctx, team.Alice),
		rb.Star(ctx, team.Bob),
		rb.Star(ctx, team.Carol),
	); err != nil {
		return nil, err
	}

	return &Result{
		Users: team.Users,
		Repos: []SeededRepo{rb.Summary()},
	}, nil
}

// --- Seed 2: cross-pr-graph ---

func seedCrossPRGraph(ctx context.Context, env *Env) (*Result, error) {
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		return nil, err
	}

	owner := team.Owner.Handle
	coreRB, err := env.RecreateRepo(ctx, team.Owner, "furl-core",
		fmt.Sprintf("Core query planner & manifest schema (paired with %s/furl-studio for cross-repo PR references)", owner),
		"public",
	)
	if err != nil {
		return nil, err
	}
	studioRB, err := env.RecreateRepo(ctx, team.Owner, "furl-studio",
		fmt.Sprintf("Web & desktop studio frontend depending on %s/furl-core PRs", owner),
		"public",
	)
	if err != nil {
		return nil, err
	}
	for _, rb := range []*RepoBuilder{coreRB, studioRB} {
		if err := firstErr(
			rb.AddCollaborator(ctx, team.Alice, "admin"),
			rb.AddCollaborator(ctx, team.Bob, "write"),
			rb.AddCollaborator(ctx, team.Carol, "read"),
		); err != nil {
			return nil, err
		}
	}

	// --- furl-core: stacked PR chain (#1 -> #2 -> #3) + superseded closed PR #4 ---
	coreBase := FileTree{}.
		SetString("README.md", "# furl-core\n\nManifest index & query planner.\n").
		SetString("schema/v1.json", "{\"version\": 1, \"fields\": [\"path\", \"size\", \"hash\"]}\n").
		SetString("pkg/planner/plan.go", "package planner\n\ntype Query struct{ Prefix string }\n")
	c0, err := coreRB.Commit(ctx, "main", team.Owner, "chore: initial furl-core planner", nil, coreBase)
	if err != nil {
		return nil, err
	}

	// Stack Layer 1: feat/schema-v2 (base: main)
	coreL1 := coreBase.Clone().
		SetString("schema/v1.json", "{\"version\": 2, \"fields\": [\"path\", \"size\", \"hash\", \"mime\", \"tags\"]}\n").
		SetString("schema/migration.sql", "ALTER TABLE manifest_index ADD COLUMN mime TEXT NOT NULL DEFAULT '';\n")
	cL1, err := coreRB.Commit(ctx, "feat/schema-v2", team.Alice, "feat(schema): add mime and tags columns to manifest index", []string{c0}, coreL1)
	if err != nil {
		return nil, err
	}
	prCore1, err := coreRB.OpenPR(ctx, team.Alice,
		"[Stack 1/3] Add mime & tags columns to manifest index schema",
		fmt.Sprintf("Base PR of the 3-PR query planner stack.\n\n- Next in stack: #2 (`feat/query-planner`)\n- Frontend consumer: `%s/furl-studio#1`\n- Replaces closed prototype #4\n\ncc @bob @%s", owner, owner),
		"feat/schema-v2", "main", "open — stack 1/3 (base: main)",
	)
	if err != nil {
		return nil, err
	}

	// Stack Layer 2: feat/query-planner (base: feat/schema-v2)
	coreL2 := coreL1.Clone().
		SetString("pkg/planner/plan.go", "package planner\n\ntype Query struct {\n\tPrefix string\n\tMime   string\n\tTags   []string\n}\n\nfunc (q Query) CanPruneLeaf() bool { return q.Prefix != \"\" }\n")
	cL2, err := coreRB.Commit(ctx, "feat/query-planner", team.Bob, "feat(planner): filter by mime/tags with Prolly leaf pruning", []string{cL1}, coreL2)
	if err != nil {
		return nil, err
	}
	prCore2, err := coreRB.OpenPR(ctx, team.Bob,
		"[Stack 2/3] Mime & tag filtering with Prolly leaf pruning",
		"Depends on #1 (`feat/schema-v2`).\n\nAdds `Mime` and `Tags` predicates to `planner.Query` and enables prefix leaf skipping. Follow-up API endpoint lands in #3.\n\ncc @alice @carol",
		"feat/query-planner", "feat/schema-v2", "open — stack 2/3 (base: feat/schema-v2)",
	)
	if err != nil {
		return nil, err
	}

	// Stack Layer 3: feat/query-http-api (base: feat/query-planner)
	coreL3 := coreL2.Clone().
		SetString("pkg/api/query.go", "package api\n\n// HandleQuery serves POST /api/v2/query using planner.Query.\nfunc HandleQuery() string { return \"v2-query-ok\" }\n")
	cL3, err := coreRB.Commit(ctx, "feat/query-http-api", team.Alice, "feat(api): expose POST /api/v2/query endpoint", []string{cL2}, coreL3)
	if err != nil {
		return nil, err
	}
	prCore3, err := coreRB.OpenPR(ctx, team.Alice,
		"[Stack 3/3] Expose POST /api/v2/query for furl-studio",
		fmt.Sprintf("Depends on #1 and #2.\n\nUnblocks the interactive filter bar in `%s/furl-studio#1` and saved searches in `%s/furl-studio#2`.\n\ncc @%s @bob", owner, owner, owner),
		"feat/query-http-api", "feat/query-planner", "open — stack 3/3 (base: feat/query-planner)",
	)
	if err != nil {
		return nil, err
	}

	// Closed / superseded PR #4
	coreOld := coreBase.Clone().SetString("schema/old_draft.txt", "superseded flat index approach\n")
	_, err = coreRB.Commit(ctx, "exp/flat-index-prototype", team.Bob, "exp: flat index prototype (superseded)", []string{c0}, coreOld)
	if err != nil {
		return nil, err
	}
	prCore4, err := coreRB.OpenPR(ctx, team.Bob,
		"Flat index prototype (superseded by #1)",
		"Closing in favor of the cleaner stacked approach in #1, #2, and #3.",
		"exp/flat-index-prototype", "main", "closed — superseded by #1",
	)
	if err != nil {
		return nil, err
	}
	if err := firstErr(
		coreRB.SetStatus(ctx, cL1, "ci/core", "success", "Schema tests green", "https://ci.furl.dev/core/1", team.CIBot),
		coreRB.SetStatus(ctx, cL2, "ci/core", "success", "Planner benchmarks +18% faster", "https://ci.furl.dev/core/2", team.CIBot),
		coreRB.SetStatus(ctx, cL3, "ci/core", "pending", "Integration suite running...", "https://ci.furl.dev/core/3", team.CIBot),
		coreRB.ClosePR(ctx, prCore4),
		coreRB.Comment(ctx, prCore4, team.Bob, "Superseded by #1 — closing this prototype. Thanks for the feedback @alice!"),
		coreRB.Comment(ctx, prCore1, team.Carol, fmt.Sprintf("Reviewed the schema columns — looks great for `%s/furl-studio#1`. @%s good to merge #1 first so #2 can retarget `main`.", owner, owner)),
		coreRB.Comment(ctx, prCore2, team.Alice, "Nice pruning helper @bob! Let's merge right after #1 lands."),
		coreRB.Comment(ctx, prCore3, team.Bob, fmt.Sprintf("Confirmed contract matches `%s/furl-studio#1` payload.", owner)),
		coreRB.ProtectBranch(ctx, "main", true, false, false),
	); err != nil {
		return nil, err
	}

	// --- furl-studio: cross-repo consumer PRs referencing taylor/furl-core#1..3 ---
	studioBase := FileTree{}.
		SetString("README.md", "# furl-studio\n\nInteractive browser for `furl` repositories.\n").
		SetString("src/FilterBar.tsx", "export function FilterBar() {\n  return <input placeholder=\"Filter path...\" />;\n}\n")
	s0, err := studioRB.Commit(ctx, "main", team.Owner, "chore: initial furl-studio frontend", nil, studioBase)
	if err != nil {
		return nil, err
	}
	studioF1 := studioBase.Clone().
		SetString("src/FilterBar.tsx", "export function FilterBar({ onQuery }: { onQuery: (q: { prefix: string; mime?: string }) => void }) {\n  return <form><input placeholder=\"Filter path or mime:image/png\" /></form>;\n}\n").
		SetString("src/api.ts", "export async function runQuery(prefix: string, mime?: string) {\n  return fetch('/api/v2/query', { method: 'POST', body: JSON.stringify({ prefix, mime }) });\n}\n")
	sF1, err := studioRB.Commit(ctx, "feat/mime-filter-bar", team.Carol, "feat(ui): wire FilterBar to POST /api/v2/query", []string{s0}, studioF1)
	if err != nil {
		return nil, err
	}
	prStudio1, err := studioRB.OpenPR(ctx, team.Carol,
		fmt.Sprintf("Add MIME & tag filter bar backed by %s/furl-core#3", owner),
		fmt.Sprintf("Consumes the new query API from `%s/furl-core#1`, `%s/furl-core#2`, and `%s/furl-core#3`.\n\nFollow-up saved views live in #2.\n\ncc @alice @%s", owner, owner, owner, owner),
		"feat/mime-filter-bar", "main", "open — cross-repo consumer of furl-core#3",
	)
	if err != nil {
		return nil, err
	}
	studioF2 := studioF1.Clone().
		SetString("src/SavedViews.tsx", "export const SavedViews = () => <aside>Saved Views (builds on #1)</aside>;\n")
	_, err = studioRB.Commit(ctx, "feat/saved-views", team.Alice, "feat(ui): saved search views panel", []string{sF1}, studioF2)
	if err != nil {
		return nil, err
	}
	_, err = studioRB.OpenPR(ctx, team.Alice,
		"Saved search views sidebar (builds on #1)",
		"Stacked on #1 (`feat/mime-filter-bar`). Persists filter queries across sessions.\n\ncc @carol @bob",
		"feat/saved-views", "feat/mime-filter-bar", "open — stacked on studio #1",
	)
	if err != nil {
		return nil, err
	}
	if err := firstErr(
		studioRB.SetStatus(ctx, sF1, "ci/web", "success", "Typecheck + Vitest passed", "https://ci.furl.dev/studio/1", team.CIBot),
		studioRB.Comment(ctx, prStudio1, team.Alice, fmt.Sprintf("Verified locally against `%s/furl-core#3` — super snappy! @%s", owner, owner)),
		coreRB.Star(ctx, team.Alice),
		studioRB.Star(ctx, team.Bob),
	); err != nil {
		return nil, err
	}

	return &Result{
		Users: team.Users,
		Repos: []SeededRepo{coreRB.Summary(), studioRB.Summary()},
	}, nil
}

// --- Seed 3: branch-protection ---

func seedBranchProtection(ctx context.Context, env *Env) (*Result, error) {
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		return nil, err
	}

	keyPath, pubLine, cleanupDir, err := writeTempEd25519Key()
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(cleanupDir) }()

	rb, err := env.RecreateRepo(ctx, team.Owner, "release-vault",
		"Branch protection matrix: protected main, SSHSIG-signed release/*, unprotected exp/*, and admin/write/read roles",
		"private",
	)
	if err != nil {
		return nil, err
	}
	if err := firstErr(
		rb.AddCollaborator(ctx, team.Alice, "admin"),
		rb.AddCollaborator(ctx, team.Bob, "write"),
		rb.AddCollaborator(ctx, team.Carol, "read"),
	); err != nil {
		return nil, err
	}

	baseTree := FileTree{}.
		SetString("README.md", "# Release Vault\n\n- `main`: requires PR, no force pushes.\n- `release/*`: requires valid SSHSIG commit signatures (`furl commit -S`), no force pushes.\n- `exp/*`: unprotected sandbox.\n").
		SetString(".furl/allowed_signers", fmt.Sprintf("%s %s\n", team.Owner.Email, pubLine)).
		SetString("VERSION", "1.0.0\n")

	s0, err := rb.Commit(ctx, "main", team.Owner, "chore: initialize release-vault with allowed_signers", nil, baseTree, CommitOptions{
		SigningKeyPath: keyPath,
	})
	if err != nil {
		return nil, err
	}

	// Signed release/v1.0 branch.
	relTree := baseTree.Clone().
		SetString("VERSION", "1.0.1\n").
		SetString("RELEASE_NOTES.md", "# v1.0.1\n\nSigned release build.\n")
	sRelSigned, err := rb.Commit(ctx, "release/v1.0", team.Owner, "release: cut signed v1.0.1", []string{s0}, relTree, CommitOptions{
		SigningKeyPath: keyPath,
	})
	if err != nil {
		return nil, err
	}
	if err := rb.SetStatus(ctx, sRelSigned, "ci/release-sign", "success", "Valid SSHSIG signature verified", "https://ci.furl.dev/vault/1", team.CIBot); err != nil {
		return nil, err
	}

	// Unsigned branch proposing a change to main.
	unsignedTree := baseTree.Clone().
		SetString("docs/runbook.md", "# On-Call Runbook\n\nAlways sign release tags with `furl commit -S`.\n")
	_, err = rb.Commit(ctx, "exp/unsigned-runbook", team.Bob, "docs: add on-call runbook (unsigned commit)", []string{s0}, unsignedTree)
	if err != nil {
		return nil, err
	}
	pr1, err := rb.OpenPR(ctx, team.Bob,
		"Add on-call runbook via PR (since main blocks direct pushes)",
		fmt.Sprintf("Created on `exp/unsigned-runbook` because `main` has `require_pr=true`. Ready for `@alice` or `@%s` to review and merge.\n\nTry also: `release/*` requires `furl commit -S`!", team.Owner.Handle),
		"exp/unsigned-runbook", "main", "open — tests require_pr web merge",
	)
	if err != nil {
		return nil, err
	}
	if err := rb.Comment(ctx, pr1, team.Carol, "Confirmed as read-only collaborator (`@carol`) that I can comment and inspect diffs, while `@bob` (`write`) and `@alice` (`admin`) have elevated permissions."); err != nil {
		return nil, err
	}

	// Register protection rules.
	if err := rb.ProtectBranch(ctx, "main", true, false, false); err != nil {
		return nil, err
	}
	if err := rb.ProtectBranch(ctx, "release/*", false, false, true); err != nil {
		return nil, err
	}

	return &Result{
		Users: team.Users,
		Repos: []SeededRepo{rb.Summary()},
	}, nil
}

// --- Seed 4: large-tree ---

func seedLargeTree(ctx context.Context, env *Env) (*Result, error) {
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		return nil, err
	}

	rb, err := env.RecreateRepo(ctx, team.Owner, "monorepo-atlas",
		"Deep 80+ file monorepo with sparse views and multi-service refactor PRs",
		"public",
	)
	if err != nil {
		return nil, err
	}
	if err := firstErr(
		rb.AddCollaborator(ctx, team.Alice, "admin"),
		rb.AddCollaborator(ctx, team.Bob, "write"),
	); err != nil {
		return nil, err
	}

	tree := FileTree{}.
		SetString("README.md", "# Monorepo Atlas\n\n80+ files across Go services, Python ML pipelines, TypeScript UI, docs, and `.furl/views/`.\n").
		SetString(".furl/views/dev.view", "services/**\nweb/**\nREADME.md\n").
		SetString(".furl/views/ml.view", "ml/**\ndatasets/**\n")

	services := []string{"gateway", "indexer", "scheduler", "billing", "notifications"}
	for _, svc := range services {
		for _, f := range []string{"main.go", "handler.go", "handler_test.go", "config.yaml", "Dockerfile", "README.md"} {
			path := fmt.Sprintf("services/%s/%s", svc, f)
			tree.SetString(path, fmt.Sprintf("// %s\n// service=%s revision=v1\n", path, svc))
		}
	}
	for i := 1; i <= 16; i++ {
		tree.SetString(fmt.Sprintf("ml/pipelines/stage_%02d/run.py", i), fmt.Sprintf("STAGE = %d\ndef run():\n    return {'stage': %d, 'ok': True}\n", i, i))
		tree.SetString(fmt.Sprintf("datasets/vision/shard_%02d.csv", i), fmt.Sprintf("id,label,score\n%d,cat,0.%02d\n%d,dog,0.%02d\n", i*10+1, 70+i, i*10+2, 65+i))
	}
	for i := 1; i <= 12; i++ {
		tree.SetString(fmt.Sprintf("web/components/Widget%02d.tsx", i), fmt.Sprintf("export const Widget%02d = () => <div>Widget %02d v1</div>;\n", i, i))
		tree.SetString(fmt.Sprintf("docs/rfcs/rfc-%03d.md", i), fmt.Sprintf("# RFC-%03d\n\nStatus: Accepted\n\nDesign notes for subsystem %d.\n", i, i))
	}

	s0, err := rb.Commit(ctx, "main", team.Owner, "chore: seed 80+ file monorepo-atlas baseline", nil, tree)
	if err != nil {
		return nil, err
	}

	// Broad cross-service refactor PR: edits 10 files, adds 4 files, deletes 3 legacy files!
	refactored := tree.Clone()
	for _, svc := range services {
		refactored.SetString(fmt.Sprintf("services/%s/handler.go", svc),
			fmt.Sprintf("// services/%s/handler.go\n// service=%s revision=v2 (structured logging + OpenTelemetry traces)\n", svc, svc))
		refactored.SetString(fmt.Sprintf("services/%s/metrics.go", svc),
			fmt.Sprintf("package %s\n\n// Exported Prometheus counters added in multi-service telemetry PR.\n", svc))
	}
	refactored.Delete("docs/rfcs/rfc-001.md")
	refactored.Delete("docs/rfcs/rfc-002.md")
	refactored.Delete("ml/pipelines/stage_01/run.py")
	refactored.SetString("web/components/Widget01.tsx", "export const Widget01 = () => <div>Widget 01 v2 (telemetry badge)</div>;\n")
	refactored.SetString("datasets/vision/shard_01.csv", "id,label,score,split\n11,cat,0.91,val\n12,dog,0.88,val\n13,bird,0.95,test\n")

	sRef, err := rb.Commit(ctx, "feat/otel-telemetry-sweep", team.Bob, "feat: roll out OpenTelemetry handlers & metrics across all 5 services", []string{s0}, refactored)
	if err != nil {
		return nil, err
	}
	prRef, err := rb.OpenPR(ctx, team.Bob,
		"Roll out OpenTelemetry instrumentation across all 5 services (+5, ~7, -3 files)",
		fmt.Sprintf("Wide cross-directory PR touching `services/*`, `web/components/`, `datasets/vision/`, and pruning superseded RFCs/stages.\n\nGreat for testing file-tree navigation, collapsible diffs, and sparse views (`furl clone ... --view dev`).\n\ncc @alice @%s", team.Owner.Handle),
		"feat/otel-telemetry-sweep", "main", "open — wide multi-directory refactor",
	)
	if err != nil {
		return nil, err
	}
	if err := firstErr(
		rb.SetStatus(ctx, sRef, "ci/monorepo", "success", "All 5 service suites green", "https://ci.furl.dev/atlas/1", team.CIBot),
		rb.Comment(ctx, prRef, team.Alice, "File tree grouping makes reviewing all 5 services super clear @bob!"),
	); err != nil {
		return nil, err
	}

	return &Result{
		Users: team.Users,
		Repos: []SeededRepo{rb.Summary()},
	}, nil
}

// --- Seed 5: merge-torture ---

func seedMergeTorture(ctx context.Context, env *Env) (*Result, error) {
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		return nil, err
	}

	rb, err := env.RecreateRepo(ctx, team.Owner, "merge-lab",
		"5 targeted PRs exercising fast-forward, diverged 3-way merge, conflicts, file/dir collision, and empty diff",
		"public",
	)
	if err != nil {
		return nil, err
	}
	if err := firstErr(
		rb.AddCollaborator(ctx, team.Alice, "admin"),
		rb.AddCollaborator(ctx, team.Bob, "write"),
	); err != nil {
		return nil, err
	}

	parquetV1, err := makeParquetBytes(false)
	if err != nil {
		return nil, err
	}
	parquetV2, err := makeParquetBytes(true)
	if err != nil {
		return nil, err
	}
	pngBase, err := makeLossCurvePNG(0)
	if err != nil {
		return nil, err
	}
	pngMain, err := makeLossCurvePNG(1)
	if err != nil {
		return nil, err
	}
	pngBranch, err := makeLossCurvePNG(2)
	if err != nil {
		return nil, err
	}

	// Base commit s0 (common ancestor for diverged cases).
	baseTree := FileTree{}.
		SetString("README.md", "# Merge Lab\n\nTest bed for Hub's manifest-only 3-way web merge.\n").
		SetString("docs/notes.md", "line 1\nline 2\n").
		SetString("pkg/engine.go", "package pkg\n\nfunc Version() int { return 1 }\n").
		SetString("configs/app.json", "{\"retries\": 3, \"timeout_ms\": 1000}\n").
		Set("data/eval.parquet", parquetV1).
		Set("figures/chart.png", pngBase)
	s0, err := rb.Commit(ctx, "main", team.Owner, "chore: merge-lab common ancestor", nil, baseTree)
	if err != nil {
		return nil, err
	}

	// Advance main to sMain (touches docs/notes.md, configs/app.json, figures/chart.png, and adds file `pkg/router`).
	mainTree := baseTree.Clone().
		SetString("docs/notes.md", "line 1\nline 2\nmain added line 3\n").
		SetString("configs/app.json", "{\"retries\": 5, \"timeout_ms\": 1000}\n").
		Set("figures/chart.png", pngMain).
		SetString("pkg/router", "plain file at pkg/router on main\n")
	sMain, err := rb.Commit(ctx, "main", team.Owner, "feat(main): update docs, retries=5, chart.png, and add pkg/router file", []string{s0}, mainTree)
	if err != nil {
		return nil, err
	}

	// PR #1: Pure fast-forward (based on current main sMain).
	ffTree := mainTree.Clone().
		SetString("pkg/fast_forward.go", "package pkg\n\nfunc FastForward() bool { return true }\n")
	_, err = rb.Commit(ctx, "case/01-fast-forward", team.Alice, "feat: clean fast-forward change on top of main", []string{sMain}, ffTree)
	if err != nil {
		return nil, err
	}
	_, err = rb.OpenPR(ctx, team.Alice,
		"[Case 1] Pure fast-forward merge",
		"Branched directly from current `main`. Merging should fast-forward cleanly.",
		"case/01-fast-forward", "main", "open — clean fast-forward",
	)
	if err != nil {
		return nil, err
	}

	// PR #2: Diverged non-conflicting 3-way web merge (branched from s0; edits disjoint paths pkg/engine.go + data/eval.parquet!).
	clean3WayTree := baseTree.Clone().
		SetString("pkg/engine.go", "package pkg\n\nfunc Version() int { return 2 }\n").
		Set("data/eval.parquet", parquetV2)
	_, err = rb.Commit(ctx, "case/02-clean-3way-merge", team.Bob, "feat: bump engine v2 and evolve eval.parquet (disjoint from main)", []string{s0}, clean3WayTree)
	if err != nil {
		return nil, err
	}
	_, err = rb.OpenPR(ctx, team.Bob,
		"[Case 2] Diverged non-conflicting 3-way web merge (Go + Parquet)",
		"Branched from common ancestor before `main` moved. Touches `pkg/engine.go` and `data/eval.parquet` while `main` touched `docs/notes.md` and `configs/app.json` — Hub's manifest-only 3-way merge should synthesize a 2-parent merge commit cleanly without downloading pack chunks!",
		"case/02-clean-3way-merge", "main", "open — diverged clean 3-way merge",
	)
	if err != nil {
		return nil, err
	}

	// PR #3: Real conflict on JSON + binary PNG (both main and branch modified configs/app.json and figures/chart.png).
	conflictTree := baseTree.Clone().
		SetString("configs/app.json", "{\"retries\": 9, \"timeout_ms\": 2500}\n").
		Set("figures/chart.png", pngBranch)
	_, err = rb.Commit(ctx, "case/03-json-and-binary-conflict", team.Bob, "feat: conflicting retries=9 and chart.png", []string{s0}, conflictTree)
	if err != nil {
		return nil, err
	}
	_, err = rb.OpenPR(ctx, team.Bob,
		"[Case 3] Text + JSON + binary PNG merge conflict",
		"Both `main` and this branch modified `configs/app.json` and `figures/chart.png`. Hub's 3-way merge MUST refuse web merge and list both conflicting paths.",
		"case/03-json-and-binary-conflict", "main", "open — conflicts on app.json & chart.png",
	)
	if err != nil {
		return nil, err
	}

	// PR #4: File-vs-directory collision (`main` created file `pkg/router`; branch creates `pkg/router/handler.go`!).
	fileDirTree := baseTree.Clone().
		SetString("pkg/router/handler.go", "package router\n\nfunc Route() {}\n")
	_, err = rb.Commit(ctx, "case/04-file-dir-collision", team.Alice, "feat: add pkg/router/handler.go directory colliding with main's pkg/router file", []string{s0}, fileDirTree)
	if err != nil {
		return nil, err
	}
	_, err = rb.OpenPR(ctx, team.Alice,
		"[Case 4] File-vs-directory path collision conflict",
		"`main` added a regular file at `pkg/router`, while this branch adds `pkg/router/handler.go`. Tests path-prefix collision detection in 3-way merge!",
		"case/04-file-dir-collision", "main", "open — file/dir collision on pkg/router",
	)
	if err != nil {
		return nil, err
	}

	// PR #5: Empty-diff commit on top of main (identical tree bytes, new commit message).
	_, err = rb.Commit(ctx, "case/05-empty-diff", team.Alice, "chore: trigger rebuild with no file changes", []string{sMain}, mainTree.Clone())
	if err != nil {
		return nil, err
	}
	_, err = rb.OpenPR(ctx, team.Alice,
		"[Case 5] Empty diff PR (no file changes)",
		"Branch has a commit ahead of `main` with identical file contents — exercises zero-file diff rendering.",
		"case/05-empty-diff", "main", "open — zero file changes",
	)
	if err != nil {
		return nil, err
	}

	return &Result{
		Users: team.Users,
		Repos: []SeededRepo{rb.Summary()},
	}, nil
}

// --- Seed 6: stacked-pr ---

func seedStackedPR(ctx context.Context, env *Env) (*Result, error) {
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		return nil, err
	}
	rb, err := env.RecreateRepo(ctx, team.Owner, "stacked-ml-pipeline",
		"Three-PR native stack with merge-forward sync commits and concurrent main work",
		"public",
	)
	if err != nil {
		return nil, err
	}
	if err := rb.AddCollaborator(ctx, team.Alice, "write"); err != nil {
		return nil, err
	}
	if err := rb.AddCollaborator(ctx, team.Bob, "write"); err != nil {
		return nil, err
	}

	// M1: baseline on main.
	base := FileTree{}.
		SetString("README.md", "# Stacked ML Pipeline\n\nBaseline pipeline tracked with furl stacked PRs.\n").
		SetString("pipeline/__init__.py", "\"\"\"Stacked ML pipeline.\"\"\"\n\n__version__ = \"0.1.0\"\n")
	m1, err := rb.Commit(ctx, "main", team.Owner, "chore: baseline stacked-ml-pipeline", nil, base)
	if err != nil {
		return nil, err
	}

	// M2: concurrent tweak on main's README.
	mainTree := base.Clone().
		SetString("README.md", "# Stacked ML Pipeline\n\nBaseline pipeline tracked with furl stacked PRs.\n\n## Operations\n\nRun `furl stack ls` to inspect the active stack.\n")
	m2, err := rb.Commit(ctx, "main", team.Owner, "docs: add stack workflow note to README", []string{m1}, mainTree)
	if err != nil {
		return nil, err
	}

	// PR #1 branch feat/schema: A1 -> A2 -> A3 (review fix).
	a1Tree := base.Clone().
		SetString("schema/events_v2.sql", "CREATE TABLE events_v2 (\n  id TEXT PRIMARY KEY,\n  kind TEXT NOT NULL,\n  payload JSONB NOT NULL,\n  created_at TIMESTAMPTZ NOT NULL\n);\n")
	a1, err := rb.Commit(ctx, "feat/schema", team.Alice, "feat(schema): add events_v2 table", []string{m1}, a1Tree)
	if err != nil {
		return nil, err
	}
	a2Tree := a1Tree.Clone().
		SetString("config.json", "{\n  \"schema_version\": 2,\n  \"events_table\": \"events_v2\",\n  \"batch_size\": 500\n}\n")
	a2, err := rb.Commit(ctx, "feat/schema", team.Alice, "feat(schema): add pipeline config for events_v2", []string{a1}, a2Tree)
	if err != nil {
		return nil, err
	}
	a3Tree := a2Tree.Clone().
		SetString("schema/events_v2.sql", "CREATE TABLE events_v2 (\n  id TEXT PRIMARY KEY,\n  kind TEXT NOT NULL,\n  payload JSONB NOT NULL,\n  created_at TIMESTAMPTZ NOT NULL\n);\n\nCREATE INDEX idx_events_v2_kind_created ON events_v2 (kind, created_at);\n")
	a3, err := rb.Commit(ctx, "feat/schema", team.Alice, "fix(schema): index events_v2 by kind and created_at", []string{a2}, a3Tree)
	if err != nil {
		return nil, err
	}
	pr1, err := rb.OpenPR(ctx, team.Alice,
		"Add events_v2 schema and pipeline config",
		"Introduces `schema/events_v2.sql` and `config.json` for the v2 event pipeline, with a review fix adding the `(kind, created_at)` index.\n\nThis is the base of a 3-PR stack.",
		"feat/schema", "main", "open — stack root (base main, diverged from M2)")
	if err != nil {
		return nil, err
	}
	_ = pr1

	// PR #2 branch feat/ingest: B1 -> B2 -> B3 (2-parent sync merge with A3).
	b1Tree := a1Tree.Clone().
		SetString("ingest/loader.py", "import csv\n\ndef load(path):\n    with open(path, newline=\"\") as f:\n        return list(csv.DictReader(f))\n").
		SetString("data/sample.csv", "id,kind,payload\n1,click,{\"x\":1}\n2,view,{\"x\":2}\n")
	b1, err := rb.Commit(ctx, "feat/ingest", team.Bob, "feat(ingest): add CSV loader and sample data", []string{a1}, b1Tree)
	if err != nil {
		return nil, err
	}
	b2Tree := b1Tree.Clone().
		SetString("ingest/loader.py", "import csv\n\ndef load(path, limit=None):\n    with open(path, newline=\"\") as f:\n        rows = list(csv.DictReader(f))\n    if limit is not None:\n        return rows[:limit]\n    return rows\n")
	b2, err := rb.Commit(ctx, "feat/ingest", team.Bob, "feat(ingest): support optional row limit", []string{b1}, b2Tree)
	if err != nil {
		return nil, err
	}
	// Merge-forward sync of feat/schema (A3) into feat/ingest: 2-parent merge commit.
	b3Tree := b2Tree.Clone().
		Set("schema/events_v2.sql", a3Tree["schema/events_v2.sql"]).
		Set("config.json", a3Tree["config.json"])
	b3, err := rb.Commit(ctx, "feat/ingest", team.Bob, "Merge branch 'feat/schema' into feat/ingest (sync)", []string{b2, a3}, b3Tree)
	if err != nil {
		return nil, err
	}
	_, err = rb.OpenPR(ctx, team.Bob,
		"Add ingest loader and sample CSV with sync merge from feat/schema",
		"Adds `ingest/loader.py` and `data/sample.csv`. Includes a 2-parent merge-forward sync commit pulling `feat/schema` (A3) in; the Hub should show a `sync` badge and a diff containing only ingest files.",
		"feat/ingest", "feat/schema", "open — stacked on #1 with 2-parent sync merge")
	if err != nil {
		return nil, err
	}

	// PR #3 branch feat/eval from B3.
	e1Tree := b3Tree.Clone().
		SetString("eval/benchmark.py", "from ingest.loader import load\n\ndef main():\n    rows = load(\"data/sample.csv\")\n    print(f\"loaded {len(rows)} events\")\n\nif __name__ == \"__main__\":\n    main()\n").
		SetString("eval/report.md", "# Evaluation Report\n\nSample events parsed: 2\n")
	_, err = rb.Commit(ctx, "feat/eval", team.Alice, "feat(eval): add benchmark script and report template", []string{b3}, e1Tree)
	if err != nil {
		return nil, err
	}
	_, err = rb.OpenPR(ctx, team.Alice,
		"Add evaluation benchmark and report template",
		"Adds `eval/benchmark.py` and `eval/report.md`, stacked on top of `feat/ingest`.",
		"feat/eval", "feat/ingest", "open — top of stack (base feat/ingest)")
	if err != nil {
		return nil, err
	}

	_ = m2
	return &Result{
		Users: team.Users,
		Repos: []SeededRepo{rb.Summary()},
	}, nil
}

// --- Seed 7: stacked-tree ---

func seedStackedTree(ctx context.Context, env *Env) (*Result, error) {
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		return nil, err
	}
	rb, err := env.RecreateRepo(ctx, team.Owner, "stacked-tree-demo",
		"Four-PR non-linear fan-out stacked tree (main <- #1 <- {#2 <- #4, #3})",
		"public",
	)
	if err != nil {
		return nil, err
	}
	if err := rb.AddCollaborator(ctx, team.Alice, "write"); err != nil {
		return nil, err
	}
	if err := rb.AddCollaborator(ctx, team.Bob, "write"); err != nil {
		return nil, err
	}

	base := FileTree{}.
		SetString("README.md", "# Stacked Tree Demo\n\nDemonstrates a fan-out stacked PR tree.\n")
	m1, err := rb.Commit(ctx, "main", team.Owner, "chore: initial baseline", nil, base)
	if err != nil {
		return nil, err
	}

	// PR #1: feat/core -> main
	coreTree := base.Clone().
		SetString("core/schema.sql", "CREATE TABLE runs (id TEXT PRIMARY KEY, model TEXT NOT NULL);\n")
	c1, err := rb.Commit(ctx, "feat/core", team.Alice, "feat(core): add runs schema", []string{m1}, coreTree)
	if err != nil {
		return nil, err
	}
	if _, err := rb.OpenPR(ctx, team.Alice,
		"Add core runs schema",
		"Root PR of a 4-PR fan-out tree (`#2` and `#3` both branch from `feat/core`, and `#4` stacks on `#2`).",
		"feat/core", "main", "open — tree root"); err != nil {
		return nil, err
	}

	// PR #2: feat/ingest -> feat/core
	ingestTree := coreTree.Clone().
		SetString("ingest/load.py", "def load_runs():\n    return []\n")
	b1, err := rb.Commit(ctx, "feat/ingest", team.Bob, "feat(ingest): add run loader", []string{c1}, ingestTree)
	if err != nil {
		return nil, err
	}
	if _, err := rb.OpenPR(ctx, team.Bob,
		"Add run ingestion loader",
		"First sibling branch off `feat/core`; PR `#4` stacks on top of this branch.",
		"feat/ingest", "feat/core", "open — sibling 1 (has child #4)"); err != nil {
		return nil, err
	}

	// PR #3: feat/eval -> feat/core (sibling of #2!)
	evalTree := coreTree.Clone().
		SetString("eval/score.py", "def score(preds):\n    return 0.95\n")
	if _, err := rb.Commit(ctx, "feat/eval", team.Alice, "feat(eval): add scoring script", []string{c1}, evalTree); err != nil {
		return nil, err
	}
	if _, err := rb.OpenPR(ctx, team.Alice,
		"Add evaluation scoring harness",
		"Second sibling branch off `feat/core` (creates a fan-out tree alongside PR `#2`).",
		"feat/eval", "feat/core", "open — sibling 2"); err != nil {
		return nil, err
	}

	// PR #4: feat/metrics -> feat/ingest (3rd level under #2!)
	metricsTree := ingestTree.Clone().
		SetString("ingest/metrics.py", "def summarize(rows):\n    return {'count': len(rows)}\n")
	if _, err := rb.Commit(ctx, "feat/metrics", team.Bob, "feat(metrics): add ingest summary stats", []string{b1}, metricsTree); err != nil {
		return nil, err
	}
	if _, err := rb.OpenPR(ctx, team.Bob,
		"Add ingestion summary metrics",
		"Stacks on top of `feat/ingest` (`#2`) to show multi-level tree connectors (`│  └─`).",
		"feat/metrics", "feat/ingest", "open — child of #2"); err != nil {
		return nil, err
	}

	return &Result{
		Users: team.Users,
		Repos: []SeededRepo{rb.Summary()},
	}, nil
}
