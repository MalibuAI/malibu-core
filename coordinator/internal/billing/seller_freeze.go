package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Seller freeze and void (SPEC-005 Appendix H.1, SPEC-056-R007/R009).
const (
	// SellerFrozenFailureReason is the failure_reason of a queued payout a
	// freeze released.
	SellerFrozenFailureReason = "seller_frozen"
	// SellerActorGateway names the Gateway's automatic freeze in the audit log.
	SellerActorGateway = "gateway"

	maxSellerCaseIDLen = 128

	// sellerUnfreezeRestoredDetail marks an unfreeze that restored the
	// pre-freeze level; the moving-up job reads it.
	sellerUnfreezeRestoredDetail = "restore_trust_level=true"
)

var (
	ErrSellerFrozen             = errors.New("seller ledger: seller frozen")
	ErrSellerVoidCaseConflict   = errors.New("seller ledger: case_id belongs to another seller")
	ErrSellerFreezeOperatorOnly = errors.New("seller ledger: only an operator freezes a partner seller")
)

// SellerFreeze is POST /internal/seller-ledger/freeze.
type SellerFreeze struct {
	SellerAccountID, CaseID, Reason, Actor string
}

// SellerUnfreeze is POST /internal/seller-ledger/unfreeze.
type SellerUnfreeze struct {
	SellerAccountID, CaseID string
	RestoreTrustLevel       bool
}

// SellerVoidRequest is POST /internal/seller-ledger/void.
type SellerVoidRequest struct {
	SellerAccountID, CaseID, OfferID, Reason string
}

// SellerVoid is one operator void of a seller's unpaid earnings.
type SellerVoid struct {
	CaseID          string  `json:"case_id"`
	SellerAccountID string  `json:"seller_account_id"`
	OfferID         *string `json:"offer_id"`
	AmountCredits   int64   `json:"amount_credits"`
	Reason          string  `json:"reason"`
	CreatedAtUTC    string  `json:"created_at_utc,omitempty"`
	Recorded        bool    `json:"recorded"`
}

func sellerVoidDDL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS seller_voids (case_id TEXT PRIMARY KEY,seller_account_id TEXT NOT NULL,offer_id TEXT NULL,amount_credits INTEGER NOT NULL CHECK(amount_credits>0),reason TEXT NOT NULL,created_at_utc TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_seller_voids_account ON seller_voids(seller_account_id)`,
		`CREATE TRIGGER IF NOT EXISTS seller_voids_no_update BEFORE UPDATE ON seller_voids BEGIN SELECT RAISE(ABORT,'seller_voids append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS seller_voids_no_delete BEFORE DELETE ON seller_voids BEGIN SELECT RAISE(ABORT,'seller_voids append-only'); END`,
		// Each void is allocated to earning rows, so a voided held earning stays
		// voided when it matures and never shortens another earning's hold.
		`CREATE INDEX IF NOT EXISTS idx_seller_account_audit_case ON seller_account_audit(case_id)`,
		`CREATE TABLE IF NOT EXISTS seller_void_allocations (case_id TEXT NOT NULL,earning_id INTEGER NOT NULL,amount_credits INTEGER NOT NULL CHECK(amount_credits>0),PRIMARY KEY(case_id,earning_id))`,
		`CREATE INDEX IF NOT EXISTS idx_seller_void_allocations_earning ON seller_void_allocations(earning_id)`,
		`CREATE TRIGGER IF NOT EXISTS seller_void_allocations_no_update BEFORE UPDATE ON seller_void_allocations BEGIN SELECT RAISE(ABORT,'seller_void_allocations append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS seller_void_allocations_no_delete BEFORE DELETE ON seller_void_allocations BEGIN SELECT RAISE(ABORT,'seller_void_allocations append-only'); END`,
	}
}

// caseSellerTx returns the seller a case_id already belongs to in the audit
// log ("" if none), so one case never acts on two sellers.
func caseSellerTx(ctx context.Context, c *sql.Conn, cid string) (string, error) {
	var sa string
	err := c.QueryRowContext(ctx, `SELECT seller_account_id FROM seller_account_audit WHERE case_id=? AND case_id<>'' ORDER BY audit_id LIMIT 1`, cid).Scan(&sa)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sa, slErr("case lookup", err)
}

