package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Tanay3183/Rootsight/backend/internal/database"
	"github.com/Tanay3183/Rootsight/backend/internal/httpx"
	"github.com/Tanay3183/Rootsight/backend/internal/ingest"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := database.Connect(ctx, database.DSNFromEnv())
	if err != nil {
		logger.Error("failed to connect to postgres", "error", err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	cfg := ingest.Config{
		CollectorURL: envOr("OTEL_COLLECTOR_OTLP_HTTP_URL", "http://otel-collector:4318"),
		Pepper:       os.Getenv("API_KEY_PEPPER"),
		MaxBodyBytes: int64(envInt("INGEST_MAX_BODY_BYTES", 2<<20)),
		RatePerMin:   envInt("INGEST_RATE_LIMIT_PER_MIN", 600),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		pctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(pctx); err != nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	ingest.NewGateway(ingest.NewPostgresKeyStore(pool), cfg).RegisterRoutes(mux)

	port := envOr("INGEST_HTTP_PORT", "4318")
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("rootsight ingest gateway started", "port", port, "collector", cfg.CollectorURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		logger.Error("ingest server error", "error", err.Error())
		os.Exit(1)
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return fallback
}
