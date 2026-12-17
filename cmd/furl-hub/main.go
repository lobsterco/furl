// Command furl-hub runs the hub.furl.sh control plane, auth server,
// direct-to-blob Remote Protocol API, and web UI.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
	"github.com/lobsterco/furl/internal/store"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			if err := runMigrate(); err != nil {
				log.Fatalf("furl-hub migrate: %v", err)
			}
			return
		case "invite":
			if err := runInvite(os.Args[2:]); err != nil {
				log.Fatalf("furl-hub invite: %v", err)
			}
			return
		case "seed":
			if err := runSeed(os.Args[2:]); err != nil {
				log.Fatalf("furl-hub seed: %v", err)
			}
			return
		case "help", "--help", "-h":
			usage()
			return
		}
	}
	if err := runServe(); err != nil {
		log.Fatalf("furl-hub: %v", err)
	}
}

func usage() {
	fmt.Print(`furl-hub — object-storage-native VCS Hub server

usage:
  furl-hub                         start the HTTP server (PORT, DATABASE_URL, HUB_STORAGE_URI)
  furl-hub migrate                 apply Postgres schema migrations and exit
  furl-hub invite create [flags]   generate an invite code from the CLI
  furl-hub seed list               list available dev data seeds
  furl-hub seed [run] <name...|all> load one or more idempotent dev seeds (recreates each seed's repos)

environment:
  PORT                      HTTP listen port (default: 8080)
  DATABASE_URL              Postgres connection URL (required)
  HUB_STORAGE_URI           managed blob root: r2://bucket, s3://bucket, gs://bucket, or file:///dir
  HUB_STORAGE_ENDPOINT      optional S3/R2 endpoint override (e.g. http://127.0.0.1:9000)
  HUB_STORAGE_PATH_STYLE    "true" for path-style S3 endpoints (RustFS/MinIO)
  HUB_BASE_URL              canonical external URL (e.g. https://hub.furl.sh or https://furl.dev)
  HUB_TLS_CERT              optional TLS certificate PEM path for native HTTPS
  HUB_TLS_KEY               optional TLS private key PEM path for native HTTPS
  HUB_SECRET_KEY            HMAC signing secret (32+ chars recommended in prod)
  HUB_INVITE_ONLY           require invite codes to register (default: true)
  HUB_PRIVATE_ALPHA         require sign-in on all web pages (default: false)
  HUB_ADMIN_EMAILS          comma-separated bootstrap admin emails (first signup + verified GitHub OAuth / verified email)
  HUB_RESEND_API_KEY        optional Resend API key for transactional email (defaults to local log mailer)
  HUB_EMAIL_FROM            sender address for Resend emails (default: "furl Hub <noreply@furl.sh>")
  HUB_REQUIRE_VERIFIED_EMAIL require email verification before login (defaults to true when HUB_RESEND_API_KEY is set)
  HUB_GITHUB_CLIENT_ID      optional GitHub OAuth app client ID
  HUB_GITHUB_CLIENT_SECRET  optional GitHub OAuth app client secret
  HUB_SLACK_CLIENT_ID       optional Slack OAuth app client ID (1-click Add to Slack)
  HUB_SLACK_CLIENT_SECRET   optional Slack OAuth app client secret
  HUB_ADMIN_HANDLE          optional initial admin handle (bootstrapped when users table is empty)
  HUB_ADMIN_EMAIL           optional initial admin email
  HUB_ADMIN_PASSWORD        optional initial admin password (min 8 chars)
  HUB_AUTO_MIGRATE          "true" runs schema migrations on server startup (default: false; run 'furl-hub migrate' pre-deploy)
  HUB_LOG_FORMAT            "json" forces structured JSON logs (auto-enabled on Cloud Run)
`)
}

func runMigrate() error {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pg, err := db.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	pg.Close()
	fmt.Println("migrations applied")
	return nil
}

func runInvite(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return fmt.Errorf("usage: furl-hub invite create [--uses N] [--note text]")
	}
	fs := flag.NewFlagSet("invite create", flag.ExitOnError)
	uses := fs.Int("uses", 1, "maximum number of registrations for this invite")
	note := fs.String("note", "", "optional label/note")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pg, err := db.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer pg.Close()
	inv, err := pg.CreateInvite(ctx, db.Invite{
		Note:    *note,
		MaxUses: *uses,
	})
	if err != nil {
		return err
	}
	base := strings.TrimRight(os.Getenv("HUB_BASE_URL"), "/")
	if base != "" {
		fmt.Printf("%s\n%s/invite/%s\n", inv.Code, base, inv.Code)
	} else {
		fmt.Println(inv.Code)
	}
	return nil
}

