package sqlite

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// VerifiedAccountRequest describes an atomic lookup, verified-email link, or
// new-account creation for providers in the shared verified-email group
// (google, apple, email). GitHub is intentionally excluded and stays isolated.
type VerifiedAccountRequest struct {
	Provider       string
	ProviderUserID string
	Email          string
	LinkByEmail    bool
	AccountID      string
	SignupEventID  string
	ClientIP       string
	WindowStart    time.Time
	Caps           []storage.IssuanceCap
	Now            time.Time
}

// VerifiedAccountResult summarizes how ResolveOrCreateVerifiedAccount settled
// an authentication event.
type VerifiedAccountResult struct {
	Account        storage.Account
	IsNewAccount   bool
	LinkedExisting bool
}

func isApplePrivateRelayEmail(email string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	return strings.HasSuffix(e, "@privaterelay.appleid.com")
}

func isVerifiedLinkProvider(provider string) bool {
	switch provider {
	case "google", "apple", "email":
		return true
	default:
		return false
	}
}

// ResolveOrCreateVerifiedAccount atomically looks up (provider, provider_user_id),
// links uniquely by canonical verified email across (google, apple, email) when
// LinkByEmail is true and the address is not an Apple Private Relay address, or
// creates a new active default account against Caps and capacity_tier.
func (s *Store) ResolveOrCreateVerifiedAccount(ctx context.Context, req VerifiedAccountRequest) (VerifiedAccountResult, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	defer tx.Rollback()
	res, err := s.resolveOrCreateVerifiedAccountTx(ctx, tx, req)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return VerifiedAccountResult{}, err
	}
	return res, nil
}

// ResolveVerifiedAccountAndMintKey performs ResolveOrCreateVerifiedAccount and
// inserts the freshly generated API key in the same BEGIN IMMEDIATE transaction.
func (s *Store) ResolveVerifiedAccountAndMintKey(ctx context.Context, req VerifiedAccountRequest, key storage.APIKey) (VerifiedAccountResult, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	defer tx.Rollback()
	res, err := s.resolveOrCreateVerifiedAccountTx(ctx, tx, req)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	key.AccountID = res.Account.AccountID
	now := req.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := insertVerifiedAuthAPIKeyTx(ctx, tx, key, now); err != nil {
		return VerifiedAccountResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return VerifiedAccountResult{}, err
	}
	return res, nil
}

