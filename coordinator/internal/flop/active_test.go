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
	"github.com/lib/pq"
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
	now, dayStr := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), "2026-12-28"
	billingDB := setupActiveTestBillingDB(t)
	mCleanAddr, mCleanPub, mCleanSk := testMinerKey(t, "telemetry-clean-1")
	mClean2Addr, mClean2Pub, _ := testMinerKey(t, "telemetry-clean-2")
	mOptAddr, mOptPub, mOptSk := testMinerKey(t, "telemetry-optout")
	mWashAddr, mWashPub, _ := testMinerKey(t, "telemetry-wash")
	mCleanHex, mClean2Hex := ss58.CanonicalPubkeyHex(mCleanPub), ss58.CanonicalPubkeyHex(mClean2Pub)
	mOptHex, mWashHex := ss58.CanonicalPubkeyHex(mOptPub), ss58.CanonicalPubkeyHex(mWashPub)

	washMiner := validSnapshotMiner(mWashAddr, "https://198-51-103-40.sslip.io")
	washMiner.Reliability.GNTotal, washMiner.Reliability.PaidFLOP = 100, 5000
	snapBody, _ := json.Marshal(CatalogSnapshot{GeneratedAt: now.Format(time.RFC3339), Miners: []SnapshotMiner{
		validSnapshotMiner(mCleanAddr, "https://198-51-100-10.sslip.io"),
		validSnapshotMiner(mClean2Addr, "https://198-51-101-20.sslip.io"),
		validSnapshotMiner(mOptAddr, "https://198-51-102-30.sslip.io"),
		washMiner,
	}})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(snapBody) }))
	defer catSrv.Close()

	store := NewMemoryStore()
	svc := NewService(Config{CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), Store: store, BridgeProofSecret: testBridgeSecret, BillingReadDB: billingDB, Now: func() time.Time { return now }})
	svc.skipURLValidationForTest = true
	optCh, err := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mOptAddr, Action: ActionOptOut}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{SS58Address: mOptAddr, Nonce: optCh.Nonce, Signature: signTestMessage(t, mOptSk, mOptPub, []byte(optCh.Message), false), Action: ActionOptOut}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(svc, "gw-internal-secret", zerolog.Nop())
	mkProof := func(hexStr, addr, ch string, gn float64) string {
		return signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: hexStr, MinerSS58: addr, ChannelID: "0x" + ch, SettleTx: "0xt" + ch, FlopGN: gn, TS: now.Unix()})
	}
	doTel := func(handler http.Handler, method, remote, bearer, xff, rawBody string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/internal/flop/bridge-telemetry", strings.NewReader(rawBody))
		r.RemoteAddr = remote
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}
	postTelemetry := func(method string, req BridgeTelemetryRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		return doTel(h, method, "127.0.0.1:54321", "", "", string(b))
	}
	wantCode := func(label string, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("%s: got %d (%s), want %d", label, rec.Code, rec.Body.String(), want)
		}
	}
	findMiner := func(addr string) LeaderboardMiner {
		snap, err := svc.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range snap.Miners {
			if m.SS58Address == addr {
				return m
			}
		}
		return LeaderboardMiner{}
	}

	// 1. Method & auth guards.
	wantCode("get_405", postTelemetry(http.MethodGet, BridgeTelemetryRequest{}), http.StatusMethodNotAllowed)
	unauthRW := httptest.NewRecorder()
	h.ServeHTTP(unauthRW, httptest.NewRequest(http.MethodGet, "/internal/flop/routing-weights", nil))
	wantCode("rw_401", unauthRW, http.StatusUnauthorized)
	wantCode("missing_proof", postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_missing"}), http.StatusUnauthorized)
	forgedProof := signTestBridgeProof(t, "wrong-secret", BridgeProofPayload{PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xf", SettleTx: "0xtf", FlopGN: 42, TS: now.Unix()})
	wantCode("forged_proof", postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_forged", Proof: forgedProof}), http.StatusUnauthorized)

	// 2. Valid proof awards 0 points, sets ActiveBridge=true, RoutedCount=1, RoutedGN=125.
	validProof1 := mkProof(mCleanHex, mCleanAddr, "bt_1", 125.4)
	rec1 := postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: validProof1, Model: "Qwen/Qwen3-14B", ExecutedAt: now.Format(time.RFC3339)})
	wantCode("valid_1", rec1, http.StatusOK)
	var resp1 BridgeTelemetryResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	snap, _ := svc.Snapshot()
	if !resp1.ActiveBridge || resp1.RoutedCount != 1 || resp1.FlopGN != 125.4 || resp1.RequestID == "" || snap.Summary.ActiveBridgeMiners != 1 || snap.ActiveBridgeCount != 1 || snap.Summary.TotalActivePoints != 0 {
		t.Fatalf("unexpected resp1=%+v summary=%+v", resp1, snap.Summary)
	}
	if r := findMiner(mCleanAddr); !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 125 || r.ActivePoints != 0 || r.ActiveTier != ActiveTierNone {
		t.Fatalf("unexpected cleanRow: %+v", r)
	}

	// 3. Duplicate request_id -> 200 Duplicate=true; replayed (channel, tx) across different request_id -> 409.
	recDup := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: resp1.RequestID, Proof: validProof1})
	var respDup BridgeTelemetryResponse
	_ = json.Unmarshal(recDup.Body.Bytes(), &respDup)
	if recDup.Code != http.StatusOK || !respDup.Duplicate || !respDup.ActiveBridge {
		t.Fatalf("expected duplicate=true, got %d %+v", recDup.Code, respDup)
	}
	wantCode("replay_409", postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_diff_id", Proof: validProof1}), http.StatusConflict)

	// 4. Opted-out and wash-flagged miners ignored without persisting executions or inflating ActiveBridgeCount.
	for _, tc := range []struct{ id, addr, hex, want string }{
		{"bt_opt", mOptAddr, mOptHex, "miner_opted_out"},
		{"bt_wash", mWashAddr, mWashHex, "miner_wash_flagged"},
	} {
		rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: tc.id, Proof: mkProof(tc.hex, tc.addr, tc.id, 50)})
		var body BridgeTelemetryResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusOK || body.ActiveBridge || body.Ignored != tc.want {
			t.Fatalf("%s got %d %+v", tc.id, rec.Code, body)
		}
	}
	store.mu.RLock()
	execCount := len(store.executions)
	store.mu.RUnlock()
	if execCount != 1 {
		t.Fatalf("expected 1 persisted execution, got %d", execCount)
	}

	// 5. Survives Refresh() via LoadCampaignState with 0 points.
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := findMiner(mCleanAddr); !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 125 || r.ActivePoints != 0 {
		t.Fatalf("after Refresh unexpected row: %+v", r)
	}

	// 6. Paid routed-execution upgrades prior telemetry turn cleanly (1000 pts, RoutedCount=1).
	paidProof := mkProof(mClean2Hex, mClean2Addr, "upg", 80)
	wantCode("pre_upg_tel", postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: paidProof}), http.StatusOK)
	insertTestRoutedCharge(t, billingDB, "hold_upg_1", "req_upg_1", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 200_000, 0, "completed")
	upgResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_upg_1", HoldID: "hold_upg_1", Proof: paidProof, Model: "Qwen/Qwen3-14B"})
	dupPaid, dupErr := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_upg_1", HoldID: "hold_upg_1", Proof: paidProof, Model: "Qwen/Qwen3-14B"})
	if err != nil || upgResp.AwardedPointsMicro != 1_000*PointsMicroPerPoint || upgResp.ActiveTier != ActiveTierBridge || dupErr != nil || !dupPaid.Duplicate {
		t.Fatalf("upgrade/dup unexpected: upg=%+v(%v) dup=%+v(%v)", upgResp, err, dupPaid, dupErr)
	}
	if r := findMiner(mClean2Addr); !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 80 || r.ActivePoints != 1000 {
		t.Fatalf("mClean2 after upgrade: %+v", r)
	}
	var postUpgTel BridgeTelemetryResponse
	_ = json.Unmarshal(postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: paidProof}).Body.Bytes(), &postUpgTel)
	if !postUpgTel.Duplicate {
		t.Fatalf("expected post-upgrade telemetry Duplicate=true, got %+v", postUpgTel)
	}

	// 7. Nil-service ordering, loopback/proxy/bearer boundaries, strict JSON, executed_at skew, and per-miner rate limit.
	nilH := NewHandler(nil, "gw-internal-secret", zerolog.Nop())
	nilRW := httptest.NewRecorder()
	nilH.ServeHTTP(nilRW, httptest.NewRequest(http.MethodGet, "/internal/flop/routing-weights", nil))
	wantCode("nil_rw_401", nilRW, http.StatusUnauthorized)
	wantCode("nil_remote_403", doTel(nilH, http.MethodGet, "203.0.113.10:54321", "", "", ""), http.StatusForbidden)
	wantCode("nil_loop_503", doTel(nilH, http.MethodPost, "127.0.0.1:54321", "", "", `{}`), http.StatusServiceUnavailable)

	validBodyBytes, _ := json.Marshal(BridgeTelemetryRequest{Proof: validProof1})
	validBody := string(validBodyBytes)
	wantCode("remote_403", doTel(h, http.MethodPost, "203.0.113.10:54321", "", "", validBody), http.StatusForbidden)
	wantCode("xff_403", doTel(h, http.MethodPost, "127.0.0.1:54321", "", "203.0.113.10", validBody), http.StatusForbidden)

	tokH := NewHandler(svc, "gw-internal-secret", zerolog.Nop()).WithTelemetryServiceToken("tel-tok")
	wantCode("tok_missing_401", doTel(tokH, http.MethodPost, "127.0.0.1:54321", "", "", validBody), http.StatusUnauthorized)
	wantCode("tok_gw_rejected_401", doTel(tokH, http.MethodPost, "127.0.0.1:54321", "gw-internal-secret", "", validBody), http.StatusUnauthorized)
	wantCode("tok_remote_200", doTel(tokH, http.MethodPost, "203.0.113.10:54321", "tel-tok", "", validBody), http.StatusOK)

	derivedTok := DeriveBridgeTelemetryToken(testBridgeSecret)
	lbH := NewHandler(svc, "gw-internal-secret", zerolog.Nop()).WithLoopbackTelemetryBearer(derivedTok)
	wantCode("lb_remote_403", doTel(lbH, http.MethodPost, "203.0.113.10:54321", derivedTok, "", validBody), http.StatusForbidden)
	wantCode("lb_no_tok_401", doTel(lbH, http.MethodPost, "127.0.0.1:54321", "", "", validBody), http.StatusUnauthorized)
	wantCode("lb_gw_rejected_401", doTel(lbH, http.MethodPost, "127.0.0.1:54321", "gw-internal-secret", "", validBody), http.StatusUnauthorized)
	wantCode("lb_ok_200", doTel(lbH, http.MethodPost, "127.0.0.1:54321", derivedTok, "", validBody), http.StatusOK)

	wantCode("unknown_field_400", doTel(h, http.MethodPost, "127.0.0.1:54321", "", "", `{"proof":"x","unknown":1}`), http.StatusBadRequest)
	wantCode("skew_400", postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: mkProof(mCleanHex, mCleanAddr, "skew", 10), ExecutedAt: now.Add(-10 * time.Minute).Format(time.RFC3339)}), http.StatusBadRequest)

	rlH := NewHandler(svc, "gw-internal-secret", zerolog.Nop())
	rlH.telemetryLimiter = newKeyedTelemetryLimiter(0.001, 1, 100, 100)
	for i := 0; i < 3; i++ {
		wantCode("bad_flood_401", doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", `{"proof":"forged.00"}`), http.StatusUnauthorized)
	}
	mkBody := func(hexStr, addr, ch string) string {
		b, _ := json.Marshal(BridgeTelemetryRequest{Proof: mkProof(hexStr, addr, ch, 10)})
		return string(b)
	}
	wantCode("rl_first_200", doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", mkBody(mCleanHex, mCleanAddr, "rl1")), http.StatusOK)
	wantCode("rl_second_429", doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", mkBody(mCleanHex, mCleanAddr, "rl2")), http.StatusTooManyRequests)
	wantCode("rl_other_200", doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", mkBody(mClean2Hex, mClean2Addr, "rl_other")), http.StatusOK)

	// 8. Cold-cache zero-award upgrade, degraded StoreUnavailable, empty secret 503, 10x native tier counts, self-dealing, opt-out, and wash transition.
	unsettledP := mkProof(mClean2Hex, mClean2Addr, "unset", 35)
	_ = postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: unsettledP})
	_ = svc.Refresh(context.Background())
	preCount := findMiner(mClean2Addr).RoutedCount
	svc.mu.Lock()
	for i := range svc.cached.Miners {
		if svc.cached.Miners[i].SS58Address == mClean2Addr {
			svc.cached.Miners[i].RoutedCount = 0
		}
	}
	svc.mu.Unlock()
	insertTestRoutedCharge(t, billingDB, "hold_unset", "req_unset", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed_without_usage")
	if uResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_unset", HoldID: "hold_unset", Proof: unsettledP, Model: "Qwen/Qwen3-14B"}); err != nil || uResp.ZeroReason != "settlement_not_completed" || findMiner(mClean2Addr).RoutedCount != preCount {
		t.Fatalf("unsettled upgrade unexpected: %+v err=%v", uResp, err)
	}
	_ = svc.Refresh(context.Background())
	if findMiner(mClean2Addr).RoutedCount != preCount {
		t.Fatalf("expected RoutedCount=%d after Refresh", preCount)
	}

	degSvc := NewService(Config{CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), StoreUnavailable: true, BridgeProofSecret: testBridgeSecret, Now: func() time.Time { return now }})
	degSvc.skipURLValidationForTest = true
	if err := degSvc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dResp, err := degSvc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: mkProof(mCleanHex, mCleanAddr, "deg", 20)}); err != nil || !dResp.ActiveBridge {
		t.Fatalf("degraded telemetry failed: %+v err=%v", dResp, err)
	}
	wantCode("empty_secret_503", doTel(NewHandler(NewService(Config{Store: NewMemoryStore(), Now: func() time.Time { return now }}), "gw-internal-secret", zerolog.Nop()), http.MethodPost, "127.0.0.1:54321", "", "", `{}`), http.StatusServiceUnavailable)

	svc.cfg.LiveSPEC022Providers = func() map[string]bool { return map[string]bool{"prov_native_1": true} }
	_, _ = billingDB.Exec(`INSERT INTO provider_ownership (provider_id, github_user_id) VALUES ('prov_native_1', 811)`)
	clCh, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mCleanAddr, Action: ActionClaim}, "acct_self_owner", 811)
	if _, err := svc.ClaimMiner(context.Background(), ClaimRequest{SS58Address: mCleanAddr, Nonce: clCh.Nonce, Signature: signTestMessage(t, mCleanSk, mCleanPub, []byte(clCh.Message), false)}, "acct_self_owner", 811); err != nil {
		t.Fatal(err)
	}
	insertTestRoutedCharge(t, billingDB, "hold_nat1", "req_nat1", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if nResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_nat1", HoldID: "hold_nat1", Proof: mkProof(mCleanHex, mCleanAddr, "nat1", 30), Model: "Qwen/Qwen3-14B"}); err != nil || nResp.ActiveTier != ActiveTierNative {
		t.Fatalf("expected 10x native upgrade, got %+v err=%v", nResp, err)
	}
	if _, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: mkProof(mCleanHex, mCleanAddr, "nat2", 15)}); err != nil {
		t.Fatal(err)
	}
	if sn, _ := svc.Snapshot(); sn.Summary.ActiveNativeMiners != 1 || sn.Summary.ActiveBridgeMiners != 1 {
		t.Fatalf("expected 1 native + 1 bridge miner, got %+v", sn.Summary)
	}

	sdProof := mkProof(mCleanHex, mCleanAddr, "sd_u", 45)
	_, _ = svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: sdProof})
	insertTestRoutedCharge(t, billingDB, "hold_sdu", "req_sdu", "acct_self_owner", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 500_000, 0, "completed")
	if sdResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_sdu", HoldID: "hold_sdu", Proof: sdProof, Model: "Qwen/Qwen3-14B"}); err != nil || sdResp.AwardedPointsMicro != 0 || sdResp.ZeroReason != "self_dealing" {
		t.Fatalf("expected self_dealing 0 pts, got %+v err=%v", sdResp, err)
	}

	optCleanCh, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mCleanAddr, Action: ActionOptOut}, "", 0)
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{SS58Address: mCleanAddr, Nonce: optCleanCh.Nonce, Signature: signTestMessage(t, mCleanSk, mCleanPub, []byte(optCleanCh.Message), false), Action: ActionOptOut}); err != nil {
		t.Fatal(err)
	}
	s1, _ := svc.Snapshot()
	_ = svc.Refresh(context.Background())
	s2, _ := svc.Snapshot()
	if s1.ActiveBridgeCount != 1 || s2.ActiveBridgeCount != 1 {
		t.Fatalf("expected ActiveBridgeCount=1 after opt-out (got %d then %d)", s1.ActiveBridgeCount, s2.ActiveBridgeCount)
	}

	insertTestRoutedCharge(t, billingDB, "hold_mch", resp1.RequestID, "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if mm, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: resp1.RequestID, HoldID: "hold_mch", Proof: mkProof(mCleanHex, mCleanAddr, "diff", 99), Model: "Qwen/Qwen3-14B"}); err != nil || !mm.Duplicate || mm.AwardedPointsMicro != 0 {
		t.Fatalf("expected Duplicate=true on mismatched same bridge: request_id, got %+v err=%v", mm, err)
	}
	// Non-"bridge:" telemetry request_id is namespaced under "bridge:" so it can never squat on a paid request_id.
	wantCode("squat_tel", postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "req_paid_nosquat", Proof: mkProof(mClean2Hex, mClean2Addr, "sq_a", 11)}), http.StatusOK)
	insertTestRoutedCharge(t, billingDB, "hold_nosquat", "req_paid_nosquat", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if ns, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_paid_nosquat", HoldID: "hold_nosquat", Proof: mkProof(mClean2Hex, mClean2Addr, "sq_b", 22), Model: "Qwen/Qwen3-14B"}); err != nil || ns.Duplicate || ns.AwardedPointsMicro != 500*PointsMicroPerPoint {
		t.Fatalf("expected paid request_id unaffected by telemetry request_id, got %+v err=%v", ns, err)
	}

	washTransP := mkProof(mClean2Hex, mClean2Addr, "wtr", 12)
	_, _ = svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: washTransP})
	store.mu.Lock()
	mUp := store.miners[mClean2Hex]
	mUp.WashStatus = WashFlagged
	store.miners[mClean2Hex] = mUp
	store.mu.Unlock()
	insertTestRoutedCharge(t, billingDB, "hold_wtr", "req_wtr", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if wResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_wtr", HoldID: "hold_wtr", Proof: washTransP, Model: "Qwen/Qwen3-14B"}); err != nil || wResp.AwardedPointsMicro != 0 || wResp.ZeroReason != "miner_wash_flagged" {
		t.Fatalf("expected miner_wash_flagged 0 pts, got %+v err=%v", wResp, err)
	}
	store.mu.RLock()
	wtrVerified := store.executions["req_wtr"].BridgeProofVerified
	store.mu.RUnlock()
	if !wtrVerified {
		t.Fatal("expected upgraded telemetry row to preserve BridgeProofVerified=true")
	}
}

