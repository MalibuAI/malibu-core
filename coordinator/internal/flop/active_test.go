package flop

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-ss58"
	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"
)

const testBridgeSecret = "test-bridge-proof-secret-stage2"

func signTestBridgeProof(t *testing.T, secret string, p BridgeProofPayload) string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(encoded))
	return encoded + "." + hex.EncodeToString(mac.Sum(nil))
}

func setupActiveTestBillingDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "billing_test.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	stmts := []string{
		`CREATE TABLE routed_billing_charges (
			charge_id INTEGER PRIMARY KEY AUTOINCREMENT,
			hold_id TEXT NOT NULL UNIQUE,
			request_id TEXT NOT NULL UNIQUE,
			account_id TEXT NOT NULL,
			model TEXT NOT NULL,
			normalized_model TEXT NOT NULL,
			funding TEXT NOT NULL,
			day TEXT NOT NULL,
			gross_credits INTEGER NOT NULL,
			settle_reason TEXT NOT NULL,
			charged_at TEXT NOT NULL
		)`,
		`CREATE TABLE promo_credit_charges (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id TEXT NOT NULL,
			request_id TEXT NOT NULL,
			source_type TEXT NOT NULL,
			gross_credits INTEGER NOT NULL,
			promo_credits INTEGER NOT NULL,
			usdc_credits INTEGER NOT NULL,
			created_at_utc TEXT NOT NULL
		)`,
		`CREATE TABLE provider_ownership (
			provider_id TEXT PRIMARY KEY,
			github_user_id INTEGER NOT NULL,
			claimed_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE provider_payout_addresses (
			provider_id TEXT NOT NULL,
			chain TEXT NOT NULL,
			address TEXT NOT NULL
		)`,
		`CREATE TABLE referral_issuers (
			issuer_id TEXT PRIMARY KEY,
			provider_id TEXT,
			code_type TEXT NOT NULL DEFAULT 'P'
		)`,
		`CREATE TABLE referral_redemptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			issuer_id TEXT NOT NULL,
			provider_id TEXT NOT NULL
		)`,
		`CREATE TABLE account_github_links (
			account_id TEXT PRIMARY KEY,
			github_user_id INTEGER NOT NULL
		)`,
		`CREATE TABLE allowance_grants (
			account_id TEXT NOT NULL,
			day TEXT NOT NULL,
			github_user_id INTEGER NOT NULL
		)`,
		`CREATE TABLE prepaid_payments (
			payer TEXT NOT NULL,
			nonce TEXT NOT NULL,
			account_id TEXT NOT NULL
		)`,
		`CREATE TABLE account_payout_wallets (
			account_id TEXT PRIMARY KEY,
			wallet_address TEXT NOT NULL
		)`,
		`CREATE TABLE account_wallet_links (
			account_id TEXT NOT NULL,
			chain TEXT NOT NULL,
			wallet_address TEXT NOT NULL,
			wallet_key TEXT NOT NULL
		)`,
		`CREATE TABLE affiliate_attributions (
			referred_account_id TEXT PRIMARY KEY,
			referrer_account_id TEXT NOT NULL,
			referral_code TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE provider_bootstrap_identities (
			provider_id TEXT PRIMARY KEY,
			receipt_pubkey BLOB NOT NULL,
			confirmed_at TEXT,
			operator_revoked_at TEXT,
			expires_at TEXT
		)`,
		`CREATE TABLE provider_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			provider_id TEXT NOT NULL,
			revoked_at TEXT
		)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec schema: %v", err)
		}
	}
	return db
}

func insertTestRoutedCharge(t *testing.T, db *sql.DB, holdID, reqID, acctID, model, normModel, funding, day string, gross, promo int64, reason string) {
	t.Helper()
	if normModel == "" {
		normModel = billing.NormalizeModelKey(model)
	}
	if _, err := db.Exec(`
		INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day, gross_credits, settle_reason, charged_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		holdID, reqID, acctID, model, normModel, funding, day, gross, reason, day+"T12:00:00Z",
	); err != nil {
		t.Fatalf("insert routed charge: %v", err)
	}
	if promo > 0 || funding == "prepaid" {
		usdc := gross - promo
		if usdc < 0 {
			usdc = 0
		}
		if _, err := db.Exec(`
			INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
			VALUES (?, ?, 'routed', ?, ?, ?, ?)`,
			acctID, reqID, gross, promo, usdc, day+"T12:00:00Z",
		); err != nil {
			t.Fatalf("insert promo charge: %v", err)
		}
	}
}

