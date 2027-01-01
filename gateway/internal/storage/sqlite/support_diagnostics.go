package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	supportDiagnosticsDefaultRecentLimit = 10
	supportDiagnosticsMaxRecentLimit     = 50
	supportDiagnosticsMaxAPIKeys         = 50
)

// sqliteFixedUTCExpr normalizes UTC RFC3339/RFC3339Nano strings (where Go drops
// trailing zeros at whole seconds, making '.' < 'Z' in ASCII) to fixed 30-char
// nanosecond width so lexicographical comparisons and ORDER BY match exact
// wall-clock ordering.
func sqliteFixedUTCExpr(col string) string {
	return `CASE ` +
		`WHEN substr(` + col + `, -1) = 'Z' AND length(` + col + `) = 20 THEN substr(` + col + `, 1, 19) || '.000000000Z' ` +
		`WHEN substr(` + col + `, -1) = 'Z' AND substr(` + col + `, 20, 1) = '.' THEN substr(rtrim(` + col + `, 'Z') || '000000000', 1, 29) || 'Z' ` +
		`ELSE ` + col + ` END`
}

// Static SQL statements for single-account support diagnostics. Kept as
// package constants so query_plan_inventory_test.go verifies the exact text
// production executes under both no-stats and ANALYZE plans.
//
// Settlement writers store quota_reservations.window_date (admission date) in
// usage_events.window_date and settlement time in created_at, so tokens_24h
// and recent_requests include three UTC window_date buckets (twoDaysAgoUTC,
// yesterdayUTC, todayUTC) to cover UTC midnight crossings and up to 24h-delayed
// settlements on the existing idx_usage_account_date index without a schema
// migration. Settlements delayed past >24h would require an (account_id,
// created_at) index.
var (
	supportDiagFixedCreatedAt = sqliteFixedUTCExpr("created_at")
	supportDiagFixedExpiresAt = sqliteFixedUTCExpr("expires_at")

	supportDiagAccountSQL = `
		SELECT status, quota_class, created_at
		FROM accounts
		WHERE account_id = ?`
	supportDiagTokensSQL = `
		SELECT
			COALESCE(SUM(CASE WHEN window_date = ? THEN total_tokens ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN ` + supportDiagFixedCreatedAt + ` >= ? AND ` + supportDiagFixedCreatedAt + ` < ? THEN total_tokens ELSE 0 END), 0)
		FROM usage_events
		WHERE account_id = ? AND window_date IN (?, ?, ?)`
	// Active settlement holds (settlement_hold = 1) are skipped by the expiry
	// sweep and still count against the account's quota even past expires_at.
	supportDiagActiveReservedSQL = `
		SELECT COALESCE(SUM(reserved_tokens), 0)
		FROM quota_reservations
		WHERE account_id = ? AND status = 'active' AND (settlement_hold = 1 OR ` + supportDiagFixedExpiresAt + ` > ?)`
	supportDiagActiveKeyCountSQL = `
		SELECT COUNT(*)
		FROM api_keys
		WHERE account_id = ? AND status = 'active'`
	supportDiagAPIKeysSQL = `
		SELECT key_id, key_hash_prefix, status, created_at, revoked_at
		FROM api_keys
		WHERE account_id = ?
		ORDER BY ` + supportDiagFixedCreatedAt + ` DESC, key_id DESC
		LIMIT ?`
	supportDiagRecentRequestsSQL = `
		SELECT request_id, account_id, demo_identity, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at
		FROM usage_events
		WHERE account_id = ? AND window_date IN (?, ?, ?)
			AND ` + supportDiagFixedCreatedAt + ` >= ? AND ` + supportDiagFixedCreatedAt + ` < ?
		ORDER BY ` + supportDiagFixedCreatedAt + ` DESC, request_id DESC
		LIMIT ?`
)

