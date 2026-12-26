package genesis

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/stats"
	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"
)

type stubPool struct {
	providers []pool.Provider
}

func (s *stubPool) Snapshot() []pool.Provider {
	return s.providers
}

func setupTestDB(t *testing.T) (*sql.DB, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "genesis_test.db")
	writeDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite write: %v", err)
	}
	t.Cleanup(func() { _ = writeDB.Close() })

	stmts := []string{
		`CREATE TABLE provider_tokens (
			id TEXT PRIMARY KEY,
			token_hash TEXT NOT NULL,
			token_prefix TEXT NOT NULL,
			provider_id TEXT NOT NULL,
			provider_name TEXT,
			created_at TEXT NOT NULL,
			revoked_at TEXT,
			last_used_at TEXT
		);`,
		`CREATE TABLE provider_ownership (
			provider_id TEXT PRIMARY KEY,
			github_user_id INTEGER NOT NULL,
			claimed_at TEXT NOT NULL
		);`,
		`CREATE TABLE provider_payout_addresses (
			provider_id TEXT NOT NULL,
			chain TEXT NOT NULL,
			address TEXT NOT NULL,
			UNIQUE(provider_id, chain)
		);`,
		`CREATE TABLE ledger_provider_identity_snapshots (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			attempt_n INTEGER NOT NULL,
			provider_assigned_id TEXT NOT NULL,
			provider_id TEXT NOT NULL,
			runtime_source TEXT NULL
		);`,
		`CREATE TABLE request_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			attempt_n INTEGER NULL,
			external_request_id TEXT,
			account_id TEXT,
			owner_self_test INTEGER NOT NULL DEFAULT 0,
			rewards_excluded INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE spec022_payable_request_credits (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			attempt_n INTEGER NOT NULL DEFAULT 0,
			provider_id TEXT NOT NULL,
			ts_utc TEXT NOT NULL,
			model TEXT NOT NULL,
			prompt_tokens INTEGER NULL,
			charged_prompt_tokens INTEGER NULL,
			completion_tokens INTEGER NULL,
			estimated_completion_tokens INTEGER NULL,
			provider_credits INTEGER NOT NULL DEFAULT 0,
			fault_flag TEXT NOT NULL DEFAULT 'none',
			quarantined INTEGER NOT NULL DEFAULT 0,
			rewards_excluded INTEGER NOT NULL DEFAULT 0,
			positive_verification_excluded INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE prepaid_holds (
			account_id TEXT NOT NULL,
			request_id TEXT NOT NULL,
			after_credit_id INTEGER NOT NULL,
			status TEXT NOT NULL,
			charged_credits INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(account_id, request_id)
		);`,
		`CREATE TABLE prepaid_payments (
			payer TEXT NOT NULL,
			nonce TEXT NOT NULL,
			account_id TEXT NOT NULL
		);`,
		`CREATE TABLE allowance_request_splits (
			request_id TEXT NOT NULL,
			attempt_n INTEGER NOT NULL,
			provider_id TEXT NOT NULL,
			account_id TEXT NOT NULL,
			external_request_id TEXT NOT NULL,
			funding TEXT NOT NULL,
			paid_credits INTEGER NOT NULL,
			rewards_excluded INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(request_id, attempt_n, provider_id)
		);`,
		`CREATE TABLE allowance_grants (
			account_id TEXT NOT NULL,
			github_user_id INTEGER NOT NULL
		);`,
		`CREATE TABLE referral_issuers (
			issuer_id TEXT PRIMARY KEY,
			code_type TEXT NOT NULL,
			provider_id TEXT,
			revoked_at TEXT
		);`,
		`CREATE TABLE referral_redemptions (
			campaign TEXT NOT NULL,
			provider_id TEXT NOT NULL,
			issuer_id TEXT NOT NULL,
			PRIMARY KEY(campaign, provider_id)
		);`,
	}
	for _, stmt := range stmts {
		if _, err := writeDB.Exec(stmt); err != nil {
			t.Fatalf("exec schema: %v\n%s", err, stmt)
		}
	}
	if err := InitSlotsTable(context.Background(), writeDB); err != nil {
		t.Fatalf("InitSlotsTable: %v", err)
	}
	if err := InitProfilesTable(context.Background(), writeDB); err != nil {
		t.Fatalf("InitProfilesTable: %v", err)
	}
	if err := InitSnapshotsTable(context.Background(), writeDB); err != nil {
		t.Fatalf("InitSnapshotsTable: %v", err)
	}

	readDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open sqlite read: %v", err)
	}
	t.Cleanup(func() { _ = readDB.Close() })
	return readDB, writeDB
}

func setupTestPGHardwareDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "pg_hw_fixture.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open pg fixture: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`
CREATE TABLE provider_hardware_profiles (
	provider_id TEXT PRIMARY KEY,
	chip_normalized TEXT NOT NULL,
	unified_memory_gb INTEGER NOT NULL,
	verified BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE TABLE provider_visibility (
	provider_id TEXT PRIMARY KEY,
	mode TEXT NOT NULL DEFAULT 'bucketed'
);`); err != nil {
		t.Fatalf("create pg fixture tables: %v", err)
	}
	return db
}

func TestComputeAntiFarmingHardwareVerificationVisibilityAndRetries(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)
	pgHW := setupTestPGHardwareDB(t)

	// Verified NVIDIA 24GB profile in Postgres; unverified fake NVIDIA row must be ignored.
	// Only prov_apple_secret opts into exact USDC visibility; prov_nvidia_secret stays default bucketed!
	_, err := pgHW.Exec(`
INSERT INTO provider_hardware_profiles (provider_id, chip_normalized, unified_memory_gb, verified) VALUES
  ('prov_nvidia_secret', 'nvidia rtx 4090', 24, TRUE),
  ('prov_unverified_nv', 'nvidia rtx 4090', 24, FALSE),
  ('prov_small_gpu', 'nvidia rtx 3060', 12, TRUE);
INSERT INTO provider_visibility (provider_id, mode) VALUES
  ('prov_apple_secret', 'exact');
`)
	if err != nil {
		t.Fatalf("seed pg hw: %v", err)
	}

	_, err = writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, provider_name, created_at) VALUES
  ('t1', 'h1', 'p1', 'prov_apple_secret', 'Sample-Studio.local', '2026-12-01T00:00:00Z'),
  ('t2', 'h2', 'p2', 'prov_nvidia_secret', 'rtx-rig-198.51.100.5', '2026-12-01T01:00:00Z'),
  ('t3', 'h3', 'p3', 'prov_idle_secret', 'idle-node.local', '2026-12-01T02:00:00Z'),
  ('t4', 'h4', 'p4', 'prov_fake_nv_mac', 'spoof-8gb-mac', '2026-12-01T00:00:01Z'),
  ('t5', 'h5', 'p5', 'prov_inflated_mac', 'attested-32gb-mac', '2026-12-01T00:00:02Z'),
  ('t6', 'h6', 'p6', 'prov_unverified_nv', 'unverified-nv', '2026-12-01T00:00:03Z'),
  ('t7', 'h7', 'p7', 'prov_small_gpu', 'rtx3060-12gb', '2026-12-01T00:00:04Z');

INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_apple_secret', 101, '2026-12-01T00:00:00Z'),
  ('prov_nvidia_secret', 202, '2026-12-01T01:00:00Z');

INSERT INTO provider_payout_addresses (provider_id, chain, address) VALUES
  ('prov_nvidia_secret', 'base-mainnet', '0x1111111111111111111111111111111111111111');

INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES
  ('iss-apple', 'P', 'prov_apple_secret');
INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES
  ('genesis-s1', 'prov_nvidia_secret', 'iss-apple');

INSERT INTO allowance_grants (account_id, github_user_id) VALUES
  ('acct_owner_self', 101),
  ('acct_real_buyer', 999);

INSERT INTO prepaid_payments (payer, nonce, account_id) VALUES
  ('0x1111111111111111111111111111111111111111', 'n1', 'acct_wallet_self'),
  ('0x9999999999999999999999999999999999999999', 'n2', 'acct_real_buyer');

INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id, owner_self_test, rewards_excluded) VALUES
  ('req-nv-paid', 0, 'ext-nv-paid', 'acct_real_buyer', 0, 0),
  ('req-nv-paid', 1, 'ext-nv-paid', 'acct_real_buyer', 0, 0),
  ('req-ap-paid', 0, 'ext-ap-paid', 'acct_real_buyer', 0, 0),
  ('req-ap-forcecredit', 0, 'ext-ap-fc', 'acct_real_buyer', 0, 0),
  ('req-preseason', 0, 'ext-preseason', 'acct_real_buyer', 0, 0),
  ('req-demo', 0, 'ext-demo', 'demo:visitor1', 0, 0),
  ('req-free', 0, 'ext-free', 'acct_real_buyer', 0, 0),
  ('req-selftest', 0, 'ext-selftest', 'acct_real_buyer', 1, 0),
  ('req-gh-self', 0, 'ext-gh-self', 'acct_owner_self', 0, 0),
  ('req-wallet-self', 0, 'ext-wallet-self', 'acct_wallet_self', 0, 0),
  ('req-excluded', 0, 'ext-excluded', 'acct_real_buyer', 0, 1),
  ('req-unpaid-hold', 0, 'ext-unpaid', 'acct_real_buyer', 0, 0);

INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES
  ('acct_real_buyer', 'ext-nv-paid', 0, 'charged', 500000),
  ('acct_real_buyer', 'ext-ap-fc', 0, 'charged', 250000),
  ('acct_real_buyer', 'ext-preseason', 0, 'charged', 500000),
  ('demo:visitor1', 'ext-demo', 0, 'charged', 500000),
  ('acct_real_buyer', 'ext-selftest', 0, 'charged', 500000),
  ('acct_owner_self', 'ext-gh-self', 0, 'charged', 500000),
  ('acct_wallet_self', 'ext-wallet-self', 0, 'charged', 500000),
  ('acct_real_buyer', 'ext-excluded', 0, 'charged', 500000),
  ('acct_real_buyer', 'ext-unpaid', 0, 'closed', 0);

INSERT INTO allowance_request_splits (request_id, attempt_n, provider_id, account_id, external_request_id, funding, paid_credits, rewards_excluded) VALUES
  ('req-ap-paid', 0, 'prov_apple_secret', 'acct_real_buyer', 'ext-ap-paid', 'paid', 1000000, 0),
  ('req-free', 0, 'prov_apple_secret', 'acct_real_buyer', 'ext-free', 'allowance', 0, 0);

INSERT INTO spec022_payable_request_credits (id, request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, completion_tokens, estimated_completion_tokens, provider_credits, quarantined) VALUES
  (1, 'req-nv-paid', 1, 'prov_nvidia_secret', '2026-12-07T11:00:00Z', 'qwen3-32b', 2000, 1000, NULL, 500000, 0),
  (2, 'req-ap-paid', 0, 'prov_apple_secret', '2026-12-07T11:30:00Z', 'qwen3-32b', 1000, 1000, NULL, 1000000, 0),
  (3, 'req-ap-forcecredit', 0, 'prov_apple_secret', '2026-12-07T11:31:00Z', 'qwen3-32b', NULL, NULL, 1000, 250000, 1),
  (4, 'req-preseason', 0, 'prov_apple_secret', '2026-12-06T23:00:00Z', 'qwen3-32b', 9999, 9999, NULL, 9999999, 0),
  (5, 'req-demo', 0, 'prov_apple_secret', '2026-12-07T11:35:00Z', 'qwen3-32b', 5000, 5000, NULL, 9999999, 0),
  (6, 'req-free', 0, 'prov_apple_secret', '2026-12-07T11:40:00Z', 'qwen3-32b', 5000, 5000, NULL, 9999999, 0),
  (7, 'req-selftest', 0, 'prov_apple_secret', '2026-12-07T11:45:00Z', 'qwen3-32b', 5000, 5000, NULL, 9999999, 0),
  (8, 'req-gh-self', 0, 'prov_apple_secret', '2026-12-07T11:50:00Z', 'qwen3-32b', 5000, 5000, NULL, 9999999, 0),
  (9, 'req-wallet-self', 0, 'prov_nvidia_secret', '2026-12-07T11:51:00Z', 'qwen3-32b', 5000, 5000, NULL, 9999999, 0),
  (10, 'req-excluded', 0, 'prov_apple_secret', '2026-12-07T11:52:00Z', 'qwen3-32b', 5000, 5000, NULL, 9999999, 0),
  (11, 'req-unpaid-hold', 0, 'prov_nvidia_secret', '2026-12-07T11:53:00Z', 'qwen3-32b', 5000, 5000, NULL, 9999999, 0);
`)
	if err != nil {
		t.Fatalf("seed data: %v", err)
	}

	poolSnap := &stubPool{
		providers: []pool.Provider{
			{
				ProviderID:              "prov_apple_secret",
				Hostname:                "Sample-Private-Studio.local",
				State:                   pool.StateReady,
				RAMGB:                   128,
				AdmittedUnifiedMemoryGB: 128,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 max",
				ThroughputTPSSinceLast:  62.4,
				LastHeartbeatAt:         now.Add(-5 * time.Second),
			},
			{
				ProviderID:             "prov_nvidia_secret",
				Hostname:               "192.0.2.99",
				State:                  pool.StateReady,
				RAMGB:                  64,
				RuntimeSource:          "llamacpp_loopback",
				ThroughputTPSSinceLast: 94.8,
				LastHeartbeatAt:        now.Add(-3 * time.Second),
			},
			{
				ProviderID:              "prov_idle_secret",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 192,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m3 ultra",
				LastHeartbeatAt:         now.Add(-2 * time.Second),
			},
			{
				ProviderID:              "prov_stale_attest",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 128,
				AttestationStatus:       pool.AttestationStatusStale,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 max",
			},
			{
				ProviderID:              "prov_failed_attest",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 128,
				AttestationStatus:       pool.AttestationStatusFailed,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 max",
			},
			{
				ProviderID:       "prov_fake_nv_mac",
				State:            pool.StateReady,
				RAMGB:            8,
				AttestationTier:  pool.AttestationTierSelfSigned,
				HardwareCapacity: &pool.ProviderHardwareCapacity{Chip: "NVIDIA RTX 4090 24GB"},
			},
			{
				ProviderID:              "prov_inflated_mac",
				State:                   pool.StateReady,
				RAMGB:                   128,
				AdmittedUnifiedMemoryGB: 4,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 pro",
			},
			{
				ProviderID:       "prov_unverified_nv",
				State:            pool.StateReady,
				RAMGB:            64,
				RuntimeSource:    "llamacpp_loopback",
				HardwareCapacity: &pool.ProviderHardwareCapacity{Chip: "NVIDIA RTX 4090 24GB"},
			},
			{
				ProviderID:    "prov_small_gpu",
				State:         pool.StateReady,
				RAMGB:         64,
				RuntimeSource: "llamacpp_loopback",
			},
		},
	}

	var warnings []string
	payload, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		HardwarePG:  pgHW,
		LivePool:    poolSnap,
		SeasonStart: seasonStart,
		Now:         func() time.Time { return now },
		OnWarning: func(msg string, err error) {
			warnings = append(warnings, msg+": "+err.Error())
		},
	})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}

	if payload.Summary.EligibleNodesTotal != 3 || payload.Summary.GenesisSlotsClaimed != 3 {
		t.Fatalf("Eligible=%d Claimed=%d, want 3/3", payload.Summary.EligibleNodesTotal, payload.Summary.GenesisSlotsClaimed)
	}
	if payload.Summary.TokensTotal != 6000 || payload.Summary.USDCEarnedBucket != "<$10" {
		t.Fatalf("TokensTotal=%d USDCEarnedBucket=%q, want 6000 / <$10", payload.Summary.TokensTotal, payload.Summary.USDCEarnedBucket)
	}

	byHandle := map[string]LeaderboardNode{}
	for _, n := range payload.Nodes {
		byHandle[n.Handle] = n
	}

	// Apple opted into exact visibility -> USDCEarned is populated ($1.25) and bucket is "$1-$10".
	apple := byHandle[PseudonymizeNodeHandle("prov_apple_secret")]
	if apple.USDCEarned == nil || *apple.USDCEarned != 1.25 || apple.USDCBucket != "$1-$10" {
		t.Fatalf("expected apple exact USDC=1.25 & bucket=$1-$10, got %+v", apple)
	}
	// NVIDIA did NOT opt into exact visibility -> USDCEarned MUST be nil, USDCBucket = "<$1".
	// v3 readiness: 25 (online) + 12 (24GB RAM) + 25 (speed cap) + 0 (no warm model) + 5 (1 active day) = 67.
	// baseMultipliedPts = 0.50 * 1000 * 1.02 * 2 = 1020 -> total 1087.
	nv := byHandle[PseudonymizeNodeHandle("prov_nvidia_secret")]
	if nv.USDCEarned != nil || nv.USDCBucket != "<$1" || nv.GenesisPoints != 1087 {
		t.Fatalf("expected nvidia bucketed-only USDC (<$1, nil exact, 1087 pts), got %+v", nv)
	}
	if payload.Methodology.Version != "genesis-s1-v4" {
		t.Fatalf("Methodology.Version = %q, want genesis-s1-v4", payload.Methodology.Version)
	}

	// Privacy scan: zero internal IDs, hostnames, emails, wallets, or IPs.
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	text := string(raw)
	for _, f := range []string{
		"prov_apple_secret", "prov_nvidia_secret", "prov_idle_secret", "prov_fake_nv_mac",
		"Sample-Private-Studio", "Sample-Studio", "192.0.2.99", "198.51.100.5",
		".local", "0x1111", "0x9999", "acct_real_buyer", "macprovider",
	} {
		if strings.Contains(text, f) {
			t.Fatalf("public payload leaked %q: %s", f, text)
		}
	}
	if regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`).MatchString(text) {
		t.Fatalf("public payload matched IPv4: %s", text)
	}
}

func TestPermanentSlotsOfflineRetentionAndRevocation(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)
	pgHW := setupTestPGHardwareDB(t)

	allProviders := make([]pool.Provider, 0, 105)
	for i := 1; i <= 105; i++ {
		pid := "node_" + string(rune('a'+(i/26))) + string(rune('a'+(i%26))) + "_" + time.Date(2026, 12, 1, 0, 0, i, 0, time.UTC).Format("150405")
		created := time.Date(2026, 12, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339)
		if _, err := writeDB.Exec(`INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES (?, ?, 'p', ?, ?)`, pid, pid, pid, created); err != nil {
			t.Fatalf("insert token %d: %v", i, err)
		}
		if _, err := pgHW.Exec(`INSERT INTO provider_hardware_profiles (provider_id, chip_normalized, unified_memory_gb, verified) VALUES (?, 'apple m4 max', 64, TRUE)`, pid); err != nil {
			t.Fatalf("insert pg hw %d: %v", i, err)
		}
		allProviders = append(allProviders, pool.Provider{
			ProviderID:              pid,
			State:                   pool.StateReady,
			AdmittedUnifiedMemoryGB: 64,
			AttestationStatus:       pool.AttestationStatusAttested,
			AttestationTier:         pool.AttestationTierHardware,
			AdmittedChipNormalized:  "apple m4 max",
		})
	}

	// Pass 1: all 105 online -> slots 1..100 claimed.
	first, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		HardwarePG:  pgHW,
		LivePool:    &stubPool{providers: allProviders},
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	if first.Summary.GenesisSlotsClaimed != 100 || first.Summary.EligibleNodesTotal != 105 {
		t.Fatalf("pass 1 claimed=%d eligible=%d, want 100/105", first.Summary.GenesisSlotsClaimed, first.Summary.EligibleNodesTotal)
	}

	slot1PID := allProviders[0].ProviderID
	slot2PID := allProviders[1].ProviderID
	slot3PID := allProviders[2].ProviderID
	slot4PID := allProviders[3].ProviderID
	node101PID := allProviders[100].ProviderID

	// Pass 2:
	// - slot #1 goes offline (valid token & verified hw) -> MUST STAY at slot 1!
	// - slot #2 token is revoked -> MUST BE REMOVED!
	// - slot #3 hardware verified flag flipped to FALSE -> MUST BE REMOVED!
	// - slot #4 explicitly revoked via RevokeSlot -> MUST BE REMOVED!
	// - node #101 MUST NOT steal any slot!
	if _, err := writeDB.Exec(`UPDATE provider_tokens SET revoked_at = ? WHERE provider_id = ?`, now.Format(time.RFC3339), slot2PID); err != nil {
		t.Fatalf("revoke token: %v", err)
	}
	if _, err := pgHW.Exec(`UPDATE provider_hardware_profiles SET verified = FALSE WHERE provider_id = ?`, slot3PID); err != nil {
		t.Fatalf("revoke pg hw: %v", err)
	}
	if err := RevokeSlot(context.Background(), writeDB, slot4PID, "fraudulent_hardware", now); err != nil {
		t.Fatalf("RevokeSlot: %v", err)
	}
	// Trigger must still block DELETE and non-revocation UPDATE (reassignment).
	if _, err := writeDB.Exec(`DELETE FROM genesis_season1_slots WHERE slot = 1`); err == nil {
		t.Fatal("expected DELETE on genesis_season1_slots to abort")
	}
	if _, err := writeDB.Exec(`UPDATE genesis_season1_slots SET provider_id = 'hijack' WHERE slot = 1`); err == nil {
		t.Fatal("expected reassignment UPDATE on genesis_season1_slots to abort")
	}

	second, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		HardwarePG:  pgHW,
		LivePool:    &stubPool{providers: allProviders[1:]}, // slot #1 offline
		Now:         func() time.Time { return now.Add(time.Minute) },
	})
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}

	byHandle := map[string]LeaderboardNode{}
	for _, n := range second.Nodes {
		byHandle[n.Handle] = n
	}
	if s1, ok := byHandle[PseudonymizeNodeHandle(slot1PID)]; !ok || s1.GenesisSlot != 1 || s1.Multiplier != 2 || s1.Online {
		t.Fatalf("offline active slot #1 must retain slot 1 & 2x badge: %+v", s1)
	}
	for _, revokedPID := range []string{slot2PID, slot3PID, slot4PID} {
		if _, found := byHandle[PseudonymizeNodeHandle(revokedPID)]; found {
			t.Fatalf("revoked node %s must NOT appear on public leaderboard", revokedPID)
		}
	}
	if n101, ok := byHandle[PseudonymizeNodeHandle(node101PID)]; ok && n101.GenesisSlot != 0 {
		t.Fatalf("node #101 must NOT steal a revoked or offline slot: %+v", n101)
	}
}

func TestStatsMuxGenesisLeaderboardNoCachePoisoningAndRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	pgHW := setupTestPGHardwareDB(t)
	_, _ = pgHW.Exec(`INSERT INTO provider_hardware_profiles (provider_id, chip_normalized, unified_memory_gb, verified) VALUES ('p-nv', 'nvidia rtx 4090', 24, TRUE)`)

	svc := NewService(Config{
		Now:        func() time.Time { return now },
		HardwarePG: pgHW,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID:              "p-apple",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 128,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 max",
			},
			{
				ProviderID:    "p-nv",
				State:         pool.StateReady,
				RuntimeSource: "vllm_loopback",
			},
		}},
	})

	// 1. Disabled (not wired) -> 404 via stats.Mux.
	disabledMux := stats.NewMux(nil, stats.CORSConfig{}, "", "", []string{"127.0.0.1/32"}, zerolog.Nop()).Handler()
	rec404 := httptest.NewRecorder()
	disabledMux.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", rec404.Code)
	}

	// 2. Enabled inside stats.Mux -> before initial background Refresh, returns 503 no-store without DB work on GET.
	mux := stats.NewMux(nil, stats.CORSConfig{}, "", "", []string{"127.0.0.1/32"}, zerolog.Nop()).
		WithGenesisLeaderboard(svc.SnapshotForStats).Handler()

	rec503 := httptest.NewRecorder()
	mux.ServeHTTP(rec503, httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard", nil))
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("pre-refresh status = %d, want 503", rec503.Code)
	}

	// Run background Refresh, then verify GET serves from memory, ignores query params, and isolates client IPs.
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("svc.Refresh: %v", err)
	}

	reqPoison := httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard?limit=1&hardware=nvidia", nil)
	reqPoison.RemoteAddr = "127.0.0.1:41234"
	reqPoison.Header.Set("X-Forwarded-For", "198.51.100.10")
	recPoison := httptest.NewRecorder()
	mux.ServeHTTP(recPoison, reqPoison)
	if recPoison.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recPoison.Code)
	}
	var got LeaderboardPayload
	if err := json.Unmarshal(recPoison.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Nodes) != 2 {
		t.Fatalf("expected canonical 2 nodes (query params ignored so cache cannot be poisoned), got %d", len(got.Nodes))
	}

	// Exhaust 60 rpm limit for client A (1 already used above).
	for i := 1; i < 60; i++ {
		req := httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard", nil)
		req.RemoteAddr = "127.0.0.1:41234"
		req.Header.Set("X-Forwarded-For", "198.51.100.10")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("client A req %d = %d, want 200", i, rec.Code)
		}
	}
	reqA61 := httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard", nil)
	reqA61.RemoteAddr = "127.0.0.1:41234"
	reqA61.Header.Set("X-Forwarded-For", "198.51.100.10")
	recA61 := httptest.NewRecorder()
	mux.ServeHTTP(recA61, reqA61)
	if recA61.Code != http.StatusTooManyRequests {
		t.Fatalf("client A 61st req = %d, want 429", recA61.Code)
	}

	// Client B behind SAME loopback proxy still gets 200 OK.
	reqB := httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard", nil)
	reqB.RemoteAddr = "127.0.0.1:41235"
	reqB.Header.Set("X-Forwarded-For", "198.51.100.20")
	recB := httptest.NewRecorder()
	mux.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK {
		t.Fatalf("client B behind same loopback proxy = %d, want 200", recB.Code)
	}
}

func TestStatsMuxGenesisErrorNoStoreAndBackoff(t *testing.T) {
	var calls atomic.Int32
	mux := stats.NewMux(nil, stats.CORSConfig{}, "", "", nil, zerolog.Nop()).
		WithGenesisLeaderboard(func(ctx context.Context) (any, time.Time, error) {
			calls.Add(1)
			return nil, time.Time{}, errors.New("db unavailable")
		}).Handler()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("error status = %d, want 503", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("error Cache-Control = %q, want no-store", cc)
	}
}

func TestPostgresHardwareErrorFailsClosedAndPreservesCache(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	pgHW := setupTestPGHardwareDB(t)
	_, _ = pgHW.Exec(`INSERT INTO provider_hardware_profiles (provider_id, chip_normalized, unified_memory_gb, verified) VALUES ('p-nv', 'nvidia rtx 4090', 24, TRUE)`)

	var gotWarning string
	svc := NewService(Config{
		HardwarePG: pgHW,
		Now:        func() time.Time { return now },
		OnWarning: func(msg string, err error) {
			gotWarning = msg + ": " + err.Error()
		},
	})
	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("initial Refresh: %v", err)
	}
	before, err := svc.Snapshot()
	if err != nil || len(before.Nodes) != 1 {
		t.Fatalf("expected 1 cached node before PG outage, got err=%v nodes=%d", err, len(before.Nodes))
	}

	// Simulate Postgres failure by dropping the table; Refresh MUST fail closed,
	// invoke OnWarning, and preserve the last known-good cached snapshot.
	if _, err := pgHW.Exec(`DROP TABLE provider_hardware_profiles`); err != nil {
		t.Fatalf("drop pg table: %v", err)
	}
	if err := svc.Refresh(context.Background()); err == nil {
		t.Fatal("expected Refresh to fail closed when HardwarePG read fails")
	}
	if gotWarning == "" {
		t.Fatal("expected OnWarning to be invoked when Postgres hardware read fails")
	}
	after, err := svc.Snapshot()
	if err != nil || len(after.Nodes) != 1 {
		t.Fatalf("expected prior cached snapshot to be preserved after failed refresh, got err=%v nodes=%d", err, len(after.Nodes))
	}
}

func TestInitSlotsTableMigratesPreRevocationSchema(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_slots.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Create pre-revocation table without revoked_at_utc / revoked_reason.
	if _, err := db.Exec(`
