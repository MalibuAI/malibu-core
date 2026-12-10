package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SPEC-052-R007 low-balance alerts. One row per account keeps its threshold,
// webhook and delivery state. An alert is armed while the balance is at or
// above the threshold. The first sweep that finds it below claims an attempt
// in one conditional UPDATE that counts the attempt before it is made, so a
// crash mid-delivery becomes a retry rather than a lost alert. A delivered
// alert disarms until the balance is back at or above the threshold or the
// configuration changes; attempts stop at MaxBalanceAlertAttempts.
const balanceAlertSchema = `
CREATE TABLE IF NOT EXISTS prepaid_balance_alerts (
    account_id TEXT PRIMARY KEY,
    threshold_credits INTEGER NOT NULL CHECK(threshold_credits >= 0),
    webhook_url TEXT,
    signing_secret TEXT,
    enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0, 1)),
    armed INTEGER NOT NULL DEFAULT 1 CHECK(armed IN (0, 1)),
    failures INTEGER NOT NULL DEFAULT 0 CHECK(failures >= 0),
    last_sent_unix_ns INTEGER NOT NULL DEFAULT 0,
    last_attempt_unix_ns INTEGER NOT NULL DEFAULT 0,
    last_result TEXT NOT NULL DEFAULT '',
    last_test_unix_ns INTEGER NOT NULL DEFAULT 0,
    crossing_unix_ns INTEGER NOT NULL DEFAULT 0,
    last_checked_unix_ns INTEGER NOT NULL DEFAULT 0,
    config_version INTEGER NOT NULL DEFAULT 0,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_prepaid_balance_alerts_due ON prepaid_balance_alerts(last_checked_unix_ns) WHERE enabled = 1;
`

// MaxBalanceAlertAttempts bounds deliveries of one crossing.
const MaxBalanceAlertAttempts = 5

// BalanceAlert is an account's alert configuration and delivery state.
type BalanceAlert struct {
	AccountID        string
	ThresholdCredits int64
	WebhookURL       string
	SigningSecret    string
	Enabled          bool
	Armed            bool
	Failures         int
	LastSent         time.Time
	LastAttempt      time.Time
	LastResult       string
	Configured       bool
	// ConfigVersion changes on every save. A claim and its outcome apply only
	// to the version they were made for, so a save during a delivery is
	// never overwritten by it.
	ConfigVersion int64
	lastAttemptNs int64
}

func (s *Store) ensureBalanceAlertTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, balanceAlertSchema); err != nil {
		return fmt.Errorf("balance alert schema: %w", err)
	}
	return nil
}

