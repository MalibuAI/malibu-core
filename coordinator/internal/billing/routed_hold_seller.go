package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/eip55"
)

// Seller attribution of a routed hold (SPEC-005 Appendix H.3).
//
// The gateway admits a routed hold before it picks a seller offer, so the
// seller cannot be part of the admit. Once a seller offer has served the
// request, and before the close, the gateway records who is paid on the
// hold with POST /internal/seller-ledger/hold-seller, which
// takes the seller-ledger (payout) credential. The record is written once
// and never changed. A close that names a seller must then name exactly the
// recorded one; a close of a hold with no record that names a seller is the
// legacy path, accepted only while routed_billing.require_seller_binding is
// off.
//
// The record lives in its own table so the change needs no ALTER of
// routed_holds: CREATE TABLE IF NOT EXISTS is a schema write that takes the
// same time on any database size, and holds admitted before it have no row,
// which is exactly the legacy case.
const routedHoldSellersSchema = `
CREATE TABLE IF NOT EXISTS routed_hold_sellers (
    hold_id TEXT PRIMARY KEY,
    supplier_offer_id TEXT NOT NULL CHECK(length(supplier_offer_id) BETWEEN 1 AND 256),
    seller_account_id TEXT NOT NULL CHECK(length(seller_account_id) BETWEEN 1 AND 256),
    payout_address TEXT NOT NULL DEFAULT '',
    bound_at TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS routed_hold_sellers_no_update
BEFORE UPDATE ON routed_hold_sellers BEGIN SELECT RAISE(ABORT, 'routed_hold_sellers is append-only'); END;
CREATE TRIGGER IF NOT EXISTS routed_hold_sellers_no_delete
BEFORE DELETE ON routed_hold_sellers BEGIN SELECT RAISE(ABORT, 'routed_hold_sellers is append-only'); END;
`

// maxRoutedSellerFieldLen bounds supplier_offer_id and seller_account_id.
const maxRoutedSellerFieldLen = 256

// ErrRoutedSellerMismatch reports a seller that differs from the one recorded
// on the hold (a second record, or a close), or a close that names a seller
// on a hold without a record while records are required. Nothing is written.
var ErrRoutedSellerMismatch = errors.New("routed billing: seller does not match the hold")

// Seller binding outcomes of a close, for logs and metrics.
const (
	// RoutedSellerBindingNone: the close named no seller.
	RoutedSellerBindingNone = ""
	// RoutedSellerBindingMatched: the close named the seller recorded on the hold.
	RoutedSellerBindingMatched = "matched"
	// RoutedSellerBindingLegacy: the close named a seller on a hold with no
	// record (a hold admitted before this change, or a gateway that does not
	// record yet), accepted because records are not required.
	RoutedSellerBindingLegacy = "legacy_unbound"
)

// RoutedHoldSeller is the seller recorded on a routed hold.
type RoutedHoldSeller struct {
	HoldID          string `json:"hold_id"`
	SupplierOfferID string `json:"supplier_offer_id"`
	SellerAccountID string `json:"seller_account_id"`
	PayoutAddress   string `json:"payout_address,omitempty"`
	BoundAt         string `json:"bound_at"`
}

// RoutedHoldSellerInput is one hold-seller record request.
type RoutedHoldSellerInput struct {
	HoldID          string
	SupplierOfferID string
	SellerAccountID string
	PayoutAddress   string
	Now             time.Time
}

// RoutedSellerMismatchError carries what differed, for the log line. Its
// message names no account.
type RoutedSellerMismatchError struct {
	HoldID string
	// Reason is "offer", "seller", "payout_address" or "unbound".
	Reason string
	Bound  RoutedHoldSeller
	// Requested is what the caller named.
	Requested RoutedHoldSeller
}

func (e *RoutedSellerMismatchError) Error() string {
	return fmt.Sprintf("%v (%s)", ErrRoutedSellerMismatch, e.Reason)
}

func (e *RoutedSellerMismatchError) Unwrap() error { return ErrRoutedSellerMismatch }

func (s *Store) ensureRoutedHoldSellersTable(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, routedHoldSellersSchema); err != nil {
		return fmt.Errorf("routed billing: ensure routed_hold_sellers: %w", err)
	}
	return nil
}

// canonicalRoutedSellerPayoutAddress is the close path's reading of a seller
// payout address: a valid non-zero EVM address in EIP-55 form, otherwise "".
func canonicalRoutedSellerPayoutAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	canon, err := eip55.ParseAndCanonicalize(raw)
	if err != nil || strings.EqualFold(canon, zeroEVMAddress) {
		return ""
	}
	return canon
}

// normalizeRoutedHoldSeller trims and checks the seller fields; the payout
// address is read as the close path reads it.
func normalizeRoutedHoldSeller(holdID, offerID, sellerID, payout string) (RoutedHoldSeller, error) {
	out := RoutedHoldSeller{
		HoldID:          strings.TrimSpace(holdID),
		SupplierOfferID: strings.TrimSpace(offerID),
		SellerAccountID: strings.TrimSpace(sellerID),
		PayoutAddress:   canonicalRoutedSellerPayoutAddress(payout),
	}
	if out.HoldID == "" || out.SupplierOfferID == "" || out.SellerAccountID == "" {
		return RoutedHoldSeller{}, fmt.Errorf("%w: hold_id, supplier_offer_id and seller_account_id are required", ErrRoutedInvalid)
	}
	if len(out.SupplierOfferID) > maxRoutedSellerFieldLen || len(out.SellerAccountID) > maxRoutedSellerFieldLen {
		return RoutedHoldSeller{}, fmt.Errorf("%w: supplier_offer_id and seller_account_id must be at most %d bytes", ErrRoutedInvalid, maxRoutedSellerFieldLen)
	}
	return out, nil
}

