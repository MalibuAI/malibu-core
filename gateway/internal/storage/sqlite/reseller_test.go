package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestResellerStorageKeyKindImmutabilitySuspendAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "reseller.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	acctID := "acct_reseller_store"
	if err := st.CreateAccount(ctx, storage.Account{AccountID: acctID}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Create a child key (starts suspended with suspended_by='init').
	hash := sha256.Sum256([]byte("child-secret-1"))
	childKey := storage.APIKey{
		KeyID:            "key_child_1",
		AccountID:        acctID,
		KeyHash:          hash[:],
		KeyHashPrefix:    "mp_subkey1ab",
		Status:           "suspended",
		CreatedAt:        now,
		KeyKind:          storage.KeyKindResellerChild,
		ExternalID:       "whmcs-svc-1",
		RPMLimit:         60,
		ConcurrencyLimit: 5,
	}
	if err := st.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key:                childKey,
		AllowedModels:      []string{"deepseek/deepseek-v3"},
		DefaultTrustTier:   "standard",
		Actor:              "reseller",
		RequestID:          "req-create-1",
		MaxActiveChildKeys: 1000,
		MintLimitPerMinute: 30,
		MintLimitPerDay:    500,
	}, now); err != nil {
		t.Fatalf("CreateResellerKeyAtomic: %v", err)
	}

	// DB trigger must reject changing api_keys.key_kind.
	if _, err := st.db.ExecContext(ctx, `UPDATE api_keys SET key_kind = 'standard' WHERE key_id = ?`, childKey.KeyID); err == nil {
		t.Fatalf("expected api_keys_key_kind_immutable trigger to reject key_kind change")
	}

	// Non-operator cannot resume an init-suspended key; init_complete can.
	if _, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, "reseller", "req-1", now); !errors.Is(err, ErrOperatorSuspended) {
		t.Fatalf("expected ErrOperatorSuspended resuming init key as reseller, got %v", err)
	}
	resumed, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, "init_complete", "req-2", now)
	if err != nil || resumed.Status != "active" {
		t.Fatalf("init_complete resume failed: %+v err=%v", resumed, err)
	}

	// Operator kill-switch marks suspended_by='operator'; neither reseller nor init_complete may resume.
	if n, err := st.SuspendAllResellerChildren(ctx, acctID, "operator", "req-kill", now); err != nil || n != 1 {
		t.Fatalf("SuspendAllResellerChildren: n=%d err=%v", n, err)
	}
	for _, actor := range []string{"reseller", "init_complete"} {
		if _, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, actor, "req-try-"+actor, now); !errors.Is(err, ErrOperatorSuspended) {
			t.Fatalf("expected ErrOperatorSuspended for actor %q, got %v", actor, err)
		}
	}
	// Explicit operator resume succeeds.
	if opResumed, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, "operator", "req-op-resume", now); err != nil || opResumed.Status != "active" {
		t.Fatalf("operator resume failed: %+v err=%v", opResumed, err)
	}

	// Idempotency guard rejects unredacted api_key or full token, accepts 12-char key_prefix.
	badJSON := storage.IdempotencyRecord{
		AccountID:        acctID,
		Operation:        "create_child_key",
		IdempotencyKey:   "idem-bad-1",
		RequestHash:      "h1",
		ResponseStatus:   201,
		ResponseBodyJSON: `{"key_id":"k","api_key":"secret"}`,
		CreatedAt:        now,
		ExpiresAt:        now.Add(time.Hour),
	}
	if err := st.SaveResellerIdempotency(ctx, badJSON); err == nil {
		t.Fatalf("expected SaveResellerIdempotency to reject unredacted api_key field")
	}
	badToken := badJSON
	badToken.IdempotencyKey = "idem-bad-2"
	badToken.ResponseBodyJSON = `{"note":"` + "mp_subkey1" + strings.Repeat("a", 36) + `"}`
	if err := st.SaveResellerIdempotency(ctx, badToken); err == nil {
		t.Fatalf("expected SaveResellerIdempotency to reject full reseller token")
	}
	okRec := storage.IdempotencyRecord{
		AccountID:        acctID,
		Operation:        "create_child_key",
		IdempotencyKey:   "idem-ok-1",
		RequestHash:      "h_ok",
		ResponseStatus:   201,
		ResponseBodyJSON: `{"key_id":"key_child_1","key_prefix":"mp_subkey1ab","api_key_redacted":true}`,
		CreatedAt:        now,
		ExpiresAt:        now.Add(time.Hour),
	}
	if err := st.SaveResellerIdempotency(ctx, okRec); err != nil {
		t.Fatalf("expected valid redacted idempotency record with key_prefix to save, got %v", err)
	}
	if got, found, err := st.GetResellerIdempotency(ctx, acctID, "create_child_key", "idem-ok-1"); err != nil || !found || got.RequestHash != "h_ok" {
		t.Fatalf("GetResellerIdempotency unexpired: found=%v got=%+v err=%v", found, got, err)
	}
	// Conflict with mismatched request hash is refused.
	conflictRec := okRec
	conflictRec.RequestHash = "h_other"
	if err := st.SaveResellerIdempotency(ctx, conflictRec); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
	// Expired record is treated as not found and can be overwritten.
	expiredRec := storage.IdempotencyRecord{
		AccountID:        acctID,
		Operation:        "create_child_key",
		IdempotencyKey:   "idem-exp-1",
		RequestHash:      "h_old",
		ResponseStatus:   201,
		ResponseBodyJSON: `{"key_id":"key_old"}`,
		CreatedAt:        now.Add(-48 * time.Hour),
		ExpiresAt:        now.Add(-24 * time.Hour),
	}
	if err := st.SaveResellerIdempotency(ctx, expiredRec); err != nil {
		t.Fatalf("save expired seed: %v", err)
	}
	if _, found, err := st.GetResellerIdempotency(ctx, acctID, "create_child_key", "idem-exp-1"); err != nil || found {
		t.Fatalf("expected expired idempotency record to return found=false, got found=%v err=%v", found, err)
	}

	// Non-reseller key_kind must be rejected by CreateResellerKeyAtomic.
	stdKey := childKey
	stdKey.KeyID = "key_std_bad"
	stdKey.KeyKind = storage.KeyKindStandard
	stdKey.ExternalID = ""
	stdHash := sha256.Sum256([]byte("std-secret"))
	stdKey.KeyHash = stdHash[:]
	if err := st.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{Key: stdKey, Actor: "reseller", RequestID: "req-std"}, now); err == nil {
		t.Fatalf("expected CreateResellerKeyAtomic to reject standard key_kind")
	}
}

