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
	tracer := otel.Tracer("inventory-service")
	faults := fault.NewController()

	err := server.Run("inventory-service", addr, func(mux *http.ServeMux, logger *slog.Logger) {
		mux.HandleFunc("/admin/fault", faults.Handler())

		mux.HandleFunc("POST /reserve", func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if err := faults.WaitHTTPDelay(ctx); err != nil {
				server.WriteJSON(w, http.StatusRequestTimeout, map[string]string{"error": "inventory timeout"})
				return
			}

			dbErr := telemetry.SimulateDBSpan(ctx, tracer, "inventory-db", "UPDATE", func(dbCtx context.Context) error {
				if err := faults.WaitDBDelay(dbCtx); err != nil {
					return err
				}
				time.Sleep(time.Duration(8+rand.IntN(20)) * time.Millisecond)
				if faults.ShouldFail() {
					return errors.New("inventory lock contention")
				}
				return nil
			})
			if dbErr != nil {
				logger.ErrorContext(ctx, "inventory db error", "error", dbErr.Error())
				server.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": dbErr.Error()})
				return
			}

			logger.InfoContext(ctx, "inventory reserved")
			server.WriteJSON(w, http.StatusOK, map[string]string{"status": "reserved"})
		})
	})
	if err != nil {
		log.Fatal(err)
	}
}
