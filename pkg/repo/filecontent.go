package repo

import "github.com/lobsterco/furl/pkg/manifest"

// fileContentSkipFromEntries builds the set of file-content hashes already
// present in parent manifests so writers avoid re-encoding unchanged content.
func fileContentSkipFromEntries(groups ...[]manifest.Entry) map[string]struct{} {
	skip := make(map[string]struct{})
	for _, entries := range groups {
		for _, h := range manifest.FileContentRefs(entries) {
			skip[h] = struct{}{}
		}
	}
	return skip
}

// builtFileContentSkip returns the file-content hashes present in a previously
// persisted manifest tree (inline root entries or all leaf pages).
func builtFileContentSkip(b *manifest.Built) map[string]struct{} {
	if b == nil {
		return nil
	}
	groups := make([][]manifest.Entry, 0, 1+len(b.Leaves))
	if len(b.Root.Entries) > 0 {
		groups = append(groups, b.Root.Entries)
	}
	for _, leaf := range b.Leaves {
		if len(leaf.Manifest.Entries) > 0 {
			groups = append(groups, leaf.Manifest.Entries)
		}
	}
	return fileContentSkipFromEntries(groups...)
}
