package plansapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/rs/zerolog"
)

type fakeCard struct {
	checkout   prepaid.UnlimitedCheckoutRequest
	err        error
	seatStatus string
	portalURL  string
	calls      int
	resumes    int
}

func (f *fakeCard) CreateUnlimitedCheckout(_ context.Context, req prepaid.UnlimitedCheckoutRequest) (prepaid.UnlimitedCheckoutResult, error) {
	f.calls++
	f.checkout = req
	if f.err != nil {
		return prepaid.UnlimitedCheckoutResult{}, f.err
	}
	return prepaid.UnlimitedCheckoutResult{SessionID: "cs_1", URL: "https://checkout.stripe.com/c/pay/cs_1"}, nil
}
func (f *fakeCard) CancelUnlimited(context.Context, string) error { f.calls++; return f.err }
func (f *fakeCard) ResumeUnlimited(context.Context, string) error {
	f.calls++
	f.resumes++
	return f.err
}
func (f *fakeCard) ChangeUnlimitedSeats(context.Context, string, int) (string, error) {
	f.calls++
	return f.seatStatus, f.err
}
func (f *fakeCard) CreateUnlimitedPortal(_ context.Context, _, ret string) (string, error) {
	f.calls++
	f.portalURL = ret
	return "https://billing.stripe.com/p/1", f.err
}

func TestValidUnlimitedRedirectURL(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://malibu.tech/console/balance/?plan=unlimited": true,
		"https://malibu.tech/":                                true,
		"https://malibu.tech":                                 false,
		"http://malibu.tech/":                                 false,
		"https://evil.malibu.tech/":                           false,
		"https://malibu.tech.evil.com/":                       false,
		"https://malibu.tech:8443/":                           false,
		"https://user@malibu.tech/":                           false,
		"https://malibu.tech//evil.com/":                      false,
		"https://malibu.tech/a#frag":                          false,
		"https://malibu.tech/\\evil":                          false,
		"javascript:alert(1)":                                 false,
		"//malibu.tech/":                                      false,
		"":                                                    false,
	} {
		if got := validUnlimitedRedirectURL(raw); got != want {
			t.Errorf("%q: got %v want %v", raw, got, want)
		}
	}
}

func TestUnlimitedCardRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	card := &fakeCard{seatStatus: prepaid.UnlimitedSeatsApplied}
	h := NewHandler(Deps{GatewayServiceToken: "gw", Store: store, Card: card, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	do := func(method, route, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, PlansPrefix+route, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer gw")
		req.Header.Set(AccountIDHeader, "acct_c")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	code := func(rec *httptest.ResponseRecorder) string {
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		return env.Error.Code
	}

	rec := do(http.MethodPost, "unlimited/checkout", `{"mode":"trial","src":"vs-x"}`)
	if rec.Code != http.StatusOK || card.checkout.Seats != 1 || card.checkout.SuccessURL != unlimitedDefaultSuccessURL || card.checkout.Src != "vs-x" {
		t.Fatalf("checkout %d %s %+v", rec.Code, rec.Body, card.checkout)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["checkout_url"] == "" || out["mode"] != "trial" || out["seats"].(float64) != 1 {
		t.Fatalf("checkout body %v", out)
	}
	calls := card.calls
	for body, want := range map[string]string{
		`{"mode":"weekly"}`:                                     "invalid_mode",
		`{"mode":"trial","seats":2}`:                            "invalid_seats",
		`{"mode":"monthly","seats":6}`:                          "invalid_seats",
		`{"mode":"monthly","src":"a b"}`:                        "invalid_attribution",
		`{"mode":"monthly","success_url":"https://evil.com/"}`:  "invalid_redirect_url",
		`{"mode":"monthly","cancel_url":"http://malibu.tech/"}`: "invalid_redirect_url",
		`{"mode":"monthly","extra":1}`:                          "invalid_json",
	} {
		if rec := do(http.MethodPost, "unlimited/checkout", body); rec.Code != http.StatusBadRequest || code(rec) != want {
			t.Errorf("%s: %d %s want %s", body, rec.Code, rec.Body, want)
		}
	}
	if card.calls != calls {
		t.Fatal("invalid requests must not reach Stripe")
	}
	for err, want := range map[error]struct {
		status int
		code   string
	}{
		billing.ErrUnlimitedTrialUsed:                  {409, "trial_already_used"},
		billing.ErrUnlimitedStripeSubscriptionActive:   {409, "plan_already_active"},
		billing.ErrUnlimitedBalancePeriodActive:        {409, "plan_already_active"},
		billing.ErrUnlimitedSoldOut:                    {409, "plan_sold_out"},
		billing.ErrUnlimitedModeUnavailable:            {409, "mode_unavailable"},
		billing.ErrUnlimitedSalesClosed:                {503, "plan_sales_closed"},
		billing.ErrStripeAccountFrozen:                 {403, "stripe_account_frozen"},
		billing.ErrStripeCardsDisabled:                 {403, "card_payments_disabled"},
		&billing.CardPaymentsPausedError{}:             {403, "card_payments_paused"},
		prepaid.ErrUnlimitedCardUnavailable:            {503, "plan_checkout_unavailable"},
		fmt.Errorf("%w: x", prepaid.ErrStripeUpstream): {502, "stripe_upstream_error"},
	} {
		card.err = err
		if rec := do(http.MethodPost, "unlimited/checkout", `{"mode":"monthly"}`); rec.Code != want.status || code(rec) != want.code {
			t.Errorf("%v: %d %s", err, rec.Code, rec.Body)
		}
	}

	card.err = prepaid.ErrUnlimitedNoSubscription
	if rec := do(http.MethodPost, "unlimited/cancel", ``); rec.Code != 404 || code(rec) != "plan_not_found" {
		t.Fatalf("cancel without sub %d %s", rec.Code, rec.Body)
	}
	card.err = billing.ErrUnlimitedSeatsInTrial
	if rec := do(http.MethodPost, "unlimited/seats", `{"seats":2}`); rec.Code != 409 || code(rec) != "seats_unavailable_in_trial" {
		t.Fatalf("seats in trial %d %s", rec.Code, rec.Body)
	}
	card.err = nil
	if rec := do(http.MethodPost, "unlimited/cancel", `{}`); rec.Code != 200 {
		t.Fatalf("cancel %d %s", rec.Code, rec.Body)
	}
	if card.resumes != 0 {
		t.Fatal("cancel must not resume")
	}
	if rec := do(http.MethodPost, "unlimited/resume", `{}`); rec.Code != 200 || card.resumes != 1 {
		t.Fatalf("resume %d %s", rec.Code, rec.Body)
	}
	for err, want := range map[error]string{prepaid.ErrUnlimitedNotResumable: "plan_not_resumable", prepaid.ErrUnlimitedNoSubscription: "plan_not_found", billing.ErrStripeCardsDisabled: "card_payments_disabled"} {
		card.err = err
		if rec := do(http.MethodPost, "unlimited/resume", ``); code(rec) != want {
			t.Fatalf("resume %v: %d %s", err, rec.Code, rec.Body)
		}
	}
	card.err = nil
	if rec := do(http.MethodPost, "unlimited/seats", `{"seats":0}`); rec.Code != 400 || code(rec) != "invalid_seats" {
		t.Fatalf("seats 0 %d", rec.Code)
	}
	rec = do(http.MethodPost, "unlimited/seats", `{"seats":2}`)
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(`"seats_status":"applied"`)) {
		t.Fatalf("seats %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, "unlimited/portal", `{"return_url":"https://evil.com/"}`); rec.Code != 400 {
		t.Fatalf("portal bad return %d", rec.Code)
	}
	if rec := do(http.MethodPost, "unlimited/portal", ``); rec.Code != 200 || card.portalURL != unlimitedDefaultReturnURL {
		t.Fatalf("portal %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "unlimited/checkout", ``); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET checkout %d", rec.Code)
	}
	if rec := do(http.MethodPost, "unlimited/nope", ``); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route %d", rec.Code)
	}
	// activate = balance purchase; with no balance it is refused like subscribe.
	if rec := do(http.MethodPost, "unlimited/activate", `{"seats":1}`); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("activate without balance %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, "unlimited/activate", `{"seats":6}`); rec.Code != 400 {
		t.Fatalf("activate seats 6 %d", rec.Code)
	}

	// No card service: 503.
	h2 := NewHandler(Deps{GatewayServiceToken: "gw", Store: store, Logger: zerolog.Nop()})
	req := httptest.NewRequest(http.MethodPost, PlansPrefix+"unlimited/checkout", bytes.NewReader([]byte(`{"mode":"monthly"}`)))
	req.Header.Set("Authorization", "Bearer gw")
	req.Header.Set(AccountIDHeader, "acct_c")
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || code(rec) != "plan_checkout_unavailable" {
		t.Fatalf("no card %d %s", rec.Code, rec.Body)
	}
}

func TestUnlimitedCheckoutBuyerEmailHeader(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	card := &fakeCard{}
	h := NewHandler(Deps{GatewayServiceToken: "gw", Store: store, Card: card, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	for name, tc := range map[string]struct {
		values []string
		want   string
	}{
		"none":      {nil, ""},
		"valid":     {[]string{"buyer@example.com"}, "buyer@example.com"},
		"two":       {[]string{"a@example.com", "b@example.com"}, ""},
		"display":   {[]string{"Bob <bob@example.com>"}, ""},
		"no at":     {[]string{"bob.example.com"}, ""},
		"spaces":    {[]string{" bob@example.com"}, ""},
		"two at":    {[]string{"a@b@example.com"}, ""},
		"too long":  {[]string{strings.Repeat("a", 250) + "@example.com"}, ""},
		"comma":     {[]string{"a@example.com,b@example.com"}, ""},
		"empty val": {[]string{""}, ""},
	} {
		req := httptest.NewRequest(http.MethodPost, PlansPrefix+"unlimited/checkout", bytes.NewReader([]byte(`{"mode":"monthly"}`)))
		req.Header.Set("Authorization", "Bearer gw")
		req.Header.Set(AccountIDHeader, "acct_c")
		for _, v := range tc.values {
			req.Header.Add(BuyerEmailHeader, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || card.checkout.BuyerEmail != tc.want {
			t.Errorf("%s: %d %s email=%q want %q", name, rec.Code, rec.Body, card.checkout.BuyerEmail, tc.want)
		}
	}
}

func TestUnlimitedCheckoutBuyerClientIPHeader(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	card := &fakeCard{}
	h := NewHandler(Deps{GatewayServiceToken: "gw", Store: store, Card: card, Logger: zerolog.Nop(), Now: func() time.Time { return now }})

	req := httptest.NewRequest(http.MethodPost, PlansPrefix+"unlimited/checkout", bytes.NewReader([]byte(`{"mode":"monthly","attribution":{"marketing_consent":true,"gclid":"g1"}}`)))
	req.Header.Set("Authorization", "Bearer gw")
	req.Header.Set(AccountIDHeader, "acct_ip_hdr")
	req.Header.Set(BuyerClientIPHeader, "1.1.1.1")
	req.Header.Set("User-Agent", "Mozilla/5.0 Test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || card.checkout.Attribution == nil || card.checkout.Attribution.ClientIP != "1.1.1.1" {
		t.Fatalf("expected consented ClientIP=1.1.1.1, status=%d attr=%+v body=%s", rec.Code, card.checkout.Attribution, rec.Body)
	}

	// Duplicate headers must be ignored.
	req2 := httptest.NewRequest(http.MethodPost, PlansPrefix+"unlimited/checkout", bytes.NewReader([]byte(`{"mode":"monthly","attribution":{"marketing_consent":true}}`)))
	req2.Header.Set("Authorization", "Bearer gw")
	req2.Header.Set(AccountIDHeader, "acct_ip_hdr")
	req2.Header.Add(BuyerClientIPHeader, "1.1.1.1")
	req2.Header.Add(BuyerClientIPHeader, "8.8.8.8")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || card.checkout.Attribution == nil || card.checkout.Attribution.ClientIP != "" {
		t.Fatalf("expected duplicate IP headers ignored, status=%d attr=%+v", rec2.Code, card.checkout.Attribution)
	}

	// Without marketing consent, ClientIP is stripped.
	req3 := httptest.NewRequest(http.MethodPost, PlansPrefix+"unlimited/checkout", bytes.NewReader([]byte(`{"mode":"monthly","attribution":{"marketing_consent":false}}`)))
	req3.Header.Set("Authorization", "Bearer gw")
	req3.Header.Set(AccountIDHeader, "acct_ip_hdr")
	req3.Header.Set(BuyerClientIPHeader, "1.1.1.1")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || card.checkout.Attribution == nil || card.checkout.Attribution.ClientIP != "" {
		t.Fatalf("expected unconsented ClientIP stripped, status=%d attr=%+v", rec3.Code, card.checkout.Attribution)
	}
}