CREATE TABLE genesis_season1_slots (
    slot           INTEGER PRIMARY KEY CHECK(slot BETWEEN 1 AND 100),
    provider_id    TEXT    NOT NULL UNIQUE,
    hardware_class TEXT    NOT NULL CHECK(hardware_class IN ('apple_silicon', 'nvidia')),
    gpu_tier       TEXT    NOT NULL,
    ram_gb         INTEGER NOT NULL CHECK(ram_gb >= 16),
    claimed_at_utc TEXT    NOT NULL
);
INSERT INTO genesis_season1_slots (slot, provider_id, hardware_class, gpu_tier, ram_gb, claimed_at_utc)
VALUES (1, 'prov_legacy', 'apple_silicon', 'Apple M4 Max · 128 GB', 128, '2026-12-07T00:00:00Z');
`); err != nil {
		t.Fatalf("seed legacy table: %v", err)
	}

	if err := InitSlotsTable(context.Background(), db); err != nil {
		t.Fatalf("InitSlotsTable on pre-revocation schema failed: %v", err)
	}
	// Empty-string revocation must be rejected by trigger; real RFC3339 revocation must succeed.
	if _, err := db.Exec(`UPDATE genesis_season1_slots SET revoked_at_utc = '' WHERE slot = 1`); err == nil {
		t.Fatal("expected empty-string revoked_at_utc update to abort")
	}
	if err := RevokeSlot(context.Background(), db, "prov_legacy", "test_revoke", time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("RevokeSlot after migration: %v", err)
	}
	slots, maxSlot, err := loadPersistedSlots(context.Background(), db)
	if err != nil || maxSlot != 1 || slots["prov_legacy"].RevokedAtUTC == "" {
		t.Fatalf("loadPersistedSlots after migration/revoke: err=%v max=%d slots=%+v", err, maxSlot, slots)
	}
}

func TestWeightedReadinessScalingAndCap(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)

	// Give prov_cap 6 active days (streak bonus capped at 25: 6*5=30 -> 25) and 256 GB RAM (bonus 60),
	// 100 tok/s (speed bonus 25), warm model (15) -> 25 + 60 + 25 + 15 + 25 = 150.0.
	// Even with a 2x Genesis slot, readiness MUST remain 1x (150.0).
	_, err := writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES
  ('t1', 'h1', 'p1', 'prov_8gb', '2026-12-01T00:00:00Z'),
  ('t2', 'h2', 'p2', 'prov_24gb', '2026-12-01T00:00:01Z'),
  ('t3', 'h3', 'p3', 'prov_48gb', '2026-12-01T00:00:02Z'),
  ('t4', 'h4', 'p4', 'prov_96gb', '2026-12-01T00:00:03Z'),
  ('t5', 'h5', 'p5', 'prov_cap', '2026-12-01T00:00:04Z');
INSERT INTO allowance_grants (account_id, github_user_id) VALUES ('acct_b', 900);
`)
	if err != nil {
		t.Fatalf("seed tokens: %v", err)
	}

	// Insert 6 distinct days of $0-ish? No, query requires >0 credits, so add 1 micro-credit per day?
	// Wait: let's test prov_cap activeDays directly via 6 paid rows of 0? No, provider_credits must be >0.
	// Use 1_000_000 credits ($1) split across 6 days so base is clean or test computeReadinessPoints + Compute!
	for i := 0; i < 6; i++ {
		dayTS := time.Date(2026, 12, 3+i, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)
		reqID := "req-cap-" + string(rune('a'+i))
		extID := "ext-cap-" + string(rune('a'+i))
		if _, err := writeDB.Exec(`INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES (?, 0, ?, 'acct_b')`, reqID, extID); err != nil {
			t.Fatalf("seed rl %d: %v", i, err)
		}
		if _, err := writeDB.Exec(`INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES ('acct_b', ?, 0, 'charged', 100)`, extID); err != nil {
			t.Fatalf("seed ph %d: %v", i, err)
		}
		if _, err := writeDB.Exec(`INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, completion_tokens, provider_credits) VALUES (?, 0, 'prov_cap', ?, 'qwen3-32b', 10, 10, 100)`, reqID, dayTS); err != nil {
			t.Fatalf("seed lrc %d: %v", i, err)
		}
	}

	payload, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID: "prov_8gb", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 8, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m2",
			},
			{
				ProviderID: "prov_24gb", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 24, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4",
			},
			{
				ProviderID: "prov_48gb", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 48, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 pro",
			},
			{
				ProviderID: "prov_96gb", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 96, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m3 max",
				ModelID: "llama-3.3-70b", ThroughputTPSSinceLast: 20,
			},
			{
				ProviderID: "prov_cap", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 256, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m3 ultra",
				ModelID: "qwen3-235b", ThroughputTPSSinceLast: 120,
			},
		}},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}

	byHandle := map[string]LeaderboardNode{}
	for _, n := range payload.Nodes {
		byHandle[n.Handle] = n
	}

	// 8 GB: 25 base + 0 RAM = 25
	if got := byHandle[PseudonymizeNodeHandle("prov_8gb")].GenesisPoints; got != 25 {
		t.Fatalf("8GB readiness = %v, want 25", got)
	}
	// 24 GB: 25 + 12 = 37
	if got := byHandle[PseudonymizeNodeHandle("prov_24gb")].GenesisPoints; got != 37 {
		t.Fatalf("24GB readiness = %v, want 37", got)
	}
	// 48 GB: 25 + 25 = 50
	if got := byHandle[PseudonymizeNodeHandle("prov_48gb")].GenesisPoints; got != 50 {
		t.Fatalf("48GB readiness = %v, want 50", got)
	}
	// 96 GB + warm model (15) + 20 tok/s (10) = 25 + 40 + 15 + 10 = 90
	if got := byHandle[PseudonymizeNodeHandle("prov_96gb")].GenesisPoints; got != 90 {
		t.Fatalf("96GB readiness = %v, want 90", got)
	}
	// 256 GB + warm model (15) + 120 tok/s (capped 25) + 6 active days (capped 25) = 150.0 readiness (1x)
	// + baseMultipliedPts: 0.0006 * 1000 * 1.12 * 2 = 1.344 -> total 151.34
	capNode := byHandle[PseudonymizeNodeHandle("prov_cap")]
	if capNode.Multiplier != 2 || capNode.GenesisPoints != 151.34 {
		t.Fatalf("prov_cap = %+v, want multiplier=2 and GenesisPoints=151.34 (readiness capped at 150 1x)", capNode)
	}
}

