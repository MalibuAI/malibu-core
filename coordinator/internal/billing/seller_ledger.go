// Package billing: crypto-headroom seller earnings (held per track and trust level) and Base USDC payout ledger store.
package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/eip55"
)

const (
	// Only irreversible debitCryptoHeadroomTx spend accrues seller_earnings; each
	// earning matures after the hold of its seller's track and level at accrual
	// (0 for partners; seller_ledger.hold_hours for open sellers).
	MinSellerPayoutCredits                    int64 = 1_000_000 // $1.00 in micro-USD
	DefaultMaxSellerPayoutPerTxCredits        int64 = 250_000_000
	DefaultMaxSellerPayoutPerSeller24hCredits int64 = 500_000_000
	DefaultMaxSellerPayoutGlobal24hCredits    int64 = 5_000_000_000

	SellerPayoutStatusQueued    = "queued"
	SellerPayoutStatusSubmitted = "submitted"
	SellerPayoutStatusPaid      = "paid"
	SellerPayoutStatusFailed    = "failed"

	sellerLedgerTimeFormat = "2006-01-02T15:04:05.000000000Z"
)

func formatSellerLedgerTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(sellerLedgerTimeFormat)
}

func slErr(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("seller ledger: %s: %w", op, err)
}

func sellerLedgerSteps(fns ...func() error) error {
	for _, fn := range fns {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

var (
	ErrSellerLedgerInvalid               = errors.New("seller ledger: invalid")
	ErrSellerPayoutWalletRequired        = errors.New("seller ledger: wallet required")
	ErrSellerPayoutWalletMismatch        = errors.New("seller ledger: wallet mismatch")
	ErrSellerPayoutMinimumNotMet         = errors.New("seller ledger: below $1.00 minimum")
	ErrSellerPayoutInsufficientAvailable = errors.New("seller ledger: insufficient balance")
	ErrSellerPayoutAlreadyInFlight       = errors.New("seller ledger: payout in flight")
	ErrSellerPayoutVelocityExceeded      = errors.New("seller ledger: velocity exceeded")
	ErrSellerPayoutNotFound              = errors.New("seller ledger: payout not found")
	ErrSellerPayoutStateInvalid          = errors.New("seller ledger: invalid state")
	ErrSellerTransferVerifierUnavailable = errors.New("seller ledger: verifier unavailable")
	ErrSellerTransferVerificationFailed  = errors.New("seller ledger: verification failed")
	ErrSellerPayoutDuplicateTxHash       = errors.New("seller ledger: duplicate tx_hash")
	ErrSellerPayoutDuplicateNonce        = errors.New("seller ledger: duplicate tx_nonce")
	ErrSellerPayoutSelfDealing           = errors.New("seller ledger: self-dealing wallet")
	ErrSellerPayoutWalletLocked          = errors.New("seller ledger: payout wallet already bound")
	ErrSellerLedgerInvariant             = errors.New("seller ledger: invariant violation")
	ErrSellerWorkerLeaseLost             = errors.New("seller ledger: seller worker lease not held")
	ErrSellerWorkerPaused                = errors.New("seller ledger: seller worker paused by operator")
)

// BaseTransferVerifier queries confirmed Base mainnet block height and verifies
// USDC Transfer / tx-invalidation proofs (expectedCredits in 6-decimal micro-USD).
type BaseTransferVerifier interface {
	CurrentBlockNumber(ctx context.Context) (uint64, error)
	VerifyBaseUSDCTransfer(ctx context.Context, txHash, expectedFrom, expectedTo string, expectedCredits int64, minBlock uint64) (bool, error)
	VerifyBaseTxInvalidated(ctx context.Context, txHash, expectedFrom string, expectedNonce int64, cancelTxHash string, minBlock uint64) (bool, error)
}

type SellerPayoutLimits struct {
	MaxPerTxCredits        int64
	MaxPerSeller24hCredits int64
	MaxGlobal24hCredits    int64
}

func normalizeSellerPayoutLimits(lim SellerPayoutLimits) SellerPayoutLimits {
	if lim.MaxPerTxCredits <= 0 {
		lim.MaxPerTxCredits = DefaultMaxSellerPayoutPerTxCredits
	}
	if lim.MaxPerSeller24hCredits <= 0 {
		lim.MaxPerSeller24hCredits = DefaultMaxSellerPayoutPerSeller24hCredits
	}
	if lim.MaxGlobal24hCredits <= 0 {
		lim.MaxGlobal24hCredits = DefaultMaxSellerPayoutGlobal24hCredits
	}
	return lim
}

type SellerPayoutWallet struct {
	SellerAccountID string `json:"seller_account_id"`
	PayoutAddress   string `json:"payout_address"`
	UpdatedAtUTC    string `json:"updated_at_utc"`
}

type SellerEarning struct {
	EarningID       int64  `json:"earning_id"`
	ChargeID        int64  `json:"-"`
	HoldID          string `json:"-"`
	OfferID         string `json:"offer_id"`
	RequestID       string `json:"-"`
	SellerAccountID string `json:"seller_account_id"`
	AmountCredits   int64  `json:"amount_credits"`
	Matured         bool   `json:"matured"`
	CreatedAtUTC    string `json:"created_at_utc"`
	MatureAtUTC     string `json:"mature_at_utc"`
}

type SellerPayout struct {
	PayoutID        string `json:"payout_id"`
	SellerAccountID string `json:"seller_account_id"`
	PayoutAddress   string `json:"payout_address"`
	TreasuryAddress string `json:"-"`
	AmountCredits   int64  `json:"amount_credits"`
	MinBlockNumber  uint64 `json:"min_block_number,omitempty"`
	Status          string `json:"status"`
	Mode            string `json:"mode"`
	TxHash          string `json:"tx_hash,omitempty"`
	TxNonce         int64  `json:"-"`
	FailureReason   string `json:"-"`
	RequestedAtUTC  string `json:"requested_at_utc"`
	UpdatedAtUTC    string `json:"updated_at_utc"`
	PaidAtUTC       string `json:"paid_at_utc,omitempty"`
}

type SellerEarningsSummary struct {
	SellerAccountID  string              `json:"seller_account_id"`
	Wallet           *SellerPayoutWallet `json:"wallet,omitempty"`
	PendingCredits   int64               `json:"pending_credits"`
	AvailableCredits int64               `json:"available_credits"`
	TotalEarned      int64               `json:"total_earned_credits"`
	InFlightCredits  int64               `json:"in_flight_credits"`
	PaidCredits      int64               `json:"paid_credits"`
	ConvertedCredits int64               `json:"converted_credits,omitempty"`
	MinPayoutCredits int64               `json:"min_payout_credits"`
	HoldWindowHours  int                 `json:"hold_window_hours"`
	RecentEarnings   []SellerEarning     `json:"recent_earnings"`
	Track            string              `json:"track"`
	TrustLevel       *string             `json:"trust_level"`
	Frozen           bool                `json:"frozen"`
	FrozenReason     string              `json:"frozen_reason,omitempty"`
	NextMatureAtUTC  *string             `json:"next_mature_at_utc"`
	VoidedCredits    int64               `json:"voided_credits"`
	PayoutCap24h     int64               `json:"payout_cap_24h_credits"`
}

// SellerPayoutRequest specifies payout inputs (TreasuryAddress, MinBlockNumber=0 anchor, Now MUST be server-derived).
type SellerPayoutRequest struct {
	SellerAccountID, ExpectedPayoutAddress, TreasuryAddress, Mode string
	AmountCredits                                                 int64
	MinBlockNumber                                                uint64
	Verifier                                                      BaseTransferVerifier
	Limits                                                        SellerPayoutLimits
	Now                                                           time.Time
}

func (s *Store) ensureSellerLedgerTables(ctx context.Context) error {
	const q, idx, uidx, tr = `CREATE TABLE IF NOT EXISTS `, `CREATE INDEX IF NOT EXISTS `, `CREATE UNIQUE INDEX IF NOT EXISTS `, `CREATE TRIGGER IF NOT EXISTS `
	for _, stmt := range append([]string{
		q + `seller_payout_wallets (seller_account_id TEXT PRIMARY KEY,payout_address TEXT NOT NULL UNIQUE,updated_at_utc TEXT NOT NULL)`,
		uidx + `idx_seller_payout_wallets_addr_lower ON seller_payout_wallets(lower(payout_address))`,
		q + `seller_payout_wallet_history (seller_account_id TEXT NOT NULL,payout_address_lower TEXT NOT NULL,recorded_at_utc TEXT NOT NULL,PRIMARY KEY(seller_account_id,payout_address_lower))`,
		idx + `idx_seller_payout_wallet_history_addr ON seller_payout_wallet_history(payout_address_lower)`,
		q + `seller_earnings (earning_id INTEGER PRIMARY KEY AUTOINCREMENT,charge_id INTEGER NOT NULL UNIQUE,hold_id TEXT NOT NULL UNIQUE,offer_id TEXT NOT NULL,request_id TEXT NOT NULL,seller_account_id TEXT NOT NULL,amount_credits INTEGER NOT NULL CHECK(amount_credits>0),created_at_utc TEXT NOT NULL,mature_at_utc TEXT NOT NULL)`,
		idx + `idx_seller_earnings_account_mature ON seller_earnings(seller_account_id,mature_at_utc,earning_id DESC)`,
		tr + `seller_earnings_no_update BEFORE UPDATE ON seller_earnings BEGIN SELECT RAISE(ABORT,'seller_earnings append-only'); END`,
		tr + `seller_earnings_no_delete BEFORE DELETE ON seller_earnings BEGIN SELECT RAISE(ABORT,'seller_earnings append-only'); END`,
		q + `seller_payouts (payout_id TEXT PRIMARY KEY,seller_account_id TEXT NOT NULL,payout_address TEXT NOT NULL,treasury_address TEXT NOT NULL DEFAULT '',amount_credits INTEGER NOT NULL CHECK(amount_credits>0),min_block_number INTEGER NOT NULL DEFAULT 0,status TEXT NOT NULL CHECK(status IN ('queued','submitted','paid','failed')),mode TEXT NOT NULL DEFAULT 'sponsored' CHECK(mode IN ('sponsored','self_submit')),tx_hash TEXT NOT NULL DEFAULT '',tx_nonce INTEGER NOT NULL DEFAULT -1,failure_reason TEXT NOT NULL DEFAULT '',requested_at_utc TEXT NOT NULL,updated_at_utc TEXT NOT NULL,paid_at_utc TEXT NOT NULL DEFAULT '')`,
		idx + `idx_seller_payouts_account ON seller_payouts(seller_account_id,requested_at_utc DESC)`,
		idx + `idx_seller_payouts_global ON seller_payouts(status,requested_at_utc DESC)`,
		uidx + `idx_seller_payouts_tx_hash ON seller_payouts(lower(tx_hash)) WHERE tx_hash<>''`,
		uidx + `idx_seller_payouts_treasury_nonce ON seller_payouts(lower(treasury_address),tx_nonce) WHERE tx_nonce>=0 AND treasury_address<>''`,
		uidx + `idx_seller_payouts_inflight ON seller_payouts(seller_account_id) WHERE status IN ('queued','submitted')`,
		q + `seller_payout_tx_attempts (payout_id TEXT NOT NULL,tx_hash TEXT NOT NULL,recorded_at_utc TEXT NOT NULL,PRIMARY KEY(payout_id,tx_hash))`,
		uidx + `idx_seller_payout_tx_attempts_hash ON seller_payout_tx_attempts(lower(tx_hash))`,
		q + `seller_worker_leases (treasury TEXT PRIMARY KEY CHECK(treasury=lower(treasury)),holder_token TEXT NOT NULL,holder_host TEXT NOT NULL,holder_pid INTEGER NOT NULL,heartbeat_at_utc TEXT NOT NULL,acquired_at_utc TEXT NOT NULL,takeover_count INTEGER NOT NULL DEFAULT 0)`,
		q + `seller_worker_controls (treasury TEXT PRIMARY KEY CHECK(treasury=lower(treasury)),paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1)),nonce_floor INTEGER NOT NULL DEFAULT -1,actor TEXT NOT NULL DEFAULT '',reason TEXT NOT NULL DEFAULT '',updated_at_utc TEXT NOT NULL)`,
	}, append(append(sellerAccountDDL(), sellerVoidDDL()...), sellerCreditConversionDDL()...)...) {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return slErr("schema", err)
		}
	}
	return nil
}

// validateNonZeroEVMAddress rejects invalid, zero, burn, and Base USDC contract addresses.
var deniedBaseEVMAddresses = map[string]bool{
	zeroEVMAddress: true,
	"0x833589fcd6edb6e08f4c7c32d4f71b54bda02913": true,
	"0x000000000000000000000000000000000000dead": true,
	"0xdead000000000000000000000000000000000000": true,
}

func validateNonZeroEVMAddress(raw string) (string, error) {
	canonical, err := eip55.ParseAndCanonicalize(strings.TrimSpace(raw))
	if err != nil {
		return "", ErrSellerLedgerInvalid
	}
	if deniedBaseEVMAddresses[strings.ToLower(canonical)] {
		return "", ErrSellerLedgerInvalid
	}
	return canonical, nil
}

func ensureSellerPayoutWalletSafeTx(ctx context.Context, conn *sql.Conn, sa, addrIn string) error {
	addr := strings.ToLower(strings.TrimSpace(addrIn))
	const spw, spwh, awl, apw, pp, pdi = "seller_payout_wallets", "seller_payout_wallet_history", "account_wallet_links", "account_payout_wallets", "prepaid_payments", "prepaid_deposit_intents"
	for _, x := range []struct {
		t, w string
		a    []any
	}{
		{spw, `lower(payout_address)=? AND seller_account_id<>?`, []any{addr, sa}},
		{spwh, `payout_address_lower=? AND seller_account_id<>?`, []any{addr, sa}},
		{awl, `(lower(wallet_key)=? OR lower(wallet_address)=?) AND account_id<>?`, []any{addr, addr, sa}},
		{apw, `lower(wallet_address)=? AND account_id<>?`, []any{addr, sa}},
		{pp, `lower(payer)=? AND account_id<>?`, []any{addr, sa}},
		{pdi, `lower(sender_address)=? AND account_id<>?`, []any{addr, sa}},
	} {
		if err := sellerSelfDealCheckTx(ctx, conn, []string{x.t}, x.t+` WHERE `+x.w, x.a...); err != nil {
			return err
		}
	}
	const buyers = `SELECT DISTINCT rbc.account_id FROM seller_earnings se JOIN routed_charge_suppliers rcs ON rcs.charge_id=se.charge_id JOIN routed_billing_charges rbc ON rbc.charge_id=rcs.charge_id WHERE se.seller_account_id=?`
	if err := sellerSelfDealCheckTx(ctx, conn, []string{"account_closure_self_dealing", "routed_billing_charges", "routed_charge_suppliers"},
		`account_closure_self_dealing WHERE role='seller' AND payee_account_id=? AND closed_account_id IN (`+buyers+`)`, sa, sa); err != nil {
		return err
	}
	return sellerBuyersSelfDealTx(ctx, conn, sa, addr, buyers, sa)
}

// sellerSelfDealCheckTx returns ErrSellerPayoutSelfDealing if a row of body
// exists. Without any of the tables there is nothing to check.
func sellerSelfDealCheckTx(ctx context.Context, conn *sql.Conn, tables []string, body string, args ...any) error {
	if ok, err := sellerSelfDealTablesTx(ctx, conn, tables); err != nil || !ok {
		return err
	}
	if hit, err := txExists(ctx, conn, `SELECT EXISTS(SELECT 1 FROM `+body+`)`, args...); err != nil {
		return slErr("self-dealing", err)
	} else if hit {
		return ErrSellerPayoutSelfDealing
	}
	return nil
}

func sellerSelfDealTablesTx(ctx context.Context, conn *sql.Conn, tables []string) (bool, error) {
	n := 0
	for _, t := range tables {
		if ok, err := tableExistsTx(ctx, conn, t); err != nil {
			return false, err
		} else if ok {
			n++
		}
	}
	if n > 0 && n < len(tables) {
		return false, fmt.Errorf("seller ledger: incomplete schema (%d/%d)", n, len(tables))
	}
	return n == len(tables), nil
}

// sellerBuyersSelfDealTx returns ErrSellerPayoutSelfDealing if one of the
// buyers is the seller, or shares its GitHub user or a wallet. buyers selects
// their account IDs and takes buyersArg; addr is another wallet of the seller,
// or empty.
func sellerBuyersSelfDealTx(ctx context.Context, conn *sql.Conn, sa, addr, buyers string, buyersArg any) error {
	bIn := `account_id IN (` + buyers + `)`
	const rbc, rcs, spw, spwh, awl, apw, pp, pdi, agl = "routed_billing_charges", "routed_charge_suppliers", "seller_payout_wallets", "seller_payout_wallet_history", "account_wallet_links", "account_payout_wallets", "prepaid_payments", "prepaid_deposit_intents", "account_github_links"
	check := func(ts []string, body string, args ...any) error {
		return sellerSelfDealCheckTx(ctx, conn, ts, body, args...)
	}
	if err := check([]string{rbc, rcs}, `(`+buyers+`) b WHERE lower(b.account_id)=lower(?)`, buyersArg, sa); err != nil {
		return err
	}
	if err := check([]string{agl, rbc, rcs}, agl+` sgl JOIN `+agl+` bgl ON bgl.github_user_id=sgl.github_user_id WHERE sgl.account_id=? AND sgl.github_user_id>0 AND bgl.`+bIn, sa, buyersArg); err != nil {
		return err
	}
	sw, err := sellerAccountWalletsTx(ctx, conn, sa)
	if err != nil {
		return err
	}
	sw[addr] = true
	args, phs := []any{buyersArg}, []string(nil)
	for w := range sw {
		if w != "" {
			phs, args = append(phs, "?"), append(args, w)
		}
	}
	if len(phs) == 0 {
		return nil
	}
	ph, awlArgs := strings.Join(phs, ","), append(append([]any(nil), args...), args[1:]...)
	for _, x := range []struct {
		t, w string
		a    []any
	}{
		{pp, bIn + ` AND lower(payer) IN (` + ph + `)`, args},
		{apw, bIn + ` AND lower(wallet_address) IN (` + ph + `)`, args},
		{spw, `seller_account_id IN (` + buyers + `) AND lower(payout_address) IN (` + ph + `)`, args},
		{spwh, `seller_account_id IN (` + buyers + `) AND payout_address_lower IN (` + ph + `)`, args},
		{awl, bIn + ` AND (lower(wallet_key) IN (` + ph + `) OR lower(wallet_address) IN (` + ph + `))`, awlArgs},
		{pdi, bIn + ` AND lower(sender_address) IN (` + ph + `)`, args},
	} {
		if err := check([]string{x.t, rbc, rcs}, x.t+` WHERE `+x.w, x.a...); err != nil {
			return err
		}
	}
	if ok, err := sellerSelfDealTablesTx(ctx, conn, []string{"provider_ownership", "provider_payout_addresses"}); err != nil || !ok {
		return err
	}
	return check([]string{agl, rbc, rcs}, agl+` agl JOIN provider_ownership po ON po.github_user_id=agl.github_user_id JOIN provider_payout_addresses ppa ON ppa.provider_id=po.provider_id WHERE agl.`+bIn+` AND lower(ppa.address) IN (`+ph+`)`, args...)
}

func sellerAccountWalletsTx(ctx context.Context, c *sql.Conn, acct string) (map[string]bool, error) {
	raw, err := accountVerifiedWalletsTx(ctx, c, acct)
	if err != nil {
		return nil, err
	}
	ws := make(map[string]bool, len(raw))
	add := func(w string) {
		if n := strings.ToLower(strings.TrimSpace(w)); n != "" {
			ws[n] = true
		}
	}
	for w := range raw {
		add(w)
	}
	addQ := func(query string) error {
		rows, err := c.QueryContext(ctx, query, acct)
		if err != nil {
			return slErr("seller wallets", err)
		}
		defer rows.Close()
		for rows.Next() {
			var w string
			if err := rows.Scan(&w); err != nil {
				return slErr("scan wallet", err)
			}
			add(w)
		}
		return slErr("iter wallets", rows.Err())
	}
	for _, tq := range []struct{ t, q string }{
		{"", `SELECT DISTINCT lower(payout_address) FROM seller_payout_wallets WHERE seller_account_id=?`},
		{"seller_payout_wallet_history", `SELECT DISTINCT payout_address_lower FROM seller_payout_wallet_history WHERE seller_account_id=?`},
		{"prepaid_deposit_intents", `SELECT DISTINCT lower(sender_address) FROM prepaid_deposit_intents WHERE account_id=? AND sender_address<>''`},
	} {
		if tq.t != "" {
			if has, err := tableExistsTx(ctx, c, tq.t); err != nil || !has {
				if err != nil {
					return nil, err
				}
				continue
			}
		}
		if err := addQ(tq.q); err != nil {
			return nil, err
		}
	}
	return ws, nil
}

func validateTxHashHex(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(s, "0x") || len(s) != 66 {
		return "", ErrSellerLedgerInvalid
	}
	if _, err := hex.DecodeString(s[2:]); err != nil {
		return "", ErrSellerLedgerInvalid
	}
	return s, nil
}

func newSellerPayoutID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", slErr("id", err)
	}
	return "sp_" + hex.EncodeToString(raw[:]), nil
}

