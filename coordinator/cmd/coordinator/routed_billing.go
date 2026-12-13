package main

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/augstar/macprovider-coordinator/internal/routedbilling"
	"github.com/rs/zerolog"
)

var _ billing.BaseTransferVerifier = (*payout.BaseTransferVerifier)(nil)

func newSellerTransferVerifier(cfg *config.Config) (billing.BaseTransferVerifier, []string, string) {
	if cfg == nil {
		return nil, nil, "nil_config"
	}
	if !cfg.Payout.Enabled {
		return nil, nil, "disabled_by_config"
	}
	s, t := cfg.Payout.Security, cfg.Payout.Tuning
	eps := []struct{ u, p, l string }{
		{strings.TrimSpace(s.RPCURLPrimary), strings.TrimSpace(t.RPCURLPrimaryPinSPKI), "seller-primary"},
		{strings.TrimSpace(s.RPCURLSecondary), strings.TrimSpace(t.RPCURLSecondaryPinSPKI), "seller-secondary"},
	}
	var cs []payout.RPCClient
	var ls []string
	seen := make(map[string]struct{}, 2)
	for _, ep := range eps {
		if ep.u == "" && ep.p == "" {
			continue
		}
		cn := canonSellerRPC(ep.u)
		if !strings.HasPrefix(ep.u, "https://") || ep.p == "" || cn == "" {
			return nil, nil, "invalid_rpc_url_or_pin"
		}
		if _, dup := seen[cn]; dup {
			return nil, nil, "duplicate_rpc_endpoint"
		}
		seen[cn] = struct{}{}
		pin := ep.p
		cs, ls = append(cs, payout.NewHTTPRPCClient(ep.u, ep.l, func() string { return pin }, 15*time.Second)), append(ls, ep.l)
	}
	if len(cs) < 2 {
		return nil, nil, "fewer_than_two_rpcs"
	}
	v, err := payout.NewBaseTransferVerifier(cs...)
	if err != nil {
		return nil, nil, "verifier_init_error"
	}
	return v, ls, ""
}

func canonSellerRPC(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return ""
	}
	s, h, p := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), u.Port()
	if p == "" || p == "443" {
		return s + "://" + h
	}
	return s + "://" + net.JoinHostPort(h, p)
}

func validSellerTreasuryAddress(raw string) string {
	canon, err := payout.CanonicalizeEIP55(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	if dl, err := payout.NewDenyList(""); err != nil || dl.Contains(canon) {
		return ""
	}
	return canon
}

func resolveSellerVerifierAndTreasury(cfg *config.Config, sub zerolog.Logger) (billing.BaseTransferVerifier, string) {
	if cfg == nil {
		return nil, ""
	}
	v, ls, rsn := newSellerTransferVerifier(cfg)
	tr := validSellerTreasuryAddress(cfg.Payout.Security.SellerTreasuryAddress)
	hot := validSellerTreasuryAddress(cfg.Payout.Security.HotWalletAddress)
	if tr != "" && ((hot != "" && strings.EqualFold(tr, hot)) || strings.EqualFold(strings.TrimSpace(cfg.Payout.Security.SellerTreasuryAddress), strings.TrimSpace(cfg.Payout.Security.HotWalletAddress))) {
		tr = ""
		rsn = "treasury_matches_provider_wallet"
	}
	if cfg.Payout.Enabled {
		if tr == "" {
			v = nil
			if rsn == "" {
				rsn = "invalid_treasury_address"
			}
		}
		if v == nil {
			sub.Error().Str("reason", rsn).Bool("treasury_valid", tr != "").Msg("seller verifier disabled (503 fail-closed)")
		} else {
			sub.Info().Strs("rpcs", ls).Int("rpc_count", len(ls)).Msg("seller verifier configured")
		}
	}
	return v, tr
}

func newRoutedBillingHandler(cfg *config.Config, store *billing.Store, buyerServer *buyer.Server, logger zerolog.Logger) http.Handler {
	if store == nil || buyerServer == nil || cfg == nil {
		return nil
	}
	subLogger := logger.With().Str("subsystem", "routed_billing").Logger()
	verifier, treasuryAddr := resolveSellerVerifierAndTreasury(cfg, subLogger)
	return routedbilling.New(routedbilling.Config{
		GatewayServiceToken:    cfg.Auth.GatewayServiceToken,
		RewardsConfig:          buyerServer.CurrentRewardsConfig,
		SellerTransferVerifier: verifier,
		SellerTreasuryAddress:  treasuryAddr,
		Logger:                 subLogger,
	}, store)
}

func withRoutedBilling(base http.Handler, handler http.Handler) http.Handler {
	if handler == nil {
		return base
	}
	mux := http.NewServeMux()
	mux.Handle(routedbilling.Prefix, handler)
	mux.Handle(routedbilling.SellerLedgerPrefix, handler)
	mux.Handle("/", base)
	return mux
}