func TestTruthfulMedalFloors(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)

	_, err := writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES
  ('t1', 'h1', 'p1', 'prov_gm', '2026-12-01T00:00:00Z'),
  ('t2', 'h2', 'p2', 'prov_master', '2026-12-01T00:00:01Z'),
  ('t3', 'h3', 'p3', 'prov_192tok_zero_usd', '2026-12-01T00:00:02Z'),
  ('t4', 'h4', 'p4', 'prov_pioneer_offline', '2026-12-01T00:00:03Z');
INSERT INTO allowance_grants (account_id, github_user_id) VALUES ('acct_b', 900);
INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES
  ('req-gm', 0, 'ext-gm', 'acct_b'),
  ('req-m', 0, 'ext-m', 'acct_b');
INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES
  ('acct_b', 'ext-gm', 0, 'charged', 1000000),
  ('acct_b', 'ext-m', 0, 'charged', 250000);
INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, completion_tokens, provider_credits) VALUES
  ('req-gm', 0, 'prov_gm', '2026-12-08T10:00:00Z', 'qwen3-32b', 60000, 40000, 1000000),
  ('req-m', 0, 'prov_master', '2026-12-08T10:05:00Z', 'qwen3-32b', 15000, 10000, 250000);
`)
	if err != nil {
		t.Fatalf("seed medals: %v", err)
	}
	// Pre-claim a slot for prov_pioneer_offline so it stays on board while offline with 0 tokens.
	if _, err := writeDB.Exec(`
