package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

func TestPassStripeCardDetailsCheckoutRadarAndRevoke(t *testing.T) {
	ctx := context.Background()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.sqlite"))
	if err != nil {
		t.Fatalf("open requestlog: %v", err)
	}
	defer func() { _ = reqStore.Close() }()
	db := reqStore.DB()
	store, err := billing.NewStore(db)
	if err != nil {
		t.Fatalf("open billing: %v", err)
	}

	passCfg := config.DefaultPassPlanConfig()
	passCfg.SalesEnabled = true
	passCfg.RevocationEnabled = true
	passCfg.Tiers.Pass.StripePriceID = "price_pass_test"
	passCfg.Radar.ActiveCardListID = "rsl_active_test"
	passCfg.Radar.BannedCardListID = "rsl_banned_test"
	passCfg.Radar.BlockedBINs = []string{"000000"}
	store.SetPassPlanConfig(passCfg)

	var (
		mu             sync.Mutex
		checkoutBody   string
		refunds        int
		cancels        int
		radarAdds      []string
		radarDeletes   []string
		cardFunding    = "credit"
		cardWalletType = ""
		cardIIN        = "424242"
		cardFP         = "fp_pass_live"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_test_pass"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			_ = r.ParseForm()
			checkoutBody = r.PostForm.Encode()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_test_pass", "url": "https://checkout.stripe.com/pay/cs_test_pass"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/invoices/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "in_pass_test",
				"status":         "paid",
				"paid":           true,
				"customer":       "cus_test_pass",
				"subscription":   "sub_pass_test",
				"payment_intent": "pi_pass_test",
				"currency":       "usd",
				"amount_paid":    499,
				"charge": map[string]any{
					"payment_method_details": map[string]any{
						"card": map[string]any{
							"fingerprint": cardFP,
							"funding":     cardFunding,
							"iin":         cardIIN,
							"issuer":      "Test Bank",
							"country":     "US",
							"brand":       "visa",
							"wallet": func() any {
								if cardWalletType == "" {
									return nil
								}
								return map[string]any{"type": cardWalletType}
							}(),
						},
					},
				},
				"lines": map[string]any{
					"data": []map[string]any{{
						"amount":   499,
						"quantity": 1,
						"period":   map[string]any{"start": 1767000000, "end": 1769592000},
						"price":    map[string]any{"id": "price_pass_test", "recurring": map[string]any{"interval": "month"}},
					}},
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                   "sub_pass_test",
				"status":               "active",
				"customer":             "cus_test_pass",
				"current_period_start": 1767000000,
				"current_period_end":   1769592000,
				"metadata": map[string]string{
					"account_id":     "acct_pass_t1",
					"malibu_product": "pass",
					"pass_tier":      "pass",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			refunds++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "re_test"})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			cancels++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sub_pass_test", "status": "canceled"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/invoices":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "has_more": false})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/radar/value_list_items":
			_ = r.ParseForm()
			radarAdds = append(radarAdds, r.PostForm.Get("value_list")+":"+r.PostForm.Get("value"))
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "rsli_1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/radar/value_list_items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "rsli_del_1", "value": r.URL.Query().Get("value")}},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/radar/value_list_items/"):
			radarDeletes = append(radarDeletes, r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	svc := New(Config{
		Stripe: StripeConfig{
			SecretKey:     "sk_test_1234567890",
			WebhookSecret: "whsec_test",
			APIBaseURL:    srv.URL,
		},
	}, store)
	svc.now = func() time.Time { return time.Unix(1767000000, 0).UTC() }

	// 1. Checkout forces card-only + 3DS + quantity 1.
	res, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
		AccountID:  "acct_pass_t1",
		Tier:       "pass",
		ClientIP:   "203.0.113.10",
		SuccessURL: "https://malibu.tech/console/balance/?plan=pass&checkout=success",
		CancelURL:  "https://malibu.tech/console/balance/?plan=pass&checkout=cancel",
	})
	if err != nil || res.SessionID != "cs_test_pass" {
		t.Fatalf("CreatePassCheckout failed: %+v err=%v", res, err)
	}
	if !strings.Contains(checkoutBody, "payment_method_types%5B0%5D=card") ||
		!strings.Contains(checkoutBody, "payment_method_options%5Bcard%5D%5Brequest_three_d_secure%5D=any") ||
		!strings.Contains(checkoutBody, "line_items%5B0%5D%5Bquantity%5D=1") {
		t.Fatalf("unexpected checkout form: %s", checkoutBody)
	}

	// 2. Prepaid funding, empty/unknown funding, digital wallet, empty IIN, and blocked BIN are rejected & refunded.
	for _, tc := range []struct {
		name, funding, wallet, iin string
	}{
		{"prepaid", "prepaid", "", "424242"},
		{"empty_funding", "", "", "424242"},
		{"unknown_funding", "unknown", "", "424242"},
		{"wallet", "credit", "apple_pay", "424242"},
		{"empty_iin", "credit", "", ""},
		{"blocked_bin", "credit", "", "000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			cardFunding, cardWalletType, cardIIN = tc.funding, tc.wallet, tc.iin
			beforeRef, beforeCan := refunds, cancels
			mu.Unlock()
			ev := svc.handlePassInvoicePaid(ctx, "evt_"+tc.name, "in_pass_test")
			if !ev.handled || ev.status != 0 {
				t.Fatalf("expected handled rejection for %s, got %+v", tc.name, ev)
			}
			mu.Lock()
			if refunds != beforeRef+1 || cancels != beforeCan+1 {
				t.Fatalf("%s expected refund+cancel, got refunds=%d cancels=%d", tc.name, refunds-beforeRef, cancels-beforeCan)
			}
			mu.Unlock()
		})
	}

	// 3. Valid card mints synchronously and triggers immediate Radar active add.
	mu.Lock()
	cardFunding, cardWalletType, cardIIN = "credit", "", "424242"
	mu.Unlock()
	if _, err := db.ExecContext(ctx, `DELETE FROM pass_subscription_invoices WHERE stripe_invoice_id = 'in_pass_test'`); err != nil {
		t.Fatal(err)
	}
	ev := svc.handlePassInvoicePaid(ctx, "evt_ok", "in_pass_test")
	if !ev.handled || ev.status != 0 {
		t.Fatalf("expected valid Pass mint, got %+v", ev)
	}
	svc.background.Wait()
	mu.Lock()
	if len(radarAdds) == 0 || radarAdds[0] != "rsl_active_test:fp_pass_live" {
		t.Fatalf("expected immediate active Radar add, got %v", radarAdds)
	}
	mu.Unlock()

	// 4. Operator revocation ALWAYS calls Stripe CancelSubscriptionNow + optional refund + banned Radar add.
	_, stripeCanceled, refunded, err := svc.RevokePassAtStripe(ctx, billing.PassRevokeInput{
		AccountID:      "acct_pass_t1",
		SubscriptionID: "sub_pass_test",
		Reason:         "fraud",
		RefundCents:    499,
		BanCard:        true,
		IdempotencyKey: "rev_1",
	})
	if err != nil || !stripeCanceled || !refunded {
		t.Fatalf("RevokePassAtStripe failed: canceled=%v refunded=%v err=%v", stripeCanceled, refunded, err)
	}
	svc.background.Wait()
	mu.Lock()
	foundBanned := false
	for _, a := range radarAdds {
		if a == "rsl_banned_test:fp_pass_live" {
			foundBanned = true
		}
	}
	if !foundBanned {
		t.Fatalf("expected banned Radar add, got %v", radarAdds)
	}
	mu.Unlock()

	// 5. Clean active removal deletes from active Radar list.
	svc.removePassCardFromActiveRadarAsync("rsl_active_test", "fp_pass_live")
	svc.background.Wait()
	mu.Lock()
	if len(radarDeletes) == 0 {
		t.Fatalf("expected active Radar removal call")
	}
	mu.Unlock()
}

