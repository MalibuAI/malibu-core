package routedbilling

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestRoutedBillingServiceCacheWrite(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"anthropic/claude-sonnet-5.5": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	admit := func(reqID, model string, cacheWrite bool) admitResponse {
		t.Helper()
		rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
			AccountID:            "acct-1",
			RequestID:            reqID,
			Model:                model,
			Funding:              "prepaid",
			MaxPromptTokensBound: 100_000,
			MaxOutputTokensBound: 10_000,
			CacheWrite:           cacheWrite,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("admit %s: %d %s", reqID, rec.Code, rec.Body.String())
		}
		var out admitResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	plain := admit("req-plain", "anthropic/claude-sonnet-5.5", false)
	if plain.PromptCacheWritePPM != 0 || plain.BoundCredits != 120 {
		t.Fatalf("plain admit=%+v, want ppm 0 bound 120", plain)
	}
	def := admit("req-default", "anthropic/claude-sonnet-5.5", true)
	// (100_000*1250 + 10_000*2000)/1e6 = 145.
	if def.PromptCacheWritePPM != 1_250_000 || def.BoundCredits != 145 {
		t.Fatalf("default admit=%+v, want ppm 1.25e6 bound 145", def)
	}
	rec := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID:                 def.HoldID,
		PromptTokens:           100_000,
		CachedPromptTokens:     0,
		CacheWritePromptTokens: 80_000,
		CompletionTokens:       0,
		SettleReason:           "completed",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body.String())
	}
	var closed closeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &closed); err != nil {
		t.Fatal(err)
	}
	// (20_000*1000 + 80_000*1250)/1e6 = 120.
	if closed.GrossCredits != 120 || closed.CacheWritePromptTokens != 80_000 || closed.PromptCacheWriteRatePerMtok != 1250 {
		t.Fatalf("close=%+v, want gross 120 write 80000 rate 1250", closed)
	}

	// A late admit asking for cache writes is refused.
	svc.cfg.LateAdmit = config.RoutedLateAdmitConfig{Enabled: true, MaxCredits: 1_000}
	store.SetRoutedLateAdmitEnabled(true)
	body := lateBody("acct-1", "req-late-cw", svcLateHold, 1)
	body["model"] = "anthropic/claude-sonnet-5.5"
	body["cache_write"] = true
	rec = doReq(t, svc, "svc-token-test", "late-admit", body)
	if rec.Code != http.StatusBadRequest || errCode(t, rec.Body.Bytes()) != "invalid_request" || !strings.Contains(rec.Body.String(), "cache_write") {
		t.Fatalf("late admit with cache_write: %d %s", rec.Code, rec.Body.String())
	}
}
