package main

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

const (
	// sellerRoutingHeaderTimeout covers the longest non-stream seller window;
	// routed attempts are bounded by their own contexts.
	sellerRoutingHeaderTimeout = 10 * time.Minute
	sellerProbeTimeout         = 30 * time.Second
	sellerStartupCheckTimeout  = 10 * time.Second
	sellerStartupCheckAttempts = 4
	sellerStartupCheckPause    = 500 * time.Millisecond
	// sellerCapabilityAccount is a reserved, never-funded seller account
	// the startup check reads to prove the Coordinator seller ledger answers.
	sellerCapabilityAccount = "seller_startup_capability_check"
)

// openSellerMarket builds the SPEC-056 seller marketplace runtime for
// seller_marketplace.enabled: the seller store, the key vault (KEKs from
// the environment), isolated seller egress, the prober, the Coordinator
// ledger client (coordinator.buyer_url, like routed billing, + service token) and the order book. It checks that the ledger answers and
// that the order book loads; on any error nothing is started and the
// caller leaves the marketplace off. stop shuts the runtime down.
func openSellerMarket(ctx context.Context, cfg config.Config, coordinatorClient *http.Client) (sm *router.SellerMarket, stop func(), err error) {
	mc := cfg.SellerMarketplace
	store, err := sellermarket.OpenStore(ctx, mc.DBPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = store.Close()
		}
	}()
	vault, err := sellermarket.NewVaultFromEnv()
	if err != nil {
		return nil, nil, fmt.Errorf("seller vault: %w", err)
	}
	egress := sellermarket.TransportOptions{ProxyURL: mc.ProxyURL, LocalEgressIP: mc.LocalEgressIP}
	routing := egress
	routing.DisableTotalTimeout, routing.ResponseHeaderTimeout = true, sellerRoutingHeaderTimeout
	routingClient, err := sellermarket.NewIsolatedSellerHTTPClient(routing)
	if err != nil {
		return nil, nil, err
	}
	probe := egress
	probe.Timeout = sellerProbeTimeout
	probeClient, err := sellermarket.NewIsolatedSellerHTTPClient(probe)
	if err != nil {
		return nil, nil, err
	}
	prober, err := sellermarket.NewProber(probeClient)
	if err != nil {
		return nil, nil, err
	}
	ledger, err := sellermarket.NewLedgerClient(cfg.Coordinator.BuyerURL, cfg.Coordinator.UpstreamCoordinatorBearer, coordinatorClient)
	if err != nil {
		return nil, nil, err
	}
	if err = checkSellerLedger(ctx, ledger); err != nil {
		return nil, nil, fmt.Errorf("coordinator seller ledger check: %w", err)
	}
	selfServe := mc.SelfServe
	if selfServe {
		checkCtx, cancel := context.WithTimeout(ctx, sellerStartupCheckTimeout)
		gateErr := sellermarket.CheckSelfServe(checkCtx, ledger, mc.OpenDailyCeilingUSD.For(sellermarket.SellerLevelNew), mc.OpenDailyCeilingUSD.For(sellermarket.SellerLevelEstablished))
		cancel()
		if gateErr != nil {
			// SPEC-056-R006 item 7: never open self-serve without holds and ceilings.
			slog.Error("CRITICAL: seller_marketplace.self_serve forced off", "reason", gateErr.Error())
			selfServe = false
		}
	}
	book := sellermarket.NewOrderBook(store, vault, ledger, time.Duration(mc.ReloadIntervalSeconds)*time.Second)
	book.SetAccountPolicy(sellermarket.AccountPolicy{Source: ledger, SelfServe: selfServe, Ceiling: func(level string) int64 {
		return int64(math.Round(mc.OpenDailyCeilingUSD.For(level) * sellermarket.CreditsPerUSD))
	}})
	sm = &router.SellerMarket{Store: store, Vault: vault, Book: book, Prober: prober, Ledger: ledger, Client: routingClient,
		PartnersOnly: !selfServe, MaxDiscountPercent: mc.MaxDiscountPercent}
	if err = book.Start(ctx); err != nil {
		book.Stop()
		return nil, nil, fmt.Errorf("seller order book: %w", err)
	}
	if sm.PartnersOnly {
		slog.Info("seller marketplace self-serve closed; listing limited to the ledger partner track")
	}
	warnPartnerAccountsDrift(book, mc.PartnerAccountSet())
	stop = func() {
		book.Stop()
		_ = store.Close()
	}
	return sm, stop, nil
}

// checkSellerLedger proves that the Coordinator seller ledger answers. A
// failure keeps the marketplace off until the next start, so a short one is
// tried again, within one sellerStartupCheckTimeout.
func checkSellerLedger(ctx context.Context, ledger *sellermarket.LedgerClient) error {
	ctx, cancel := context.WithTimeout(ctx, sellerStartupCheckTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		_, err := ledger.Summary(ctx, sellerCapabilityAccount, 1)
		if err == nil || attempt == sellerStartupCheckAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(sellerStartupCheckPause):
		}
	}
}

// warnPartnerAccountsDrift logs when the deprecated partner_accounts list
// disagrees with the ledger's partner track (SPEC-056-R007). Routing and the
// self-serve switch use only the ledger.
func warnPartnerAccountsDrift(book *sellermarket.OrderBook, listed map[string]struct{}) {
	if len(listed) == 0 {
		return
	}
	notPartner := 0
	for id := range listed {
		if a, ok := book.Account(id); !ok || a.Track != sellermarket.SellerTrackPartner {
			notPartner++
		}
	}
	slog.Warn("seller_marketplace.partner_accounts is deprecated; the ledger partner track decides (seed it with seller_ledger.partner_seed_accounts)",
		"listed", len(listed), "not_on_partner_track", notPartner)
}
