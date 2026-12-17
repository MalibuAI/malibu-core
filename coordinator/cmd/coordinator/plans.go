package main

import (
	"net/http"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/plansapi"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/rs/zerolog"
)

// withPlans mounts /internal/plans/* on the buyer internal server surface.
func withPlans(base http.Handler, cfg *config.Config, billingStore *billing.Store, card *prepaid.Service, logger zerolog.Logger) http.Handler {
	if billingStore == nil || cfg == nil {
		return base
	}
	var unlimitedCard plansapi.UnlimitedCard
	if card != nil {
		unlimitedCard = card
	}
	handler := plansapi.NewHandler(plansapi.Deps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Card:                unlimitedCard,
		Logger:              logger.With().Str("subsystem", "plans").Logger(),
	})

	mux := http.NewServeMux()
	mux.Handle(plansapi.PlansPrefix, handler)
	mux.Handle("/", base)
	return mux
}

// mountPlansAdmin mounts the operator-only Unlimited Plan revoke route on the
// provider surface next to /admin/ledger/*.
func mountPlansAdmin(mux *http.ServeMux, cfg *config.Config, billingStore *billing.Store, logger zerolog.Logger) {
	if mux == nil || billingStore == nil || cfg == nil {
		return
	}
	mux.Handle(plansapi.AdminUnlimitedRevokePath, plansapi.NewAdminHandler(plansapi.AdminDeps{
		OperatorKey: cfg.Auth.OperatorKey,
		Store:       billingStore,
		Logger:      logger.With().Str("subsystem", "plans_admin").Logger(),
	}))
}