func accrueSellerEarningTx(ctx context.Context, c *sql.Conn, chargeID int64, holdID, offerID, requestID, sa string, amt int64, ts time.Time) error {
	sa, offerID, requestID, holdID = strings.TrimSpace(sa), strings.TrimSpace(offerID), strings.TrimSpace(requestID), strings.TrimSpace(holdID)
	if amt <= 0 {
		return nil
	}
	if chargeID <= 0 || holdID == "" || offerID == "" || requestID == "" || sa == "" {
		return fmt.Errorf("%w: attribution", ErrSellerLedgerInvalid)
	}
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	acct, err := getSellerAccountTx(ctx, c, sa)
	if err != nil {
		return err
	}
	pol, err := sellerLedgerPolicyTx(ctx, c)
	if err != nil {
		return err
	}
	// The hold is fixed at accrual: later track, level or config changes never rewrite it.
	cr, mat := formatSellerLedgerTime(ts), formatSellerLedgerTime(ts.Add(sellerHoldFor(pol, acct)))
	if _, err := c.ExecContext(ctx, `INSERT INTO seller_earnings (charge_id,hold_id,offer_id,request_id,seller_account_id,amount_credits,created_at_utc,mature_at_utc) VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(hold_id) DO NOTHING`,
		chargeID, holdID, offerID, requestID, sa, amt, cr, mat); err != nil {
		return slErr("insert earning", err)
	}
	return nil
}

