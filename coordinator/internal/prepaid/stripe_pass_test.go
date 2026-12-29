package prepaid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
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