func TestActiveRoutedExecutionProofBillingAndRates(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dayStr := "2026-12-09"
	billingDB := setupActiveTestBillingDB(t)

	mBridgeAddr, mBridgePub, mBridgeSk := testMinerKey(t, "active-bridge")
	mNativeAddr, mNativePub, mNativeSk := testMinerKey(t, "active-native")
	mBridgeHex := ss58.CanonicalPubkeyHex(mBridgePub)
	mNativeHex := ss58.CanonicalPubkeyHex(mNativePub)

	// Snapshot server so Service.Refresh populates the leaderboard before active attribution.
	snapBody, _ := json.Marshal(CatalogSnapshot{
		GeneratedAt: now.Format(time.RFC3339),
		Miners: []SnapshotMiner{
			validSnapshotMiner(mBridgeAddr, "https://198-51-100-10.sslip.io"),
			validSnapshotMiner(mNativeAddr, "https://198-51-101-20.sslip.io"),
		},
	})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(snapBody)
	}))
	defer catSrv.Close()

	store := NewMemoryStore()
	svc := NewService(Config{
		CatalogURL:        catSrv.URL,
		HTTPClient:        catSrv.Client(),
		Store:             store,
		BridgeProofSecret: testBridgeSecret,
		BillingReadDB:     billingDB,
		Now:               func() time.Time { return now },
	})
	svc.skipURLValidationForTest = true

	// Claim mBridge under acct_claim_bridge (no SPEC-022 provider -> 5x).
	ch1, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mBridgeAddr, Action: ActionClaim}, "acct_claim_bridge", 501)
	_, err := svc.ClaimMiner(context.Background(), ClaimRequest{
		SS58Address: mBridgeAddr, Nonce: ch1.Nonce, Signature: signTestMessage(t, mBridgeSk, mBridgePub, []byte(ch1.Message), false),
	}, "acct_claim_bridge", 501)
	if err != nil {
		t.Fatalf("claim bridge miner: %v", err)
	}

	// Claim mNative under acct_claim_native (gh=502), who owns an active confirmed SPEC-022 provider -> 10x.
	ch2, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mNativeAddr, Action: ActionClaim}, "acct_claim_native", 502)
	_, err = svc.ClaimMiner(context.Background(), ClaimRequest{
		SS58Address: mNativeAddr, Nonce: ch2.Nonce, Signature: signTestMessage(t, mNativeSk, mNativePub, []byte(ch2.Message), false),
	}, "acct_claim_native", 502)
	if err != nil {
		t.Fatalf("claim native miner: %v", err)
	}
	if _, err := billingDB.Exec(`INSERT INTO provider_ownership (provider_id, github_user_id) VALUES ('mac-spec022-1', 502)`); err != nil {
		t.Fatal(err)
	}
	if _, err := billingDB.Exec(`INSERT INTO provider_bootstrap_identities (provider_id, receipt_pubkey, confirmed_at) VALUES ('mac-spec022-1', ?, '2026-12-01T00:00:00Z')`, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}

	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	h := NewHandler(svc, "gw-internal-secret", zerolog.Nop())

	postExec := func(bearer string, req RoutedExecutionRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPost, "/internal/flop/routed-execution", bytes.NewReader(b))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// 1. Unauthorized bearer -> 401.
	if rec := postExec("wrong", RoutedExecutionRequest{RequestID: "r1", Proof: "x"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 2. Tampered proof & expired replay proof -> 400.
	validProofBridge := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mBridgeHex, MinerSS58: mBridgeAddr, ChannelID: "0xch1", SettleTx: "0xtx1", FlopGN: 10, PromptTokens: 10, CompletionTokens: 5, TS: now.Unix(),
	})
	if rec := postExec("gw-internal-secret", RoutedExecutionRequest{RequestID: "r1", Proof: validProofBridge + "00"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("tampered proof expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	expiredProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mBridgeHex, MinerSS58: mBridgeAddr, ChannelID: "0xch_exp", SettleTx: "0xtx_exp", TS: now.Add(-30 * time.Minute).Unix(),
	})
	if rec := postExec("gw-internal-secret", RoutedExecutionRequest{RequestID: "r_exp", Proof: expiredProof}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expired proof expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Bridge miner 5x attribution with partial promo credit:
	// gross = 400,000 ($0.40), promo = 100,000 ($0.10) => paid_usdc_credits = 300,000 ($0.30) => 1,500 pts (1,500,000,000 micro).
	insertTestRoutedCharge(t, billingDB, "hold_b1", "req_b1", "acct_buyer_1", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 400_000, 100_000, "completed")
	recB1 := postExec("gw-internal-secret", RoutedExecutionRequest{
		RequestID: "req_b1", HoldID: "hold_b1", Proof: validProofBridge, Model: "Qwen/Qwen3-14B",
	})
	if recB1.Code != http.StatusOK {
		t.Fatalf("req_b1 status=%d body=%s", recB1.Code, recB1.Body.String())
	}
	var respB1 RoutedExecutionResponse
	_ = json.Unmarshal(recB1.Body.Bytes(), &respB1)
	if respB1.PaidUSDCCredits != 300_000 || respB1.AwardedPointsMicro != 1_500*PointsMicroPerPoint || respB1.Track != TrackActiveMalibuRouted {
		t.Fatalf("unexpected req_b1 response: %+v", respB1)
	}

	// 4. Idempotent duplicate request_id returns 200 Duplicate=true and awards 0 additional points.
	recDup := postExec("gw-internal-secret", RoutedExecutionRequest{
		RequestID: "req_b1", HoldID: "hold_b1", Proof: validProofBridge, Model: "Qwen/Qwen3-14B",
	})
	if recDup.Code != http.StatusOK {
		t.Fatalf("dup status=%d", recDup.Code)
	}
	var respDup RoutedExecutionResponse
	_ = json.Unmarshal(recDup.Body.Bytes(), &respDup)
	if !respDup.Duplicate || respDup.AwardedPointsMicro != 0 {
		t.Fatalf("expected duplicate=true, 0 points, got %+v", respDup)
	}

	// 5. Replaying same channel_id + settle_tx under a new request_id must fail with 409 Conflict.
	insertTestRoutedCharge(t, billingDB, "hold_b2", "req_b2", "acct_buyer_2", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if rec := postExec("gw-internal-secret", RoutedExecutionRequest{
		RequestID: "req_b2", HoldID: "hold_b2", Proof: validProofBridge, Model: "Qwen/Qwen3-14B",
	}); rec.Code != http.StatusConflict {
		t.Fatalf("replayed channel expected 409, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Native SPEC-022 claimant gets 10x (10,000 pts / $1.00).
	// paid_usdc_credits = 200,000 ($0.20) => 2,000 pts (2,000,000,000 micro).
	insertTestRoutedCharge(t, billingDB, "hold_n1", "req_n1", "acct_buyer_1", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 200_000, 0, "completed")
	proofNative := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mNativeHex, MinerSS58: mNativeAddr, ChannelID: "0xchn1", SettleTx: "0xtxn1", FlopGN: 20, PromptTokens: 15, CompletionTokens: 10, TS: now.Unix(),
	})
	recN1 := postExec("gw-internal-secret", RoutedExecutionRequest{
		RequestID: "req_n1", HoldID: "hold_n1", Proof: proofNative, Model: "Qwen/Qwen3-14B",
	})
	if recN1.Code != http.StatusOK {
		t.Fatalf("req_n1 status=%d body=%s", recN1.Code, recN1.Body.String())
	}
	var respN1 RoutedExecutionResponse
	_ = json.Unmarshal(recN1.Body.Bytes(), &respN1)
	if respN1.AwardedPointsMicro != 2_000*PointsMicroPerPoint || respN1.Track != TrackActiveVerified022 || respN1.ActiveTier != ActiveTierNative {
		t.Fatalf("unexpected 10x native response: %+v", respN1)
	}

	// 7. Non-qualifying billing modes (allowance, demo, 100% promo, non-completed) earn 0 pts.
	nonQualifying := []struct {
		id, acct, funding, reason string
		gross, promo              int64
	}{
		{"req_allow", "acct_buyer_1", "allowance", "completed", 500_000, 0},
		{"req_demo", "demo:1.2.3.4", "prepaid", "completed", 500_000, 0},
		{"req_promo", "acct_buyer_1", "prepaid", "completed", 500_000, 500_000},
		{"req_incomplete", "acct_buyer_1", "prepaid", "completed_without_usage", 500_000, 0},
	}
	for i, tc := range nonQualifying {
		insertTestRoutedCharge(t, billingDB, "hold_"+tc.id, tc.id, tc.acct, "Qwen/Qwen3-14B", "qwen/qwen3-14b", tc.funding, dayStr, tc.gross, tc.promo, tc.reason)
		p := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
			PubkeyHex: mBridgeHex, MinerSS58: mBridgeAddr, ChannelID: "0xch_nq_" + string(rune('a'+i)), SettleTx: "0xtx_nq_" + string(rune('a'+i)), TS: now.Unix(),
		})
		rec := postExec("gw-internal-secret", RoutedExecutionRequest{RequestID: tc.id, HoldID: "hold_" + tc.id, Proof: p, Model: "Qwen/Qwen3-14B"})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", tc.id, rec.Code, rec.Body.String())
		}
		var resp RoutedExecutionResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.AwardedPointsMicro != 0 {
			t.Fatalf("%s expected 0 pts, got %+v", tc.id, resp)
		}
	}

	// 8. Live leaderboard snapshot reflects the active points and tiers immediately.
	snap, err := svc.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Summary.ActiveNativeMiners != 1 || snap.Summary.ActiveBridgeMiners != 1 {
		t.Fatalf("expected 1 native and 1 bridge miner in summary, got %+v", snap.Summary)
	}
	if snap.Miners[0].SS58Address != mNativeAddr || snap.Miners[0].ActiveTier != ActiveTierNative || snap.Miners[0].ActivePoints < 2000 {
		t.Fatalf("expected native miner ranked #1 with >=2000 active pts, got %+v", snap.Miners[0])
	}
}

