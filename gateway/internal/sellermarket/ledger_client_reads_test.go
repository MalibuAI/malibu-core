package sellermarket

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLedgerClientAccountsConfigAndFrozen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer svc" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case LedgerPathAccounts:
			_ = json.NewEncoder(w).Encode(map[string]any{"accounts": []any{
				map[string]any{"seller_account_id": "a", "track": "partner", "trust_level": nil, "frozen": false},
				map[string]any{"seller_account_id": "b", "track": "open", "trust_level": "established", "frozen": true},
			}})
		case LedgerPathConfig:
			_ = json.NewEncoder(w).Encode(map[string]any{"hold_hours": map[string]any{"new": 72, "established": 24, "trusted": 0}, "payout_cap_24h_credits": map[string]any{"new": 5}})
		}
	}))
	defer srv.Close()
	c, err := NewLedgerClient(srv.URL, func() string { return "svc" }, nil)
	if err != nil {
		t.Fatal(err)
	}
	accts, err := c.Accounts(context.Background())
	if err != nil || len(accts) != 2 || accts[0].Level() != "" || accts[1].Level() != SellerLevelEstablished || !accts[1].Frozen {
		t.Fatalf("Accounts = %+v, %v", accts, err)
	}
	cfg, err := c.Config(context.Background())
	if err != nil || cfg.HoldHours.New != 72 || cfg.HoldHours.Established != 24 || cfg.PayoutCap24hCredits.New != 5 {
		t.Fatalf("Config = %+v, %v", cfg, err)
	}
	bad, _ := NewLedgerClient(srv.URL, func() string { return "" }, nil)
	if _, err := bad.Accounts(context.Background()); err == nil {
		t.Fatal("no token must fail")
	}

	// 423 seller_frozen passes through with fixed text only.
	e := mapLedgerError(http.StatusLocked, []byte(`{"error":{"code":"seller_frozen","message":"operator note: suspected stolen key"}}`))
	le, _ := e.(*LedgerError)
	if le == nil || le.Status != http.StatusLocked || le.Code != "seller_frozen" || strings.Contains(le.Message, "operator") {
		t.Fatalf("frozen mapping = %+v", e)
	}
}

// Contract: these bodies are json.Marshal output of the Coordinator's
// SellerEarningsSummary, SellerLedgerPublicConfig and GET accounts response
// (coordinator/internal/billing), captured verbatim. A renamed or retyped
// Coordinator field must break this test, not decode silently to zero.
func TestLedgerWireContractWithCoordinator(t *testing.T) {
	const summary = `{"seller_account_id":"acct_x","pending_credits":0,"available_credits":0,"total_earned_credits":0,"in_flight_credits":0,"paid_credits":0,"min_payout_credits":0,"hold_window_hours":72,"recent_earnings":[],"track":"open","trust_level":"new","frozen":true,"frozen_reason":"operator note","next_mature_at_utc":"2026-12-18T00:00:00Z","voided_credits":5,"payout_cap_24h_credits":0}`
	const config = `{"hold_hours":{"new":72,"established":24,"trusted":0},"payout_cap_24h_credits":{"new":25000000,"established":150000000,"trusted":500000000}}`
	const accounts = `{"accounts":[{"seller_account_id":"acct_p","track":"partner","trust_level":null,"frozen":false},{"seller_account_id":"acct_o","track":"open","trust_level":"new","frozen":true}]}`
	strict := func(body string, out any) {
		t.Helper()
		dec := json.NewDecoder(strings.NewReader(body))
		if err := dec.Decode(out); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
	}
	var sum LedgerSummary
	strict(summary, &sum)
	if !sum.Frozen || sum.Track != SellerTrackOpen || sum.TrustLevel == nil || *sum.TrustLevel != SellerLevelNew || sum.HoldWindowHours != 72 ||
		sum.NextMatureAtUTC == nil || *sum.NextMatureAtUTC != "2026-12-18T00:00:00Z" || sum.VoidedCredits != 5 {
		t.Fatalf("summary = %+v", sum)
	}
	if raw, _ := json.Marshal(sum); strings.Contains(string(raw), "operator note") {
		t.Fatalf("frozen_reason decoded: %s", raw)
	}
	var cfg LedgerConfig
	strict(config, &cfg)
	if cfg.HoldHours != (LedgerLevelValues{New: 72, Established: 24}) || cfg.PayoutCap24hCredits.Trusted != 500_000_000 {
		t.Fatalf("config = %+v", cfg)
	}
	var acc struct {
		Accounts []LedgerAccount `json:"accounts"`
	}
	strict(accounts, &acc)
	if len(acc.Accounts) != 2 || acc.Accounts[0].Level() != "" || acc.Accounts[0].Track != SellerTrackPartner || !acc.Accounts[1].Frozen || acc.Accounts[1].Level() != SellerLevelNew {
		t.Fatalf("accounts = %+v", acc.Accounts)
	}
}
