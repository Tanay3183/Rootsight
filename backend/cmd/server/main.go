package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Tanay3183/Rootsight/backend/internal/auth"
	"github.com/Tanay3183/Rootsight/backend/internal/database"
	"github.com/Tanay3183/Rootsight/backend/internal/httpx"
	"github.com/Tanay3183/Rootsight/backend/internal/projects"
	"github.com/Tanay3183/Rootsight/backend/internal/telemetry"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	jwtSecret := os.Getenv("JWT_SECRET")
	if len(jwtSecret) < 16 {
		logger.Error("JWT_SECRET must be set and at least 16 characters")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := database.Connect(ctx, database.DSNFromEnv())
	if err != nil {
		logger.Error("failed to connect to postgres", "error", err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(pingCtx); err != nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "database unavailable")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	authSvc := auth.NewService(pool, jwtSecret)
	authSvc.RegisterRoutes(mux)

	projectsSvc := projects.NewService(pool, authSvc, os.Getenv("API_KEY_PEPPER"))
	projectsSvc.RegisterRoutes(mux)

	telemetrySvc := telemetry.NewService(telemetry.NewPostgresResolver(pool), authSvc, telemetry.Config{
		PrometheusURL: envOr("PROMETHEUS_URL", "http://prometheus:9090"),
		LokiURL:       envOr("LOKI_URL", "http://loki:3100"),
		TempoURL:      envOr("TEMPO_URL", "http://tempo:3200"),
	})
	telemetrySvc.RegisterRoutes(mux)

	port := envOr("BACKEND_PORT", "8081")
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("rootsight backend started", "port", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		logger.Error("server error", "error", err.Error())
		os.Exit(1)
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			logger.Error("shutdown error", "error", err.Error())
		}
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
