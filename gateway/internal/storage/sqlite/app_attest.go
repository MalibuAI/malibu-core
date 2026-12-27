package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// appAttestDDL holds App Attest guest chat state (SPEC-006-R046,
// features.app_attest_guest). Unversioned and additive: an older gateway
// ignores these tables and serves no app attest routes, so a binary
// rollback is a plain swap (guest keys it does not know as guests then fail
// closed on the gated lane's billing admit, which has no balance for them).
//
//   - app_attest_challenges: SHA-256 of each used challenge, kept until its
//     expiry so a challenge is usable once.
//   - app_attest_devices: one row per attested App Attest key. The key id is
//     the unpadded base64url form the app sends.
//   - app_free_counts: per-UTC-day counters keyed by subject
//     ("msg:d:<key id>", "msg:*", "msgnew:*", "back:d:<key id>", "back:*",
//     "newdev:*", "newdev:ip:<hmac>", "mint:d:<key id>", and "req:<admission
//     token>" marking a reservation, 1 while open and 2 once settled). Pruned
//     after 8 days.
//   - app_free_cost: one row per UTC day of requests and tokens served free,
//     with no account, key or device in it.
const appAttestDDL = `
CREATE TABLE IF NOT EXISTS app_attest_challenges (
	challenge_hash BLOB PRIMARY KEY,
	expires_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_app_attest_challenges_expires ON app_attest_challenges(expires_at);

CREATE TABLE IF NOT EXISTS app_attest_devices (
	key_id TEXT PRIMARY KEY,
	public_key BLOB NOT NULL,
	app_id TEXT NOT NULL,
	development INTEGER NOT NULL DEFAULT 0,
	counter INTEGER NOT NULL DEFAULT 0 CHECK (counter >= 0),
	guest_account_id TEXT NOT NULL DEFAULT '',
	guest_key_id TEXT NOT NULL DEFAULT '',
	linked_account_id TEXT NOT NULL DEFAULT '',
	linked_key_id TEXT NOT NULL DEFAULT '',
	linked_at TEXT NOT NULL DEFAULT '',
	blocked INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	last_used_at TEXT NOT NULL,
	guest_minted_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_app_attest_devices_guest ON app_attest_devices(guest_account_id) WHERE guest_account_id != '';
CREATE INDEX IF NOT EXISTS idx_app_attest_devices_linked_key ON app_attest_devices(linked_key_id) WHERE linked_key_id != '';
CREATE INDEX IF NOT EXISTS idx_app_attest_devices_last_used ON app_attest_devices(last_used_at);

CREATE TABLE IF NOT EXISTS app_free_counts (
	day TEXT NOT NULL,
	subject TEXT NOT NULL,
	n INTEGER NOT NULL DEFAULT 0 CHECK (n >= 0),
	PRIMARY KEY (day, subject)
);

CREATE TABLE IF NOT EXISTS app_free_cost (
	day TEXT PRIMARY KEY,
	requests INTEGER NOT NULL DEFAULT 0,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0
);
`

const (
	// appFreeCountsKeepDays is how many UTC days of counters are kept.
	appFreeCountsKeepDays = 8
	// appAttestDeviceIdleDays: a device unused this long is deleted, with
	// its guest key revoked (SPEC-006-R046 retention).
	appAttestDeviceIdleDays = 30
)

const appAttestKeyLabel = "malibu-ios-guest"

