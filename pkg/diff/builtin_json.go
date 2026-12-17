package diff

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
)

const maxJSONDiffBytes = 8 << 20 // 8 MiB structural JSON parse cap

// JSONAdapter performs structural key/value diffing on JSON documents,
// ignoring key order and whitespace formatting churn. Falls back to
// TextAdapter on malformed JSON or oversized payloads.
func JSONAdapter(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error) {
	status := fileStatus(oldPath, newPath)

	loadJSON := func(p string) (any, bool) {
		if p == "" {
			return nil, true
		}
		fi, err := os.Stat(p)
		if err != nil || fi.Size() > maxJSONDiffBytes {
			return nil, false
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, false
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, false
		}
		return v, true
	}

	oldVal, okOld := loadJSON(oldPath)
	newVal, okNew := loadJSON(newPath)
	if !okOld || !okNew {
		return TextAdapter(ctx, oldPath, newPath, path, scratch)
	}

	var items []KVItem
	diffJSONValues("", oldVal, newVal, &items, 300)

	added, removed, modified := 0, 0, 0
	for _, it := range items {
		switch it.Op {
		case "add":
			added++
		case "del":
			removed++
		default:
			modified++
		}
	}

	summary := fmt.Sprintf("+%d -%d ~%d key(s)", added, removed, modified)
	if len(items) == 0 {
		summary = "formatting/key-order only (semantically identical)"
	}
	fd := NewFileDiff("json", path, status, summary)
	fd.Stats = map[string]any{"added": added, "removed": removed, "modified": modified}
	if len(items) > 0 {
		fd.AddSection(Section{Kind: KindKV, Title: "Structured Changes", Items: items})
	}
	return fd, nil
}

func diffJSONValues(prefix string, oldV, newV any, out *[]KVItem, limit int) {
	if len(*out) >= limit {
		return
	}
	if reflect.DeepEqual(oldV, newV) {
		return
	}
	keyName := func(k string) string {
		if prefix == "" {
			return k
		}
		return prefix + "." + k
	}

	oldMap, oldIsMap := oldV.(map[string]any)
	newMap, newIsMap := newV.(map[string]any)
	if oldIsMap && newIsMap {
		keys := map[string]struct{}{}
		for k := range oldMap {
			keys[k] = struct{}{}
		}
		for k := range newMap {
			keys[k] = struct{}{}
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			if len(*out) >= limit {
				return
			}
			ov, okO := oldMap[k]
			nv, okN := newMap[k]
			switch {
			case !okO:
				*out = append(*out, KVItem{Op: "add", Key: keyName(k), Value: compactJSON(nv)})
			case !okN:
				*out = append(*out, KVItem{Op: "del", Key: keyName(k), OldValue: compactJSON(ov)})
			default:
				diffJSONValues(keyName(k), ov, nv, out, limit)
			}
		}
		return
	}

	oldArr, oldIsArr := oldV.([]any)
	newArr, newIsArr := newV.([]any)
	if oldIsArr && newIsArr {
		maxLen := len(oldArr)
		if len(newArr) > maxLen {
			maxLen = len(newArr)
		}
		for i := 0; i < maxLen && len(*out) < limit; i++ {
			k := fmt.Sprintf("%s[%d]", prefix, i)
			switch {
			case i >= len(oldArr):
				*out = append(*out, KVItem{Op: "add", Key: k, Value: compactJSON(newArr[i])})
			case i >= len(newArr):
				*out = append(*out, KVItem{Op: "del", Key: k, OldValue: compactJSON(oldArr[i])})
			default:
				diffJSONValues(k, oldArr[i], newArr[i], out, limit)
			}
		}
		return
	}

	k := prefix
	if k == "" {
		k = "$"
	}
	switch {
	case oldV == nil && newV != nil:
		*out = append(*out, KVItem{Op: "add", Key: k, Value: compactJSON(newV)})
	case oldV != nil && newV == nil:
		*out = append(*out, KVItem{Op: "del", Key: k, OldValue: compactJSON(oldV)})
	default:
		*out = append(*out, KVItem{Op: "mod", Key: k, OldValue: compactJSON(oldV), Value: compactJSON(newV)})
	}
}

func compactJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	s := string(b)
	if len(s) > 120 {
		return s[:117] + "..."
	}
	return strings.Trim(s, "\r\n")
}
