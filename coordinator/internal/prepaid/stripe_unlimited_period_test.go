package prepaid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

func postPeriodCheckout(svc *Service, account, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, account)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func periodSessionEvent(account, pi string, cents int64, seats string) map[string]any {
	return map[string]any{
		"id": "cs_" + pi, "mode": "payment", "customer": "cus_" + account, "payment_intent": pi,
		"payment_status": "paid", "currency": "usd", "amount_total": cents,
		"metadata": map[string]any{"account_id": account, "source": "checkout", "product": stripeTopUpProduct,
			stripePlanMetadataKey: "unlimited", stripePlanSeatsMetadataKey: seats},
	}
}

func TestUnlimitedPeriodWalletPayment(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()

	rec := postPeriodCheckout(svc, "acct_w", `{"plan":"unlimited","wallet":"wechat_pay","seats":2}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	form := fake.forms["POST /v1/checkout/sessions"][0]
	for k, want := range map[string]string{
		"mode":                                         "payment",
		"line_items[0][price_data][unit_amount]":       "5800",
		"allowed_payment_method_types[0]":              "wechat_pay",
		"allowed_payment_method_types[1]":              "alipay",
		"payment_method_options[wechat_pay][client]":   "web",
		"metadata[activate_plan]":                      "unlimited",
		"payment_intent_data[metadata][activate_plan]": "unlimited",
		"payment_intent_data[metadata][plan_seats]":    "2",
		"success_url":                                  "https://malibu.tech/console/balance/?plan=unlimited&checkout=success&payment=wallet",
	} {
		if got := form.Get(k); got != want {
			t.Errorf("form %s = %q, want %q", k, got, want)
		}
	}

	// Both events of one payment, each sent twice, buy one period.
	pi := map[string]any{"id": "pi_w", "customer": "cus_acct_w", "currency": "usd", "amount_received": 5800,
		"metadata": periodSessionEvent("acct_w", "pi_w", 5800, "2")["metadata"]}
	for range 2 {
		if rec := postStripeEvent(t, svc, *now, "evt_pi", "payment_intent.succeeded", pi); rec.Code != http.StatusOK {
			t.Fatalf("pi event: %d %s", rec.Code, rec.Body)
		}
		if rec := postStripeEvent(t, svc, *now, "evt_cs", "checkout.session.completed", periodSessionEvent("acct_w", "pi_w", 5800, "2")); rec.Code != http.StatusOK {
			t.Fatalf("session event: %d %s", rec.Code, rec.Body)
		}
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_w", *now)
	if err != nil || !st.Active || st.Agents != 2 {
		t.Fatalf("status %+v err=%v", st, err)
	}
	if want := now.Add(billing.PlanDuration).Format("2006-01-02"); !strings.HasPrefix(st.PaidThroughUTC, want) {
		t.Fatalf("paid through %s, want %s", st.PaidThroughUTC, want)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_w")
	if err != nil || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("balance left %d err=%v", bal.RawUSDCAvailable(), err)
	}

	// Too early to renew; within the last 7 days one more payment adds 30 days.
	if rec := postPeriodCheckout(svc, "acct_w", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "plan_already_active") {
		t.Fatalf("early renewal: %d %s", rec.Code, rec.Body)
	}
	*now = now.Add(26 * 24 * time.Hour)
	rec = postPeriodCheckout(svc, "acct_w", `{"plan":"unlimited","wallet":"wechat_pay"}`)
	var out struct {
		Seats int `json:"seats"`
	}
	if _ = json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusCreated || out.Seats != 2 {
		t.Fatalf("renewal checkout: %d %s", rec.Code, rec.Body)
	}
	postStripeEvent(t, svc, *now, "evt_cs2", "checkout.session.completed", periodSessionEvent("acct_w", "pi_w2", 5800, "2"))
	st, _ = store.GetUnlimitedStatus(ctx, "acct_w", *now)
	if want := now.Add(34 * 24 * time.Hour).Format("2006-01-02"); !strings.HasPrefix(st.PaidThroughUTC, want) {
		t.Fatalf("renewed through %s, want %s", st.PaidThroughUTC, want)
	}
}

// Local pricing opens in CNY for a buyer in China, where Alipay is missing.
func TestUnlimitedPeriodAlipayStaysInUSD(t *testing.T) {
	svc, _, fake, _ := newUnlimitedTestService(t)
	if rec := postPeriodCheckout(svc, "acct_a", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusCreated {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	form := fake.forms["POST /v1/checkout/sessions"][0]
	if form.Get("adaptive_pricing[enabled]") != "false" || form.Get("allowed_payment_method_types[0]") != "alipay" ||
		form.Has("allowed_payment_method_types[1]") || form.Has("payment_method_options[wechat_pay][client]") {
		t.Fatalf("form %v", form)
	}
}

func TestUnlimitedPeriodPaymentThatCannotActivateStaysOnBalance(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	for name, ev := range map[string]map[string]any{
		"acct_short": periodSessionEvent("acct_short", "pi_short", 2900, "2"),
		"acct_bad":   periodSessionEvent("acct_bad", "pi_bad", 2900, "x"),
	} {
		if rec := postStripeEvent(t, svc, *now, "evt_"+name, "checkout.session.completed", ev); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		bal, err := store.PrepaidBalanceFor(context.Background(), name)
		if err != nil || bal.RawUSDCAvailable() != 29_000_000 {
			t.Fatalf("%s balance %d err=%v", name, bal.RawUSDCAvailable(), err)
		}
	}
	// A plan bought between checkout and payment: the second payment is kept.
	postStripeEvent(t, svc, *now, "evt_a", "checkout.session.completed", periodSessionEvent("acct_two", "pi_a", 2900, "1"))
	postStripeEvent(t, svc, *now, "evt_b", "checkout.session.completed", periodSessionEvent("acct_two", "pi_b", 2900, "1"))
	bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_two")
	if bal.RawUSDCAvailable() != 29_000_000 {
		t.Fatalf("second payment: balance %d", bal.RawUSDCAvailable())
	}
}

func TestUnlimitedPeriodRefundEndsThePlan(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	postStripeEvent(t, svc, *now, "evt_1", "checkout.session.completed", periodSessionEvent("acct_r", "pi_r", 2900, "1"))
	if rec := postStripeEvent(t, svc, *now, "evt_ref", "charge.refunded", map[string]any{"payment_intent": "pi_r", "currency": "usd", "amount_refunded": 2900}); rec.Code != http.StatusOK {
		t.Fatalf("refund: %d %s", rec.Code, rec.Body)
	}
	st, _ := store.GetUnlimitedStatus(context.Background(), "acct_r", *now)
	bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_r")
	if st.Active || bal.StripeBlocked() || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("after refund: active=%v blocked=%v balance=%d", st.Active, bal.StripeBlocked(), bal.RawUSDCAvailable())
	}
	// Neither the same event nor the other one of the payment brings it back,
	// even with new money on the balance.
	if _, err := store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{EventID: "evt_new", EventType: "t", PaymentIntentID: "pi_new", AccountID: "acct_r", StripeCustomerID: "cus_acct_r", AmountCredits: 29_000_000}, *now); err != nil {
		t.Fatal(err)
	}
	ev := periodSessionEvent("acct_r", "pi_r", 2900, "1")
	postStripeEvent(t, svc, *now, "evt_1", "checkout.session.completed", ev)
	postStripeEvent(t, svc, *now, "evt_2", "payment_intent.succeeded", map[string]any{"id": "pi_r", "customer": "cus_acct_r", "currency": "usd", "amount_received": 2900, "metadata": ev["metadata"]})
	if st, _ = store.GetUnlimitedStatus(context.Background(), "acct_r", *now); st.Active {
		t.Fatal("refunded plan came back")
	}
}

func TestUnlimitedPeriodCheckoutBodies(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	for _, body := range []string{
		`{"plan":"pro","wallet":"alipay"}`, `{"plan":"unlimited"}`, `{"plan":"unlimited","wallet":"card"}`, `{"amount_usd":25,"wallet":"alipay"}`, `{"plan":"unlimited","wallet":"alipay","amount_usd":1}`, `{"plan":"unlimited","wallet":"alipay","save_payment_method":true}`,
		`{"plan":"unlimited","wallet":"alipay","promo_code":"X1"}`, `{"amount_usd":25,"seats":2}`, `{"plan":"unlimited","wallet":"alipay","seats":-1}`, `{"plan":"unlimited","wallet":"alipay","seats":999}`,
	} {
		if rec := postPeriodCheckout(svc, "acct_b", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	// Failed cards pause card checkouts, not wallet payments.
	for i := range 4 {
		id := string(rune('a' + i))
		if _, err := store.BindStripeCustomer(context.Background(), "acct_b", "cus_acct_b", *now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordCardPaymentFailure(context.Background(), billing.CardPaymentFailure{ChargeID: "ch_" + id, CustomerID: "cus_acct_b", At: *now}); err != nil {
			t.Fatal(err)
		}
	}
	if rec := postPeriodCheckout(svc, "acct_b", `{"amount_usd":25}`); rec.Code != http.StatusForbidden {
		t.Fatalf("card top-up during a pause: %d %s", rec.Code, rec.Body)
	}
	if rec := postPeriodCheckout(svc, "acct_b", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusCreated {
		t.Fatalf("wallet payment during a pause: %d %s", rec.Code, rec.Body)
	}
}

func TestUnlimitedPeriodWalletSwitch(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	set := func(wallet, revocation bool) {
		cfg := config.DefaultUnlimitedPlanConfig()
		cfg.SalesEnabled, cfg.WalletEnabled, cfg.RevocationEnabled = true, wallet, revocation
		store.SetUnlimitedPlanConfig(cfg)
	}
	for _, on := range [][2]bool{{false, true}, {true, false}} {
		set(on[0], on[1])
		if rec := postPeriodCheckout(svc, "acct_s", `{"plan":"unlimited","wallet":"alipay"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "mode_unavailable") {
			t.Fatalf("wallet=%v revocation=%v: %d %s", on[0], on[1], rec.Code, rec.Body)
		}
		if spec, err := store.UnlimitedPlanCatalogEntry(context.Background(), *now); err != nil || spec.WalletEnabled {
			t.Fatalf("catalog offers the wallet payment: %+v err=%v", spec, err)
		}
	}
	// A page opened before the switch went off is still honoured when paid.
	set(false, true)
	postStripeEvent(t, svc, *now, "evt_late", "checkout.session.completed", periodSessionEvent("acct_s", "pi_late", 2900, "1"))
	if st, err := store.GetUnlimitedStatus(context.Background(), "acct_s", *now); err != nil || !st.Active {
		t.Fatalf("paid period after switch off: %+v err=%v", st, err)
	}
}