func runSeed(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(`usage:
  furl-hub seed list
  furl-hub seed [run] <name...> [flags]
  furl-hub seed [run] all [flags]

flags:
  --base-url URL     base Hub URL for printed links (default: HUB_BASE_URL or https://hub.furl.dev)
  --admin HANDLE     primary owner/admin handle (default: HUB_ADMIN_HANDLE or taylor)
  --allow-remote     allow seeding non-local DATABASE_URL / HUB_BASE_URL targets

Run "furl-hub seed list" to inspect all registered dev scenarios.
`)
		return nil
	}

	if args[0] == "list" || args[0] == "ls" {
		seeds := seed.List()
		maxW := 0
		for _, s := range seeds {
			if len(s.Name) > maxW {
				maxW = len(s.Name)
			}
		}
		fmt.Println("Available furl-hub dev seeds:")
		for _, s := range seeds {
			tags := ""
			if len(s.Tags) > 0 {
				tags = " [" + strings.Join(s.Tags, ", ") + "]"
			}
			fmt.Printf("  %-*s  %s%s\n", maxW, s.Name, s.Summary, tags)
		}
		fmt.Println("\nRun one or more seeds with: just seed <name...>  (or `just seed all`)")
		return nil
	}

	if args[0] == "run" {
		args = args[1:]
	}

	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	defaultBase := strings.TrimRight(os.Getenv("HUB_BASE_URL"), "/")
	if defaultBase == "" {
		defaultBase = "https://hub.furl.dev"
	}
	defaultAdmin := strings.TrimSpace(os.Getenv("HUB_ADMIN_HANDLE"))
	if defaultAdmin == "" {
		defaultAdmin = "taylor"
	}
	baseURL := fs.String("base-url", defaultBase, "Hub base URL for printed links")
	adminHandle := fs.String("admin", defaultAdmin, "primary owner/admin handle")
	allowRemote := fs.Bool("allow-remote", false, "allow running dev seeds against non-local Postgres or Hub hosts")

	// Support flags either before or after seed names.
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && (a == "--base-url" || a == "-base-url" || a == "--admin" || a == "-admin") && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else {
			posArgs = append(posArgs, a)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	posArgs = append(posArgs, fs.Args()...)
	if len(posArgs) == 0 {
		return fmt.Errorf("specify at least one seed name or \"all\" (run `furl-hub seed list`)")
	}

	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		return fmt.Errorf("DATABASE_URL is required (try `./scripts/seed.sh %s` for local dev defaults)", strings.Join(posArgs, " "))
	}
	if !*allowRemote {
		if err := verifyLocalSeedTarget(
			dbURL,
			*baseURL,
			os.Getenv("HUB_STORAGE_URI"),
			os.Getenv("HUB_STORAGE_ENDPOINT"),
			os.Getenv("K_SERVICE"),
		); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pg, err := db.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pg.Close()

	managedStore, err := openManagedStore(ctx)
	if err != nil {
		return err
	}

	started := time.Now()
	res, err := seed.Run(ctx, &seed.Env{
		DB:                 pg,
		ManagedStore:       managedStore,
		BaseURL:            strings.TrimRight(*baseURL, "/"),
		PrimaryAdminHandle: *adminHandle,
	}, posArgs)
	if err != nil {
		return err
	}

	base := strings.TrimRight(*baseURL, "/")
	fmt.Printf("\nSeeded %d scenario(s) in %s: %s\n", len(res.Seeds), time.Since(started).Round(time.Millisecond), strings.Join(res.Seeds, ", "))
	fmt.Println("\nDev Personas (default password for newly created users: " + seed.DefaultDevPassword + "):")
	for _, u := range res.Users {
		role := "member"
		if u.IsAdmin {
			role = "admin"
		}
		status := "reused"
		if u.Created {
			status = "created"
		}
		fmt.Printf("  @%-10s %-24s (%s, %s)\n", u.Handle, u.Email, role, status)
	}
	fmt.Println("\nRepositories & Pull Requests:")
	for _, rp := range res.Repos {
		fmt.Printf("\n  %s/%s (%s) — %s/%s/%s\n", rp.Owner, rp.Name, rp.Visibility, base, rp.Owner, rp.Name)
		fmt.Printf("    branches: %s\n", strings.Join(rp.Branches, ", "))
		for _, pr := range rp.PRs {
			note := ""
			if pr.Summary != "" {
				note = "  [" + pr.Summary + "]"
			}
			fmt.Printf("    PR #%-2d (%-6s) %s/%s/%s/pull/%d  — %s%s\n",
				pr.Number, pr.State, base, pr.Owner, pr.Repo, pr.Number, pr.Title, note)
		}
	}
	fmt.Println()
	return nil
}

func isAllowedLocalHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	switch h {
	case "localhost", "127.0.0.1", "::1", "postgres", "rustfs", "minio":
		return true
	default:
		return false
	}
}

func verifyLocalSeedTarget(dbURL, baseURL, storageURI, storageEndpoint, kService string) error {
	if strings.TrimSpace(kService) != "" {
		return fmt.Errorf("refusing to seed inside Cloud Run service %q (pass --allow-remote to override)", kService)
	}
	pgCfg, err := pgxpool.ParseConfig(strings.TrimSpace(dbURL))
	if err != nil {
		return fmt.Errorf("refusing to seed unparseable DATABASE_URL (pass --allow-remote to override): %w", err)
	}
	if !isAllowedLocalHost(pgCfg.ConnConfig.Host) {
		return fmt.Errorf("refusing to seed non-local DATABASE_URL host %q (pass --allow-remote to override)", pgCfg.ConnConfig.Host)
	}
	for _, fb := range pgCfg.ConnConfig.Fallbacks {
		if !isAllowedLocalHost(fb.Host) {
			return fmt.Errorf("refusing to seed non-local DATABASE_URL fallback host %q (pass --allow-remote to override)", fb.Host)
		}
	}

	rawBase := strings.TrimSpace(baseURL)
	if rawBase != "" {
		u, err := url.Parse(rawBase)
		if err != nil || u.Scheme == "" || u.Hostname() == "" {
			return fmt.Errorf("refusing to seed malformed HUB_BASE_URL %q (pass --allow-remote to override)", rawBase)
		}
		host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if host == "furl.sh" || strings.HasSuffix(host, ".furl.sh") {
			return fmt.Errorf("refusing to seed production host %q (pass --allow-remote to override)", host)
		}
	}

	uri := strings.TrimSpace(storageURI)
	if strings.HasPrefix(uri, "s3://") || strings.HasPrefix(uri, "r2://") || strings.HasPrefix(uri, "gs://") {
		ep := strings.TrimSpace(storageEndpoint)
		if ep == "" {
			return fmt.Errorf("refusing to seed cloud storage URI %q without a local HUB_STORAGE_ENDPOINT (pass --allow-remote to override)", uri)
		}
		eu, err := url.Parse(ep)
		if err != nil || !isAllowedLocalHost(eu.Hostname()) {
			return fmt.Errorf("refusing to seed non-local HUB_STORAGE_ENDPOINT %q (pass --allow-remote to override)", ep)
		}
	}
	return nil
}

func openManagedStore(ctx context.Context) (store.Store, error) {
	uri := strings.TrimSpace(os.Getenv("HUB_STORAGE_URI"))
	endpoint := strings.TrimSpace(os.Getenv("HUB_STORAGE_ENDPOINT"))
	pathStyle, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("HUB_STORAGE_PATH_STYLE")))
	if uri == "" {
		return nil, fmt.Errorf("HUB_STORAGE_URI is required (e.g. r2://bucket, s3://bucket, or file:///tmp/furl-hub)")
	}
	switch {
	case strings.HasPrefix(uri, "r2://"):
		st, err := store.NewR2(ctx, uri, endpoint)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "s3://"):
		st, err := store.NewS3(ctx, uri, endpoint, pathStyle)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "gs://"):
		st, err := store.NewGCS(ctx, uri, endpoint)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "file://"):
		return store.NewLocalFS(strings.TrimPrefix(uri, "file://"))
	default:
		return store.NewLocalFS(uri)
	}
}

func cloudSeverity(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return "ERROR"
	case level >= slog.LevelWarn:
		return "WARNING"
	case level >= slog.LevelInfo:
		return "INFO"
	default:
		return "DEBUG"
	}
}

func buildLogger() *slog.Logger {
	format := strings.ToLower(strings.TrimSpace(os.Getenv("HUB_LOG_FORMAT")))
	useJSON := strings.TrimSpace(os.Getenv("K_SERVICE")) != "" || format == "json"
	opts := &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.LevelKey:
				if lvl, ok := a.Value.Any().(slog.Level); ok {
					return slog.String("severity", cloudSeverity(lvl))
				}
			case slog.MessageKey:
				return slog.String("message", a.Value.String())
			}
			return a
		},
	}
	var h slog.Handler
	if useJSON {
		h = slog.NewJSONHandler(os.Stdout, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	return slog.New(h)
}

func envBool(key string, def bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return def
	}
	return b
}

