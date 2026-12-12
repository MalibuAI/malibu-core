package main

import (
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/activityapi"
	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

// withActivity mounts the SPEC-006 §5.5.2 request inspector's internal read
// (malibu-core#156) on the buyer listener the gateway calls. readDB is the
// read-only handle on the coordinator database, so inspector reads never
// take the request-log writer connection. It is mounted only when the
// coordinator requires gateway context.
func withActivity(base http.Handler, cfg *config.Config, readDB requestlog.ActivityQueryer, logger zerolog.Logger) http.Handler {
	if !cfg.Coordinator.RequireGatewayContext {
		// Without gateway context, request_log account ids come from client
		// headers, so a row's account cannot be trusted: never serve them.
		return base
	}
	handler := activityapi.New(activityapi.Config{
		GatewayServiceToken:     cfg.Auth.GatewayServiceToken,
		DB:                      readDB,
		IsBuyerVisibleErrorCode: buyer.IsBuyerVisibleErrorCode,
		Retention:               time.Duration(cfg.Storage.RequestLogRetentionDays) * 24 * time.Hour,
		Logger:                  logger.With().Str("subsystem", "activity").Logger(),
	})
	if handler == nil {
		return base
	}
	mux := http.NewServeMux()
	mux.Handle(activityapi.Prefix, handler)
	mux.Handle("/", base)
	return mux
}
