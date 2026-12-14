package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

func sellerMarketTestConfig(t *testing.T, ledgerStatus int) config.Config {
	t.Helper()
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer svc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if ledgerStatus != http.StatusOK {
			w.WriteHeader(ledgerStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"seller_account_id": body["seller_account_id"], "recent_earnings": []any{}})
	}))
	t.Cleanup(coord.Close)
	cfg := config.Default()
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Coordinator.ServiceToken = "svc-token"
	cfg.SellerMarketplace = config.SellerMarketplaceConfig{Enabled: true, AllowSharedEgress: true, DBPath: filepath.Join(t.TempDir(), "seller.db")}
	return cfg
}

func setSellerVaultEnv(t *testing.T) {
	t.Helper()
	t.Setenv(sellermarket.EnvVaultKEK, base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	t.Setenv(sellermarket.EnvVaultFingerprintKEK, base64.StdEncoding.EncodeToString([]byte(strings.Repeat("f", 32))))
}

func TestOpenSellerMarketStartsWhenChecksPass(t *testing.T) {
	setSellerVaultEnv(t)
	cfg := sellerMarketTestConfig(t, http.StatusOK)
	sm, stop, err := openSellerMarket(context.Background(), cfg, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if sm.Store == nil || sm.Vault == nil || sm.Book == nil || sm.Prober == nil || sm.Ledger == nil || sm.Client == nil {
		t.Fatalf("incomplete runtime: %+v", sm)
	}
	if sm.Book.Stats().LastReloadOK.IsZero() {
		t.Fatal("order book must have loaded before the marketplace starts")
	}
}

func TestOpenSellerMarketFailsClosed(t *testing.T) {
	t.Run("coordinator ledger down", func(t *testing.T) {
		setSellerVaultEnv(t)
		cfg := sellerMarketTestConfig(t, http.StatusNotFound)
		if _, _, err := openSellerMarket(context.Background(), cfg, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "seller ledger") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("no vault key", func(t *testing.T) {
		t.Setenv(sellermarket.EnvVaultKEK, "")
		cfg := sellerMarketTestConfig(t, http.StatusOK)
		if _, _, err := openSellerMarket(context.Background(), cfg, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "vault") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("no service token", func(t *testing.T) {
		setSellerVaultEnv(t)
		cfg := sellerMarketTestConfig(t, http.StatusOK)
		cfg.Coordinator.ServiceToken = ""
		if _, _, err := openSellerMarket(context.Background(), cfg, http.DefaultClient); err == nil {
			t.Fatal("a missing service token must keep the marketplace off")
		}
	})
}