func checkSellerNoInFlightTx(ctx context.Context, c *sql.Conn, sa string) error {
	if hit, err := txExists(ctx, c, `SELECT EXISTS(SELECT 1 FROM seller_payouts WHERE seller_account_id=? AND status IN ('queued','submitted'))`, sa); err != nil {
		return slErr("in-flight", err)
	} else if hit {
		return ErrSellerPayoutAlreadyInFlight
	}
	return nil
}

// BindSellerPayoutWallet validates and saves the Coordinator-authoritative Base payout wallet.
// A wallet binds once: binding the same address again returns the stored row unchanged, and a
// different address is refused with ErrSellerPayoutWalletLocked (a leaked seller credential
// cannot redirect payouts). Changing a bound wallet is an operator action outside this API.
func (s *Store) BindSellerPayoutWallet(ctx context.Context, sellerAccountID, rawPayoutAddress string, now time.Time) (SellerPayoutWallet, error) {
	sa := strings.TrimSpace(sellerAccountID)
	if sa == "" {
		return SellerPayoutWallet{}, ErrSellerLedgerInvalid
	}
	canon, err := validateNonZeroEVMAddress(rawPayoutAddress)
	if err != nil {
		return SellerPayoutWallet{}, err
	}
	stamp := formatSellerLedgerTime(now)
	var out SellerPayoutWallet
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if cur, err := getSellerPayoutWalletTx(ctx, conn, sa); err != nil {
			return err
		} else if cur != nil && cur.PayoutAddress != "" {
			if !strings.EqualFold(cur.PayoutAddress, canon) {
				return ErrSellerPayoutWalletLocked
			}
			out = *cur
			return nil
		}
		if err := checkSellerNoInFlightTx(ctx, conn, sa); err != nil {
			return err
		}
		if err := ensureSellerPayoutWalletSafeTx(ctx, conn, sa, canon); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `INSERT INTO seller_payout_wallets (seller_account_id,payout_address,updated_at_utc) VALUES (?,?,?) ON CONFLICT(seller_account_id) DO UPDATE SET payout_address=excluded.payout_address,updated_at_utc=excluded.updated_at_utc WHERE seller_payout_wallets.payout_address=''`,
			sa, canon, stamp)
		if err != nil {
			if msg := err.Error(); strings.Contains(msg, "seller_payout_wallets.payout_address") || strings.Contains(msg, "idx_seller_payout_wallets_addr_lower") {
				return ErrSellerPayoutSelfDealing
			}
			return slErr("upsert wallet", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return slErr("upsert wallet", err)
		} else if n == 0 { // a non-empty address is already stored: never report a bind that did not happen
			return ErrSellerPayoutWalletLocked
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO seller_payout_wallet_history (seller_account_id,payout_address_lower,recorded_at_utc) VALUES (?,?,?)`,
			sa, strings.ToLower(canon), stamp); err != nil {
			return slErr("wallet history", err)
		}
		out = SellerPayoutWallet{SellerAccountID: sa, PayoutAddress: canon, UpdatedAtUTC: stamp}
		return nil
	})
	return out, err
}

// precheckSellerPayout runs the cheap read-only refusals (no wallet, wallet mismatch, payout
// already in flight, balance under the minimum) before RequestSellerPayout pays for a Base RPC
// call. It is advisory: the write transaction re-checks every condition.
func (s *Store) precheckSellerPayout(ctx context.Context, sa, expAddr string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return slErr("precheck tx", err)
	}
	defer func() { _ = tx.Rollback() }()
	w, err := getSellerPayoutWalletTx(ctx, tx, sa)
	switch {
	case err != nil:
		return err
	case w == nil || w.PayoutAddress == "":
		return ErrSellerPayoutWalletRequired
	case expAddr != "" && !strings.EqualFold(w.PayoutAddress, expAddr):
		return ErrSellerPayoutWalletMismatch
	}
	if acct, err := getSellerAccountTx(ctx, tx, sa); err != nil {
		return err
	} else if acct.Frozen {
		return ErrSellerFrozen
	}
	_, avail, _, inFl, _, err := sellerBalancesTx(ctx, tx, sa, now)
	switch {
	case err != nil:
		return err
	case inFl > 0:
		return ErrSellerPayoutAlreadyInFlight
	case avail < MinSellerPayoutCredits:
		return ErrSellerPayoutMinimumNotMet
	}
	return nil
}

func getSellerPayoutWalletTx(ctx context.Context, q allowanceDB, sa string) (*SellerPayoutWallet, error) {
	var w SellerPayoutWallet
	err := q.QueryRowContext(ctx, `SELECT seller_account_id,payout_address,updated_at_utc FROM seller_payout_wallets WHERE seller_account_id=?`, sa).Scan(&w.SellerAccountID, &w.PayoutAddress, &w.UpdatedAtUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, slErr("wallet", err)
	}
	return &w, nil
}

func sellerBalancesTx(ctx context.Context, q allowanceDB, sa string, now time.Time) (pend, avail, tot, inFl, paid int64, err error) {
	b, err := sellerBalancesFullTx(ctx, q, sa, now)
	return b.Pending, b.Available, b.Total, b.InFlight, b.Paid, err
}

// sellerBalances is a seller's balance split. Voids are allocated to earning
// rows; Pending and Matured count only unvoided credit, and
// in_flight + paid + converted <= Matured.
type sellerBalances struct {
	Pending, Available, Total, InFlight, Paid, Converted, Voided, Matured int64
}

func sellerBalancesFullTx(ctx context.Context, q allowanceDB, sa string, now time.Time) (sellerBalances, error) {
	var b sellerBalances
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN v.mature_at_utc>?2 THEN v.amount_credits-COALESCE(v.amt,0) ELSE 0 END),0),COALESCE(SUM(CASE WHEN v.mature_at_utc<=?2 THEN v.amount_credits-COALESCE(v.amt,0) ELSE 0 END),0),COALESCE(SUM(v.amount_credits),0),COALESCE(SUM(COALESCE(v.amt,0)),0) FROM (SELECT e.mature_at_utc,e.amount_credits,(SELECT SUM(a.amount_credits) FROM seller_void_allocations a WHERE a.earning_id=e.earning_id) amt FROM seller_earnings e WHERE e.seller_account_id=?1) v`, sa, formatSellerLedgerTime(now)).Scan(&b.Pending, &b.Matured, &b.Total, &b.Voided); err != nil {
		return b, slErr("earnings", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN status IN ('queued','submitted') THEN amount_credits ELSE 0 END),0),COALESCE(SUM(CASE WHEN status='paid' THEN amount_credits ELSE 0 END),0) FROM seller_payouts WHERE seller_account_id=?1`, sa).Scan(&b.InFlight, &b.Paid); err != nil {
		return b, slErr("payouts", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount_credits),0) FROM seller_credit_conversions WHERE seller_account_id=?1`, sa).Scan(&b.Converted); err != nil {
		return b, slErr("conversions", err)
	}
	if b.InFlight+b.Paid+b.Converted > b.Matured {
		return sellerBalances{}, fmt.Errorf("%w: %s unvoided mat=%d < in_flight=%d + paid=%d + converted=%d", ErrSellerLedgerInvariant, sa, b.Matured, b.InFlight, b.Paid, b.Converted)
	}
	b.Available = b.Matured - b.InFlight - b.Paid - b.Converted
	return b, nil
}