func TestBridgeTelemetryConcurrentUpgradeAndReplayRace(t *testing.T) {
	now := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	billingDB := setupActiveTestBillingDB(t)
	mAddr, mPub, _ := testMinerKey(t, "telemetry-race-miner")
	mHex := ss58.CanonicalPubkeyHex(mPub)
	snapBody, _ := json.Marshal(CatalogSnapshot{GeneratedAt: now.Format(time.RFC3339), Miners: []SnapshotMiner{validSnapshotMiner(mAddr, "https://198-51-100-99.sslip.io")}})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(snapBody) }))
	defer catSrv.Close()

	svc := NewService(Config{CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), Store: NewMemoryStore(), BridgeProofSecret: testBridgeSecret, BillingReadDB: billingDB, Now: func() time.Time { return now }})
	svc.skipURLValidationForTest = true
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		insertTestRoutedCharge(t, billingDB, fmt.Sprintf("hold_r_%d", i), fmt.Sprintf("req_r_%d", i), fmt.Sprintf("acct_r_%d", i), "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", "2026-12-28", 200_000, 0, "completed")
	}
	sharedProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mHex, MinerSS58: mAddr, ChannelID: "0xch_r", SettleTx: "0xtx_r", FlopGN: 64, TS: now.Unix()})
	gate := make(chan struct{})
	var wg sync.WaitGroup
	var wins, replays atomic.Int32
	var awarded atomic.Int64
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-gate
			if _, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: sharedProof}); err != nil && !errors.Is(err, ErrProofReplayed) {
				t.Errorf("telemetry race: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			<-gate
			resp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: fmt.Sprintf("req_r_%d", i), HoldID: fmt.Sprintf("hold_r_%d", i), Proof: sharedProof, Model: "Qwen/Qwen3-14B"})
			if errors.Is(err, ErrProofReplayed) {
				replays.Add(1)
			} else if err != nil {
				t.Errorf("paid race: %v", err)
			} else {
				wins.Add(1)
				awarded.Add(resp.AwardedPointsMicro)
			}
		}()
	}
	close(gate)
	wg.Wait()
	_ = svc.Refresh(context.Background())
	snap, _ := svc.Snapshot()
	if wins.Load() != 1 || replays.Load() != 7 || awarded.Load() != 1_000*PointsMicroPerPoint || snap.ActiveBridgeCount != 1 || snap.Miners[0].RoutedCount != 1 || snap.Miners[0].RoutedGN != 64 || snap.Miners[0].ActivePoints != 1000 {
		t.Fatalf("race unexpected: wins=%d replays=%d awarded=%d miner=%+v", wins.Load(), replays.Load(), awarded.Load(), snap.Miners[0])
	}
}