func TestPassCheckoutRateLimiter(t *testing.T) {
	var lim passCheckoutRateLimiter
	now := time.Unix(1767000000, 0).UTC()
	for i := 0; i < passCheckoutRateMaxPerKey; i++ {
		if !lim.allow("acct:a1", now) {
			t.Fatalf("request %d should be allowed", i)
		}
	}
	if lim.allow("acct:a1", now) {
		t.Fatalf("request beyond cap should be rate-limited")
	}
	if !lim.allow("acct:a1", now.Add(passCheckoutRateWindow+time.Second)) {
		t.Fatalf("request after window should be allowed")
	}
}

func TestPassWebhookReplayAndEmptyCheckoutIdemKey(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1767000000, 0).UTC()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reqStore.Close() }()
	db := reqStore.DB()
	store, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultPassPlanConfig()
	cfg.SalesEnabled = true
	cfg.RevocationEnabled = true
	cfg.Tiers.Pass.StripePriceID = "price_pass_replay"
	cfg.Radar.ActiveCardListID = "rsl_active_replay"
	cfg.Radar.BannedCardListID = "rsl_banned_replay"
	cfg.Radar.BlockedBINs = []string{"000000"}
	store.SetPassPlanConfig(cfg)

	var mu sync.Mutex
	var refunds, cancels int
	var checkoutIdemKeys []string
	curFunding, curIIN := "credit", "424242"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_r1"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			mu.Lock()
			checkoutIdemKeys = append(checkoutIdemKeys, r.Header.Get("Idempotency-Key"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_r1", "url": "https://checkout.stripe.test/r1"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/invoices/"):
			invID := strings.TrimPrefix(r.URL.Path, "/v1/invoices/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": invID, "status": "paid", "paid": true, "customer": "cus_r1", "currency": "usd", "amount_paid": cfg.Tiers.Pass.PriceCents,
				"payment_intent": "pi_" + invID, "subscription": "sub_r1",
				"lines": map[string]any{"has_more": false, "data": []any{map[string]any{
					"amount":   cfg.Tiers.Pass.PriceCents,
					"quantity": 1,
					"period":   map[string]any{"start": now.Unix(), "end": now.Add(30 * 24 * time.Hour).Unix()},
					"price":    map[string]any{"id": "price_pass_replay", "recurring": map[string]any{"interval": "month"}},
				}}},
				"charge": map[string]any{
					"id": "ch_" + invID, "paid": true, "refunded": false, "amount_refunded": 0,
					"payment_method_details": map[string]any{"card": map[string]any{
						"fingerprint": "fp_" + invID, "funding": curFunding, "iin": curIIN, "brand": "visa",
					}},
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "sub_r1", "status": "active", "customer": "cus_r1",
				"current_period_start": now.Unix(), "current_period_end": now.Add(30 * 24 * time.Hour).Unix(),
				"metadata": map[string]string{"account_id": "acct_r1", "malibu_product": "pass", "pass_tier": "pass"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			mu.Lock()
			refunds++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "re_1"})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			mu.Lock()
			cancels++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sub_r1", "status": "canceled"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/invoices":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "has_more": false})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/radar/value_list_items":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "rsli_1"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	svc := New(Config{
		Stripe: StripeConfig{
			SecretKey:     "sk_test_1234567890",
			WebhookSecret: "whsec_test",
			APIBaseURL:    srv.URL,
		},
	}, store)
	svc.now = func() time.Time { return now }

	// 1. Two checkouts with empty IdempotencyKey must not collapse onto one key.
	for i := 0; i < 2; i++ {
		if _, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
			AccountID: "acct_r1", Tier: billing.PassTierStandard,
			SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
		}); err != nil {
			t.Fatalf("checkout %d: %v", i, err)
		}
	}
	mu.Lock()
	if len(checkoutIdemKeys) != 2 || checkoutIdemKeys[0] != "" || checkoutIdemKeys[1] != "" {
		t.Fatalf("empty checkout idempotency keys must stay empty, got %v", checkoutIdemKeys)
	}
	mu.Unlock()

	// 2. Replaying a validly granted invoice.paid must NOT refund, cancel, or record a strike.
	for i := 0; i < 2; i++ {
		if res := svc.handlePassInvoicePaid(ctx, "evt_valid_"+string(rune('0'+i)), "in_valid"); res.status != 0 {
			t.Fatalf("valid invoice.paid delivery %d failed: %+v", i, res)
		}
	}
	svc.background.Wait()
	mu.Lock()
	if refunds != 0 || cancels != 0 {
		t.Fatalf("replayed valid invoice must not refund/cancel: refunds=%d cancels=%d", refunds, cancels)
	}
	mu.Unlock()
	if paused, err := store.IsPassCheckoutPaused(ctx, "acct_r1", now); err != nil || paused {
		t.Fatalf("valid replay must not pause account: paused=%v err=%v", paused, err)
	}

	// 3. Replaying one rejected invoice.paid must record only 1 strike (not pause at threshold 2).
	curFunding = "prepaid"
	for i := 0; i < 2; i++ {
		if res := svc.handlePassInvoicePaid(ctx, "evt_bad_"+string(rune('0'+i)), "in_bad"); res.status != 0 {
			t.Fatalf("rejected invoice.paid delivery %d failed: %+v", i, res)
		}
	}
	if paused, err := store.IsPassCheckoutPaused(ctx, "acct_r1", now); err != nil || paused {
		t.Fatalf("replaying ONE rejected invoice must not trip 2-strike pause: paused=%v err=%v", paused, err)
	}
	var strikes int
	if err := db.QueryRowContext(ctx, `SELECT strike_count FROM pass_rejection_strikes WHERE account_id = 'acct_r1'`).Scan(&strikes); err != nil || strikes != 1 {
		t.Fatalf("expected exactly 1 strike after replaying one rejected invoice, got %d err=%v", strikes, err)
	}
}