func clampSellerListLimit(limit int) int {
	if limit <= 0 || limit > 200 {
		return 50
	}
	return limit
}

func scanSellerEarning(scan func(...any) error) (SellerEarning, error) {
	var e SellerEarning
	var m int
	err := scan(&e.EarningID, &e.ChargeID, &e.HoldID, &e.OfferID, &e.RequestID, &e.SellerAccountID, &e.AmountCredits, &m, &e.CreatedAtUTC, &e.MatureAtUTC)
	e.Matured = m == 1
	return e, err
}

// GetSellerEarningsSummary returns seller balances and recent immutable earnings.
func (s *Store) GetSellerEarningsSummary(ctx context.Context, sa string, limit int, now time.Time) (SellerEarningsSummary, error) {
	if sa = strings.TrimSpace(sa); sa == "" {
		return SellerEarningsSummary{}, ErrSellerLedgerInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	limit = clampSellerListLimit(limit)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SellerEarningsSummary{}, slErr("read tx", err)
	}
	defer func() { _ = tx.Rollback() }()
	var w *SellerPayoutWallet
	var b sellerBalances
	var acct SellerAccount
	var pol SellerLedgerPublicConfig
	var next sql.NullString
	if err := sellerLedgerSteps(
		func() error { w, err = getSellerPayoutWalletTx(ctx, tx, sa); return err },
		func() error { b, err = sellerBalancesFullTx(ctx, tx, sa, now); return err },
		func() error { acct, err = getSellerAccountTx(ctx, tx, sa); return err },
		func() error { pol, err = sellerLedgerPolicyTx(ctx, tx); return err },
		func() error {
			return slErr("next mature", tx.QueryRowContext(ctx, `SELECT MIN(e.mature_at_utc) FROM seller_earnings e WHERE e.seller_account_id=? AND e.mature_at_utc>? AND e.amount_credits>COALESCE((SELECT SUM(a.amount_credits) FROM seller_void_allocations a WHERE a.earning_id=e.earning_id),0)`, sa, formatSellerLedgerTime(now)).Scan(&next))
		},
	); err != nil {
		return SellerEarningsSummary{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT earning_id,charge_id,hold_id,offer_id,request_id,seller_account_id,amount_credits,CASE WHEN mature_at_utc<=?2 THEN 1 ELSE 0 END,created_at_utc,mature_at_utc FROM seller_earnings WHERE seller_account_id=?1 ORDER BY earning_id DESC LIMIT ?3`, sa, formatSellerLedgerTime(now), limit)
	if err != nil {
		return SellerEarningsSummary{}, slErr("earnings", err)
	}
	defer rows.Close()
	es := []SellerEarning{}
	for rows.Next() {
		e, err := scanSellerEarning(rows.Scan)
		if err != nil {
			return SellerEarningsSummary{}, slErr("scan earning", err)
		}
		es = append(es, e)
	}
	if err := sellerLedgerSteps(
		func() error { return slErr("iter earnings", rows.Err()) },
		func() error { _ = rows.Close(); return slErr("commit", tx.Commit()) },
	); err != nil {
		return SellerEarningsSummary{}, err
	}
	out := SellerEarningsSummary{SellerAccountID: sa, Wallet: w, PendingCredits: b.Pending, AvailableCredits: b.Available, TotalEarned: b.Total, InFlightCredits: b.InFlight, PaidCredits: b.Paid, ConvertedCredits: b.Converted, VoidedCredits: b.Voided, MinPayoutCredits: MinSellerPayoutCredits, HoldWindowHours: int(sellerHoldFor(pol, acct) / time.Hour), RecentEarnings: es,
		Track: acct.Track, TrustLevel: acct.TrustLevel, Frozen: acct.Frozen, FrozenReason: acct.FrozenReason, PayoutCap24h: sellerPayoutCap24hFor(pol, acct, DefaultMaxSellerPayoutPerSeller24hCredits)}
	if next.Valid {
		out.NextMatureAtUTC = strPtr(next.String)
	}
	return out, nil
}

const sellerPayoutCols = `payout_id,seller_account_id,payout_address,treasury_address,amount_credits,min_block_number,status,mode,tx_hash,tx_nonce,failure_reason,requested_at_utc,updated_at_utc,paid_at_utc`

func scanSellerPayoutRow(scan func(...any) error) (SellerPayout, error) {
	var p SellerPayout
	return p, scan(&p.PayoutID, &p.SellerAccountID, &p.PayoutAddress, &p.TreasuryAddress, &p.AmountCredits, &p.MinBlockNumber, &p.Status, &p.Mode, &p.TxHash, &p.TxNonce, &p.FailureReason, &p.RequestedAtUTC, &p.UpdatedAtUTC, &p.PaidAtUTC)
}

func (s *Store) GetSellerPayout(ctx context.Context, sa, pid string) (SellerPayout, error) {
	if sa, pid = strings.TrimSpace(sa), strings.TrimSpace(pid); sa == "" || pid == "" {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	p, err := scanSellerPayoutRow(s.db.QueryRowContext(ctx, `SELECT `+sellerPayoutCols+` FROM seller_payouts WHERE payout_id=? AND seller_account_id=?`, pid, sa).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return SellerPayout{}, ErrSellerPayoutNotFound
	}
	if err != nil {
		return SellerPayout{}, slErr("payout", err)
	}
	return p, nil
}

func (s *Store) ListSellerPayouts(ctx context.Context, sa string, limit int) ([]SellerPayout, error) {
	if sa = strings.TrimSpace(sa); sa == "" {
		return nil, ErrSellerLedgerInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+sellerPayoutCols+` FROM seller_payouts WHERE seller_account_id=? ORDER BY requested_at_utc DESC,payout_id DESC LIMIT ?`, sa, clampSellerListLimit(limit))
	if err != nil {
		return nil, slErr("payouts", err)
	}
	defer rows.Close()
	out := make([]SellerPayout, 0)
	for rows.Next() {
		p, err := scanSellerPayoutRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RequestSellerPayout reserves matured earnings into a 'queued' Base payout anchored at curBlk.
func (s *Store) RequestSellerPayout(ctx context.Context, in SellerPayoutRequest) (SellerPayout, error) {
	sa, mode := strings.TrimSpace(in.SellerAccountID), strings.TrimSpace(in.Mode)
	if mode == "" {
		mode = "sponsored"
	}
	if sa == "" || (mode != "sponsored" && mode != "self_submit") {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	lim, nowStamp, cutoff24h := normalizeSellerPayoutLimits(in.Limits), formatSellerLedgerTime(in.Now), formatSellerLedgerTime(in.Now.Add(-24*time.Hour))
	if strings.TrimSpace(in.TreasuryAddress) == "" || in.Verifier == nil {
		return SellerPayout{}, ErrSellerTransferVerifierUnavailable
	}
	trAddr, err := validateNonZeroEVMAddress(in.TreasuryAddress)
	if err != nil {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	var expAddr string
	if strings.TrimSpace(in.ExpectedPayoutAddress) != "" {
		if expAddr, err = validateNonZeroEVMAddress(in.ExpectedPayoutAddress); err != nil {
			return SellerPayout{}, err
		}
	}
	if in.AmountCredits < 0 {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	if in.AmountCredits > 0 && in.AmountCredits < MinSellerPayoutCredits {
		return SellerPayout{}, ErrSellerPayoutMinimumNotMet
	}
	if err := s.precheckSellerPayout(ctx, sa, expAddr, in.Now); err != nil {
		return SellerPayout{}, err
	}
	curBlk, err := in.Verifier.CurrentBlockNumber(ctx)
	if err != nil || curBlk == 0 {
		return SellerPayout{}, ErrSellerTransferVerifierUnavailable
	}
	minBlk := in.MinBlockNumber
	if minBlk == 0 {
		minBlk = curBlk
	} else if minBlk != curBlk {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	var out SellerPayout
	err = s.withImmediateTx(ctx, func(c *sql.Conn) error {
		w, err := getSellerPayoutWalletTx(ctx, c, sa)
		if err != nil {
			return err
		}
		if w == nil || w.PayoutAddress == "" {
			return ErrSellerPayoutWalletRequired
		}
		if expAddr != "" && !strings.EqualFold(w.PayoutAddress, expAddr) {
			return ErrSellerPayoutWalletMismatch
		}
		if strings.EqualFold(trAddr, w.PayoutAddress) {
			return ErrSellerLedgerInvalid
		}
		var s24, g24, avail int64
		acct, err := getSellerAccountTx(ctx, c, sa)
		if err != nil {
			return err
		}
		if acct.Frozen {
			return ErrSellerFrozen
		}
		pol, err := sellerLedgerPolicyTx(ctx, c)
		if err != nil {
			return err
		}
		if pol.invalid {
			return ErrSellerAccountsUnavailable
		}
		if err := sellerLedgerSteps(
			func() error { return ensureSellerPayoutWalletSafeTx(ctx, c, sa, w.PayoutAddress) },
			func() error { return checkSellerNoInFlightTx(ctx, c, sa) },
			func() error {
				_, avail, _, _, _, err = sellerBalancesTx(ctx, c, sa, in.Now)
				return err
			},
		); err != nil {
			return err
		}
		if err := c.QueryRowContext(ctx, `SELECT COALESCE((SELECT SUM(amount_credits) FROM seller_payouts WHERE seller_account_id=?1 AND status IN ('queued','submitted','paid') AND requested_at_utc>=?2),0),COALESCE((SELECT SUM(amount_credits) FROM seller_payouts WHERE status IN ('queued','submitted','paid') AND requested_at_utc>=?2),0)`, sa, cutoff24h).Scan(&s24, &g24); err != nil {
			return slErr("24h", err)
		}
		sellerLeft, globalLeft := sellerPayoutCap24hFor(pol, acct, lim.MaxPerSeller24hCredits)-s24, lim.MaxGlobal24hCredits-g24
		amt := in.AmountCredits
		if amt == 0 { // "all available": as much as the per-tx and 24-hour caps allow now
			amt = max(0, min(avail, lim.MaxPerTxCredits, sellerLeft, globalLeft))
			if amt < MinSellerPayoutCredits && avail >= MinSellerPayoutCredits {
				return ErrSellerPayoutVelocityExceeded
			}
		}
		if amt < 0 {
			return ErrSellerLedgerInvalid
		}
		if avail < MinSellerPayoutCredits || amt < MinSellerPayoutCredits {
			return ErrSellerPayoutMinimumNotMet
		}
		if amt > avail {
			return ErrSellerPayoutInsufficientAvailable
		}
		if amt > lim.MaxPerTxCredits || amt > sellerLeft || amt > globalLeft {
			return ErrSellerPayoutVelocityExceeded
		}
		pid, err := newSellerPayoutID()
		if err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO seller_payouts (`+sellerPayoutCols+`) VALUES (?,?,?,?,?,?,'queued',?,'',-1,'',?,?,'')`,
			pid, sa, w.PayoutAddress, trAddr, amt, int64(minBlk), mode, nowStamp, nowStamp); err != nil {
			return slErr("insert payout", err)
		}
		out = SellerPayout{PayoutID: pid, SellerAccountID: sa, PayoutAddress: w.PayoutAddress, TreasuryAddress: trAddr, AmountCredits: amt, MinBlockNumber: minBlk, Status: SellerPayoutStatusQueued, Mode: mode, TxNonce: -1, RequestedAtUTC: nowStamp, UpdatedAtUTC: nowStamp}
		return nil
	})
	return out, err
}

