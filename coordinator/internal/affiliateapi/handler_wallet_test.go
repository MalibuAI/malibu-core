package affiliateapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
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

// TestHandler_PayoutWalletBindKeepsBoundWallet pins the payout wallet bind
// rule on the HTTP surface: the first bind succeeds, binding the bound wallet
// again succeeds, and a different wallet is refused with 409
// wallet_already_bound at both the challenge and the bind step, leaving the
// bound wallet in place.
func TestHandler_PayoutWalletBindKeepsBoundWallet(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	verifyingContract, _ := payout.ParseAndCanonicalizeEIP55(payout.USDCContractAddressBase)
	const account = "acct_bind_http"

	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		VerifyingContract:   verifyingContract,
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	post := func(acct, route string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode json: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, PayoutAccountPrefix+route, &buf)
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		req.Header.Set(AccountIDHeader, acct)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	type challenge struct {
		nonce string
		tsUtc uint64
	}
	requestChallenge := func(acct, wallet string) (*httptest.ResponseRecorder, challenge) {
		t.Helper()
		rec := post(acct, "wallet-challenge", map[string]string{"wallet": wallet})
		var resp struct {
			Challenge struct {
				Nonce string `json:"nonce"`
			} `json:"challenge"`
			TsUtc uint64 `json:"ts_utc"`
		}
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode challenge: %v", err)
			}
		}
		return rec, challenge{nonce: resp.Challenge.Nonce, tsUtc: resp.TsUtc}
	}
	mustChallenge := func(acct, wallet string) challenge {
		t.Helper()
		rec, ch := requestChallenge(acct, wallet)
		if rec.Code != http.StatusOK {
			t.Fatalf("challenge for %s status=%d body=%s", wallet, rec.Code, rec.Body.String())
		}
		return ch
	}
	bind := func(acct string, key *secp256k1.PrivateKey, wallet string, ch challenge) *httptest.ResponseRecorder {
		t.Helper()
		nonce32, err := payout.DecodeNonce32(ch.nonce)
		if err != nil {
			t.Fatalf("decode nonce: %v", err)
		}
		sig := signAccountWalletEIP712(t, key, payout.AccountWalletEIP712Inputs{
			AccountID:         acct,
			CanonicalAddr:     wallet,
			Chain:             "base-mainnet",
			Nonce32:           nonce32,
			TsUtc:             ch.tsUtc,
			VerifyingContract: verifyingContract,
		})
		return post(acct, "wallet", map[string]any{
			"wallet":    wallet,
			"chain":     "base-mainnet",
			"nonce":     ch.nonce,
			"ts_utc":    ch.tsUtc,
			"signature": sig,
		})
	}
	requireBound := func(step, want string) {
		t.Helper()
		got, err := store.AccountPayoutWalletFor(context.Background(), account)
		if err != nil || got == nil || got.WalletAddress != want {
			t.Fatalf("%s: bound wallet = %+v, %v; want %q", step, got, err, want)
		}
	}
	requireAlreadyBound := func(step string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"wallet_already_bound"`) {
			t.Fatalf("%s: status=%d body=%s, want 409 wallet_already_bound", step, rec.Code, rec.Body.String())
		}
	}

	keyA, walletA := keypairAndAddr(t)
	keyB, walletB := keypairAndAddr(t)

	// Both challenges are issued while no wallet is bound.
	firstA := mustChallenge(account, walletA)
	earlyB := mustChallenge(account, walletB)

	if rec := bind(account, keyA, walletA, firstA); rec.Code != http.StatusOK {
		t.Fatalf("first bind status=%d body=%s", rec.Code, rec.Body.String())
	}
	requireBound("first bind", walletA)

	// A different wallet is refused at the bind step, even with a valid
	// signature and a challenge issued before the first bind.
	requireAlreadyBound("bind of a different wallet", bind(account, keyB, walletB, earlyB))
	requireBound("after refused bind", walletA)

	// A different wallet gets no new challenge.
	rec, _ := requestChallenge(account, walletB)
	requireAlreadyBound("challenge for a different wallet", rec)

	// The bound wallet can be bound again.
	if rec := bind(account, keyA, walletA, mustChallenge(account, walletA)); rec.Code != http.StatusOK {
		t.Fatalf("repeat bind status=%d body=%s", rec.Code, rec.Body.String())
	}
	requireBound("repeat bind", walletA)

	// Another account can still bind its first wallet.
	const other = "acct_bind_http_other"
	if rec := bind(other, keyB, walletB, mustChallenge(other, walletB)); rec.Code != http.StatusOK {
		t.Fatalf("first bind for a second account status=%d body=%s", rec.Code, rec.Body.String())
	}
	requireBound("after second account bind", walletA)
}

// TestHandler_PayoutWalletBlankStoredAddressCountsAsUnbound pins that a stored
// payout wallet row with a blank address blocks neither the challenge nor the
// bind.
func TestHandler_PayoutWalletBlankStoredAddressCountsAsUnbound(t *testing.T) {
	rl, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatalf("open requestlog store: %v", err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	store, err := billing.NewStore(rl.DB())
	if err != nil {
		t.Fatalf("open billing store: %v", err)
	}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	verifyingContract, _ := payout.ParseAndCanonicalizeEIP55(payout.USDCContractAddressBase)
	const account = "acct_blank_http"

	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		VerifyingContract:   verifyingContract,
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})
	post := func(route string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode json: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, PayoutAccountPrefix+route, &buf)
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		req.Header.Set(AccountIDHeader, account)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// The lookup creates the affiliate tables; then store a blank address.
	if got, err := store.AccountPayoutWalletFor(context.Background(), account); err != nil || got != nil {
		t.Fatalf("AccountPayoutWalletFor before seed = %+v, %v; want nil, nil", got, err)
	}
	if _, err := rl.DB().ExecContext(context.Background(), `
INSERT INTO account_payout_wallets (account_id, wallet_address, chain, nonce, sig_hex, digest_hex, bound_at_utc)
VALUES (?, '  ', 'base-mainnet', '0x00', '0xsig', '0xdig', ?)`, account, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("seed blank row: %v", err)
	}

	key, wallet := keypairAndAddr(t)
	chRec := post("wallet-challenge", map[string]string{"wallet": wallet})
	if chRec.Code != http.StatusOK {
		t.Fatalf("challenge status=%d body=%s", chRec.Code, chRec.Body.String())
	}
	var ch struct {
		Challenge struct {
			Nonce string `json:"nonce"`
		} `json:"challenge"`
		TsUtc uint64 `json:"ts_utc"`
	}
	if err := json.Unmarshal(chRec.Body.Bytes(), &ch); err != nil {
		t.Fatalf("decode challenge: %v", err)
	}
	nonce32, err := payout.DecodeNonce32(ch.Challenge.Nonce)
	if err != nil {
		t.Fatalf("decode nonce: %v", err)
	}
	sig := signAccountWalletEIP712(t, key, payout.AccountWalletEIP712Inputs{
		AccountID:         account,
		CanonicalAddr:     wallet,
		Chain:             "base-mainnet",
		Nonce32:           nonce32,
		TsUtc:             ch.TsUtc,
		VerifyingContract: verifyingContract,
	})
	bindRec := post("wallet", map[string]any{
		"wallet":    wallet,
		"chain":     "base-mainnet",
		"nonce":     ch.Challenge.Nonce,
		"ts_utc":    ch.TsUtc,
		"signature": sig,
	})
	if bindRec.Code != http.StatusOK {
		t.Fatalf("bind status=%d body=%s", bindRec.Code, bindRec.Body.String())
	}
	got, err := store.AccountPayoutWalletFor(context.Background(), account)
	if err != nil || got == nil || got.WalletAddress != wallet {
		t.Fatalf("bound wallet = %+v, %v; want %q", got, err, wallet)
	}
}