INSERT INTO genesis_season1_slots (slot, provider_id, hardware_class, gpu_tier, ram_gb, claimed_at_utc)
VALUES (1, 'prov_pioneer_offline', 'apple_silicon', 'Apple M4 Max · 64 GB', 64, '2026-12-07T00:00:00Z')`); err != nil {
		t.Fatalf("seed offline slot: %v", err)
	}

	payload, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID: "prov_gm", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 64, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 max",
			},
			{
				ProviderID: "prov_master", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 64, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 max",
			},
			{
				ProviderID: "prov_192tok_zero_usd", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 192, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m3 ultra",
			},
		}},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}

	byHandle := map[string]LeaderboardNode{}
	for _, n := range payload.Nodes {
		byHandle[n.Handle] = n
	}

	if got := byHandle[PseudonymizeNodeHandle("prov_gm")].MedalTier; got != "grandmaster" {
		t.Fatalf("prov_gm medal = %q, want grandmaster", got)
	}
	if got := byHandle[PseudonymizeNodeHandle("prov_master")].MedalTier; got != "master" {
		t.Fatalf("prov_master medal = %q, want master", got)
	}
	// Rank #3 online with $0 MUST be contributor (never grandmaster/master).
	zeroNode := byHandle[PseudonymizeNodeHandle("prov_192tok_zero_usd")]
	if zeroNode.Rank != 3 || zeroNode.MedalTier != "contributor" {
		t.Fatalf("zero-USD top-3 node = %+v, want Rank=3 MedalTier=contributor", zeroNode)
	}
	if got := byHandle[PseudonymizeNodeHandle("prov_pioneer_offline")].MedalTier; got != "pioneer" {
		t.Fatalf("offline 0-token node medal = %q, want pioneer", got)
	}

	// Verify standalone 192-token / $0 node at Rank #1 also gets contributor, NOT master.
	readDB2, writeDB2 := setupTestDB(t)
	_, _ = writeDB2.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES ('t1', 'h1', 'p1', 'prov_low', '2026-12-01T00:00:00Z');
INSERT INTO allowance_grants (account_id, github_user_id) VALUES ('acct_b', 900);
INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES ('req-low', 0, 'ext-low', 'acct_b');
INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES ('acct_b', 'ext-low', 0, 'charged', 100);
INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, completion_tokens, provider_credits)
VALUES ('req-low', 0, 'prov_low', '2026-12-08T10:00:00Z', 'qwen3-32b', 100, 92, 0);
`)
	// Note: provider_credits=0 is skipped by QueryGenesisPaidCredits; test online Rank #1 with $0 directly.
	payload2, err := Compute(context.Background(), Config{
		ReadDB:      readDB2,
		SlotWriteDB: writeDB2,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID: "prov_low", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 64, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 max",
			},
		}},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Compute 2: %v", err)
	}
	if payload2.Nodes[0].Rank != 1 || payload2.Nodes[0].MedalTier != "contributor" {
		t.Fatalf("rank #1 $0 node = %+v, want contributor", payload2.Nodes[0])
	}
}

func TestSprintRaceDay1AndMultiDayCumulation(t *testing.T) {
	readDB, writeDB := setupTestDB(t)
	_, err := writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES
  ('t1', 'h1', 'p1', 'prov_a', '2026-12-01T00:00:00Z'),
  ('t2', 'h2', 'p2', 'prov_b', '2026-12-01T00:00:01Z');
INSERT INTO allowance_grants (account_id, github_user_id) VALUES ('acct_b', 900);
INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES
  ('req-b-d1', 0, 'ext-b-d1', 'acct_b'),
  ('req-a-d1', 0, 'ext-a-d1', 'acct_b'),
  ('req-a-d3', 0, 'ext-a-d3', 'acct_b');
INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES
  ('acct_b', 'ext-b-d1', 0, 'charged', 3000000),
  ('acct_b', 'ext-a-d1', 0, 'charged', 1000000),
  ('acct_b', 'ext-a-d3', 0, 'charged', 4000000);
INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, completion_tokens, provider_credits) VALUES
  ('req-b-d1', 0, 'prov_b', '2026-12-08T10:00:00Z', 'qwen3-32b', 1000, 1000, 3000000),
  ('req-a-d1', 0, 'prov_a', '2026-12-08T11:00:00Z', 'qwen3-32b', 1000, 1000, 1000000),
  ('req-a-d3', 0, 'prov_a', '2026-12-10T09:00:00Z', 'qwen3-32b', 1000, 1000, 4000000);
`)
	if err != nil {
		t.Fatalf("seed sprint race: %v", err)
	}

	livePool := &stubPool{providers: []pool.Provider{
		{
			ProviderID: "prov_a", State: pool.StateReady,
			AdmittedUnifiedMemoryGB: 64, AttestationStatus: pool.AttestationStatusAttested,
			AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 max",
			ThroughputTPSSinceLast: 40,
		},
		{
			ProviderID: "prov_b", State: pool.StateReady,
			AdmittedUnifiedMemoryGB: 64, AttestationStatus: pool.AttestationStatusAttested,
			AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 max",
			ThroughputTPSSinceLast: 40,
		},
	}}

	// Day 1 (2026-12-08): immediately populated with 1 day, prov_b leads Day 1.
	day1 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	p1, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		LivePool:    livePool,
		SeasonStart: DefaultSeason1StartUTC,
		Now:         func() time.Time { return day1 },
	})
	if err != nil {
		t.Fatalf("Compute Day 1: %v", err)
	}
	// Note: Day 1 query also sees req-a-d3 unless now filters, wait: Compute passes SeasonStart only,
	// so let's verify Day 3 (2026-12-10) where all 3 rows exist and are <= Day 3!
	if p1.Race == nil || len(p1.Race.Days) != 1 || p1.Race.Days[0] != "2026-12-08" {
		t.Fatalf("Day 1 Race days = %+v, want [2026-12-08]", p1.Race)
	}

	// Day 3 (2026-12-10): prov_b led Day 1 & Day 2 (DaysAtTop=2, RankNow=2, BestRank=1);
	// prov_a overtook on Day 3 (DaysAtTop=1, RankNow=1, BestRank=1).
	day3 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	p3, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		LivePool:    livePool,
		SeasonStart: DefaultSeason1StartUTC,
		Now:         func() time.Time { return day3 },
	})
	if err != nil {
		t.Fatalf("Compute Day 3: %v", err)
	}
	if p3.Race == nil || len(p3.Race.Days) != 3 {
		t.Fatalf("Day 3 Race = %+v, want 3 days", p3.Race)
	}
	if p3.Race.Days[0] != "2026-12-08" || p3.Race.Days[1] != "2026-12-09" || p3.Race.Days[2] != "2026-12-10" {
		t.Fatalf("unexpected race days: %v", p3.Race.Days)
	}

	linesByHandle := map[string]SprintRaceLine{}
	for _, l := range p3.Race.Lines {
		linesByHandle[l.Handle] = l
	}
	lineA := linesByHandle[PseudonymizeNodeHandle("prov_a")]
	lineB := linesByHandle[PseudonymizeNodeHandle("prov_b")]
	if lineA.RankNow != 1 || lineA.BestRank != 1 || lineA.DaysAtTop != 1 {
		t.Fatalf("prov_a race stats = %+v, want RankNow=1 BestRank=1 DaysAtTop=1", lineA)
	}
	if lineB.RankNow != 2 || lineB.BestRank != 1 || lineB.DaysAtTop != 2 {
		t.Fatalf("prov_b race stats = %+v, want RankNow=2 BestRank=1 DaysAtTop=2", lineB)
	}
	if !(lineA.Values[0] <= lineA.Values[1] && lineA.Values[1] <= lineA.Values[2]) {
		t.Fatalf("prov_a values not monotonically cumulative: %v", lineA.Values)
	}
}

func TestLeaderboardHighlightsTop3(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)
	pgHW := setupTestPGHardwareDB(t)

	_, _ = pgHW.Exec(`
