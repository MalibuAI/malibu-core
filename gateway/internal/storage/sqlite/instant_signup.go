package sqlite

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// CreateInstantSignupAccount is the SPEC-006-R031 write. In one BEGIN IMMEDIATE
// transaction it refuses with storage.ErrEmailAccountExists when any identity
// of any provider carries an address whose storage.CanonicalEmail equals the
// canonical form (identity.ProviderUserID), or the instant identity exists, and otherwise inserts the account, its identity, the
// signup event and the first API key together. Serializing the existence check
// with the inserts means two concurrent requests for one email cannot both get
// a key, and a crash cannot leave an account without its key or a key without
// its account.
func (s *Store) CreateInstantSignupAccount(ctx context.Context, account storage.Account, identity storage.AccountIdentity, event storage.SignupEvent, key storage.APIKey) error {
	if account.AccountID == "" || identity.AccountID != account.AccountID || key.AccountID != account.AccountID || event.AccountID != account.AccountID {
		return errors.New("instant signup: account ids must match")
	}
	if identity.Provider == "" || identity.ProviderUserID == "" || identity.Email == "" {
		return errors.New("instant signup: identity is incomplete")
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	exists, err := emailIdentityExistsTx(ctx, tx, identity)
	if err != nil {
		return err
	}
	if exists {
		return storage.ErrEmailAccountExists
	}

	now := account.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	privacyRequired := 0
	if account.PrivacyRequired {
		privacyRequired = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO accounts(account_id, status, quota_class, concurrency_class, privacy_required, created_at)
		VALUES(?, ?, ?, ?, ?, ?)`,
		account.AccountID, nonEmpty(account.Status, "active"), nonEmpty(account.QuotaClass, "default"),
		nonEmpty(account.ConcurrencyClass, "default"), privacyRequired, encodeTime(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO account_identities(provider, provider_user_id, account_id, email, created_at)
		VALUES(?, ?, ?, ?, ?)`,
		identity.Provider, identity.ProviderUserID, identity.AccountID, identity.Email, encodeTime(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO signup_events(event_id, account_id, client_ip, provider, created_at)
		VALUES(?, ?, ?, ?, ?)`,
		event.EventID, event.AccountID, event.ClientIP, event.Provider, encodeTime(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO api_keys(key_id, account_id, key_hash, key_hash_prefix, status, created_at)
		VALUES(?, ?, ?, ?, ?, ?)`,
		key.KeyID, key.AccountID, key.KeyHash, key.KeyHashPrefix, "active", encodeTime(now)); err != nil {
		return err
	}
	if err := insertNewKeyAllowedModels(ctx, tx, key.KeyID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// emailIdentityExistsTx compares canonical forms in Go. It reads only the
// stored addresses in the candidate domains (storage.DomainsForCanonicalEmail:
// both Gmail domains for a gmail.com canonical form), which the per-IP, per-subnet and
// per-email caps keep to a handful of calls per client per day.
func emailIdentityExistsTx(ctx context.Context, tx *immediateTx, identity storage.AccountIdentity) (bool, error) {
	var instant int
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM account_identities WHERE provider = ? AND provider_user_id = ?)`,
		identity.Provider, identity.ProviderUserID).Scan(&instant); err != nil {
		return false, err
	}
	if instant != 0 {
		return true, nil
	}
	want := storage.CanonicalEmail(identity.ProviderUserID)
	for _, domain := range storage.DomainsForCanonicalEmail(want) {
		domain = strings.ToLower(strings.TrimSpace(domain))
		if domain == "" || strings.ContainsAny(domain, "%_\\") {
			continue
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT email FROM account_identities
			WHERE email LIKE ?`, "%@"+domain)
		if err != nil {
			return false, err
		}
		found := false
		for rows.Next() {
			var email string
			if err := rows.Scan(&email); err != nil {
				rows.Close()
				return false, err
			}
			if storage.CanonicalEmail(email) == want {
				found = true
				break
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return false, err
		}
		rows.Close()
		if found {
			return true, nil
		}
	}
	return false, nil
}
