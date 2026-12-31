package plansapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestPassWaitlistFacts(t *testing.T) {
	created := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for header, want := range map[string]int{"true": 1, "false": 0, "": -1, "yes": -1} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set(PassEligibleHeader, header)
		r.Header.Set(PassAccountCreatedHeader, created.Format(time.RFC3339))
		if f := passWaitlistFacts(r); f.Eligible != want || !f.AccountCreatedAt.Equal(created) {
			t.Fatalf("%q: %+v", header, f)
		}
	}
}

func TestPassWaitlistNoticesRoute(t *testing.T) {
	ctx, now := context.Background(), time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	store := openTestBillingStore(t)
	cfg := store.PassPlanConfig()
	cfg.WaitlistEnabled, cfg.Line.Enabled = true, true
	store.SetPassPlanConfig(cfg)
	if err := store.JoinPassWaitlist(ctx, "acct_w", "pass", "", billing.PassWaitlistFacts{Eligible: 1}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RunPassWaitlist(ctx, now); err != nil {
		t.Fatal(err)
	}
	h := NewPassWaitlistNoticesHandler(UnlimitedNudgeDeps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	for _, tc := range []struct {
		method, query, key string
		code               int
		has                string
	}{
		{http.MethodGet, "?kind=other", "gw-tok", http.StatusOK, `"account_id":"acct_w","kind":"joined","tier":"pass","position":1`},
		{http.MethodGet, "?kind=other&after_id=1", "gw-tok", http.StatusOK, `"notices":[]`},
		{http.MethodGet, "", "other", http.StatusUnauthorized, ""},
		{http.MethodPost, "", "gw-tok", http.StatusMethodNotAllowed, ""},
		{http.MethodGet, "?kind=check", "gw-tok", http.StatusOK, `"notices":[]`},
		{http.MethodGet, "?kind=sale", "gw-tok", http.StatusOK, `"notices":[]`},
		{http.MethodGet, "", "gw-tok", http.StatusBadRequest, ""},
		{http.MethodGet, "?kind=other&limit=501", "gw-tok", http.StatusBadRequest, ""},
	} {
		r := httptest.NewRequest(tc.method, PassWaitlistNoticesPath+tc.query, nil)
		r.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.has) {
			t.Fatalf("%+v: %d %s", tc, w.Code, w.Body.String())
		}
	}
}

func TestPassWaitlistRoute(t *testing.T) {
	now := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	store := openTestBillingStore(t)
	cfg := store.PassPlanConfig()
	cfg.WaitlistEnabled, cfg.Line.Enabled = true, true
	store.SetPassPlanConfig(cfg)
	h := NewHandler(Deps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	call := func(method, body string) (int, string) {
		r := httptest.NewRequest(method, PlansPrefix+"pass/waitlist", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer gw-tok")
		r.Header.Set(AccountIDHeader, "acct_w")
		r.Header.Set(PassEligibleHeader, "false")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := call(http.MethodGet, ""); code != http.StatusOK || !strings.Contains(body, `"tiers":[]`) {
		t.Fatalf("not joined: %d %s", code, body)
	}
	if code, body := call(http.MethodPost, `{"tier":"pass_plus"}`); code != http.StatusOK {
		t.Fatalf("join: %d %s", code, body)
	}
	if code, body := call(http.MethodGet, ""); code != http.StatusOK || !strings.Contains(body, `"eligible":false`) ||
		!strings.Contains(body, `"tier":"pass_plus","state":"waiting","position":0,"waiting":0`) {
		t.Fatalf("joined: %d %s", code, body)
	}
	if _, body := call(http.MethodGet, ""); !strings.Contains(body, `"email_missing":true`) {
		t.Fatalf("no email: %s", body)
	}
	if code, body := call(http.MethodPost, `{"tier":"pass_plus","email":"not an email"}`); code != http.StatusBadRequest || !strings.Contains(body, "pass_email_invalid") {
		t.Fatalf("bad email: %d %s", code, body)
	}
	if code, _ := call(http.MethodPost, `{"tier":"pass_plus","email":"a@example.com"}`); code != http.StatusOK {
		t.Fatalf("add email: %d", code)
	}
	if _, body := call(http.MethodGet, ""); !strings.Contains(body, `"email_missing":false`) {
		t.Fatalf("email: %s", body)
	}
	if code, _ := call(http.MethodDelete, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("delete: %d", code)
	}
}