type slowExecStore struct {
	Store
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *slowExecStore) RecordRoutedExecution(ctx context.Context, rec RoutedExecutionRecord, ledger *LedgerEntry, capMicro int64, minBuyers int, now time.Time) (RoutedExecutionCommitResult, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.Store.RecordRoutedExecution(ctx, rec, ledger, capMicro, minBuyers, now)
}

func TestBridgeTelemetryConcurrentOptOutAndSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	m1Addr, m1Pub, m1Sk := testMinerKey(t, "optout-race-1")
	m2Addr, m2Pub, _ := testMinerKey(t, "optout-race-2")
	m1Hex, m2Hex := ss58.CanonicalPubkeyHex(m1Pub), ss58.CanonicalPubkeyHex(m2Pub)
	snapBody, _ := json.Marshal(CatalogSnapshot{GeneratedAt: now.Format(time.RFC3339), Miners: []SnapshotMiner{validSnapshotMiner(m1Addr, "https://198-51-100-51.sslip.io"), validSnapshotMiner(m2Addr, "https://198-51-100-52.sslip.io")}})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(snapBody) }))
	defer catSrv.Close()

	slowSt := &slowExecStore{Store: NewMemoryStore(), entered: make(chan struct{}), release: make(chan struct{})}
	svc := NewService(Config{CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), Store: slowSt, BridgeProofSecret: testBridgeSecret, Now: func() time.Time { return now }})
	svc.skipURLValidationForTest = true
	_ = svc.Refresh(context.Background())
	optCh, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: m1Addr, Action: ActionOptOut}, "", 0)
	optSig := signTestMessage(t, m1Sk, m1Pub, []byte(optCh.Message), false)

	// Prove a stalled DB write in RecordBridgeTelemetry never blocks OptOutOrReenroll, Refresh, or Snapshot.
	stalledDone := make(chan error, 1)
	go func() {
		_, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: m2Hex, MinerSS58: m2Addr, ChannelID: "0xstall", SettleTx: "0xtstall", FlopGN: 10, TS: now.Unix()})})
		stalledDone <- err
	}()
	<-slowSt.entered
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{SS58Address: m1Addr, Nonce: optCh.Nonce, Signature: optSig, Action: ActionOptOut}); err != nil {
		t.Fatalf("opt-out blocked/failed while telemetry DB write stalled: %v", err)
	}
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh blocked/failed while telemetry DB write stalled: %v", err)
	}
	close(slowSt.release)
	if err := <-stalledDone; err != nil {
		t.Fatalf("stalled telemetry write failed: %v", err)
	}

	var wg sync.WaitGroup
	gate := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-gate
		for i := 0; i < 12; i++ {
			_, _ = svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: m1Hex, MinerSS58: m1Addr, ChannelID: fmt.Sprintf("0xo1_%d", i), SettleTx: fmt.Sprintf("0xto1_%d", i), FlopGN: 10, TS: now.Unix()})})
			_, _ = svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: m2Hex, MinerSS58: m2Addr, ChannelID: fmt.Sprintf("0xo2_%d", i), SettleTx: fmt.Sprintf("0xto2_%d", i), FlopGN: 10, TS: now.Unix()})})
		}
	}()
	go func() {
		defer wg.Done()
		<-gate
		for i := 0; i < 12; i++ {
			_, _ = svc.Snapshot()
			_ = svc.RoutingWeights()
		}
	}()
	close(gate)
	wg.Wait()
	_ = svc.Refresh(context.Background())
	if snap, err := svc.Snapshot(); err != nil || len(snap.Miners) != 1 || snap.Miners[0].SS58Address != m2Addr || snap.ActiveBridgeCount != 1 {
		t.Fatalf("post-race opt-out unexpected: %+v err=%v", snap, err)
	}
}

func TestPGUniqueViolationConstraintClassification(t *testing.T) {
	reqErr := &pq.Error{Code: "23505", Constraint: "flop_routed_executions_request_id_key"}
	chErr := &pq.Error{Code: "23505", Constraint: "idx_flop_routed_executions_channel_settle_tx"}
	otherErr := &pq.Error{Code: "23505", Constraint: "flop_miner_claims_pubkey_hex_key"}
	if !isPGRequestIDUniqueViolation(reqErr) || isPGRequestIDUniqueViolation(chErr) || isPGRequestIDUniqueViolation(otherErr) {
		t.Fatalf("unexpected request_id 23505 classification")
	}
	if !isPGChannelSettleUniqueViolation(chErr) || isPGChannelSettleUniqueViolation(reqErr) || isPGChannelSettleUniqueViolation(otherErr) {
		t.Fatalf("unexpected channel_settle_tx 23505 classification")
	}
}