func scanSellerPayoutTx(ctx context.Context, q allowanceDB, payoutID string) (SellerPayout, error) {
	p, err := scanSellerPayoutRow(q.QueryRowContext(ctx, `SELECT `+sellerPayoutCols+` FROM seller_payouts WHERE payout_id = ?`, payoutID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return SellerPayout{}, ErrSellerPayoutNotFound
	}
	if err != nil {
		return SellerPayout{}, slErr("lookup payout", err)
	}
	return p, nil
}

func txExists(ctx context.Context, q allowanceDB, query string, args ...any) (bool, error) {
	var hit int
	if err := q.QueryRowContext(ctx, query, args...).Scan(&hit); err != nil {
		return false, err
	}
	return hit == 1, nil
}

func checkSellerPayoutTxHashUnusedTx(ctx context.Context, c *sql.Conn, excl, ntx string) error {
	run := func(q string, args ...any) error {
		if hit, err := txExists(ctx, c, q, args...); err != nil {
			return slErr("tx hash", err)
		} else if hit {
			return ErrSellerPayoutDuplicateTxHash
		}
		return nil
	}
	for _, q := range []struct {
		s string
		a []any
	}{
		{`SELECT EXISTS(SELECT 1 FROM prepaid_payments WHERE lower(tx_hash)=?1 OR lower(tx_hash) LIKE ('base_hd:'||?1||':%'))`, []any{ntx}},
		{`SELECT EXISTS(SELECT 1 FROM seller_payout_tx_attempts WHERE lower(tx_hash)=? AND payout_id<>?)`, []any{ntx, excl}},
		{`SELECT EXISTS(SELECT 1 FROM seller_payouts WHERE lower(tx_hash)=? AND payout_id<>?)`, []any{ntx, excl}},
	} {
		if err := run(q.s, q.a...); err != nil {
			return err
		}
	}
	if has, err := tableExistsTx(ctx, c, "payout_attempts"); err != nil {
		return err
	} else if has {
		return run(`SELECT EXISTS(SELECT 1 FROM payout_attempts WHERE tx_hash IS NOT NULL AND lower(tx_hash)=?)`, ntx)
	}
	return nil
}

func (s *Store) withPayoutTx(ctx context.Context, pid string, fn func(*sql.Conn, SellerPayout) (bool, error)) (SellerPayout, error) {
	var out SellerPayout
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		cur, err := scanSellerPayoutTx(ctx, c, pid)
		if err != nil {
			return err
		}
		done, err := fn(c, cur)
		if err != nil || done {
			if done {
				out = cur
			}
			return err
		}
		out, err = scanSellerPayoutTx(ctx, c, pid)
		return err
	})
	return out, err
}

func execSellerPayoutUpdate(ctx context.Context, c *sql.Conn, q string, args ...any) error {
	res, err := c.ExecContext(ctx, q, args...)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "idx_seller_payouts_treasury_nonce") {
			return ErrSellerPayoutDuplicateNonce
		}
		if strings.Contains(msg, "seller_payouts.tx_hash") || strings.Contains(msg, "idx_seller_payouts_tx_hash") {
			return ErrSellerPayoutDuplicateTxHash
		}
		return slErr("update payout", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrSellerPayoutStateInvalid
	}
	return nil
}

func (s *Store) MarkSellerPayoutSubmitted(ctx context.Context, pid, txHash string, nonce int64, now time.Time) (SellerPayout, error) {
	return s.markSellerPayoutSubmitted(ctx, pid, txHash, nonce, now, "")
}

// MarkSellerPayoutSubmittedLeased is MarkSellerPayoutSubmitted for the
// sponsored worker: inside the same write transaction it requires leaseToken
// to hold the row's treasury lease, so a worker that lost the lease can never
// persist (and therefore never broadcast) a treasury nonce.
func (s *Store) MarkSellerPayoutSubmittedLeased(ctx context.Context, pid, txHash string, nonce int64, now time.Time, leaseToken string) (SellerPayout, error) {
	if strings.TrimSpace(leaseToken) == "" {
		return SellerPayout{}, ErrSellerWorkerLeaseLost
	}
	return s.markSellerPayoutSubmitted(ctx, pid, txHash, nonce, now, leaseToken)
}

