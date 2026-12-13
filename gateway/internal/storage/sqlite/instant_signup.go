package sqlite

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// CreateInstantSignupAccount is the SPEC-006-R031 write without caps; see
// CreateInstantSignupAccountReserved.
func (s *Store) CreateInstantSignupAccount(ctx context.Context, account storage.Account, identity storage.AccountIdentity, event storage.SignupEvent, key storage.APIKey) error {
	return s.CreateInstantSignupAccountReserved(ctx, nil, account, identity, event, key)
}

// CreateInstantSignupAccountReserved is the SPEC-006-R031 write. In one BEGIN
// IMMEDIATE transaction it checks the caps in res (global first, then per-IP,
// per-subnet, per-email), then refuses with storage.ErrEmailAccountExists when
// any identity of any provider carries an address whose storage.CanonicalEmail
// equals the canonical form (identity.ProviderUserID), or the instant identity
// exists, and otherwise inserts the account, its identity, the signup event,
// the first API key and one reservation row per cap together.
//
// A refused attempt writes no per-IP, per-subnet or global row, so floods that
// hit a cap never spend the slots of real users behind the same address. The
// one exception is an existing email: it spends that email's slot and one
// per-IP probe slot (instant_signup_probe), so existence answers stay bounded
// per client without touching creation slots. Past res.ProbeLimit the answer
// is a cap error instead of ErrEmailAccountExists.
//
// Serializing the checks with the inserts means two concurrent requests for
// one email cannot both get a key, two requests cannot both take the last
// slot, and a crash cannot leave an account without its key or a key without
// its account.
func (s *Store) CreateInstantSignupAccountReserved(ctx context.Context, res *storage.InstantSignupReservation, account storage.Account, identity storage.AccountIdentity, event storage.SignupEvent, key storage.APIKey) error {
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

	type capCheck struct {
		surface, key string
		limit        int
	}
	var caps []capCheck
	windowStart := ""
	if res != nil {
		windowStart = encodeTime(res.WindowStart.UTC())
		caps = []capCheck{
			{storage.SignupSurfaceInstantGlobal, "all", res.GlobalLimit},
			{storage.SignupSurfaceInstant, res.IPKey, res.IPLimit},
			{storage.SignupSurfaceInstantSubnet, res.SubnetKey, res.SubnetLimit},
			{storage.SignupSurfaceInstantEmail, res.EmailKey, res.EmailLimit},
		}
		for _, c := range caps {
			if c.key == "" {
				return errors.New("instant signup: reservation key is empty")
			}
			n, err := s.issuanceCountTx(ctx, tx, c.surface, c.key, windowStart)
			if err != nil {
				return err
			}
			if c.limit <= 0 || n >= c.limit {
				return &storage.InstantSignupCapError{Surface: c.surface}
			}
		}
	}

	exists, err := emailIdentityExistsTx(ctx, tx, identity)
	if err != nil {
		return err
	}
	if exists {
		if res == nil {
			return storage.ErrEmailAccountExists
		}
		n, err := s.issuanceCountTx(ctx, tx, storage.SignupSurfaceInstantProbe, res.IPKey, windowStart)
		if err != nil {
			return err
		}
		if res.ProbeLimit <= 0 || n >= res.ProbeLimit {
			return &storage.InstantSignupCapError{Surface: storage.SignupSurfaceInstantProbe}
		}
		probeAt := account.CreatedAt
		if probeAt.IsZero() {
			probeAt = time.Now().UTC()
		}
		for _, c := range []capCheck{{storage.SignupSurfaceInstantEmail, res.EmailKey, 0}, {storage.SignupSurfaceInstantProbe, res.IPKey, 0}} {
			if err := insertIssuanceTx(ctx, tx, c.surface, c.key, probeAt); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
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
	for _, c := range caps {
		if err := insertIssuanceTx(ctx, tx, c.surface, c.key, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// issuanceCountTx prunes the surface's rows older than windowStart and returns
// how many rows key holds inside the window, legacy signup_events included.
func (s *Store) issuanceCountTx(ctx context.Context, tx *immediateTx, surface, key, windowStart string) (int, error) {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM public_issuance_events
		WHERE surface = ? AND created_at < ?`, surface, windowStart); err != nil {
		return 0, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM public_issuance_events
		WHERE surface = ? AND client_ip = ? AND created_at >= ?`,
		surface, key, windowStart).Scan(&count); err != nil {
		return 0, err
	}
	legacy, err := s.legacyPublicIssuanceCountTx(ctx, tx, surface, key, windowStart)
	if err != nil {
		return 0, err
	}
	return count + legacy, nil
}

func insertIssuanceTx(ctx context.Context, tx *immediateTx, surface, key string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO public_issuance_events(surface, client_ip, created_at)
		VALUES(?, ?, ?)`, surface, key, encodeTime(at.UTC()))
	return err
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

// SignupMetrics returns aggregate signup counts for GET /admin/signup-metrics:
// accounts created per provider over the last hour and day, and live 24h
// reservation rows per signup surface. It selects no IP, email or account id.
func (s *Store) SignupMetrics(ctx context.Context, now time.Time) (storage.SignupMetrics, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	out := storage.SignupMetrics{
		CreatedByProvider1h:  map[string]int{},
		CreatedByProvider24h: map[string]int{},
		ActiveBySurface:      map[string]int{},
	}
	byProvider := func(since time.Time, dst map[string]int) error {
		rows, err := s.db.QueryContext(ctx, `
			SELECT provider, COUNT(*) FROM signup_events
			WHERE created_at >= ? GROUP BY provider`, encodeTime(since.UTC()))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var provider string
			var n int
			if err := rows.Scan(&provider, &n); err != nil {
				return err
			}
			dst[provider] = n
		}
		return rows.Err()
	}
	if err := byProvider(now.Add(-time.Hour), out.CreatedByProvider1h); err != nil {
		return storage.SignupMetrics{}, err
	}
	if err := byProvider(now.Add(-24*time.Hour), out.CreatedByProvider24h); err != nil {
		return storage.SignupMetrics{}, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT surface, COUNT(*) FROM public_issuance_events
		WHERE created_at >= ? AND surface IN (?, ?, ?, ?, ?, ?, ?, ?)
		GROUP BY surface`, encodeTime(now.Add(-24*time.Hour).UTC()),
		storage.SignupSurfaceShared, storage.SignupSurfaceGitHub, storage.SignupSurfaceWallet,
		storage.SignupSurfaceInstant, storage.SignupSurfaceInstantProbe, storage.SignupSurfaceInstantGlobal,
		storage.SignupSurfaceInstantSubnet, storage.SignupSurfaceInstantEmail)
	if err != nil {
		return storage.SignupMetrics{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var surface string
		var n int
		if err := rows.Scan(&surface, &n); err != nil {
			return storage.SignupMetrics{}, err
		}
		out.ActiveBySurface[surface] = n
	}
	return out, rows.Err()
}
