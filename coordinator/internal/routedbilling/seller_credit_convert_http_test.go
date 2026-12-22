package routedbilling

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func TestSellerLedgerHTTPConvertCredits(t *testing.T) {
	rs, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "sl-conv.db"))
	if err != nil {
		t.Fatalf("requestlog.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	st, err := billing.NewStore(rs.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if _, err := st.SeedSellerPartnerTracks(context.Background(), nil, true, t0); err != nil {
		t.Fatalf("SeedSellerPartnerTracks: %v", err)
	}
	svc := New(Config{GatewayServiceToken: "gw-secret-token"}, st)
	svc.now = func() time.Time { return t0 }
	h := WithSellerAccounts(svc, "op-secret-token")

	// Unauthenticated -> 401
	if rec := doSLReq(t, h, http.MethodPost, "", "convert-credits", map[string]any{"seller_account_id": "acct_1", "idempotency_key": "k1"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", rec.Code)
	}
	// Synthetic wallet-only seller ID -> 403 seller_credit_convert_requires_console_account
	rec := doSLReq(t, h, http.MethodPost, "gw-secret-token", "convert-credits", map[string]any{"seller_account_id": "seller_wallet_1111111111111111111111111111111111111111", "idempotency_key": "k1"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wallet-only status = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	// No matured balance -> 409 seller_payout_insufficient_available
	rec = doSLReq(t, h, http.MethodPost, "gw-secret-token", "convert-credits", map[string]any{"seller_account_id": "acct_1", "idempotency_key": "k1", "amount_credits": 50_000})
	if rec.Code != http.StatusConflict {
		t.Fatalf("empty balance status = %d body=%s, want 409", rec.Code, rec.Body.String())
	}
	// Frozen seller -> 423 seller_frozen
	if _, err := st.FreezeSeller(context.Background(), billing.SellerFreeze{SellerAccountID: "acct_frozen", CaseID: "c1", Reason: "test", Actor: billing.SellerActorOperator}, true, t0); err != nil {
		t.Fatalf("FreezeSeller: %v", err)
	}
	rec = doSLReq(t, h, http.MethodPost, "gw-secret-token", "convert-credits", map[string]any{"seller_account_id": "acct_frozen", "idempotency_key": "k-frz", "amount_credits": 50_000})
	if rec.Code != http.StatusLocked {
		t.Fatalf("frozen status = %d body=%s, want 423", rec.Code, rec.Body.String())
	}
}