func runServe() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger := buildLogger()
	slog.SetDefault(logger)

	var pg *db.Store
	var err error
	if envBool("HUB_AUTO_MIGRATE", false) {
		pg, err = db.Open(ctx, os.Getenv("DATABASE_URL"))
		if err != nil {
			return err
		}
	} else {
		pg, err = db.Connect(ctx, os.Getenv("DATABASE_URL"))
		if err != nil {
			return err
		}
		if err := pg.CheckSchema(ctx); err != nil {
			pg.Close()
			return err
		}
	}
	defer pg.Close()

	managedStore, err := openManagedStore(ctx)
	if err != nil {
		return err
	}

	var adminEmails []string
	for _, em := range strings.Split(os.Getenv("HUB_ADMIN_EMAILS"), ",") {
		if trimmed := strings.TrimSpace(em); trimmed != "" {
			adminEmails = append(adminEmails, trimmed)
		}
	}

	var mailer hub.Mailer = hub.LogMailer{}
	resendKey := strings.TrimSpace(os.Getenv("HUB_RESEND_API_KEY"))
	if resendKey != "" {
		mailer = hub.NewResendMailer(resendKey, strings.TrimSpace(os.Getenv("HUB_EMAIL_FROM")))
	}
	requireVerified := envBool("HUB_REQUIRE_VERIFIED_EMAIL", resendKey != "")

	srv, err := hub.New(hub.Config{
		DB:                   pg,
		ManagedStore:         managedStore,
		Logger:               logger,
		BaseURL:              strings.TrimSpace(os.Getenv("HUB_BASE_URL")),
		SecretKey:            []byte(os.Getenv("HUB_SECRET_KEY")),
		InviteOnly:           envBool("HUB_INVITE_ONLY", true),
		PrivateAlpha:         envBool("HUB_PRIVATE_ALPHA", false),
		RequireVerifiedEmail: requireVerified,
		AdminEmails:          adminEmails,
		Mailer:               mailer,
		GitHubClientID:       strings.TrimSpace(os.Getenv("HUB_GITHUB_CLIENT_ID")),
		GitHubClientSecret:   strings.TrimSpace(os.Getenv("HUB_GITHUB_CLIENT_SECRET")),
		SlackClientID:        strings.TrimSpace(os.Getenv("HUB_SLACK_CLIENT_ID")),
		SlackClientSecret:    strings.TrimSpace(os.Getenv("HUB_SLACK_CLIENT_SECRET")),
		DevAuth:              envBool("HUB_DEV_AUTH", false),
		EnableDuckDB:         envBool("HUB_ENABLE_DUCKDB", false),
	})
	if err != nil {
		return err
	}

	if created, err := srv.EnsureBootstrapAdmin(ctx,
		os.Getenv("HUB_ADMIN_HANDLE"),
		os.Getenv("HUB_ADMIN_EMAIL"),
		os.Getenv("HUB_ADMIN_PASSWORD"),
	); err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	} else if created {
		logger.Info("furl-hub: bootstrapped initial admin", "handle", os.Getenv("HUB_ADMIN_HANDLE"))
	}

	var reaperDone <-chan struct{}
	if purger, ok := any(pg).(hub.ExpiredRecordPurger); ok {
		reaperDone = hub.StartReaper(ctx, purger, hub.DefaultReaperInterval, logger)
	}
	waitReaper := func() {
		if reaperDone == nil {
			return
		}
		select {
		case <-reaperDone:
		case <-time.After(5 * time.Second):
			logger.Warn("reaper: timed out waiting for background loop to stop")
		}
	}

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	tlsCert := strings.TrimSpace(os.Getenv("HUB_TLS_CERT"))
	tlsKey := strings.TrimSpace(os.Getenv("HUB_TLS_KEY"))
	httpSrv := &http.Server{
		Addr:              ":" + port,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		displayURL := strings.TrimSpace(os.Getenv("HUB_BASE_URL"))
		if displayURL == "" {
			scheme := "http"
			if tlsCert != "" && tlsKey != "" {
				scheme = "https"
			}
			displayURL = fmt.Sprintf("%s://127.0.0.1:%s", scheme, port)
		}
		logger.Info("furl-hub listening",
			"port", port,
			"url", displayURL,
			"tls", tlsCert != "" && tlsKey != "",
			"invite_only", envBool("HUB_INVITE_ONLY", true),
			"private_alpha", envBool("HUB_PRIVATE_ALPHA", false))
		var err error
		if tlsCert != "" && tlsKey != "" {
			err = httpSrv.ListenAndServeTLS(tlsCert, tlsKey)
		} else {
			err = httpSrv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdownErr := httpSrv.Shutdown(shutCtx)
		waitReaper()
		return shutdownErr
	case err := <-errCh:
		stop()
		waitReaper()
		return err
	}
}