func TestPassLinkWalletAndCheckoutPMC(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1767000000, 0).UTC()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reqStore.Close() }()
	db := reqStore.DB()
	store, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultPassPlanConfig()
	cfg.SalesEnabled = true
	cfg.RevocationEnabled = true
	cfg.Tiers.Pass.StripePriceID = "price_pass_pmc"
	cfg.Radar.DisableWallets = true
	cfg.Radar.PaymentMethodConfigurationID = "  pmc_test123  "
	store.SetPassPlanConfig(cfg)

	var (
		mu            sync.Mutex
		lastForm      url.Values
		checkoutCalls int
		pmcCalls      int
		refunds       int
		cancels       int
		curAccount    string
		curPMType     = "card"
		curWallet     string
		curLinkFSG    string
		curFunding    = "credit"
		curSub        string
		curFP         string
		pmcResponse   map[string]any
		logBuf        bytes.Buffer // Accessed synchronously; no Radar background goroutines are enabled in this test.
	)
	pmcOn := func(v string, avail bool) map[string]any {
		return map[string]any{
			"available":          avail,
			"display_preference": map[string]any{"preference": v, "value": v},
		}
	}
	pmcResponse = map[string]any{
		"id":              "pmc_test123",
		"object":          "payment_method_configuration",
		"active":          true,
		"card":            pmcOn("on", true),
		"link":            pmcOn("on", true),
		"apple_pay":       pmcOn("off", false),
		"google_pay":      pmcOn("off", false),
		"us_bank_account": pmcOn("off", false),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/payment_method_configurations/"):
			pmcCalls++
			_ = json.NewEncoder(w).Encode(pmcResponse)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_pmc_1"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			checkoutCalls++
			_ = r.ParseForm()
			lastForm = url.Values{}
			for k, v := range r.PostForm {
				lastForm[k] = append([]string(nil), v...)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_pmc_1", "url": "https://checkout.stripe.test/pmc"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/invoices/"):
			invID := strings.TrimPrefix(r.URL.Path, "/v1/invoices/")
			pmd := map[string]any{"type": curPMType}
			if curPMType == "card" {
				walletObj := map[string]any{"type": curWallet}
				if curLinkFSG != "" {
					walletObj["link"] = map[string]any{"funding_source_group": curLinkFSG}
				}
				pmd["card"] = map[string]any{
					"fingerprint": curFP, "funding": curFunding, "iin": "424242", "brand": "visa",
					"wallet": walletObj,
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": invID, "status": "paid", "paid": true, "customer": "cus_pmc_1",
				"subscription": curSub, "payment_intent": "pi_" + invID,
				"currency": "usd", "amount_paid": cfg.Tiers.Pass.PriceCents,
				"lines": map[string]any{"has_more": false, "data": []any{map[string]any{
					"amount":   cfg.Tiers.Pass.PriceCents,
					"quantity": 1,
					"period":   map[string]any{"start": now.Unix(), "end": now.Add(30 * 24 * time.Hour).Unix()},
					"price":    map[string]any{"id": "price_pass_pmc", "recurring": map[string]any{"interval": "month"}},
				}}},
				"charge": map[string]any{
					"id": "ch_" + invID, "paid": true, "refunded": false, "amount_refunded": 0,
					"payment_method_details": pmd,
				},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": curSub, "status": "active", "customer": "cus_pmc_1",
				"current_period_start": now.Unix(), "current_period_end": now.Add(30 * 24 * time.Hour).Unix(),
				"metadata": map[string]string{"account_id": curAccount, "malibu_product": "pass", "pass_tier": "pass"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			refunds++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "re_pmc"})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			cancels++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": curSub, "status": "canceled"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/invoices":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}, "has_more": false})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	svc := New(Config{
		Stripe: StripeConfig{
			SecretKey:     "sk_test_1234567890",
			WebhookSecret: "whsec_test",
			APIBaseURL:    srv.URL,
		},
		Logger: zerolog.New(&logBuf),
	}, store)
	svc.now = func() time.Time { return now }

	// 1. Checkout with payment_method_configuration_id verifies the PMC, sends trimmed PMC, and omits payment_method_types[0].
	if _, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
		AccountID: "acct_pmc_1", Tier: billing.PassTierStandard,
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err != nil {
		t.Fatalf("CreatePassCheckout with PMC: %v", err)
	}
	mu.Lock()
	gotPMC := lastForm.Get("payment_method_configuration")
	hasPMT := lastForm.Has("payment_method_types[0]")
	gotPMCCalls := pmcCalls
	mu.Unlock()
	if gotPMCCalls != 1 {
		t.Fatalf("expected 1 PMC lookup, got %d", gotPMCCalls)
	}
	if gotPMC != "pmc_test123" {
		t.Fatalf("expected payment_method_configuration=pmc_test123, got %q", gotPMC)
	}
	if hasPMT {
		t.Fatalf("expected payment_method_types[0] omitted when PMC is set")
	}

	// 1b. A second Service with a different Stripe key against the same base URL
	// and PMC ID must not reuse the first Service's cached PMC check.
	svcOtherKey := New(Config{
		Stripe: StripeConfig{
			SecretKey:     "sk_test_otherkey0987",
			WebhookSecret: "whsec_test",
			APIBaseURL:    srv.URL,
		},
		Logger: zerolog.New(&logBuf),
	}, store)
	svcOtherKey.now = func() time.Time { return now }
	if _, err := svcOtherKey.CreatePassCheckout(ctx, PassCheckoutRequest{
		AccountID: "acct_pmc_1", Tier: billing.PassTierStandard,
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err != nil {
		t.Fatalf("CreatePassCheckout with different key: %v", err)
	}
	mu.Lock()
	gotPMCCallsAfterOtherKey := pmcCalls
	mu.Unlock()
	if gotPMCCallsAfterOtherKey != 2 {
		t.Fatalf("expected second PMC lookup for different Stripe key, got %d", gotPMCCallsAfterOtherKey)
	}
	// Repeat on the original Service must hit the cache (no third lookup).
	if _, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
		AccountID: "acct_pmc_1", Tier: billing.PassTierStandard,
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err != nil {
		t.Fatalf("CreatePassCheckout cached repeat: %v", err)
	}
	mu.Lock()
	gotPMCCallsAfterRepeat := pmcCalls
	mu.Unlock()
	if gotPMCCallsAfterRepeat != 2 {
		t.Fatalf("expected cached PMC hit on repeat call, got %d lookups", gotPMCCallsAfterRepeat)
	}

	// 2. Misconfigured PMCs are refused before creating a Checkout session.
	for _, tc := range []struct {
		name string
		pmc  map[string]any
	}{
		{"inactive", map[string]any{"active": false, "card": pmcOn("on", true)}},
		{"card_off", map[string]any{"active": true, "card": pmcOn("off", false), "link": pmcOn("on", true)}},
		{"apple_pay_on", map[string]any{"active": true, "card": pmcOn("on", true), "apple_pay": pmcOn("on", true)}},
		{"us_bank_account_on", map[string]any{"active": true, "card": pmcOn("on", true), "us_bank_account": pmcOn("on", true)}},
	} {
		t.Run("pmc_reject_"+tc.name, func(t *testing.T) {
			pmcID := "pmc_bad_" + tc.name
			cfg.Radar.PaymentMethodConfigurationID = pmcID
			store.SetPassPlanConfig(cfg)
			mu.Lock()
			pmcResponse = tc.pmc
			beforeSessions := checkoutCalls
			mu.Unlock()
			_, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
				AccountID: "acct_pmc_" + tc.name, Tier: billing.PassTierStandard,
				SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
			})
			mu.Lock()
			afterSessions := checkoutCalls
			mu.Unlock()
			if err == nil {
				t.Fatalf("expected PMC %s to be rejected", tc.name)
			}
			if afterSessions != beforeSessions {
				t.Fatalf("expected no checkout session created for bad PMC %s", tc.name)
			}
		})
	}

	// 3. Checkout with empty payment_method_configuration_id falls back to card and omits PMC.
	cfg.Radar.PaymentMethodConfigurationID = ""
	store.SetPassPlanConfig(cfg)
	if _, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
		AccountID: "acct_pmc_1", Tier: billing.PassTierStandard,
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err != nil {
		t.Fatalf("CreatePassCheckout without PMC: %v", err)
	}
	mu.Lock()
	gotPMT := lastForm.Get("payment_method_types[0]")
	hasPMC := lastForm.Has("payment_method_configuration")
	mu.Unlock()
	if gotPMT != "card" {
		t.Fatalf("expected payment_method_types[0]=card, got %q", gotPMT)
	}
	if hasPMC {
		t.Fatalf("expected payment_method_configuration omitted when empty")
	}

	// 4. Stripe Link card wallet (including normalized casing/whitespace and lfsg_000) succeeds with no refund, cancel, or strike.
	for _, tc := range []struct {
		acct, wallet, fsg, sub, fp, inv string
	}{
		{"acct_link_ok", "link", "lfsg_000", "sub_link_ok", "fp_link_ok", "in_link_ok"},
		{"acct_link_case", " LINK ", "", "sub_link_case", "fp_link_case", "in_link_case"},
	} {
		mu.Lock()
		curAccount, curPMType, curWallet, curLinkFSG, curFunding = tc.acct, "card", tc.wallet, tc.fsg, "credit"
		curSub, curFP = tc.sub, tc.fp
		beforeRef, beforeCan := refunds, cancels
		mu.Unlock()
		if res := svc.handlePassInvoicePaid(ctx, "evt_"+tc.acct, tc.inv); !res.handled || res.status != 0 {
			t.Fatalf("expected Stripe Link invoice.paid (%s) to succeed, got %+v", tc.wallet, res)
		}
		svc.background.Wait()
		mu.Lock()
		gotRef, gotCan := refunds-beforeRef, cancels-beforeCan
		mu.Unlock()
		if gotRef != 0 || gotCan != 0 {
			t.Fatalf("Stripe Link (%s) must not refund or cancel: refunds=%d cancels=%d", tc.wallet, gotRef, gotCan)
		}
		if sub, found, err := store.GetPassSubscriptionByAccount(ctx, tc.acct, now); err != nil || !found || sub.StripeSubscriptionID != tc.sub {
			t.Fatalf("expected minted Pass subscription for Link wallet (%s), found=%v sub=%+v err=%v", tc.wallet, found, sub, err)
		}
		var linkStrikeRows int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pass_rejection_strikes WHERE account_id = ?`, tc.acct).Scan(&linkStrikeRows); err != nil || linkStrikeRows != 0 {
			t.Fatalf("expected 0 strike rows for Link wallet (%s), got %d err=%v", tc.wallet, linkStrikeRows, err)
		}
	}

	// 5. Disallowed wallets, non-card Link funding, prepaid Link, and standalone non-card methods reject cleanly.
	for _, tc := range []struct {
		name, acct, pmType, wallet, fsg, funding, sub, fp, inv, wantReason string
		disablePrepaid                                                     bool
	}{
		{"apple_pay", "acct_apple", "card", "apple_pay", "", "credit", "sub_apple", "fp_apple", "in_apple", "digital_wallet_blocked", false},
		{"google_pay", "acct_google", "card", "google_pay", "", "credit", "sub_google", "fp_google", "in_google", "digital_wallet_blocked", false},
		{"samsung_pay", "acct_samsung", "card", "samsung_pay", "", "credit", "sub_samsung", "fp_samsung", "in_samsung", "digital_wallet_blocked", false},
		{"unicode_kelvin_link", "acct_kelvin", "card", "lin\u212A", "", "credit", "sub_kelvin", "fp_kelvin", "in_kelvin", "digital_wallet_blocked", false},
		{"link_prepaid", "acct_link_prepaid", "card", "link", "lfsg_000", "prepaid", "sub_link_prepaid", "fp_link_prepaid", "in_link_prepaid", "prepaid_card_blocked", false},
		{"link_bank_fsg", "acct_link_bank", "card", "link", "lfsg_003", "credit", "sub_link_bank", "fp_link_bank", "in_link_bank", "non_card_link_funding_blocked", false},
		{"standalone_link", "acct_link_standalone", "link", "", "", "", "sub_link_sa", "", "in_link_sa", "non_card_payment_method_blocked", true},
		{"us_bank_account", "acct_ach", "us_bank_account", "", "", "", "sub_ach", "", "in_ach", "non_card_payment_method_blocked", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disablePrepaid {
				c := cfg
				c.Radar.BlockPrepaidFunding = false
				store.SetPassPlanConfig(c)
				defer store.SetPassPlanConfig(cfg)
			}
			mu.Lock()
			curAccount, curPMType, curWallet, curLinkFSG, curFunding = tc.acct, tc.pmType, tc.wallet, tc.fsg, tc.funding
			curSub, curFP = tc.sub, tc.fp
			beforeRef, beforeCan := refunds, cancels
			mu.Unlock()
			logBuf.Reset()
			ev := svc.handlePassInvoicePaid(ctx, "evt_"+tc.name, tc.inv)
			if !ev.handled || ev.status != 0 {
				t.Fatalf("expected handled rejection for %s, got %+v", tc.name, ev)
			}
			logLine := logBuf.String()
			mu.Lock()
			gotRef, gotCan := refunds-beforeRef, cancels-beforeCan
			mu.Unlock()
			if gotRef != 1 || gotCan != 1 {
				t.Fatalf("%s expected refund+cancel, got refunds=%d cancels=%d", tc.name, gotRef, gotCan)
			}
			want := `"reason":"` + tc.wantReason + `"`
			if !strings.Contains(logLine, want) {
				t.Fatalf("%s expected %s in log, got %s", tc.name, want, logLine)
			}
			var strikes int
			if err := db.QueryRowContext(ctx, `SELECT strike_count FROM pass_rejection_strikes WHERE account_id = ?`, tc.acct).Scan(&strikes); err != nil || strikes != 1 {
				t.Fatalf("%s expected 1 strike, got %d err=%v", tc.name, strikes, err)
			}
		})
	}
}