func (s *Store) markSellerPayoutSubmitted(ctx context.Context, pid, txHash string, nonce int64, now time.Time, leaseToken string) (SellerPayout, error) {
	pid = strings.TrimSpace(pid)
	ntx, err := validateTxHashHex(txHash)
	if err != nil || pid == "" || nonce < 0 {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	st := formatSellerLedgerTime(now)
	return s.withPayoutTx(ctx, pid, func(c *sql.Conn, cur SellerPayout) (bool, error) {
		if cur.Status == SellerPayoutStatusSubmitted && strings.EqualFold(cur.TxHash, ntx) && cur.TxNonce == nonce {
			return true, nil
		}
		if cur.Status != SellerPayoutStatusQueued {
			return false, ErrSellerPayoutStateInvalid
		}
		if cur.TreasuryAddress == "" {
			return false, ErrSellerTransferVerifierUnavailable
		}
		if err := sellerLedgerSteps(
			func() error {
				if leaseToken == "" {
					return nil
				}
				return checkSellerWorkerLeaseTx(ctx, c, cur.TreasuryAddress, leaseToken)
			},
			func() error { _, _, _, _, _, err := sellerBalancesTx(ctx, c, cur.SellerAccountID, now); return err },
			func() error {
				if a, err := getSellerAccountTx(ctx, c, cur.SellerAccountID); err != nil || !a.Frozen {
					return err
				}
				return ErrSellerFrozen
			},
			func() error { return ensureSellerPayoutWalletSafeTx(ctx, c, cur.SellerAccountID, cur.PayoutAddress) },
			func() error { return checkTreasuryNonceUnusedTx(ctx, c, cur.TreasuryAddress, nonce) },
			func() error { return recordSellerPayoutAttemptTx(ctx, c, pid, ntx, st) },
		); err != nil {
			return false, err
		}
		return false, execSellerPayoutUpdate(ctx, c, `UPDATE seller_payouts SET status='submitted',tx_hash=?,tx_nonce=?,updated_at_utc=? WHERE payout_id=? AND status='queued'`, ntx, nonce, st, pid)
	})
}

func checkTreasuryNonceUnusedTx(ctx context.Context, c *sql.Conn, tr string, nonce int64) error {
	var cols int
	if err := c.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('payout_attempts') WHERE name IN ('from_address','nonce')`).Scan(&cols); err != nil {
		return slErr("pa cols", err)
	}
	if cols < 2 {
		return nil
	}
	if hit, err := txExists(ctx, c, `SELECT EXISTS(SELECT 1 FROM payout_attempts WHERE lower(from_address)=? AND nonce=?)`, strings.ToLower(tr), nonce); err != nil {
		return slErr("pa nonce", err)
	} else if hit {
		return ErrSellerPayoutDuplicateNonce
	}
	return nil
}

func recordSellerPayoutAttemptTx(ctx context.Context, c *sql.Conn, pid, ntx, st string) error {
	if err := checkSellerPayoutTxHashUnusedTx(ctx, c, "", ntx); err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, `INSERT INTO seller_payout_tx_attempts (payout_id,tx_hash,recorded_at_utc) VALUES (?,?,?)`, pid, ntx, st); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			return ErrSellerPayoutDuplicateTxHash
		}
		return slErr("tx attempt", err)
	}
	return nil
}

func (s *Store) FailSellerPayoutAndRelease(ctx context.Context, pid, rsn string, now time.Time) (SellerPayout, error) {
	pid, rsn = strings.TrimSpace(pid), strings.TrimSpace(rsn)
	if pid == "" {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	st := formatSellerLedgerTime(now)
	return s.withPayoutTx(ctx, pid, func(c *sql.Conn, cur SellerPayout) (bool, error) {
		if cur.Status == SellerPayoutStatusFailed && cur.TxHash == "" && cur.FailureReason == rsn {
			return true, nil
		}
		if cur.Status != SellerPayoutStatusQueued {
			return false, ErrSellerPayoutStateInvalid
		}
		return false, execSellerPayoutUpdate(ctx, c, `UPDATE seller_payouts SET status='failed',failure_reason=?,updated_at_utc=? WHERE payout_id=? AND status='queued'`, rsn, st, pid)
	})
}

func (s *Store) MarkSellerPayoutPaid(ctx context.Context, payoutID, expectedFrom, txHash string, now time.Time, verifier BaseTransferVerifier) (SellerPayout, error) {
	return s.finalizeSellerPayoutPaid(ctx, payoutID, expectedFrom, txHash, "", now, verifier, false)
}

func (s *Store) OperatorReconcileSettledSelfDealingPaid(ctx context.Context, payoutID, expectedFrom, txHash, operatorReason string, now time.Time, verifier BaseTransferVerifier) (SellerPayout, error) {
	rsn := strings.TrimSpace(operatorReason)
	if rsn == "" {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	return s.finalizeSellerPayoutPaid(ctx, payoutID, expectedFrom, txHash, "operator_reconciled:"+rsn, now, verifier, true)
}

func checkTreasuryMatch(cur SellerPayout, expectedFrom string) (string, error) {
	if cur.TreasuryAddress == "" {
		return "", ErrSellerTransferVerifierUnavailable
	}
	if exp := strings.TrimSpace(expectedFrom); exp != "" && !strings.EqualFold(cur.TreasuryAddress, exp) {
		return "", ErrSellerPayoutStateInvalid
	}
	return cur.TreasuryAddress, nil
}

func submittedPayoutFrom(cur SellerPayout, expectedFrom string) (string, error) {
	if cur.Status != SellerPayoutStatusSubmitted || cur.TxHash == "" {
		return "", ErrSellerPayoutStateInvalid
	}
	tr, err := checkTreasuryMatch(cur, expectedFrom)
	if err != nil {
		return "", err
	}
	if cur.MinBlockNumber == 0 {
		return "", ErrSellerTransferVerificationFailed
	}
	return tr, nil
}

func (s *Store) OperatorReleaseDroppedSubmittedPayout(ctx context.Context, payoutID, expectedFrom, cancelTxHash, operatorReason string, now time.Time, verifier BaseTransferVerifier) (SellerPayout, error) {
	pid, opRsn := strings.TrimSpace(payoutID), strings.TrimSpace(operatorReason)
	if pid == "" || opRsn == "" {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	var nc string
	if strings.TrimSpace(cancelTxHash) != "" {
		var err error
		if nc, err = validateTxHashHex(cancelTxHash); err != nil {
			return SellerPayout{}, ErrSellerLedgerInvalid
		}
	}
	if verifier == nil {
		return SellerPayout{}, ErrSellerTransferVerifierUnavailable
	}
	cur, err := scanSellerPayoutTx(ctx, s.db, pid)
	if err != nil {
		return SellerPayout{}, err
	}
	wf, err := submittedPayoutFrom(cur, expectedFrom)
	if err != nil {
		return SellerPayout{}, err
	}
	if nc != "" && (cur.Mode != "sponsored" || cur.TxNonce < 0 || strings.EqualFold(cur.TxHash, nc)) {
		return SellerPayout{}, ErrSellerPayoutStateInvalid
	}
	att, err := listSellerPayoutAttemptHashesTx(ctx, s.db, pid, cur.TxHash)
	if err != nil {
		return SellerPayout{}, err
	}
	if len(att) != 1 {
		return SellerPayout{}, ErrSellerPayoutStateInvalid
	}
	if ok, vErr := verifier.VerifyBaseTxInvalidated(ctx, att[0], wf, cur.TxNonce, nc, cur.MinBlockNumber); vErr != nil {
		return SellerPayout{}, fmt.Errorf("%w: %v", ErrSellerTransferVerifierUnavailable, vErr)
	} else if !ok {
		return SellerPayout{}, ErrSellerTransferVerificationFailed
	}
	st, rsn := formatSellerLedgerTime(now), "operator_dropped_released:"+opRsn
	return s.withPayoutTx(ctx, pid, func(c *sql.Conn, l SellerPayout) (bool, error) {
		if l.Status != SellerPayoutStatusSubmitted || !strings.EqualFold(l.TxHash, cur.TxHash) || l.TxNonce != cur.TxNonce {
			return false, ErrSellerPayoutStateInvalid
		}
		if la, err := listSellerPayoutAttemptHashesTx(ctx, c, pid, l.TxHash); err != nil {
			return false, err
		} else if len(la) != 1 || la[0] != att[0] {
			return false, ErrSellerPayoutStateInvalid
		}
		if nc != "" {
			if err := recordSellerPayoutAttemptTx(ctx, c, pid, nc, st); err != nil {
				return false, err
			}
		}
		return false, execSellerPayoutUpdate(ctx, c, `UPDATE seller_payouts SET status='failed',failure_reason=?,updated_at_utc=? WHERE payout_id=? AND status='submitted'`, rsn, st, pid)
	})
}

func listSellerPayoutAttemptHashesTx(ctx context.Context, q allowanceDB, pid, primary string) ([]string, error) {
	seen, out := make(map[string]struct{}), []string(nil)
	if h := strings.ToLower(strings.TrimSpace(primary)); h != "" {
		seen[h], out = struct{}{}, append(out, h)
	}
	rows, err := q.QueryContext(ctx, `SELECT lower(tx_hash) FROM seller_payout_tx_attempts WHERE payout_id=? ORDER BY recorded_at_utc ASC,lower(tx_hash) ASC`, pid)
	if err != nil {
		return nil, slErr("attempts", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, slErr("scan attempt", err)
		}
		if _, ok := seen[h]; h != "" && !ok {
			seen[h], out = struct{}{}, append(out, h)
		}
	}
	return out, rows.Err()
}

func (s *Store) finalizeSellerPayoutPaid(ctx context.Context, pid, expectedFrom, txHash, rsn string, now time.Time, v BaseTransferVerifier, skipSD bool) (SellerPayout, error) {
	pid = strings.TrimSpace(pid)
	ntx, err := validateTxHashHex(txHash)
	if err != nil || pid == "" {
		return SellerPayout{}, ErrSellerLedgerInvalid
	}
	if v == nil {
		return SellerPayout{}, ErrSellerTransferVerifierUnavailable
	}
	cur, err := scanSellerPayoutTx(ctx, s.db, pid)
	if err != nil {
		return SellerPayout{}, err
	}
	if cur.Status == SellerPayoutStatusPaid && strings.EqualFold(cur.TxHash, ntx) && cur.FailureReason == rsn {
		_, err = checkTreasuryMatch(cur, expectedFrom)
		return cur, err
	}
	wf, err := submittedPayoutFrom(cur, expectedFrom)
	if err != nil {
		return SellerPayout{}, err
	}
	if !strings.EqualFold(cur.TxHash, ntx) {
		return SellerPayout{}, ErrSellerPayoutStateInvalid
	}
	ok, err := v.VerifyBaseUSDCTransfer(ctx, ntx, wf, cur.PayoutAddress, cur.AmountCredits, cur.MinBlockNumber)
	if err != nil {
		return SellerPayout{}, fmt.Errorf("%w: %v", ErrSellerTransferVerifierUnavailable, err)
	}
	if !ok {
		return SellerPayout{}, ErrSellerTransferVerificationFailed
	}
	st := formatSellerLedgerTime(now)
	return s.withPayoutTx(ctx, pid, func(c *sql.Conn, l SellerPayout) (bool, error) {
		if l.Status == SellerPayoutStatusPaid && strings.EqualFold(l.TxHash, ntx) && l.FailureReason == rsn {
			return true, nil
		}
		if l.Status != SellerPayoutStatusSubmitted || l.TxHash == "" || !strings.EqualFold(l.TxHash, ntx) {
			return false, ErrSellerPayoutStateInvalid
		}
		if err := sellerLedgerSteps(
			func() error { _, _, _, _, _, err := sellerBalancesTx(ctx, c, l.SellerAccountID, now); return err },
			func() error {
				if skipSD {
					return nil
				}
				return ensureSellerPayoutWalletSafeTx(ctx, c, l.SellerAccountID, l.PayoutAddress)
			},
			func() error { return checkSellerPayoutTxHashUnusedTx(ctx, c, pid, ntx) },
		); err != nil {
			return false, err
		}
		return false, execSellerPayoutUpdate(ctx, c, `UPDATE seller_payouts SET status='paid',failure_reason=?,updated_at_utc=?,paid_at_utc=? WHERE payout_id=? AND status='submitted' AND lower(tx_hash)=?`, rsn, st, st, pid, ntx)
	})
}

// ListSponsoredSellerPayoutsForTreasury returns sponsored payouts in status signed by treasury, oldest first.
func (s *Store) ListSponsoredSellerPayoutsForTreasury(ctx context.Context, status, treasury string, limit int) ([]SellerPayout, error) {
	return s.ListSponsoredSellerPayoutsForTreasuryAfter(ctx, status, treasury, SellerPayoutCursor{}, limit)
}

// SellerPayoutCursor is a keyset position (requested_at_utc, payout_id); the
// zero value starts at the oldest row.
type SellerPayoutCursor struct{ RequestedAtUTC, PayoutID string }

// ListSponsoredSellerPayoutsForTreasuryAfter pages ListSponsoredSellerPayoutsForTreasury
// strictly after cursor, so rows the worker cannot finalize never hide newer ones.
func (s *Store) ListSponsoredSellerPayoutsForTreasuryAfter(ctx context.Context, status, treasury string, after SellerPayoutCursor, limit int) ([]SellerPayout, error) {
	status, treasury = strings.TrimSpace(status), strings.ToLower(strings.TrimSpace(treasury))
	if treasury == "" || (status != SellerPayoutStatusQueued && status != SellerPayoutStatusSubmitted) {
		return nil, ErrSellerLedgerInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+sellerPayoutCols+` FROM seller_payouts WHERE status=? AND mode='sponsored' AND lower(treasury_address)=? AND (requested_at_utc>? OR (requested_at_utc=? AND payout_id>?)) ORDER BY requested_at_utc ASC,payout_id ASC LIMIT ?`, status, treasury, after.RequestedAtUTC, after.RequestedAtUTC, after.PayoutID, clampSellerListLimit(limit))
	if err != nil {
		return nil, slErr("treasury payouts", err)
	}
	defer rows.Close()
	out := make([]SellerPayout, 0)
	for rows.Next() {
		p, err := scanSellerPayoutRow(rows.Scan)
		if err != nil {
			return nil, slErr("scan treasury payout", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MaxSellerTreasuryNonce returns the highest sponsored tx_nonce persisted for treasury, or -1.
func (s *Store) MaxSellerTreasuryNonce(ctx context.Context, treasury string) (int64, error) {
	if treasury = strings.ToLower(strings.TrimSpace(treasury)); treasury == "" {
		return -1, ErrSellerLedgerInvalid
	}
	var n int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(tx_nonce),-1) FROM seller_payouts WHERE lower(treasury_address)=? AND mode='sponsored' AND status IN ('submitted','paid','failed') AND tx_nonce>=0 AND treasury_address<>''`, treasury).Scan(&n); err != nil {
		return -1, slErr("treasury nonce", err)
	}
	return n, nil
}

