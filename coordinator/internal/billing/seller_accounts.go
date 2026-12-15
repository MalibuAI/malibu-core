package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Seller tracks and trust levels (SPEC-005 Appendix H.1, SPEC-056-R007).
const (
	SellerTrackPartner = "partner"
	SellerTrackOpen    = "open"

	SellerLevelNew         = "new"
	SellerLevelEstablished = "established"
	SellerLevelTrusted     = "trusted"

	// SellerActorOperator names who changed an account in the audit log.
	SellerActorOperator = "operator"

	maxSellerReasonLen = 500
)

var (
	ErrSellerTrackInvalid        = errors.New("seller ledger: invalid track")
	ErrSellerAccountsUnavailable = errors.New("seller ledger: seller accounts unavailable")
)

// SellerAccount is a seller's ledger track, trust level and freeze state.
// A seller with no row is open at level new.
type SellerAccount struct {
	SellerAccountID     string  `json:"seller_account_id"`
	Track               string  `json:"track"`
	TrustLevel          *string `json:"trust_level"`
	PayoutCap24hCredits *int64  `json:"payout_cap_24h_credits"`
	LevelChangedAtUTC   string  `json:"level_changed_at_utc,omitempty"`
	LevelReason         string  `json:"level_reason,omitempty"`
	TrackChangedAtUTC   string  `json:"track_changed_at_utc,omitempty"`
	TrackReason         string  `json:"track_reason,omitempty"`
	Frozen              bool    `json:"frozen"`
	FrozenAtUTC         string  `json:"frozen_at_utc,omitempty"`
	FrozenReason        string  `json:"frozen_reason,omitempty"`
	FrozenCaseID        string  `json:"frozen_case_id,omitempty"`

	preFreezeLevel, preFreezeLevelChangedAt sql.NullString
	exists                                  bool
}

// Level returns the effective trust level ("" for a partner).
func (a SellerAccount) Level() string {
	if a.Track == SellerTrackPartner {
		return ""
	}
	if a.TrustLevel == nil || *a.TrustLevel == "" {
		return SellerLevelNew
	}
	return *a.TrustLevel
}

// SellerAccountSnapshot is the slice of a seller account the Gateway order
// book reads (GET /internal/seller-ledger/accounts).
type SellerAccountSnapshot struct {
	SellerAccountID string  `json:"seller_account_id"`
	Track           string  `json:"track"`
	TrustLevel      *string `json:"trust_level"`
	Frozen          bool    `json:"frozen"`
}

// SellerLedgerPublicConfig is GET /internal/seller-ledger/config.
type SellerLedgerPublicConfig struct {
	HoldHours           config.SellerLevelValues `json:"hold_hours"`
	PayoutCap24hCredits config.SellerLevelValues `json:"payout_cap_24h_credits"`
}

// SellerTrackChange is POST /internal/seller-ledger/track.
type SellerTrackChange struct {
	SellerAccountID string
	Track           string
	// PayoutCap24hCredits: nil leaves the override as is, 0 clears it, a
	// positive value sets it.
	PayoutCap24hCredits *int64
	Reason              string
}

func sellerAccountDDL() []string {
	const q, idx = `CREATE TABLE IF NOT EXISTS `, `CREATE INDEX IF NOT EXISTS `
	return []string{
		q + `seller_accounts (seller_account_id TEXT PRIMARY KEY,track TEXT NOT NULL DEFAULT 'open' CHECK(track IN ('partner','open')),trust_level TEXT NULL CHECK(trust_level IS NULL OR trust_level IN ('new','established','trusted')),payout_cap_24h_credits INTEGER NULL CHECK(payout_cap_24h_credits IS NULL OR payout_cap_24h_credits>0),level_changed_at_utc TEXT NOT NULL DEFAULT '',level_reason TEXT NOT NULL DEFAULT '',track_changed_at_utc TEXT NOT NULL DEFAULT '',track_reason TEXT NOT NULL DEFAULT '',frozen_at_utc TEXT NULL,frozen_reason TEXT NULL,frozen_case_id TEXT NULL,pre_freeze_trust_level TEXT NULL,pre_freeze_level_changed_at_utc TEXT NULL,CHECK((track='partner' AND trust_level IS NULL) OR (track='open' AND trust_level IS NOT NULL)))`,
		q + `seller_account_audit (audit_id INTEGER PRIMARY KEY AUTOINCREMENT,seller_account_id TEXT NOT NULL,action TEXT NOT NULL,case_id TEXT NOT NULL DEFAULT '',actor TEXT NOT NULL,reason TEXT NOT NULL DEFAULT '',detail TEXT NOT NULL DEFAULT '',created_at_utc TEXT NOT NULL)`,
		idx + `idx_seller_account_audit_account ON seller_account_audit(seller_account_id,action,created_at_utc)`,
		q + `seller_ledger_meta (key TEXT PRIMARY KEY,value TEXT NOT NULL,updated_at_utc TEXT NOT NULL)`,
	}
}

