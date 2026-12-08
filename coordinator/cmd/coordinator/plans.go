package main

import (
	"net/http"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/plansapi"
	"github.com/rs/zerolog"
)

// withPlans mounts /internal/plans/* on the buyer internal server surface.
func withPlans(base http.Handler, cfg *config.Config, billingStore *billing.Store, logger zerolog.Logger) http.Handler {
	if billingStore == nil || cfg == nil {
		return base
	}
	handler := plansapi.NewHandler(plansapi.Deps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "plans").Logger(),
	})

	mux := http.NewServeMux()
	mux.Handle(plansapi.PlansPrefix, handler)
	mux.Handle("/", base)
	return mux
}