// One Idempotency-Key names one wallet and seat count.
func TestUnlimitedPeriodIdempotencyKeyReuse(t *testing.T) {
	svc, _, _, _ := newUnlimitedTestService(t)
	post := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set(AccountIDHeader, "acct_k")
		req.Header.Set("Idempotency-Key", "key-0001")
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(`{"plan":"unlimited","wallet":"alipay"}`); code != http.StatusCreated {
		t.Fatalf("first: %d", code)
	}
	for _, body := range []string{`{"plan":"unlimited","wallet":"wechat_pay"}`, `{"plan":"unlimited","wallet":"alipay","seats":2}`, `{"amount_usd":29}`} {
		if code := post(body); code != http.StatusConflict {
			t.Errorf("%s: %d", body, code)
		}
	}
}

// The card pause closes card pages only; closing the account closes all.
func TestCloseOpenCheckoutsKeepsWalletPagesOnPause(t *testing.T) {
	svc, store, fake, _ := newPauseService(t)
	fake.page("cs_card", "cus_1", "acct_1", "payment", "open")
	fake.page("cs_wallet", "cus_1", "acct_1", "payment", "open")
	fake.pages["cs_wallet"].plan = "unlimited"
	for _, step := range []struct {
		cardsOnly bool
		wallet    string
	}{{true, "open"}, {false, "expired"}} {
		if err := svc.closeOpenCheckouts(context.Background(), store, "acct_1", "cus_1", step.cardsOnly); err != nil {
			t.Fatal(err)
		}
		if fake.pages["cs_card"].status != "expired" || fake.pages["cs_wallet"].status != step.wallet {
			t.Fatalf("cardsOnly=%v: card %s, wallet %s", step.cardsOnly, fake.pages["cs_card"].status, fake.pages["cs_wallet"].status)
		}
	}
}
