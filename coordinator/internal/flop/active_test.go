package flop

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

func newTelemetryTestCatSrv(t *testing.T, now time.Time, miners ...SnapshotMiner) *httptest.Server {
	b, _ := json.Marshal(CatalogSnapshot{GeneratedAt: now.Format(time.RFC3339), Miners: miners})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b) }))
	t.Cleanup(srv.Close)
	return srv
}

func newTelemetryTestSvc(catSrv *httptest.Server, store Store, billingDB *sql.DB, now time.Time) *Service {
	s := NewService(Config{CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), Store: store, BridgeProofSecret: testBridgeSecret, BillingReadDB: billingDB, Now: func() time.Time { return now }})
	s.skipURLValidationForTest = true
	return s
}

func mustOptOutMiner(t *testing.T, svc *Service, addr string, sign func([]byte) string) {
	ch, err := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: addr, Action: ActionOptOut}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{SS58Address: addr, Nonce: ch.Nonce, Signature: sign([]byte(ch.Message)), Action: ActionOptOut}); err != nil {
		t.Fatal(err)
	}
}

func TestBridgeTelemetryEndpointScoringAndRefresh(t *testing.T) {
	ctx, now, dayStr := context.Background(), time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), "2026-12-28"
	billingDB := setupActiveTestBillingDB(t)
	m1A, m1P, m1Sk := testMinerKey(t, "c1")
	m2A, m2P, _ := testMinerKey(t, "c2")
	mOA, mOP, mOSk := testMinerKey(t, "co")
	mWA, mWP, _ := testMinerKey(t, "cw")
	m1H, m2H, mOH, mWH := ss58.CanonicalPubkeyHex(m1P), ss58.CanonicalPubkeyHex(m2P), ss58.CanonicalPubkeyHex(mOP), ss58.CanonicalPubkeyHex(mWP)

	washM := validSnapshotMiner(mWA, "https://198-51-103-4.sslip.io")
	washM.Reliability.GNTotal, washM.Reliability.PaidFLOP = 100, 5000
	catSrv := newTelemetryTestCatSrv(t, now, validSnapshotMiner(m1A, "https://198-51-100-1.sslip.io"), validSnapshotMiner(m2A, "https://198-51-101-2.sslip.io"), validSnapshotMiner(mOA, "https://198-51-102-3.sslip.io"), washM)
	store := NewMemoryStore()
	svc := newTelemetryTestSvc(catSrv, store, billingDB, now)
	mustOptOutMiner(t, svc, mOA, func(m []byte) string { return signTestMessage(t, mOSk, mOP, m, false) })
	_ = svc.Refresh(ctx)
	h := NewHandler(svc, "gw-sec", zerolog.Nop()).WithTelemetryServiceToken("tel-tok")
	mkProof := func(hx, ad, ch string, gn float64) string {
		return signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: hx, MinerSS58: ad, ChannelID: "0x" + ch, SettleTx: "0xt" + ch, FlopGN: gn, TS: now.Unix()})
	}
	doTel := func(hd http.Handler, m, rem, tok, xff, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(m, "/internal/flop/bridge-telemetry", strings.NewReader(body))
		r.RemoteAddr = rem
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		hd.ServeHTTP(rec, r)
		return rec
	}
	postTel := func(m string, req BridgeTelemetryRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		return doTel(h, m, "127.0.0.1:1", "tel-tok", "", string(b))
	}
	wantCode := func(lbl string, rec *httptest.ResponseRecorder, w int) {
		if rec.Code != w {
			t.Fatalf("%s=%d!=%d", lbl, rec.Code, w)
		}
	}
	findMiner := func(addr string) LeaderboardMiner {
		s, _ := svc.Snapshot()
		for _, m := range s.Miners {
			if m.SS58Address == addr {
				return m
			}
		}
		return LeaderboardMiner{}
	}

	wantCode("405", postTel("GET", BridgeTelemetryRequest{}), 405)
	unauthRW := httptest.NewRecorder()
	h.ServeHTTP(unauthRW, httptest.NewRequest("GET", "/internal/flop/routing-weights", nil))
	wantCode("rw", unauthRW, 401)
	wantCode("ms", postTel("POST", BridgeTelemetryRequest{RequestID: "bm"}), 401)
	wantCode("fg", postTel("POST", BridgeTelemetryRequest{RequestID: "bf", Proof: signTestBridgeProof(t, "bad", BridgeProofPayload{PubkeyHex: m1H, MinerSS58: m1A, ChannelID: "0xf", SettleTx: "0xtf", FlopGN: 42, TS: now.Unix()})}), 401)

	p1 := mkProof(m1H, m1A, "b1", 125.4)
	rec1 := postTel("POST", BridgeTelemetryRequest{Proof: p1, Model: "Qwen/Qwen3-14B", ExecutedAt: now.Format(time.RFC3339)})
	wantCode("ok1", rec1, 200)
	var resp1, respDup BridgeTelemetryResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	snap, _ := svc.Snapshot()
	if !resp1.ActiveBridge || resp1.RoutedCount != 1 || resp1.FlopGN != 125.4 || resp1.RequestID == "" || snap.ActiveBridgeCount != 1 || snap.Summary.TotalActivePoints != 0 {
		t.Fatalf("r1=%+v/%+v", resp1, snap.Summary)
	}
	if r := findMiner(m1A); !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 125 || r.ActivePoints != 0 || r.ActiveTier != ActiveTierNone {
		t.Fatalf("row=%+v", r)
	}
	_ = json.Unmarshal(postTel("POST", BridgeTelemetryRequest{RequestID: resp1.RequestID, Proof: p1}).Body.Bytes(), &respDup)
	if !respDup.Duplicate || !respDup.ActiveBridge {
		t.Fatalf("dup=%+v", respDup)
	}
	rec409 := postTel("POST", BridgeTelemetryRequest{RequestID: "bd", Proof: p1})
	if rec409.Code != 409 || !strings.Contains(rec409.Body.String(), `"code":"proof_replayed"`) {
		t.Fatalf("409=%d body=%s", rec409.Code, rec409.Body.String())
	}

	for _, tc := range []struct{ id, ad, hx, w string }{{"bo", mOA, mOH, "miner_opted_out"}, {"bw", mWA, mWH, "miner_wash_flagged"}} {
		var b BridgeTelemetryResponse
		_ = json.Unmarshal(postTel("POST", BridgeTelemetryRequest{RequestID: tc.id, Proof: mkProof(tc.hx, tc.ad, tc.id, 50)}).Body.Bytes(), &b)
		if b.ActiveBridge || b.Ignored != tc.w {
			t.Fatalf("%s=%+v", tc.id, b)
		}
	}
	store.mu.RLock()
	nEx := len(store.executions)
	store.mu.RUnlock()
	_ = svc.Refresh(ctx)
	if r := findMiner(m1A); nEx != 1 || !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 125 || r.ActivePoints != 0 {
		t.Fatalf("ref=%d/%+v", nEx, r)
	}
	execPaidD := func(id, acct, d string, creds int64, rsn, pf string) (RoutedExecutionResponse, error) {
		insertTestRoutedCharge(t, billingDB, "h_"+id, id, acct, DefaultFlopModel, DefaultFlopModel, "prepaid", d, creds, 0, rsn)
		return svc.RecordRoutedExecution(ctx, RoutedExecutionRequest{RequestID: id, HoldID: "h_" + id, Proof: pf, Model: DefaultFlopModel})
	}
	execPaid := func(id, acct string, creds int64, rsn, pf string) (RoutedExecutionResponse, error) {
		return execPaidD(id, acct, dayStr, creds, rsn, pf)
	}
	paidP := mkProof(m2H, m2A, "upg", 80)
	wantCode("pre", postTel("POST", BridgeTelemetryRequest{Proof: paidP}), 200)
	uR, err := execPaid("ru1", "ab", 200_000, "completed", paidP)
	dR, dE := svc.RecordRoutedExecution(ctx, RoutedExecutionRequest{RequestID: "ru1", HoldID: "h_ru1", Proof: paidP, Model: DefaultFlopModel})
	var pU BridgeTelemetryResponse
	_ = json.Unmarshal(postTel("POST", BridgeTelemetryRequest{Proof: paidP}).Body.Bytes(), &pU)
	if r := findMiner(m2A); err != nil || uR.AwardedPointsMicro != 1_000*PointsMicroPerPoint || uR.ActiveTier != ActiveTierBridge || dE != nil || !dR.Duplicate || !pU.Duplicate || !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 80 || r.ActivePoints != 1000 {
		t.Fatalf("upg=%+v/%v/%+v/%+v/%+v", uR, err, dR, pU, r)
	}

	defH, nilH := NewHandler(svc, "gw", zerolog.Nop()), NewHandler(nil, "gw", zerolog.Nop()).WithTelemetryServiceToken("tel-tok")
	unsecH := NewHandler(NewService(Config{Store: NewMemoryStore(), Now: func() time.Time { return now }}), "gw", zerolog.Nop()).WithTelemetryServiceToken("tel-tok")
	nilRW := httptest.NewRecorder()
	nilH.ServeHTTP(nilRW, httptest.NewRequest("GET", "/internal/flop/routing-weights", nil))
	wantCode("rw", nilRW, 401)

	vbB, _ := json.Marshal(BridgeTelemetryRequest{Proof: p1})
	vb := string(vbB)
	for _, tc := range []struct {
		hd                    http.Handler
		m, rem, tok, xff, bdy string
		w                     int
	}{
		{defH, "POST", "127.0.0.1:1", "", "", vb, 401},
		{defH, "POST", "127.0.0.1:1", "tel-tok", "", vb, 401},
		{nilH, "GET", "203.0.113.10:1", "tel-tok", "", "", 403},
		{nilH, "POST", "127.0.0.1:1", "tel-tok", "", `{}`, 503},
		{unsecH, "POST", "127.0.0.1:1", "tel-tok", "", `{}`, 503},
		{h, "POST", "203.0.113.10:1", "tel-tok", "", vb, 403},
		{h, "POST", "127.0.0.1:1", "tel-tok", "203.0.113.10", vb, 403},
		{h, "POST", "127.0.0.1:1", "", "", vb, 401},
		{h, "POST", "127.0.0.1:1", "gw-sec", "", vb, 401},
		{h, "POST", "127.0.0.1:1", "tel-tok", "", vb, 200},
		{h, "POST", "127.0.0.1:1", "tel-tok", "", `{"proof":"x","unknown":1}`, 400},
	} {
		wantCode(tc.rem, doTel(tc.hd, tc.m, tc.rem, tc.tok, tc.xff, tc.bdy), tc.w)
	}
	wantCode("sk", postTel("POST", BridgeTelemetryRequest{Proof: mkProof(m1H, m1A, "sk", 10), ExecutedAt: now.Add(-10 * time.Minute).Format(time.RFC3339)}), 400)
	if got := DeterministicBridgeTelemetryID("0xch_golden_v1", "0xtx_golden_v1"); got != "bridge:73fbacfdbe668473a0d981f3e4f1cbcd" {
		t.Fatalf("golden: %q", got)
	}
	rlH := NewHandler(svc, "gw-sec", zerolog.Nop()).WithTelemetryServiceToken("tel-tok")
	rlH.telemetryLimiter = newKeyedTelemetryLimiter(0.001, 1, 100, 100)
	rlH.telemetryLimiter.preverifyRate, rlH.telemetryLimiter.preverifyBurst = 0.001, 2
	for i, w := range []int{401, 401, 429} {
		wantCode(fmt.Sprintf("bf%d", i), doTel(rlH, "POST", "127.0.0.1:1", "", "", `{"proof":"f.00"}`), w)
	}
	mkB := func(hx, ad, ch string) string {
		b, _ := json.Marshal(BridgeTelemetryRequest{Proof: mkProof(hx, ad, ch, 10)})
		return string(b)
	}
	wantCode("rl1", doTel(rlH, "POST", "127.0.0.1:1", "tel-tok", "", mkB(m1H, m1A, "rl1")), 200)
	wantCode("rl2", doTel(rlH, "POST", "127.0.0.1:1", "tel-tok", "", mkB(m1H, m1A, "rl2")), 429)
	for i := 0; i < maxTelemetryMinerBuckets; i++ {
		k := fmt.Sprintf("k%d", i)
		rlH.telemetryLimiter.ring[i], rlH.telemetryLimiter.byMiner[k] = k, tokenBucketState{tokens: 0, last: now}
	}
	rlH.telemetryLimiter.ring[0], rlH.telemetryLimiter.ringFilled, rlH.telemetryLimiter.ringCursor = m1H, true, 0
	wantCode("rf", doTel(rlH, "POST", "127.0.0.1:1", "tel-tok", "", mkB(m2H, m2A, "rf")), 429)
	wantCode("rs", doTel(rlH, "POST", "127.0.0.1:1", "tel-tok", "", mkB(m1H, m1A, "rs")), 429)
	rlH.telemetryLimiter.byMiner["k1"] = tokenBucketState{tokens: 1, last: now}
	wantCode("rl3", doTel(rlH, "POST", "127.0.0.1:1", "tel-tok", "", mkB(m2H, m2A, "ro")), 200)
	wantCode("rs2", doTel(rlH, "POST", "127.0.0.1:1", "tel-tok", "", mkB(m1H, m1A, "rs2")), 429)

	unsetP := mkProof(m2H, m2A, "unset", 35)
	_ = postTel("POST", BridgeTelemetryRequest{Proof: unsetP})
	_ = svc.Refresh(ctx)
	preCount := findMiner(m2A).RoutedCount
	if uR, e := execPaid("ru_no", "ab", 100_000, "completed_without_usage", unsetP); e != nil || uR.ZeroReason != "settlement_not_completed" || findMiner(m2A).RoutedCount != preCount {
		t.Fatalf("unset=%+v/%v", uR, e)
	}
	_ = svc.Refresh(ctx)
	if findMiner(m2A).RoutedCount != preCount {
		t.Fatalf("cnt=%d", preCount)
	}
	degSvc := NewService(Config{CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), StoreUnavailable: true, BridgeProofSecret: testBridgeSecret, Now: func() time.Time { return now }})
	degSvc.skipURLValidationForTest = true
	_ = degSvc.Refresh(ctx)
	if dR, e := degSvc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkProof(m1H, m1A, "dg", 20)}); e != nil || !dR.ActiveBridge {
		t.Fatalf("deg=%+v/%v", dR, e)
	}
	svc.cfg.LiveSPEC022Providers = func() map[string]bool { return map[string]bool{"pn": true} }
	_, _ = billingDB.Exec(`INSERT INTO provider_ownership (provider_id, github_user_id) VALUES ('pn', 811)`)
	clCh, _ := svc.IssueChallenge(ctx, ChallengeRequest{SS58Address: m1A, Action: ActionClaim}, "ao", 811)
	if _, e := svc.ClaimMiner(ctx, ClaimRequest{SS58Address: m1A, Nonce: clCh.Nonce, Signature: signTestMessage(t, m1Sk, m1P, []byte(clCh.Message), false)}, "ao", 811); e != nil {
		t.Fatal(e)
	}
	if nR, e := execPaid("rn1", "ab", 100_000, "completed", mkProof(m1H, m1A, "n1", 30)); e != nil || nR.ActiveTier != ActiveTierNative {
		t.Fatalf("nat=%+v/%v", nR, e)
	}
	_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkProof(m1H, m1A, "n2", 15)})
	if sn, _ := svc.Snapshot(); sn.Summary.ActiveNativeMiners != 1 || sn.Summary.ActiveBridgeMiners != 1 {
		t.Fatalf("cnts=%+v", sn.Summary)
	}
	sdP := mkProof(m1H, m1A, "sdu", 45)
	_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: sdP})
	if sdR, e := execPaid("rsd", "ao", 500_000, "completed", sdP); e != nil || sdR.AwardedPointsMicro != 0 || sdR.ZeroReason != "self_dealing" {
		t.Fatalf("sd=%+v/%v", sdR, e)
	}
	mustOptOutMiner(t, svc, m1A, func(m []byte) string { return signTestMessage(t, m1Sk, m1P, m, false) })
	s1, _ := svc.Snapshot()
	_ = svc.Refresh(ctx)
	if s2, _ := svc.Snapshot(); s1.ActiveBridgeCount != 1 || s2.ActiveBridgeCount != 1 {
		t.Fatalf("opt=%d/%d", s1.ActiveBridgeCount, s2.ActiveBridgeCount)
	}
	if mm, e := execPaid(resp1.RequestID, "ab", 100_000, "completed", mkProof(m1H, m1A, "df", 99)); e != nil || !mm.Duplicate || mm.AwardedPointsMicro != 0 {
		t.Fatalf("mm=%+v/%v", mm, e)
	}
	wantCode("gn", postTel("POST", BridgeTelemetryRequest{Proof: mkProof(m2H, m2A, "bg", MaxBridgeTelemetryTurnFlopGN+1)}), 400)
	wantCode("sq", postTel("POST", BridgeTelemetryRequest{RequestID: "rnq", Proof: mkProof(m2H, m2A, "sa", 11)}), 200)
	if ns, e := execPaid("rnq", "ab", 1_000_000, "completed", mkProof(m2H, m2A, "sb", 500_000)); e != nil || ns.Duplicate || ns.AwardedPointsMicro == 0 || findMiner(m2A).RoutedGN < 500_000 {
		t.Fatalf("nq=%+v/%v", ns, e)
	}
	capP := mkProof(m2H, m2A, "cu", 18)
	wantCode("ct", postTel("POST", BridgeTelemetryRequest{Proof: capP}), 200)
	cR, cE := execPaid("rcu", "ab", 200_000, "completed", capP)
	store.mu.RLock()
	cFund, cOwn := store.executions["rcu"].Funding, store.execByChannel["0xcu\x000xtcu"]
	store.mu.RUnlock()
	if cE != nil || !cR.CappedByBuyerLimit || cR.AwardedPointsMicro != 0 || cR.ZeroReason != "single_buyer_daily_cap" || cFund != "prepaid" || cOwn != "rcu" {
		t.Fatalf("cap=%+v/%v/%q/%q", cR, cE, cFund, cOwn)
	}
	svc.mu.Lock()
	svc.cached.Miners[0].ActiveBridge = false
	svc.mu.Unlock()
	store.mu.Lock()
	mUp := store.miners[m2H]
	mUp.WashStatus = WashFlagged
	store.miners[m2H] = mUp
	store.mu.Unlock()
	wR, wE := execPaid("rw", "ab", 100_000, "completed", mkProof(m2H, m2A, "wt", 12))
	store.mu.RLock()
	wVer := store.executions["rw"].BridgeProofVerified
	store.mu.RUnlock()
	_, _, _, _, wTot, _ := store.LoadCampaignState(ctx, now)
	if wE != nil || wR.AwardedPointsMicro != 0 || wR.ZeroReason != "miner_wash_flagged" || findMiner(m2A).ActiveBridge || wVer || wTot.RoutedCountByPub[m2H] != 0 {
		t.Fatalf("w=%+v/%v/%t/%d", wR, wE, wVer, wTot.RoutedCountByPub[m2H])
	}
	if _, e := store.RecordRoutedExecution(ctx, RoutedExecutionRecord{RequestID: "bl", Funding: FundingBridgeTelemetry}, &LedgerEntry{PointsMicro: 1}, 0, 0, now); !errors.Is(e, ErrInvalidInput) {
		t.Fatalf("bl=%v", e)
	}
	coldSt := NewMemoryStore()
	coldSvc := newTelemetryTestSvc(catSrv, coldSt, billingDB, now)
	coldP := mkProof(m1H, m1A, "cd", 28)
	_, _ = coldSvc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: coldP})
	insertTestRoutedCharge(t, billingDB, "hc", "rc", "ab", DefaultFlopModel, DefaultFlopModel, "prepaid", dayStr, 100_000, 0, "completed")
	_, _ = coldSvc.RecordRoutedExecution(ctx, RoutedExecutionRequest{RequestID: "rc", HoldID: "hc", Proof: coldP, Model: DefaultFlopModel})
	_ = coldSvc.Refresh(ctx)
	var ipWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		ipWG.Add(1)
		go func(k int) {
			defer ipWG.Done()
			_, _ = coldSvc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkProof(m1H, m1A, fmt.Sprintf("x%d", k), 10)})
			_, _ = coldSvc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkProof(m2H, m2A, fmt.Sprintf("y%d", k), 10)})
		}(i)
	}
	ipWG.Wait()
	coldSt.mu.RLock()
	pProj := coldSt.projection
	coldSt.mu.RUnlock()
	if cs, _ := coldSvc.Snapshot(); cs.ActiveBridgeCount != 2 || pProj == nil || pProj.ActiveBridgeCount != 2 || cs.Miners[0].ActivePoints != 500 {
		t.Fatalf("cold=%+v/%+v", cs, pProj)
	}
	reCh, _ := svc.IssueChallenge(ctx, ChallengeRequest{SS58Address: m1A, Action: ActionReenroll}, "", 0)
	if _, e := svc.OptOutOrReenroll(ctx, OptOutRequest{SS58Address: m1A, Nonce: reCh.Nonce, Signature: signTestMessage(t, m1Sk, m1P, []byte(reCh.Message), false), Action: ActionReenroll}); e != nil {
		t.Fatal(e)
	}
	store.mu.Lock()
	for k, ex := range store.executions {
		if ex.PubkeyHex == m1H {
			delete(store.executions, k)
		}
	}
	store.mu.Unlock()
	_ = svc.Refresh(ctx)
	if r := findMiner(m1A); r.RoutedCount != 0 || r.RoutedGN != 0 {
		t.Fatalf("re=%+v", r)
	}
	_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkProof(m1H, m1A, "e1", 19)})
	_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkProof(m1H, m1A, "e2", 21)})
	_ = svc.Refresh(ctx)
	if rc, _ := svc.applyBridgeTelemetryToSnapshot(ctx, m1H, m1A, 1, 19, svc.lastMinerCommitSeq[m1A]-1, now); rc != 2 || findMiner(m1A).RoutedGN != 40 {
		t.Fatalf("st=%d", rc)
	}
	tEve := time.Date(2026, 12, 28, 23, 59, 30, 0, time.UTC)
	svc.now = func() time.Time { return tEve }
	eveP := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: m1H, MinerSS58: m1A, ChannelID: "0xm", SettleTx: "0xtm", FlopGN: 14, TS: tEve.Unix()})
	_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: eveP, ExecutedAt: "2026-12-29T00:00:10Z"})
	svc.now = func() time.Time { return tEve.Add(3 * time.Minute) }
	if mnR, mnE := execPaidD("rmn", "ab", "2026-12-29", 100_000, "completed", eveP); mnE != nil || mnR.AwardedPointsMicro == 0 || !store.executions["rmn"].ExecutedAt.Equal(tEve) {
		t.Fatalf("mn=%+v/%v", mnR, mnE)
	}
	svc.now = func() time.Time { return now }
	store.mu.Lock()
	store.executions["pc"] = RoutedExecutionRecord{RequestID: "pc", PubkeyHex: m1H, MinerSS58: m1A, Funding: "prepaid", FlopGN: MaxDailyBridgeTelemetryGNPerMiner - 10, BridgeProofVerified: false, ExecutedAt: now}
	store.mu.Unlock()
	if cU, e := svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkProof(m1H, m1A, "rc", 20)}); e != nil || cU.Ignored != "daily_telemetry_cap" {
		t.Fatalf("rc=%+v/%v", cU, e)
	}
}

