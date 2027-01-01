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
)

// Static SQL statements for single-account support diagnostics. Kept as
// package constants so query_plan_inventory_test.go verifies the exact text
// production executes under both no-stats and ANALYZE plans.
const (
	supportDiagAccountSQL = `
		SELECT status, quota_class, created_at
		FROM accounts
		WHERE account_id = ?`
	supportDiagTokensTodaySQL = `
		SELECT COALESCE(SUM(total_tokens), 0)
		FROM usage_events
		WHERE account_id = ? AND window_date = ?`
	supportDiagTokens24hSQL = `
		SELECT COALESCE(SUM(total_tokens), 0)
		FROM usage_events
		WHERE account_id = ? AND window_date IN (?, ?) AND created_at >= ? AND created_at < ?`
	supportDiagActiveReservedSQL = `
		SELECT COALESCE(SUM(reserved_tokens), 0)
		FROM quota_reservations
		WHERE account_id = ? AND status = 'active' AND expires_at > ?`
	supportDiagRecentRequestsSQL = `
		SELECT request_id, account_id, demo_identity, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at
		FROM usage_events
		WHERE account_id = ? AND window_date IN (?, ?) AND created_at >= ? AND created_at < ?
		ORDER BY created_at DESC, request_id DESC
		LIMIT ?`
)

// SupportAccountDiagnostics returns a strictly single-account diagnostics
// snapshot backed by primary-key and account-leading indexes. It avoids
// fleet-wide explorer scans and sums all matching usage/reservation rows rather
// than only the bounded recent-request slice.
func (s *Store) SupportAccountDiagnostics(ctx context.Context, accountID string, now time.Time, recentLimit int) (storage.SupportAccountDiagnosticsData, error) {
	if accountID == "" {
		return storage.SupportAccountDiagnosticsData{}, storage.ErrNotFound
	}
	if recentLimit <= 0 {
		recentLimit = supportDiagnosticsDefaultRecentLimit
	} else if recentLimit > supportDiagnosticsMaxRecentLimit {
		recentLimit = supportDiagnosticsMaxRecentLimit
	}

	var (
		out       storage.SupportAccountDiagnosticsData
		status    string
		quotaCls  string
		createdAt string
	)
	if err := s.db.QueryRowContext(ctx, supportDiagAccountSQL, accountID).Scan(&status, &quotaCls, &createdAt); err != nil {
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
	fromEncoded := encodeTime(from)
	toEncoded := encodeTime(nowUTC)

	if err := s.db.QueryRowContext(ctx, supportDiagTokensTodaySQL, accountID, todayUTC).Scan(&out.TokensToday); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics tokens today: %w", err)
	}

	if err := s.db.QueryRowContext(ctx, supportDiagTokens24hSQL, accountID, yesterdayUTC, todayUTC, fromEncoded, toEncoded).Scan(&out.Tokens24h); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics tokens 24h: %w", err)
	}

	if err := s.db.QueryRowContext(ctx, supportDiagActiveReservedSQL, accountID, toEncoded).Scan(&out.ActiveReservedTokens); err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics active reserved tokens: %w", err)
	}

	keys, err := s.explorerAPIKeys(ctx, accountID)
	if err != nil {
		return storage.SupportAccountDiagnosticsData{}, fmt.Errorf("support diagnostics api keys: %w", err)
	}
	out.APIKeys = keys

	rows, err := s.db.QueryContext(ctx, supportDiagRecentRequestsSQL, accountID, yesterdayUTC, todayUTC, fromEncoded, toEncoded, recentLimit)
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
