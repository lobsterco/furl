// Command furl-web serves furl.sh (landing page, docs, HTMX plugin discovery
// registry, JSON API, and /install.sh) from a single zero-CGo Go binary.
package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	furlweb "github.com/lobsterco/furl/web"
	"github.com/lobsterco/furl/web/internal/server"
	"github.com/lobsterco/furl/web/internal/store"
)

func main() {
	addr := flag.String("addr", envOr("PORT_ADDR", ":8080"), "HTTP listen address")
	if port := os.Getenv("PORT"); port != "" && *addr == ":8080" {
		*addr = ":" + port
	}
	dbURL := flag.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL (empty uses in-memory dev store)")
	latest := flag.String("latest-release", envOr("FURL_LATEST_RELEASE", "v0.1.0"), "latest furl CLI release tag for /install.sh")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Optional subcommand: `furl-web migrate` runs embedded goose migrations and exits.
	if flag.NArg() > 0 && flag.Arg(0) == "migrate" {
		if *dbURL == "" {
			log.Fatal("furl-web migrate requires DATABASE_URL or --database-url")
		}
		ps, err := store.NewPostgresStore(ctx, *dbURL)
		if err != nil {
			log.Fatalf("migrate failed: %v", err)
		}
		ps.Close()
		fmt.Println("migrations applied cleanly")
		return
	}

	var (
		st  store.PluginStore
		err error
	)
	if *dbURL != "" {
		st, err = store.NewPostgresStore(ctx, *dbURL)
		if err != nil {
			log.Fatalf("postgres init: %v", err)
		}
		log.Printf("furl-web: connected to PostgreSQL (migrations + seed verified)")
	} else {
		st = store.NewMemoryStore()
		log.Printf("furl-web: DATABASE_URL unset; running with in-memory dev store")
	}
	defer st.Close()

	staticSub, err := fs.Sub(furlweb.StaticFS, "static")
	if err != nil {
		log.Fatalf("static fs: %v", err)
	}
	srv, err := server.New(st, furlweb.TemplatesFS, staticSub, *latest)
	if err != nil {
		log.Fatalf("server init: %v", err)
	}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	log.Printf("furl.sh listening on http://localhost%s (backend=%s)", *addr, st.Backend())
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
}

func envOr(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}