func TestActiveSelfDealingAndConcentrationCap(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dayStr := "2026-12-09"
	billingDB := setupActiveTestBillingDB(t)

	// Two miners in the same /24 org_cluster: m1 claimed by gh=701 (acct_claim1), m2 unclaimed!
	m1Addr, m1Pub, m1Sk := testMinerKey(t, "cluster-1")
	m2Addr, m2Pub, _ := testMinerKey(t, "cluster-2")
	m2Hex := ss58.CanonicalPubkeyHex(m2Pub)

	store := NewMemoryStore()
	svc := NewService(Config{
		Store:             store,
		BridgeProofSecret: testBridgeSecret,
		BillingReadDB:     billingDB,
		Now:               func() time.Time { return now },
	})

	// Populate cluster state in store.
	if err := store.PersistRefresh(context.Background(), []MinerUpsert{
		{PubkeyHex: ss58.CanonicalPubkeyHex(m1Pub), SS58Address: m1Addr, OrgClusterID: "cluster-A", WashStatus: WashClean},
		{PubkeyHex: m2Hex, SS58Address: m2Addr, OrgClusterID: "cluster-A", WashStatus: WashClean},
	}, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}

	// Claim m1 under acct_claim1 (gh=701).
	ch, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: m1Addr, Action: ActionClaim}, "acct_claim1", 701)
	if _, err := svc.ClaimMiner(context.Background(), ClaimRequest{
		SS58Address: m1Addr, Nonce: ch.Nonce, Signature: signTestMessage(t, m1Sk, m1Pub, []byte(ch.Message), false),
	}, "acct_claim1", 701); err != nil {
		t.Fatal(err)
	}

	// Wire self-dealing edges:
	// - acct_self_acct = acct_claim1 (direct account match)
	// - acct_self_gh has github_user_id = 701
	// - acct_self_wallet paid from 0xdeadbeef, which is also payout wallet of provider owned by gh=701
	// - acct_self_ref owns provider p_buyer_ref, which is in referral cluster of p_claim_ref (owned by gh=701)
	for _, q := range []string{
		`INSERT INTO account_github_links (account_id, github_user_id) VALUES ('acct_self_gh', 701)`,
		`INSERT INTO provider_ownership (provider_id, github_user_id) VALUES ('p_claim_ref', 701), ('p_buyer_ref', 888)`,
		`INSERT INTO provider_payout_addresses (provider_id, chain, address) VALUES ('p_claim_ref', 'base', '0xDeAdBeEf')`,
		`INSERT INTO prepaid_payments (payer, nonce, account_id) VALUES ('0xdeadbeef', 'n1', 'acct_self_wallet')`,
		`INSERT INTO account_github_links (account_id, github_user_id) VALUES ('acct_self_ref', 888)`,
		`INSERT INTO referral_issuers (issuer_id, provider_id, code_type) VALUES ('iss_1', 'p_claim_ref', 'P')`,
		`INSERT INTO referral_redemptions (issuer_id, provider_id) VALUES ('iss_1', 'p_buyer_ref')`,
		`CREATE TABLE account_closures (account_id TEXT PRIMARY KEY)`,
		`INSERT INTO account_closures VALUES ('acct_closed')`,
	} {
		if _, err := billingDB.Exec(q); err != nil {
			t.Fatalf("exec self-deal fixture %q: %v", q, err)
		}
	}

	// acct_closed has no links left. All 5 buyers routing to m2 (which is unclaimed, but in cluster-A with m1!) MUST earn 0 pts!
	for i, acct := range []string{"acct_claim1", "acct_self_gh", "acct_self_wallet", "acct_self_ref", "acct_closed"} {
		reqID := "sd_" + acct
		insertTestRoutedCharge(t, billingDB, "hold_"+reqID, reqID, acct, "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 1_000_000, 0, "completed")
		proof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
			PubkeyHex: m2Hex, MinerSS58: m2Addr, ChannelID: "0xsd_" + string(rune('a'+i)), SettleTx: "0xtxsd_" + string(rune('a'+i)), TS: now.Unix(),
		})
		resp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
			RequestID: reqID, HoldID: "hold_" + reqID, Proof: proof, Model: "Qwen/Qwen3-14B",
		})
		if err != nil {
			t.Fatalf("RecordRoutedExecution(%s): %v", reqID, err)
		}
		if resp.AwardedPointsMicro != 0 || resp.ZeroReason != "self_dealing" {
			t.Fatalf("%s expected 0 pts (self_dealing), got %+v", acct, resp)
		}
	}

	// Single-buyer concentration cap:
	// Clean buyer_1 routes $1.00 (5,000 pts @ 5x) to m2 -> capped at 2,500 pts/day!
	insertTestRoutedCharge(t, billingDB, "hold_c1a", "req_c1a", "acct_clean_1", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 1_000_000, 0, "completed")
	respC1a, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_c1a",
		HoldID:    "hold_c1a",
		Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
			PubkeyHex: m2Hex, MinerSS58: m2Addr, ChannelID: "0xc1a", SettleTx: "0xtc1a", TS: now.Unix(),
		}),
		Model: "Qwen/Qwen3-14B",
	})
	if err != nil {
		t.Fatal(err)
	}
	if respC1a.AwardedPointsMicro != MaxSingleBuyerMinerDailyMicro || !respC1a.CappedByBuyerLimit {
		t.Fatalf("expected 2,500 pts concentration cap, got %+v", respC1a)
	}

	// Second request from acct_clean_1 same day -> 0 pts (remaining cap = 0).
	insertTestRoutedCharge(t, billingDB, "hold_c1b", "req_c1b", "acct_clean_1", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	respC1b, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_c1b",
		HoldID:    "hold_c1b",
		Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
			PubkeyHex: m2Hex, MinerSS58: m2Addr, ChannelID: "0xc1b", SettleTx: "0xtc1b", TS: now.Unix(),
		}),
		Model: "Qwen/Qwen3-14B",
	})
	if err != nil {
		t.Fatal(err)
	}
	if respC1b.AwardedPointsMicro != 0 || !respC1b.CappedByBuyerLimit {
		t.Fatalf("expected 0 pts after hitting 2,500 cap, got %+v", respC1b)
	}

	// Clean buyer_2 ($0.10 -> 500 pts) and clean buyer_3 ($0.10 -> 500 pts) reach 3 distinct paying buyers!
	// (Note: the 4 self-dealing accounts earlier did NOT count toward the 3 distinct paying buyers!)
	for i, acct := range []string{"acct_clean_2", "acct_clean_3"} {
		reqID := "req_" + acct
		insertTestRoutedCharge(t, billingDB, "hold_"+reqID, reqID, acct, "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
		resp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
			RequestID: reqID,
			HoldID:    "hold_" + reqID,
			Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
				PubkeyHex: m2Hex, MinerSS58: m2Addr, ChannelID: "0xclean_" + string(rune('a'+i)), SettleTx: "0xtclean_" + string(rune('a'+i)), TS: now.Unix(),
			}),
			Model: "Qwen/Qwen3-14B",
		})
		if err != nil || resp.AwardedPointsMicro != 500*PointsMicroPerPoint {
			t.Fatalf("%s expected 500 pts, got resp=%+v err=%v", acct, resp, err)
		}
	}

	// Now with 3 distinct paying accounts, clean buyer_1 can earn uncapped active points (> 2,500 pts/day)!
	insertTestRoutedCharge(t, billingDB, "hold_c1c", "req_c1c", "acct_clean_1", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 1_000_000, 0, "completed")
	respC1c, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_c1c",
		HoldID:    "hold_c1c",
		Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
			PubkeyHex: m2Hex, MinerSS58: m2Addr, ChannelID: "0xc1c", SettleTx: "0xtc1c", TS: now.Unix(),
		}),
		Model: "Qwen/Qwen3-14B",
	})
	if err != nil {
		t.Fatal(err)
	}
	if respC1c.AwardedPointsMicro != 5_000*PointsMicroPerPoint || respC1c.CappedByBuyerLimit {
		t.Fatalf("expected uncapped 5,000 pts with >=3 distinct buyers, got %+v", respC1c)
	}
}

func TestActiveSelfDealingBaseHDOmnibusVsVerifiedWallet(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dayStr := "2026-12-09"
	billingDB := setupActiveTestBillingDB(t)

	m1Addr, m1Pub, m1Sk := testMinerKey(t, "base-hd-omnibus-1")
	m1Hex := ss58.CanonicalPubkeyHex(m1Pub)
	store := NewMemoryStore()
	svc := NewService(Config{
		Store:             store,
		BridgeProofSecret: testBridgeSecret,
		BillingReadDB:     billingDB,
		Now:               func() time.Time { return now },
	})
	if err := store.PersistRefresh(context.Background(), []MinerUpsert{
		{PubkeyHex: m1Hex, SS58Address: m1Addr, OrgClusterID: "cluster-hd", WashStatus: WashClean},
	}, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	ch, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: m1Addr, Action: ActionClaim}, "acct_claim_hd", 901)
	if _, err := svc.ClaimMiner(context.Background(), ClaimRequest{
		SS58Address: m1Addr, Nonce: ch.Nonce, Signature: signTestMessage(t, m1Sk, m1Pub, []byte(ch.Message), false),
	}, "acct_claim_hd", 901); err != nil {
		t.Fatal(err)
	}

	const exchangeHotWallet = "0x1111111111111111111111111111111111111111"
	const claimantVerifiedWallet = "0x2222222222222222222222222222222222222222"
	for _, q := range []string{
		// Both claimant and acct_buyer_ok deposited via Base HD from the same exchange hot wallet -> NOT self-dealing.
		`INSERT INTO prepaid_payments (payer, nonce, account_id) VALUES ('` + exchangeHotWallet + `', 'tx:base_hd:0x11:0xaa', 'acct_claim_hd')`,
		`INSERT INTO prepaid_payments (payer, nonce, account_id) VALUES ('` + exchangeHotWallet + `', 'tx:base_hd:0x22:0xbb', 'acct_buyer_ok')`,
		// Claimant has a verified payout wallet, and acct_buyer_self deposited via Base HD from that verified wallet -> SELF-DEALING.
		`INSERT INTO account_payout_wallets (account_id, wallet_address) VALUES ('acct_claim_hd', '` + claimantVerifiedWallet + `')`,
		`INSERT INTO prepaid_payments (payer, nonce, account_id) VALUES ('` + claimantVerifiedWallet + `', 'tx:base_hd:0x33:0xcc', 'acct_buyer_self')`,
	} {
		if _, err := billingDB.Exec(q); err != nil {
			t.Fatalf("exec %s: %v", q, err)
		}
	}

	insertTestRoutedCharge(t, billingDB, "hold_hd_ok", "req_hd_ok", "acct_buyer_ok", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 1_000_000, 0, "completed")
	respOK, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_hd_ok",
		HoldID:    "hold_hd_ok",
		Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
			PubkeyHex: m1Hex, MinerSS58: m1Addr, ChannelID: "0xhd_ok", SettleTx: "0xtx_hd_ok", TS: now.Unix(),
		}),
		Model: "Qwen/Qwen3-14B",
	})
	if err != nil || respOK.AwardedPointsMicro == 0 || respOK.ZeroReason == "self_dealing" {
		t.Fatalf("expected shared Base HD exchange omnibus hot wallet NOT to trigger self-dealing, got resp=%+v err=%v", respOK, err)
	}

	insertTestRoutedCharge(t, billingDB, "hold_hd_self", "req_hd_self", "acct_buyer_self", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 1_000_000, 0, "completed")
	respSelf, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_hd_self",
		HoldID:    "hold_hd_self",
		Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
			PubkeyHex: m1Hex, MinerSS58: m1Addr, ChannelID: "0xhd_self", SettleTx: "0xtx_hd_self", TS: now.Unix(),
		}),
		Model: "Qwen/Qwen3-14B",
	})
	if err != nil || respSelf.AwardedPointsMicro != 0 || respSelf.ZeroReason != "self_dealing" {
		t.Fatalf("expected Base HD deposit from claimant's verified payout wallet to trigger self_dealing, got resp=%+v err=%v", respSelf, err)
	}
}

