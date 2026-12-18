package main

import (
	"log"
	"log/slog"
	"net/http"
	"time"

	"github.com/Tanay3183/Rootsight/sample-app/pkg/fault"
	"github.com/Tanay3183/Rootsight/sample-app/pkg/server"
	"github.com/Tanay3183/Rootsight/sample-app/pkg/telemetry"
)

func main() {
	addr := telemetry.EnvOrDefault("PORT", ":8080")
	orderURL := telemetry.EnvOrDefault("ORDER_SERVICE_URL", "http://order:8080")
	client := telemetry.NewHTTPClient(10 * time.Second)
	faults := fault.NewController()

	err := server.Run("api-gateway", addr, func(mux *http.ServeMux, logger *slog.Logger) {
		mux.HandleFunc("/admin/fault", faults.Handler())

		mux.HandleFunc("POST /api/orders", func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if err := faults.WaitHTTPDelay(ctx); err != nil {
				server.WriteJSON(w, http.StatusRequestTimeout, map[string]string{"error": "request canceled"})
				return
			}
			if faults.ShouldFail() {
				logger.ErrorContext(ctx, "gateway injected failure")
				server.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gateway unavailable"})
				return
			}

			status, body, err := telemetry.CallDownstream(ctx, client, http.MethodPost, orderURL+"/orders", r.Body)
			if err != nil {
				logger.ErrorContext(ctx, "order service request failed", "error", err.Error())
				server.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "order service unreachable"})
				return
			}
			if status >= 500 {
				logger.ErrorContext(ctx, "order service returned error", "status", status)
			} else {
				logger.InfoContext(ctx, "order processed via gateway", "status", status)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(body)
		})
	})
	if err != nil {
		log.Fatal(err)
	}
}