// FreezeSeller freezes a seller. Only the unfrozen -> frozen transition saves
// the pre-freeze level, sets the freeze metadata, drops an open seller to new
// and fails its queued payouts with seller_frozen, all in one transaction. A
// case_id already seen for this seller is a no-op (also after an unfreeze, so
// a replayed report never re-freezes a cleared seller); a new case_id while
// frozen is audit-only. allowPartner is false for the Gateway's automatic
// freeze, which never freezes a partner.
func (s *Store) FreezeSeller(ctx context.Context, in SellerFreeze, allowPartner bool, now time.Time) (SellerAccount, error) {
	sa, ok1 := cleanSellerText(in.SellerAccountID, 256)
	cid, ok2 := cleanSellerText(in.CaseID, maxSellerCaseIDLen)
	rsn, ok3 := cleanSellerText(in.Reason, maxSellerReasonLen)
	actor := strings.TrimSpace(in.Actor)
	if !ok1 || !ok2 || !ok3 || actor == "" {
		return SellerAccount{}, ErrSellerLedgerInvalid
	}
	stamp := formatSellerLedgerTime(now)
	var out SellerAccount
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		cur, err := getSellerAccountTx(ctx, c, sa)
		if err != nil {
			return err
		}
		if cur.Track == SellerTrackPartner && !allowPartner {
			return ErrSellerFreezeOperatorOnly
		}
		// Before the one-time partner seed every seller reads as open, so a
		// freeze could create an open row that the seed then never upgrades.
		// Fail closed until the seed is applied (an operator may apply none).
		seeded, err := sellerPartnerSeedAppliedTx(ctx, c)
		if err != nil {
			return err
		}
		if !seeded {
			return ErrSellerAccountsUnavailable
		}
		owner, err := caseSellerTx(ctx, c, cid)
		if err != nil {
			return err
		}
		seen, err := txExists(ctx, c, `SELECT EXISTS(SELECT 1 FROM seller_account_audit WHERE seller_account_id=? AND case_id=? AND action IN ('freeze','freeze_additional_case'))`, sa, cid)
		if err != nil {
			return slErr("freeze case", err)
		}
		switch {
		case owner != "" && owner != sa:
			return ErrSellerVoidCaseConflict
		case seen:
		case cur.Frozen:
			if err := auditSellerAccountTx(ctx, c, sa, "freeze_additional_case", cid, actor, rsn, "", stamp); err != nil {
				return err
			}
		default:
			// A seller with no row has had no level change: its row starts with
			// an empty level_changed_at_utc, so a restoring unfreeze keeps the
			// window counted from its first accrual.
			if _, err := c.ExecContext(ctx, `INSERT INTO seller_accounts (seller_account_id,track,trust_level,level_changed_at_utc,level_reason,track_changed_at_utc,track_reason) VALUES (?1,'open','new','','default',?2,'default') ON CONFLICT(seller_account_id) DO NOTHING`, sa, stamp); err != nil {
				return slErr("freeze account row", err)
			}
			res, err := c.ExecContext(ctx, `UPDATE seller_accounts SET pre_freeze_trust_level=CASE WHEN track='open' THEN trust_level ELSE NULL END,pre_freeze_level_changed_at_utc=CASE WHEN track='open' THEN level_changed_at_utc ELSE NULL END,trust_level=CASE WHEN track='open' THEN 'new' ELSE NULL END,level_changed_at_utc=CASE WHEN track='open' THEN ?1 ELSE level_changed_at_utc END,level_reason=CASE WHEN track='open' THEN 'freeze' ELSE level_reason END,frozen_at_utc=?1,frozen_reason=?2,frozen_case_id=?3 WHERE seller_account_id=?4 AND frozen_at_utc IS NULL`, stamp, rsn, cid, sa)
			if err != nil {
				return slErr("freeze", err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return slErr("freeze", fmt.Errorf("rows=%d err=%v", n, err))
			}
			if _, err := c.ExecContext(ctx, `UPDATE seller_payouts SET status='failed',failure_reason=?,updated_at_utc=? WHERE seller_account_id=? AND status='queued'`, SellerFrozenFailureReason, stamp, sa); err != nil {
				return slErr("fail queued", err)
			}
			if err := auditSellerAccountTx(ctx, c, sa, "freeze", cid, actor, rsn, "", stamp); err != nil {
				return err
			}
		}
		out, err = getSellerAccountTx(ctx, c, sa)
		return err
	})
	return out, err
}