func insertVerifiedAuthAPIKeyTx(ctx context.Context, tx *immediateTx, key storage.APIKey, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO api_keys(key_id, account_id, key_hash, key_hash_prefix, status, created_at)
		VALUES(?, ?, ?, ?, ?, ?)`,
		key.KeyID, key.AccountID, key.KeyHash, key.KeyHashPrefix, "active", encodeTime(now)); err != nil {
		return err
	}
	return insertNewKeyAllowedModels(ctx, tx, key.KeyID, now)
}

func (s *Store) resolveOrCreateVerifiedAccountTx(ctx context.Context, tx *immediateTx, req VerifiedAccountRequest) (VerifiedAccountResult, error) {
	if !isVerifiedLinkProvider(req.Provider) {
		return VerifiedAccountResult{}, errors.New("verified auth: unsupported provider")
	}
	if strings.TrimSpace(req.ProviderUserID) == "" {
		return VerifiedAccountResult{}, errors.New("verified auth: empty provider_user_id")
	}
	now := req.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	email := strings.TrimSpace(req.Email)
	emailPrivate := isApplePrivateRelayEmail(email)

	// 1. Direct lookup by (provider, provider_user_id).
	var existing storage.Account
	var storedEmail, createdAt string
	var privacyRequired int
	err := tx.QueryRowContext(ctx, `
		SELECT a.account_id, a.status, a.quota_class, a.concurrency_class, a.privacy_required, a.created_at, i.email
		FROM account_identities i
		JOIN accounts a ON a.account_id = i.account_id
		WHERE i.provider = ? AND i.provider_user_id = ?`,
		req.Provider, req.ProviderUserID,
	).Scan(&existing.AccountID, &existing.Status, &existing.QuotaClass, &existing.ConcurrencyClass, &privacyRequired, &createdAt, &storedEmail)
	if err == nil {
		existing.PrivacyRequired = privacyRequired == 1
		existing.CreatedAt = decodeTime(createdAt)
		if existing.Status != "active" {
			return VerifiedAccountResult{}, storage.ErrAccountInactive
		}
		if strings.TrimSpace(storedEmail) == "" && email != "" && !emailPrivate {
			if _, err := tx.ExecContext(ctx, `
				UPDATE account_identities SET email = ?
				WHERE provider = ? AND provider_user_id = ? AND email = ''`,
				email, req.Provider, req.ProviderUserID); err != nil {
				return VerifiedAccountResult{}, err
			}
		}
		return VerifiedAccountResult{Account: existing}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return VerifiedAccountResult{}, err
	}

	// 2. Symmetric verified-email link across ('google', 'apple', 'email').
	if req.LinkByEmail && email != "" && !emailPrivate {
		canonical := storage.CanonicalEmail(email)
		matched := map[string]storage.Account{}
		for _, domain := range storage.DomainsForCanonicalEmail(canonical) {
			domain = strings.ToLower(strings.TrimSpace(domain))
			if domain == "" || strings.ContainsAny(domain, "%_\\") {
				continue
			}
			rows, err := tx.QueryContext(ctx, `
				SELECT a.account_id, a.status, a.quota_class, a.concurrency_class, a.privacy_required, a.created_at, i.email
				FROM account_identities i
				JOIN accounts a ON a.account_id = i.account_id
				WHERE i.provider IN ('google', 'apple', 'email')
				  AND i.provider <> ?
				  AND i.email <> ''
				  AND lower(i.email) LIKE ?
				  AND NOT EXISTS (
				      SELECT 1 FROM account_identities j
				      WHERE j.account_id = a.account_id AND j.provider = ?
				  )`, req.Provider, "%@"+domain, req.Provider)
			if err != nil {
				return VerifiedAccountResult{}, err
			}
			for rows.Next() {
				var acct storage.Account
				var rowEmail, rowCreated string
				var rowPrivacy int
				if err := rows.Scan(&acct.AccountID, &acct.Status, &acct.QuotaClass, &acct.ConcurrencyClass, &rowPrivacy, &rowCreated, &rowEmail); err != nil {
					rows.Close()
					return VerifiedAccountResult{}, err
				}
				if isApplePrivateRelayEmail(rowEmail) {
					continue
				}
				if storage.CanonicalEmail(rowEmail) != canonical {
					continue
				}
				acct.PrivacyRequired = rowPrivacy == 1
				acct.CreatedAt = decodeTime(rowCreated)
				matched[acct.AccountID] = acct
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return VerifiedAccountResult{}, err
			}
			rows.Close()
		}
		// Refuse ban evasion: if any matching account is inactive/blocked, fail closed.
		for _, acct := range matched {
			if acct.Status != "active" {
				return VerifiedAccountResult{}, storage.ErrAccountInactive
			}
		}
		if len(matched) > 1 {
			return VerifiedAccountResult{}, storage.ErrAccountLinkAmbiguous
		}
		if len(matched) == 1 {
			var target storage.Account
			for _, acct := range matched {
				target = acct
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO account_identities(account_id, provider, provider_user_id, email, created_at)
				VALUES(?, ?, ?, ?, ?)`,
				target.AccountID, req.Provider, req.ProviderUserID, email, encodeTime(now)); err != nil {
				return VerifiedAccountResult{}, err
			}
			return VerifiedAccountResult{Account: target, LinkedExisting: true}, nil
		}
	}

	// 3. Create a new active account after checking capacity and caps.
	tier, err := readCapacityTierTx(ctx, tx)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	if tier >= 1 {
		return VerifiedAccountResult{}, storage.ErrQuotaExceeded
	}
	if len(req.Caps) > 0 {
		if err := s.checkIssuanceCapsTx(ctx, tx, encodeTime(req.WindowStart.UTC()), req.Caps); err != nil {
			return VerifiedAccountResult{}, err
		}
	}
	acct := storage.Account{
		AccountID:        req.AccountID,
		Status:           "active",
		QuotaClass:       "default",
		ConcurrencyClass: "default",
		CreatedAt:        now,
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO accounts(account_id, status, quota_class, concurrency_class, privacy_required, created_at)
		VALUES(?, ?, ?, ?, ?, ?)`,
		acct.AccountID, acct.Status, acct.QuotaClass, acct.ConcurrencyClass, 0, encodeTime(now)); err != nil {
		return VerifiedAccountResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO account_identities(account_id, provider, provider_user_id, email, created_at)
		VALUES(?, ?, ?, ?, ?)`,
		acct.AccountID, req.Provider, req.ProviderUserID, email, encodeTime(now)); err != nil {
		return VerifiedAccountResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO signup_events(event_id, account_id, client_ip, provider, created_at)
		VALUES(?, ?, ?, ?, ?)`,
		req.SignupEventID, acct.AccountID, req.ClientIP, req.Provider, encodeTime(now)); err != nil {
		return VerifiedAccountResult{}, err
	}
	if len(req.Caps) > 0 {
		if err := insertIssuanceCapsTx(ctx, tx, req.Caps, now); err != nil {
			return VerifiedAccountResult{}, err
		}
	}
	return VerifiedAccountResult{Account: acct, IsNewAccount: true}, nil
}

// StoreEmailAuthCode checks start rate limits, consumes any previous live OTP
// challenges for the same canonical email, and stores the new code atomically.
func (s *Store) StoreEmailAuthCode(ctx context.Context, code storage.EmailAuthCode, windowStart time.Time, caps []storage.IssuanceCap) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := code.CreatedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if len(caps) > 0 {
		if err := s.checkIssuanceCapsTx(ctx, tx, encodeTime(windowStart.UTC()), caps); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE email_auth_codes
		SET consumed_at = ?
		WHERE canonical_email = ? AND consumed_at = ''`,
		encodeTime(now), code.CanonicalEmail); err != nil {
		return err
	}
	maxAttempts := code.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO email_auth_codes(code_id, canonical_email, email, code_hash, client_ip, attempts, max_attempts, created_at, expires_at, consumed_at)
		VALUES(?, ?, ?, ?, ?, 0, ?, ?, ?, '')`,
		code.CodeID, code.CanonicalEmail, code.Email, code.CodeHash, code.ClientIP, maxAttempts, encodeTime(now), encodeTime(code.ExpiresAt.UTC())); err != nil {
		return err
	}
	if len(caps) > 0 {
		if err := insertIssuanceCapsTx(ctx, tx, caps, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EmailOTPVerifyRequest holds parameters for atomic OTP verification,
// verified-email account resolution/linking, and API key minting.
type EmailOTPVerifyRequest struct {
	CodeID         string
	CanonicalEmail string
	CodeHash       []byte
	VerifyCaps     []storage.IssuanceCap
	AccountReq     VerifiedAccountRequest
	APIKey         storage.APIKey
}

// VerifyAndConsumeEmailAuthCode validates a 6-digit OTP challenge inside one
// BEGIN IMMEDIATE transaction. Failed code comparisons persist their incremented
// attempt count before returning ErrEmailCodeInvalid or ErrEmailCodeLocked.
func (s *Store) VerifyAndConsumeEmailAuthCode(ctx context.Context, req EmailOTPVerifyRequest) (VerifiedAccountResult, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	defer tx.Rollback()
	now := req.AccountReq.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if len(req.VerifyCaps) > 0 {
		if err := s.checkIssuanceCapsTx(ctx, tx, encodeTime(now.Add(-time.Hour)), req.VerifyCaps); err != nil {
			return VerifiedAccountResult{}, err
		}
		if err := insertIssuanceCapsTx(ctx, tx, req.VerifyCaps, now); err != nil {
			return VerifiedAccountResult{}, err
		}
	}
	var storedEmail, storedCanonical, expiresAt, consumedAt string
	var storedHash []byte
	var attempts, maxAttempts int
	err = tx.QueryRowContext(ctx, `
		SELECT canonical_email, email, code_hash, attempts, max_attempts, expires_at, consumed_at
		FROM email_auth_codes
		WHERE code_id = ?`, req.CodeID,
	).Scan(&storedCanonical, &storedEmail, &storedHash, &attempts, &maxAttempts, &expiresAt, &consumedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return VerifiedAccountResult{}, storage.ErrEmailCodeInvalid
	}
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	if storedCanonical != req.CanonicalEmail || consumedAt != "" {
		return VerifiedAccountResult{}, storage.ErrEmailCodeInvalid
	}
	exp := decodeTime(expiresAt)
	if exp.IsZero() || !exp.After(now) {
		return VerifiedAccountResult{}, storage.ErrEmailCodeExpired
	}
	if attempts >= maxAttempts {
		return VerifiedAccountResult{}, storage.ErrEmailCodeLocked
	}
	if !hmac.Equal(storedHash, req.CodeHash) {
		nextAttempts := attempts + 1
		if _, err := tx.ExecContext(ctx, `
			UPDATE email_auth_codes SET attempts = ? WHERE code_id = ?`, nextAttempts, req.CodeID); err != nil {
			return VerifiedAccountResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return VerifiedAccountResult{}, err
		}
		if nextAttempts >= maxAttempts {
			return VerifiedAccountResult{}, storage.ErrEmailCodeLocked
		}
		return VerifiedAccountResult{}, storage.ErrEmailCodeInvalid
	}
	// Mark consumed before resolving the account so the code is strictly single-use.
	if _, err := tx.ExecContext(ctx, `
		UPDATE email_auth_codes SET consumed_at = ? WHERE code_id = ? AND consumed_at = ''`,
		encodeTime(now), req.CodeID); err != nil {
		return VerifiedAccountResult{}, err
	}
	acctReq := req.AccountReq
	acctReq.Provider = "email"
	acctReq.ProviderUserID = storedCanonical
	acctReq.Email = storedEmail
	acctReq.LinkByEmail = true
	acctReq.Now = now
	res, err := s.resolveOrCreateVerifiedAccountTx(ctx, tx, acctReq)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	key := req.APIKey
	key.AccountID = res.Account.AccountID
	if err := insertVerifiedAuthAPIKeyTx(ctx, tx, key, now); err != nil {
		return VerifiedAccountResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return VerifiedAccountResult{}, err
	}
	return res, nil
}

// ConsumeAppleTokenHash records sha256(identity_token) until token expiry so a
// captured Apple identity token cannot be replayed against /v1/auth/apple/exchange.
func (s *Store) ConsumeAppleTokenHash(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) error {
	if len(tokenHash) == 0 {
		return errors.New("apple token hash required")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM apple_auth_nonces WHERE expires_at <= ?`, encodeTime(now.UTC())); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO apple_auth_nonces(token_hash, expires_at) VALUES(?, ?)`,
		tokenHash, encodeTime(expiresAt.UTC())); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(strings.ToLower(err.Error()), "primary key") {
			return storage.ErrAppleTokenReused
		}
		return err
	}
	return tx.Commit()
}
