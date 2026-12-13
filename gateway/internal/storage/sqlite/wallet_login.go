package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

var _ storage.WalletAuthStore = (*Store)(nil)

const walletAuthPruneGrace = 15 * time.Minute

const walletOnlyPrepaidMigrationKey = "migration.wallet_only_prepaid_quota.v1"

const walletAuthChallengesDDL = `
CREATE TABLE IF NOT EXISTS wallet_auth_challenges (
	nonce_hash     BLOB PRIMARY KEY,
	chain          TEXT NOT NULL,
	wallet_address TEXT NOT NULL,
	domain         TEXT NOT NULL,
	message        TEXT NOT NULL,
	client_ip      TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL,
	expires_at     TEXT NOT NULL,
	consumed_at    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_wallet_auth_challenges_expires ON wallet_auth_challenges(expires_at);
CREATE INDEX IF NOT EXISTS idx_wallet_auth_challenges_ip ON wallet_auth_challenges(client_ip, expires_at);
`

func (s *Store) ensureWalletAuthChallengesTable(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, walletAuthChallengesDDL); err != nil {
		return err
	}
	// One-shot backfill for pre-migration wallet-only default rows; preserves subsequent overrides.
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var applied string
	err = tx.QueryRowContext(ctx, `SELECT value FROM runtime_config WHERE key = ?`, walletOnlyPrepaidMigrationKey).Scan(&applied)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE accounts
		SET quota_class = 'prepaid'
		WHERE quota_class = 'default' AND account_id NOT LIKE 'prepaid_%'
		  AND EXISTS (SELECT 1 FROM account_identities i WHERE i.account_id = accounts.account_id AND i.provider IN ('evm', 'solana'))
		  AND NOT EXISTS (SELECT 1 FROM account_identities j WHERE j.account_id = accounts.account_id AND j.provider NOT IN ('evm', 'solana'))`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_config(key, value, updated_at) VALUES(?, 'done', ?)`, walletOnlyPrepaidMigrationKey, encodeTime(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

// StoreWalletAuthChallengeWithCap persists a short-lived wallet sign-in challenge while
// enforcing a per-IP-bucket sliding cap across all non-expired challenges (consumed or pending)
// and reaping stale rows for that bucket.
func (s *Store) StoreWalletAuthChallengeWithCap(ctx context.Context, challenge storage.WalletAuthChallenge, maxPerIP int, now time.Time) error {
	if len(challenge.NonceHash) == 0 || challenge.Chain == "" || challenge.WalletAddress == "" || challenge.Domain == "" || challenge.Message == "" {
		return errors.New("incomplete wallet auth challenge")
	}
	nowUTC := now.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	clientBucket := nonEmpty(strings.TrimSpace(challenge.ClientIP), "unknown")

	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if maxPerIP > 0 {
		rows, err := tx.QueryContext(ctx, `
			SELECT nonce_hash, expires_at
			FROM wallet_auth_challenges
			WHERE client_ip = ?`, clientBucket)
		if err != nil {
			return err
		}
		var active int
		var staleHashes [][]byte
		staleCutoff := nowUTC.Add(-walletAuthPruneGrace)
		for rows.Next() {
			var nh []byte
			var expStr string
			if scanErr := rows.Scan(&nh, &expStr); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			exp := decodeTime(expStr)
			if exp.After(nowUTC) {
				active++
			} else if !exp.After(staleCutoff) {
				cp := make([]byte, len(nh))
				copy(cp, nh)
				staleHashes = append(staleHashes, cp)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, stale := range staleHashes {
			if _, err := tx.ExecContext(ctx, `DELETE FROM wallet_auth_challenges WHERE nonce_hash = ?`, stale); err != nil {
				return err
			}
		}
		if active >= maxPerIP {
			return storage.ErrRateLimit
		}
	}

	created := challenge.CreatedAt.UTC()
	if created.IsZero() {
		created = nowUTC
	}
	expires := challenge.ExpiresAt.UTC()
	if expires.IsZero() {
		expires = created.Add(auth.WalletAuthChallengeTTL)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO wallet_auth_challenges(nonce_hash, chain, wallet_address, domain, message, client_ip, created_at, expires_at, consumed_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, '')`,
		challenge.NonceHash,
		challenge.Chain,
		challenge.WalletAddress,
		challenge.Domain,
		challenge.Message,
		clientBucket,
		encodeTime(created),
		encodeTime(expires),
	); err != nil {
		return err
	}
	return tx.Commit()
}

// LookupWalletAuthChallenge retrieves a wallet auth challenge by SHA-256 hash of its nonce.
func (s *Store) LookupWalletAuthChallenge(ctx context.Context, nonceHash []byte) (storage.WalletAuthChallenge, error) {
	if len(nonceHash) == 0 {
		return storage.WalletAuthChallenge{}, storage.ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT chain, wallet_address, domain, message, client_ip, created_at, expires_at, consumed_at
		FROM wallet_auth_challenges
		WHERE nonce_hash = ?`, nonceHash)
	var out storage.WalletAuthChallenge
	out.NonceHash = append([]byte(nil), nonceHash...)
	var createdStr, expiresStr, consumedStr string
	if err := row.Scan(&out.Chain, &out.WalletAddress, &out.Domain, &out.Message, &out.ClientIP, &createdStr, &expiresStr, &consumedStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.WalletAuthChallenge{}, storage.ErrNotFound
		}
		return storage.WalletAuthChallenge{}, err
	}
	out.CreatedAt = decodeTime(createdStr)
	out.ExpiresAt = decodeTime(expiresStr)
	if consumedStr != "" {
		ts := decodeTime(consumedStr)
		out.ConsumedAt = &ts
	}
	return out, nil
}

// CompleteWalletAuthLogin atomically consumes the challenge, checks capacity tier and the wallet rail's
// network-wide, per-IP and per-subnet signup caps strictly once for new accounts inside the same IMMEDIATE
// transaction (a refusal writes no reservation), creates or loads the wallet account
// (new wallet-only accounts start in quota_class = 'prepaid' with zero daily free quota; existing accounts
// preserve their persisted quota_class after the one-shot legacy backfill so dual-identity accounts and
// deliberate overrides are never rewritten, while GitHub OAuth provisions its own default account), and issues an API key.
func (s *Store) CompleteWalletAuthLogin(ctx context.Context, req storage.WalletAuthLoginRequest) (storage.WalletAuthLoginResult, error) {
	if len(req.NonceHash) == 0 || req.Chain == "" || req.WalletAddress == "" || req.AccountID == "" || req.APIKey.KeyID == "" || len(req.APIKey.KeyHash) == 0 || req.APIKey.KeyHashPrefix == "" {
		return storage.WalletAuthLoginResult{}, errors.New("incomplete wallet auth login request")
	}
	nowUTC := req.Now.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}

	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return storage.WalletAuthLoginResult{}, err
	}
	defer tx.Rollback()

	var rowChain, rowAddr, expiresStr, consumedStr string
	err = tx.QueryRowContext(ctx, `
		SELECT chain, wallet_address, expires_at, consumed_at
		FROM wallet_auth_challenges
		WHERE nonce_hash = ?`, req.NonceHash).Scan(&rowChain, &rowAddr, &expiresStr, &consumedStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.WalletAuthLoginResult{}, storage.ErrNotFound
		}
		return storage.WalletAuthLoginResult{}, err
	}
	if consumedStr != "" {
		return storage.WalletAuthLoginResult{}, storage.ErrWalletChallengeConsumed
	}
	if !decodeTime(expiresStr).After(nowUTC) {
		return storage.WalletAuthLoginResult{}, storage.ErrWalletChallengeExpired
	}
	if rowChain != req.Chain || rowAddr != req.WalletAddress {
		return storage.WalletAuthLoginResult{}, storage.ErrWalletChallengeMismatch
	}

	var acct storage.Account
	var privacyRequired int
	var createdStr string
	var created bool
	err = tx.QueryRowContext(ctx, `
		SELECT a.account_id, a.status, a.quota_class, a.concurrency_class, a.privacy_required, a.created_at
		FROM account_identities i
		JOIN accounts a ON a.account_id = i.account_id
		WHERE i.provider = ? AND i.provider_user_id = ?`,
		req.Chain, req.WalletAddress).Scan(&acct.AccountID, &acct.Status, &acct.QuotaClass, &acct.ConcurrencyClass, &privacyRequired, &createdStr)
	switch {
	case err == nil:
		acct.PrivacyRequired = privacyRequired != 0
		acct.CreatedAt = decodeTime(createdStr)
		if acct.Status == "blocked" {
			return storage.WalletAuthLoginResult{}, storage.ErrAccountBlocked
		}
	case errors.Is(err, sql.ErrNoRows):
		tier, capErr := readCapacityTierTx(ctx, tx)
		if capErr != nil {
			return storage.WalletAuthLoginResult{}, capErr
		}
		if tier >= 1 {
			return storage.WalletAuthLoginResult{}, storage.ErrWalletCapacityClosed
		}
		window := req.SignupWindow
		if window <= 0 {
			window = 24 * time.Hour
		}
		// All three caps are always checked; a limit <= 0 refuses (fails
		// closed), the same as on the GitHub rail. SignupLimit <= 0 alone
		// keeps the old "no per-IP signup limit" meaning for callers that set
		// none of the caps.
		if req.SignupLimit > 0 || req.SubnetLimit > 0 || req.GlobalLimit > 0 {
			caps := []storage.IssuanceCap{
				{Surface: storage.SignupSurfaceWalletGlobal, Key: "all", Limit: req.GlobalLimit},
				{Surface: storage.SignupSurfaceWallet, Key: nonEmpty(strings.TrimSpace(req.ClientIP), "unknown"), Limit: req.SignupLimit},
				{Surface: storage.SignupSurfaceWalletSubnet, Key: nonEmpty(strings.TrimSpace(req.SubnetKey), "unknown"), Limit: req.SubnetLimit},
			}
			if err := s.checkIssuanceCapsTx(ctx, tx, encodeTime(nowUTC.Add(-window)), caps); err != nil {
				return storage.WalletAuthLoginResult{}, err
			}
			if err := insertIssuanceCapsTx(ctx, tx, caps, nowUTC); err != nil {
				return storage.WalletAuthLoginResult{}, err
			}
		}

		created = true
		acct = storage.Account{
			AccountID:        req.AccountID,
			Status:           "active",
			QuotaClass:       "prepaid",
			ConcurrencyClass: "default",
			PrivacyRequired:  false,
			CreatedAt:        nowUTC,
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO accounts(account_id, status, quota_class, concurrency_class, privacy_required, created_at)
			VALUES(?, ?, ?, ?, 0, ?)`,
			acct.AccountID, acct.Status, acct.QuotaClass, acct.ConcurrencyClass, encodeTime(nowUTC)); err != nil {
			return storage.WalletAuthLoginResult{}, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO account_identities(account_id, provider, provider_user_id, email, created_at)
			VALUES(?, ?, ?, '', ?)`,
			acct.AccountID, req.Chain, req.WalletAddress, encodeTime(nowUTC)); err != nil {
			return storage.WalletAuthLoginResult{}, err
		}
		if req.SignupEvent.EventID != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO signup_events(event_id, account_id, client_ip, provider, created_at)
				VALUES(?, ?, ?, ?, ?)`,
				req.SignupEvent.EventID, acct.AccountID, req.SignupEvent.ClientIP, req.Chain, encodeTime(nowUTC)); err != nil {
				return storage.WalletAuthLoginResult{}, err
			}
		}
	default:
		return storage.WalletAuthLoginResult{}, err
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE wallet_auth_challenges
		SET consumed_at = ?
		WHERE nonce_hash = ? AND consumed_at = ''`,
		encodeTime(nowUTC), req.NonceHash)
	if err != nil {
		return storage.WalletAuthLoginResult{}, err
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return storage.WalletAuthLoginResult{}, err
	}
	if rowsAffected != 1 {
		return storage.WalletAuthLoginResult{}, storage.ErrWalletChallengeConsumed
	}

	keyOut := storage.APIKey{
		KeyID:         req.APIKey.KeyID,
		AccountID:     acct.AccountID,
		KeyHash:       req.APIKey.KeyHash,
		KeyHashPrefix: req.APIKey.KeyHashPrefix,
		Status:        "active",
		CreatedAt:     nowUTC,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO api_keys(key_id, account_id, key_hash, key_hash_prefix, status, created_at)
		VALUES(?, ?, ?, ?, ?, ?)`,
		keyOut.KeyID, keyOut.AccountID, keyOut.KeyHash, keyOut.KeyHashPrefix, keyOut.Status, encodeTime(nowUTC)); err != nil {
		return storage.WalletAuthLoginResult{}, err
	}
	if err := insertNewKeyAllowedModels(ctx, tx, keyOut.KeyID, nowUTC); err != nil {
		return storage.WalletAuthLoginResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return storage.WalletAuthLoginResult{}, err
	}
	return storage.WalletAuthLoginResult{
		Account: acct,
		APIKey:  keyOut,
		Created: created,
	}, nil
}

// PruneExpiredWalletAuthChallenges deletes wallet sign-in challenges whose retention window
// has elapsed (so consumed challenges also remain briefly for 5-minute IP rate-limit accounting).
func (s *Store) PruneExpiredWalletAuthChallenges(ctx context.Context, now time.Time) (int64, error) {
	nowUTC := now.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	cutoff := nowUTC.Add(-walletAuthPruneGrace)
	rows, err := s.db.QueryContext(ctx, `
		SELECT nonce_hash, expires_at
		FROM wallet_auth_challenges
		ORDER BY expires_at ASC
		LIMIT 1000`)
	if err != nil {
		return 0, err
	}
	var toDelete [][]byte
	for rows.Next() {
		var nh []byte
		var expStr string
		if scanErr := rows.Scan(&nh, &expStr); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		if !decodeTime(expStr).After(cutoff) {
			cp := make([]byte, len(nh))
			copy(cp, nh)
			toDelete = append(toDelete, cp)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(toDelete) == 0 {
		return 0, nil
	}

	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var deleted int64
	for _, nh := range toDelete {
		res, err := tx.ExecContext(ctx, `DELETE FROM wallet_auth_challenges WHERE nonce_hash = ?`, nh)
		if err != nil {
			return deleted, err
		}
		n, _ := res.RowsAffected()
		deleted += n
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

func readCapacityTierTx(ctx context.Context, tx *immediateTx) (int, error) {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT value FROM runtime_config WHERE key = 'capacity_tier'`).Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	var dto capacityTierDTO
	if json.Unmarshal([]byte(value), &dto) == nil {
		return dto.Tier, nil
	}
	var legacyTier int
	var legacySignals string
	if _, scanErr := fmt.Sscanf(value, `{"tier":%d,"signals":%q}`, &legacyTier, &legacySignals); scanErr == nil {
		return legacyTier, nil
	}
	return 0, fmt.Errorf("decode capacity_tier: invalid json %q", value)
}

