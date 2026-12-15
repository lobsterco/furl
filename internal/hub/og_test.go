package hub

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestRenderOGPNGVariantsAndConcurrentSafety(t *testing.T) {
	specs := []struct {
		name string
		spec ogCardSpec
	}{
		{
			name: "pr-card",
			spec: ogCardSpec{
				Kicker:         "PR #42 · OPEN",
				KickerBG:       ogSky,
				KickerFG:       ogNavy,
				SecondaryBadge: "CI PASS",
				SecondaryBG:    ogTeal,
				SecondaryFG:    ogNavy,
				Eyebrow:        "fivetentaylor/ml-workbench",
				Title:          "Switch tokenizer & evaluate LoRA checkpoint v2 on eval parquet",
				Description:    "exp/lora-v2 → main",
				DescMono:       true,
				Pills: []ogPill{
					{Text: "@fivetentaylor", BG: ogYellow, FG: ogNavy},
					{Text: "9 files", BG: ogSky, FG: ogNavy},
				},
				PreviewTitle: "CHANGED FILES (9)",
				PreviewRows: []ogPreviewRow{
					{Badge: "M", BadgeBG: ogYellow, Path: "models/lora_v2/adapter_weights.safetensors", Meta: "TENSORS"},
					{Badge: "M", BadgeBG: ogYellow, Path: "data/eval/metrics_2026.parquet", Meta: "PARQUET"},
					{Badge: "A", BadgeBG: ogTeal, Path: "notebooks/ablation_curves.ipynb", Meta: "IPYNB"},
					{Badge: "M", BadgeBG: ogYellow, Path: "assets/confusion_matrix.png", Meta: "IMAGE"},
					{Badge: "A", BadgeBG: ogTeal, Path: "samples/voice_eval_01.wav", Meta: "AUDIO"},
					{Badge: "D", BadgeBG: ogCoral, BadgeFG: ogWhite, Path: "legacy/old_tokenizer.json", Meta: "JSON"},
				},
				PreviewMore: "+ 3 more files",
				Footer:      "hub.furl.sh/fivetentaylor/ml-workbench/pull/42",
			},
		},
		{
			name: "shared-diff",
			spec: ogCardSpec{
				Kicker:      "SHARED DIFF",
				KickerBG:    ogYellow,
				KickerFG:    ogNavy,
				Eyebrow:     "furl diff --share",
				Title:       "Checkpoint v2 ablation & audio waveform comparison",
				Description: "main → exp/audio-v2",
				DescMono:    true,
				Pills: []ogPill{
					{Text: "5 files", BG: ogSky, FG: ogNavy},
					{Text: "parquet · 2"},
					{Text: "audio · 1"},
					{Text: "image · 2"},
				},
				PreviewTitle: "DIFF FILES (5)",
				PreviewRows: []ogPreviewRow{
					{Badge: "M", BadgeBG: ogYellow, Path: "data/train.parquet", Meta: "PARQUET"},
					{Badge: "M", BadgeBG: ogYellow, Path: "data/val.parquet", Meta: "PARQUET"},
					{Badge: "M", BadgeBG: ogYellow, Path: "audio/sample_48khz.wav", Meta: "AUDIO"},
					{Badge: "A", BadgeBG: ogTeal, Path: "plots/loss_curve.png", Meta: "IMAGE"},
					{Badge: "M", BadgeBG: ogYellow, Path: "plots/pr_curve.png", Meta: "IMAGE"},
				},
				PreviewMore: "+1 added · ~4 modified",
				Footer:      "hub.furl.sh/d/j75yrk6m4h",
			},
		},
		{
			name: "public-repo",
			spec: ogCardSpec{
				Kicker:      "PUBLIC REPOSITORY",
				KickerBG:    ogTeal,
				KickerFG:    ogNavy,
				Eyebrow:     "@fivetentaylor",
				Title:       "fivetentaylor/furl-test",
				Description: "Blob-native multimodal workspace with Parquet datasets, notebooks, audio samples, and checkpoints.",
				Pills: []ogPill{
					{Text: "main", BG: ogYellow, FG: ogNavy},
					{Text: "12 stars", BG: ogCreamDark, FG: ogNavy},
					{Text: "2 open PRs", BG: ogSky, FG: ogNavy},
					{Text: "updated 2026-12-15", BG: ogCreamDark, FG: ogNavy},
				},
				PreviewTitle: "REPO SNAPSHOT",
				PreviewRows: []ogPreviewRow{
					{Badge: "DIR", BadgeBG: ogSky, Path: "data/", Meta: "4"},
					{Badge: "DIR", BadgeBG: ogSky, Path: "models/", Meta: "2"},
					{Badge: "DIR", BadgeBG: ogSky, Path: "notebooks/", Meta: "3"},
					{Badge: "F", BadgeBG: ogCreamDark, Path: "README.md", Meta: "MD"},
					{Badge: "F", BadgeBG: ogCreamDark, Path: "train.py", Meta: "PY"},
					{Badge: "F", BadgeBG: ogCreamDark, Path: "config.json", Meta: "JSON"},
				},
				PreviewMore: "18 files · 42.6 MB",
				Footer:      "hub.furl.sh/fivetentaylor/furl-test",
			},
		},
		{
			name: "empty-repo-fullwidth",
			spec: ogCardSpec{
				Kicker:      "PUBLIC REPOSITORY",
				KickerBG:    ogTeal,
				KickerFG:    ogNavy,
				Eyebrow:     "@lobsterco",
				Title:       "lobsterco/furl-datasets",
				Description: "End-to-end encrypted object-storage repository hosted on furl Hub.",
				Pills: []ogPill{
					{Text: "main", BG: ogYellow, FG: ogNavy},
					{Text: "0 stars", BG: ogCreamDark, FG: ogNavy},
				},
				Footer: "hub.furl.sh/lobsterco/furl-datasets",
			},
		},
		{
			name: "hub-home",
			spec: hubHomeOGSpec("hub.furl.sh"),
		},
		{
			name: "web-home",
			spec: webHomeOGSpec(),
		},
	}

	// Verify concurrent rendering is completely race-free and produces valid 1200x630 PNGs.
	var wg sync.WaitGroup
	dumpDir := os.Getenv("FURL_OG_DUMP_DIR")
	for _, tc := range specs {
		tc := tc
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, err := renderOGPNG(tc.spec)
			if err != nil {
				t.Errorf("%s: renderOGPNG: %v", tc.name, err)
				return
			}
			cfg, err := png.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Errorf("%s: png.DecodeConfig: %v", tc.name, err)
				return
			}
			if cfg.Width != ogWidth || cfg.Height != ogHeight {
				t.Errorf("%s: got %dx%d, want %dx%d", tc.name, cfg.Width, cfg.Height, ogWidth, ogHeight)
			}
			if dumpDir != "" {
				_ = os.WriteFile(filepath.Join(dumpDir, tc.name+".png"), data, 0o644)
			}
		}()
	}
	wg.Wait()
}
