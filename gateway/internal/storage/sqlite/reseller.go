package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	DefaultResellerMintPerMinute = 30
	DefaultResellerMintPerDay    = 500
	DefaultResellerMaxChildKeys  = 1000
	MaxResellerKeysPageLimit     = 200
)

var (
	ErrExternalIDConflict     = errors.New("storage: external_id already bound to a non-revoked key")
	ErrResellerKeyCapReached  = errors.New("storage: active reseller child key cap reached")
	ErrResellerMintRateLimit  = errors.New("storage: reseller key mint rate limit exceeded")
	ErrIdempotencyConflict    = errors.New("storage: idempotency key reused with different request payload")
	ErrAPIKeyNotResellerChild = errors.New("storage: api key is not a reseller child key")
	ErrAPIKeyRevoked          = errors.New("storage: api key is revoked")
	ErrOperatorSuspended      = errors.New("storage: operator-suspended key cannot be resumed by reseller")
	unredactedResellerKeyRe   = regexp.MustCompile(`mp_(?:subkey1|prov1)[A-Za-z0-9_-]{24,}`)
)

const apiKeysResellerTableDDL = `CREATE TABLE IF NOT EXISTS api_keys (
	key_id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(account_id),
	key_hash BLOB NOT NULL UNIQUE,
	key_hash_prefix TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('active', 'revoked', 'suspended')),
	created_at TEXT NOT NULL,
	revoked_at TEXT NOT NULL DEFAULT '',
	key_kind TEXT NOT NULL DEFAULT 'standard' CHECK (key_kind IN ('standard', 'reseller_child', 'reseller_provisioning')),
	external_id TEXT NOT NULL DEFAULT '',
	rpm_limit INTEGER NOT NULL DEFAULT 0,
	concurrency_limit INTEGER NOT NULL DEFAULT 0,
	suspended_at TEXT NOT NULL DEFAULT '',
	suspended_by TEXT NOT NULL DEFAULT '',
	ip_allowlist_json TEXT NOT NULL DEFAULT '[]'
)`

const apiKeysResellerIndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_api_keys_hash ON api_keys(key_hash);
CREATE INDEX IF NOT EXISTS idx_api_keys_account ON api_keys(account_id);
CREATE INDEX IF NOT EXISTS idx_api_keys_account_key_id ON api_keys(account_id, key_id);
CREATE INDEX IF NOT EXISTS idx_api_keys_account_kind_key_id ON api_keys(account_id, key_kind, key_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_api_keys_account_external_active ON api_keys(account_id, external_id) WHERE external_id <> '' AND status <> 'revoked';
CREATE INDEX IF NOT EXISTS idx_api_key_events_acct_type_created ON api_key_events(account_id, event_type, created_at);
CREATE TRIGGER IF NOT EXISTS api_keys_key_kind_immutable
BEFORE UPDATE OF key_kind ON api_keys
WHEN NEW.key_kind <> OLD.key_kind
BEGIN SELECT RAISE(ABORT, 'api_keys.key_kind is immutable'); END;
`

const resellerIdempotencyDDL = `
CREATE TABLE IF NOT EXISTS reseller_idempotency_keys (
	account_id TEXT NOT NULL,
	operation TEXT NOT NULL,
	idempotency_key TEXT NOT NULL,
	request_hash TEXT NOT NULL,
	response_status INTEGER NOT NULL,
	response_body_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (account_id, operation, idempotency_key)
);
`

const resellerIdempotencyIndexDDL = `
CREATE INDEX IF NOT EXISTS idx_reseller_idempotency_expires ON reseller_idempotency_keys(expires_at);
`

// Fixed-width UTC RFC3339Nano so lexicographical range queries never drop
// fractional-second timestamps at exact whole-second boundaries ('Z' > '.').
func encodeTimeFixed(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

// DefaultIdempotencyTTL bounds how long idempotency replay rows are retained.
const DefaultIdempotencyTTL = 24 * time.Hour

// ensureResellerAPIKeysSchema upgrades pre-reseller gateway.db files to allow
// status='suspended' and adds immutable key_kind, external_id, per-key limits,
// IP allowlist, partial unique index, and reseller_idempotency_keys table.
func (s *Store) ensureResellerAPIKeysSchema(ctx context.Context) error {
	var sqlText string
	err := s.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'api_keys'`).Scan(&sqlText)
	if err != nil {
		return fmt.Errorf("reseller schema: inspect api_keys: %w", err)
	}
	if !strings.Contains(sqlText, "'suspended'") {
		if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
			return fmt.Errorf("reseller schema: disable foreign_keys: %w", err)
		}
		defer func() { _, _ = s.db.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`) }()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer rollback(tx)
		if _, err := tx.ExecContext(ctx, `ALTER TABLE api_keys RENAME TO api_keys_legacy`); err != nil {
			return fmt.Errorf("reseller schema: rename api_keys: %w", err)
		}
		if _, err := tx.ExecContext(ctx, apiKeysResellerTableDDL); err != nil {
			return fmt.Errorf("reseller schema: create api_keys: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO api_keys(key_id, account_id, key_hash, key_hash_prefix, status, created_at, revoked_at)
SELECT key_id, account_id, key_hash, key_hash_prefix, status, created_at, revoked_at
  FROM api_keys_legacy`); err != nil {
			return fmt.Errorf("reseller schema: copy api_keys: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE api_keys_legacy`); err != nil {
			return fmt.Errorf("reseller schema: drop api_keys_legacy: %w", err)
		}
		if _, err := tx.ExecContext(ctx, apiKeysResellerIndexesDDL); err != nil {
			return fmt.Errorf("reseller schema: indexes: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	} else {
		for _, item := range []struct {
			name string
			def  string
		}{
			{"key_kind", "TEXT NOT NULL DEFAULT 'standard' CHECK (key_kind IN ('standard', 'reseller_child', 'reseller_provisioning'))"},
			{"external_id", "TEXT NOT NULL DEFAULT ''"},
			{"rpm_limit", "INTEGER NOT NULL DEFAULT 0"},
			{"concurrency_limit", "INTEGER NOT NULL DEFAULT 0"},
			{"suspended_at", "TEXT NOT NULL DEFAULT ''"},
			{"suspended_by", "TEXT NOT NULL DEFAULT ''"},
			{"ip_allowlist_json", "TEXT NOT NULL DEFAULT '[]'"},
		} {
			if err := s.ensureColumnExists(ctx, "api_keys", item.name, item.def); err != nil {
				return fmt.Errorf("reseller schema: ensure api_keys.%s: %w", item.name, err)
			}
		}
		if _, err := s.db.ExecContext(ctx, apiKeysResellerIndexesDDL); err != nil {
			return fmt.Errorf("reseller schema: ensure indexes: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, resellerIdempotencyDDL); err != nil {
		return fmt.Errorf("reseller schema: idempotency table: %w", err)
	}
	if err := s.ensureColumnExists(ctx, "reseller_idempotency_keys", "expires_at", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("reseller schema: ensure reseller_idempotency_keys.expires_at: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, resellerIdempotencyIndexDDL); err != nil {
		return fmt.Errorf("reseller schema: idempotency index: %w", err)
	}
	return nil
}

func parseIPAllowlistJSON(raw string) []string {
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func marshalIPAllowlistJSON(ips []string) string {
	if len(ips) == 0 {
		return "[]"
	}
	b, err := json.Marshal(ips)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func normalizeKeyKind(k string) string {
	switch k {
	case storage.KeyKindResellerChild, storage.KeyKindResellerProvisioning, storage.KeyKindStandard:
		return k
	default:
		return storage.KeyKindStandard
	}
}

// CreateResellerKeyAtomic enforces active child-key caps, mint rate limits, and
// external_id uniqueness in a single SQLite write transaction, and writes the
// api_key_allowed_models mirror row atomically with the new key.
func (s *Store) CreateResellerKeyAtomic(ctx context.Context, p storage.ResellerKeyCreateParams, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	keyKind := p.Key.KeyKind
	if keyKind != storage.KeyKindResellerChild && keyKind != storage.KeyKindResellerProvisioning {
		return fmt.Errorf("invalid reseller key_kind %q", keyKind)
	}
	trustTier := p.DefaultTrustTier
	if trustTier == "" {
		trustTier = "standard"
	}
	if _, ok := validMirroredTrustTier(trustTier); !ok {
		return fmt.Errorf("invalid default_trust_tier %q", trustTier)
	}
	allowed := p.AllowedModels
	if allowed == nil {
		allowed = []string{}
	}
	allowedJSON, err := json.Marshal(allowed)
	if err != nil {
		return err
	}
	eventType := "reseller_child_issued"
	if keyKind == storage.KeyKindResellerProvisioning {
		eventType = "reseller_provisioning_issued"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)

	if keyKind == storage.KeyKindResellerChild {
		maxKeys := p.MaxActiveChildKeys
		if maxKeys <= 0 {
			maxKeys = DefaultResellerMaxChildKeys
		}
		var activeCount int
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM api_keys
 WHERE account_id = ? AND key_kind = 'reseller_child' AND status IN ('active', 'suspended')`,
			p.Key.AccountID).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount >= maxKeys {
			return ErrResellerKeyCapReached
		}
		perMin := p.MintLimitPerMinute
		if perMin <= 0 {
			perMin = DefaultResellerMintPerMinute
		}
		perDay := p.MintLimitPerDay
		if perDay <= 0 {
			perDay = DefaultResellerMintPerDay
		}
		var minCount, dayCount int
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM api_key_events
 WHERE account_id = ? AND event_type = 'reseller_child_issued' AND created_at >= ?`,
			p.Key.AccountID, encodeTimeFixed(now.Add(-time.Minute))).Scan(&minCount); err != nil {
			return err
		}
		if minCount >= perMin {
			return ErrResellerMintRateLimit
		}
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM api_key_events
 WHERE account_id = ? AND event_type = 'reseller_child_issued' AND created_at >= ?`,
			p.Key.AccountID, encodeTimeFixed(now.Add(-24*time.Hour))).Scan(&dayCount); err != nil {
			return err
		}
		if dayCount >= perDay {
			return ErrResellerMintRateLimit
		}
	}

	nowStr := encodeTimeFixed(now)
	createdAt := p.Key.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	initStatus := p.Key.Status
	suspendedAt := ""
	suspendedBy := ""
	if initStatus == "suspended" {
		suspendedAt = nowStr
		suspendedBy = "init"
	} else {
		initStatus = "active"
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO api_keys(
	key_id, account_id, key_hash, key_hash_prefix, status, created_at,
	key_kind, external_id, rpm_limit, concurrency_limit, suspended_at, suspended_by, ip_allowlist_json
) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Key.KeyID, p.Key.AccountID, p.Key.KeyHash, p.Key.KeyHashPrefix, initStatus, encodeTimeFixed(createdAt),
		keyKind, p.Key.ExternalID, p.Key.RPMLimit, p.Key.ConcurrencyLimit, suspendedAt, suspendedBy, marshalIPAllowlistJSON(p.Key.IPAllowlist),
	); err != nil {
		if strings.Contains(err.Error(), "idx_api_keys_account_external_active") || strings.Contains(err.Error(), "UNIQUE constraint failed: api_keys.account_id, api_keys.external_id") {
			return ErrExternalIDConflict
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO api_key_allowed_models(key_id, allowed_models_json, default_trust_tier, updated_at)
VALUES(?, ?, ?, ?)
ON CONFLICT(key_id) DO UPDATE SET allowed_models_json = excluded.allowed_models_json, default_trust_tier = excluded.default_trust_tier, updated_at = excluded.updated_at`,
		p.Key.KeyID, string(allowedJSON), trustTier, nowStr); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO api_key_events(key_id, account_id, request_id, event_type, actor, created_at)
VALUES(?, ?, ?, ?, ?, ?)`, p.Key.KeyID, p.Key.AccountID, p.RequestID, eventType, p.Actor, nowStr); err != nil {
		return err
	}
	return tx.Commit()
}

// GetAPIKeyByIDForAccount returns a single API key summary by (account_id, key_id).
func (s *Store) GetAPIKeyByIDForAccount(ctx context.Context, accountID, keyID string) (storage.APIKeySummary, error) {
	var key storage.APIKeySummary
	var created, revoked, suspended, ipJSON string
	err := s.db.QueryRowContext(ctx, `
SELECT k.key_id, k.key_hash_prefix, k.status, k.key_kind, k.external_id,
       k.rpm_limit, k.concurrency_limit, k.ip_allowlist_json,
       k.created_at, k.revoked_at, k.suspended_at, k.suspended_by, COALESCE(l.label, '')
  FROM api_keys k
  LEFT JOIN api_key_labels l ON l.key_id = k.key_id
 WHERE k.key_id = ? AND k.account_id = ?
 LIMIT 1`, keyID, accountID).Scan(
		&key.KeyID, &key.KeyHashPrefix, &key.Status, &key.KeyKind, &key.ExternalID,
		&key.RPMLimit, &key.ConcurrencyLimit, &ipJSON,
		&created, &revoked, &suspended, &key.SuspendedBy, &key.Label,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.APIKeySummary{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.APIKeySummary{}, err
	}
	key.IPAllowlist = parseIPAllowlistJSON(ipJSON)
	key.CreatedAt = decodeTime(created)
	if revoked != "" {
		key.RevokedAt = decodeTime(revoked)
	}
	if suspended != "" {
		key.SuspendedAt = decodeTime(suspended)
	}
	return key, nil
}

// ListAPIKeysPaginated lists an account's API keys using cursor pagination
// (limit default 50, max 200) and optional key_kind / external_id / status filters.
func (s *Store) ListAPIKeysPaginated(ctx context.Context, accountID, cursor string, limit int, keyKind, externalID, status string) ([]storage.APIKeySummary, string, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > MaxResellerKeysPageLimit {
		limit = MaxResellerKeysPageLimit
	}
	where := []string{"k.account_id = ?"}
	args := []any{accountID}
	if keyKind != "" {
		where = append(where, "k.key_kind = ?")
		args = append(args, keyKind)
	}
	if externalID != "" {
		where = append(where, "k.external_id = ?")
		args = append(args, externalID)
	}
	if status != "" {
		where = append(where, "k.status = ?")
		args = append(args, status)
	}
	if cursor != "" {
		where = append(where, "k.key_id > ?")
		args = append(args, cursor)
	}
	args = append(args, limit+1)
	query := `
SELECT k.key_id, k.key_hash_prefix, k.status, k.key_kind, k.external_id,
       k.rpm_limit, k.concurrency_limit, k.ip_allowlist_json,
       k.created_at, k.revoked_at, k.suspended_at, k.suspended_by, COALESCE(l.label, '')
  FROM api_keys k
  LEFT JOIN api_key_labels l ON l.key_id = k.key_id
 WHERE ` + strings.Join(where, " AND ") + `
 ORDER BY k.key_id ASC
 LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	keys := make([]storage.APIKeySummary, 0, min(limit, 50))
	for rows.Next() {
		var key storage.APIKeySummary
		var created, revoked, suspended, ipJSON string
		if err := rows.Scan(
			&key.KeyID, &key.KeyHashPrefix, &key.Status, &key.KeyKind, &key.ExternalID,
			&key.RPMLimit, &key.ConcurrencyLimit, &ipJSON,
			&created, &revoked, &suspended, &key.SuspendedBy, &key.Label,
		); err != nil {
			return nil, "", err
		}
		key.IPAllowlist = parseIPAllowlistJSON(ipJSON)
		key.CreatedAt = decodeTime(created)
		if revoked != "" {
			key.RevokedAt = decodeTime(revoked)
		}
		if suspended != "" {
			key.SuspendedAt = decodeTime(suspended)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(keys) > limit {
		keys = keys[:limit]
		nextCursor = keys[len(keys)-1].KeyID
	}
	return keys, nextCursor, nil
}

// SetAPIKeySuspendedForAccount toggles a non-revoked key between 'suspended'
// and 'active' directly in gateway.db for immediate (<1ms) enforcement.
// Operator-suspended and uninitialized ('init') keys cannot be resumed by
// non-operator callers.
func (s *Store) SetAPIKeySuspendedForAccount(ctx context.Context, accountID, keyID string, suspended bool, actor, requestID string, now time.Time) (storage.APIKeySummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storage.APIKeySummary{}, err
	}
	defer rollback(tx)
	var curStatus, keyKind, suspendedBy string
	if err := tx.QueryRowContext(ctx, `SELECT status, key_kind, suspended_by FROM api_keys WHERE key_id = ? AND account_id = ?`, keyID, accountID).Scan(&curStatus, &keyKind, &suspendedBy); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.APIKeySummary{}, storage.ErrNotFound
		}
		return storage.APIKeySummary{}, err
	}
	if curStatus == "revoked" {
		return storage.APIKeySummary{}, ErrAPIKeyRevoked
	}
	if !suspended && curStatus == "suspended" && (suspendedBy == "operator" || suspendedBy == "init") {
		if actor != "operator" && !(suspendedBy == "init" && actor == "init_complete") {
			return storage.APIKeySummary{}, ErrOperatorSuspended
		}
	}
	targetStatus := "active"
	suspendedAt := ""
	nextSuspendedBy := ""
	eventType := "resumed"
	if suspended {
		targetStatus = "suspended"
		suspendedAt = encodeTimeFixed(now)
		if actor == "operator" {
			nextSuspendedBy = "operator"
		} else if suspendedBy == "operator" || suspendedBy == "init" {
			nextSuspendedBy = suspendedBy
		} else {
			nextSuspendedBy = "reseller"
		}
		eventType = "suspended"
	}
	if curStatus != targetStatus || (suspended && nextSuspendedBy != suspendedBy) {
		if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET status = ?, suspended_at = ?, suspended_by = ? WHERE key_id = ? AND account_id = ? AND status <> 'revoked'`,
			targetStatus, suspendedAt, nextSuspendedBy, keyID, accountID); err != nil {
			return storage.APIKeySummary{}, err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO api_key_events(key_id, account_id, request_id, event_type, actor, created_at)
VALUES(?, ?, ?, ?, ?, ?)`, keyID, accountID, requestID, eventType, actor, encodeTimeFixed(now)); err != nil {
			return storage.APIKeySummary{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return storage.APIKeySummary{}, err
	}
	return s.GetAPIKeyByIDForAccount(ctx, accountID, keyID)
}

// SuspendAllResellerChildren immediately suspends every active reseller_child
// key belonging to accountID (operator kill-switch) and marks suspended_by =
// 'operator' so provisioning or master keys cannot undo it.
func (s *Store) SuspendAllResellerChildren(ctx context.Context, accountID, actor, requestID string, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := encodeTimeFixed(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer rollback(tx)
	rows, err := tx.QueryContext(ctx, `
SELECT key_id FROM api_keys
 WHERE account_id = ? AND key_kind = 'reseller_child' AND status IN ('active', 'suspended') AND suspended_by <> 'operator'`, accountID)
	if err != nil {
		return 0, err
	}
	var keyIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		keyIDs = append(keyIDs, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(keyIDs) == 0 {
		return 0, nil
	}
	res, err := tx.ExecContext(ctx, `
UPDATE api_keys SET status = 'suspended', suspended_at = ?, suspended_by = 'operator'
 WHERE account_id = ? AND key_kind = 'reseller_child' AND status IN ('active', 'suspended') AND suspended_by <> 'operator'`, nowStr, accountID)
	if err != nil {
		return 0, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	for _, keyID := range keyIDs {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO api_key_events(key_id, account_id, request_id, event_type, actor, created_at)
VALUES(?, ?, ?, 'suspended_kill_switch', ?, ?)`, keyID, accountID, requestID, actor, nowStr); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// GetResellerIdempotency retrieves a previously saved, unexpired idempotency record.
func (s *Store) GetResellerIdempotency(ctx context.Context, accountID, operation, idempotencyKey string) (storage.IdempotencyRecord, bool, error) {
	var rec storage.IdempotencyRecord
	var created, expires string
	err := s.db.QueryRowContext(ctx, `
SELECT account_id, operation, idempotency_key, request_hash, response_status, response_body_json, created_at, expires_at
  FROM reseller_idempotency_keys
 WHERE account_id = ? AND operation = ? AND idempotency_key = ?
 LIMIT 1`, accountID, operation, idempotencyKey).Scan(
		&rec.AccountID, &rec.Operation, &rec.IdempotencyKey, &rec.RequestHash,
		&rec.ResponseStatus, &rec.ResponseBodyJSON, &created, &expires,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.IdempotencyRecord{}, false, nil
	}
	if err != nil {
		return storage.IdempotencyRecord{}, false, err
	}
	rec.CreatedAt = decodeTime(created)
	if expires != "" {
		rec.ExpiresAt = decodeTime(expires)
		if !rec.ExpiresAt.IsZero() && time.Now().UTC().After(rec.ExpiresAt) {
			return storage.IdempotencyRecord{}, false, nil
		}
	}
	return rec, true, nil
}

// SaveResellerIdempotency stores an idempotent reseller operation response with
// TTL and opportunistically prunes up to 100 expired rows per write.
func (s *Store) SaveResellerIdempotency(ctx context.Context, rec storage.IdempotencyRecord) error {
	if unredactedResellerKeyRe.MatchString(rec.ResponseBodyJSON) {
		return errors.New("storage: idempotency response must not contain unredacted reseller key")
	}
	if strings.TrimSpace(rec.ResponseBodyJSON) != "" {
		var top map[string]json.RawMessage
		if err := json.Unmarshal([]byte(rec.ResponseBodyJSON), &top); err == nil {
			if _, hasAPIKey := top["api_key"]; hasAPIKey {
				return errors.New("storage: idempotency response must not contain unredacted api_key")
			}
		}
	}
	now := rec.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	expires := rec.ExpiresAt
	if expires.IsZero() {
		expires = now.Add(DefaultIdempotencyTTL)
	}
	nowStr := encodeTimeFixed(now)
	expiresStr := encodeTimeFixed(expires)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM reseller_idempotency_keys WHERE rowid IN (SELECT rowid FROM reseller_idempotency_keys WHERE expires_at > '' AND expires_at < ? LIMIT 100)`, nowStr)
	res, err := s.db.ExecContext(ctx, `
INSERT INTO reseller_idempotency_keys(
	account_id, operation, idempotency_key, request_hash, response_status, response_body_json, created_at, expires_at
) VALUES(?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, operation, idempotency_key) DO UPDATE SET
	request_hash = excluded.request_hash,
	response_status = excluded.response_status,
	response_body_json = excluded.response_body_json,
	created_at = excluded.created_at,
	expires_at = excluded.expires_at
 WHERE reseller_idempotency_keys.expires_at > '' AND reseller_idempotency_keys.expires_at < ?`,
		rec.AccountID, rec.Operation, rec.IdempotencyKey, rec.RequestHash,
		rec.ResponseStatus, rec.ResponseBodyJSON, nowStr, expiresStr, nowStr)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var existingHash string
		qerr := s.db.QueryRowContext(ctx, `
SELECT request_hash FROM reseller_idempotency_keys
 WHERE account_id = ? AND operation = ? AND idempotency_key = ? LIMIT 1`,
			rec.AccountID, rec.Operation, rec.IdempotencyKey).Scan(&existingHash)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		if qerr == nil && existingHash != rec.RequestHash {
			return ErrIdempotencyConflict
		}
	}
	return nil
}

// GetAPIKeyResellerMeta returns a key's reseller metadata using the api_keys
// primary key on this Store's connection (read-only WAL handle when called on
// OpenReadOnly). It stays off handoff.Answers so handoff.Contract does not
// drift across gateway rolls.
func (s *Store) GetAPIKeyResellerMeta(ctx context.Context, keyID string) (storage.ResellerKeyMeta, error) {
	var meta storage.ResellerKeyMeta
	var rawKind string
	var ipAllowlistJSON string
	err := s.db.QueryRowContext(ctx, `
		SELECT key_kind, external_id, rpm_limit, concurrency_limit, ip_allowlist_json
		FROM api_keys
		WHERE key_id = ?
		LIMIT 1`, keyID).Scan(&rawKind, &meta.ExternalID, &meta.RPMLimit, &meta.ConcurrencyLimit, &ipAllowlistJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ResellerKeyMeta{}, storage.ErrNotFound
		}
		return storage.ResellerKeyMeta{}, err
	}
	switch rawKind {
	case storage.KeyKindStandard, storage.KeyKindResellerChild, storage.KeyKindResellerProvisioning:
		meta.KeyKind = rawKind
	default:
		return storage.ResellerKeyMeta{}, fmt.Errorf("storage: unrecognized api_keys.key_kind %q", rawKind)
	}
	trimmedAllowlist := strings.TrimSpace(ipAllowlistJSON)
	if trimmedAllowlist == "" {
		return storage.ResellerKeyMeta{}, errors.New("storage: empty api_keys.ip_allowlist_json")
	}
	var ips []string
	if err := json.Unmarshal([]byte(trimmedAllowlist), &ips); err != nil {
		return storage.ResellerKeyMeta{}, fmt.Errorf("storage: invalid api_keys.ip_allowlist_json: %w", err)
	}
	if ips == nil {
		return storage.ResellerKeyMeta{}, errors.New("storage: invalid api_keys.ip_allowlist_json: expected JSON array")
	}
	for i, raw := range ips {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return storage.ResellerKeyMeta{}, errors.New("storage: invalid api_keys.ip_allowlist_json: empty entry")
		}
		if _, perr := netip.ParsePrefix(entry); perr == nil {
			ips[i] = entry
			continue
		}
		if _, ierr := netip.ParseAddr(entry); ierr == nil {
			ips[i] = entry
			continue
		}
		return storage.ResellerKeyMeta{}, fmt.Errorf("storage: invalid api_keys.ip_allowlist_json entry %q", raw)
	}
	if len(ips) > 0 {
		meta.IPAllowlist = ips
	}
	return meta, nil
}