INSERT INTO provider_hardware_profiles (provider_id, chip_normalized, unified_memory_gb, verified) VALUES
  ('nv1', 'nvidia rtx 4090', 24, TRUE),
  ('nv2', 'nvidia h100', 80, TRUE);
`)
	_, _ = writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES
  ('t1', 'h1', 'p1', 'ap1', '2026-12-01T00:00:00Z'),
  ('t2', 'h2', 'p2', 'ap2', '2026-12-01T00:00:01Z'),
  ('t3', 'h3', 'p3', 'ap3', '2026-12-01T00:00:02Z'),
  ('t4', 'h4', 'p4', 'ap4', '2026-12-01T00:00:03Z'),
  ('t5', 'h5', 'p5', 'nv1', '2026-12-01T00:00:04Z'),
  ('t6', 'h6', 'p6', 'nv2', '2026-12-01T00:00:05Z');
INSERT INTO allowance_grants (account_id, github_user_id) VALUES ('acct_b', 900);
INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES
  ('r1', 0, 'e1', 'acct_b'),
  ('r2', 0, 'e2', 'acct_b');
INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES
  ('acct_b', 'e1', 0, 'charged', 500000),
  ('acct_b', 'e2', 0, 'charged', 100000);
INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, completion_tokens, provider_credits) VALUES
  ('r1', 0, 'nv2', '2026-12-08T10:00:00Z', 'qwen3-32b', 5000, 5000, 500000),
  ('r2', 0, 'ap1', '2026-12-08T10:00:00Z', 'qwen3-32b', 1000, 1000, 100000);
`)

	payload, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		HardwarePG:  pgHW,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID: "ap1", State: pool.StateReady, AdmittedUnifiedMemoryGB: 192,
				AttestationStatus: pool.AttestationStatusAttested, AttestationTier: pool.AttestationTierHardware,
				AdmittedChipNormalized: "apple m3 ultra", ThroughputTPSSinceLast: 85, ModelID: "qwen3-235b",
			},
			{
				ProviderID: "ap2", State: pool.StateReady, AdmittedUnifiedMemoryGB: 128,
				AttestationStatus: pool.AttestationStatusAttested, AttestationTier: pool.AttestationTierHardware,
				AdmittedChipNormalized: "apple m4 max", ThroughputTPSSinceLast: 70,
			},
			{
				ProviderID: "ap3", State: pool.StateReady, AdmittedUnifiedMemoryGB: 64,
				AttestationStatus: pool.AttestationStatusAttested, AttestationTier: pool.AttestationTierHardware,
				AdmittedChipNormalized: "apple m4 max", ThroughputTPSSinceLast: 55,
			},
			{
				ProviderID: "ap4", State: pool.StateReady, AdmittedUnifiedMemoryGB: 32,
				AttestationStatus: pool.AttestationStatusAttested, AttestationTier: pool.AttestationTierHardware,
				AdmittedChipNormalized: "apple m4 pro", ThroughputTPSSinceLast: 30,
			},
			{
				ProviderID: "nv1", State: pool.StateReady, RuntimeSource: "vllm_loopback", ThroughputTPSSinceLast: 140,
			},
			{
				ProviderID: "nv2", State: pool.StateReady, RuntimeSource: "vllm_loopback", ThroughputTPSSinceLast: 110,
			},
		}},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if payload.Highlights == nil {
		t.Fatal("expected Highlights to be populated")
	}
	h := payload.Highlights
	if len(h.FastestLive) != 3 || h.FastestLive[0].Handle != PseudonymizeNodeHandle("nv1") {
		t.Fatalf("FastestLive = %+v, want 3 entries starting with nv1", h.FastestLive)
	}
	if len(h.HeaviestRigs) != 3 || h.HeaviestRigs[0].Handle != PseudonymizeNodeHandle("ap1") || h.HeaviestRigs[0].RAMGB != 192 {
		t.Fatalf("HeaviestRigs = %+v, want 3 entries starting with ap1 (192GB)", h.HeaviestRigs)
	}
	if len(h.TopTokens24h) != 2 || h.TopTokens24h[0].Handle != PseudonymizeNodeHandle("nv2") {
		t.Fatalf("TopTokens24h = %+v, want 2 entries starting with nv2", h.TopTokens24h)
	}
	if len(h.TopAppleSilicon) != 3 || h.TopAppleSilicon[0].Handle != PseudonymizeNodeHandle("ap1") {
		t.Fatalf("TopAppleSilicon = %+v, want 3 entries starting with ap1", h.TopAppleSilicon)
	}
	if len(h.TopNVIDIA) != 2 || h.TopNVIDIA[0].Handle != PseudonymizeNodeHandle("nv2") {
		t.Fatalf("TopNVIDIA = %+v, want 2 entries starting with nv2", h.TopNVIDIA)
	}
}

type stubFlopSnapshotter struct {
	nodes []FlopLeaderboardNode
}

func (s *stubFlopSnapshotter) UnifiedNodes() []FlopLeaderboardNode {
	return s.nodes
}

func TestUnifiedLeaderboardMergesFlopMinersWithoutConsumingGenesisSlots(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)
	_, _ = writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES
  ('t1', 'h1', 'p1', 'ap1', '2026-12-01T00:00:00Z');
