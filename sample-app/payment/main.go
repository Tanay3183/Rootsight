package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/Tanay3183/Rootsight/sample-app/pkg/fault"
	"github.com/Tanay3183/Rootsight/sample-app/pkg/server"
	"github.com/Tanay3183/Rootsight/sample-app/pkg/telemetry"
	"go.opentelemetry.io/otel"
)

func main() {
	addr := telemetry.EnvOrDefault("PORT", ":8080")
	tracer := otel.Tracer("payment-service")
	faults := fault.NewController()

	err := server.Run("payment-service", addr, func(mux *http.ServeMux, logger *slog.Logger) {
		mux.HandleFunc("/admin/fault", faults.Handler())

		mux.HandleFunc("POST /pay", func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if err := faults.WaitHTTPDelay(ctx); err != nil {
				server.WriteJSON(w, http.StatusRequestTimeout, map[string]string{"error": "payment timeout"})
				return
			}

			dbErr := telemetry.SimulateDBSpan(ctx, tracer, "payment-db", "INSERT", func(dbCtx context.Context) error {
				if err := faults.WaitDBDelay(dbCtx); err != nil {
					return err
				}
				// Baseline realistic query latency (10-35ms)
				time.Sleep(time.Duration(10+rand.IntN(25)) * time.Millisecond)
				if faults.ShouldFail() {
					return errors.New("payment ledger write timeout")
				}
				return nil
			})
			if dbErr != nil {
				logger.ErrorContext(ctx, "payment db error", "error", dbErr.Error())
				server.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": dbErr.Error()})
				return
			}

			logger.InfoContext(ctx, "payment authorized")
			server.WriteJSON(w, http.StatusOK, map[string]string{"status": "paid"})
		})
	})
	if err != nil {
		log.Fatal(err)
	}
}