// UnfreezeSeller lifts a freeze (operator only). By default an open seller
// stays at new and its promotion window restarts now; RestoreTrustLevel
// brings back the pre-freeze level and timestamp. Unfrozen is a no-op.
func (s *Store) UnfreezeSeller(ctx context.Context, in SellerUnfreeze, now time.Time) (SellerAccount, error) {
	sa, ok1 := cleanSellerText(in.SellerAccountID, 256)
	cid, ok2 := cleanSellerText(in.CaseID, maxSellerCaseIDLen)
	if !ok1 || !ok2 {
		return SellerAccount{}, ErrSellerLedgerInvalid
	}
	stamp := formatSellerLedgerTime(now)
	var out SellerAccount
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		cur, err := getSellerAccountTx(ctx, c, sa)
		if err != nil {
			return err
		}
		if owner, err := caseSellerTx(ctx, c, cid); err != nil {
			return err
		} else if owner != "" && owner != sa {
			return ErrSellerVoidCaseConflict
		}
		if cur.Frozen {
			lvl, at, why, detail := "'new'", "?1", "'unfreeze'", "restore_trust_level=false"
			if in.RestoreTrustLevel {
				lvl, at, why, detail = "COALESCE(pre_freeze_trust_level,'new')", "COALESCE(pre_freeze_level_changed_at_utc,?1)", "'unfreeze: level restored'", sellerUnfreezeRestoredDetail
			}
			q := `UPDATE seller_accounts SET trust_level=CASE WHEN track='open' THEN ` + lvl + ` ELSE NULL END,level_changed_at_utc=CASE WHEN track='open' THEN ` + at + ` ELSE level_changed_at_utc END,level_reason=CASE WHEN track='open' THEN ` + why + ` ELSE level_reason END,frozen_at_utc=NULL,frozen_reason=NULL,frozen_case_id=NULL,pre_freeze_trust_level=NULL,pre_freeze_level_changed_at_utc=NULL WHERE seller_account_id=?2 AND frozen_at_utc IS NOT NULL`
			if _, err := c.ExecContext(ctx, q, stamp, sa); err != nil {
				return slErr("unfreeze", err)
			}
			if err := auditSellerAccountTx(ctx, c, sa, "unfreeze", cid, SellerActorOperator, "", detail, stamp); err != nil {
				return err
			}
		}
		out, err = getSellerAccountTx(ctx, c, sa)
		return err
	})
	return out, err
}