func TestBridgeTelemetryEndpointScoringAndRefresh(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	dayStr := "2026-12-28"
	billingDB := setupActiveTestBillingDB(t)

	mCleanAddr, mCleanPub, mCleanSk := testMinerKey(t, "telemetry-clean-1")
	mClean2Addr, mClean2Pub, _ := testMinerKey(t, "telemetry-clean-2")
	mOptAddr, mOptPub, mOptSk := testMinerKey(t, "telemetry-optout")
	mWashAddr, mWashPub, _ := testMinerKey(t, "telemetry-wash")

	mCleanHex := ss58.CanonicalPubkeyHex(mCleanPub)
	mClean2Hex := ss58.CanonicalPubkeyHex(mClean2Pub)
	mOptHex := ss58.CanonicalPubkeyHex(mOptPub)
	mWashHex := ss58.CanonicalPubkeyHex(mWashPub)

	washMiner := validSnapshotMiner(mWashAddr, "https://198-51-103-40.sslip.io")
	washMiner.Reliability.GNTotal = 100
	washMiner.Reliability.PaidFLOP = 5000 // triggers wash_paid_per_gn_outlier

	snapBody, _ := json.Marshal(CatalogSnapshot{
		GeneratedAt: now.Format(time.RFC3339),
		Miners: []SnapshotMiner{
			validSnapshotMiner(mCleanAddr, "https://198-51-100-10.sslip.io"),
			validSnapshotMiner(mClean2Addr, "https://198-51-101-20.sslip.io"),
			validSnapshotMiner(mOptAddr, "https://198-51-102-30.sslip.io"),
			washMiner,
		},
	})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(snapBody)
	}))
	defer catSrv.Close()

	store := NewMemoryStore()
	svc := NewService(Config{
		CatalogURL:        catSrv.URL,
		HTTPClient:        catSrv.Client(),
		Store:             store,
		BridgeProofSecret: testBridgeSecret,
		BillingReadDB:     billingDB,
		Now:               func() time.Time { return now },
	})
	svc.skipURLValidationForTest = true

	// Opt out mOptAddr via signed sr25519 opt-out challenge.
	optCh, err := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mOptAddr, Action: ActionOptOut}, "", 0)
	if err != nil {
		t.Fatalf("IssueChallenge opt-out: %v", err)
	}
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{
		SS58Address: mOptAddr,
		Nonce:       optCh.Nonce,
		Signature:   signTestMessage(t, mOptSk, mOptPub, []byte(optCh.Message), false),
		Action:      ActionOptOut,
	}); err != nil {
		t.Fatalf("OptOutOrReenroll: %v", err)
	}

	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	h := NewHandler(svc, "gw-internal-secret", zerolog.Nop())

	postTelemetry := func(method string, req BridgeTelemetryRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		r := httptest.NewRequest(method, "/internal/flop/bridge-telemetry", bytes.NewReader(b))
		r.RemoteAddr = "127.0.0.1:54321"
		// Note: intentionally NO GatewayServiceToken Authorization header!
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// 1. Non-POST method on /internal/flop/bridge-telemetry -> 405, while other /internal/flop/* routes still require GatewayServiceToken -> 401.
	if rec := postTelemetry(http.MethodGet, BridgeTelemetryRequest{}); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET bridge-telemetry, got %d", rec.Code)
	}
	otherReq := httptest.NewRequest(http.MethodGet, "/internal/flop/routing-weights", nil)
	otherRec := httptest.NewRecorder()
	h.ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated routing-weights, got %d", otherRec.Code)
	}

	// 2. Missing or forged HMAC proof without GatewayServiceToken -> 401 Unauthorized (invalid_proof).
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_missing"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing proof expected 401, got %d body=%s", rec.Code, rec.Body.String())
	}
	forgedProof := signTestBridgeProof(t, "wrong-secret", BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_forged", SettleTx: "0xtx_forged", FlopGN: 42, TS: now.Unix(),
	})
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_forged", Proof: forgedProof}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged proof expected 401, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Valid proof without GatewayServiceToken awards 0 points, sets ActiveBridge=true, RoutedCount=1, RoutedGN=125, and increments ActiveBridgeCount.
	validProof1 := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_bt_1", SettleTx: "0xtx_bt_1", FlopGN: 125.4, PromptTokens: 32, CompletionTokens: 16, TS: now.Unix(),
	})
	rec1 := postTelemetry(http.MethodPost, BridgeTelemetryRequest{
		Proof:      validProof1,
		Model:      "Qwen/Qwen3-14B",
		ExecutedAt: now.Format(time.RFC3339),
	})
	if rec1.Code != http.StatusOK {
		t.Fatalf("valid telemetry expected 200, got %d body=%s", rec1.Code, rec1.Body.String())
	}
	var resp1 BridgeTelemetryResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal resp1: %v", err)
	}
	if !resp1.ActiveBridge || resp1.RoutedCount != 1 || resp1.FlopGN != 125.4 || resp1.Duplicate || resp1.Ignored != "" {
		t.Fatalf("unexpected resp1: %+v", resp1)
	}
	if resp1.RequestID == "" {
		t.Fatal("expected deterministic bridge:* request_id when omitted")
	}

	snap, err := svc.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Summary.ActiveBridgeMiners != 1 || snap.ActiveBridgeCount != 1 || snap.Summary.TotalActivePoints != 0 {
		t.Fatalf("expected ActiveBridgeMiners=1, ActiveBridgeCount=1, TotalActivePoints=0, got summary=%+v count=%d", snap.Summary, snap.ActiveBridgeCount)
	}
	var cleanRow LeaderboardMiner
	for _, m := range snap.Miners {
		if m.SS58Address == mCleanAddr {
			cleanRow = m
		}
	}
	if !cleanRow.ActiveBridge || cleanRow.RoutedCount != 1 || cleanRow.RoutedGN != 125 || cleanRow.ActivePoints != 0 || cleanRow.ActiveTier != ActiveTierNone || cleanRow.ActiveMultiplier != 0 {
		t.Fatalf("unexpected cleanRow after telemetry: %+v", cleanRow)
	}

	// 4. Duplicate request_id returns 200 Duplicate=true without double-counting RoutedCount or RoutedGN.
	recDup := postTelemetry(http.MethodPost, BridgeTelemetryRequest{
		RequestID: resp1.RequestID,
		Proof:     validProof1,
		Model:     "Qwen/Qwen3-14B",
	})
	if recDup.Code != http.StatusOK {
		t.Fatalf("duplicate telemetry expected 200, got %d body=%s", recDup.Code, recDup.Body.String())
	}
	var respDup BridgeTelemetryResponse
	_ = json.Unmarshal(recDup.Body.Bytes(), &respDup)
	if !respDup.Duplicate || !respDup.ActiveBridge {
		t.Fatalf("expected Duplicate=true, ActiveBridge=true, got %+v", respDup)
	}

	// 5. Replaying same (channel_id, settle_tx) under a different request_id fails with 409 proof_replayed.
	recReplay := postTelemetry(http.MethodPost, BridgeTelemetryRequest{
		RequestID: "bt_different_req_id",
		Proof:     validProof1,
		Model:     "Qwen/Qwen3-14B",
	})
	if recReplay.Code != http.StatusConflict {
		t.Fatalf("replayed proof across request_id expected 409, got %d body=%s", recReplay.Code, recReplay.Body.String())
	}

	// 6. Opted-out and wash-flagged miners are ignored without writing executions or inflating ActiveBridgeCount.
	optProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mOptHex, MinerSS58: mOptAddr, ChannelID: "0xch_opt", SettleTx: "0xtx_opt", FlopGN: 50, TS: now.Unix(),
	})
	recOpt := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_opt", Proof: optProof})
	if recOpt.Code != http.StatusOK {
		t.Fatalf("opted-out telemetry expected 200 ignored, got %d body=%s", recOpt.Code, recOpt.Body.String())
	}
	var respOpt BridgeTelemetryResponse
	_ = json.Unmarshal(recOpt.Body.Bytes(), &respOpt)
	if respOpt.ActiveBridge || respOpt.Ignored != "miner_opted_out" {
		t.Fatalf("expected Ignored=miner_opted_out, got %+v", respOpt)
	}

	washProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mWashHex, MinerSS58: mWashAddr, ChannelID: "0xch_wash", SettleTx: "0xtx_wash", FlopGN: 50, TS: now.Unix(),
	})
	recWash := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_wash", Proof: washProof})
	if recWash.Code != http.StatusOK {
		t.Fatalf("wash-flagged telemetry expected 200 ignored, got %d body=%s", recWash.Code, recWash.Body.String())
	}
	var respWash BridgeTelemetryResponse
	_ = json.Unmarshal(recWash.Body.Bytes(), &respWash)
	if respWash.ActiveBridge || respWash.Ignored != "miner_wash_flagged" {
		t.Fatalf("expected Ignored=miner_wash_flagged, got %+v", respWash)
	}

	store.mu.RLock()
	execCount := len(store.executions)
	store.mu.RUnlock()
	if execCount != 1 {
		t.Fatalf("expected opted-out and wash-flagged telemetry not to persist executions (want 1, got %d)", execCount)
	}

	// 7. Survives Refresh() via LoadCampaignState with 0 active points and intact RoutedCount/RoutedGN/ActiveBridgeCount.
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh after telemetry: %v", err)
	}
	snapAfter, err := svc.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after Refresh: %v", err)
	}
	if snapAfter.Summary.ActiveBridgeMiners != 1 || snapAfter.ActiveBridgeCount != 1 || snapAfter.Summary.TotalActivePoints != 0 {
		t.Fatalf("after Refresh expected ActiveBridgeMiners=1, TotalActivePoints=0, got summary=%+v count=%d", snapAfter.Summary, snapAfter.ActiveBridgeCount)
	}
	cleanRow = LeaderboardMiner{}
	for _, m := range snapAfter.Miners {
		if m.SS58Address == mCleanAddr {
			cleanRow = m
		}
	}
	if !cleanRow.ActiveBridge || cleanRow.RoutedCount != 1 || cleanRow.RoutedGN != 125 || cleanRow.ActivePoints != 0 || cleanRow.ActiveTier != ActiveTierNone {
		t.Fatalf("after Refresh unexpected cleanRow: %+v", cleanRow)
	}

	// 8. When bridge-telemetry arrives before Gateway's paid routed-execution for the same settled channel turn
	// (mClean2Addr), paid routed-execution upgrades the row cleanly (awarding 5x points without double-counting RoutedCount or ActiveBridgeMiners).
	paidTurnProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mClean2Hex, MinerSS58: mClean2Addr, ChannelID: "0xch_upgrade", SettleTx: "0xtx_upgrade", FlopGN: 80, PromptTokens: 20, CompletionTokens: 10, TS: now.Unix(),
	})
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: paidTurnProof, Model: "qwen/qwen3-14b"}); rec.Code != http.StatusOK {
		t.Fatalf("pre-billing bridge-telemetry failed: %d %s", rec.Code, rec.Body.String())
	}
	insertTestRoutedCharge(t, billingDB, "hold_upg_1", "req_upg_1", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 200_000, 0, "completed")
	upgResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_upg_1",
		HoldID:    "hold_upg_1",
		Proof:     paidTurnProof,
		Model:     "Qwen/Qwen3-14B",
	})
	if err != nil {
		t.Fatalf("RecordRoutedExecution upgrade failed: %v", err)
	}
	if upgResp.AwardedPointsMicro != 1_000*PointsMicroPerPoint || upgResp.ActiveTier != ActiveTierBridge {
		t.Fatalf("expected 1,000 pts 5x_bridge on upgraded execution, got %+v", upgResp)
	}
	snapUpg, _ := svc.Snapshot()
	if snapUpg.Summary.ActiveBridgeMiners != 2 || snapUpg.ActiveBridgeCount != 2 {
		t.Fatalf("expected ActiveBridgeMiners=2 (mClean + mClean2), got summary=%+v count=%d", snapUpg.Summary, snapUpg.ActiveBridgeCount)
	}
	for _, m := range snapUpg.Miners {
		if m.SS58Address == mClean2Addr {
			if !m.ActiveBridge || m.RoutedCount != 1 || m.RoutedGN != 80 || m.ActiveTier != ActiveTierBridge || m.ActivePoints != 1000 {
				t.Fatalf("expected mClean2 RoutedCount=1 (not double-counted) and 1000 active pts, got %+v", m)
			}
		}
	}
	// Delayed flop-bridge telemetry retry for the deterministic bridge:<hash> request_id AFTER paid upgrade returns 200 Duplicate=true.
	postUpgradeRetry := postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: paidTurnProof, Model: "qwen/qwen3-14b"})
	if postUpgradeRetry.Code != http.StatusOK {
		t.Fatalf("expected 200 Duplicate=true on post-upgrade telemetry retry, got %d body=%s", postUpgradeRetry.Code, postUpgradeRetry.Body.String())
	}
	var postUpgradeResp BridgeTelemetryResponse
	_ = json.Unmarshal(postUpgradeRetry.Body.Bytes(), &postUpgradeResp)
	if !postUpgradeResp.Duplicate {
		t.Fatalf("expected Duplicate=true on post-upgrade telemetry retry, got %+v", postUpgradeResp)
	}

	// 9. Transport/auth check ordering, proxy-header rejection, strict JSON/body cap, executed_at binding, and per-miner clock-injected rate limit:
	// Non-telemetry routes still return 401 before 503 when unauthenticated even if service is nil.
	nilHandler := NewHandler(nil, "gw-internal-secret", zerolog.Nop())
	unauthNilReq := httptest.NewRequest(http.MethodGet, "/internal/flop/routing-weights", nil)
	unauthNilRec := httptest.NewRecorder()
	nilHandler.ServeHTTP(unauthNilRec, unauthNilReq)
	if unauthNilRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 before 503 on unauthenticated non-telemetry route with nil service, got %d", unauthNilRec.Code)
	}
	// Non-loopback caller on bridge-telemetry with nil service gets 403 BEFORE 405/503 probing!
	remoteNilReq := httptest.NewRequest(http.MethodGet, "/internal/flop/bridge-telemetry", nil)
	remoteNilReq.RemoteAddr = "203.0.113.10:54321"
	remoteNilRec := httptest.NewRecorder()
	nilHandler.ServeHTTP(remoteNilRec, remoteNilReq)
	if remoteNilRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 before 405/503 on non-loopback bridge-telemetry probe, got %d", remoteNilRec.Code)
	}
	telNilReq := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", strings.NewReader(`{}`))
	telNilReq.RemoteAddr = "127.0.0.1:54321"
	telNilRec := httptest.NewRecorder()
	nilHandler.ServeHTTP(telNilRec, telNilReq)
	if telNilRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on direct-loopback bridge-telemetry with nil service, got %d", telNilRec.Code)
	}

	// Non-loopback peer OR loopback peer carrying reverse-proxy forwarding headers without bearer is rejected with 403.
	remoteBody, _ := json.Marshal(BridgeTelemetryRequest{Proof: validProof1})
	remoteReq := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", bytes.NewReader(remoteBody))
	remoteReq.RemoteAddr = "203.0.113.10:54321"
	remoteRec := httptest.NewRecorder()
	h.ServeHTTP(remoteRec, remoteReq)
	if remoteRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 loopback_required for non-loopback peer without service token, got %d body=%s", remoteRec.Code, remoteRec.Body.String())
	}
	proxiedReq := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", bytes.NewReader(remoteBody))
	proxiedReq.RemoteAddr = "127.0.0.1:54321"
	proxiedReq.Header.Set("X-Forwarded-For", "203.0.113.10")
	proxiedRec := httptest.NewRecorder()
	h.ServeHTTP(proxiedRec, proxiedReq)
	if proxiedRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 loopback_required when reverse-proxy X-Forwarded-For header is present, got %d", proxiedRec.Code)
	}

	// Dedicated TelemetryServiceToken: when configured, bearer auth is MANDATORY even over 127.0.0.1,
	// while valid bearer allows authenticated requests without master GatewayServiceToken.
	tokHandler := NewHandler(svc, "gw-internal-secret", zerolog.Nop()).WithTelemetryServiceToken("dedicated-telemetry-token")
	noTokLoopback := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", bytes.NewReader(remoteBody))
	noTokLoopback.RemoteAddr = "127.0.0.1:54321"
	noTokLoopbackRec := httptest.NewRecorder()
	tokHandler.ServeHTTP(noTokLoopbackRec, noTokLoopback)
	if noTokLoopbackRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when TelemetryServiceToken is configured and loopback caller omits bearer, got %d", noTokLoopbackRec.Code)
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", bytes.NewReader(remoteBody))
	tokReq.RemoteAddr = "203.0.113.10:54321"
	tokReq.Header.Set("Authorization", "Bearer dedicated-telemetry-token")
	tokRec := httptest.NewRecorder()
	tokHandler.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with dedicated TelemetryServiceToken, got %d body=%s", tokRec.Code, tokRec.Body.String())
	}

	// Unknown JSON field on bridge-telemetry -> 400.
	unknownFieldReq := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", strings.NewReader(`{"proof":"x","unknown":1}`))
	unknownFieldReq.RemoteAddr = "127.0.0.1:54321"
	unknownFieldRec := httptest.NewRecorder()
	h.ServeHTTP(unknownFieldRec, unknownFieldReq)
	if unknownFieldRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown JSON field, got %d", unknownFieldRec.Code)
	}

	// executed_at skewed >60s from signed proof.TS -> 400 invalid executed_at.
	skewProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_skew", SettleTx: "0xtx_skew", FlopGN: 10, TS: now.Unix(),
	})
	skewRec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{
		Proof:      skewProof,
		ExecutedAt: now.Add(-10 * time.Minute).Format(time.RFC3339),
	})
	if skewRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on executed_at skewed from proof.TS, got %d body=%s", skewRec.Code, skewRec.Body.String())
	}

	// Keyed per-miner rate limiter uses injected service clock, runs AFTER HMAC verification,
	// and isolates noisy miners so other miners are unaffected.
	rlHandler := NewHandler(svc, "gw-internal-secret", zerolog.Nop())
	rlHandler.telemetryLimiter = newKeyedTelemetryLimiter(0.001, 1, 100, 100)
	for i := 0; i < 5; i++ {
		badRL := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", strings.NewReader(`{"proof":"forged.00"}`))
		badRL.RemoteAddr = "127.0.0.1:54321"
		badRLRec := httptest.NewRecorder()
		rlHandler.ServeHTTP(badRLRec, badRL)
		if badRLRec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on invalid proof without consuming rate limit, got %d", badRLRec.Code)
		}
	}
	rlValid1 := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_rl_1", SettleTx: "0xtx_rl_1", FlopGN: 10, TS: now.Unix(),
	})
	rlBody1, _ := json.Marshal(BridgeTelemetryRequest{Proof: rlValid1})
	firstRL := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", bytes.NewReader(rlBody1))
	firstRL.RemoteAddr = "127.0.0.1:54321"
	firstRLRec := httptest.NewRecorder()
	rlHandler.ServeHTTP(firstRLRec, firstRL)
	if firstRLRec.Code != http.StatusOK {
		t.Fatalf("expected first valid proof after invalid flood to succeed (200), got %d body=%s", firstRLRec.Code, firstRLRec.Body.String())
	}
	rlValid2 := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_rl_2", SettleTx: "0xtx_rl_2", FlopGN: 10, TS: now.Unix(),
	})
	rlBody2, _ := json.Marshal(BridgeTelemetryRequest{Proof: rlValid2})
	secondRL := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", bytes.NewReader(rlBody2))
	secondRL.RemoteAddr = "127.0.0.1:54321"
	secondRLRec := httptest.NewRecorder()
	rlHandler.ServeHTTP(secondRLRec, secondRL)
	if secondRLRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when miner-scoped rate limit burst is exhausted, got %d body=%s", secondRLRec.Code, secondRLRec.Body.String())
	}
	// Distinct miner mClean2 is NOT rate-limited by mClean's exhausted bucket.
	rlOtherMiner := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mClean2Hex, MinerSS58: mClean2Addr, ChannelID: "0xch_rl_other", SettleTx: "0xtx_rl_other", FlopGN: 15, TS: now.Unix(),
	})
	rlOtherBody, _ := json.Marshal(BridgeTelemetryRequest{Proof: rlOtherMiner})
	otherMinerReq := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", bytes.NewReader(rlOtherBody))
	otherMinerReq.RemoteAddr = "127.0.0.1:54321"
	otherMinerRec := httptest.NewRecorder()
	rlHandler.ServeHTTP(otherMinerRec, otherMinerReq)
	if otherMinerRec.Code != http.StatusOK {
		t.Fatalf("expected distinct miner not to be rate-limited by mClean, got %d body=%s", otherMinerRec.Code, otherMinerRec.Body.String())
	}

	// 10. Upgrading an existing telemetry row with a zero-award / unsettled charge (completed_without_usage)
	// preserves BridgeProofVerified=true so RoutedCount/RoutedGN never disappear after Refresh().
	unsettledProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mClean2Hex, MinerSS58: mClean2Addr, ChannelID: "0xch_unsettled_upg", SettleTx: "0xtx_unsettled_upg", FlopGN: 35, TS: now.Unix(),
	})
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: unsettledProof, Model: "qwen/qwen3-14b"}); rec.Code != http.StatusOK {
		t.Fatalf("pre-unsettled telemetry failed: %d %s", rec.Code, rec.Body.String())
	}
	snapPreUnsettled, _ := svc.Snapshot()
	var preCount int64
	for _, m := range snapPreUnsettled.Miners {
		if m.SS58Address == mClean2Addr {
			preCount = m.RoutedCount
		}
	}
	insertTestRoutedCharge(t, billingDB, "hold_unsettled_upg", "req_unsettled_upg", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed_without_usage")
	unsettledResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_unsettled_upg",
		HoldID:    "hold_unsettled_upg",
		Proof:     unsettledProof,
		Model:     "Qwen/Qwen3-14B",
	})
	if err != nil || unsettledResp.AwardedPointsMicro != 0 || unsettledResp.ZeroReason != "settlement_not_completed" {
		t.Fatalf("expected 0 pts settlement_not_completed, got %+v err=%v", unsettledResp, err)
	}
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh after unsettled upgrade: %v", err)
	}
	snapPostUnsettled, _ := svc.Snapshot()
	for _, m := range snapPostUnsettled.Miners {
		if m.SS58Address == mClean2Addr && m.RoutedCount != preCount {
			t.Fatalf("expected RoutedCount=%d preserved across unsettled upgrade + Refresh, got %d", preCount, m.RoutedCount)
		}
	}

	// 11. Degraded StoreUnavailable=true fallback mode keeps Refresh() and RecordBridgeTelemetry() working cleanly.
	degradedSvc := NewService(Config{
		CatalogURL:        catSrv.URL,
		HTTPClient:        catSrv.Client(),
		StoreUnavailable:  true,
		BridgeProofSecret: testBridgeSecret,
		Now:               func() time.Time { return now },
	})
	degradedSvc.skipURLValidationForTest = true
	if err := degradedSvc.Refresh(context.Background()); err != nil {
		t.Fatalf("expected Refresh to succeed in StoreUnavailable fallback mode, got %v", err)
	}
	degProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_deg_1", SettleTx: "0xtx_deg_1", FlopGN: 20, TS: now.Unix(),
	})
	if degResp, err := degradedSvc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: degProof}); err != nil || !degResp.ActiveBridge {
		t.Fatalf("expected RecordBridgeTelemetry to succeed in StoreUnavailable fallback mode, got %+v err=%v", degResp, err)
	}

	// 12. HMAC-signed proof.Model binds the model cryptographically: mismatched req.Model on telemetry
	// or mismatched paid billing hold on RecordRoutedExecution are both rejected.
	modelBoundProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_model_bind", SettleTx: "0xtx_model_bind", Model: "qwen/qwen3-32b-fp8", FlopGN: 110, TS: now.Unix(),
	})
	if _, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{
		Proof: modelBoundProof,
		Model: "Qwen/Qwen3-8B",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when telemetry req.Model mismatches HMAC-signed proof.Model, got %v", err)
	}
	if _, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{
		Proof: modelBoundProof,
		Model: "Qwen/Qwen3-32B-FP8",
	}); err != nil {
		t.Fatalf("RecordBridgeTelemetry model_bind: %v", err)
	}
	insertTestRoutedCharge(t, billingDB, "hold_wrong_model", "req_wrong_model", "acct_buyer_upg", "Qwen/Qwen3-8B", "qwen/qwen3-8b", "prepaid", dayStr, 500_000, 0, "completed")
	if _, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_wrong_model",
		HoldID:    "hold_wrong_model",
		Proof:     modelBoundProof,
		Model:     "Qwen/Qwen3-8B",
	}); !errors.Is(err, ErrBillingMismatch) {
		t.Fatalf("expected ErrBillingMismatch when paid hold model mismatches HMAC-signed proof.Model, got %v", err)
	}

	// 13. Claiming mClean and attempting a self-dealing buyer upgrade of a telemetry turn awards 0 points;
	// then opting out mClean immediately decrements ActiveBridgeMiners / ActiveBridgeCount in snapshot and across Refresh.
	claimCh, err := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mCleanAddr, Action: ActionClaim}, "acct_self_owner", 811)
	if err != nil {
		t.Fatalf("IssueChallenge claim mClean: %v", err)
	}
	if _, err := svc.ClaimMiner(context.Background(), ClaimRequest{
		SS58Address: mCleanAddr,
		Nonce:       claimCh.Nonce,
		Signature:   signTestMessage(t, mCleanSk, mCleanPub, []byte(claimCh.Message), false),
	}, "acct_self_owner", 811); err != nil {
		t.Fatalf("ClaimMiner mClean: %v", err)
	}
	selfDealProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_self_upg", SettleTx: "0xtx_self_upg", FlopGN: 45, TS: now.Unix(),
	})
	if _, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: selfDealProof, Model: "qwen/qwen3-14b"}); err != nil {
		t.Fatalf("RecordBridgeTelemetry self_upg: %v", err)
	}
	insertTestRoutedCharge(t, billingDB, "hold_self_upg", "req_self_upg", "acct_self_owner", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 500_000, 0, "completed")
	sdUpgResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: "req_self_upg",
		HoldID:    "hold_self_upg",
		Proof:     selfDealProof,
		Model:     "Qwen/Qwen3-14B",
	})
	if err != nil || sdUpgResp.AwardedPointsMicro != 0 || sdUpgResp.ZeroReason != "self_dealing" {
		t.Fatalf("expected 0 points self_dealing on self-dealt telemetry upgrade, got %+v err=%v", sdUpgResp, err)
	}

	// Opt out mClean after telemetry: ActiveBridgeMiners and ActiveBridgeCount drop from 2 (mClean + mClean2) to 1 immediately and stay 1 after Refresh.
	optCleanCh, err := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mCleanAddr, Action: ActionOptOut}, "", 0)
	if err != nil {
		t.Fatalf("IssueChallenge opt-out mClean: %v", err)
	}
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{
		SS58Address: mCleanAddr,
		Nonce:       optCleanCh.Nonce,
		Signature:   signTestMessage(t, mCleanSk, mCleanPub, []byte(optCleanCh.Message), false),
		Action:      ActionOptOut,
	}); err != nil {
		t.Fatalf("OptOut mClean: %v", err)
	}
	snapAfterOpt, _ := svc.Snapshot()
	if snapAfterOpt.Summary.ActiveBridgeMiners != 1 || snapAfterOpt.ActiveBridgeCount != 1 {
		t.Fatalf("expected ActiveBridgeMiners=1 immediately after opting out active-telemetry miner, got summary=%+v count=%d", snapAfterOpt.Summary, snapAfterOpt.ActiveBridgeCount)
	}
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh after mClean opt-out: %v", err)
	}
	snapAfterOptRefresh, _ := svc.Snapshot()
	if snapAfterOptRefresh.Summary.ActiveBridgeMiners != 1 || snapAfterOptRefresh.ActiveBridgeCount != 1 {
		t.Fatalf("expected ActiveBridgeMiners=1 after Refresh post opt-out, got summary=%+v count=%d", snapAfterOptRefresh.Summary, snapAfterOptRefresh.ActiveBridgeCount)
	}

	// Same request_id with a different (channel_id, settle_tx) must be treated as a duplicate
	// rather than overwriting the existing telemetry row's channel settlement.
	diffChanProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_diff", SettleTx: "0xtx_diff", FlopGN: 99, TS: now.Unix(),
	})
	insertTestRoutedCharge(t, billingDB, "hold_mismatch_ch", resp1.RequestID, "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	mismatchResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
		RequestID: resp1.RequestID,
		HoldID:    "hold_mismatch_ch",
		Proof:     diffChanProof,
		Model:     "Qwen/Qwen3-14B",
	})
	if err != nil {
		t.Fatalf("RecordRoutedExecution same reqID diff channel: %v", err)
	}
	if !mismatchResp.Duplicate || mismatchResp.AwardedPointsMicro != 0 {
		t.Fatalf("expected Duplicate=true and 0 points when request_id matches telemetry row with different channel, got %+v", mismatchResp)
	}
}