const walletOnlyAccountPredicate = `
		  AND account_id NOT LIKE 'prepaid_%'
		  AND EXISTS (
			  SELECT 1 FROM account_identities i
			  WHERE i.account_id = accounts.account_id
			    AND i.provider IN ('evm', 'solana')
		  )
		  AND NOT EXISTS (
			  SELECT 1 FROM account_identities j
			  WHERE j.account_id = accounts.account_id
			    AND j.provider NOT IN ('evm', 'solana')
		  )`

const walletStripeDisputeRevokedExists = `EXISTS (
			  SELECT 1 FROM audit_events r
			  WHERE r.actor = accounts.account_id
			    AND r.event_type = 'wallet_free_tier_revoked'
			    AND r.payload_json LIKE '%"stripe_dispute%'
		  )`

const walletFreeTierUpgradePredicate = walletOnlyAccountPredicate + `
		  AND NOT ` + walletStripeDisputeRevokedExists

func insertAuditEventTx(ctx context.Context, tx *immediateTx, event storage.AuditEvent) error {
	if event.EventID == "" {
		return nil
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO audit_events(event_id, request_id, account_id, actor, event_type, payload_json, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		event.EventID, event.RequestID, event.AccountID, event.Actor, event.Type, event.Payload, encodeTime(event.CreatedAt))
	return err
}

// CanGrantWalletFreeTierWithCaps performs a read-only check of wallet-only
// eligibility, absence of prior Stripe dispute revocation, and cap headroom.
func (s *Store) CanGrantWalletFreeTierWithCaps(ctx context.Context, accountID string, windowStart time.Time, caps []storage.IssuanceCap) (bool, error) {
	if accountID == "" || strings.HasPrefix(accountID, "prepaid_") {
		return false, nil
	}
	var eligible int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM accounts
		WHERE account_id = ?
		  AND status = 'active'
		  AND quota_class = 'prepaid'`+walletFreeTierUpgradePredicate, accountID).Scan(&eligible)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	ws := encodeTime(windowStart.UTC())
	for _, c := range caps {
		if c.Key == "" || c.Limit <= 0 {
			return false, nil
		}
		var count int
		if err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM public_issuance_events
			WHERE surface = ? AND client_ip = ? AND created_at >= ?`,
			c.Surface, c.Key, ws).Scan(&count); err != nil {
			return false, err
		}
		if count >= c.Limit {
			return false, nil
		}
	}
	return true, nil
}