func unixNsTime(ns int64) time.Time {
	if ns <= 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

const balanceAlertColumns = `account_id, threshold_credits, COALESCE(webhook_url, ''), COALESCE(signing_secret, ''), enabled, armed, failures, last_sent_unix_ns, last_attempt_unix_ns, last_result, config_version`

func scanBalanceAlert(row interface{ Scan(...any) error }) (BalanceAlert, error) {
	var a BalanceAlert
	var enabled, armed int
	var sent, attempt int64
	if err := row.Scan(&a.AccountID, &a.ThresholdCredits, &a.WebhookURL, &a.SigningSecret, &enabled, &armed, &a.Failures, &sent, &attempt, &a.LastResult, &a.ConfigVersion); err != nil {
		return BalanceAlert{}, err
	}
	a.Enabled, a.Armed, a.Configured = enabled == 1, armed == 1, true
	a.LastSent, a.LastAttempt = unixNsTime(sent), unixNsTime(attempt)
	a.lastAttemptNs = attempt
	return a, nil
}

// BalanceAlertFor returns the account's alert, or a zero, unconfigured one.
func (s *Store) BalanceAlertFor(ctx context.Context, accountID string) (BalanceAlert, error) {
	a, err := scanBalanceAlert(s.db.QueryRowContext(ctx, `SELECT `+balanceAlertColumns+` FROM prepaid_balance_alerts WHERE account_id = ?`, accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return BalanceAlert{AccountID: accountID, Armed: true}, nil
	}
	return a, err
}

// SetBalanceAlert stores the configuration in one transaction. The signing
// secret belongs to the webhook URL: it is cleared with the URL, and a new one
// is made by newSecret when a URL is first set, when it changes, or on
// rotate. The new secret is returned, otherwise "". Any save re-arms the
// alert, clears failures and bumps the config version.
func (s *Store) SetBalanceAlert(ctx context.Context, accountID string, thresholdCredits int64, webhookURL string, enabled, rotate bool, newSecret func() (string, error), now time.Time) (BalanceAlert, string, error) {
	if thresholdCredits < 0 || (enabled && webhookURL == "") {
		return BalanceAlert{}, "", ErrPrepaidInvalid
	}
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}
	var out BalanceAlert
	var made string
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var curURL, curSecret string
		err := conn.QueryRowContext(ctx, `SELECT COALESCE(webhook_url, ''), COALESCE(signing_secret, '') FROM prepaid_balance_alerts WHERE account_id = ?`, accountID).Scan(&curURL, &curSecret)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var urlArg, secretArg any
		made = ""
		if webhookURL != "" {
			urlArg, secretArg = webhookURL, curSecret
			if curSecret == "" || curURL != webhookURL || rotate {
				if made, err = newSecret(); err != nil {
					return err
				}
				secretArg = made
			}
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_balance_alerts (account_id, threshold_credits, webhook_url, signing_secret, enabled, armed, failures, config_version, updated_at_utc)
VALUES (?, ?, ?, ?, ?, 1, 0, 1, ?)
ON CONFLICT(account_id) DO UPDATE SET
    threshold_credits = excluded.threshold_credits,
    webhook_url = excluded.webhook_url,
    signing_secret = excluded.signing_secret,
    enabled = excluded.enabled,
    armed = 1,
    failures = 0,
    config_version = prepaid_balance_alerts.config_version + 1,
    updated_at_utc = excluded.updated_at_utc`,
			accountID, thresholdCredits, urlArg, secretArg, enabledInt, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		out, err = scanBalanceAlert(conn.QueryRowContext(ctx, `SELECT `+balanceAlertColumns+` FROM prepaid_balance_alerts WHERE account_id = ?`, accountID))
		return err
	})
	if err != nil {
		return BalanceAlert{}, "", err
	}
	return out, made, nil
}

// EnabledBalanceAlerts lists enabled alerts with a webhook, least recently
// checked first, so every alert is reached however many there are.
func (s *Store) EnabledBalanceAlerts(ctx context.Context, limit int) ([]BalanceAlert, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+balanceAlertColumns+` FROM prepaid_balance_alerts
WHERE enabled = 1 AND webhook_url IS NOT NULL AND signing_secret IS NOT NULL AND threshold_credits > 0
ORDER BY last_checked_unix_ns, account_id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BalanceAlert
	for rows.Next() {
		a, err := scanBalanceAlert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ClaimBalanceAlert claims one delivery attempt of the alert a, as the caller
// read it, and reports whether this caller won it, with the time the crossing
// was first claimed: retries of one crossing share it, so receivers can
// deduplicate. The attempt is counted now; the last allowed attempt disarms.
// A save, or another claim, since a was read makes the caller lose.
func (s *Store) ClaimBalanceAlert(ctx context.Context, a BalanceAlert, now time.Time) (bool, time.Time, error) {
	var crossing int64
	err := s.db.QueryRowContext(ctx, `UPDATE prepaid_balance_alerts SET
    failures = failures + 1,
    armed = CASE WHEN failures + 1 < ? THEN 1 ELSE 0 END,
    last_attempt_unix_ns = ?,
    crossing_unix_ns = CASE WHEN failures = 0 THEN ? ELSE crossing_unix_ns END
WHERE account_id = ? AND armed = 1 AND enabled = 1 AND config_version = ? AND last_attempt_unix_ns = ?
RETURNING crossing_unix_ns`, MaxBalanceAlertAttempts, now.UnixNano(), now.UnixNano(), a.AccountID, a.ConfigVersion, a.lastAttemptNs).Scan(&crossing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	return true, unixNsTime(crossing), nil
}

// RecordBalanceAlertDelivery stores the outcome of the delivery claimed at
// claimedAt for configuration version. Delivery disarms the alert and clears
// failures; a failure was already counted by the claim. An outcome for an
// older claim is dropped, and one for a configuration saved over since only
// records that an alert was sent, so the cooldown still holds.
func (s *Store) RecordBalanceAlertDelivery(ctx context.Context, accountID string, version int64, claimedAt time.Time, delivered bool, result string) error {
	if delivered {
		_, err := s.db.ExecContext(ctx, `UPDATE prepaid_balance_alerts SET last_sent_unix_ns = MAX(last_sent_unix_ns, ?),
    armed = CASE WHEN config_version = ? THEN 0 ELSE armed END,
    failures = CASE WHEN config_version = ? THEN 0 ELSE failures END,
    last_result = CASE WHEN config_version = ? THEN ? ELSE last_result END
WHERE account_id = ? AND last_attempt_unix_ns = ?`,
			claimedAt.UnixNano(), version, version, version, result, accountID, claimedAt.UnixNano())
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE prepaid_balance_alerts SET last_result = ?
WHERE account_id = ? AND config_version = ? AND last_attempt_unix_ns = ?`, result, accountID, version, claimedAt.UnixNano())
	return err
}

// TouchBalanceAlertCheck records that the sweep looked at the alert.
func (s *Store) TouchBalanceAlertCheck(ctx context.Context, accountID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE prepaid_balance_alerts SET last_checked_unix_ns = ? WHERE account_id = ?`, now.UnixNano(), accountID)
	return err
}

// RearmBalanceAlert re-arms an alert whose balance is back at or above its
// threshold.
func (s *Store) RearmBalanceAlert(ctx context.Context, accountID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE prepaid_balance_alerts SET armed = 1, failures = 0 WHERE account_id = ? AND (armed = 0 OR failures > 0)`, accountID)
	return err
}

// ClaimBalanceAlertTest reports whether a test delivery may run now, at most
// once per minInterval per account.
func (s *Store) ClaimBalanceAlertTest(ctx context.Context, accountID string, minInterval time.Duration, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE prepaid_balance_alerts SET last_test_unix_ns = ?
WHERE account_id = ? AND webhook_url IS NOT NULL AND signing_secret IS NOT NULL AND last_test_unix_ns <= ?`,
		now.UnixNano(), accountID, now.Add(-minInterval).UnixNano())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