// SelfSubmitTreasuryNoncesFrom counts self_submit rows that hold a nonce of
// treasury at or above fromNonce: the sponsored worker would collide with them.
func (s *Store) SelfSubmitTreasuryNoncesFrom(ctx context.Context, treasury string, fromNonce int64) (int64, error) {
	if treasury = strings.ToLower(strings.TrimSpace(treasury)); treasury == "" || fromNonce < 0 {
		return 0, ErrSellerLedgerInvalid
	}
	var n int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_payouts WHERE lower(treasury_address)=? AND mode='self_submit' AND tx_nonce>=?`, treasury, fromNonce).Scan(&n); err != nil {
		return 0, slErr("self_submit nonces", err)
	}
	return n, nil
}

// SellerWorkerLease identifies one seller payout worker process.
type SellerWorkerLease struct {
	Treasury, Token, Host string
	PID                   int
}

// SellerWorkerLeaseResult reports the outcome of AcquireSellerWorkerLease and,
// when the lease is not held, the current holder.
type SellerWorkerLeaseResult struct {
	Held, TakenOver bool
	HolderHost      string
	HolderPID       int64
	HeartbeatAtUTC  string
}

// AcquireSellerWorkerLease takes or renews the single-writer lease for a
// treasury. A row held by another token is taken over only when its heartbeat
// is older than staleAfter; otherwise Held is false and nothing changes.
func (s *Store) AcquireSellerWorkerLease(ctx context.Context, l SellerWorkerLease, staleAfter time.Duration, now time.Time) (SellerWorkerLeaseResult, error) {
	tr, tok := strings.ToLower(strings.TrimSpace(l.Treasury)), strings.TrimSpace(l.Token)
	if tr == "" || tok == "" || staleAfter <= 0 {
		return SellerWorkerLeaseResult{}, ErrSellerLedgerInvalid
	}
	st := formatSellerLedgerTime(now)
	var res SellerWorkerLeaseResult
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		var holder string
		err := c.QueryRowContext(ctx, `SELECT holder_token,holder_host,holder_pid,heartbeat_at_utc FROM seller_worker_leases WHERE treasury=?`, tr).Scan(&holder, &res.HolderHost, &res.HolderPID, &res.HeartbeatAtUTC)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = c.ExecContext(ctx, `INSERT INTO seller_worker_leases (treasury,holder_token,holder_host,holder_pid,heartbeat_at_utc,acquired_at_utc) VALUES (?,?,?,?,?,?)`, tr, tok, l.Host, l.PID, st, st)
		case err != nil:
		case holder == tok:
			_, err = c.ExecContext(ctx, `UPDATE seller_worker_leases SET heartbeat_at_utc=? WHERE treasury=? AND holder_token=?`, st, tr, tok)
		default:
			hb, perr := time.Parse(time.RFC3339Nano, res.HeartbeatAtUTC)
			if perr == nil && now.Sub(hb) < staleAfter {
				return nil
			}
			res.TakenOver = true
			_, err = c.ExecContext(ctx, `UPDATE seller_worker_leases SET holder_token=?,holder_host=?,holder_pid=?,heartbeat_at_utc=?,acquired_at_utc=?,takeover_count=takeover_count+1 WHERE treasury=? AND holder_token=?`, tok, l.Host, l.PID, st, st, tr, holder)
		}
		if err != nil {
			return slErr("seller worker lease", err)
		}
		res.Held = true
		return nil
	})
	if err != nil {
		return SellerWorkerLeaseResult{}, err
	}
	return res, nil
}

// ReleaseSellerWorkerLease drops the lease if token still holds it, so the
// next colour can take over without waiting for the stale window.
func (s *Store) ReleaseSellerWorkerLease(ctx context.Context, treasury, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM seller_worker_leases WHERE treasury=? AND holder_token=?`, strings.ToLower(strings.TrimSpace(treasury)), strings.TrimSpace(token))
	return slErr("release seller worker lease", err)
}