func TestBridgeTelemetryConcurrentUpgradeAndReplayRace(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	db := setupActiveTestBillingDB(t)
	mA, mP, _ := testMinerKey(t, "tr")
	m2A, m2P, _ := testMinerKey(t, "t2")
	mH, m2H := ss58.CanonicalPubkeyHex(mP), ss58.CanonicalPubkeyHex(m2P)
	mem := NewMemoryStore()
	svc := newTelemetryTestSvc(newTelemetryTestCatSrv(t, now, validSnapshotMiner(mA, "https://198-51-100-99.sslip.io"), validSnapshotMiner(m2A, "https://198-51-100-98.sslip.io")), mem, db, now)
	_ = svc.Refresh(ctx)
	for i := 0; i < 8; i++ {
		insertTestRoutedCharge(t, db, fmt.Sprintf("hr%d", i), fmt.Sprintf("rr%d", i), fmt.Sprintf("ar%d", i), DefaultFlopModel, DefaultFlopModel, "prepaid", "2026-12-28", 200_000, 0, "completed")
	}
	mkP := func(h, a, c string, gn float64) string {
		return signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: h, MinerSS58: a, ChannelID: "0x" + c, SettleTx: "0xt" + c, FlopGN: gn, TS: now.Unix()})
	}
	sp := mkP(mH, mA, "cr", 64)
	var wg sync.WaitGroup
	var wins, reps atomic.Int32
	var aw atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: sp}) }()
		go func(k int) {
			defer wg.Done()
			if r, e := svc.RecordRoutedExecution(ctx, RoutedExecutionRequest{RequestID: fmt.Sprintf("rr%d", k), HoldID: fmt.Sprintf("hr%d", k), Proof: sp, Model: DefaultFlopModel}); errors.Is(e, ErrProofReplayed) {
				reps.Add(1)
			} else if e != nil {
				t.Error(e)
			} else {
				wins.Add(1)
				aw.Add(r.AwardedPointsMicro)
			}
		}(i)
	}
	wg.Wait()

	p2u := mkP(m2H, m2A, "u0", 30)
	_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: p2u})
	insertTestRoutedCharge(t, db, "hu0", "ru0", "au0", DefaultFlopModel, DefaultFlopModel, "prepaid", "2026-12-28", 100_000, 0, "completed")
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkP(m2H, m2A, fmt.Sprintf("u%d", k+1), 10)})
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, e := svc.RecordRoutedExecution(ctx, RoutedExecutionRequest{RequestID: "ru0", HoldID: "hu0", Proof: p2u, Model: DefaultFlopModel}); e != nil {
			t.Error(e)
		}
	}()
	wg.Wait()
	day := now.Truncate(24 * time.Hour)
	mem.AppendLedgerEntryForTest(LedgerEntry{PubkeyHex: m2H, EpochDay: day, Track: TrackActiveMalibuRouted, PointsMicro: 500 * PointsMicroPerPoint, IdempotencyKey: "active:st", SourceRef: "routed:st", Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion})
	svc.applyActiveAwardToSnapshot(ctx, m2H, m2A, TrackActiveMalibuRouted, 500*PointsMicroPerPoint, 1, 30, 1, day, now)

	_, _, _, _, dbTot, _ := svc.store.LoadCampaignState(ctx, now)
	pre, _ := svc.Snapshot()
	_ = svc.Refresh(ctx)
	post, _ := svc.Snapshot()
	if wins.Load() != 1 || reps.Load() != 7 || aw.Load() != 1_000*PointsMicroPerPoint || pre.ActiveBridgeCount != 2 || pre.Summary.ActiveBridgeMiners != post.Summary.ActiveBridgeMiners {
		t.Fatalf("race=%d/%d/%d", wins.Load(), reps.Load(), aw.Load())
	}
	for i := range pre.Miners {
		a, b := pre.Miners[i], post.Miners[i]
		pH := mH
		if a.SS58Address == m2A {
			pH = m2H
		}
		if a.SS58Address != b.SS58Address || a.ActiveTier != b.ActiveTier || a.ActivePoints != b.ActivePoints || !a.ActiveBridge || a.RoutedCount != dbTot.RoutedCountByPub[pH] || a.RoutedGN != dbTot.RoutedGNByPub[pH] {
			t.Fatalf("pre=%+v post=%+v", a, b)
		}
	}
}