// ConsumeAppAttestChallenge records a challenge as used and reports whether
// it was unused. Challenges are stateless (an HMAC over their random part
// and expiry, checked by the caller), so nothing is written when one is
// issued; a used one is kept until its expiry so it cannot be used twice.
func (s *Store) ConsumeAppAttestChallenge(ctx context.Context, hash []byte, expiresAt, now time.Time) (bool, error) {
	if len(hash) != 32 {
		return false, errors.New("app attest: challenge hash must be 32 bytes")
	}
	if !expiresAt.After(now) {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO app_attest_challenges(challenge_hash, expires_at) VALUES(?, ?) ON CONFLICT(challenge_hash) DO NOTHING`,
		hash, encodeDeviceTime(expiresAt))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

const appAttestDeviceColumns = `key_id, public_key, app_id, development, counter, guest_account_id, guest_key_id,
	linked_account_id, linked_key_id, blocked, created_at, last_used_at, guest_minted_at`

func scanAppAttestDevice(row interface{ Scan(...any) error }) (storage.AppAttestDevice, error) {
	var d storage.AppAttestDevice
	var dev, blocked int
	var counter int64
	var created, used, minted string
	if err := row.Scan(&d.KeyID, &d.PublicKey, &d.AppID, &dev, &counter, &d.GuestAccountID, &d.GuestKeyID,
		&d.LinkedAccountID, &d.LinkedKeyID, &blocked, &created, &used, &minted); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.AppAttestDevice{}, storage.ErrNotFound
		}
		return storage.AppAttestDevice{}, err
	}
	d.Development, d.Blocked = dev != 0, blocked != 0
	d.Counter = uint32(counter)
	d.CreatedAt, d.LastUsedAt = decodeTime(created), decodeTime(used)
	if minted != "" {
		d.GuestMintedAt = decodeTime(minted)
	}
	return d, nil
}

// LookupAppAttestDevice returns one device, or storage.ErrNotFound.
func (s *Store) LookupAppAttestDevice(ctx context.Context, keyID string) (storage.AppAttestDevice, error) {
	return scanAppAttestDevice(s.db.QueryRowContext(ctx, `SELECT `+appAttestDeviceColumns+` FROM app_attest_devices WHERE key_id = ?`, keyID))
}

// AppGuestDeviceForAccount returns the device whose guest account is
// accountID, or storage.ErrNotFound when accountID is not a guest account.
func (s *Store) AppGuestDeviceForAccount(ctx context.Context, accountID string) (storage.AppAttestDevice, error) {
	if accountID == "" {
		return storage.AppAttestDevice{}, storage.ErrNotFound
	}
	return scanAppAttestDevice(s.db.QueryRowContext(ctx, `SELECT `+appAttestDeviceColumns+` FROM app_attest_devices WHERE guest_account_id = ?`, accountID))
}

// AppLinkedDeviceForKey returns the device linked with the account key
// keyID (SPEC-006-R046 link), or storage.ErrNotFound.
func (s *Store) AppLinkedDeviceForKey(ctx context.Context, keyID string) (storage.AppAttestDevice, error) {
	if keyID == "" {
		return storage.AppAttestDevice{}, storage.ErrNotFound
	}
	return scanAppAttestDevice(s.db.QueryRowContext(ctx, `SELECT `+appAttestDeviceColumns+` FROM app_attest_devices WHERE linked_key_id = ?`, keyID))
}

func appCount(ctx context.Context, tx *immediateTx, day, subject string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT n FROM app_free_counts WHERE day = ? AND subject = ?`, day, subject).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

func appBump(ctx context.Context, tx *immediateTx, day, subject string, delta int) error {
	if delta >= 0 {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO app_free_counts(day, subject, n) VALUES(?, ?, ?)
			ON CONFLICT(day, subject) DO UPDATE SET n = n + excluded.n`, day, subject, delta)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE app_free_counts SET n = MAX(n + ?, 0) WHERE day = ? AND subject = ?`, delta, day, subject)
	return err
}

func revokeKeyTx(ctx context.Context, tx *immediateTx, keyID, actor, requestID, now string) error {
	if keyID == "" {
		return nil
	}
	var accountID string
	err := tx.QueryRowContext(ctx, `SELECT account_id FROM api_keys WHERE key_id = ? AND status = 'active'`, keyID).Scan(&accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET status = 'revoked', revoked_at = ? WHERE key_id = ? AND status = 'active'`, now, keyID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO api_key_events(key_id, account_id, request_id, event_type, actor, created_at)
		VALUES(?, ?, ?, 'revoked', ?, ?)`, keyID, accountID, requestID, actor, now)
	return err
}

// casCounterTx moves a device's assertion counter up to counter. It fails
// with ErrAppAttestReplay unless counter is above the stored value, so two
// concurrent uses of one assertion cannot both pass.
func casCounterTx(ctx context.Context, tx *immediateTx, keyID string, counter uint32, now string) error {
	res, err := tx.ExecContext(ctx, `UPDATE app_attest_devices SET counter = ?, last_used_at = ? WHERE key_id = ? AND counter < ? AND blocked = 0`,
		int64(counter), now, keyID, int64(counter))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		var blocked int
		if err := tx.QueryRowContext(ctx, `SELECT blocked FROM app_attest_devices WHERE key_id = ?`, keyID).Scan(&blocked); err == nil && blocked != 0 {
			return storage.ErrAppAttestBlocked
		}
		return storage.ErrAppAttestReplay
	}
	return nil
}

