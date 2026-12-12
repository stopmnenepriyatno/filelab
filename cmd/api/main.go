// Command api is the browser-facing half of FileLab: it accepts uploads,
// turns them into queued jobs and serves status plus results. It shares
// the SQLite file with the worker but never claims or processes anything,
// which is exactly why restarting this process cannot interrupt a running
// mix — no mix ever runs inside it.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"filelab/internal/httpapi"
	"filelab/internal/storage"
)

// version is stamped in releases with -ldflags "-X main.version=...";
// plain development builds report "dev".
var version = "dev"

func main() {
	var (
		addr       = flag.String("addr", ":8080", "HTTP listen address (Caddy proxies to it)")
		dbPath     = flag.String("db", "filelab.db", "SQLite database shared with the worker")
		uploadDir  = flag.String("upload-dir", "data/uploads", "root for uploaded job inputs")
		shutdownAt = flag.Duration("shutdown-timeout", 10*time.Second,
			"grace window for in-flight requests on SIGINT/SIGTERM")
	)
	flag.Parse()

	logger := log.New(os.Stderr, "api ", log.LstdFlags|log.Lmsgprefix)

	store, err := storage.Open(*dbPath)
	if err != nil {
		logger.Printf("open database: %v", err)
		os.Exit(1)
	}

	// Best effort, and lease-based: only jobs whose worker stopped renewing
	// (expired lease) are marked interrupted, so a live worker's running
	// jobs survive this restart untouched — the database row is owned by
	// the worker, not by this process.
	recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer recoverCancel()
	if ids, err := store.ExpireInterrupted(recoverCtx); err != nil {
		logger.Printf("startup recovery skipped: %v", err)
	} else if len(ids) > 0 {
		logger.Printf("startup recovery: %d interrupted job(s)", len(ids))
	}

	if err := os.MkdirAll(*uploadDir, 0o755); err != nil {
		logger.Printf("create upload dir: %v", err)
		os.Exit(1)
	}
	absUpload, err := filepath.Abs(*uploadDir)
	if err != nil {
		logger.Printf("resolve upload dir: %v", err)
		os.Exit(1)
	}

	api, err := httpapi.New(httpapi.Config{
		Store:      store,
		UploadRoot: absUpload,
		Version:    version,
		Log:        logger,
	})
	if err != nil {
		logger.Printf("configure api: %v", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:    *addr,
		Handler: api.Handler(),
		// A 50 MiB upload on a slow line is a long-running single request:
		// the read timeout bounds the whole body, generously.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	// Shutdown closes the store only after the last in-flight request.
	srv.RegisterOnShutdown(func() {
		if err := store.Close(); err != nil {
			logger.Printf("close store: %v", err)
		}
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		logger.Printf("api pid=%d listening on %s (db=%s uploads=%s version=%s)",
			os.Getpid(), *addr, *dbPath, absUpload, version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		logger.Printf("listen failed: %v", err)
		os.Exit(1) // store was never handed to the shutdown hook
	case <-ctx.Done():
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), *shutdownAt)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Printf("shutdown: %v", err)
	}
	logger.Printf("api stopped")
}
