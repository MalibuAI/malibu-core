package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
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
	if !cfg.Payout.SellerPayoutsActive() {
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
	v, err := payout.NewBaseTransferVerifierWithConfirmations(cfg.Payout.SellerWorker.SellerMinConfirmations(), cs...)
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

// sellerPayoutRuntime is resolved once at startup and shared by the seller
// ledger routes and the sponsored payout worker.
type sellerPayoutRuntime struct {
	verifier billing.BaseTransferVerifier
	rpcs     []payout.RPCClient
	treasury string
	signer   payout.Signer
}

type sellerSignerLoader func(config.PayoutConfig) (payout.Signer, error)

func resolveSellerPayoutRuntime(cfg *config.Config, sub zerolog.Logger, load sellerSignerLoader) sellerPayoutRuntime {
	if cfg == nil {
		return sellerPayoutRuntime{}
	}
	v, ls, rsn := newSellerTransferVerifier(cfg)
	tr := validSellerTreasuryAddress(cfg.Payout.Security.SellerTreasuryAddress)
	hot := validSellerTreasuryAddress(cfg.Payout.Security.HotWalletAddress)
	if tr != "" && ((hot != "" && strings.EqualFold(tr, hot)) || strings.EqualFold(strings.TrimSpace(cfg.Payout.Security.SellerTreasuryAddress), strings.TrimSpace(cfg.Payout.Security.HotWalletAddress))) {
		tr = ""
		rsn = "treasury_matches_provider_wallet"
	}
	var signer payout.Signer
	if cfg.Payout.SellerPayoutsActive() {
		if tr == "" {
			v = nil
			if rsn == "" {
				rsn = "invalid_treasury_address"
			}
		}
		// A configured worker needs a signer that derives exactly the treasury
		// address; otherwise the seller payout routes stay 503 and no worker runs.
		if v != nil && cfg.Payout.SellerWorker.Enabled {
			var s payout.Signer
			err := errors.New("no seller treasury signer")
			if load != nil {
				if s, err = load(cfg.Payout); err == nil && s == nil {
					err = errors.New("nil seller treasury signer")
				}
			}
			switch {
			case err != nil:
				v, rsn = nil, "treasury_signer_unavailable"
				sub.Error().Err(err).Msg("seller treasury signer failed to load")
			case !strings.EqualFold(s.FromAddress(), tr):
				v, rsn = nil, "treasury_signer_mismatch"
			default:
				signer = s
			}
		}
		if v == nil {
			sub.Error().Str("reason", rsn).Bool("treasury_valid", tr != "").Msg("seller verifier disabled (503 fail-closed)")
		} else {
			sub.Info().Strs("rpcs", ls).Int("rpc_count", len(ls)).Bool("worker_signer", signer != nil).Msg("seller verifier configured")
		}
	}
	rt := sellerPayoutRuntime{verifier: v, treasury: tr, signer: signer}
	if bv, ok := v.(*payout.BaseTransferVerifier); ok && bv != nil {
		rt.rpcs = bv.RPCClients()
	}
	return rt
}

func newRoutedBillingHandler(ctx context.Context, cfg *config.Config, store *billing.Store, buyerServer *buyer.Server, rt sellerPayoutRuntime, gwMetrics gatewayInternalMetrics, logger zerolog.Logger) (http.Handler, func(context.Context)) {
	if store == nil || buyerServer == nil || cfg == nil {
		return nil, nil
	}
	subLogger := logger.With().Str("subsystem", "routed_billing").Logger()
	verifier, treasuryAddr := rt.verifier, rt.treasury
	svc := routedbilling.New(routedbilling.Config{
		GatewayServiceToken:     cfg.Auth.GatewayServiceToken,
		SellerLedgerCredentials: gatewayPayoutRouteCredentials(cfg, gwMetrics, "seller_ledger"),
		RewardsConfig:           buyerServer.CurrentRewardsConfig,
		PublicModelIDsOverlay:   buyerServer.CurrentPublicModelIDsOverlay,
		SellerTransferVerifier:  verifier,
		SellerTreasuryAddress:   treasuryAddr,
		LateAdmit:               cfg.RoutedBilling.LateAdmit,
		RequireSellerBinding:    cfg.RoutedBilling.RequireSellerBinding,
		OnSellerBinding:         gwMetrics.holdSellerCounter(),
		OnUnlimitedPaced:        gwMetrics.unlimitedPacedCounter(),
		Logger:                  subLogger,
	}, sellerLedgerForRoutes(cfg, store))
	var flusherDone <-chan struct{}
	var stopFlusher context.CancelFunc
	if ctx != nil {
		var flusherCtx context.Context
		flusherCtx, stopFlusher = context.WithCancel(ctx)
		flusherDone = svc.StartPacedRefusalFlusher(flusherCtx, 10*time.Second)
	}
	var drainOnce sync.Once
	drain := func(drainCtx context.Context) {
		drainOnce.Do(func() {
			if stopFlusher != nil {
				stopFlusher()
			}
			waitCtx := drainCtx
			if waitCtx == nil || waitCtx.Err() != nil {
				var cancel context.CancelFunc
				waitCtx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
			}
			if flusherDone != nil {
				select {
				case <-flusherDone:
				default:
					select {
					case <-flusherDone:
					case <-waitCtx.Done():
						subLogger.Warn().Msg("unlimited paced refusal flusher timed out at shutdown")
					}
				}
			}
			flushCtx, cancelFlush := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancelFlush()
			_ = svc.FlushPacedRefusals(flushCtx)
		})
	}
	return routedbilling.WithSellerAccounts(svc, cfg.Auth.OperatorKey), drain
}

// sellerLedgerForRoutes makes the sponsored worker the only writer of
// treasury nonces whenever it is configured: the S2S submit/fail routes and
// self_submit withdrawals are refused so no caller-supplied nonce or hash can
// gate or wedge the treasury.
// Compile-time check that both production routedbilling stores satisfy the
// async paced-refusal flusher interface (so telemetry can never silently no-op).
var (
	_ interface {
		FlushUnlimitedPacedRefusals(context.Context, []billing.UnlimitedPacedBatchEntry, time.Time) error
	} = (*billing.Store)(nil)
	_ interface {
		FlushUnlimitedPacedRefusals(context.Context, []billing.UnlimitedPacedBatchEntry, time.Time) error
	} = workerOwnedSellerLedger{}
)

func sellerLedgerForRoutes(cfg *config.Config, store *billing.Store) routedbilling.Store {
	if cfg.Payout.SellerWorker.Enabled {
		return workerOwnedSellerLedger{store}
	}
	return store
}

type workerOwnedSellerLedger struct{ *billing.Store }

func (workerOwnedSellerLedger) MarkSellerPayoutSubmitted(context.Context, string, string, int64, time.Time) (billing.SellerPayout, error) {
	return billing.SellerPayout{}, billing.ErrSellerPayoutStateInvalid
}

func (workerOwnedSellerLedger) FailSellerPayoutAndRelease(context.Context, string, string, time.Time) (billing.SellerPayout, error) {
	return billing.SellerPayout{}, billing.ErrSellerPayoutStateInvalid
}

func (l workerOwnedSellerLedger) RequestSellerPayout(ctx context.Context, in billing.SellerPayoutRequest) (billing.SellerPayout, error) {
	if m := strings.TrimSpace(in.Mode); m != "" && m != "sponsored" {
		return billing.SellerPayout{}, billing.ErrSellerLedgerInvalid
	}
	return l.Store.RequestSellerPayout(ctx, in)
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

// seedSellerPartnerTracks applies the partner seed (SPEC-005 H.1) and logs
// its diff against the ledger, or ERROR while it is unset and pending.
func seedSellerPartnerTracks(store *billing.Store, sl config.SellerLedgerConfig, logger zerolog.Logger) error {
	if store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sub := logger.With().Str("subsystem", "seller_ledger").Logger()
	seed := sl.PartnerSeedList()
	res, err := store.SeedSellerPartnerTracks(ctx, seed, sl.PartnerSeedConfigured(), time.Now().UTC())
	if err != nil {
		return err
	}
	if res.Pending {
		sub.Error().Msg("seller_ledger.partner_seed_accounts is unset and the partner seed was never applied: every seller accrues as open/new (held); set the list or \"none\" and SIGHUP or restart")
	}
	if res.Applied {
		sub.Warn().Int("partners", len(seed)).Strs("seed_ids_unknown_to_ledger", res.UnknownSeedIDs).Msg("seller partner seed APPLIED once: listed accounts are partner, every other known seller is open/new; later changes go through POST /internal/seller-ledger/track")
	}
	if !sl.PartnerSeedConfigured() {
		return nil
	}
	inSeed, inLedger := map[string]bool{}, map[string]bool{}
	for _, p := range seed {
		inSeed[p] = true
	}
	var onlyLedger, onlySeed []string
	for _, p := range res.LedgerPartners {
		inLedger[p] = true
		if !inSeed[p] {
			onlyLedger = append(onlyLedger, p)
		}
	}
	for _, p := range seed {
		if !inLedger[p] {
			onlySeed = append(onlySeed, p)
		}
	}
	ev := sub.Info()
	if len(onlyLedger)+len(onlySeed) > 0 {
		ev = sub.Warn()
	}
	ev.Bool("seed_applied", res.Applied).Int("ledger_partners", len(res.LedgerPartners)).Strs("partner_only_in_ledger", onlyLedger).Strs("partner_only_in_seed", onlySeed).Msg("seller ledger partner tracks")
	return nil
}

// storeSellerLedgerPolicy writes the holds and caps to the shared ledger
// database and logs when it replaces a different policy (another colour or
// an older config) or an invalid stored one.
func storeSellerLedgerPolicy(store *billing.Store, sl config.SellerLedgerConfig, logger zerolog.Logger, origin string) error {
	w, err := store.SetSellerLedgerConfig(context.Background(), sl)
	if err != nil {
		return err
	}
	sub := logger.With().Str("subsystem", "seller_ledger").Str("origin", origin).Logger()
	switch {
	case w.PreviousInvalid:
		sub.Error().Str("previous", w.Previous).Str("current", w.Current).Msg("stored seller ledger policy was invalid (read as launch defaults); replaced")
	case w.Changed && w.Previous != "":
		sub.Warn().Str("previous", w.Previous).Str("current", w.Current).Msg("seller ledger policy changed for every colour on this database")
	}
	return nil
}

// sellerPromotionInterval is how often the moving-up job runs. A pass only
// moves sellers whose window has passed, so running it hourly instead of
// once a day changes nothing but latency.
const sellerPromotionInterval = time.Hour

type sellerLevelPromoter interface {
	PromoteSellerLevels(context.Context, time.Time) (billing.SellerPromotionRun, error)
}

// startSellerPromotionJob runs the open-track moving-up job (SPEC-056-R007)
// on the shared money-path maintenance loop and logs every level change.
func startSellerPromotionJob(ctx context.Context, p sellerLevelPromoter, idle moneySQLiteIdleTracker, logger zerolog.Logger) {
	if p == nil {
		return
	}
	sub := logger.With().Str("subsystem", "seller_ledger").Logger()
	startStaleHoldReaper(ctx, "seller moving-up job", sellerPromotionInterval, func(runCtx context.Context, now time.Time) (int, error) {
		run, err := p.PromoteSellerLevels(runCtx, now)
		if run.PolicyInvalid {
			sub.Error().Msg("seller moving-up job promoted nobody: the stored seller_ledger policy is invalid; fix seller_ledger and SIGHUP")
		}
		for _, ch := range run.Promoted {
			sub.Info().Str("seller_account_id", ch.SellerAccountID).Str("from", ch.From).Str("to", ch.To).Msg("seller trust level moved up")
		}
		return len(run.Promoted), err
	}, "seller moving-up job promoted sellers", idle, sub)
}
