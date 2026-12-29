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
// (google, apple, email, and github with verified deliverable email).
type VerifiedAccountRequest struct {
	Provider          string
	ProviderUserID    string
	Email             string
	ProviderCreatedAt *time.Time
	LinkByEmail       bool
	AccountID         string
	SignupEventID     string
	ClientIP          string
	WindowStart       time.Time
	Caps              []storage.IssuanceCap
	Now               time.Time
	// Optional single-use Apple identity token hash to consume in the same
	// transaction as account resolution and key minting.
	TokenHash      []byte
	TokenExpiresAt time.Time
}

// VerifiedAccountResult summarizes how ResolveOrCreateVerifiedAccount settled
// an authentication event.
type VerifiedAccountResult struct {
	Account        storage.Account
	IsNewAccount   bool
	LinkedExisting bool
	Email          string
}

func primaryAccountEmailTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, accountID string) (string, error) {
	var email string
	err := q.QueryRowContext(ctx, `
		SELECT email FROM account_identities
		WHERE account_id = ?
		  AND trim(email) <> ''
		  AND lower(trim(email)) NOT LIKE '%@users.noreply.github.com'
		ORDER BY CASE provider
			WHEN 'google' THEN 1
			WHEN 'email' THEN 2
			WHEN 'apple' THEN 3
			WHEN 'github' THEN 4
			ELSE 5
		END, julianday(created_at) ASC, provider_user_id ASC
		LIMIT 1`, accountID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(email), nil
}

// PrimaryAccountEmail returns the account's preferred non-noreply email address
// (google > email > apple > github, oldest first), or "" if none is stored.
func (s *Store) PrimaryAccountEmail(ctx context.Context, accountID string) (string, error) {
	return primaryAccountEmailTx(ctx, s.db, accountID)
}

func isApplePrivateRelayEmail(email string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndexByte(e, '@')
	if at < 0 {
		return false
	}
	domain := strings.TrimRight(e[at+1:], ".")
	return domain == "privaterelay.appleid.com" || strings.HasSuffix(domain, ".privaterelay.appleid.com")
}

func isVerifiedLinkProvider(provider string) bool {
	switch provider {
	case "google", "apple", "email", "github":
		return true
	default:
		return false
	}
}

func consumeAppleTokenHashTx(ctx context.Context, tx *immediateTx, tokenHash []byte, expiresAt, now time.Time) error {
	if len(tokenHash) == 0 {
		return errors.New("apple token hash required")
	}
	exp := expiresAt.UTC().Truncate(time.Second)
	cur := now.UTC().Truncate(time.Second)
	if exp.IsZero() || !exp.After(cur) {
		return errors.New("apple token expiry must be in the future")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM apple_auth_nonces WHERE expires_at <= ?`, encodeTime(cur)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO apple_auth_nonces(token_hash, expires_at) VALUES(?, ?)`,
		tokenHash, encodeTime(exp)); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(strings.ToLower(err.Error()), "primary key") {
			return storage.ErrAppleTokenReused
		}
		return err
	}
	return nil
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

// ResolveVerifiedAccountAndMintKey optionally consumes an Apple token hash,
// resolves/links/creates the verified account, and inserts the freshly
// generated API key in the same BEGIN IMMEDIATE transaction.
func (s *Store) ResolveVerifiedAccountAndMintKey(ctx context.Context, req VerifiedAccountRequest, key storage.APIKey) (VerifiedAccountResult, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	defer tx.Rollback()
	now := req.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	req.Now = now
	if len(req.TokenHash) > 0 {
		if err := consumeAppleTokenHashTx(ctx, tx, req.TokenHash, req.TokenExpiresAt, now); err != nil {
			return VerifiedAccountResult{}, err
		}
	}
	res, err := s.resolveOrCreateVerifiedAccountTx(ctx, tx, req)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	key.AccountID = res.Account.AccountID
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
			emailVerified := 0
			if req.Provider == "github" {
				emailVerified = 1
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE account_identities SET email = ?, provider_email_verified = CASE WHEN ? = 1 THEN 1 ELSE provider_email_verified END
				WHERE provider = ? AND provider_user_id = ? AND email = ''`,
				email, emailVerified, req.Provider, req.ProviderUserID); err != nil {
				return VerifiedAccountResult{}, err
			}
		} else if req.Provider == "github" && email != "" && !emailPrivate &&
			storage.CanonicalEmail(storedEmail) == storage.CanonicalEmail(email) {
			if _, err := tx.ExecContext(ctx, `
				UPDATE account_identities SET provider_email_verified = 1
				WHERE provider = 'github' AND provider_user_id = ? AND provider_email_verified = 0`,
				req.ProviderUserID); err != nil {
				return VerifiedAccountResult{}, err
			}
		}
		resEmail := strings.TrimSpace(storedEmail)
		if resEmail == "" {
			resEmail = email
		}
		if resEmail == "" {
			resEmail, err = primaryAccountEmailTx(ctx, tx, existing.AccountID)
			if err != nil {
				return VerifiedAccountResult{}, err
			}
		}
		return VerifiedAccountResult{Account: existing, Email: resEmail}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return VerifiedAccountResult{}, err
	}

	// 2. Symmetric verified-email link across ('google', 'apple', 'email', 'github').
	// Scan ALL matching accounts in those providers (including accounts
	// that already hold req.Provider) so a suspended/blocked account can never
	// be bypassed by signing in with another identity sharing the same email.
	if req.LinkByEmail && email != "" && !emailPrivate {
		canonical := storage.CanonicalEmail(email)
		if canonical != "" && !strings.HasPrefix(canonical, "@") {
			matched := map[string]storage.Account{}
			hasSameProvider := map[string]bool{}
			for _, domain := range storage.DomainsForCanonicalEmail(canonical) {
				domain = strings.ToLower(strings.TrimSpace(domain))
				if domain == "" || strings.ContainsAny(domain, "%_\\") {
					continue
				}
				rows, err := tx.QueryContext(ctx, `
					SELECT a.account_id, a.status, a.quota_class, a.concurrency_class, a.privacy_required, a.created_at, i.provider, i.email
					FROM account_identities i
					JOIN accounts a ON a.account_id = i.account_id
					WHERE (i.provider IN ('google', 'apple', 'email') OR (i.provider = 'github' AND i.provider_email_verified = 1))
					  AND i.email <> ''
					  AND lower(i.email) LIKE ?`, "%@"+domain)
				if err != nil {
					return VerifiedAccountResult{}, err
				}
				for rows.Next() {
					var acct storage.Account
					var rowProvider, rowEmail, rowCreated string
					var rowPrivacy int
					if err := rows.Scan(&acct.AccountID, &acct.Status, &acct.QuotaClass, &acct.ConcurrencyClass, &rowPrivacy, &rowCreated, &rowProvider, &rowEmail); err != nil {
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
					if rowProvider == req.Provider {
						hasSameProvider[acct.AccountID] = true
					}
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
			// Only link cross-provider: never attach a second distinct sub of
			// the same provider onto an existing active account.
			var candidates []storage.Account
			for id, acct := range matched {
				if !hasSameProvider[id] {
					candidates = append(candidates, acct)
				}
			}
			if len(candidates) > 1 {
				return VerifiedAccountResult{}, storage.ErrAccountLinkAmbiguous
			}
			if len(candidates) == 1 {
				target := candidates[0]
				var providerCreated any
				if req.ProviderCreatedAt != nil && !req.ProviderCreatedAt.IsZero() {
					providerCreated = encodeTime(req.ProviderCreatedAt.UTC())
				}
				emailVerified := 0
				if req.Provider == "github" && email != "" && !emailPrivate {
					emailVerified = 1
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO account_identities(account_id, provider, provider_user_id, email, provider_created_at_utc, provider_email_verified, created_at)
					VALUES(?, ?, ?, ?, ?, ?, ?)`,
					target.AccountID, req.Provider, req.ProviderUserID, email, providerCreated, emailVerified, encodeTime(now)); err != nil {
					return VerifiedAccountResult{}, err
				}
				return VerifiedAccountResult{Account: target, LinkedExisting: true, Email: email}, nil
			}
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
	var providerCreated any
	if req.ProviderCreatedAt != nil && !req.ProviderCreatedAt.IsZero() {
		providerCreated = encodeTime(req.ProviderCreatedAt.UTC())
	}
	emailVerified := 0
	if req.Provider == "github" && email != "" && !emailPrivate {
		emailVerified = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO account_identities(account_id, provider, provider_user_id, email, provider_created_at_utc, provider_email_verified, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		acct.AccountID, req.Provider, req.ProviderUserID, email, providerCreated, emailVerified, encodeTime(now)); err != nil {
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
	return VerifiedAccountResult{Account: acct, IsNewAccount: true, Email: email}, nil
}

// StoreEmailAuthCode prunes expired codes, checks start rate limits, and
// inserts the new OTP challenge atomically without invalidating the user's
// previous live code (ConsumePriorEmailAuthCodes runs after delivery succeeds).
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
	if _, err := tx.ExecContext(ctx, `DELETE FROM email_auth_codes WHERE expires_at <= ?`, encodeTime(now)); err != nil {
		return err
	}
	if len(caps) > 0 {
		if err := s.checkIssuanceCapsTx(ctx, tx, encodeTime(windowStart.UTC()), caps); err != nil {
			return err
		}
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

// ConsumePriorEmailAuthCodes invalidates older unconsumed codes for canonicalEmail
// once the replacement email has been delivered successfully.
func (s *Store) ConsumePriorEmailAuthCodes(ctx context.Context, canonicalEmail, keepCodeID string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE email_auth_codes
		SET consumed_at = ?
		WHERE canonical_email = ?
		  AND code_id <> ?
		  AND consumed_at = ''
		  AND EXISTS (
		      SELECT 1 FROM email_auth_codes k
		      WHERE k.code_id = ? AND k.consumed_at = '' AND email_auth_codes.rowid < k.rowid
		  )`,
		encodeTime(now.UTC()), canonicalEmail, keepCodeID, keepCodeID)
	return err
}

// DiscardEmailAuthCode removes an undelivered OTP challenge after a send failure.
func (s *Store) DiscardEmailAuthCode(ctx context.Context, codeID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM email_auth_codes WHERE code_id = ? AND consumed_at = ''`, codeID)
	return err
}

// PruneExpiredEmailAuthCodes deletes expired email OTP rows.
func (s *Store) PruneExpiredEmailAuthCodes(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM email_auth_codes WHERE expires_at <= ?`, encodeTime(now.UTC()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneExpiredAppleAuthNonces deletes expired Apple token replay rows.
func (s *Store) PruneExpiredAppleAuthNonces(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM apple_auth_nonces WHERE expires_at <= ?`, encodeTime(now.UTC().Truncate(time.Second)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EmailOTPVerifyRequest holds parameters for atomic OTP verification,
// verified-email account resolution/linking, and API key minting.
// Callers must reserve email_otp_verify_ip rate limits separately before
// invoking this method so invalid/expired/locked probes still consume caps.
type EmailOTPVerifyRequest struct {
	CodeID         string
	CanonicalEmail string
	CodeHash       []byte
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
	storedEmail, err := consumeEmailCodeTx(ctx, tx, req.CodeID, req.CanonicalEmail, req.CodeHash, now)
	if err != nil {
		return VerifiedAccountResult{}, err
	}
	acctReq := req.AccountReq
	acctReq.Provider = "email"
	acctReq.ProviderUserID = req.CanonicalEmail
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

// ConsumeAppleTokenHash records sha256(header.payload) until token expiry so a
// captured Apple identity token cannot be replayed against /v1/auth/apple/exchange.
func (s *Store) ConsumeAppleTokenHash(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := consumeAppleTokenHashTx(ctx, tx, tokenHash, expiresAt, now); err != nil {
		return err
	}
	return tx.Commit()
}

// consumeEmailCodeTx spends a live code and returns the address it was sent
// to. For a wrong code it commits the counted attempt, so the caller must stop
// on any error.
func consumeEmailCodeTx(ctx context.Context, tx *immediateTx, codeID, canonicalEmail string, codeHash []byte, now time.Time) (string, error) {
	var storedEmail, storedCanonical, expiresAt, consumedAt string
	var storedHash []byte
	var attempts, maxAttempts int
	err := tx.QueryRowContext(ctx, `
		SELECT canonical_email, email, code_hash, attempts, max_attempts, expires_at, consumed_at
		FROM email_auth_codes
		WHERE code_id = ?`, codeID,
	).Scan(&storedCanonical, &storedEmail, &storedHash, &attempts, &maxAttempts, &expiresAt, &consumedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", storage.ErrEmailCodeInvalid
	}
	if err != nil {
		return "", err
	}
	if storedCanonical != canonicalEmail || consumedAt != "" {
		return "", storage.ErrEmailCodeInvalid
	}
	exp := decodeTime(expiresAt)
	if exp.IsZero() || !exp.After(now) {
		return "", storage.ErrEmailCodeExpired
	}
	if attempts >= maxAttempts {
		return "", storage.ErrEmailCodeLocked
	}
	if !hmac.Equal(storedHash, codeHash) {
		nextAttempts := attempts + 1
		if _, err := tx.ExecContext(ctx, `
			UPDATE email_auth_codes SET attempts = ? WHERE code_id = ?`, nextAttempts, codeID); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		if nextAttempts >= maxAttempts {
			return "", storage.ErrEmailCodeLocked
		}
		return "", storage.ErrEmailCodeInvalid
	}
	// Mark consumed before anything else so the code is strictly single-use.
	if _, err := tx.ExecContext(ctx, `
		UPDATE email_auth_codes SET consumed_at = ? WHERE code_id = ? AND consumed_at = ''`,
		encodeTime(now), codeID); err != nil {
		return "", err
	}
	return storedEmail, nil
}