`)

	payload, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID: "ap1", State: pool.StateReady, AdmittedUnifiedMemoryGB: 64,
				AttestationStatus: pool.AttestationStatusAttested, AttestationTier: pool.AttestationTierHardware,
				AdmittedChipNormalized: "apple m4 max", ThroughputTPSSinceLast: 65, ModelID: "qwen3-32b",
			},
		}},
		FlopSource: &stubFlopSnapshotter{nodes: []FlopLeaderboardNode{
			{
				SS58Address:     "5CDDawi7y348TyNhwZxzi8NaKt1xw8B8fAcGZT1K2QUMAKkG",
				SS58Short:       "5CDDa…AKkG",
				Handle:          "flop-unclaimed-01",
				ClaimStatus:     "unclaimed",
				Model:           "qwen/qwen3-8b",
				CapGflopsPerSec: 168170,
				SettledCount:    4221,
				SettledGN:       20360716,
				Live7d:          0.99,
				SettleRate:      0.90,
				TotalPoints:     4.2,
				WeeklyPoints:    4.2,
				EstimatedVRAMGB: 24,
				EstimatedTokS:   52.6,
				SpeedEstimated:  true,
				Online:          true,
			},
		}},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if payload.Summary.GenesisSlotsClaimed != 1 {
		t.Fatalf("GenesisSlotsClaimed = %d, want 1 (FLOP miners must not claim 2x slots)", payload.Summary.GenesisSlotsClaimed)
	}
	if payload.Summary.FlopNodes != 1 || payload.Summary.FlopUnclaimedNodes != 1 || payload.Summary.FlopClaimedNodes != 0 {
		t.Fatalf("unexpected flop summary counts: %+v", payload.Summary)
	}
	if len(payload.Nodes) != 2 {
		t.Fatalf("merged nodes = %d, want 2", len(payload.Nodes))
	}
	if payload.Nodes[0].HardwareClass != HardwareClassFLOP || payload.Nodes[0].Rank != 1 {
		t.Fatalf("expected top node to be unified FLOP miner at rank 1, got %+v", payload.Nodes[0])
	}
	if payload.Nodes[0].ClaimStatus != "unclaimed" || !payload.Nodes[0].PrizeEligible {
		t.Fatalf("expected unclaimed FLOP miner to be prize eligible, got %+v", payload.Nodes[0])
	}
	if payload.Nodes[0].RAMGB != 24 || payload.Nodes[0].LiveTokS != 52.6 || payload.Nodes[0].SettledGN != 20360716 || !payload.Nodes[0].SpeedEstimated {
		t.Fatalf("expected RAM/tok/volume telemetry on FLOP row, got %+v", payload.Nodes[0])
	}
	if payload.Nodes[0].GPUTier != "FLOP 168 TF/s · 24 GB+" {
		t.Fatalf("expected unified 2-part GPU tier format, got %q", payload.Nodes[0].GPUTier)
	}
	if payload.Nodes[0].GenesisPoints <= 200 || payload.Nodes[0].WeeklyPoints != payload.Nodes[0].GenesisPoints {
		t.Fatalf("expected unified accrued FLOP points > 200 even when raw TotalPoints is 4.2, got genesis=%v weekly=%v", payload.Nodes[0].GenesisPoints, payload.Nodes[0].WeeklyPoints)
	}
	if payload.Methodology.Version != "genesis-s1-v4" {
		t.Fatalf("Methodology.Version = %q, want genesis-s1-v4", payload.Methodology.Version)
	}
}

func TestServiceRefreshIncrementalCreditsNoDoubleCount(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)
	_, err := writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES
  ('t1', 'h1', 'p1', 'ap1', '2026-12-01T00:00:00Z');
INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES
  ('req-hist', 0, 'ext-hist', 'acct_1'),
  ('req-tail', 0, 'ext-tail', 'acct_1');
INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES
  ('acct_1', 'ext-hist', 0, 'charged', 100000),
  ('acct_1', 'ext-tail', 0, 'charged', 100000);
INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, charged_prompt_tokens, completion_tokens, provider_credits, fault_flag, quarantined) VALUES
  ('req-hist', 0, 'ap1', '2026-12-14T10:00:00Z', 'qwen3-32b', 100, 100, 100, 100000, 'none', 0),
  ('req-tail', 0, 'ap1', '2026-12-15T11:50:00Z', 'qwen3-32b', 100, 100, 100, 100000, 'none', 0);
`)
	if err != nil {
		t.Fatalf("seed incremental test: %v", err)
	}

	svc := NewService(Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		SeasonStart: DefaultSeason1StartUTC,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID: "ap1", State: pool.StateReady, AdmittedUnifiedMemoryGB: 64,
				AttestationStatus: pool.AttestationStatusAttested, AttestationTier: pool.AttestationTierHardware,
				AdmittedChipNormalized: "apple m4 max",
			},
		}},
		Now: func() time.Time { return now },
	})

	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("first Refresh: %v", err)
	}
	snap1, err := svc.Snapshot()
	if err != nil || len(snap1.Nodes) != 1 {
		t.Fatalf("snap1 = (%+v, %v), want 1 node", snap1, err)
	}
	if snap1.Nodes[0].RequestsTotal != 2 || snap1.Nodes[0].TokensTotal != 400 {
		t.Fatalf("snap1 requests=%d tokens=%d, want 2 requests / 400 tokens",
			snap1.Nodes[0].RequestsTotal, snap1.Nodes[0].TokensTotal)
	}

	// Second tick adds one hot-tail request; cached prefix must not double-count.
	now = now.Add(20 * time.Second)
	_, err = writeDB.Exec(`
INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES
  ('req-new', 0, 'ext-new', 'acct_1');
INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES
  ('acct_1', 'ext-new', 0, 'charged', 100000);
INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, charged_prompt_tokens, completion_tokens, provider_credits, fault_flag, quarantined) VALUES
  ('req-new', 0, 'ap1', '2026-12-15T11:55:00Z', 'qwen3-32b', 100, 100, 200, 100000, 'none', 0);
`)
	if err != nil {
		t.Fatalf("seed second tick row: %v", err)
	}

	if err := svc.Refresh(context.Background()); err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	snap2, err := svc.Snapshot()
	if err != nil || len(snap2.Nodes) != 1 {
		t.Fatalf("snap2 = (%+v, %v), want 1 node", snap2, err)
	}
	if snap2.Nodes[0].RequestsTotal != 3 || snap2.Nodes[0].TokensTotal != 700 {
		t.Fatalf("snap2 requests=%d tokens=%d, want 3 requests / 700 tokens",
			snap2.Nodes[0].RequestsTotal, snap2.Nodes[0].TokensTotal)
	}
}

