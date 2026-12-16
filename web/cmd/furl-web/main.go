// Command furl-web serves furl.sh (landing page, docs, /install.sh, and /healthz)
// from a single zero-CGo Go binary.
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
	"strings"
	"syscall"
	"time"

	furlweb "github.com/lobsterco/furl/web"
	"github.com/lobsterco/furl/web/internal/server"
	"github.com/lobsterco/furl/web/internal/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Dedicated subcommand: `furl-web migrate [--database-url ...]`
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		mfs := flag.NewFlagSet("migrate", flag.ExitOnError)
		dbURL := mfs.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL")
		_ = mfs.Parse(os.Args[2:])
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

	defaultAddr := defaultListenAddr()
	addr := flag.String("addr", defaultAddr, "HTTP listen address")
	dbURL := flag.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL (empty uses in-memory dev store)")
	latest := flag.String("latest-release", envOr("FURL_LATEST_RELEASE", "v0.5.0"), "latest furl CLI release tag for /install.sh")
	flag.Parse()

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
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	tlsCert := strings.TrimSpace(os.Getenv("FURL_TLS_CERT"))
	tlsKey := strings.TrimSpace(os.Getenv("FURL_TLS_KEY"))
	log.Printf("furl.sh listening on %s (backend=%s, tls=%v)", server.DisplayURL(*addr), st.Backend(), tlsCert != "" && tlsKey != "")
	var listenErr error
	if tlsCert != "" && tlsKey != "" {
		listenErr = httpSrv.ListenAndServeTLS(tlsCert, tlsKey)
	} else {
		listenErr = httpSrv.ListenAndServe()
	}
	if listenErr != nil && listenErr != http.ErrServerClosed {
		log.Fatalf("listen: %v", listenErr)
	}
	<-shutDone
}

func defaultListenAddr() string {
	if addr := strings.TrimSpace(os.Getenv("PORT_ADDR")); addr != "" {
		return addr
	}
	if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
		return ":" + strings.TrimPrefix(port, ":")
	}
	return ":8080"
}

func envOr(k, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return fallback
}
