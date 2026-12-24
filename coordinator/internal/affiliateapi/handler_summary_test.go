package affiliateapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

func openSummaryStore(t *testing.T) (*billing.Store, *sql.DB) {
	t.Helper()
	rl, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	store, err := billing.NewStore(rl.DB())
	if err != nil {
		t.Fatal(err)
	}
	return store, rl.DB()
}

func insertReadyPayout(t *testing.T, db *sql.DB, providerID string, credits int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO ledger_payout_ready (
		provider_id, window_start_utc, window_end_utc, cadence_days, source_credit_count,
		gross_credits, provider_credits, operator_credits, min_payout_credits, idempotency_key, created_at_utc
	) VALUES (?, '2026-12-01T00:00:00Z', '2026-12-08T00:00:00Z', 7, 1, ?, ?, 0, 0, ?, '2026-12-08T00:00:00Z')`,
		providerID, credits, credits, "k-"+providerID); err != nil {
		t.Fatal(err)
	}
}

func insertPendingCredit(t *testing.T, db *sql.DB, requestID, providerID string, credits, quarantined int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO ledger_request_credits (
		request_id, attempt_n, provider_id, ts_utc, model, status, stream, usage_source,
		prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits,
		provider_share_bps, provider_credits, quarantined, created_at_utc
	) VALUES (?, 0, ?, '2026-12-09T00:00:00Z', 'model-a', 200, 0, 'provider_reported', 1, 1, 1000000, ?, 10000, ?, ?, '2026-12-09T00:00:00Z')`,
		requestID, providerID, credits, credits, quarantined); err != nil {
		t.Fatal(err)
	}
}

func getSummary(t *testing.T, store *billing.Store, owned func(context.Context, int64) ([]string, error), hw func(string) (string, bool)) (int, map[string]any) {
	t.Helper()
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		OwnedProviderIDs:    owned,
		ProviderHardware:    hw,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC) },
	})
	req := httptest.NewRequest(http.MethodGet, "/internal/payout-account/summary", nil)
	req.Header.Set("Authorization", "Bearer gw-secret-token")
	req.Header.Set(AccountIDHeader, "acct_node")
	req.Header.Set(GitHubUserIDHeader, "777")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return rec.Code, body
}

func wantFields(t *testing.T, body, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
}

func TestPayoutSummary_ReportsUnverifiedNodesSeparately(t *testing.T) {
	store, db := openSummaryStore(t)
	insertReadyPayout(t, db, "mac-ok", 2_000_000)
	insertReadyPayout(t, db, "mac-offline", 5_000_000)
	insertReadyPayout(t, db, "cvm-other", 9_000_000)
	insertReadyPayout(t, db, "not-mine", 11_000_000)
	insertPendingCredit(t, db, "r1", "mac-ok", 300_000, 0)
	insertPendingCredit(t, db, "r2", "mac-offline", 700_000, 0)
	insertPendingCredit(t, db, "r3", "mac-offline", 900_000, 1) // quarantined

	owned := func(context.Context, int64) ([]string, error) {
		return []string{"mac-ok", "mac-offline", "cvm-other"}, nil
	}
	code, body := getSummary(t, store, owned, func(pid string) (string, bool) {
		switch pid {
		case "mac-ok":
			return "apple_silicon", true
		case "cvm-other":
			return "other", true
		}
		return "", false
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%v", code, body)
	}
	wantFields(t, body, map[string]any{
		"node_provider_eligible":          true,
		"node_withdrawable_usdc":          "2.000000",
		"node_pending_usdc":               "0.300000",
		"total_withdrawable_usdc":         "2.000000",
		"unverified_node_count":           float64(1),
		"unverified_node_ready_usdc":      "5.000000",
		"unverified_node_ready_credits":   float64(5_000_000),
		"unverified_node_pending_credits": float64(700_000),
		"unverified_node_pending_usdc":    "0.700000",
	})

	// A class recorded earlier keeps an offline node verified.
	if err := store.RecordProviderHardwareClass(context.Background(), "mac-offline", "apple_silicon", time.Now()); err != nil {
		t.Fatal(err)
	}
	_, body = getSummary(t, store, owned, nil)
	wantFields(t, body, map[string]any{
		"node_withdrawable_usdc":     "7.000000",
		"unverified_node_count":      float64(0),
		"unverified_node_ready_usdc": "0.000000",
	})
}

func TestPayoutSummary_OnlyUnverifiedNodeStaysIneligible(t *testing.T) {
	store, db := openSummaryStore(t)
	insertReadyPayout(t, db, "mac-offline", 5_000_000)
	_, body := getSummary(t, store, func(context.Context, int64) ([]string, error) { return []string{"mac-offline"}, nil }, nil)
	wantFields(t, body, map[string]any{
		"eligible":                   false,
		"node_provider_eligible":     false,
		"total_withdrawable_usdc":    "0.000000",
		"unverified_node_count":      float64(1),
		"unverified_node_ready_usdc": "5.000000",
	})
}

func TestPayoutSummary_LookupFailureIsNotZeroEarnings(t *testing.T) {
	check := func(t *testing.T, code int, body map[string]any) {
		t.Helper()
		errBody, _ := body["error"].(map[string]any)
		if code != http.StatusServiceUnavailable || errBody["code"] != "payout_summary_unavailable" {
			t.Fatalf("status = %d body=%v, want 503 payout_summary_unavailable", code, body)
		}
	}
	t.Run("ownership", func(t *testing.T) {
		store, _ := openSummaryStore(t)
		code, body := getSummary(t, store, func(context.Context, int64) ([]string, error) { return nil, errors.New("db busy") }, nil)
		check(t, code, body)
	})
	t.Run("unverified earnings", func(t *testing.T) {
		store, db := openSummaryStore(t)
		if _, err := db.Exec(`ALTER TABLE ledger_payout_ready RENAME COLUMN provider_credits TO provider_credits_gone`); err != nil {
			t.Fatal(err)
		}
		code, body := getSummary(t, store, func(context.Context, int64) ([]string, error) { return []string{"mac-offline"}, nil }, nil)
		check(t, code, body)
	})
	t.Run("hardware", func(t *testing.T) {
		store, db := openSummaryStore(t)
		if _, err := db.Exec(`DROP TABLE provider_verified_hardware`); err != nil {
			t.Fatal(err)
		}
		code, body := getSummary(t, store, func(context.Context, int64) ([]string, error) { return []string{"mac-offline"}, nil }, nil)
		check(t, code, body)
	})
}
