package plansapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestPlansUnlimitedBusyBehaviorRoute(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{GatewayServiceToken: "gw-secret-token", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	do := func(method, account, body string) (*httptest.ResponseRecorder, map[string]any) {
		req := httptest.NewRequest(method, PlansPrefix+"unlimited/busy-behavior", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		if account != "" {
			req.Header.Set(AccountIDHeader, account)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}
	errCode := func(out map[string]any) string {
		e, _ := out["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}

	rec, out := do(http.MethodGet, "acct_busy", "")
	if rec.Code != http.StatusOK || out["busy_behavior"] != "wait" || out["slow_lane_overflow"] != false {
		t.Fatalf("default GET = %d %v", rec.Code, out)
	}
	rec, out = do(http.MethodPut, "acct_busy", `{"busy_behavior":"payg_overflow","slow_lane_overflow":true}`)
	if rec.Code != http.StatusOK || out["busy_behavior"] != "payg_overflow" || out["slow_lane_overflow"] != true {
		t.Fatalf("PUT overflow = %d %v", rec.Code, out)
	}
	rec, out = do(http.MethodGet, "acct_busy", "")
	if rec.Code != http.StatusOK || out["busy_behavior"] != "payg_overflow" || out["slow_lane_overflow"] != true {
		t.Fatalf("GET after PUT = %d %v", rec.Code, out)
	}
	// Another account is untouched.
	if _, other := do(http.MethodGet, "acct_other", ""); other["busy_behavior"] != "wait" {
		t.Fatalf("other account = %v", other)
	}
	rec, out = do(http.MethodPut, "acct_busy", `{"busy_behavior":"fail_fast"}`)
	if rec.Code != http.StatusOK || out["busy_behavior"] != "fail_fast" || out["slow_lane_overflow"] != false {
		t.Fatalf("PUT fail_fast = %d %v", rec.Code, out)
	}

	for _, tc := range []struct {
		body string
		code string
	}{
		{``, "invalid_busy_behavior"},
		{`{}`, "invalid_busy_behavior"},
		{`{"busy_behavior":null}`, "invalid_busy_behavior"},
		{`{"busy_behavior":"no_limit"}`, "invalid_busy_behavior"},
		{`{"busy_behavior":"Wait"}`, "invalid_busy_behavior"},
		{`{"busy_behavior":"wait","slow_lane_overflow":true}`, "invalid_busy_behavior"},
		{`{"busy_behavior":"wait","max_wait_s":600}`, "invalid_json"},
		{`{"busy_behavior":1}`, "invalid_json"},
		{`{"busy_behavior":"wait"} {}`, "invalid_json"},
		{`[]`, "invalid_json"},
	} {
		rec, out := do(http.MethodPut, "acct_busy", tc.body)
		if rec.Code != http.StatusBadRequest || errCode(out) != tc.code {
			t.Fatalf("PUT %q = %d %v, want 400 %s", tc.body, rec.Code, out, tc.code)
		}
	}
	if _, out := do(http.MethodGet, "acct_busy", ""); out["busy_behavior"] != "fail_fast" {
		t.Fatalf("refused PUTs must not change the setting: %v", out)
	}
	if rec, _ := do(http.MethodPost, "acct_busy", `{"busy_behavior":"wait"}`); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, PUT" {
		t.Fatalf("POST = %d Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	if rec, out := do(http.MethodGet, "", ""); rec.Code != http.StatusBadRequest || errCode(out) != "invalid_account" {
		t.Fatalf("missing account = %d %v", rec.Code, out)
	}
	req := httptest.NewRequest(http.MethodGet, PlansPrefix+"unlimited/busy-behavior", nil)
	req.Header.Set(AccountIDHeader, "acct_busy")
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, req)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer = %d", unauth.Code)
	}
}