// VoidSellerEarnings voids a seller's unpaid earnings for one case (operator
// only). In one write transaction it allocates the void to earning rows in
// scope (the seller's, or one offer's): every unvoided held row in full, then
// matured rows up to the seller's available balance, so in_flight and paid
// are never voided. A repeated case_id returns the stored void; a case_id of
// another seller is refused.
func (s *Store) VoidSellerEarnings(ctx context.Context, in SellerVoidRequest, now time.Time) (SellerVoid, error) {
	sa, ok1 := cleanSellerText(in.SellerAccountID, 256)
	cid, ok2 := cleanSellerText(in.CaseID, maxSellerCaseIDLen)
	rsn, ok3 := cleanSellerText(in.Reason, maxSellerReasonLen)
	offer := strings.TrimSpace(in.OfferID)
	if offer != "" {
		var ok bool
		if offer, ok = cleanSellerText(offer, 256); !ok {
			return SellerVoid{}, ErrSellerLedgerInvalid
		}
	}
	if !ok1 || !ok2 || !ok3 {
		return SellerVoid{}, ErrSellerLedgerInvalid
	}
	stamp := formatSellerLedgerTime(now)
	var out SellerVoid
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		var prevSA, prevRsn, prevAt string
		var prevOffer sql.NullString
		var prevAmt int64
		switch err := c.QueryRowContext(ctx, `SELECT seller_account_id,offer_id,amount_credits,reason,created_at_utc FROM seller_voids WHERE case_id=?`, cid).Scan(&prevSA, &prevOffer, &prevAmt, &prevRsn, &prevAt); {
		case err == nil:
			if prevSA != sa {
				return ErrSellerVoidCaseConflict
			}
			out = SellerVoid{CaseID: cid, SellerAccountID: sa, AmountCredits: prevAmt, Reason: prevRsn, CreatedAtUTC: prevAt, Recorded: true}
			if prevOffer.Valid {
				out.OfferID = strPtr(prevOffer.String)
			}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return slErr("void lookup", err)
		}
		owner, err := caseSellerTx(ctx, c, cid)
		if err != nil {
			return err
		}
		out = SellerVoid{CaseID: cid, SellerAccountID: sa, Reason: rsn}
		if offer != "" {
			out.OfferID = strPtr(offer)
		}
		switch {
		case owner != "" && owner != sa:
			return ErrSellerVoidCaseConflict
		case owner == sa: // already ran for this case and voided nothing
			ran, err := txExists(ctx, c, `SELECT EXISTS(SELECT 1 FROM seller_account_audit WHERE case_id=? AND action='void_nothing')`, cid)
			if err != nil || ran {
				return slErr("void lookup", err)
			}
		}
		b, err := sellerBalancesFullTx(ctx, c, sa, now)
		if err != nil {
			return err
		}
		// Paid and in-flight credit is charged to the oldest unvoided matured
		// rows first; a void takes every unvoided held row in scope, then all
		// remaining free matured credit in scope, so it never touches paid,
		// in-flight or another offer's credit.
		type row struct {
			id, free int64
			held     bool
		}
		var all []row
		var amt int64
		rows, err := c.QueryContext(ctx, `SELECT e.earning_id,e.amount_credits-COALESCE((SELECT SUM(a.amount_credits) FROM seller_void_allocations a WHERE a.earning_id=e.earning_id),0),e.mature_at_utc>?3,?2='' OR e.offer_id=?2 FROM seller_earnings e WHERE e.seller_account_id=?1 ORDER BY e.mature_at_utc,e.earning_id`, sa, offer, formatSellerLedgerTime(now))
		if err != nil {
			return slErr("void scope", err)
		}
		used := b.InFlight + b.Paid + b.Converted
		for rows.Next() {
			var r row
			var inScope bool
			if err := rows.Scan(&r.id, &r.free, &r.held, &inScope); err != nil {
				_ = rows.Close()
				return slErr("void scope", err)
			}
			if !r.held {
				charge := min(r.free, used)
				r.free, used = r.free-charge, used-charge
			}
			if inScope && r.free > 0 {
				all = append(all, r)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return slErr("void scope", err)
		}
		type alloc struct{ id, amt int64 }
		var allocs []alloc
		for i := len(all) - 1; i >= 0; i-- {
			allocs, amt = append(allocs, alloc{all[i].id, all[i].free}), amt+all[i].free
		}
		if amt <= 0 {
			return auditSellerAccountTx(ctx, c, sa, "void_nothing", cid, SellerActorOperator, rsn, "offer_id="+offer, stamp)
		}
		var offerArg any
		if offer != "" {
			offerArg = offer
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO seller_voids (case_id,seller_account_id,offer_id,amount_credits,reason,created_at_utc) VALUES (?,?,?,?,?,?)`, cid, sa, offerArg, amt, rsn, stamp); err != nil {
			return slErr("void insert", err)
		}
		for _, a := range allocs {
			if _, err := c.ExecContext(ctx, `INSERT INTO seller_void_allocations (case_id,earning_id,amount_credits) VALUES (?,?,?)`, cid, a.id, a.amt); err != nil {
				return slErr("void allocation", err)
			}
		}
		if _, err := sellerBalancesFullTx(ctx, c, sa, now); err != nil { // invariant still holds
			return err
		}
		out.AmountCredits, out.CreatedAtUTC, out.Recorded = amt, stamp, true
		return auditSellerAccountTx(ctx, c, sa, "void", cid, SellerActorOperator, rsn, fmt.Sprintf("amount_credits=%d offer_id=%s", amt, offer), stamp)
	})
	return out, err
}
