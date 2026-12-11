package store

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// MemoryStore is a thread-safe in-memory PluginStore used for zero-setup local
// previews (when DATABASE_URL is unset) and fast unit tests.
type MemoryStore struct {
	mu      sync.RWMutex
	plugins map[string]Plugin
}

// NewMemoryStore creates an in-memory store preloaded with SeedPlugins().
func NewMemoryStore() *MemoryStore {
	ms := &MemoryStore{plugins: make(map[string]Plugin)}
	for _, p := range SeedPlugins() {
		ms.plugins[p.Slug] = p
	}
	return ms
}

func (m *MemoryStore) Backend() string { return "memory" }
func (m *MemoryStore) Close()          {}
func (m *MemoryStore) Ping(context.Context) error {
	return nil
}

func (m *MemoryStore) List(_ context.Context, f ListFilter) ([]Plugin, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	q := strings.ToLower(strings.TrimSpace(f.Query))
	cat := strings.ToLower(strings.TrimSpace(f.Category))
	origin := strings.ToLower(strings.TrimSpace(f.Origin))
	ext := strings.ToLower(strings.TrimSpace(f.Extension))
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}

	var out []Plugin
	for _, p := range m.plugins {
		if cat != "" && p.Category != cat {
			continue
		}
		switch origin {
		case "":
		case "builtin":
			if !p.Builtin {
				continue
			}
		case "community":
			if p.Builtin {
				continue
			}
		default:
			continue
		}
		if ext != "" && !hasExtension(p.Extensions, ext) {
			continue
		}
		if q != "" && !matchesQuery(p, q) {
			continue
		}
		out = append(out, p)
	}

	sortPlugins(out, f.Sort)
	return out, nil
}

func (m *MemoryStore) Get(_ context.Context, slug string) (*Plugin, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.plugins[strings.ToLower(strings.TrimSpace(slug))]
	if !ok {
		return nil, ErrNotFound
	}
	cp := p
	return &cp, nil
}

func (m *MemoryStore) Create(_ context.Context, p Plugin) (*Plugin, error) {
	clean, err := NormalizeAndValidate(p)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.plugins[clean.Slug]; exists {
		return nil, ErrAlreadyExists
	}
	m.plugins[clean.Slug] = clean
	cp := clean
	return &cp, nil
}

func (m *MemoryStore) Delete(_ context.Context, slug string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.plugins, strings.ToLower(strings.TrimSpace(slug)))
	return nil
}

func hasExtension(exts []string, want string) bool {
	for _, e := range exts {
		if strings.EqualFold(e, want) {
			return true
		}
	}
	return false
}

func matchesQuery(p Plugin, q string) bool {
	tokens := strings.Fields(q)
	haystack := strings.ToLower(strings.Join([]string{
		p.Slug,
		p.Name,
		p.Summary,
		p.Description,
		p.Author,
		p.Category,
		strings.Join(p.Extensions, " "),
		strings.Join(p.Tags, " "),
	}, " "))
	for _, tok := range tokens {
		if !strings.Contains(haystack, tok) {
			return false
		}
	}
	return true
}

func sortPlugins(list []Plugin, mode string) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "downloads":
		sort.Slice(list, func(i, j int) bool {
			if list[i].Downloads != list[j].Downloads {
				return list[i].Downloads > list[j].Downloads
			}
			return list[i].Slug < list[j].Slug
		})
	case "newest":
		sort.Slice(list, func(i, j int) bool {
			if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
				return list[i].CreatedAt.After(list[j].CreatedAt)
			}
			return list[i].Slug < list[j].Slug
		})
	default: // featured
		sort.Slice(list, func(i, j int) bool {
			if list[i].Featured != list[j].Featured {
				return list[i].Featured
			}
			if list[i].Builtin != list[j].Builtin {
				return list[i].Builtin
			}
			if list[i].Downloads != list[j].Downloads {
				return list[i].Downloads > list[j].Downloads
			}
			return list[i].Slug < list[j].Slug
		})
	}
}
