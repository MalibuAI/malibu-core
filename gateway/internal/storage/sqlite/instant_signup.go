package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

const instantSignupPrepaidMigrationKey = "migration.instant_signup_prepaid_quota.v1"

// ensureInstantSignupPrepaidBackfill runs once to move pre-migration
// instant-signup accounts from quota_class='default' to 'prepaid', preserving
// dual-identity accounts and any subsequent operator overrides.
func (s *Store) ensureInstantSignupPrepaidBackfill(ctx context.Context) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var applied string
	err = tx.QueryRowContext(ctx, `SELECT value FROM runtime_config WHERE key = ?`, instantSignupPrepaidMigrationKey).Scan(&applied)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Bare acct_inst_* rows (even without an identity row) are intentionally
	// migrated because acct_inst_ is reserved for SPEC-006-R031 instant signup;
	// substr avoids SQLite LIKE '_' wildcards and ASCII case-insensitivity.
	if _, err := tx.ExecContext(ctx, `
		UPDATE accounts
		SET quota_class = 'prepaid'
		WHERE LOWER(quota_class) = 'default'
		  AND (
		    substr(account_id, 1, 10) = 'acct_inst_'
		    OR EXISTS (
		      SELECT 1 FROM account_identities i
		      WHERE i.account_id = accounts.account_id AND i.provider = 'instant_email'
		    )
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM account_identities j
		    WHERE j.account_id = accounts.account_id AND j.provider <> 'instant_email'
		  )`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_config(key, value, updated_at) VALUES(?, 'done', ?)`, instantSignupPrepaidMigrationKey, encodeTime(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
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
// slot each in the per-IP, per-subnet and global probe buckets
// (instant_signup_probe*), so existence answers stay bounded without touching
// creation slots. Past a probe cap the answer is a cap error instead of
// ErrEmailAccountExists.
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

	if res == nil {
		return errors.New("instant signup: reservation is required")
	}
	// Re-read the capacity stop under the write lock: the handler's earlier
	// read is only a fast path.
	tier, err := readCapacityTierTx(ctx, tx)
	if err != nil {
		return err
	}
	if tier >= 1 {
		return storage.ErrQuotaExceeded
	}
	var caps []storage.IssuanceCap
	windowStart := ""
	{
		windowStart = encodeTime(res.WindowStart.UTC())
		caps = []storage.IssuanceCap{
			{Surface: storage.SignupSurfaceInstantGlobal, Key: "all", Limit: res.GlobalLimit},
			{Surface: storage.SignupSurfaceInstant, Key: res.IPKey, Limit: res.IPLimit},
			{Surface: storage.SignupSurfaceInstantSubnet, Key: res.SubnetKey, Limit: res.SubnetLimit},
			{Surface: storage.SignupSurfaceInstantEmail, Key: res.EmailKey, Limit: res.EmailLimit},
		}
		if err := s.checkIssuanceCapsTx(ctx, tx, windowStart, caps); err != nil {
			return err
		}
	}

	exists, err := emailIdentityExistsTx(ctx, tx, identity)
	if err != nil {
		return err
	}
	if exists {
		probes := []storage.IssuanceCap{
			{Surface: storage.SignupSurfaceInstantProbeGlobal, Key: "all", Limit: res.GlobalLimit},
			{Surface: storage.SignupSurfaceInstantProbe, Key: res.IPKey, Limit: res.ProbeLimit},
			{Surface: storage.SignupSurfaceInstantProbeSubnet, Key: res.SubnetKey, Limit: res.SubnetLimit},
		}
		if err := s.checkIssuanceCapsTx(ctx, tx, windowStart, probes); err != nil {
			return err
		}
		probeAt := account.CreatedAt
		if probeAt.IsZero() {
			probeAt = time.Now().UTC()
		}
		probes = append(probes, storage.IssuanceCap{Surface: storage.SignupSurfaceInstantEmail, Key: res.EmailKey})
		if err := insertIssuanceCapsTx(ctx, tx, probes, probeAt); err != nil {
			return err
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
		account.AccountID, nonEmpty(account.Status, "active"), nonEmpty(account.QuotaClass, "prepaid"),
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
	if err := insertIssuanceCapsTx(ctx, tx, caps, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ReserveSignupIssuance checks every cap and, only if all fit, writes one row
// per cap, in one BEGIN IMMEDIATE transaction. A refusal writes nothing and
// returns a *storage.SignupCapError naming the first full cap.
func (s *Store) ReserveSignupIssuance(ctx context.Context, windowStart, createdAt time.Time, caps []storage.IssuanceCap) error {
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.checkIssuanceCapsTx(ctx, tx, encodeTime(windowStart.UTC()), caps); err != nil {
		return err
	}
	if err := insertIssuanceCapsTx(ctx, tx, caps, createdAt); err != nil {
		return err
	}
	return tx.Commit()
}

// checkIssuanceCapsTx returns a *storage.SignupCapError for the first cap in
// caps that is full (or has a limit <= 0). It writes nothing but prunes.
func (s *Store) checkIssuanceCapsTx(ctx context.Context, tx *immediateTx, windowStart string, caps []storage.IssuanceCap) error {
	for _, c := range caps {
		if c.Key == "" {
			return errors.New("signup issuance: reservation key is empty")
		}
		n, err := s.issuanceCountTx(ctx, tx, c.Surface, c.Key, windowStart)
		if err != nil {
			return err
		}
		if c.Limit <= 0 || n >= c.Limit {
			return &storage.SignupCapError{Surface: c.Surface}
		}
	}
	return nil
}

func insertIssuanceCapsTx(ctx context.Context, tx *immediateTx, caps []storage.IssuanceCap, at time.Time) error {
	for _, c := range caps {
		if err := insertIssuanceTx(ctx, tx, c.Surface, c.Key, at); err != nil {
			return err
		}
	}
	return nil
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
	hourAgo := encodeTime(now.Add(-time.Hour).UTC())
	prov, err := s.db.QueryContext(ctx, `
		SELECT provider, COUNT(*), SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END)
		FROM signup_events WHERE created_at >= ? GROUP BY provider`,
		hourAgo, encodeTime(now.Add(-24*time.Hour).UTC()))
	if err != nil {
		return storage.SignupMetrics{}, err
	}
	for prov.Next() {
		var provider string
		var day, hour int
		if err := prov.Scan(&provider, &day, &hour); err != nil {
			prov.Close()
			return storage.SignupMetrics{}, err
		}
		out.CreatedByProvider24h[provider] = day
		out.CreatedByProvider1h[provider] = hour
	}
	if err := prov.Err(); err != nil {
		prov.Close()
		return storage.SignupMetrics{}, err
	}
	prov.Close()
	surfaces := storage.SignupMetricSurfaces
	args := []any{encodeTime(now.Add(-24 * time.Hour).UTC())}
	for _, surface := range surfaces {
		args = append(args, surface)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT surface, COUNT(*) FROM public_issuance_events
		WHERE created_at >= ? AND surface IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(surfaces)), ", ")+`)
		GROUP BY surface`, args...)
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