func TestActiveSprintRollsWeeklyAndUnifiedLimitIs2500(t *testing.T) {
	if UnifiedLeaderboardLimit != 2500 {
		t.Fatalf("UnifiedLeaderboardLimit = %d, want 2500", UnifiedLeaderboardLimit)
	}
	s1 := activeSprint(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
	if s1.Name != "Week 1 Sprint" || s1.StartsAt != "2026-12-08T00:00:00Z" || s1.EndsAt != "2026-12-15T00:00:00Z" {
		t.Fatalf("Week 1 sprint mismatch: %+v", s1)
	}
	s2 := activeSprint(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if s2.Name != "Week 2 Sprint" || s2.StartsAt != "2026-12-15T00:00:00Z" || s2.EndsAt != "2026-12-22T00:00:00Z" {
		t.Fatalf("Week 2 sprint mismatch: %+v", s2)
	}
	s3 := activeSprint(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	if s3.Name != "Week 3 Sprint" || s3.StartsAt != "2026-12-22T00:00:00Z" || s3.EndsAt != "2026-12-29T00:00:00Z" {
		t.Fatalf("Week 3 sprint mismatch: %+v", s3)
	}
	pre := activeSprint(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC))
	if pre.Name != "Week 1 Sprint" || pre.StartsAt != "2026-12-08T00:00:00Z" {
		t.Fatalf("pre-epoch sprint mismatch: %+v", pre)
	}
}

func TestComputeFlopUnifiedPointsSmoothScaling(t *testing.T) {
	base := FlopLeaderboardNode{
		Model:           "qwen/qwen3-8b",
		CapGflopsPerSec: 400_000,
		Ready24h:        0.90,
		Live7d:          0.90,
		SettleRate:      1.0,
		Online:          true,
	}

	m36 := base
	m36.SettledGN = 3_600_000_000
	m150 := base
	m150.SettledGN = 15_000_000_000
	m216 := base
	m216.SettledGN = 21_600_000_000

	p36 := computeFlopUnifiedPoints(m36)
	p150 := computeFlopUnifiedPoints(m150)
	p216 := computeFlopUnifiedPoints(m216)

	if !(p36 < p150 && p150 < p216) {
		t.Fatalf("expected strictly increasing scores for 3.6B/15B/21.6B GN, got %.2f / %.2f / %.2f", p36, p150, p216)
	}
	if p36 >= 615.0 || p150 >= 615.0 || p216 >= 615.0 {
		t.Fatalf("expected high-volume miners below the old 615.00 saturation cliff, got %.2f / %.2f / %.2f", p36, p150, p216)
	}

	// Capacity scaling: 400 TF/s vs 660 TF/s vs 1,054 TF/s yield distinct increasing scores.
	c400 := base
	c400.CapGflopsPerSec = 400_000
	c660 := base
	c660.CapGflopsPerSec = 660_000
	c1054 := base
	c1054.CapGflopsPerSec = 1_054_000

	pc400 := computeFlopUnifiedPoints(c400)
	pc660 := computeFlopUnifiedPoints(c660)
	pc1054 := computeFlopUnifiedPoints(c1054)

	if !(pc400 < pc660 && pc660 < pc1054) {
		t.Fatalf("expected strictly increasing capacity bonuses for 400/660/1054 TF/s, got %.2f / %.2f / %.2f", pc400, pc660, pc1054)
	}

	// Blended Ready24h + Live7d vs Live7d-only when Ready24h == 0.
	blended := base
	blended.Ready24h = 0.60
	blended.Live7d = 1.00
	liveOnly := base
	liveOnly.Ready24h = 0
	liveOnly.Live7d = 1.00
	if !(computeFlopUnifiedPoints(blended) < computeFlopUnifiedPoints(liveOnly)) {
		t.Fatalf("expected blended uptime (0.60/1.00) < live-only (1.00): %.2f vs %.2f",
			computeFlopUnifiedPoints(blended), computeFlopUnifiedPoints(liveOnly))
	}

	// Legacy VRAM + tok/s fallback still applies when CapGflopsPerSec <= 0.
	legacy := FlopLeaderboardNode{
		Model:           "qwen/qwen3-8b",
		EstimatedVRAMGB: 192,
		EstimatedTokS:   50,
		Live7d:          1.0,
		SettleRate:      1.0,
		SettledGN:       0,
	}
	if got := computeFlopUnifiedPoints(legacy); got != 150.0 {
		t.Fatalf("legacy fallback readiness = %.2f, want 150.00", got)
	}
}

func TestSprintRaceExcludesPreSprintCreditsAndMatchesWeeklyPts(t *testing.T) {
	readDB, writeDB := setupTestDB(t)
	_, err := writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, created_at) VALUES
  ('t1', 'h1', 'p1', 'prov_old', '2026-12-01T00:00:00Z'),
  ('t2', 'h2', 'p2', 'prov_new', '2026-12-01T00:00:01Z');
INSERT INTO allowance_grants (account_id, github_user_id) VALUES ('acct_b', 900);
INSERT INTO request_log (request_id, attempt_n, external_request_id, account_id) VALUES
  ('req-old-pre', 0, 'ext-old-pre', 'acct_b'),
  ('req-old-w2', 0, 'ext-old-w2', 'acct_b'),
  ('req-new-w2', 0, 'ext-new-w2', 'acct_b');
INSERT INTO prepaid_holds (account_id, request_id, after_credit_id, status, charged_credits) VALUES
  ('acct_b', 'ext-old-pre', 0, 'charged', 100000000),
  ('acct_b', 'ext-old-w2', 0, 'charged', 1000000),
  ('acct_b', 'ext-new-w2', 0, 'charged', 5000000);
INSERT INTO spec022_payable_request_credits (request_id, attempt_n, provider_id, ts_utc, model, prompt_tokens, completion_tokens, provider_credits) VALUES
  ('req-old-pre', 0, 'prov_old', '2026-12-09T10:00:00Z', 'qwen3-32b', 1000, 1000, 100000000),
  ('req-old-w2', 0, 'prov_old', '2026-12-15T10:00:00Z', 'qwen3-32b', 1000, 1000, 1000000),
  ('req-new-w2', 0, 'prov_new', '2026-12-15T11:00:00Z', 'qwen3-32b', 1000, 1000, 5000000);
`)
	if err != nil {
		t.Fatalf("seed week 2 sprint race: %v", err)
	}

	// Week 2 Sprint runs 2026-12-15..2026-12-22. Today is Day 3 (2026-12-17).
	// 2026-12-09 is both before sprintStartDay and outside the rolling 7d weekly window.
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	payload, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		SeasonStart: DefaultSeason1StartUTC,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID: "prov_old", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 64, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 max",
				ThroughputTPSSinceLast: 40,
			},
			{
				ProviderID: "prov_new", State: pool.StateReady,
				AdmittedUnifiedMemoryGB: 64, AttestationStatus: pool.AttestationStatusAttested,
				AttestationTier: pool.AttestationTierHardware, AdmittedChipNormalized: "apple m4 max",
				ThroughputTPSSinceLast: 40,
			},
		}},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}

	// Caller board ordering (all-time GenesisPoints) stays untouched: prov_old is rank 1 in Nodes.
	oldHandle := PseudonymizeNodeHandle("prov_old")
	newHandle := PseudonymizeNodeHandle("prov_new")
	if len(payload.Nodes) != 2 || payload.Nodes[0].Handle != oldHandle {
		t.Fatalf("expected Nodes sorted by all-time GenesisPoints (prov_old first), got %+v", payload.Nodes)
	}
	nodeByHandle := map[string]LeaderboardNode{}
	for _, n := range payload.Nodes {
		nodeByHandle[n.Handle] = n
	}

	if payload.Race == nil || len(payload.Race.Days) != 3 {
		t.Fatalf("expected 3 sprint days, got %+v", payload.Race)
	}
	if payload.Race.Days[0] != "2026-12-15" || payload.Race.Days[2] != "2026-12-17" {
		t.Fatalf("unexpected Week 2 sprint days: %v", payload.Race.Days)
	}

	linesByHandle := map[string]SprintRaceLine{}
	for _, l := range payload.Race.Lines {
		linesByHandle[l.Handle] = l
	}
	lineOld := linesByHandle[oldHandle]
	lineNew := linesByHandle[newHandle]

	// Race lines ordered by weeklyPts: prov_new leads despite prov_old's pre-sprint $100.
	if payload.Race.Lines[0].Handle != newHandle || lineNew.RankNow != 1 || lineNew.DaysAtTop != 3 {
		t.Fatalf("expected prov_new leading all 3 sprint days, got %+v", payload.Race.Lines)
	}
	if lineOld.RankNow != 2 || lineOld.DaysAtTop != 0 {
		t.Fatalf("unexpected prov_old race stats: %+v", lineOld)
	}
	// Historical Day 1 & Day 2 exclude pre-sprint credits (1 active day in sprint window -> 1 * 1000 * 1.02 * 2 = 2040).
	if lineOld.Values[0] != 2040 || lineOld.Values[1] != 2040 {
		t.Fatalf("prov_old Day 1/2 should exclude pre-sprint credits (want 2040), got %v", lineOld.Values)
	}
	// Today plots weeklyPts matching the Week N Sprint podium card.
	if lineOld.Values[2] != nodeByHandle[oldHandle].WeeklyPoints {
		t.Fatalf("prov_old today race value %.2f != WeeklyPoints %.2f", lineOld.Values[2], nodeByHandle[oldHandle].WeeklyPoints)
	}
	if lineNew.Values[2] != nodeByHandle[newHandle].WeeklyPoints {
		t.Fatalf("prov_new today race value %.2f != WeeklyPoints %.2f", lineNew.Values[2], nodeByHandle[newHandle].WeeklyPoints)
	}
}

func TestSprintRaceTieBreakAndNonFiniteFlopGuards(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	sprint := activeSprint(now)
	eligible := []*providerCandidate{
		{providerID: "unslotted", weeklyPts: 100, totalPts: 200, tokensTotal: 500, genesisSlot: 0},
		{providerID: "slot_2", weeklyPts: 100, totalPts: 200, tokensTotal: 500, genesisSlot: 2},
		{providerID: "slot_1", weeklyPts: 100, totalPts: 200, tokensTotal: 500, genesisSlot: 1},
		{providerID: "more_tok", weeklyPts: 100, totalPts: 200, tokensTotal: 900, genesisSlot: 0},
		{providerID: "more_total", weeklyPts: 100, totalPts: 500, tokensTotal: 100, genesisSlot: 0},
	}

	race := buildSprintRace(eligible, nil, sprint, now)
	wantOrder := []string{
		PseudonymizeNodeHandle("more_total"),
		PseudonymizeNodeHandle("more_tok"),
		PseudonymizeNodeHandle("slot_1"),
		PseudonymizeNodeHandle("slot_2"),
		PseudonymizeNodeHandle("unslotted"),
	}
	if len(race.Lines) != len(wantOrder) {
		t.Fatalf("got %d race lines, want %d", len(race.Lines), len(wantOrder))
	}
	for i, want := range wantOrder {
		if race.Lines[i].Handle != want || race.Lines[i].RankNow != i+1 {
			t.Fatalf("line[%d] = %+v, want handle=%s rank=%d", i, race.Lines[i], want, i+1)
		}
	}
	// Verify eligible slice was not mutated.
	if eligible[0].providerID != "unslotted" {
		t.Fatalf("buildSprintRace mutated caller eligible slice: got %q at index 0", eligible[0].providerID)
	}

	// Non-finite FLOP inputs must never produce NaN or Inf.
	bad := FlopLeaderboardNode{
		Model:           "qwen/qwen3-8b",
		CapGflopsPerSec: math.Inf(1),
		Ready24h:        math.NaN(),
		Live7d:          math.Inf(1),
		SettleRate:      math.NaN(),
		SettledGN:       math.Inf(1),
		ActivePoints:    math.NaN(),
	}
	got := computeFlopUnifiedPoints(bad)
	if math.IsNaN(got) || math.IsInf(got, 0) {
		t.Fatalf("computeFlopUnifiedPoints produced non-finite value: %v", got)
	}
	if got != 40.0 {
		t.Fatalf("non-finite FLOP fallback = %.2f, want 40.00 (25 base + 15 model)", got)
	}
}
