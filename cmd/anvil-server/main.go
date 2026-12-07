package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ianmarmour/anvil/internal/scaleapi"
	"github.com/ianmarmour/anvil/internal/store"
	"github.com/ianmarmour/anvil/internal/web"
)

func main() {
	listenAddr := flag.String("listen", envOr("ANVIL_LISTEN", ":8080"), "Primary HTTP listen address (Web UI, REST API, Apple Health, and Scale API)")
	scaleListenAddr := flag.String("scale-listen", envOr("ANVIL_SCALE_LISTEN", ""), "Optional dedicated scale-only HTTP listen address (e.g. :80)")
	dbPath := flag.String("db", envOr("ANVIL_DB", "/data/anvil.db"), "Path to SQLite database file")
	adminPass := flag.String("admin-password", os.Getenv("ANVIL_ADMIN_PASSWORD"), "Optional initial admin password (sets password if unconfigured)")
	syncPass := flag.String("sync-password", os.Getenv("ANVIL_SYNC_PASSWORD"), "Optional separate Sync/Apple Health API password")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		logger.Error("open store failed", "path", *dbPath, "err", err)
		os.Exit(1)
	}
	defer st.Close()

	if *adminPass != "" {
		configured, err := st.AdminConfigured(ctx)
		if err != nil {
			logger.Error("check admin status failed", "err", err)
			os.Exit(1)
		}
		if !configured {
			if err := st.SetAdminPassword(ctx, *adminPass); err != nil {
				logger.Error("bootstrap admin password failed", "err", err)
				os.Exit(1)
			}
			logger.Info("bootstrapped admin password from configuration")
		}
	}
	if *syncPass != "" {
		if err := st.SetSyncPassword(ctx, *syncPass); err != nil {
			logger.Error("configure sync password failed", "err", err)
			os.Exit(1)
		}
	}

	scaleHandler := scaleapi.New(st, logger)
	webHandler := web.New(st, logger)

	combined := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scaleapi.Handles(r) {
			scaleHandler.ServeHTTP(w, r)
			return
		}
		webHandler.ServeHTTP(w, r)
	})

	servers := []*http.Server{
		{
			Addr:              *listenAddr,
			Handler:           combined,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       120 * time.Second,
		},
	}

	if *scaleListenAddr != "" && *scaleListenAddr != *listenAddr {
		servers = append(servers, &http.Server{
			Addr:              *scaleListenAddr,
			Handler:           scaleHandler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       120 * time.Second,
		})
	}

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func(s *http.Server) {
			logger.Info("listening", "addr", s.Addr)
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(srv)
	}

	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-errCh:
		logger.Error("server error", "err", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shutdownCtx)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