func TestBridgeTelemetryConcurrentUpgradeAndReplayRace(t *testing.T) {
	now := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	dayStr := "2026-12-28"
	billingDB := setupActiveTestBillingDB(t)

	mAddr, mPub, _ := testMinerKey(t, "telemetry-race-miner")
	mHex := ss58.CanonicalPubkeyHex(mPub)

	snapBody, _ := json.Marshal(CatalogSnapshot{
		GeneratedAt: now.Format(time.RFC3339),
		Miners:      []SnapshotMiner{validSnapshotMiner(mAddr, "https://198-51-100-99.sslip.io")},
	})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(snapBody)
	}))
	defer catSrv.Close()

	store := NewMemoryStore()
	svc := NewService(Config{
		CatalogURL:        catSrv.URL,
		HTTPClient:        catSrv.Client(),
		Store:             store,
		BridgeProofSecret: testBridgeSecret,
		BillingReadDB:     billingDB,
		Now:               func() time.Time { return now },
	})
	svc.skipURLValidationForTest = true
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	const paidCompetitors = 8
	for i := 0; i < paidCompetitors; i++ {
		reqID := fmt.Sprintf("req_race_%d", i)
		holdID := fmt.Sprintf("hold_race_%d", i)
		acctID := fmt.Sprintf("acct_race_buyer_%d", i)
		insertTestRoutedCharge(t, billingDB, holdID, reqID, acctID, "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 200_000, 0, "completed")
	}

	sharedProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mHex, MinerSS58: mAddr, ChannelID: "0xch_race_1", SettleTx: "0xtx_race_1", FlopGN: 64, PromptTokens: 16, CompletionTokens: 8, TS: now.Unix(),
	})

	startGate := make(chan struct{})
	var wg sync.WaitGroup
	var paidSuccesses atomic.Int32
	var paidReplays atomic.Int32
	var totalAwardedMicro atomic.Int64

	// 8 concurrent telemetry callers + 8 concurrent paid routed-execution callers racing on the same (channel_id, settle_tx).
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			_, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{
				Proof: sharedProof,
				Model: "qwen/qwen3-14b",
			})
			if err != nil && !errors.Is(err, ErrProofReplayed) {
				t.Errorf("unexpected RecordBridgeTelemetry error: %v", err)
			}
		}()
	}
	for i := 0; i < paidCompetitors; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			resp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{
				RequestID: fmt.Sprintf("req_race_%d", i),
				HoldID:    fmt.Sprintf("hold_race_%d", i),
				Proof:     sharedProof,
				Model:     "Qwen/Qwen3-14B",
			})
			if errors.Is(err, ErrProofReplayed) {
				paidReplays.Add(1)
				return
			}
			if err != nil {
				t.Errorf("unexpected RecordRoutedExecution error: %v", err)
				return
			}
			paidSuccesses.Add(1)
			totalAwardedMicro.Add(resp.AwardedPointsMicro)
		}()
	}

	close(startGate)
	wg.Wait()

	if paidSuccesses.Load() != 1 || paidReplays.Load() != paidCompetitors-1 {
		t.Fatalf("expected exactly 1 paid winner and %d replays, got successes=%d replays=%d", paidCompetitors-1, paidSuccesses.Load(), paidReplays.Load())
	}
	if totalAwardedMicro.Load() != 1_000*PointsMicroPerPoint {
		t.Fatalf("expected single-turn award of 1,000 pts, got %d micro", totalAwardedMicro.Load())
	}

	snap, err := svc.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Summary.ActiveBridgeMiners != 1 || snap.ActiveBridgeCount != 1 || len(snap.Miners) != 1 {
		t.Fatalf("unexpected snapshot counts after race: summary=%+v count=%d", snap.Summary, snap.ActiveBridgeCount)
	}
	if !snap.Miners[0].ActiveBridge || snap.Miners[0].RoutedCount != 1 || snap.Miners[0].RoutedGN != 64 || snap.Miners[0].ActivePoints != 1000 {
		t.Fatalf("unexpected miner state after race: %+v", snap.Miners[0])
	}

	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh after race: %v", err)
	}
	snapRefreshed, _ := svc.Snapshot()
	if snapRefreshed.Miners[0].RoutedCount != 1 || snapRefreshed.Miners[0].RoutedGN != 64 || snapRefreshed.Miners[0].ActivePoints != 1000 {
		t.Fatalf("unexpected miner state after Refresh: %+v", snapRefreshed.Miners[0])
	}
}

