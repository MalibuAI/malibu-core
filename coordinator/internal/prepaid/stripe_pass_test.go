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
	cfg.Radar.PaymentMethodConfigurationID = "pmc_test123"
	store.SetPassPlanConfig(cfg)

	var (
		mu         sync.Mutex
		lastForm   url.Values
		refunds    int
		cancels    int
		curAccount string
		curWallet  string
		curSub     string
		curFP      string
		logBuf     bytes.Buffer
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_pmc_1"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			_ = r.ParseForm()
			lastForm = url.Values{}
			for k, v := range r.PostForm {
				lastForm[k] = append([]string(nil), v...)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_pmc_1", "url": "https://checkout.stripe.test/pmc"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/invoices/"):
			invID := strings.TrimPrefix(r.URL.Path, "/v1/invoices/")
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
					"payment_method_details": map[string]any{"card": map[string]any{
						"fingerprint": curFP, "funding": "credit", "iin": "424242", "brand": "visa",
						"wallet": map[string]any{"type": curWallet},
					}},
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

	// 1. Checkout with payment_method_configuration_id sends PMC and omits payment_method_types[0].
	if _, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
		AccountID: "acct_pmc_1", Tier: billing.PassTierStandard,
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err != nil {
		t.Fatalf("CreatePassCheckout with PMC: %v", err)
	}
	mu.Lock()
	if got := lastForm.Get("payment_method_configuration"); got != "pmc_test123" {
		t.Fatalf("expected payment_method_configuration=pmc_test123, got %q (form=%v)", got, lastForm)
	}
	if lastForm.Has("payment_method_types[0]") {
		t.Fatalf("expected payment_method_types[0] omitted when PMC is set, got %v", lastForm["payment_method_types[0]"])
	}
	mu.Unlock()

	// 2. Checkout with empty payment_method_configuration_id falls back to card and omits PMC.
	cfg.Radar.PaymentMethodConfigurationID = ""
	store.SetPassPlanConfig(cfg)
	if _, err := svc.CreatePassCheckout(ctx, PassCheckoutRequest{
		AccountID: "acct_pmc_1", Tier: billing.PassTierStandard,
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err != nil {
		t.Fatalf("CreatePassCheckout without PMC: %v", err)
	}
	mu.Lock()
	if got := lastForm.Get("payment_method_types[0]"); got != "card" {
		t.Fatalf("expected payment_method_types[0]=card, got %q (form=%v)", got, lastForm)
	}
	if lastForm.Has("payment_method_configuration") {
		t.Fatalf("expected payment_method_configuration omitted when empty, got %v", lastForm["payment_method_configuration"])
	}
	mu.Unlock()

	// 3. Stripe Link wallet succeeds and mints the Pass subscription with no refund, cancel, or strike.
	mu.Lock()
	curAccount, curWallet, curSub, curFP = "acct_link_ok", "link", "sub_link_ok", "fp_link_ok"
	mu.Unlock()
	if res := svc.handlePassInvoicePaid(ctx, "evt_link_ok", "in_link_ok"); !res.handled || res.status != 0 {
		t.Fatalf("expected Stripe Link invoice.paid to succeed, got %+v", res)
	}
	svc.background.Wait()
	mu.Lock()
	if refunds != 0 || cancels != 0 {
		t.Fatalf("Stripe Link must not refund or cancel: refunds=%d cancels=%d", refunds, cancels)
	}
	mu.Unlock()
	if sub, found, err := store.GetPassSubscriptionByAccount(ctx, "acct_link_ok", now); err != nil || !found || sub.StripeSubscriptionID != "sub_link_ok" {
		t.Fatalf("expected minted Pass subscription for Link wallet, found=%v sub=%+v err=%v", found, sub, err)
	}
	var linkStrikeRows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pass_rejection_strikes WHERE account_id = 'acct_link_ok'`).Scan(&linkStrikeRows); err != nil || linkStrikeRows != 0 {
		t.Fatalf("expected 0 strike rows for Link wallet, got %d err=%v", linkStrikeRows, err)
	}

	// 4. Apple Pay and Google Pay remain blocked with digital_wallet_blocked, refund, cancel, and strike.
	for _, tc := range []struct {
		acct, wallet, sub, fp, inv string
	}{
		{"acct_apple", "apple_pay", "sub_apple", "fp_apple", "in_apple"},
		{"acct_google", "google_pay", "sub_google", "fp_google", "in_google"},
	} {
		t.Run(tc.wallet, func(t *testing.T) {
			mu.Lock()
			curAccount, curWallet, curSub, curFP = tc.acct, tc.wallet, tc.sub, tc.fp
			beforeRef, beforeCan := refunds, cancels
			logBuf.Reset()
			mu.Unlock()
			ev := svc.handlePassInvoicePaid(ctx, "evt_"+tc.wallet, tc.inv)
			if !ev.handled || ev.status != 0 {
				t.Fatalf("expected handled rejection for %s, got %+v", tc.wallet, ev)
			}
			mu.Lock()
			logLine := logBuf.String()
			gotRef, gotCan := refunds-beforeRef, cancels-beforeCan
			mu.Unlock()
			if gotRef != 1 || gotCan != 1 {
				t.Fatalf("%s expected refund+cancel, got refunds=%d cancels=%d", tc.wallet, gotRef, gotCan)
			}
			if !strings.Contains(logLine, `"reason":"digital_wallet_blocked"`) {
				t.Fatalf("%s expected digital_wallet_blocked reason in log, got %s", tc.wallet, logLine)
			}
			var strikes int
			if err := db.QueryRowContext(ctx, `SELECT strike_count FROM pass_rejection_strikes WHERE account_id = ?`, tc.acct).Scan(&strikes); err != nil || strikes != 1 {
				t.Fatalf("%s expected 1 strike, got %d err=%v", tc.wallet, strikes, err)
			}
		})
	}
}
