package main

import (
	"context"
	"net/http"
	"time"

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
	var passCard plansapi.PassCard
	if card != nil {
		unlimitedCard = card
		passCard = card
	}
	handler := plansapi.NewHandler(plansapi.Deps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Card:                unlimitedCard,
		PassCard:            passCard,
		Logger:              logger.With().Str("subsystem", "plans").Logger(),
	})

	mux := http.NewServeMux()
	mux.Handle(plansapi.UnlimitedZeroUsageTrialsPath, plansapi.NewUnlimitedNudgeHandler(plansapi.UnlimitedNudgeDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "plans_nudge").Logger(),
	}))
	mux.Handle(plansapi.UnlimitedEndingPeriodsPath, plansapi.NewUnlimitedEndingHandler(plansapi.UnlimitedNudgeDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "plans_ending").Logger(),
	}))
	mux.Handle(plansapi.UnlimitedLongWaitsPath, plansapi.NewUnlimitedLongWaitHandler(plansapi.UnlimitedNudgeDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "plans_long_wait").Logger(),
	}))
	mux.Handle(plansapi.PlanNonRenewalNoticesPath, plansapi.NewPlanNonRenewalNoticesHandler(plansapi.UnlimitedNudgeDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "plans_non_renewal").Logger(),
	}))
	mux.Handle(plansapi.PassNonstopNoticesPath, plansapi.NewPassNonstopNoticesHandler(plansapi.UnlimitedNudgeDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "plans_pass_nonstop").Logger(),
	}))
	mux.Handle(plansapi.PassWaitlistNoticesPath, plansapi.NewPassWaitlistNoticesHandler(plansapi.UnlimitedNudgeDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "plans_pass_waitlist").Logger(),
	}))
	mux.Handle(plansapi.SubscriptionBanSignInsPath, plansapi.NewSubscriptionBanSignInsHandler(plansapi.UnlimitedNudgeDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "subscription_bans").Logger(),
	}))
	mux.Handle(plansapi.RecentPaymentEventsPath, plansapi.NewRecentPaymentEventsHandler(plansapi.RecentPaymentEventsDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "payment_emails").Logger(),
	}))
	supportGrants := plansapi.NewSupportGrantsHandler(plansapi.SupportGrantsDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		Logger:              logger.With().Str("subsystem", "support_grants").Logger(),
	})
	mux.Handle(plansapi.InternalSupportCreditGrantPath, supportGrants)
	mux.Handle(plansapi.InternalSupportUnlimitedGrantPath, supportGrants)
	mux.Handle(plansapi.PlansPrefix, handler)
	var cryptoAnchor plansapi.CryptoAnchorProvider
	if card != nil {
		cryptoAnchor = card
	}
	mux.Handle(plansapi.PromosInternalPrefix, plansapi.NewPromosInternalHandler(plansapi.PromosInternalDeps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Store:               billingStore,
		CryptoAnchor:        cryptoAnchor,
		Logger:              logger.With().Str("subsystem", "promos").Logger(),
	}))
	mux.Handle("/", base)
	return mux
}

// mountPromosAdmin mounts the operator-only /admin/promos* routes.
func mountPromosAdmin(mux *http.ServeMux, cfg *config.Config, billingStore *billing.Store, card *prepaid.Service, logger zerolog.Logger) {
	if mux == nil || billingStore == nil || cfg == nil {
		return
	}
	var verifier plansapi.PromoCouponVerifier
	if card != nil {
		verifier = card
	}
	h := plansapi.NewPromosAdminHandler(plansapi.PromosAdminDeps{
		OperatorKey:    cfg.Auth.OperatorKey,
		Store:          billingStore,
		CouponVerifier: verifier,
		Logger:         logger.With().Str("subsystem", "promos_admin").Logger(),
	})
	mux.Handle(plansapi.AdminPromosPath, h)
	mux.Handle(plansapi.AdminPromosPath+"/", h)
}