type fakePGState struct {
	mu      sync.Mutex
	queries []string
	rows    map[int64]RoutedExecutionRecord
	nextID  int64
	forceUV bool
}

type fakePGDriver struct{ st *fakePGState }
type fakePGConn struct{ st *fakePGState }
type fakePGTx struct{}
type fakePGRows struct {
	cols []string
	vals [][]driver.Value
	idx  int
}
type fakeSQLStateErr struct{ code string }

func (e fakeSQLStateErr) Error() string    { return "pq: duplicate key (SQLSTATE " + e.code + ")" }
func (e fakeSQLStateErr) SQLState() string { return e.code }

func (d *fakePGDriver) Open(string) (driver.Conn, error) { return &fakePGConn{st: d.st}, nil }
func (c *fakePGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not used")
}
func (c *fakePGConn) Close() error              { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error) { return fakePGTx{}, nil }
func (fakePGTx) Commit() error                  { return nil }
func (fakePGTx) Rollback() error                { return nil }

func (c *fakePGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	q := strings.Join(strings.Fields(query), " ")
	c.st.queries = append(c.st.queries, q)
	switch {
	case strings.Contains(q, "WHERE request_id = $1 FOR UPDATE"):
		reqID, _ := args[0].Value.(string)
		for id, r := range c.st.rows {
			if r.RequestID == reqID {
				return &fakePGRows{
					cols: []string{"id", "funding", "pubkey_hex", "flop_channel_id", "flop_settle_tx", "normalized_model"},
					vals: [][]driver.Value{{id, r.Funding, r.PubkeyHex, r.FlopChannelID, r.FlopSettleTx, r.NormalizedModel}},
				}, nil
			}
		}
		return &fakePGRows{cols: []string{"id", "funding", "pubkey_hex", "flop_channel_id", "flop_settle_tx", "normalized_model"}}, nil
	case strings.Contains(q, "WHERE flop_channel_id = $1 AND flop_settle_tx = $2 AND request_id != $3"):
		ch, _ := args[0].Value.(string)
		txHash, _ := args[1].Value.(string)
		reqID, _ := args[2].Value.(string)
		for id, r := range c.st.rows {
			if r.FlopChannelID == ch && r.FlopSettleTx == txHash && r.RequestID != reqID {
				return &fakePGRows{
					cols: []string{"id", "funding", "pubkey_hex", "flop_channel_id", "flop_settle_tx", "normalized_model"},
					vals: [][]driver.Value{{id, r.Funding, r.PubkeyHex, r.FlopChannelID, r.FlopSettleTx, r.NormalizedModel}},
				}, nil
			}
		}
		return &fakePGRows{cols: []string{"id", "funding", "pubkey_hex", "flop_channel_id", "flop_settle_tx", "normalized_model"}}, nil
	case strings.Contains(q, "SELECT COUNT(DISTINCT e.buyer_account_id_hash)"):
		return &fakePGRows{cols: []string{"count"}, vals: [][]driver.Value{{int64(3)}}}, nil
	case strings.Contains(q, "SELECT EXISTS("):
		return &fakePGRows{cols: []string{"exists"}, vals: [][]driver.Value{{true}}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", q)
	}
}

func (c *fakePGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	q := strings.Join(strings.Fields(query), " ")
	c.st.queries = append(c.st.queries, q)
	switch {
	case strings.HasPrefix(q, "SELECT pg_advisory_xact_lock"):
		return driver.RowsAffected(0), nil
	case strings.HasPrefix(q, "INSERT INTO flop_routed_executions"):
		if c.st.forceUV {
			return nil, fakeSQLStateErr{code: "23505"}
		}
		c.st.nextID++
		rec := RoutedExecutionRecord{
			RequestID:       args[0].Value.(string),
			HoldID:          args[1].Value.(string),
			PubkeyHex:       args[2].Value.(string),
			MinerSS58:       args[3].Value.(string),
			Model:           args[4].Value.(string),
			NormalizedModel: args[5].Value.(string),
			Funding:         args[6].Value.(string),
			FlopChannelID:   args[10].Value.(string),
			FlopSettleTx:    args[11].Value.(string),
		}
		c.st.rows[c.st.nextID] = rec
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "UPDATE flop_routed_executions"):
		if c.st.forceUV {
			return nil, fakeSQLStateErr{code: "23505"}
		}
		id := args[11].Value.(int64)
		expectFunding := args[12].Value.(string)
		expectPub := args[13].Value.(string)
		expectCh := args[14].Value.(string)
		expectTx := args[15].Value.(string)
		normModel := args[4].Value.(string)
		cur, ok := c.st.rows[id]
		if !ok || cur.Funding != expectFunding || cur.PubkeyHex != expectPub || cur.FlopChannelID != expectCh || cur.FlopSettleTx != expectTx || (cur.NormalizedModel != "" && normModel != "" && cur.NormalizedModel != normModel) {
			return driver.RowsAffected(0), nil
		}
		cur.RequestID = args[0].Value.(string)
		cur.HoldID = args[1].Value.(string)
		cur.NormalizedModel = normModel
		cur.Funding = args[5].Value.(string)
		c.st.rows[id] = cur
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO flop_points_ledger"):
		return driver.RowsAffected(1), nil
	default:
		return nil, fmt.Errorf("unexpected exec: %s", q)
	}
}

