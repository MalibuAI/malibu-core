package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

type signupsSummaryBody struct {
	GeneratedAt string   `json:"generated_at"`
	Days        int      `json:"days"`
	Sources     []string `json:"sources"`
	AllTime     struct {
		Total    int            `json:"total"`
		BySource map[string]int `json:"by_source"`
	} `json:"all_time"`
	Daily []struct {
		Date     string         `json:"date"`
		Total    int            `json:"total"`
		BySource map[string]int `json:"by_source"`
	} `json:"daily"`
}

func getSignupsSummary(t *testing.T, h http.Handler, query, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/signups/summary"+query, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	return resp
}

func TestAdminSignupsSummary(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 30, 0, 0, time.UTC)
	h, store, _, _ := newTestHarness(t, &countingOAuth{}, WithNow(func() time.Time { return now }))
	ctx := context.Background()
	seed := []struct {
		id, provider string
		at           time.Time
	}{
		{"old-gh", "github", time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)},
		{"d0-instant-a", "instant_email", time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)},
		{"d0-subsecond", "github", time.Date(2026, 12, 15, 0, 0, 0, 500_000_000, time.UTC)},
		{"d0-wallet", "evm", time.Date(2026, 12, 15, 23, 59, 59, 999_000_000, time.UTC)},
		{"d2-instant", "instant_email", time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)},
		{"d2-google", "google", time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)},
		{"d2-sol", "solana", time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)},
		{"d2-legacy", "legacy_rail", time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)},
		{"before-window", "github", time.Date(2026, 12, 14, 23, 59, 59, 0, time.UTC)},
	}
	for _, ev := range seed {
		if err := store.RecordSignupEvent(ctx, storage.SignupEvent{
			EventID: "signup_" + ev.id, AccountID: "acct_" + ev.id, ClientIP: "198.51.100.9", Provider: ev.provider, CreatedAt: ev.at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, bearer := range []string{"", "wrong"} {
		if resp := getSignupsSummary(t, h, "", bearer); resp.Code != http.StatusUnauthorized {
			t.Fatalf("bearer %q status=%d", bearer, resp.Code)
		}
	}
	for _, q := range []string{"?days=0", "?days=367", "?days=x", "?days=-1"} {
		if resp := getSignupsSummary(t, h, q, "operator-key"); resp.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d", q, resp.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/signups/summary", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d", resp.Code)
	}

	resp = getSignupsSummary(t, h, "?days=3", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if cc := resp.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control=%q", cc)
	}
	body := resp.Body.String()
	for _, leak := range []string{"198.51.100", "acct_", "signup_", "legacy_rail"} {
		if strings.Contains(body, leak) {
			t.Fatalf("summary leaks %q: %s", leak, body)
		}
	}
	var out signupsSummaryBody
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Days != 3 || strings.Join(out.Sources, ",") != "instant,oauth,wallet,other" {
		t.Fatalf("days=%d sources=%v", out.Days, out.Sources)
	}
	if out.AllTime.Total != len(seed) {
		t.Fatalf("all_time total=%d want %d", out.AllTime.Total, len(seed))
	}
	wantAll := map[string]int{"instant": 2, "oauth": 4, "wallet": 2, "other": 1}
	for k, v := range wantAll {
		if out.AllTime.BySource[k] != v {
			t.Fatalf("all_time by_source=%v want %v", out.AllTime.BySource, wantAll)
		}
	}
	if len(out.Daily) != 3 {
		t.Fatalf("daily len=%d: %+v", len(out.Daily), out.Daily)
	}
	want := []struct {
		date     string
		total    int
		bySource map[string]int
	}{
		{"2026-12-15", 3, map[string]int{"instant": 1, "oauth": 1, "wallet": 1, "other": 0}},
		{"2026-12-16", 0, map[string]int{"instant": 0, "oauth": 0, "wallet": 0, "other": 0}},
		{"2026-12-17", 4, map[string]int{"instant": 1, "oauth": 1, "wallet": 1, "other": 1}},
	}
	for i, w := range want {
		d := out.Daily[i]
		if d.Date != w.date || d.Total != w.total || len(d.BySource) != 4 {
			t.Fatalf("daily[%d]=%+v want %+v", i, d, w)
		}
		for k, v := range w.bySource {
			if d.BySource[k] != v {
				t.Fatalf("daily[%d] by_source=%v want %v", i, d.BySource, w.bySource)
			}
		}
	}

	// Default window is 30 days ending today.
	resp = getSignupsSummary(t, h, "", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("default status=%d", resp.Code)
	}
	out = signupsSummaryBody{}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Days != 30 || len(out.Daily) != 30 || out.Daily[0].Date != "2026-11-18" || out.Daily[29].Date != "2026-12-17" {
		t.Fatalf("default window days=%d len=%d first=%s", out.Days, len(out.Daily), out.Daily[0].Date)
	}
	windowTotal := 0
	for _, d := range out.Daily {
		windowTotal += d.Total
	}
	if windowTotal != len(seed)-1 {
		t.Fatalf("30-day total=%d want %d", windowTotal, len(seed)-1)
	}
}