func TestLegacyAPIKeysRebuildMigrationPreservesRowsAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	// Bootstrap full gateway schema first, then downgrade api_keys to its pre-reseller shape.
	initStore, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("bootstrap Open: %v", err)
	}
	if err := initStore.CreateAccount(ctx, storage.Account{AccountID: "acct_leg"}); err != nil {
		_ = initStore.Close()
		t.Fatalf("CreateAccount: %v", err)
	}
	if err := initStore.Close(); err != nil {
		t.Fatalf("close bootstrap: %v", err)
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	legacyHash := sha256.Sum256([]byte("legacy-key"))
	if _, err := raw.ExecContext(ctx, `
DROP TRIGGER IF EXISTS api_keys_key_kind_immutable;
DROP TABLE IF EXISTS api_keys;
CREATE TABLE api_keys (
	key_id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(account_id),
	key_hash BLOB NOT NULL UNIQUE,
	key_hash_prefix TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('active', 'revoked')),
	created_at TEXT NOT NULL,
	revoked_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_api_keys_hash ON api_keys(key_hash);
CREATE INDEX idx_api_keys_account ON api_keys(account_id);
INSERT INTO api_keys(key_id, account_id, key_hash, key_hash_prefix, status, created_at) VALUES ('key_leg', 'acct_leg', ?, 'mp_leg123456', 'active', ?);
INSERT INTO api_key_allowed_models(key_id, allowed_models_json, default_trust_tier, updated_at) VALUES ('key_leg', '["m1"]', 'standard', ?);
INSERT INTO api_key_events(key_id, account_id, request_id, event_type, actor, created_at) VALUES ('key_leg', 'acct_leg', 'req-leg', 'issued', 'owner', ?);
`, legacyHash[:], nowStr, nowStr, nowStr); err != nil {
		_ = raw.Close()
		t.Fatalf("seed legacy schema: %v", err)
	}
	_ = raw.Close()

	for i := 0; i < 2; i++ {
		st, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		var keys, models, events int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_keys WHERE key_id = 'key_leg' AND key_kind = 'standard'`).Scan(&keys); err != nil || keys != 1 {
			_ = st.Close()
			t.Fatalf("Open #%d keys check: %d err=%v", i+1, keys, err)
		}
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_key_allowed_models WHERE key_id = 'key_leg'`).Scan(&models); err != nil || models != 1 {
			_ = st.Close()
			t.Fatalf("Open #%d allowed_models check: %d err=%v", i+1, models, err)
		}
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_key_events WHERE key_id = 'key_leg'`).Scan(&events); err != nil || events != 1 {
			_ = st.Close()
			t.Fatalf("Open #%d events check: %d err=%v", i+1, events, err)
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE api_keys SET key_kind = 'reseller_child' WHERE key_id = 'key_leg'`); err == nil {
			_ = st.Close()
			t.Fatalf("Open #%d expected immutability trigger active", i+1)
		}
		_ = st.Close()
	}
}