// checkSellerWorkerLeaseTx fences a worker submit: the token must hold the
// treasury lease and the operator kill switch must be off, both read inside
// the submit transaction.
func checkSellerWorkerLeaseTx(ctx context.Context, c *sql.Conn, treasury, token string) error {
	tr := strings.ToLower(strings.TrimSpace(treasury))
	var holder string
	err := c.QueryRowContext(ctx, `SELECT holder_token FROM seller_worker_leases WHERE treasury=?`, tr).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && holder != token) {
		return ErrSellerWorkerLeaseLost
	}
	if err != nil {
		return slErr("seller worker lease check", err)
	}
	paused, err := txExists(ctx, c, `SELECT EXISTS(SELECT 1 FROM seller_worker_controls WHERE treasury=? AND paused=1)`, tr)
	if err != nil {
		return slErr("seller worker pause check", err)
	}
	if paused {
		return ErrSellerWorkerPaused
	}
	return nil
}

// SellerWorkerControl is the operator runtime state of a treasury's worker.
// NonceFloor (-1 = none) records nonces consumed outside the worker.
type SellerWorkerControl struct {
	Treasury     string `json:"treasury"`
	Paused       bool   `json:"paused"`
	NonceFloor   int64  `json:"nonce_floor"`
	Actor        string `json:"actor,omitempty"`
	Reason       string `json:"reason,omitempty"`
	UpdatedAtUTC string `json:"updated_at_utc,omitempty"`
}

// GetSellerWorkerControl returns the control row; a missing row is the
// default (running, no nonce floor).
func (s *Store) GetSellerWorkerControl(ctx context.Context, treasury string) (SellerWorkerControl, error) {
	tr := strings.ToLower(strings.TrimSpace(treasury))
	if tr == "" {
		return SellerWorkerControl{}, ErrSellerLedgerInvalid
	}
	out := SellerWorkerControl{Treasury: tr, NonceFloor: -1}
	var paused int
	err := s.db.QueryRowContext(ctx, `SELECT paused,nonce_floor,actor,reason,updated_at_utc FROM seller_worker_controls WHERE treasury=?`, tr).Scan(&paused, &out.NonceFloor, &out.Actor, &out.Reason, &out.UpdatedAtUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return SellerWorkerControl{}, slErr("seller worker control", err)
	}
	out.Paused = paused == 1
	return out, nil
}

// SetSellerWorkerPaused flips the runtime kill switch; the worker checks it at
// the start of every tick.
func (s *Store) SetSellerWorkerPaused(ctx context.Context, treasury string, paused bool, actor, reason string, now time.Time) (SellerWorkerControl, error) {
	v := 0
	if paused {
		v = 1
	}
	return s.updateSellerWorkerControl(ctx, treasury, actor, reason, now, `paused=?`, "", v)
}

// OpenSellerOperatorStore wraps a database the coordinator daemon already
// migrated, for operator commands: it runs no DDL, so it never changes the
// schema under a running (possibly older) colour, and it refuses when a
// seller treasury table is missing (an older build, or not the live file).
func OpenSellerOperatorStore(ctx context.Context, db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, ErrSellerLedgerInvalid
	}
	for _, t := range []string{"seller_payouts", "seller_worker_controls", "seller_worker_leases"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, t).Scan(&n); err != nil {
			return nil, slErr("schema check", err)
		}
		if n == 0 {
			return nil, fmt.Errorf("%w: table %s is missing (not the live coordinator database, or an older build)", ErrSellerLedgerInvalid, t)
		}
	}
	return newUnmigratedStore(db), nil
}

// SellerWorkerLeaseHolder is the current lease row for a treasury.
type SellerWorkerLeaseHolder struct {
	Host           string `json:"holder_host"`
	PID            int64  `json:"holder_pid"`
	HeartbeatAtUTC string `json:"heartbeat_at_utc"`
	AcquiredAtUTC  string `json:"acquired_at_utc"`
	TakeoverCount  int64  `json:"takeover_count"`
}

// GetSellerWorkerLeaseHolder returns the treasury's lease row, or nil when no
// worker has ever held it.
func (s *Store) GetSellerWorkerLeaseHolder(ctx context.Context, treasury string) (*SellerWorkerLeaseHolder, error) {
	tr := strings.ToLower(strings.TrimSpace(treasury))
	if tr == "" {
		return nil, ErrSellerLedgerInvalid
	}
	var h SellerWorkerLeaseHolder
	err := s.db.QueryRowContext(ctx, `SELECT holder_host,holder_pid,heartbeat_at_utc,acquired_at_utc,takeover_count FROM seller_worker_leases WHERE treasury=?`, tr).Scan(&h.Host, &h.PID, &h.HeartbeatAtUTC, &h.AcquiredAtUTC, &h.TakeoverCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, slErr("seller worker lease", err)
	}
	return &h, nil
}

// SellerTreasuryWorkerHistory reports whether the treasury's worker left a
// trace in this database: a lease (held now or crashed), a control row or
// any worker-owned payout. Clean shutdowns delete the lease, not the rest.
func (s *Store) SellerTreasuryWorkerHistory(ctx context.Context, treasury string) (bool, error) {
	tr := strings.ToLower(strings.TrimSpace(treasury))
	if tr == "" {
		return false, ErrSellerLedgerInvalid
	}
	var used bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM seller_worker_leases WHERE treasury=?1) OR EXISTS(SELECT 1 FROM seller_worker_controls WHERE treasury=?1) OR EXISTS(SELECT 1 FROM seller_payouts WHERE mode='sponsored' AND lower(treasury_address)=?1)`, tr).Scan(&used)
	if err != nil {
		return false, slErr("treasury history", err)
	}
	return used, nil
}

// CountSponsoredSellerPayoutsForTreasury counts the treasury's worker-owned
// rows in one status.
func (s *Store) CountSponsoredSellerPayoutsForTreasury(ctx context.Context, status, treasury string) (int64, error) {
	tr := strings.ToLower(strings.TrimSpace(treasury))
	if tr == "" {
		return 0, ErrSellerLedgerInvalid
	}
	var n int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM seller_payouts WHERE status=? AND mode='sponsored' AND lower(treasury_address)=?`, strings.TrimSpace(status), tr).Scan(&n); err != nil {
		return 0, slErr("count treasury payouts", err)
	}
	return n, nil
}

// RaiseSellerTreasuryNonceFloor records that every treasury nonce below
// nextNonce was consumed outside the worker. The floor only moves up and only
// while the worker is paused; both are checked inside the write transaction,
// and ErrSellerPayoutStateInvalid reports either refusal.
func (s *Store) RaiseSellerTreasuryNonceFloor(ctx context.Context, treasury string, nextNonce int64, actor, reason string, now time.Time) (SellerWorkerControl, error) {
	if nextNonce < 0 {
		return SellerWorkerControl{}, ErrSellerLedgerInvalid
	}
	return s.updateSellerWorkerControl(ctx, treasury, actor, reason, now, `nonce_floor=?`, ` AND paused=1 AND nonce_floor<?`, nextNonce, nextNonce)
}

// updateSellerWorkerControl applies set (plus an optional extra where clause)
// to the treasury's control row; a guarded update that matches nothing is
// refused with ErrSellerPayoutStateInvalid.
func (s *Store) updateSellerWorkerControl(ctx context.Context, treasury, actor, reason string, now time.Time, set, where string, args ...any) (SellerWorkerControl, error) {
	tr, actor, reason := strings.ToLower(strings.TrimSpace(treasury)), strings.TrimSpace(actor), strings.TrimSpace(reason)
	if tr == "" || actor == "" || reason == "" {
		return SellerWorkerControl{}, ErrSellerLedgerInvalid
	}
	st := formatSellerLedgerTime(now)
	if err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, `INSERT INTO seller_worker_controls (treasury,updated_at_utc) VALUES (?,?) ON CONFLICT(treasury) DO NOTHING`, tr, st); err != nil {
			return err
		}
		q := `UPDATE seller_worker_controls SET ` + set + `,actor=?,reason=?,updated_at_utc=? WHERE treasury=?` + where
		res, err := c.ExecContext(ctx, q, append(append(args[:1:1], actor, reason, st, tr), args[1:]...)...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSellerPayoutStateInvalid
		}
		return nil
	}); err != nil {
		if errors.Is(err, ErrSellerPayoutStateInvalid) {
			return SellerWorkerControl{}, ErrSellerPayoutStateInvalid
		}
		return SellerWorkerControl{}, slErr("seller worker control", err)
	}
	return s.GetSellerWorkerControl(ctx, tr)
}