// mountPlansAdmin mounts the operator-only Unlimited Plan and Pass revoke and grant routes and the
// account credit grant, freeze, card review, card block, non-renewal and subscription ban routes on the provider surface next to /admin/ledger/*.
func mountPlansAdmin(mux *http.ServeMux, cfg *config.Config, billingStore *billing.Store, card *prepaid.Service, logger zerolog.Logger) {
	if mux == nil || billingStore == nil || cfg == nil {
		return
	}
	var passCard plansapi.PassCard
	var unlimCanceler plansapi.UnlimitedSubscriptionCanceler
	var renewalLocker plansapi.PlanRenewalLocker
	if card != nil {
		passCard = card
		renewalLocker = card
		unlimCanceler = card
	}
	deps := plansapi.AdminDeps{
		OperatorKey:       cfg.Auth.OperatorKey,
		Store:             billingStore,
		UnlimitedCanceler: unlimCanceler,
		PassCard:          passCard,
		RenewalLocker:     renewalLocker,
		Logger:            logger.With().Str("subsystem", "plans_admin").Logger(),
	}
	mux.Handle(plansapi.AdminUnlimitedRevokePath, plansapi.NewAdminHandler(deps))
	passAdmin := plansapi.NewPassAdminHandler(deps)
	mux.Handle(plansapi.AdminPassRevokePath, passAdmin)
	mux.Handle(plansapi.AdminPassPacePath, passAdmin)
	mux.Handle(plansapi.AdminPassNonstopExemptionPath, passAdmin)
	mux.Handle(plansapi.AdminUnlimitedGrantPath, plansapi.NewUnlimitedGrantHandler(deps))
	mux.Handle(plansapi.AdminCreditGrantPath, plansapi.NewCreditGrantHandler(deps))
	freeze := plansapi.NewAccountFreezeHandler(deps)
	mux.Handle(plansapi.AdminAccountFreezePath, freeze)
	mux.Handle(plansapi.AdminAccountUnfreezePath, freeze)
	review := plansapi.NewCardReviewHandler(deps)
	mux.Handle(plansapi.AdminCardReviewPath, review)
	mux.Handle(plansapi.AdminCardReviewCreditsPath, review)
	mux.Handle(plansapi.AdminCardReviewCardPath, review)
	cardBlock := plansapi.NewAccountCardBlockHandler(deps)
	mux.Handle(plansapi.AdminAccountCardBlockPath, cardBlock)
	mux.Handle(plansapi.AdminAccountCardUnblockPath, cardBlock)
	resellerAdmin := plansapi.NewResellerAdminHandler(deps)
	mux.Handle(plansapi.AdminResellerAccountsPath, resellerAdmin)
	mux.Handle(plansapi.AdminResellerAccountsPath+"/", resellerAdmin)
	nonRenewal := plansapi.NewPlanNonRenewalHandler(deps)
	mux.Handle(plansapi.AdminPlanNonRenewalPath, nonRenewal)
	mux.Handle(plansapi.AdminPlanNonRenewalClearPath, nonRenewal)
	mux.Handle(plansapi.AdminAccountSubscriptionBanPath, nonRenewal)
	mux.Handle(plansapi.AdminAccountSubscriptionUnbanPath, nonRenewal)
	mux.Handle(plansapi.AdminAccountSubscriptionMatchPath, nonRenewal)
}

// mountPartnersAdmin mounts the operator-only resale partner routes and starts
// the attribution reconcile loop, both only when partners.enabled.
func mountPartnersAdmin(ctx context.Context, mux *http.ServeMux, cfg *config.Config, billingStore *billing.Store, logger zerolog.Logger) {
	if mux == nil || billingStore == nil || cfg == nil || !cfg.Partners.Enabled {
		return
	}
	log := logger.With().Str("subsystem", "partners").Logger()
	if err := billingStore.EnsurePartnerIndexes(ctx); err != nil {
		log.Error().Err(err).Msg("partner program not mounted: indexes failed")
		return
	}
	wholesale := make([]billing.PartnerWholesaleAccountSpec, len(cfg.Partners.WholesaleAccounts))
	for i, w := range cfg.Partners.WholesaleAccounts {
		wholesale[i] = billing.PartnerWholesaleAccountSpec{
			AccountID:               w.AccountID,
			Label:                   w.Label,
			Notes:                   w.Notes,
			RebateModel:             w.RebateModel,
			RebateMinMonthlyCredits: w.RebateMinMonthlyCredits,
			RebateBps:               w.RebateBps,
		}
	}
	h := plansapi.NewPartnersAdminHandler(plansapi.PartnersAdminDeps{
		OperatorKey:       cfg.Auth.OperatorKey,
		Store:             billingStore,
		PayableAfterDays:  cfg.Partners.PayableAfterDaysOrDefault(),
		WholesaleAccounts: wholesale,
		Logger:            log,
		Now:               func() time.Time { return time.Now().UTC() },
	})
	mux.Handle(plansapi.AdminPartnersPath, h)
	mux.Handle(plansapi.AdminPartnersPath+"/", h)
	interval := time.Duration(cfg.Partners.ReconcileIntervalOrDefault()) * time.Second
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				res, err := billingStore.ReconcilePartnerAttributions(ctx, time.Now().UTC())
				if err != nil {
					log.Warn().Err(err).Msg("partner attribution reconcile failed")
				} else if res.Attributed+res.Blocked > 0 {
					log.Info().Int("attributed", res.Attributed).Int("blocked", res.Blocked).Msg("partner attributions reconciled")
				}
			}
		}
	}()
	log.Info().Dur("reconcile_interval", interval).Int("payable_after_days", cfg.Partners.PayableAfterDaysOrDefault()).Msg("partner program enabled")
}
