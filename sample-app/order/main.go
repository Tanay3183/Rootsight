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
	inventoryURL := telemetry.EnvOrDefault("INVENTORY_SERVICE_URL", "http://inventory:8080")
	paymentURL := telemetry.EnvOrDefault("PAYMENT_SERVICE_URL", "http://payment:8080")
	client := telemetry.NewHTTPClient(8 * time.Second)
	faults := fault.NewController()

	err := server.Run("order-service", addr, func(mux *http.ServeMux, logger *slog.Logger) {
		mux.HandleFunc("/admin/fault", faults.Handler())

		mux.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if err := faults.WaitHTTPDelay(ctx); err != nil {
				server.WriteJSON(w, http.StatusRequestTimeout, map[string]string{"error": "request canceled"})
				return
			}
			if faults.ShouldFail() {
				logger.ErrorContext(ctx, "order service injected failure")
				server.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "order creation failed"})
				return
			}

			invStatus, _, err := telemetry.CallDownstream(ctx, client, http.MethodPost, inventoryURL+"/reserve", nil)
			if err != nil || invStatus >= 500 {
				logger.ErrorContext(ctx, "inventory reservation failed", "status", invStatus, "error", err)
				server.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "inventory reservation failed"})
				return
			}

			payStatus, _, err := telemetry.CallDownstream(ctx, client, http.MethodPost, paymentURL+"/pay", nil)
			if err != nil || payStatus >= 500 {
				logger.ErrorContext(ctx, "payment processing failed", "status", payStatus, "error", err)
				server.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "payment processing failed"})
				return
			}

			logger.InfoContext(ctx, "order completed")
			server.WriteJSON(w, http.StatusCreated, map[string]string{"status": "confirmed"})
		})
	})
	if err != nil {
		log.Fatal(err)
	}
}
