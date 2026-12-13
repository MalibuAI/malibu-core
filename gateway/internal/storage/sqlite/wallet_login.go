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
	// Wallet-only accounts start in quota_class='prepaid' (0 daily free tokens;
	// funded balances or non-wallet identities such as GitHub retain default).
	if _, err := s.db.ExecContext(ctx, `
		UPDATE accounts
		SET quota_class = 'prepaid'
		WHERE quota_class = 'default'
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
		  )`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE accounts
		SET quota_class = 'default'
		WHERE quota_class = 'prepaid'
		  AND account_id NOT LIKE 'prepaid_%'
		  AND EXISTS (
			  SELECT 1 FROM account_identities ai
			  WHERE ai.account_id = accounts.account_id
			    AND ai.provider NOT IN ('evm', 'solana')
		  )`)
	return err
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
// (wallet-only accounts start in quota_class = 'prepaid' with zero daily free quota, while accounts
// linked to a non-wallet identity preserve 'default'), and issues an API key.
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
		if strings.EqualFold(acct.QuotaClass, "default") || (!strings.HasPrefix(acct.AccountID, "prepaid_") && strings.EqualFold(acct.QuotaClass, "prepaid")) {
			var hasNonWalletIdentity int
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM account_identities
					WHERE account_id = ? AND provider NOT IN ('evm', 'solana')
				)`, acct.AccountID).Scan(&hasNonWalletIdentity); err != nil {
				return storage.WalletAuthLoginResult{}, err
			}
			switch {
			case hasNonWalletIdentity == 0 && strings.EqualFold(acct.QuotaClass, "default"):
				if _, err := tx.ExecContext(ctx, `UPDATE accounts SET quota_class = 'prepaid' WHERE account_id = ?`, acct.AccountID); err != nil {
					return storage.WalletAuthLoginResult{}, err
				}
				acct.QuotaClass = "prepaid"
			case hasNonWalletIdentity == 1 && !strings.HasPrefix(acct.AccountID, "prepaid_") && strings.EqualFold(acct.QuotaClass, "prepaid"):
				if _, err := tx.ExecContext(ctx, `UPDATE accounts SET quota_class = 'default' WHERE account_id = ?`, acct.AccountID); err != nil {
					return storage.WalletAuthLoginResult{}, err
				}
				acct.QuotaClass = "default"
			}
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