func TestResellerGetAPIKeyResellerMetaReadOnlyAndFailClosed(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.CreateAccount(ctx, storage.Account{
		AccountID: "acct_meta", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	childHash := sha256.Sum256([]byte("mp_subkey1_meta"))
	if err := st.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key: storage.APIKey{
			KeyID: "key_meta_child", AccountID: "acct_meta", KeyHash: childHash[:], KeyHashPrefix: "mp_subkey1",
			Status: "active", KeyKind: storage.KeyKindResellerChild, ExternalID: "ext-42",
			RPMLimit: 120, ConcurrencyLimit: 8, CreatedAt: now,
		},
		AllowedModels: []string{"m1"}, DefaultTrustTier: "standard", Actor: "operator", RequestID: "r1",
		MaxActiveChildKeys: 10, MintLimitPerMinute: 10, MintLimitPerDay: 100,
	}, now); err != nil {
		t.Fatal(err)
	}
	provHash := sha256.Sum256([]byte("mp_prov1_meta"))
	if err := st.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key: storage.APIKey{
			KeyID: "key_meta_prov", AccountID: "acct_meta", KeyHash: provHash[:], KeyHashPrefix: "mp_prov1",
			Status: "active", KeyKind: storage.KeyKindResellerProvisioning,
			IPAllowlist: []string{"203.0.113.10/32"}, CreatedAt: now,
		},
		DefaultTrustTier: "standard", Actor: "operator", RequestID: "r2",
	}, now); err != nil {
		t.Fatal(err)
	}
	stdHash := sha256.Sum256([]byte("mp_std_meta"))
	if err := st.CreateAPIKey(ctx, storage.APIKey{
		KeyID: "key_meta_std", AccountID: "acct_meta", KeyHash: stdHash[:], KeyHashPrefix: "mp_std",
		Status: "active", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()

	meta, err := ro.GetAPIKeyResellerMeta(ctx, "key_meta_child")
	if err != nil {
		t.Fatalf("child meta: %v", err)
	}
	if meta.KeyKind != storage.KeyKindResellerChild || meta.ExternalID != "ext-42" || meta.RPMLimit != 120 || meta.ConcurrencyLimit != 8 {
		t.Fatalf("unexpected child meta: %+v", meta)
	}
	pmeta, err := ro.GetAPIKeyResellerMeta(ctx, "key_meta_prov")
	if err != nil {
		t.Fatalf("prov meta: %v", err)
	}
	if pmeta.KeyKind != storage.KeyKindResellerProvisioning || len(pmeta.IPAllowlist) != 1 || pmeta.IPAllowlist[0] != "203.0.113.10/32" {
		t.Fatalf("unexpected prov meta: %+v", pmeta)
	}
	smeta, err := ro.GetAPIKeyResellerMeta(ctx, "key_meta_std")
	if err != nil {
		t.Fatalf("std meta: %v", err)
	}
	if smeta.KeyKind != storage.KeyKindStandard {
		t.Fatalf("unexpected std meta: %+v", smeta)
	}
	if _, err := ro.GetAPIKeyResellerMeta(ctx, "key_missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing key: got %v want ErrNotFound", err)
	}
	// Corrupted/null/empty/invalid-CIDR ip_allowlist_json must fail closed instead of dropping the allowlist.
	for _, bad := range []string{`{not-json`, `null`, ``, `["203.0.113.1/32","bad-cidr"]`, `[""]`} {
		if _, err := st.db.ExecContext(ctx, `UPDATE api_keys SET ip_allowlist_json = ? WHERE key_id = 'key_meta_prov'`, bad); err != nil {
			t.Fatal(err)
		}
		if _, err := ro.GetAPIKeyResellerMeta(ctx, "key_meta_prov"); err == nil {
			t.Fatalf("expected error on invalid ip_allowlist_json=%q", bad)
		}
	}
	// SQLite CHECK constraint prevents direct UPDATE to an unknown key_kind on migrated tables;
	// verify the DB itself refuses unknown key_kind values.
	if _, err := st.db.ExecContext(ctx, `UPDATE api_keys SET key_kind = 'bogus' WHERE key_id = 'key_meta_prov'`); err == nil {
		t.Fatal("expected SQLite CHECK constraint to reject unknown key_kind")
	}
}