type slowExecStore struct {
	Store
	entered, release chan struct{}
	once             sync.Once
}

func (s *slowExecStore) RecordRoutedExecution(ctx context.Context, rec RoutedExecutionRecord, ledger *LedgerEntry, capMicro int64, minBuyers int, now time.Time) (RoutedExecutionCommitResult, error) {
	s.once.Do(func() { close(s.entered); <-s.release })
	return s.Store.RecordRoutedExecution(ctx, rec, ledger, capMicro, minBuyers, now)
}

func TestBridgeTelemetryConcurrentOptOutAndSnapshot(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	m1A, m1P, m1Sk := testMinerKey(t, "o1")
	m2A, m2P, _ := testMinerKey(t, "o2")
	m1H, m2H := ss58.CanonicalPubkeyHex(m1P), ss58.CanonicalPubkeyHex(m2P)
	slow := &slowExecStore{Store: NewMemoryStore(), entered: make(chan struct{}), release: make(chan struct{})}
	svc := newTelemetryTestSvc(newTelemetryTestCatSrv(t, now, validSnapshotMiner(m1A, "https://198-51-100-5.sslip.io"), validSnapshotMiner(m2A, "https://198-51-100-6.sslip.io")), slow, nil, now)
	_ = svc.Refresh(ctx)
	mkP := func(h, a, c string) string {
		return signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: h, MinerSS58: a, ChannelID: "0x" + c, SettleTx: "0xt" + c, FlopGN: 10, TS: now.Unix()})
	}
	st := make(chan error, 1)
	go func() {
		_, e := svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkP(m2H, m2A, "s")})
		st <- e
	}()
	<-slow.entered
	mustOptOutMiner(t, svc, m1A, func(m []byte) string { return signTestMessage(t, m1Sk, m1P, m, false) })
	_ = svc.Refresh(ctx)
	close(slow.release)
	if e := <-st; e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkP(m1H, m1A, fmt.Sprintf("a%d", i))})
			_, _ = svc.RecordBridgeTelemetry(ctx, BridgeTelemetryRequest{Proof: mkP(m2H, m2A, fmt.Sprintf("b%d", i))})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			_, _ = svc.Snapshot()
			_ = svc.RoutingWeights()
		}
	}()
	wg.Wait()
	_ = svc.Refresh(ctx)
	if s, e := svc.Snapshot(); e != nil || len(s.Miners) != 1 || s.Miners[0].SS58Address != m2A || s.ActiveBridgeCount != 1 {
		t.Fatalf("opt=%+v/%v", s, e)
	}
}