// SupportAccountDiagnostics returns a strictly single-account diagnostics
// snapshot from one read-only WAL transaction backed by primary-key and
// account-leading indexes. It avoids fleet-wide explorer scans, sums all
// matching usage/reservation rows (including active settlement holds past
// expires_at), counts all active API keys, and bounds both recent_requests and
// the returned api_keys list.
func (s *Store) SupportAccountDiagnostics(ctx context.Context, accountID string, now time.Time, recentLimit int) (storage.SupportAccountDiagnosticsData, error) {
	if accountID == "" {
		return storage.SupportAccountDiagnosticsData{}, storage.ErrNotFound
	}
	if recentLimit <= 0 {
		recentLimit = supportDiagnosticsDefaultRecentLimit
	} else if recentLimit > supportDiagnosticsMaxRecentLimit {
		recentLimit = supportDiagnosticsMaxRecentLimit
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		out       storage.SupportAccountDiagnosticsData
		status    string
		quotaCls  string
		createdAt string
	)
	if err := tx.QueryRowContext(ctx, supportDiagAccountSQL, accountID).Scan(&status, &quotaCls, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.SupportAccountDiagnosticsData{}, storage.ErrNotFound
		}
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics account lookup: %w", err)
	}
	out.Account = storage.SupportDiagnosticsAccount{
		Status:     status,
		QuotaClass: quotaCls,
		CreatedAt:  decodeTime(createdAt),
	}

	nowUTC := now.UTC()
	from := nowUTC.Add(-24 * time.Hour)
	todayUTC := nowUTC.Format("2006-01-02")
	yesterdayUTC := from.Format("2006-01-02")
	twoDaysAgoUTC := from.AddDate(0, 0, -1).Format("2006-01-02")
	fromFixed := encodeTimeFixed(from)
	toFixed := encodeTimeFixed(nowUTC)

	if err := tx.QueryRowContext(ctx, supportDiagTokensSQL,
		todayUTC, fromFixed, toFixed, accountID, twoDaysAgoUTC, yesterdayUTC, todayUTC,
	).Scan(&out.TokensToday, &out.Tokens24h); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics tokens: %w", err)
	}

	if err := tx.QueryRowContext(ctx, supportDiagActiveReservedSQL, accountID, toFixed).Scan(&out.ActiveReservedTokens); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics active reserved tokens: %w", err)
	}

	if err := tx.QueryRowContext(ctx, supportDiagActiveKeyCountSQL, accountID).Scan(&out.ActiveKeyCount); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics active key count: %w", err)
	}

	keyRows, err := tx.QueryContext(ctx, supportDiagAPIKeysSQL, accountID, supportDiagnosticsMaxAPIKeys)
	if err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics api keys: %w", err)
	}
	defer func() { _ = keyRows.Close() }()

	keys := make([]storage.ExplorerAPIKey, 0)
	for keyRows.Next() {
		var item storage.ExplorerAPIKey
		var created, revoked string
		if err := keyRows.Scan(&item.KeyID, &item.KeyHashPrefix, &item.Status, &created, &revoked); err != nil {
			return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics api keys scan: %w", err)
		}
		item.CreatedAt = decodeTime(created)
		item.RevokedAt = nullableTime(revoked)
		keys = append(keys, item)
	}
	if err := keyRows.Err(); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics api keys rows: %w", err)
	}
	if err := keyRows.Close(); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics api keys close: %w", err)
	}
	out.APIKeys = keys

	rows, err := tx.QueryContext(ctx, supportDiagRecentRequestsSQL,
		accountID, twoDaysAgoUTC, yesterdayUTC, todayUTC, fromFixed, toFixed, recentLimit,
	)
	if err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics recent requests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	recent := make([]storage.ExplorerUsageEvent, 0)
	for rows.Next() {
		ev, err := scanUsage(rows)
		if err != nil {
			return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics recent requests scan: %w", err)
		}
		recent = append(recent, ev)
	}
	if err := rows.Err(); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics recent requests rows: %w", err)
	}
	out.RecentRequests = recent
	return out, nil
}
