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
	mCleanHex, mClean2Hex := ss58.CanonicalPubkeyHex(mCleanPub), ss58.CanonicalPubkeyHex(mClean2Pub)
	mOptHex, mWashHex := ss58.CanonicalPubkeyHex(mOptPub), ss58.CanonicalPubkeyHex(mWashPub)

	washMiner := validSnapshotMiner(mWashAddr, "https://198-51-103-40.sslip.io")
	washMiner.Reliability.GNTotal, washMiner.Reliability.PaidFLOP = 100, 5000

	snapBody, _ := json.Marshal(CatalogSnapshot{
		GeneratedAt: now.Format(time.RFC3339),
		Miners: []SnapshotMiner{
			validSnapshotMiner(mCleanAddr, "https://198-51-100-10.sslip.io"),
			validSnapshotMiner(mClean2Addr, "https://198-51-101-20.sslip.io"),
			validSnapshotMiner(mOptAddr, "https://198-51-102-30.sslip.io"),
			washMiner,
		},
	})
	catSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(snapBody) }))
	defer catSrv.Close()

	store := NewMemoryStore()
	svc := NewService(Config{
		CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), Store: store,
		BridgeProofSecret: testBridgeSecret, BillingReadDB: billingDB, Now: func() time.Time { return now },
	})
	svc.skipURLValidationForTest = true

	optCh, err := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mOptAddr, Action: ActionOptOut}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{
		SS58Address: mOptAddr, Nonce: optCh.Nonce, Signature: signTestMessage(t, mOptSk, mOptPub, []byte(optCh.Message), false), Action: ActionOptOut,
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(svc, "gw-internal-secret", zerolog.Nop())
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

	// 1. Method & auth guards across routes.
	if rec := postTelemetry(http.MethodGet, BridgeTelemetryRequest{}); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
	unauthRW := httptest.NewRecorder()
	h.ServeHTTP(unauthRW, httptest.NewRequest(http.MethodGet, "/internal/flop/routing-weights", nil))
	if unauthRW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on routing-weights, got %d", unauthRW.Code)
	}
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_missing"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing proof expected 401, got %d", rec.Code)
	}
	forgedProof := signTestBridgeProof(t, "wrong-secret", BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_f", SettleTx: "0xtx_f", FlopGN: 42, TS: now.Unix(),
	})
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_forged", Proof: forgedProof}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged proof expected 401, got %d", rec.Code)
	}

	// 2. Valid proof awards 0 points, sets ActiveBridge=true, RoutedCount=1, RoutedGN=125, ActiveBridgeCount=1.
	validProof1 := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xch_bt_1", SettleTx: "0xtx_bt_1", FlopGN: 125.4, PromptTokens: 32, CompletionTokens: 16, TS: now.Unix(),
	})
	rec1 := postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: validProof1, Model: "Qwen/Qwen3-14B", ExecutedAt: now.Format(time.RFC3339)})
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", rec1.Code, rec1.Body.String())
	}
	var resp1 BridgeTelemetryResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if !resp1.ActiveBridge || resp1.RoutedCount != 1 || resp1.FlopGN != 125.4 || resp1.RequestID == "" {
		t.Fatalf("unexpected resp1: %+v", resp1)
	}
	snap, _ := svc.Snapshot()
	if snap.Summary.ActiveBridgeMiners != 1 || snap.ActiveBridgeCount != 1 || snap.Summary.TotalActivePoints != 0 {
		t.Fatalf("unexpected summary: %+v count=%d", snap.Summary, snap.ActiveBridgeCount)
	}
	if r := findMiner(mCleanAddr); !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 125 || r.ActivePoints != 0 || r.ActiveTier != ActiveTierNone {
		t.Fatalf("unexpected cleanRow: %+v", r)
	}

	// 3. Duplicate request_id -> 200 Duplicate=true; replayed (channel, tx) across different request_id -> 409.
	recDup := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: resp1.RequestID, Proof: validProof1})
	var respDup BridgeTelemetryResponse
	_ = json.Unmarshal(recDup.Body.Bytes(), &respDup)
	if recDup.Code != http.StatusOK || !respDup.Duplicate || !respDup.ActiveBridge {
		t.Fatalf("expected duplicate=true, got code=%d resp=%+v", recDup.Code, respDup)
	}
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: "bt_diff_id", Proof: validProof1}); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on replay, got %d", rec.Code)
	}

	// 4. Opted-out and wash-flagged miners are ignored without persisting executions or inflating ActiveBridgeCount.
	for _, tc := range []struct {
		id, addr, hex, want string
	}{
		{"bt_opt", mOptAddr, mOptHex, "miner_opted_out"},
		{"bt_wash", mWashAddr, mWashHex, "miner_wash_flagged"},
	} {
		p := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: tc.hex, MinerSS58: tc.addr, ChannelID: "0x" + tc.id, SettleTx: "0xt" + tc.id, FlopGN: 50, TS: now.Unix()})
		rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{RequestID: tc.id, Proof: p})
		var body BridgeTelemetryResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusOK || body.ActiveBridge || body.Ignored != tc.want {
			t.Fatalf("%s expected ignored=%s, got code=%d body=%+v", tc.id, tc.want, rec.Code, body)
		}
	}
	store.mu.RLock()
	execCount := len(store.executions)
	store.mu.RUnlock()
	if execCount != 1 {
		t.Fatalf("expected 1 persisted execution, got %d", execCount)
	}

	// 5. Survives Refresh() via LoadCampaignState with 0 points and intact RoutedCount/RoutedGN.
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := findMiner(mCleanAddr); !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 125 || r.ActivePoints != 0 {
		t.Fatalf("after Refresh unexpected row: %+v", r)
	}

	// 6. Paid routed-execution upgrades prior telemetry turn cleanly (1000 pts, RoutedCount=1), duplicate paid retry keeps RoutedCount=1, and post-upgrade telemetry retry returns Duplicate=true.
	paidProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{
		PubkeyHex: mClean2Hex, MinerSS58: mClean2Addr, ChannelID: "0xch_upg", SettleTx: "0xtx_upg", FlopGN: 80, TS: now.Unix(),
	})
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: paidProof}); rec.Code != http.StatusOK {
		t.Fatalf("pre-billing telemetry failed: %d", rec.Code)
	}
	insertTestRoutedCharge(t, billingDB, "hold_upg_1", "req_upg_1", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 200_000, 0, "completed")
	upgResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_upg_1", HoldID: "hold_upg_1", Proof: paidProof, Model: "Qwen/Qwen3-14B"})
	if err != nil || upgResp.AwardedPointsMicro != 1_000*PointsMicroPerPoint || upgResp.ActiveTier != ActiveTierBridge {
		t.Fatalf("upgrade failed: resp=%+v err=%v", upgResp, err)
	}
	dupPaid, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_upg_1", HoldID: "hold_upg_1", Proof: paidProof, Model: "Qwen/Qwen3-14B"})
	if err != nil || !dupPaid.Duplicate || dupPaid.AwardedPointsMicro != 0 {
		t.Fatalf("duplicate paid retry unexpected: %+v err=%v", dupPaid, err)
	}
	if r := findMiner(mClean2Addr); !r.ActiveBridge || r.RoutedCount != 1 || r.RoutedGN != 80 || r.ActivePoints != 1000 {
		t.Fatalf("mClean2 after upgrade+dup retry unexpected: %+v", r)
	}
	var postUpgTel BridgeTelemetryResponse
	_ = json.Unmarshal(postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: paidProof}).Body.Bytes(), &postUpgTel)
	if !postUpgTel.Duplicate {
		t.Fatalf("expected post-upgrade telemetry retry Duplicate=true, got %+v", postUpgTel)
	}

	// 7. Nil-service ordering, non-loopback/proxy-header rejection, mandatory-when-set TelemetryServiceToken, strict JSON, executed_at skew, and per-miner rate limit.
	nilH := NewHandler(nil, "gw-internal-secret", zerolog.Nop())
	nilRW := httptest.NewRecorder()
	nilH.ServeHTTP(nilRW, httptest.NewRequest(http.MethodGet, "/internal/flop/routing-weights", nil))
	if nilRW.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 before 503 on non-telemetry route, got %d", nilRW.Code)
	}
	if rec := doTel(nilH, http.MethodGet, "203.0.113.10:54321", "", "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 before 405/503 on remote probe, got %d", rec.Code)
	}
	if rec := doTel(nilH, http.MethodPost, "127.0.0.1:54321", "", "", `{}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on loopback nil service, got %d", rec.Code)
	}
	validBodyBytes, _ := json.Marshal(BridgeTelemetryRequest{Proof: validProof1})
	validBody := string(validBodyBytes)
	if rec := doTel(h, http.MethodPost, "203.0.113.10:54321", "", "", validBody); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on remote peer, got %d", rec.Code)
	}
	if rec := doTel(h, http.MethodPost, "127.0.0.1:54321", "", "203.0.113.10", validBody); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on X-Forwarded-For, got %d", rec.Code)
	}
	tokH := NewHandler(svc, "gw-internal-secret", zerolog.Nop()).WithTelemetryServiceToken("tel-tok")
	if rec := doTel(tokH, http.MethodPost, "127.0.0.1:54321", "", "", validBody); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without mandatory telemetry token, got %d", rec.Code)
	}
	if rec := doTel(tokH, http.MethodPost, "203.0.113.10:54321", "tel-tok", "", validBody); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with mandatory telemetry token, got %d", rec.Code)
	}
	if rec := doTel(h, http.MethodPost, "127.0.0.1:54321", "", "", `{"proof":"x","unknown":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown field, got %d", rec.Code)
	}
	skewProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xskew", SettleTx: "0xtskew", FlopGN: 10, TS: now.Unix()})
	if rec := postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: skewProof, ExecutedAt: now.Add(-10 * time.Minute).Format(time.RFC3339)}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on skewed executed_at, got %d", rec.Code)
	}

	rlH := NewHandler(svc, "gw-internal-secret", zerolog.Nop())
	rlH.telemetryLimiter = newKeyedTelemetryLimiter(0.001, 1, 100, 100)
	for i := 0; i < 3; i++ {
		if rec := doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", `{"proof":"forged.00"}`); rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on invalid proof flood, got %d", rec.Code)
		}
	}
	mkBody := func(hexStr, addr, ch string) string {
		p := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: hexStr, MinerSS58: addr, ChannelID: ch, SettleTx: "tx_" + ch, FlopGN: 10, TS: now.Unix()})
		b, _ := json.Marshal(BridgeTelemetryRequest{Proof: p})
		return string(b)
	}
	if rec := doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", mkBody(mCleanHex, mCleanAddr, "rl1")); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on first valid proof, got %d", rec.Code)
	}
	if rec := doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", mkBody(mCleanHex, mCleanAddr, "rl2")); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on second valid proof for same miner, got %d", rec.Code)
	}
	if rec := doTel(rlH, http.MethodPost, "127.0.0.1:54321", "", "", mkBody(mClean2Hex, mClean2Addr, "rl_other")); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for distinct miner, got %d", rec.Code)
	}

	// 8. Unsettled upgrade AFTER an intervening Refresh (and cross-replica / cold-cache upgrade) keeps snapshot and LoadCampaignState counts 100% matched; StoreUnavailable fallback works; model mismatch, self-dealing upgrade, and post-telemetry opt-out sync counts.
	unsettledP := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mClean2Hex, MinerSS58: mClean2Addr, ChannelID: "0xunset", SettleTx: "0xtunset", FlopGN: 35, TS: now.Unix()})
	_ = postTelemetry(http.MethodPost, BridgeTelemetryRequest{Proof: unsettledP})
	_ = svc.Refresh(context.Background())
	preCount := findMiner(mClean2Addr).RoutedCount
	// Simulate cross-replica stale cache (where telemetry hadn't updated this replica's s.cached) before zero-award upgrade:
	svc.mu.Lock()
	for i := range svc.cached.Miners {
		if svc.cached.Miners[i].SS58Address == mClean2Addr {
			svc.cached.Miners[i].RoutedCount = 0
		}
	}
	svc.mu.Unlock()
	insertTestRoutedCharge(t, billingDB, "hold_unset", "req_unset", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed_without_usage")
	if uResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_unset", HoldID: "hold_unset", Proof: unsettledP, Model: "Qwen/Qwen3-14B"}); err != nil || uResp.ZeroReason != "settlement_not_completed" {
		t.Fatalf("unexpected unsettled upgrade: %+v err=%v", uResp, err)
	}
	if snapCount := findMiner(mClean2Addr).RoutedCount; snapCount != preCount {
		t.Fatalf("expected in-memory snapshot RoutedCount=%d projected from store on zero-award upgrade, got %d", preCount, snapCount)
	}
	_ = svc.Refresh(context.Background())
	if got := findMiner(mClean2Addr).RoutedCount; got != preCount {
		t.Fatalf("expected RoutedCount=%d preserved across unsettled upgrade+Refresh, got %d", preCount, got)
	}

	degSvc := NewService(Config{CatalogURL: catSrv.URL, HTTPClient: catSrv.Client(), StoreUnavailable: true, BridgeProofSecret: testBridgeSecret, Now: func() time.Time { return now }})
	degSvc.skipURLValidationForTest = true
	if err := degSvc.Refresh(context.Background()); err != nil {
		t.Fatalf("degraded Refresh failed: %v", err)
	}
	degP := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xdeg", SettleTx: "0xtdeg", FlopGN: 20, TS: now.Unix()})
	if dResp, err := degSvc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: degP}); err != nil || !dResp.ActiveBridge {
		t.Fatalf("degraded telemetry failed: %+v err=%v", dResp, err)
	}

	unsecSvc := NewService(Config{Store: NewMemoryStore(), Now: func() time.Time { return now }})
	if rec := doTel(NewHandler(unsecSvc, "gw-internal-secret", zerolog.Nop()), http.MethodPost, "127.0.0.1:54321", "", "", `{}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when BridgeProofSecret is empty, got %d", rec.Code)
	}
	if tok := DeriveBridgeTelemetryToken(testBridgeSecret); !strings.HasPrefix(tok, "fbt1_") || len(tok) != 69 {
		t.Fatalf("unexpected derived telemetry token %q", tok)
	}
	// Verify telemetry->native (10x) and native->telemetry transitions never double-count ActiveBridgeMiners vs ActiveNativeMiners.
	svc.cfg.LiveSPEC022Providers = func() map[string]bool { return map[string]bool{"prov_native_1": true} }
	_, _ = billingDB.Exec(`INSERT INTO provider_ownership (provider_id, github_user_id) VALUES ('prov_native_1', 811)`)
	clCh, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mCleanAddr, Action: ActionClaim}, "acct_self_owner", 811)
	if _, err := svc.ClaimMiner(context.Background(), ClaimRequest{SS58Address: mCleanAddr, Nonce: clCh.Nonce, Signature: signTestMessage(t, mCleanSk, mCleanPub, []byte(clCh.Message), false)}, "acct_self_owner", 811); err != nil {
		t.Fatal(err)
	}
	natP1 := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xnat1", SettleTx: "0xtnat1", FlopGN: 30, TS: now.Unix()})
	insertTestRoutedCharge(t, billingDB, "hold_nat1", "req_nat1", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if nResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_nat1", HoldID: "hold_nat1", Proof: natP1, Model: "Qwen/Qwen3-14B"}); err != nil || nResp.ActiveTier != ActiveTierNative {
		t.Fatalf("expected 10x native upgrade, got %+v err=%v", nResp, err)
	}
	natP2 := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xnat2", SettleTx: "0xtnat2", FlopGN: 15, TS: now.Unix()})
	if _, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: natP2}); err != nil {
		t.Fatal(err)
	}
	if sn, _ := svc.Snapshot(); sn.Summary.ActiveNativeMiners != 1 || sn.Summary.ActiveBridgeMiners != 1 {
		t.Fatalf("expected 1 native + 1 bridge miner without double-count, got %+v", sn.Summary)
	}
	sdProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xsd_u", SettleTx: "0xtsd_u", FlopGN: 45, TS: now.Unix()})
	_, _ = svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: sdProof})
	insertTestRoutedCharge(t, billingDB, "hold_sdu", "req_sdu", "acct_self_owner", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 500_000, 0, "completed")
	if sdResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_sdu", HoldID: "hold_sdu", Proof: sdProof, Model: "Qwen/Qwen3-14B"}); err != nil || sdResp.AwardedPointsMicro != 0 || sdResp.ZeroReason != "self_dealing" {
		t.Fatalf("expected self_dealing 0 pts, got %+v err=%v", sdResp, err)
	}

	optCleanCh, _ := svc.IssueChallenge(context.Background(), ChallengeRequest{SS58Address: mCleanAddr, Action: ActionOptOut}, "", 0)
	if _, err := svc.OptOutOrReenroll(context.Background(), OptOutRequest{SS58Address: mCleanAddr, Nonce: optCleanCh.Nonce, Signature: signTestMessage(t, mCleanSk, mCleanPub, []byte(optCleanCh.Message), false), Action: ActionOptOut}); err != nil {
		t.Fatal(err)
	}
	if s1, _ := svc.Snapshot(); s1.Summary.ActiveBridgeMiners != 1 || s1.ActiveBridgeCount != 1 {
		t.Fatalf("expected ActiveBridgeCount=1 immediately after opt-out, got %+v", s1.Summary)
	}
	_ = svc.Refresh(context.Background())
	if s2, _ := svc.Snapshot(); s2.Summary.ActiveBridgeMiners != 1 || s2.ActiveBridgeCount != 1 {
		t.Fatalf("expected ActiveBridgeCount=1 after Refresh post opt-out, got %+v", s2.Summary)
	}

	diffChP := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mCleanHex, MinerSS58: mCleanAddr, ChannelID: "0xdiff", SettleTx: "0xtdiff", FlopGN: 99, TS: now.Unix()})
	insertTestRoutedCharge(t, billingDB, "hold_mch", resp1.RequestID, "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if mm, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: resp1.RequestID, HoldID: "hold_mch", Proof: diffChP, Model: "Qwen/Qwen3-14B"}); err != nil || !mm.Duplicate || mm.AwardedPointsMicro != 0 {
		t.Fatalf("expected Duplicate=true on channel-mismatched same request_id, got %+v err=%v", mm, err)
	}

	// Wash-flagged transition between telemetry and paid upgrade clears BridgeProofVerified and awards 0 points.
	washTransP := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mClean2Hex, MinerSS58: mClean2Addr, ChannelID: "0xwtr", SettleTx: "0xtwtr", FlopGN: 12, TS: now.Unix()})
	_, _ = svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: washTransP})
	store.mu.Lock()
	mUp := store.miners[mClean2Hex]
	mUp.WashStatus = WashFlagged
	store.miners[mClean2Hex] = mUp
	store.mu.Unlock()
	insertTestRoutedCharge(t, billingDB, "hold_wtr", "req_wtr", "acct_buyer_upg", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", dayStr, 100_000, 0, "completed")
	if wResp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: "req_wtr", HoldID: "hold_wtr", Proof: washTransP, Model: "Qwen/Qwen3-14B"}); err != nil || wResp.AwardedPointsMicro != 0 || wResp.ZeroReason != "miner_wash_flagged" {
		t.Fatalf("expected 0 pts miner_wash_flagged on wash-transitioned upgrade, got %+v err=%v", wResp, err)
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

	const paidCompetitors = 8
	for i := 0; i < paidCompetitors; i++ {
		insertTestRoutedCharge(t, billingDB, fmt.Sprintf("hold_race_%d", i), fmt.Sprintf("req_race_%d", i), fmt.Sprintf("acct_race_%d", i), "Qwen/Qwen3-14B", "qwen/qwen3-14b", "prepaid", "2026-12-28", 200_000, 0, "completed")
	}
	sharedProof := signTestBridgeProof(t, testBridgeSecret, BridgeProofPayload{PubkeyHex: mHex, MinerSS58: mAddr, ChannelID: "0xch_race", SettleTx: "0xtx_race", FlopGN: 64, TS: now.Unix()})

	startGate := make(chan struct{})
	var wg sync.WaitGroup
	var paidSuccesses, paidReplays atomic.Int32
	var totalAwarded atomic.Int64

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			if _, err := svc.RecordBridgeTelemetry(context.Background(), BridgeTelemetryRequest{Proof: sharedProof}); err != nil && !errors.Is(err, ErrProofReplayed) {
				t.Errorf("telemetry race err: %v", err)
			}
		}()
	}
	for i := 0; i < paidCompetitors; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			resp, err := svc.RecordRoutedExecution(context.Background(), RoutedExecutionRequest{RequestID: fmt.Sprintf("req_race_%d", i), HoldID: fmt.Sprintf("hold_race_%d", i), Proof: sharedProof, Model: "Qwen/Qwen3-14B"})
			if errors.Is(err, ErrProofReplayed) {
				paidReplays.Add(1)
				return
			}
			if err != nil {
				t.Errorf("paid race err: %v", err)
				return
			}
			paidSuccesses.Add(1)
			totalAwarded.Add(resp.AwardedPointsMicro)
		}()
	}
	close(startGate)
	wg.Wait()

	if paidSuccesses.Load() != 1 || paidReplays.Load() != paidCompetitors-1 || totalAwarded.Load() != 1_000*PointsMicroPerPoint {
		t.Fatalf("race outcome unexpected: wins=%d replays=%d awarded=%d", paidSuccesses.Load(), paidReplays.Load(), totalAwarded.Load())
	}
	_ = svc.Refresh(context.Background())
	snap, _ := svc.Snapshot()
	if snap.ActiveBridgeCount != 1 || snap.Miners[0].RoutedCount != 1 || snap.Miners[0].RoutedGN != 64 || snap.Miners[0].ActivePoints != 1000 {
		t.Fatalf("post-race snapshot unexpected: %+v", snap.Miners[0])
	}
}

type fakePGState struct {
	mu     sync.Mutex
	rows   map[int64]RoutedExecutionRecord
	nextID int64
	uvErr  error
}

type fakePGDriver struct{ st *fakePGState }
type fakePGConn struct{ st *fakePGState }
type fakePGTx struct{}
type fakePGRows struct {
	cols []string
	vals [][]driver.Value
	idx  int
}
type fakeSQLStateErr struct{ code, constraint string }

func (e fakeSQLStateErr) Error() string {
	return "pq: duplicate key violates unique constraint \"" + e.constraint + "\" (SQLSTATE " + e.code + ")"
}
func (e fakeSQLStateErr) SQLState() string { return e.code }

func (d *fakePGDriver) Open(string) (driver.Conn, error)  { return &fakePGConn{st: d.st}, nil }
func (c *fakePGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakePGConn) Close() error                        { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error)           { return fakePGTx{}, nil }
func (fakePGTx) Commit() error                            { return nil }
func (fakePGTx) Rollback() error                          { return nil }
func (r *fakePGRows) Columns() []string                   { return r.cols }
func (r *fakePGRows) Close() error                        { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.vals) {
		return io.EOF
	}
	copy(dest, r.vals[r.idx])
	r.idx++
	return nil
}

func (c *fakePGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	q := strings.Join(strings.Fields(query), " ")
	cols := []string{"id", "funding", "pubkey_hex", "flop_channel_id", "flop_settle_tx"}
	switch {
	case strings.Contains(q, "WHERE request_id = $1 FOR UPDATE"):
		for id, r := range c.st.rows {
			if r.RequestID == args[0].Value.(string) {
				return &fakePGRows{cols: cols, vals: [][]driver.Value{{id, r.Funding, r.PubkeyHex, r.FlopChannelID, r.FlopSettleTx}}}, nil
			}
		}
		return &fakePGRows{cols: cols}, nil
	case strings.Contains(q, "WHERE pubkey_hex = $1 AND flop_channel_id = $2 AND flop_settle_tx = $3 AND request_id != $4"):
		for id, r := range c.st.rows {
			if r.PubkeyHex == args[0].Value.(string) && r.FlopChannelID == args[1].Value.(string) && r.FlopSettleTx == args[2].Value.(string) && r.RequestID != args[3].Value.(string) {
				return &fakePGRows{cols: cols, vals: [][]driver.Value{{id, r.Funding, r.PubkeyHex, r.FlopChannelID, r.FlopSettleTx}}}, nil
			}
		}
		return &fakePGRows{cols: cols}, nil
	case strings.Contains(q, "SELECT COUNT(DISTINCT e.buyer_account_id_hash)"):
		return &fakePGRows{cols: []string{"count"}, vals: [][]driver.Value{{int64(3)}}}, nil
	case strings.Contains(q, "SELECT EXISTS("):
		return &fakePGRows{cols: []string{"exists"}, vals: [][]driver.Value{{true}}}, nil
	case strings.Contains(q, "SELECT COUNT(*), COALESCE(SUM(flop_gn), 0) FROM flop_routed_executions"):
		var cnt int64
		var gn float64
		for _, r := range c.st.rows {
			if r.PubkeyHex == args[0].Value.(string) && r.BridgeProofVerified {
				cnt++
				gn += r.FlopGN
			}
		}
		return &fakePGRows{cols: []string{"count", "sum"}, vals: [][]driver.Value{{cnt, gn}}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", q)
	}
}

func (c *fakePGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	q := strings.Join(strings.Fields(query), " ")
	switch {
	case strings.HasPrefix(q, "SELECT pg_advisory_xact_lock"), strings.HasPrefix(q, "INSERT INTO flop_points_ledger"):
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "INSERT INTO flop_routed_executions"):
		if c.st.uvErr != nil {
			return nil, c.st.uvErr
		}
		c.st.nextID++
		c.st.rows[c.st.nextID] = RoutedExecutionRecord{
			RequestID: args[0].Value.(string), HoldID: args[1].Value.(string), PubkeyHex: args[2].Value.(string),
			MinerSS58: args[3].Value.(string), Model: args[4].Value.(string), NormalizedModel: args[5].Value.(string),
			Funding: args[6].Value.(string), FlopGN: args[9].Value.(float64), FlopChannelID: args[10].Value.(string),
			FlopSettleTx: args[11].Value.(string), BridgeProofVerified: args[12].Value.(bool),
		}
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "UPDATE flop_routed_executions"):
		if c.st.uvErr != nil {
			return nil, c.st.uvErr
		}
		id, normModel := args[11].Value.(int64), args[4].Value.(string)
		cur, ok := c.st.rows[id]
		if !ok || cur.Funding != args[12].Value.(string) || cur.PubkeyHex != args[13].Value.(string) || cur.FlopChannelID != args[14].Value.(string) || cur.FlopSettleTx != args[15].Value.(string) {
			return driver.RowsAffected(0), nil
		}
		cur.RequestID, cur.HoldID, cur.NormalizedModel, cur.Funding = args[0].Value.(string), args[1].Value.(string), normModel, args[5].Value.(string)
		c.st.rows[id] = cur
		return driver.RowsAffected(1), nil
	default:
		return nil, fmt.Errorf("unexpected exec: %s", q)
	}
}

func TestPGStoreRecordRoutedExecutionUpgradeAndCAS(t *testing.T) {
	st := &fakePGState{rows: make(map[int64]RoutedExecutionRecord)}
	sql.Register("fake_pg_flop_upgrade_test", &fakePGDriver{st: st})
	db, err := sql.Open("fake_pg_flop_upgrade_test", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	pg := NewPGStore(db)
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	pubHex, ss58Addr, norm := strings.Repeat("a", 64), "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY", billing.NormalizeModelKey("qwen/qwen3-14b")

	if res, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID: "bridge:1111", PubkeyHex: pubHex, MinerSS58: ss58Addr, Model: "qwen/qwen3-14b", NormalizedModel: norm,
		Funding: FundingBridgeTelemetry, FlopGN: 50, FlopChannelID: "0xch_pg", FlopSettleTx: "0xtx_pg", BridgeProofVerified: true, ExecutedAt: now,
	}, nil, 0, 0, now); err != nil || res.UpgradedFromTelemetry || res.Duplicate {
		t.Fatalf("telemetry insert failed: %+v err=%v", res, err)
	}
	if res, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID: "bridge:1111", HoldID: "h_bad", PubkeyHex: pubHex, MinerSS58: ss58Addr, Funding: "prepaid", FlopChannelID: "0xwrong", FlopSettleTx: "0xtwrong",
	}, nil, 0, 0, now); err != nil || !res.Duplicate || res.UpgradedFromTelemetry {
		t.Fatalf("expected Duplicate=true on channel-mismatched same request_id, got %+v err=%v", res, err)
	}
	ledger := &LedgerEntry{PubkeyHex: pubHex, EpochDay: now.Truncate(24 * time.Hour), Track: TrackActiveMalibuRouted, PointsMicro: 500 * PointsMicroPerPoint, IdempotencyKey: "active:req_pg_1", SourceRef: "routed:req_pg_1", Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion}
	if res, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID: "req_pg_1", HoldID: "h_1", PubkeyHex: pubHex, MinerSS58: ss58Addr, Funding: "prepaid", BuyerAccountIDHash: "bh1", PaidUSDCCredits: 100_000,
		Model: "Qwen/Qwen3-14B", NormalizedModel: norm, FlopChannelID: "0xch_pg", FlopSettleTx: "0xtx_pg", BridgeProofVerified: true, ExecutedAt: now,
	}, ledger, MaxSingleBuyerMinerDailyMicro, ConcentrationBypassMinDistinctBuyers, now); err != nil || !res.UpgradedFromTelemetry || res.AwardedPointsMicro != 500*PointsMicroPerPoint {
		t.Fatalf("expected PGStore upgrade 500 pts, got %+v err=%v", res, err)
	}
	if res, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID: DeterministicBridgeTelemetryID("0xch_pg", "0xtx_pg"), PubkeyHex: pubHex, MinerSS58: ss58Addr, Funding: FundingBridgeTelemetry, FlopChannelID: "0xch_pg", FlopSettleTx: "0xtx_pg",
	}, nil, 0, 0, now); err != nil || !res.Duplicate {
		t.Fatalf("expected post-upgrade deterministic telemetry retry Duplicate=true, got %+v err=%v", res, err)
	}
	if _, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{
		RequestID: "req_pg_2", HoldID: "h_2", PubkeyHex: pubHex, MinerSS58: ss58Addr, Funding: "prepaid", FlopChannelID: "0xch_pg", FlopSettleTx: "0xtx_pg",
	}, nil, 0, 0, now); !errors.Is(err, ErrProofReplayed) {
		t.Fatalf("expected ErrProofReplayed, got %v", err)
	}

	// Known request_id unique constraint 23505 -> Duplicate=true; unrelated 23505 propagates error.
	st.mu.Lock()
	st.uvErr = fakeSQLStateErr{code: "23505", constraint: "flop_routed_executions_request_id_key"}
	st.mu.Unlock()
	if res, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{RequestID: "req_uv_ok", PubkeyHex: pubHex, MinerSS58: ss58Addr, Funding: "prepaid", FlopChannelID: "0xc1", FlopSettleTx: "0xt1"}, nil, 0, 0, now); err != nil || !res.Duplicate {
		t.Fatalf("expected request_id 23505 -> Duplicate=true, got %+v err=%v", res, err)
	}
	st.mu.Lock()
	st.uvErr = fakeSQLStateErr{code: "23505", constraint: "other_unique_constraint"}
	st.mu.Unlock()
	if _, err := pg.RecordRoutedExecution(context.Background(), RoutedExecutionRecord{RequestID: "req_uv_bad", PubkeyHex: pubHex, MinerSS58: ss58Addr, Funding: "prepaid", FlopChannelID: "0xc2", FlopSettleTx: "0xt2"}, nil, 0, 0, now); err == nil {
		t.Fatal("expected unrelated 23505 constraint error to propagate")
	}
}