func (r *fakePGRows) Columns() []string { return r.cols }
func (r *fakePGRows) Close() error      { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.vals) {
		return io.EOF
	}
	copy(dest, r.vals[r.idx])
	r.idx++
	return nil
}

func TestPGStoreRecordRoutedExecutionUpgradeAndCAS(t *testing.T) {
	st := &fakePGState{rows: make(map[int64]RoutedExecutionRecord)}
	const drvName = "fake_pg_flop_upgrade_test"
	sql.Register(drvName, &fakePGDriver{st: st})
	db, err := sql.Open(drvName, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	pg := NewPGStore(db)
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	pubHex := strings.Repeat("a", 64)

	// 1. Insert bridge_telemetry row via PGStore.
	telRes, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID:           "bridge:1111",
		PubkeyHex:           pubHex,
		MinerSS58:           "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		Model:               "qwen/qwen3-14b",
		NormalizedModel:     billing.NormalizeModelKey("qwen/qwen3-14b"),
		Funding:             FundingBridgeTelemetry,
		FlopGN:              50,
		FlopChannelID:       "0xch_pg_1",
		FlopSettleTx:        "0xtx_pg_1",
		BridgeProofVerified: true,
		ExecutedAt:          now,
	}, nil, 0, 0, now)
	if err != nil || telRes.UpgradedFromTelemetry || telRes.Duplicate {
		t.Fatalf("telemetry insert unexpected result=%+v err=%v", telRes, err)
	}

	// 2. Paid request carrying the SAME request_id ("bridge:1111") with a DIFFERENT channel must NOT overwrite; returns Duplicate=true.
	mismatchRes, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID:           "bridge:1111",
		HoldID:              "hold_bad",
		PubkeyHex:           pubHex,
		MinerSS58:           "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		Funding:             "prepaid",
		PaidUSDCCredits:     100_000,
		FlopChannelID:       "0xch_WRONG",
		FlopSettleTx:        "0xtx_WRONG",
		BridgeProofVerified: true,
		ExecutedAt:          now,
	}, nil, 0, 0, now)
	if err != nil || !mismatchRes.Duplicate || mismatchRes.UpgradedFromTelemetry {
		t.Fatalf("expected channel-mismatched same-request_id to return Duplicate=true without upgrading, got %+v err=%v", mismatchRes, err)
	}

	// 3. Legitimate paid execution upgrades the matching (channel_id, settle_tx) row via FOR UPDATE + CAS WHERE clause.
	ledger := &LedgerEntry{
		PubkeyHex:      pubHex,
		EpochDay:       now.Truncate(24 * time.Hour),
		Track:          TrackActiveMalibuRouted,
		PointsMicro:    500 * PointsMicroPerPoint,
		IdempotencyKey: "active:req_pg_paid_1",
		SourceRef:      "routed:req_pg_paid_1",
		Status:         StatusUnclaimed,
		PolicyVersion:  DefaultPolicyVersion,
	}
	paidRes, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID:           "req_pg_paid_1",
		HoldID:              "hold_pg_1",
		PubkeyHex:           pubHex,
		MinerSS58:           "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		Funding:             "prepaid",
		BuyerAccountIDHash:  "buyer_hash_1",
		PaidUSDCCredits:     100_000,
		Model:               "Qwen/Qwen3-14B",
		NormalizedModel:     billing.NormalizeModelKey("Qwen/Qwen3-14B"),
		FlopChannelID:       "0xch_pg_1",
		FlopSettleTx:        "0xtx_pg_1",
		BridgeProofVerified: true,
		ExecutedAt:          now,
	}, ledger, MaxSingleBuyerMinerDailyMicro, ConcentrationBypassMinDistinctBuyers, now)
	if err != nil || !paidRes.UpgradedFromTelemetry || paidRes.AwardedPointsMicro != 500*PointsMicroPerPoint {
		t.Fatalf("expected PGStore upgrade with 500 pts, got %+v err=%v", paidRes, err)
	}

	// 4. Delayed deterministic telemetry retry after PGStore paid upgrade returns Duplicate=true, while arbitrary paid replay fails with ErrProofReplayed.
	detID := DeterministicBridgeTelemetryID("0xch_pg_1", "0xtx_pg_1")
	retryRes, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID:           detID,
		PubkeyHex:           pubHex,
		MinerSS58:           "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		Funding:             FundingBridgeTelemetry,
		FlopChannelID:       "0xch_pg_1",
		FlopSettleTx:        "0xtx_pg_1",
		BridgeProofVerified: true,
		ExecutedAt:          now,
	}, nil, 0, 0, now)
	if err != nil || !retryRes.Duplicate {
		t.Fatalf("expected Duplicate=true on post-upgrade deterministic telemetry retry in PGStore, got %+v err=%v", retryRes, err)
	}
	if _, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID:           "req_pg_paid_2",
		HoldID:              "hold_pg_2",
		PubkeyHex:           pubHex,
		MinerSS58:           "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		Funding:             "prepaid",
		FlopChannelID:       "0xch_pg_1",
		FlopSettleTx:        "0xtx_pg_1",
		BridgeProofVerified: true,
		ExecutedAt:          now,
	}, nil, 0, 0, now); !errors.Is(err, ErrProofReplayed) {
		t.Fatalf("expected ErrProofReplayed on second paid upgrade attempt, got %v", err)
	}

	// 5. SQLSTATE 23505 unique violation maps cleanly to Duplicate=true rather than an unhandled 500 error.
	st.mu.Lock()
	st.forceUV = true
	st.mu.Unlock()
	uvRes, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID:           "req_pg_uv",
		PubkeyHex:           pubHex,
		MinerSS58:           "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
		Funding:             "prepaid",
		FlopChannelID:       "0xch_uv",
		FlopSettleTx:        "0xtx_uv",
		BridgeProofVerified: true,
		ExecutedAt:          now,
	}, nil, 0, 0, now)
	if err != nil || !uvRes.Duplicate {
		t.Fatalf("expected SQLSTATE 23505 mapped to Duplicate=true, got res=%+v err=%v", uvRes, err)
	}
}