// UpgradeWalletPrepaidToDefault promotes a wallet-only acct_* account from
// quota_class='prepaid' to 'default' and atomically records audit if set.
func (s *Store) UpgradeWalletPrepaidToDefault(ctx context.Context, accountID string, audit storage.AuditEvent) (bool, error) {
	return s.UpgradeWalletPrepaidToDefaultWithCaps(ctx, accountID, time.Time{}, time.Time{}, nil, audit)
}

// UpgradeWalletPrepaidToDefaultWithCaps promotes a wallet-only acct_* account
// from quota_class='prepaid' to 'default' inside one IMMEDIATE transaction
// while enforcing caps, dispute revocation locks, and atomic audit logging.
func (s *Store) UpgradeWalletPrepaidToDefaultWithCaps(ctx context.Context, accountID string, windowStart, now time.Time, caps []storage.IssuanceCap, audit storage.AuditEvent) (bool, error) {
	if accountID == "" || strings.HasPrefix(accountID, "prepaid_") {
		return false, nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var eligible int
	err = tx.QueryRowContext(ctx, `
		SELECT 1 FROM accounts
		WHERE account_id = ?
		  AND status = 'active'
		  AND quota_class = 'prepaid'`+walletFreeTierUpgradePredicate, accountID).Scan(&eligible)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	if len(caps) > 0 {
		nowUTC := now.UTC()
		if nowUTC.IsZero() {
			nowUTC = time.Now().UTC()
		}
		if err := s.checkIssuanceCapsTx(ctx, tx, encodeTime(windowStart.UTC()), caps); err != nil {
			return false, err
		}
		if err := insertIssuanceCapsTx(ctx, tx, caps, nowUTC); err != nil {
			return false, err
		}
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE accounts
		SET quota_class = 'default'
		WHERE account_id = ? AND quota_class = 'prepaid'`, accountID)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if rows > 0 {
		if err := insertAuditEventTx(ctx, tx, audit); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return rows > 0, nil
}

// DowngradeWalletDefaultToPrepaid demotes a wallet-only acct_* account from
// quota_class='default' back to 'prepaid' and atomically records audit. When
// onlyIfDepositUnlocked is false (Stripe dispute/clawback revocation), it also
// records the permanent block audit once for already-prepaid wallet accounts.
func (s *Store) DowngradeWalletDefaultToPrepaid(ctx context.Context, accountID string, onlyIfDepositUnlocked bool, audit storage.AuditEvent) (bool, error) {
	if accountID == "" || strings.HasPrefix(accountID, "prepaid_") {
		return false, nil
	}
	query := `
		SELECT quota_class FROM accounts
		WHERE account_id = ?` + walletOnlyAccountPredicate
	if onlyIfDepositUnlocked {
		query += `
		  AND quota_class = 'default'
		  AND EXISTS (
			  SELECT 1 FROM audit_events e
			  WHERE e.actor = accounts.account_id
			    AND e.event_type = 'wallet_free_tier_unlocked'
			    AND e.payload_json LIKE '%"paid_deposit"%'
		  )
		  AND NOT EXISTS (
			  SELECT 1 FROM audit_events e
			  WHERE e.actor = accounts.account_id
			    AND e.event_type = 'wallet_free_tier_unlocked'
			    AND e.payload_json NOT LIKE '%"paid_deposit"%'
		  )`
	} else {
		query += `
		  AND (quota_class = 'default' OR NOT ` + walletStripeDisputeRevokedExists + `)`
	}

	var quotaClass string
	if err := s.db.QueryRowContext(ctx, query, accountID).Scan(&quotaClass); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if err := tx.QueryRowContext(ctx, query, accountID).Scan(&quotaClass); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	var rows int64
	if quotaClass == "default" {
		res, err := tx.ExecContext(ctx, `
			UPDATE accounts
			SET quota_class = 'prepaid'
			WHERE account_id = ? AND quota_class = 'default'`, accountID)
		if err != nil {
			return false, err
		}
		rows, err = res.RowsAffected()
		if err != nil {
			return false, err
		}
	}
	recordAudit := rows > 0 || (!onlyIfDepositUnlocked && audit.EventID != "")
	if recordAudit {
		if err := insertAuditEventTx(ctx, tx, audit); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return recordAudit, nil
}
