// Package seed provides modular, idempotent development data seeds for
// furl-hub so engineers can spin up rich multi-format pull requests, cross-PR
// reference graphs, branch protection matrices, large directory trees, and
// 3-way merge edge cases on demand.
//
// Boundary contract (docs/07-hub-and-store-boundary.md): RepoBuilder writes
// genuine furl packs, indexes, Prolly manifests, snapshots, and refs using
// internal/chunk and internal/manifest so every seeded repository is 100%
// compatible with both Hub web features and `furl clone`/`furl pull`.
package seed

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

// DefaultDevPassword is the shared local dev password assigned to newly seeded
// demo accounts (taylor, alice, bob, carol, ci-bot). Existing accounts are
// never overwritten.
const DefaultDevPassword = "changeme123"

// Seed defines one named, self-contained development scenario.
type Seed struct {
	Name    string
	Summary string
	Details string
	Tags    []string
	Run     func(ctx context.Context, env *Env) (*Result, error)
}

// Env holds the live Postgres control plane and managed blob store targeted by
// a seeding run.
type Env struct {
	DB           *db.Store
	ManagedStore store.Store
	BaseURL      string
	// PrimaryAdminHandle defaults to "taylor" (matching scripts/dev.sh).
	PrimaryAdminHandle string
	// Now anchors deterministic commit timestamps (defaults to time.Now().UTC()).
	Now time.Time
}

// SeededUser summarizes one user ensured during a seed run.
type SeededUser struct {
	Handle      string
	Email       string
	DisplayName string
	Password    string
	Created     bool
	IsAdmin     bool
}

// SeededPR summarizes one pull request created by a seed.
type SeededPR struct {
	Owner   string
	Repo    string
	Number  int
	Title   string
	State   string
	Head    string
	Base    string
	Summary string
}

// SeededRepo summarizes one repository recreated by a seed.
type SeededRepo struct {
	Owner       string
	Name        string
	Description string
	Visibility  string
	Branches    []string
	PRs         []SeededPR
}

// Result summarizes everything created by one or more seeds.
type Result struct {
	Seeds []string
	Users []SeededUser
	Repos []SeededRepo
}

var registry = map[string]Seed{}

// Register adds a seed to the global registry. Panics on duplicate names so
// accidental collisions are caught at startup.
func Register(s Seed) {
	name := strings.TrimSpace(s.Name)
	if name == "" || s.Run == nil {
		panic("seed: invalid seed registration")
	}
	if _, dup := registry[name]; dup {
		panic("seed: duplicate seed name " + name)
	}
	s.Name = name
	registry[name] = s
}

// List returns all registered seeds sorted by Name.
func List() []Seed {
	out := make([]Seed, 0, len(registry))
	for _, s := range registry {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Lookup finds a registered seed by exact name.
func Lookup(name string) (Seed, bool) {
	s, ok := registry[strings.TrimSpace(name)]
	return s, ok
}

// Run executes one or more named seeds (or every registered seed when "all" is
// requested) sequentially, returning a combined summary of created users,
// repositories, branches, and pull requests.
func Run(ctx context.Context, env *Env, names []string) (*Result, error) {
	if env == nil || env.DB == nil || env.ManagedStore == nil {
		return nil, fmt.Errorf("seed: DB and ManagedStore are required")
	}
	if env.PrimaryAdminHandle == "" {
		env.PrimaryAdminHandle = "taylor"
	}
	if env.Now.IsZero() {
		env.Now = time.Now().UTC()
	}

	var queue []Seed
	seen := map[string]bool{}
	for _, raw := range names {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if name == "all" {
				for _, s := range List() {
					if !seen[s.Name] {
						seen[s.Name] = true
						queue = append(queue, s)
					}
				}
				continue
			}
			s, ok := Lookup(name)
			if !ok {
				return nil, fmt.Errorf("seed: unknown seed %q (run `furl-hub seed list` to see available seeds)", name)
			}
			if !seen[s.Name] {
				seen[s.Name] = true
				queue = append(queue, s)
			}
		}
	}
	if len(queue) == 0 {
		return nil, fmt.Errorf("seed: specify at least one seed name or \"all\"")
	}

	combined := &Result{}
	seenUsers := map[string]bool{}
	for _, s := range queue {
		res, err := s.Run(ctx, env)
		if err != nil {
			return nil, fmt.Errorf("seed %q: %w", s.Name, err)
		}
		combined.Seeds = append(combined.Seeds, s.Name)
		if res != nil {
			for _, u := range res.Users {
				if !seenUsers[u.Handle] {
					seenUsers[u.Handle] = true
					combined.Users = append(combined.Users, u)
				}
			}
			combined.Repos = append(combined.Repos, res.Repos...)
		}
	}
	return combined, nil
}
