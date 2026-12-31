package main

import (
	"context"
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/conversions"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/rs/zerolog"
)

func conversionsRuntimeConfig(c config.PrepaidConversionsConfig) conversions.Config {
	return conversions.Config{
		PollInterval:                 time.Duration(c.PollIntervalSeconds) * time.Second,
		HTTPTimeout:                  time.Duration(c.HTTPTimeoutSeconds) * time.Second,
		LeaseTTL:                     time.Duration(c.LeaseTTLSeconds) * time.Second,
		BatchSize:                    c.BatchSize,
		MaxAttempts:                  c.MaxAttempts,
		MetaAPIBaseURL:               c.MetaAPIBaseURL,
		MetaPixelID:                  c.MetaPixelID,
		MetaAccessToken:              c.MetaAccessToken,
		MetaTestEventCode:            c.MetaTestEventCode,
		RedditAPIBaseURL:             c.RedditAPIBaseURL,
		RedditPixelID:                c.RedditPixelID,
		RedditAccessToken:            c.RedditAccessToken,
		RedditTestMode:               c.RedditTestMode,
		GoogleAPIBaseURL:             c.GoogleAPIBaseURL,
		GoogleTokenURL:               c.GoogleTokenURL,
		GoogleCustomerID:             c.GoogleCustomerID,
		GoogleLoginCustomerID:        c.GoogleLoginCustomerID,
		GoogleQuotaProject:           c.GoogleQuotaProject,
		GoogleDeveloperToken:         c.GoogleDeveloperToken,
		GoogleValidateOnly:           c.GoogleValidateOnly,
		GoogleAccessToken:            c.GoogleAccessToken,
		GoogleRefreshToken:           c.GoogleRefreshToken,
		GoogleClientID:               c.GoogleClientID,
		GoogleClientSecret:           c.GoogleClientSecret,
		GoogleTrialActionID:          c.GoogleTrialActionID,
		GooglePaidActionID:           c.GooglePaidActionID,
		GooglePaidAfterTrialActionID: c.GooglePaidAfterTrialActionID,
	}
}

// withPrepaid mounts the SPEC-052 balance surface and starts its charge and
// payment checks.
func withPrepaid(ctx context.Context, base http.Handler, cfg *config.Config, store *billing.Store, closure []prepaid.ClosureStep, logger zerolog.Logger) (http.Handler, *prepaid.Service) {
	if store == nil {
		return base, nil
	}
	tronRPCs := make([]prepaid.TronRPCEndpointConfig, 0, len(cfg.Prepaid.Tron.RPCURLs))
	for _, ep := range cfg.Prepaid.Tron.RPCURLs {
		tronRPCs = append(tronRPCs, prepaid.TronRPCEndpointConfig{
			URL:          ep.URL,
			APIKey:       ep.APIKey,
			APIKeyHeader: ep.APIKeyHeader,
		})
	}
	convCfg := conversionsRuntimeConfig(cfg.Prepaid.Conversions)
	service := prepaid.New(prepaid.Config{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		PayTo:               cfg.Prepaid.PayTo,
		VerifyingContract:   cfg.Payout.Security.HotWalletAddress,
		FacilitatorURL:      cfg.Prepaid.FacilitatorURL,
		RPCURLs:             cfg.Prepaid.RPCURLs,
		BaseHD: prepaid.BaseHDConfig{
			XPub:              cfg.Prepaid.BaseHD.XPub,
			MinConfirmations:  cfg.Prepaid.BaseHD.EffectiveMinConfirmations(),
			MinDepositCredits: cfg.Prepaid.BaseHD.EffectiveMinDepositCredits(),
		},
		Tron: prepaid.TronConfig{
			XPub:              cfg.Prepaid.Tron.XPub,
			USDTContract:      cfg.Prepaid.Tron.EffectiveUSDTContract(),
			RPCURLs:           tronRPCs,
			MinConfirmations:  cfg.Prepaid.Tron.EffectiveMinConfirmations(),
			MinDepositCredits: cfg.Prepaid.Tron.EffectiveMinDepositCredits(),
		},
		Stripe: prepaid.StripeConfig{
			SecretKey:                        cfg.Prepaid.Stripe.SecretKey,
			WebhookSecret:                    cfg.Prepaid.Stripe.WebhookSecret,
			APIBaseURL:                       cfg.Prepaid.Stripe.EffectiveAPIBaseURL(),
			SuccessURL:                       cfg.Prepaid.Stripe.SuccessURL,
			CancelURL:                        cfg.Prepaid.Stripe.CancelURL,
			MinTopUpCredits:                  cfg.Prepaid.Stripe.EffectiveMinTopUpCredits(),
			MaxTopUpCredits:                  cfg.Prepaid.Stripe.EffectiveMaxTopUpCredits(),
			AutoRechargeMaxMonthlyCapCredits: cfg.Prepaid.Stripe.EffectiveAutoRechargeMaxMonthlyCapCredits(),
			TopUpLimit24hCredits:             cfg.Prepaid.Stripe.EffectiveTopUpLimit24hCredits(),
			TopUpLimit30dCredits:             cfg.Prepaid.Stripe.EffectiveTopUpLimit30dCredits(),
			WebhookTolerance:                 time.Duration(cfg.Prepaid.Stripe.EffectiveWebhookToleranceSeconds()) * time.Second,
			UnlimitedMonthlyPriceID:          cfg.Prepaid.Stripe.UnlimitedMonthlyPriceID,
			UnlimitedAnnualPriceID:           cfg.Prepaid.Stripe.UnlimitedAnnualPriceID,
			UnlimitedTrialFeePriceID:         cfg.Prepaid.Stripe.UnlimitedTrialFeePriceID,
			UnlimitedPortalConfigurationID:   cfg.Prepaid.Stripe.UnlimitedPortalConfigurationID,
			UnlimitedTrialCardListID:         cfg.Prepaid.Stripe.UnlimitedTrialCardListID,
			SubscriptionBanCardListID:        cfg.Prepaid.Stripe.SubscriptionBanCardListID,
		},
		// The allowance refresher renews the process lease at this interval.
		Conversions:  convCfg,
		ClosureSteps: closure,
		LeaseTTL:     3 * time.Duration(cfg.StakeAllowance.RefreshCheckIntervalSeconds) * time.Second,
		Logger:       logger.With().Str("subsystem", "prepaid").Logger(),
	}, store)
	go service.Run(ctx)
	if convCfg.AnyEnabled() {
		go conversions.NewDispatcher(convCfg, store, logger.With().Str("subsystem", "conversions").Logger()).Run(ctx)
	}
	mux := http.NewServeMux()
	mux.Handle(prepaid.Prefix, service)
	mux.Handle("/", base)
	return mux, service
}