// MintAppAttestGuest registers or updates a device and mints its guest key
// (SPEC-006-R046) in one BEGIN IMMEDIATE transaction: limits, counter,
// guest account (one per device), the earlier guest key revoked, the new
// key inserted. Nothing is written when any check fails.
func (s *Store) MintAppAttestGuest(ctx context.Context, m storage.AppAttestMint) (storage.AppAttestMintResult, error) {
	if m.Device.KeyID == "" || m.Key.KeyID == "" || m.Day == "" || m.IPKey == "" {
		return storage.AppAttestMintResult{}, errors.New("app attest: incomplete mint")
	}
	now := m.Now.UTC()
	nowS := encodeTime(now)
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.AppAttestMintResult{}, err
	}
	defer tx.Rollback()

	limit := func(subject string, max int) error {
		n, err := appCount(ctx, tx, m.Day, subject)
		if err != nil {
			return err
		}
		if max <= 0 || n >= max {
			return fmt.Errorf("%w: %s", storage.ErrAppAttestLimit, strings.SplitN(subject, ":", 2)[0])
		}
		return nil
	}

	var guestAccount, oldKey string
	if m.New {
		if len(m.Device.PublicKey) != 65 {
			return storage.AppAttestMintResult{}, errors.New("app attest: public key must be 65 bytes")
		}
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_attest_devices WHERE key_id = ?`, m.Device.KeyID).Scan(&exists); err != nil {
			return storage.AppAttestMintResult{}, err
		}
		if exists != 0 {
			return storage.AppAttestMintResult{}, storage.ErrAppAttestReplay
		}
		if err := limit("newdev:*", m.Limits.NewDevicesGlobal); err != nil {
			return storage.AppAttestMintResult{}, err
		}
		if err := limit("newdev:ip:"+m.IPKey, m.Limits.NewDevicesPerIP); err != nil {
			return storage.AppAttestMintResult{}, err
		}
		dev := 0
		if m.Device.Development {
			dev = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO app_attest_devices(key_id, public_key, app_id, development, counter, created_at, last_used_at)
			VALUES(?, ?, ?, ?, 0, ?, ?)`, m.Device.KeyID, m.Device.PublicKey, m.Device.AppID, dev, nowS, nowS); err != nil {
			return storage.AppAttestMintResult{}, err
		}
		if err := appBump(ctx, tx, m.Day, "newdev:*", 1); err != nil {
			return storage.AppAttestMintResult{}, err
		}
		if err := appBump(ctx, tx, m.Day, "newdev:ip:"+m.IPKey, 1); err != nil {
			return storage.AppAttestMintResult{}, err
		}
	} else {
		if err := casCounterTx(ctx, tx, m.Device.KeyID, m.Counter, nowS); err != nil {
			return storage.AppAttestMintResult{}, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT guest_account_id, guest_key_id FROM app_attest_devices WHERE key_id = ?`,
			m.Device.KeyID).Scan(&guestAccount, &oldKey); err != nil {
			return storage.AppAttestMintResult{}, err
		}
	}
	if err := limit("mint:d:"+m.Device.KeyID, m.Limits.MintsPerDevice); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	if err := appBump(ctx, tx, m.Day, "mint:d:"+m.Device.KeyID, 1); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	if err := revokeKeyTx(ctx, tx, oldKey, "app_attest_mint", "", nowS); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	if guestAccount == "" {
		guestAccount = m.Account.AccountID
		if guestAccount == "" {
			return storage.AppAttestMintResult{}, errors.New("app attest: guest account id is required")
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO accounts(account_id, status, quota_class, concurrency_class, privacy_required, created_at)
			VALUES(?, 'active', ?, ?, 0, ?)`,
			guestAccount, nonEmpty(m.Account.QuotaClass, "prepaid"), nonEmpty(m.Account.ConcurrencyClass, "app_guest"), nowS); err != nil {
			return storage.AppAttestMintResult{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO api_keys(key_id, account_id, key_hash, key_hash_prefix, status, created_at)
		VALUES(?, ?, ?, ?, 'active', ?)`,
		m.Key.KeyID, guestAccount, m.Key.KeyHash, m.Key.KeyHashPrefix, nowS); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	if err := insertNewKeyAllowedModels(ctx, tx, m.Key.KeyID, now); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO api_key_labels(key_id, label, created_at) VALUES(?, ?, ?)`,
		m.Key.KeyID, nonEmpty(m.Label, appAttestKeyLabel), nowS); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE app_attest_devices SET guest_account_id = ?, guest_key_id = ?, last_used_at = ?, guest_minted_at = ? WHERE key_id = ?`,
		guestAccount, m.Key.KeyID, nowS, nowS, m.Device.KeyID); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return storage.AppAttestMintResult{}, err
	}
	return storage.AppAttestMintResult{GuestAccountID: guestAccount, RevokedKeyID: oldKey}, nil
}

// LinkAppAttestDevice links a device to an account key (SPEC-006-R046) and
// revokes the device's guest key, in one transaction. An earlier link of the
// same account key to another device is cleared, so one account key names
// one device.
func (s *Store) LinkAppAttestDevice(ctx context.Context, l storage.AppAttestLink) (string, error) {
	if l.Device.KeyID == "" || l.AccountID == "" || l.AccountKeyID == "" || l.Day == "" || l.IPKey == "" {
		return "", errors.New("app attest: incomplete link")
	}
	nowS := encodeTime(l.Now.UTC())
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if l.New {
		if len(l.Device.PublicKey) != 65 {
			return "", errors.New("app attest: public key must be 65 bytes")
		}
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_attest_devices WHERE key_id = ?`, l.Device.KeyID).Scan(&exists); err != nil {
			return "", err
		}
		if exists != 0 {
			return "", storage.ErrAppAttestReplay
		}
		for _, c := range []struct {
			subject string
			max     int
		}{{"newdev:*", l.Limits.NewDevicesGlobal}, {"newdev:ip:" + l.IPKey, l.Limits.NewDevicesPerIP}} {
			n, err := appCount(ctx, tx, l.Day, c.subject)
			if err != nil {
				return "", err
			}
			if c.max <= 0 || n >= c.max {
				return "", fmt.Errorf("%w: newdev", storage.ErrAppAttestLimit)
			}
		}
		dev := 0
		if l.Device.Development {
			dev = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO app_attest_devices(key_id, public_key, app_id, development, counter, created_at, last_used_at)
			VALUES(?, ?, ?, ?, 0, ?, ?)`, l.Device.KeyID, l.Device.PublicKey, l.Device.AppID, dev, nowS, nowS); err != nil {
			return "", err
		}
		for _, subject := range []string{"newdev:*", "newdev:ip:" + l.IPKey} {
			if err := appBump(ctx, tx, l.Day, subject, 1); err != nil {
				return "", err
			}
		}
	} else if err := casCounterTx(ctx, tx, l.Device.KeyID, l.Counter, nowS); err != nil {
		return "", err
	}
	var guestKey string
	if err := tx.QueryRowContext(ctx, `SELECT guest_key_id FROM app_attest_devices WHERE key_id = ?`, l.Device.KeyID).Scan(&guestKey); err != nil {
		return "", err
	}
	if err := revokeKeyTx(ctx, tx, guestKey, "app_attest_link", "", nowS); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE app_attest_devices SET linked_account_id = '', linked_key_id = '', linked_at = ''
		WHERE linked_key_id = ? AND key_id != ?`, l.AccountKeyID, l.Device.KeyID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE app_attest_devices SET linked_account_id = ?, linked_key_id = ?, linked_at = ?, guest_key_id = '', last_used_at = ?
		WHERE key_id = ?`, l.AccountID, l.AccountKeyID, nowS, nowS, l.Device.KeyID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return guestKey, nil
}

// ReserveAppFreeMessage takes one free message for today from the device
// and the global count, in one transaction with conditional increments, so
// two concurrent requests cannot both take the last one. A device first seen
// today also counts against the new-device share (NewDeviceGlobal), so keys
// made today cannot use up the whole day. The admission token is recorded
// with the reservation ("req:<token>" = 1), so the same admission cannot
// reserve twice and its settle runs once.
func (s *Store) ReserveAppFreeMessage(ctx context.Context, r storage.AppFreeReserve) (storage.AppFreeUsage, error) {
	if r.Day == "" || r.DeviceKeyID == "" || r.Token == "" {
		return storage.AppFreeUsage{}, errors.New("app free: incomplete reservation")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.AppFreeUsage{}, err
	}
	defer tx.Rollback()
	read := func(subject string) int {
		if err != nil {
			return 0
		}
		var n int
		n, err = appCount(ctx, tx, r.Day, subject)
		return n
	}
	held := read("req:" + r.Token)
	dev := read("msg:d:" + r.DeviceKeyID)
	global := read("msg:*")
	newMsgs := read("msgnew:*")
	if err != nil {
		return storage.AppFreeUsage{}, err
	}
	usage := storage.AppFreeUsage{DeviceUsed: dev, GlobalUsed: global}
	switch {
	case held != 0:
		return usage, storage.ErrAppFreeDuplicate
	case r.Limits.Global <= 0 || global >= r.Limits.Global:
		return usage, storage.ErrAppFreeGlobalLimit
	case r.NewToday && (r.Limits.NewDeviceGlobal <= 0 || newMsgs >= r.Limits.NewDeviceGlobal):
		return usage, storage.ErrAppFreeGlobalLimit
	case r.Limits.PerDevice <= 0 || dev >= r.Limits.PerDevice:
		return usage, storage.ErrAppFreeDeviceLimit
	}
	if _, err := tx.ExecContext(ctx, `UPDATE app_attest_devices SET last_used_at = ? WHERE key_id = ?`,
		encodeTime(r.Now.UTC()), r.DeviceKeyID); err != nil {
		return storage.AppFreeUsage{}, err
	}
	subjects := []string{"msg:d:" + r.DeviceKeyID, "msg:*", "req:" + r.Token}
	if r.NewToday {
		subjects = append(subjects, "msgnew:*")
	}
	for _, subject := range subjects {
		if err := appBump(ctx, tx, r.Day, subject, 1); err != nil {
			return storage.AppFreeUsage{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return storage.AppFreeUsage{}, err
	}
	usage.DeviceUsed, usage.GlobalUsed = dev+1, global+1
	return usage, nil
}

// SettleAppFreeMessage ends a reservation on the day it was made, once (the
// admission's "req:<token>" mark moves from 1 to 2; any other value changes
// nothing). GiveBack returns the message, at most MaxGiveBacks per device per
// day (past that it stays used); a request that Reached tee-router goes into
// the daily cost row with its tokens.
func (s *Store) SettleAppFreeMessage(ctx context.Context, st storage.AppFreeSettle) error {
	if st.Day == "" || st.DeviceKeyID == "" || st.Token == "" {
		return errors.New("app free: incomplete settle")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	mark, err := appCount(ctx, tx, st.Day, "req:"+st.Token)
	if err != nil {
		return err
	}
	if mark != 1 {
		return nil
	}
	if err := appBump(ctx, tx, st.Day, "req:"+st.Token, 1); err != nil {
		return err
	}
	if st.GiveBack {
		backs, err := appCount(ctx, tx, st.Day, "back:d:"+st.DeviceKeyID)
		if err != nil {
			return err
		}
		if st.MaxGiveBacks > 0 && backs < st.MaxGiveBacks {
			subjects := []string{"msg:d:" + st.DeviceKeyID, "msg:*"}
			if st.NewToday {
				subjects = append(subjects, "msgnew:*")
			}
			for _, subject := range subjects {
				if err := appBump(ctx, tx, st.Day, subject, -1); err != nil {
					return err
				}
			}
			for _, subject := range []string{"back:d:" + st.DeviceKeyID, "back:*"} {
				if err := appBump(ctx, tx, st.Day, subject, 1); err != nil {
					return err
				}
			}
		}
	}
	if st.Reached {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO app_free_cost(day, requests, prompt_tokens, completion_tokens) VALUES(?, 1, ?, ?)
			ON CONFLICT(day) DO UPDATE SET requests = requests + 1,
				prompt_tokens = prompt_tokens + excluded.prompt_tokens,
				completion_tokens = completion_tokens + excluded.completion_tokens`,
			st.Day, max(st.PromptTokens, 0), max(st.CompletionTokens, 0)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AppFreeUsageFor reads a day's counts for a device.
func (s *Store) AppFreeUsageFor(ctx context.Context, day, deviceKeyID string) (storage.AppFreeUsage, error) {
	var u storage.AppFreeUsage
	rows, err := s.db.QueryContext(ctx, `SELECT subject, n FROM app_free_counts WHERE day = ? AND subject IN (?, ?)`,
		day, "msg:d:"+deviceKeyID, "msg:*")
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var subject string
		var n int
		if err := rows.Scan(&subject, &n); err != nil {
			return u, err
		}
		if subject == "msg:*" {
			u.GlobalUsed = n
		} else {
			u.DeviceUsed = n
		}
	}
	return u, rows.Err()
}

// BlockAppAttestDevice blocks a device and revokes its guest key.
func (s *Store) BlockAppAttestDevice(ctx context.Context, keyID string, now time.Time) error {
	nowS := encodeTime(now.UTC())
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var guestKey string
	if err := tx.QueryRowContext(ctx, `SELECT guest_key_id FROM app_attest_devices WHERE key_id = ?`, keyID).Scan(&guestKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrNotFound
		}
		return err
	}
	if err := revokeKeyTx(ctx, tx, guestKey, "app_attest_block", "", nowS); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE app_attest_devices SET blocked = 1, guest_key_id = '', linked_account_id = '', linked_key_id = '', linked_at = '' WHERE key_id = ?`, keyID); err != nil {
		return err
	}
	return tx.Commit()
}

// AppFreeSummary returns the free lane's counts and cost for the last days
// UTC days that have any, newest first.
func (s *Store) AppFreeSummary(ctx context.Context, days int, now time.Time) ([]storage.AppFreeDay, error) {
	if days <= 0 {
		days = 1
	}
	since := now.UTC().AddDate(0, 0, -days+1).Format("2006-01-02")
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.day,
			COALESCE(c.requests, 0), COALESCE(c.prompt_tokens, 0), COALESCE(c.completion_tokens, 0),
			COALESCE((SELECT n FROM app_free_counts f WHERE f.day = d.day AND f.subject = 'msg:*'), 0),
			COALESCE((SELECT n FROM app_free_counts f WHERE f.day = d.day AND f.subject = 'msgnew:*'), 0),
			COALESCE((SELECT n FROM app_free_counts f WHERE f.day = d.day AND f.subject = 'newdev:*'), 0),
			COALESCE((SELECT n FROM app_free_counts f WHERE f.day = d.day AND f.subject = 'back:*'), 0)
		FROM (SELECT DISTINCT day FROM app_free_counts WHERE day >= ?
		      UNION SELECT day FROM app_free_cost WHERE day >= ?) d
		LEFT JOIN app_free_cost c ON c.day = d.day
		ORDER BY d.day DESC`, since, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.AppFreeDay
	for rows.Next() {
		var d storage.AppFreeDay
		if err := rows.Scan(&d.Day, &d.Requests, &d.PromptTokens, &d.CompletionTokens, &d.Messages,
			&d.NewDeviceMsgs, &d.NewDevices, &d.GiveBacks); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PruneAppAttest deletes expired challenges, counters older than
// appFreeCountsKeepDays, and devices unused for appAttestDeviceIdleDays
// (revoking their guest keys first). Linked devices age out the same way (a
// phone that comes back registers a new key); blocked devices are kept, so
// a block holds for that key.
func (s *Store) PruneAppAttest(ctx context.Context, now time.Time) error {
	now = now.UTC()
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	nowS := encodeTime(now)
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_attest_challenges WHERE expires_at <= ?`, encodeDeviceTime(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_free_counts WHERE day < ?`, now.AddDate(0, 0, -appFreeCountsKeepDays).Format("2006-01-02")); err != nil {
		return err
	}
	idle := encodeTime(now.AddDate(0, 0, -appAttestDeviceIdleDays))
	rows, err := tx.QueryContext(ctx, `SELECT guest_key_id FROM app_attest_devices WHERE last_used_at < ? AND guest_key_id != '' AND blocked = 0`, idle)
	if err != nil {
		return err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, k)
	}
	rows.Close()
	for _, k := range keys {
		if err := revokeKeyTx(ctx, tx, k, "app_attest_retention", "", nowS); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_attest_devices WHERE last_used_at < ? AND blocked = 0`, idle); err != nil {
		return err
	}
	return tx.Commit()
}

var _ storage.AppAttestStore = (*Store)(nil)

// AppAttestOverride returns the operator's guest chat override (JSON), or
// storage.ErrNotFound when none is set.
func (s *Store) AppAttestOverride(ctx context.Context) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM runtime_config WHERE key = 'app_attest_override'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", storage.ErrNotFound
	}
	return v, err
}

// SetAppAttestOverride stores the operator's guest chat override.
func (s *Store) SetAppAttestOverride(ctx context.Context, value string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runtime_config(key, value, updated_at) VALUES('app_attest_override', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, value, encodeTime(now.UTC()))
	return err
}