// SetSellerLedgerConfig stores the seller_ledger holds and payout caps in
// the ledger database at boot and on reload, so every Coordinator colour
// sharing it reads one policy inside the accrual and withdraw transactions.
// Changing it never rewrites mature_at_utc on existing earnings.
func (s *Store) SetSellerLedgerConfig(ctx context.Context, cfg config.SellerLedgerConfig) error {
	raw, err := json.Marshal(SellerLedgerPublicConfig{HoldHours: cfg.HoldHours, PayoutCap24hCredits: cfg.PayoutCap24hCredits})
	if err != nil {
		return slErr("policy", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO seller_ledger_meta (key,value,updated_at_utc) VALUES ('policy',?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at_utc=excluded.updated_at_utc`, string(raw), formatSellerLedgerTime(time.Now()))
	return slErr("policy", err)
}

// sellerLedgerPolicyTx reads the stored policy. No row, or a row that does
// not parse or validate, reads as the launch defaults.
func sellerLedgerPolicyTx(ctx context.Context, q allowanceDB) (SellerLedgerPublicConfig, error) {
	def := config.DefaultSellerLedgerConfig()
	out := SellerLedgerPublicConfig{HoldHours: def.HoldHours, PayoutCap24hCredits: def.PayoutCap24hCredits}
	var raw string
	switch err := q.QueryRowContext(ctx, `SELECT value FROM seller_ledger_meta WHERE key='policy'`).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return out, nil
	case err != nil:
		return out, slErr("policy", err)
	}
	var p SellerLedgerPublicConfig
	if json.Unmarshal([]byte(raw), &p) != nil || (config.Config{SellerLedger: config.SellerLedgerConfig{HoldHours: p.HoldHours, PayoutCap24hCredits: p.PayoutCap24hCredits}}).ValidateSellerLedger() != nil {
		return out, nil
	}
	return p, nil
}

// SellerLedgerPublicConfig returns the holds and payout caps the Gateway
// self_serve gate reads.
func (s *Store) SellerLedgerPublicConfig(ctx context.Context) (SellerLedgerPublicConfig, error) {
	return sellerLedgerPolicyTx(ctx, s.db)
}

func strPtr(v string) *string { return &v }

const sellerAccountCols = `seller_account_id,track,trust_level,payout_cap_24h_credits,level_changed_at_utc,level_reason,track_changed_at_utc,track_reason,frozen_at_utc,frozen_reason,frozen_case_id,pre_freeze_trust_level,pre_freeze_level_changed_at_utc`

func scanSellerAccount(scan func(...any) error) (SellerAccount, error) {
	var a SellerAccount
	var lvl, frAt, frRsn, frCase sql.NullString
	var cp sql.NullInt64
	if err := scan(&a.SellerAccountID, &a.Track, &lvl, &cp, &a.LevelChangedAtUTC, &a.LevelReason, &a.TrackChangedAtUTC, &a.TrackReason, &frAt, &frRsn, &frCase, &a.preFreezeLevel, &a.preFreezeLevelChangedAt); err != nil {
		return a, err
	}
	if lvl.Valid {
		a.TrustLevel = strPtr(lvl.String)
	}
	if cp.Valid {
		v := cp.Int64
		a.PayoutCap24hCredits = &v
	}
	a.Frozen, a.FrozenAtUTC, a.FrozenReason, a.FrozenCaseID = frAt.Valid, frAt.String, frRsn.String, frCase.String
	a.exists = true
	return a, nil
}

// getSellerAccountTx returns the seller's account, or the open/new default
// when no row exists.
func getSellerAccountTx(ctx context.Context, q allowanceDB, sa string) (SellerAccount, error) {
	a, err := scanSellerAccount(q.QueryRowContext(ctx, `SELECT `+sellerAccountCols+` FROM seller_accounts WHERE seller_account_id=?`, sa).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return SellerAccount{SellerAccountID: sa, Track: SellerTrackOpen, TrustLevel: strPtr(SellerLevelNew)}, nil
	}
	if err != nil {
		return SellerAccount{}, slErr("seller account", err)
	}
	return a, nil
}

// ensureSellerAccountRowTx inserts the open/new default row if none exists.
func ensureSellerAccountRowTx(ctx context.Context, c *sql.Conn, sa, stamp, reason string) error {
	_, err := c.ExecContext(ctx, `INSERT INTO seller_accounts (seller_account_id,track,trust_level,level_changed_at_utc,level_reason,track_changed_at_utc,track_reason) VALUES (?,'open','new',?,?,?,?) ON CONFLICT(seller_account_id) DO NOTHING`, sa, stamp, reason, stamp, reason)
	return slErr("seller account row", err)
}

func auditSellerAccountTx(ctx context.Context, c *sql.Conn, sa, action, caseID, actor, reason, detail, stamp string) error {
	_, err := c.ExecContext(ctx, `INSERT INTO seller_account_audit (seller_account_id,action,case_id,actor,reason,detail,created_at_utc) VALUES (?,?,?,?,?,?,?)`, sa, action, caseID, actor, reason, detail, stamp)
	return slErr("seller audit", err)
}

// sellerHoldFor is the payout hold of an account at accrual time.
func sellerHoldFor(p SellerLedgerPublicConfig, a SellerAccount) time.Duration {
	if a.Track == SellerTrackPartner {
		return 0
	}
	return time.Duration(p.HoldHours.For(a.Level())) * time.Hour
}

// sellerPayoutCap24hFor is the account's 24-hour payout cap: its operator
// override, else perSellerLimit (the ledger default, $500) for a partner,
// else its level's cap, never above perSellerLimit.
func sellerPayoutCap24hFor(p SellerLedgerPublicConfig, a SellerAccount, perSellerLimit int64) int64 {
	if a.PayoutCap24hCredits != nil && *a.PayoutCap24hCredits > 0 {
		return *a.PayoutCap24hCredits
	}
	if a.Track == SellerTrackPartner {
		return perSellerLimit
	}
	return min(p.PayoutCap24hCredits.For(a.Level()), perSellerLimit)
}

// SeedSellerPartnerTracks applies the operator partner list once, the first
// time it runs against a database: listed accounts become partner and every
// seller account the ledger already knows becomes open. Later calls change
// nothing and report the diff between the list and the ledger's partners.
func (s *Store) SeedSellerPartnerTracks(ctx context.Context, partners []string, now time.Time) (applied bool, ledgerPartners []string, err error) {
	stamp := formatSellerLedgerTime(now)
	err = s.withImmediateTx(ctx, func(c *sql.Conn) error {
		done, err := txExists(ctx, c, `SELECT EXISTS(SELECT 1 FROM seller_ledger_meta WHERE key='partner_seed_applied')`)
		if err != nil {
			return slErr("seed marker", err)
		}
		if !done {
			applied = true
			for _, p := range partners {
				if _, err := c.ExecContext(ctx, `INSERT INTO seller_accounts (seller_account_id,track,trust_level,track_changed_at_utc,track_reason) VALUES (?,'partner',NULL,?,'migration: operator partner list') ON CONFLICT(seller_account_id) DO UPDATE SET track='partner',trust_level=NULL,track_changed_at_utc=excluded.track_changed_at_utc,track_reason=excluded.track_reason`, p, stamp); err != nil {
					return slErr("seed partner", err)
				}
			}
			if _, err := c.ExecContext(ctx, `INSERT INTO seller_accounts (seller_account_id,track,trust_level,level_changed_at_utc,level_reason,track_changed_at_utc,track_reason) SELECT sa,'open','new',?1,'migration: default level',?1,'migration: not on operator partner list' FROM (SELECT seller_account_id sa FROM seller_earnings UNION SELECT seller_account_id FROM seller_payout_wallets UNION SELECT seller_account_id FROM seller_payouts) WHERE true ON CONFLICT(seller_account_id) DO NOTHING`, stamp); err != nil {
				return slErr("seed open", err)
			}
			if _, err := c.ExecContext(ctx, `INSERT INTO seller_ledger_meta (key,value,updated_at_utc) VALUES ('partner_seed_applied',?,?)`, fmt.Sprintf("%d", len(partners)), stamp); err != nil {
				return slErr("seed marker", err)
			}
		}
		rows, err := c.QueryContext(ctx, `SELECT seller_account_id FROM seller_accounts WHERE track='partner' ORDER BY seller_account_id`)
		if err != nil {
			return slErr("partners", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return slErr("scan partner", err)
			}
			ledgerPartners = append(ledgerPartners, id)
		}
		return slErr("iter partners", rows.Err())
	})
	return applied, ledgerPartners, err
}

// ListSellerAccountSnapshots returns every recorded account's track, level
// and freeze state. Accounts with no row are open/new and are not listed.
func (s *Store) ListSellerAccountSnapshots(ctx context.Context) ([]SellerAccountSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sellerAccountCols+` FROM seller_accounts ORDER BY seller_account_id`)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSellerAccountsUnavailable, err)
	}
	defer rows.Close()
	out := make([]SellerAccountSnapshot, 0)
	for rows.Next() {
		a, err := scanSellerAccount(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSellerAccountsUnavailable, err)
		}
		out = append(out, SellerAccountSnapshot{SellerAccountID: a.SellerAccountID, Track: a.Track, TrustLevel: a.TrustLevel, Frozen: a.Frozen})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSellerAccountsUnavailable, err)
	}
	return out, nil
}

// GetSellerAccount returns one account (the open/new default when absent).
func (s *Store) GetSellerAccount(ctx context.Context, sa string) (SellerAccount, error) {
	if sa = strings.TrimSpace(sa); sa == "" {
		return SellerAccount{}, ErrSellerLedgerInvalid
	}
	return getSellerAccountTx(ctx, s.db, sa)
}

func cleanSellerText(v string, max int) (string, bool) {
	v = strings.TrimSpace(v)
	return v, v != "" && len(v) <= max
}

// SetSellerTrack is the operator-only track change. Moving to open sets
// level new; moving to partner clears the level. The payout cap override is
// set, cleared or kept per SellerTrackChange.PayoutCap24hCredits.
func (s *Store) SetSellerTrack(ctx context.Context, in SellerTrackChange, now time.Time) (SellerAccount, error) {
	sa, ok1 := cleanSellerText(in.SellerAccountID, 256)
	rsn, ok2 := cleanSellerText(in.Reason, maxSellerReasonLen)
	if !ok1 || !ok2 || (in.PayoutCap24hCredits != nil && *in.PayoutCap24hCredits < 0) {
		return SellerAccount{}, ErrSellerLedgerInvalid
	}
	track := strings.TrimSpace(in.Track)
	if track != SellerTrackPartner && track != SellerTrackOpen {
		return SellerAccount{}, ErrSellerTrackInvalid
	}
	stamp := formatSellerLedgerTime(now)
	var out SellerAccount
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		if err := ensureSellerAccountRowTx(ctx, c, sa, stamp, "default"); err != nil {
			return err
		}
		cur, err := getSellerAccountTx(ctx, c, sa)
		if err != nil {
			return err
		}
		if cur.Track != track {
			if track == SellerTrackPartner {
				_, err = c.ExecContext(ctx, `UPDATE seller_accounts SET track='partner',trust_level=NULL,track_changed_at_utc=?,track_reason=? WHERE seller_account_id=?`, stamp, rsn, sa)
			} else {
				_, err = c.ExecContext(ctx, `UPDATE seller_accounts SET track='open',trust_level='new',level_changed_at_utc=?1,level_reason='track change to open',track_changed_at_utc=?1,track_reason=?2 WHERE seller_account_id=?3`, stamp, rsn, sa)
			}
			if err != nil {
				return slErr("track", err)
			}
		}
		if in.PayoutCap24hCredits != nil {
			var v any
			if *in.PayoutCap24hCredits > 0 {
				v = *in.PayoutCap24hCredits
			}
			if _, err := c.ExecContext(ctx, `UPDATE seller_accounts SET payout_cap_24h_credits=? WHERE seller_account_id=?`, v, sa); err != nil {
				return slErr("cap", err)
			}
		}
		detail := "track=" + track
		if in.PayoutCap24hCredits != nil {
			detail += fmt.Sprintf(" payout_cap_24h_credits=%d", *in.PayoutCap24hCredits)
		}
		if err := auditSellerAccountTx(ctx, c, sa, "track", "", SellerActorOperator, rsn, detail, stamp); err != nil {
			return err
		}
		out, err = getSellerAccountTx(ctx, c, sa)
		return err
	})
	return out, err
}
