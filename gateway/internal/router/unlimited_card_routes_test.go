package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGatewayProxiesUnlimitedCardRoutes(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var accts []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		accts = append(accts, r.Header.Get(affiliateAccountHeader))
		mu.Unlock()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_card_buyer")
	routes := []string{"checkout", "cancel", "resume", "seats", "portal", "activate"}
	for _, r := range routes {
		req := httptest.NewRequest(http.MethodPost, "/v1/plans/unlimited/"+r, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(affiliateAccountHeader, "acct_spoofed")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST unlimited/%s status=%d body=%s", r, rec.Code, rec.Body.String())
		}
	}
	// GET is not proxied for the write routes.
	req := httptest.NewRequest(http.MethodGet, "/v1/plans/unlimited/checkout", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("GET unlimited/checkout must not succeed, got %d", rec.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != len(routes) {
		t.Fatalf("upstream calls=%v", paths)
	}
	for i, r := range routes {
		if paths[i] != "/internal/plans/unlimited/"+r || accts[i] != "acct_card_buyer" {
			t.Fatalf("route %s: path=%q acct=%q", r, paths[i], accts[i])
		}
	}
}

func TestSetUnlimitedLaneHeaders(t *testing.T) {
	h := http.Header{}
	reset := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	setUnlimitedLaneHeaders(h, routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: "slow", UnlimitedDailyResetMs: reset.UnixMilli()})
	if h.Get("X-Malibu-Priority") != "slow" || h.Get("X-Malibu-Daily-Reset-At") != "2026-12-18T13:00:00Z" {
		t.Fatalf("slow lane headers %v", h)
	}
	setUnlimitedLaneHeaders(h, routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: "fast"})
	if h.Get("X-Malibu-Priority") != "fast" || h.Get("X-Malibu-Daily-Reset-At") != "" {
		t.Fatalf("fast lane without reset %v", h)
	}
	setUnlimitedLaneHeaders(h, routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: ""})
	if h.Get("X-Malibu-Priority") != "" {
		t.Fatalf("a missing lane must not be reported %v", h)
	}
	setUnlimitedLaneHeaders(h, routedBillingAdmitResponse{UnlimitedApplied: false, UnlimitedLane: "slow"})
	if h.Get("X-Malibu-Priority") != "" || h.Get("X-Malibu-Daily-Reset-At") != "" {
		t.Fatalf("non-plan traffic must carry no lane headers %v", h)
	}
}

// The slow-lane debt early warning (SPEC-005 I.13a) is sent only on a
// slow-lane plan admit in the warning band, and cleared on every other
// admit so a models-fallback candidate never inherits it.
func TestSetUnlimitedLaneHeadersDebtWarning(t *testing.T) {
	h := http.Header{}
	setUnlimitedLaneHeaders(h, routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: "slow", UnlimitedDebtPct: 72, UnlimitedDebtWarning: true})
	if got := h.Get("X-Malibu-Slow-Lane-Debt"); got != "72" {
		t.Fatalf("warning band: X-Malibu-Slow-Lane-Debt = %q, want 72 (%v)", got, h)
	}
	for _, tc := range []struct {
		name string
		resp routedBillingAdmitResponse
	}{
		{"below the warning band", routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: "slow", UnlimitedDebtPct: 40}},
		{"older coordinator", routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: "slow"}},
		{"fast lane", routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: "fast", UnlimitedDebtPct: 90, UnlimitedDebtWarning: true}},
		{"no lane", routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedDebtPct: 90, UnlimitedDebtWarning: true}},
		{"not plan traffic", routedBillingAdmitResponse{UnlimitedLane: "slow", UnlimitedDebtPct: 90, UnlimitedDebtWarning: true}},
	} {
		h.Set("X-Malibu-Slow-Lane-Debt", "72")
		setUnlimitedLaneHeaders(h, tc.resp)
		if got := h.Get("X-Malibu-Slow-Lane-Debt"); got != "" {
			t.Fatalf("%s: X-Malibu-Slow-Lane-Debt = %q, want none", tc.name, got)
		}
	}
	// Above the ceiling the percent is reported as is, capped at 1000.
	setUnlimitedLaneHeaders(h, routedBillingAdmitResponse{UnlimitedApplied: true, UnlimitedLane: "slow", UnlimitedDebtPct: 5000, UnlimitedDebtWarning: true})
	if got := h.Get("X-Malibu-Slow-Lane-Debt"); got != "1000" {
		t.Fatalf("capped percent = %q, want 1000", got)
	}
}

var unlimitedTestResetAt = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

func unlimitedLaneFor(unl bool) string {
	if unl {
		return "slow"
	}
	return ""
}

func unlimitedResetFor(unl bool) int64 {
	if unl {
		return unlimitedTestResetAt.UnixMilli()
	}
	return 0
}

func TestUnlimitedInferenceCarriesLaneHeaders(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	rec := e.do(unlimitedTestModel, "hi", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlimited request %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Malibu-Priority") != "slow" || rec.Header().Get("X-Malibu-Daily-Reset-At") != "2026-12-18T09:00:00Z" {
		t.Fatalf("lane headers missing: %v", rec.Header())
	}
	rec = e.do(paygTestModel, "hi", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("payg request %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Malibu-Priority") != "" || rec.Header().Get("X-Malibu-Daily-Reset-At") != "" {
		t.Fatalf("PAYG response must not carry lane headers: %v", rec.Header())
	}
}
