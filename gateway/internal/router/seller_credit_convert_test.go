package router

import (
	"net/http"
	"strings"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

func TestSellerAPIConvertCreditsProxyGuardsAndRateLimit(t *testing.T) {
	e := newSellerAPIEnv(t, true)

	// 1. Wallet-only ml_seller_ bearer is refused with 403 seller_credit_convert_requires_console_account (no Coordinator call).
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, nonce, sig := e.signedChallenge(t, priv)
	st, out := e.do(t, http.MethodPost, "/v1/seller/auth/keys", "", map[string]any{"address": addr, "nonce": nonce, "signature": sig, "label": "Malibu Console"})
	if st != http.StatusCreated {
		t.Fatalf("mint seller key: %d %v", st, out)
	}
	walletKey, _ := out["api_key"].(string)
	st, out = e.do(t, http.MethodPost, "/v1/seller/payouts/convert-credits", walletKey, map[string]any{"idempotency_key": "idem-wallet-1", "amount_credits": 100_000})
	if st != http.StatusForbidden || errCode(out) != "seller_credit_convert_requires_console_account" {
		t.Fatalf("wallet-only convert: got %d %v, want 403 seller_credit_convert_requires_console_account", st, out)
	}

	// 2. Input validation & strict JSON (rejects unknown seller_account_id field).
	for _, body := range []map[string]any{
		{"idempotency_key": ""},
		{"idempotency_key": "has space"},
		{"idempotency_key": "ok-key", "amount_credits": 0},
		{"idempotency_key": "ok-key", "amount_credits": -5},
		{"idempotency_key": "ok-key", "seller_account_id": "acct_victim"},
	} {
		if st, _ := e.do(t, http.MethodPost, "/v1/seller/payouts/convert-credits", e.console, body); st != http.StatusBadRequest {
			t.Fatalf("invalid body %v: got %d, want 400", body, st)
		}
	}

	// 3. Valid Console bearer converts cleanly, increments metric, and forwards authenticated account ID.
	beforeMetric := sellerMetrics.creditConversions.Load()
	st, out = e.do(t, http.MethodPost, "/v1/seller/payouts/convert-credits", e.console, map[string]any{
		"idempotency_key": "idem-console-1", "amount_credits": 250_000,
	})
	if st != http.StatusOK {
		t.Fatalf("convert-credits: %d %v", st, out)
	}
	if out["conversion_id"] != "scv_test1" || out["amount_credits"] != float64(250_000) || out["amount_usdc"] != 0.25 || out["promo_grant_id"] != "seller_conv:scv_test1" {
		t.Fatalf("unexpected convert response: %v", out)
	}
	if sellerMetrics.creditConversions.Load() != beforeMetric+1 {
		t.Fatalf("creditConversions metric did not increment")
	}
	if body := sellerMetricsBody(t, e.h); !strings.Contains(body, "gateway_seller_credit_conversions_total ") {
		t.Fatalf("missing gateway_seller_credit_conversions_total in /metrics")
	}
	e.mu.Lock()
	last := e.ledger[len(e.ledger)-1]
	e.mu.Unlock()
	if last["path"] != sellermarket.LedgerPathConvertCredits || last["idempotency_key"] != "idem-console-1" || last["amount_credits"] != float64(250_000) {
		t.Fatalf("unexpected coordinator call: %v", last)
	}

	// 4. Rate limit (5/min shared payout budget): 4 more succeed, 6th returns 429 seller_withdraw_rate_limited.
	for i := 0; i < 4; i++ {
		if st, out := e.do(t, http.MethodPost, "/v1/seller/payouts/convert-credits", e.console, map[string]any{"idempotency_key": "idem-rl-" + string(rune('a'+i))}); st != http.StatusOK {
			t.Fatalf("call %d: %d %v", i+2, st, out)
		}
	}
	if st, out := e.do(t, http.MethodPost, "/v1/seller/payouts/convert-credits", e.console, map[string]any{"idempotency_key": "idem-rl-over"}); st != http.StatusTooManyRequests || errCode(out) != "seller_withdraw_rate_limited" {
		t.Fatalf("6th call: got %d %v, want 429 seller_withdraw_rate_limited", st, out)
	}

	// 5. GET /v1/seller/earnings and GET /v1/seller/payouts both expose converted_usdc.
	for _, path := range []string{"/v1/seller/earnings", "/v1/seller/payouts"} {
		st, out := e.do(t, http.MethodGet, path, e.console, nil)
		if st != http.StatusOK {
			t.Fatalf("%s: %d %v", path, st, out)
		}
		if _, ok := out["converted_usdc"]; !ok {
			t.Fatalf("%s missing converted_usdc: %v", path, out)
		}
	}
}