// routedSellerDiff returns the first field in which requested differs from
// bound, or "".
func routedSellerDiff(bound, requested RoutedHoldSeller) string {
	switch {
	case bound.SupplierOfferID != requested.SupplierOfferID:
		return "offer"
	case bound.SellerAccountID != requested.SellerAccountID:
		return "seller"
	case bound.PayoutAddress != requested.PayoutAddress:
		return "payout_address"
	}
	return ""
}

func scanRoutedHoldSellerTx(ctx context.Context, q allowanceDB, holdID string) (RoutedHoldSeller, bool, error) {
	var out RoutedHoldSeller
	err := q.QueryRowContext(ctx, `SELECT hold_id, supplier_offer_id, seller_account_id, payout_address, bound_at FROM routed_hold_sellers WHERE hold_id = ?`, holdID).
		Scan(&out.HoldID, &out.SupplierOfferID, &out.SellerAccountID, &out.PayoutAddress, &out.BoundAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RoutedHoldSeller{}, false, nil
	}
	if err != nil {
		return RoutedHoldSeller{}, false, fmt.Errorf("routed billing: read hold seller: %w", err)
	}
	return out, true, nil
}

// BindRoutedHoldSeller records the seller of an active routed hold. The same
// seller again returns the stored record; a different one is
// ErrRoutedSellerMismatch. A hold that is closed or already charged cannot
// get a record (ErrRoutedHoldConflict).
func (s *Store) BindRoutedHoldSeller(ctx context.Context, in RoutedHoldSellerInput) (RoutedHoldSeller, error) {
	req, err := normalizeRoutedHoldSeller(in.HoldID, in.SupplierOfferID, in.SellerAccountID, in.PayoutAddress)
	if err != nil {
		return RoutedHoldSeller{}, err
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	var out RoutedHoldSeller
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		hold, found, err := scanRoutedHoldByID(ctx, conn, req.HoldID)
		if err != nil {
			return err
		}
		bound, hasBound, err := scanRoutedHoldSellerTx(ctx, conn, req.HoldID)
		if err != nil {
			return err
		}
		if hasBound {
			// The record outlives its hold (routed hold retention deletes
			// closed holds, never their seller record), so a repeat answers
			// the same either way.
			if reason := routedSellerDiff(bound, req); reason != "" {
				return &RoutedSellerMismatchError{HoldID: req.HoldID, Reason: reason, Bound: bound, Requested: req}
			}
			out = bound
			return nil
		}
		if !found {
			// A charged hold that retention deleted is still charged.
			if _, charged, err := routedChargeOwnerTx(ctx, conn, routedChargeOwnerByHoldIDSQL, req.HoldID); err != nil {
				return err
			} else if charged {
				return fmt.Errorf("%w: hold %q is already charged", ErrRoutedHoldConflict, req.HoldID)
			}
			return ErrRoutedHoldNotFound
		}
		if hold.Status != "active" {
			return fmt.Errorf("%w: hold %q is %q", ErrRoutedHoldConflict, req.HoldID, hold.Status)
		}
		if _, hasCharge, err := scanRoutedChargeByHoldID(ctx, conn, req.HoldID); err != nil {
			return err
		} else if hasCharge {
			return fmt.Errorf("%w: hold %q is already charged", ErrRoutedHoldConflict, req.HoldID)
		}
		req.BoundAt = in.Now.UTC().Format(time.RFC3339Nano)
		if _, err := conn.ExecContext(ctx, `INSERT INTO routed_hold_sellers (hold_id, supplier_offer_id, seller_account_id, payout_address, bound_at) VALUES (?, ?, ?, ?, ?)`,
			req.HoldID, req.SupplierOfferID, req.SellerAccountID, req.PayoutAddress, req.BoundAt); err != nil {
			return fmt.Errorf("routed billing: record hold seller: %w", err)
		}
		out = req
		return nil
	})
	return out, err
}

// checkRoutedCloseSellerTx compares the seller a close names with the one
// recorded on the hold. A close that names no seller always passes (it pays
// no seller). It returns the binding outcome for logs and metrics.
func checkRoutedCloseSellerTx(ctx context.Context, conn *sql.Conn, holdID string, in RoutedCloseInput) (string, error) {
	offerID := strings.TrimSpace(in.SupplierOfferID)
	sellerID := strings.TrimSpace(in.SellerAccountID)
	if offerID == "" && sellerID == "" {
		return RoutedSellerBindingNone, nil
	}
	requested := RoutedHoldSeller{
		HoldID:          holdID,
		SupplierOfferID: offerID,
		SellerAccountID: sellerID,
		PayoutAddress:   canonicalRoutedSellerPayoutAddress(in.SellerPayoutAddress),
	}
	bound, hasBound, err := scanRoutedHoldSellerTx(ctx, conn, holdID)
	if err != nil {
		return "", err
	}
	if !hasBound {
		if in.RequireSellerBinding {
			return "", &RoutedSellerMismatchError{HoldID: holdID, Reason: "unbound", Requested: requested}
		}
		return RoutedSellerBindingLegacy, nil
	}
	if reason := routedSellerDiff(bound, requested); reason != "" {
		return "", &RoutedSellerMismatchError{HoldID: holdID, Reason: reason, Bound: bound, Requested: requested}
	}
	return RoutedSellerBindingMatched, nil
}
