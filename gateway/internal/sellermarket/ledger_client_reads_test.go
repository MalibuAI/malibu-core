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
