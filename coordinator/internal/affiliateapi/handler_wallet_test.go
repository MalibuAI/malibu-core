package affiliateapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/rs/zerolog"
)

func TestHandler_WalletOnlyIdentityAffiliateAndSelfReferral(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	verifyingContract, _ := payout.ParseAndCanonicalizeEIP55(payout.USDCContractAddressBase)

	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		VerifyingContract:   verifyingContract,
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	doReq := func(method, path, acct, chain, addr string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode json: %v", err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		req.Header.Set(AccountIDHeader, acct)
		if chain != "" {
			req.Header.Set(WalletChainHeader, chain)
		}
		if addr != "" {
			req.Header.Set(WalletAddressHeader, addr)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	solAddr := "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"
	_, evmAddr := keypairAndAddr(t)

	// Incomplete wallet identity headers fail closed with 400.
	badRec := doReq(http.MethodGet, "/internal/affiliate/me", "acct_sol_1", "solana", "", nil)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("partial wallet headers status = %d, want 400", badRec.Code)
	}

	// Solana wallet-only account initializes Starter affiliate code without GitHub user ID.
	solMe := doReq(http.MethodGet, "/internal/affiliate/me", "acct_sol_1", "solana", solAddr, nil)
	if solMe.Code != http.StatusOK {
		t.Fatalf("solana /me status=%d body=%s", solMe.Code, solMe.Body.String())
	}
	var solDash struct {
		Code     string `json:"code"`
		ShareURL string `json:"share_url"`
		Tier     string `json:"tier"`
	}
	_ = json.Unmarshal(solMe.Body.Bytes(), &solDash)
	if solDash.Code == "" || !strings.Contains(solDash.ShareURL, solDash.Code) || solDash.Tier != "starter" {
		t.Fatalf("unexpected solana affiliate dashboard: %+v", solDash)
	}

	// Separate account carrying the SAME Solana pubkey is rejected on attribution (403 self_referral).
	selfRec := doReq(http.MethodPost, "/internal/affiliate/attribute", "acct_sol_2", "solana", solAddr, map[string]string{
		"code":   solDash.Code,
		"source": "wallet_auth",
	})
	if selfRec.Code != http.StatusForbidden || !strings.Contains(selfRec.Body.String(), "self_referral") {
		t.Fatalf("expected 403 self_referral for matching Solana wallet, got %d body=%s", selfRec.Code, selfRec.Body.String())
	}

	// Distinct EVM wallet account is attributed cleanly & can inspect payout summary without GitHub.
	attrRec := doReq(http.MethodPost, "/internal/affiliate/attribute", "acct_evm_buyer", "evm", evmAddr, map[string]string{
		"code":   solDash.Code,
		"source": "wallet_auth",
	})
	if attrRec.Code != http.StatusOK || !strings.Contains(attrRec.Body.String(), `"attributed":true`) {
		t.Fatalf("expected EVM wallet buyer attribution to succeed, got %d body=%s", attrRec.Code, attrRec.Body.String())
	}
	payoutRec := doReq(http.MethodGet, "/internal/payout-account/summary", "acct_evm_buyer", "evm", evmAddr, nil)
	if payoutRec.Code != http.StatusOK {
		t.Fatalf("payout summary for wallet-only account failed: %d body=%s", payoutRec.Code, payoutRec.Body.String())
	}
}
