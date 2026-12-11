package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/lobsterco/furl/web/internal/store/sqlcdb"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// PostgresStore persists the plugin registry in PostgreSQL using goose
// migrations and sqlc-generated pgx/v5 queries.
type PostgresStore struct {
	pool *pgxpool.Pool
	q    *sqlcdb.Queries
}

// NewPostgresStore connects to databaseURL, applies embedded goose migrations,
// and idempotently seeds the built-in & starter catalog.
func NewPostgresStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("store: connect postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping postgres: %w", err)
	}
	ps := &PostgresStore{
		pool: pool,
		q:    sqlcdb.New(pool),
	}
	if err := ps.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := ps.seed(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return ps, nil
}

func (p *PostgresStore) Backend() string { return "postgres" }
func (p *PostgresStore) Close()          { p.pool.Close() }
func (p *PostgresStore) Ping(ctx context.Context) error {
	return p.pool.Ping(ctx)
}

// migrationLockID is a fixed Postgres advisory lock key serializing concurrent
// startup migrations across multiple replicas.
const migrationLockID int64 = 738492014417

// Migrate applies all pending goose SQL migrations embedded in migrations/.
func (p *PostgresStore) Migrate(ctx context.Context) error {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("store: migrations subfs: %w", err)
	}
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("store: acquire migration conn: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockID); err != nil {
		return fmt.Errorf("store: acquire migration advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", migrationLockID)
	}()

	sqlDB := stdlib.OpenDBFromPool(p.pool)
	defer func() { _ = sqlDB.Close() }()

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, sub)
	if err != nil {
		return fmt.Errorf("store: goose provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("store: goose up: %w", err)
	}
	return nil
}

func (p *PostgresStore) seed(ctx context.Context) error {
	for _, pl := range SeedPlugins() {
		if err := p.q.SeedPlugin(ctx, sqlcdb.SeedPluginParams{
			Slug:         pl.Slug,
			Name:         pl.Name,
			Summary:      pl.Summary,
			Description:  pl.Description,
			Author:       pl.Author,
			RepoUrl:      pl.RepoURL,
			HomepageUrl:  pl.HomepageURL,
			InstallCmd:   pl.InstallCmd,
			DiffToml:     pl.DiffTOML,
			SampleOutput: pl.SampleOutput,
			Category:     pl.Category,
			Extensions:   pl.Extensions,
			Tags:         pl.Tags,
			Version:      pl.Version,
			Builtin:      pl.Builtin,
			Verified:     pl.Verified,
			Featured:     pl.Featured,
			Downloads:    pl.Downloads,
			Stars:        int32(pl.Stars),
			CreatedAt:    pl.CreatedAt,
			UpdatedAt:    pl.UpdatedAt,
		}); err != nil {
			return fmt.Errorf("store: seed %s: %w", pl.Slug, err)
		}
	}
	return nil
}

func (p *PostgresStore) List(ctx context.Context, f ListFilter) ([]Plugin, error) {
	ext := strings.ToLower(strings.TrimSpace(f.Extension))
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	rows, err := p.q.ListPlugins(ctx, sqlcdb.ListPluginsParams{
		Category:  strings.ToLower(strings.TrimSpace(f.Category)),
		Origin:    strings.ToLower(strings.TrimSpace(f.Origin)),
		Extension: ext,
		Query:     strings.TrimSpace(f.Query),
		SortBy:    strings.ToLower(strings.TrimSpace(f.Sort)),
	})
	if err != nil {
		return nil, fmt.Errorf("store: list plugins: %w", err)
	}
	out := make([]Plugin, 0, len(rows))
	for _, r := range rows {
		out = append(out, Plugin{
			Slug:         r.Slug,
			Name:         r.Name,
			Summary:      r.Summary,
			Description:  r.Description,
			Author:       r.Author,
			RepoURL:      r.RepoUrl,
			HomepageURL:  r.HomepageUrl,
			InstallCmd:   r.InstallCmd,
			DiffTOML:     r.DiffToml,
			SampleOutput: r.SampleOutput,
			Category:     r.Category,
			Extensions:   r.Extensions,
			Tags:         r.Tags,
			Version:      r.Version,
			Builtin:      r.Builtin,
			Verified:     r.Verified,
			Featured:     r.Featured,
			Downloads:    r.Downloads,
			Stars:        int(r.Stars),
			CreatedAt:    r.CreatedAt,
			UpdatedAt:    r.UpdatedAt,
		})
	}
	return out, nil
}

func (p *PostgresStore) Get(ctx context.Context, slug string) (*Plugin, error) {
	r, err := p.q.GetPlugin(ctx, strings.ToLower(strings.TrimSpace(slug)))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get plugin %s: %w", slug, err)
	}
	return &Plugin{
		Slug:         r.Slug,
		Name:         r.Name,
		Summary:      r.Summary,
		Description:  r.Description,
		Author:       r.Author,
		RepoURL:      r.RepoUrl,
		HomepageURL:  r.HomepageUrl,
		InstallCmd:   r.InstallCmd,
		DiffTOML:     r.DiffToml,
		SampleOutput: r.SampleOutput,
		Category:     r.Category,
		Extensions:   r.Extensions,
		Tags:         r.Tags,
		Version:      r.Version,
		Builtin:      r.Builtin,
		Verified:     r.Verified,
		Featured:     r.Featured,
		Downloads:    r.Downloads,
		Stars:        int(r.Stars),
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.UpdatedAt,
	}, nil
}

func (p *PostgresStore) Create(ctx context.Context, pl Plugin) (*Plugin, error) {
	clean, err := NormalizeAndValidate(pl)
	if err != nil {
		return nil, err
	}
	if err := p.q.InsertPlugin(ctx, sqlcdb.InsertPluginParams{
		Slug:         clean.Slug,
		Name:         clean.Name,
		Summary:      clean.Summary,
		Description:  clean.Description,
		Author:       clean.Author,
		RepoUrl:      clean.RepoURL,
		HomepageUrl:  clean.HomepageURL,
		InstallCmd:   clean.InstallCmd,
		DiffToml:     clean.DiffTOML,
		SampleOutput: clean.SampleOutput,
		Category:     clean.Category,
		Extensions:   clean.Extensions,
		Tags:         clean.Tags,
		Version:      clean.Version,
		Builtin:      clean.Builtin,
		Verified:     clean.Verified,
		Featured:     clean.Featured,
		Downloads:    clean.Downloads,
		Stars:        int32(clean.Stars),
		CreatedAt:    clean.CreatedAt,
		UpdatedAt:    clean.UpdatedAt,
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrAlreadyExists
		}
		return nil, fmt.Errorf("store: insert plugin: %w", err)
	}
	return &clean, nil
}

func (p *PostgresStore) Delete(ctx context.Context, slug string) error {
	return p.q.DeletePlugin(ctx, strings.ToLower(strings.TrimSpace(slug)))
}
