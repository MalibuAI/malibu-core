package payout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

// Sponsored seller payout executor for the dedicated Base USDC seller
// treasury. It never shares a key, nonce space or table with the provider
// runner (payout_attempts): the treasury address is checked disjoint from
// the provider hot wallet at construction.
//
// C4 invariant: a signed transfer is broadcast only after the ledger shows
// its row 'submitted' with tx_hash == keccak(raw). FailSellerPayoutAndRelease
// is guarded by status='queued' in SQL, so funds are never released once a
// broadcast may have happened. Dropped or reverted submissions are left for
// the operator runbook (OperatorReleaseDroppedSubmittedPayout).
//
// Nonce discipline: the treasury is dedicated to this worker, so the chain
// pending nonce must equal the ledger's last persisted nonce + 1 (or
// InitialNonce before the first payout). A new transfer is signed only once
// every earlier submission is mined on all RPCs; a mined row that cannot be
// finalized (revert, self-dealing) is parked for the operator and does not
// block other sellers.
//
// Single writer across processes: every tick first renews a DB lease row per
// treasury (seller_worker_leases), and the submit write re-checks that lease
// inside its transaction, so of two coordinator colours with the worker
// enabled only the lease holder can persist, and therefore broadcast, a
// nonce. Operators halt the worker at runtime via seller_worker_controls.

const (
	defaultSellerWorkerPollInterval   = 30 * time.Second
	defaultSellerWorkerStuckThreshold = 30 * time.Minute
	defaultSellerMaxPriorityFeeWei    = 10_000_000    // 0.01 gwei
	defaultSellerMaxFeeWei            = 1_000_000_000 // 1 gwei
	sellerTransferGasLimit            = 80_000
	sellerWorkerListLimit             = 50
	sellerWorkerMaxSubmittedPages     = 20
	sellerWorkerCriticalTimeout       = 30 * time.Second
	sellerWorkerMinLeaseStale         = 3 * time.Minute
	// sellerWorkerDefaultMinConfirmations matches config.DefaultSellerMinConfirmations.
	sellerWorkerDefaultMinConfirmations = 3
)

// SellerPayoutLedger is the narrow billing surface the worker drives.
// *billing.Store satisfies it.
type SellerPayoutLedger interface {
	ListSponsoredSellerPayoutsForTreasuryAfter(ctx context.Context, status, treasury string, after billing.SellerPayoutCursor, limit int) ([]billing.SellerPayout, error)
	MaxSellerTreasuryNonce(ctx context.Context, treasury string) (int64, error)
	GetSellerPayout(ctx context.Context, sellerAccountID, payoutID string) (billing.SellerPayout, error)
	MarkSellerPayoutSubmittedLeased(ctx context.Context, payoutID, txHash string, nonce int64, now time.Time, leaseToken string) (billing.SellerPayout, error)
	AcquireSellerWorkerLease(ctx context.Context, l billing.SellerWorkerLease, staleAfter time.Duration, now time.Time) (billing.SellerWorkerLeaseResult, error)
	ReleaseSellerWorkerLease(ctx context.Context, treasury, token string) error
	GetSellerWorkerControl(ctx context.Context, treasury string) (billing.SellerWorkerControl, error)
	FailSellerPayoutAndRelease(ctx context.Context, payoutID, reason string, now time.Time) (billing.SellerPayout, error)
	MarkSellerPayoutPaid(ctx context.Context, payoutID, expectedFrom, txHash string, now time.Time, verifier billing.BaseTransferVerifier) (billing.SellerPayout, error)
}

var _ SellerPayoutLedger = (*billing.Store)(nil)

// SellerWorkerConfig wires a SellerWorker. Zero durations/fees take defaults.
type SellerWorkerConfig struct {
	Ledger            SellerPayoutLedger
	Signer            Signer
	TreasuryAddress   string
	ProviderHotWallet string
	RPCs              []RPCClient
	Verifier          billing.BaseTransferVerifier
	PollInterval      time.Duration
	StuckThreshold    time.Duration
	MaxPriorityFeeWei int64
	MaxFeeWei         int64
	MaxPerTxCredits   int64
	InitialNonce      uint64 // expected chain nonce before the ledger has any treasury nonce
	MinConfirmations  uint64 // block depth (receipt block = 1) before a submission counts as mined
	Now               func() time.Time
	Logger            zerolog.Logger
}

type sellerSignedTx struct {
	hash string
	raw  []byte
}

// SellerWorker executes queued sponsored seller payouts one nonce at a time.
type SellerWorker struct {
	cfg       SellerWorkerConfig
	treasury  string
	deny      *DenyList
	lease     billing.SellerWorkerLease
	stale     time.Duration
	held      bool
	signed    map[string]sellerSignedTx // payout_id -> last signed tx (process lifetime only)
	parked    map[string]time.Time      // payout_id -> when a mined row was last found unfinalizable
	lastAlert map[sellerAlertKey]time.Time
}

type sellerAlertKey struct{ pid, event string }

var sellerTreasuryLocks sync.Map // lower(address) -> *sync.Mutex

func sellerTreasuryLock(addr string) *sync.Mutex {
	m, _ := sellerTreasuryLocks.LoadOrStore(strings.ToLower(addr), &sync.Mutex{})
	return m.(*sync.Mutex)
}

// ErrSellerWorkerConfig marks a worker that must stay disabled (fail closed).
var ErrSellerWorkerConfig = errors.New("seller worker: invalid configuration")

func sellerCfgErr(msg string) error { return fmt.Errorf("%w: %s", ErrSellerWorkerConfig, msg) }

// NewSellerWorker validates the configuration; any mismatch fails closed.
func NewSellerWorker(cfg SellerWorkerConfig) (*SellerWorker, error) {
	if cfg.Ledger == nil || cfg.Signer == nil || cfg.Verifier == nil {
		return nil, sellerCfgErr("ledger, signer and verifier are required")
	}
	if len(cfg.RPCs) < 2 {
		return nil, sellerCfgErr("at least two rpc clients are required")
	}
	for _, c := range cfg.RPCs {
		if c == nil {
			return nil, sellerCfgErr("nil rpc client")
		}
	}
	tr, err := CanonicalizeEIP55(strings.TrimSpace(cfg.TreasuryAddress))
	if err != nil {
		return nil, sellerCfgErr("treasury address is not a valid EVM address")
	}
	if !strings.EqualFold(cfg.Signer.FromAddress(), tr) {
		return nil, sellerCfgErr("signer address does not match treasury address")
	}
	hot := strings.TrimSpace(cfg.ProviderHotWallet)
	if hot != "" {
		if hot, err = CanonicalizeEIP55(hot); err != nil {
			return nil, sellerCfgErr("provider hot wallet is not a valid EVM address")
		}
	}
	base, err := NewDenyList(hot)
	if err != nil || base.Contains(tr) {
		return nil, sellerCfgErr("treasury address must be disjoint from the provider hot wallet and deny list")
	}
	deny, err := NewDenyList(hot, tr)
	if err != nil {
		return nil, sellerCfgErr("deny list")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultSellerWorkerPollInterval
	}
	if cfg.StuckThreshold <= 0 {
		cfg.StuckThreshold = defaultSellerWorkerStuckThreshold
	}
	if cfg.MaxPriorityFeeWei <= 0 {
		cfg.MaxPriorityFeeWei = defaultSellerMaxPriorityFeeWei
	}
	if cfg.MaxFeeWei <= 0 {
		cfg.MaxFeeWei = defaultSellerMaxFeeWei
	}
	if cfg.MaxPriorityFeeWei > cfg.MaxFeeWei {
		return nil, sellerCfgErr("max priority fee exceeds max fee")
	}
	if cfg.MaxPerTxCredits <= 0 {
		cfg.MaxPerTxCredits = billing.DefaultMaxSellerPayoutPerTxCredits
	}
	switch {
	case cfg.MinConfirmations == 0:
		cfg.MinConfirmations = sellerWorkerDefaultMinConfirmations
	case cfg.MinConfirmations < defaultSellerTransferMinConfirmations:
		return nil, sellerCfgErr("min confirmations below the verifier floor")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	token, err := freshLeaseToken()
	if err != nil {
		return nil, sellerCfgErr("lease token")
	}
	host, _ := os.Hostname()
	stale := 3 * cfg.PollInterval
	if stale < sellerWorkerMinLeaseStale {
		stale = sellerWorkerMinLeaseStale
	}
	return &SellerWorker{
		cfg: cfg, treasury: tr, deny: deny, stale: stale,
		lease:  billing.SellerWorkerLease{Treasury: tr, Token: token, Host: host, PID: os.Getpid()},
		signed: map[string]sellerSignedTx{}, parked: map[string]time.Time{}, lastAlert: map[sellerAlertKey]time.Time{},
	}, nil
}

// Run polls until ctx is cancelled, then releases the lease.
func (w *SellerWorker) Run(ctx context.Context) {
	t := time.NewTicker(w.cfg.PollInterval)
	defer t.Stop()
	defer w.Release(context.WithoutCancel(ctx))
	for {
		if err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			w.cfg.Logger.Warn().Err(err).Str("event", "payout_seller_tick_error").Str("severity", "WARN").Msg("seller payout worker tick failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Release drops this worker's lease (clean shutdown or blue/green handover).
func (w *SellerWorker) Release(ctx context.Context) {
	if !w.held {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := w.cfg.Ledger.ReleaseSellerWorkerLease(cctx, w.treasury, w.lease.Token); err != nil {
		w.cfg.Logger.Warn().Err(err).Msg("seller payout worker lease release failed")
	}
	w.held = false
}

// RunOnce renews the cross-process lease, confirms submitted payouts (and
// raises their alerts) even while paused, then, unless the operator kill
// switch is on, signs at most one queued payout once every earlier
// submission has been mined.
func (w *SellerWorker) RunOnce(ctx context.Context) error {
	mu := sellerTreasuryLock(w.treasury)
	mu.Lock()
	defer mu.Unlock()
	if ok, err := w.renewLease(ctx); err != nil || !ok {
		return err
	}
	sub, complete, err := w.listSubmitted(ctx)
	if err != nil {
		return err
	}
	live := make(map[string]bool, len(sub))
	for _, p := range sub {
		live[p.PayoutID] = true
	}
	for pid := range w.signed {
		if !live[pid] {
			delete(w.signed, pid)
		}
	}
	for pid := range w.parked {
		if !live[pid] {
			delete(w.parked, pid)
		}
	}
	for k := range w.lastAlert {
		if k.pid != "" && !live[k.pid] {
			delete(w.lastAlert, k)
		}
	}
	now := w.cfg.Now()
	hold := !complete
	if hold {
		w.alertOnce("", "", -1, "payout_seller_backlog", errors.New("submitted backlog exceeds the worker scan limit"), now)
	}
	for _, p := range sub {
		if at, ok := w.parked[p.PayoutID]; ok && now.Sub(at) < w.cfg.StuckThreshold {
			continue // mined but unfinalizable: re-checked once per StuckThreshold
		}
		paid, terminal := w.confirm(ctx, p)
		switch {
		case paid:
		case w.mined(ctx, p.TxHash):
			if terminal { // park only rows finalization refuses; transient errors retry next tick
				w.parked[p.PayoutID] = now
			}
		default:
			delete(w.parked, p.PayoutID)
			hold = true
		}
	}
	if hold {
		return nil
	}
	// Read the kill switch and floor after the confirm pass so a pause or a
	// floor raised during it applies to this send; the submit write re-checks
	// the pause inside its transaction regardless.
	ctl, err := w.cfg.Ledger.GetSellerWorkerControl(ctx, w.treasury)
	if err != nil {
		return err
	}
	if ctl.Paused {
		w.cfg.Logger.Warn().Str("reason", ctl.Reason).Str("actor", ctl.Actor).Str("since", ctl.UpdatedAtUTC).Msg("seller payout worker paused by operator; not signing")
		return nil
	}
	q, err := w.cfg.Ledger.ListSponsoredSellerPayoutsForTreasuryAfter(ctx, billing.SellerPayoutStatusQueued, w.treasury, billing.SellerPayoutCursor{}, 1)
	if err != nil || len(q) == 0 {
		return err
	}
	// Re-assert the lease right before signing so a long confirm pass cannot
	// outlive it; the submit write re-checks the lease and the pause regardless.
	if ok, err := w.renewLease(ctx); err != nil || !ok {
		return err
	}
	return w.send(ctx, q[0], ctl.NonceFloor)
}

// renewLease takes or renews the treasury lease; false means another process
// holds it and this tick must not touch the treasury.
func (w *SellerWorker) renewLease(ctx context.Context) (bool, error) {
	res, err := w.cfg.Ledger.AcquireSellerWorkerLease(ctx, w.lease, w.stale, w.cfg.Now())
	if err != nil { // keep w.held: the row may still carry our token and Release must clear it
		return false, err
	}
	if !res.Held {
		if w.held {
			w.cfg.Logger.Warn().Str("holder_host", res.HolderHost).Int64("holder_pid", res.HolderPID).Msg("seller payout worker lease lost; standing by")
		}
		w.held = false
		return false, nil
	}
	if !w.held {
		w.cfg.Logger.Info().Bool("taken_over", res.TakenOver).Str("prior_holder_host", res.HolderHost).Int64("prior_holder_pid", res.HolderPID).Msg("seller payout worker lease acquired")
	}
	w.held = true
	return true, nil
}

// listSubmitted pages through every submitted row (bounded); complete is false
// when the bound was hit and the worker must hold new sends.
func (w *SellerWorker) listSubmitted(ctx context.Context) (rows []billing.SellerPayout, complete bool, err error) {
	var cur billing.SellerPayoutCursor
	for page := 0; page < sellerWorkerMaxSubmittedPages; page++ {
		got, err := w.cfg.Ledger.ListSponsoredSellerPayoutsForTreasuryAfter(ctx, billing.SellerPayoutStatusSubmitted, w.treasury, cur, sellerWorkerListLimit)
		if err != nil {
			return nil, false, err
		}
		rows = append(rows, got...)
		if len(got) < sellerWorkerListLimit {
			return rows, true, nil
		}
		last := got[len(got)-1]
		cur = billing.SellerPayoutCursor{RequestedAtUTC: last.RequestedAtUTC, PayoutID: last.PayoutID}
	}
	more, err := w.cfg.Ledger.ListSponsoredSellerPayoutsForTreasuryAfter(ctx, billing.SellerPayoutStatusSubmitted, w.treasury, cur, 1)
	if err != nil {
		return nil, false, err
	}
	return rows, len(more) == 0, nil
}

// alertOnce pages at most once per StuckThreshold per (payout, event); pid ""
// marks a treasury-level alert.
func (w *SellerWorker) alertOnce(pid, txHash string, nonce int64, event string, err error, now time.Time) {
	key := sellerAlertKey{pid, event}
	if last, ok := w.lastAlert[key]; ok && now.Sub(last) < w.cfg.StuckThreshold {
		return
	}
	w.lastAlert[key] = now
	w.cfg.Logger.Error().Err(err).Str("event", event).Str("severity", "PAGE").
		Str("payout_id", pid).Str("tx_hash", txHash).Int64("tx_nonce", nonce).Str("treasury", w.treasury).
		Str("runbook", "dist/payout-runbook.md#seller-treasury-worker").
		Msg("seller treasury payout needs operator action")
}

// confirm finalizes a submitted payout. paid reports the row is now paid;
// terminal reports finalization was refused for a reason a retry won't fix.
func (w *SellerWorker) confirm(ctx context.Context, p billing.SellerPayout) (paid, terminal bool) {
	now := w.cfg.Now()
	_, err := w.cfg.Ledger.MarkSellerPayoutPaid(ctx, p.PayoutID, w.treasury, p.TxHash, now, w.cfg.Verifier)
	switch {
	case err == nil:
		delete(w.signed, p.PayoutID)
		w.cfg.Logger.Info().Str("event", "payout_seller_paid").Str("severity", "INFO").Str("payout_id", p.PayoutID).Str("tx_hash", p.TxHash).Msg("seller payout confirmed on-chain")
		return true, false
	case errors.Is(err, billing.ErrSellerTransferVerificationFailed):
		w.alertOnce(p.PayoutID, p.TxHash, p.TxNonce, "payout_seller_tx_verification_failed", err, now)
		return false, true
	case !errors.Is(err, billing.ErrSellerTransferVerifierUnavailable):
		w.alertOnce(p.PayoutID, p.TxHash, p.TxNonce, "payout_seller_confirm_blocked", err, now)
		return false, sellerTerminalMarkErr(err) || errors.Is(err, billing.ErrSellerPayoutStateInvalid)
	}
	if !w.mined(ctx, p.TxHash) {
		if raw := w.signedFor(ctx, p); raw != nil {
			w.broadcast(ctx, p.PayoutID, raw)
		}
	}
	if ts, perr := time.Parse(time.RFC3339Nano, p.UpdatedAtUTC); perr != nil || now.Sub(ts) >= w.cfg.StuckThreshold {
		w.alertOnce(p.PayoutID, p.TxHash, p.TxNonce, "payout_seller_stuck", err, now)
	}
	return false, false
}

// mined reports whether every RPC returns a receipt for txHash at least
// MinConfirmations deep (the nonce is durably consumed).
func (w *SellerWorker) mined(ctx context.Context, txHash string) bool {
	for _, c := range w.cfg.RPCs {
		r, err := c.TransactionReceipt(ctx, txHash)
		if err != nil || r == nil || r.BlockNumber == 0 || !strings.EqualFold(r.TxHash, txHash) {
			return false
		}
		head, err := c.BlockNumber(ctx)
		if err != nil || head < r.BlockNumber || head-r.BlockNumber+1 < w.cfg.MinConfirmations {
			return false
		}
	}
	return true
}

// signedFor returns signed bytes whose hash is the persisted tx_hash: from the
// in-memory cache, or rebuilt from the row after a restart (RFC 6979 signing is
// deterministic, so identical inputs reproduce the identical hash).
func (w *SellerWorker) signedFor(ctx context.Context, p billing.SellerPayout) []byte {
	if s, ok := w.signed[p.PayoutID]; ok && strings.EqualFold(s.hash, p.TxHash) && strings.EqualFold(TxHash(s.raw), p.TxHash) {
		return s.raw
	}
	if p.TxNonce < 0 {
		return nil
	}
	tx, err := w.buildTx(p, uint64(p.TxNonce))
	if err != nil {
		return nil
	}
	raw, hash, err := w.sign(ctx, tx)
	if err != nil || !strings.EqualFold(hash, p.TxHash) {
		return nil
	}
	w.signed[p.PayoutID] = sellerSignedTx{hash: strings.ToLower(hash), raw: raw}
	return raw
}

func (w *SellerWorker) broadcast(ctx context.Context, pid string, raw []byte) {
	accepted := 0
	for _, c := range w.cfg.RPCs {
		if _, err := c.SendRawTransaction(ctx, raw); err == nil || isAlreadyKnown(err) {
			accepted++
		} else {
			w.cfg.Logger.Warn().Err(WithoutURL(err)).Str("rpc", c.Label()).Str("payout_id", pid).Msg("seller payout broadcast rejected by rpc")
		}
	}
	if accepted == 0 {
		w.cfg.Logger.Warn().Str("event", "payout_seller_broadcast_failed").Str("severity", "WARN").Str("payout_id", pid).Msg("seller payout broadcast not accepted by any rpc; will retry")
	}
}

func isAlreadyKnown(err error) bool {
	var re *RPCError
	return errors.As(err, &re) && strings.Contains(strings.ToLower(re.Message), "already known")
}

// rowRejectReason returns a non-empty reason for rows that can never be sent.
func (w *SellerWorker) rowRejectReason(p billing.SellerPayout) string {
	if p.AmountCredits <= 0 || p.AmountCredits > w.cfg.MaxPerTxCredits {
		return "seller_worker_amount_out_of_bounds"
	}
	if p.MinBlockNumber == 0 {
		return "seller_worker_missing_min_block"
	}
	if _, err := CanonicalizeEIP55(strings.TrimSpace(p.PayoutAddress)); err != nil || w.deny.Contains(strings.TrimSpace(p.PayoutAddress)) {
		return "seller_worker_invalid_destination"
	}
	return ""
}

func (w *SellerWorker) fail(ctx context.Context, p billing.SellerPayout, reason string) error {
	_, err := w.cfg.Ledger.FailSellerPayoutAndRelease(ctx, p.PayoutID, reason, w.cfg.Now())
	w.cfg.Logger.Warn().Err(err).Str("event", "payout_seller_rejected").Str("severity", "WARN").Str("payout_id", p.PayoutID).Str("reason", reason).Msg("seller payout released before broadcast")
	return err
}

func (w *SellerWorker) buildTx(p billing.SellerPayout, nonce uint64) (EIP1559Tx, error) {
	data, err := USDCTransferCalldata(p.PayoutAddress, p.AmountCredits)
	if err != nil {
		return EIP1559Tx{}, err
	}
	usdc, err := AddressBytes(USDCContractAddressBase)
	if err != nil {
		return EIP1559Tx{}, err
	}
	return EIP1559Tx{ChainID: BaseMainnetChainID, Nonce: nonce, MaxPriorityFeePerGas: big.NewInt(w.cfg.MaxPriorityFeeWei), MaxFeePerGas: big.NewInt(w.cfg.MaxFeeWei), GasLimit: sellerTransferGasLimit, To: usdc, Value: big.NewInt(0), Data: data}, nil
}

// sign signs tx and verifies the envelope is exactly tx, sent from the treasury.
func (w *SellerWorker) sign(ctx context.Context, tx EIP1559Tx) ([]byte, string, error) {
	unsigned, err := tx.UnsignedRLP()
	if err != nil {
		return nil, "", err
	}
	raw, hash, err := w.cfg.Signer.SignTx(ctx, unsigned)
	if err != nil {
		return nil, "", err
	}
	if !w.signedMatches(raw, hash, tx) {
		return nil, "", errSellerSignedMismatch
	}
	return raw, strings.ToLower(hash), nil
}

var errSellerSignedMismatch = errors.New("seller worker: signed envelope does not match the built transfer")

func (w *SellerWorker) send(ctx context.Context, p billing.SellerPayout, nonceFloor int64) error {
	if p.Status != billing.SellerPayoutStatusQueued || p.Mode != "sponsored" || !strings.EqualFold(p.TreasuryAddress, w.treasury) {
		return nil
	}
	if r := w.rowRejectReason(p); r != "" {
		return w.fail(ctx, p, r)
	}
	nonce, err := w.nextNonce(ctx, nonceFloor)
	if err != nil {
		return err
	}
	if err := w.checkFunds(ctx, p); err != nil {
		return err
	}
	tx, err := w.buildTx(p, nonce)
	if err != nil {
		return w.fail(ctx, p, "seller_worker_build_failed")
	}
	raw, hash, err := w.sign(ctx, tx)
	switch {
	case errors.Is(err, errSellerSignedMismatch):
		return w.fail(ctx, p, "seller_worker_signed_tx_mismatch")
	case err != nil: // transient signer failure: keep the row queued and retry
		w.cfg.Logger.Warn().Err(err).Str("event", "payout_seller_sign_failed").Str("severity", "WARN").Str("payout_id", p.PayoutID).Msg("seller payout signing failed; will retry")
		return nil
	}
	// Persist and broadcast must not be split by shutdown: run on a detached,
	// bounded context. Cache before persisting: confirm() only rebroadcasts
	// once the ledger shows this exact hash submitted.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sellerWorkerCriticalTimeout)
	defer cancel()
	w.signed[p.PayoutID] = sellerSignedTx{hash: hash, raw: raw}
	if _, err := w.cfg.Ledger.MarkSellerPayoutSubmittedLeased(cctx, p.PayoutID, hash, int64(nonce), w.cfg.Now(), w.lease.Token); err != nil {
		cur, gErr := w.cfg.Ledger.GetSellerPayout(cctx, p.SellerAccountID, p.PayoutID)
		if gErr != nil || cur.Status != billing.SellerPayoutStatusSubmitted || !strings.EqualFold(cur.TxHash, hash) || cur.TxNonce != int64(nonce) {
			if gErr == nil && cur.Status == billing.SellerPayoutStatusQueued && sellerTerminalMarkErr(err) {
				return w.fail(cctx, p, "seller_worker_wallet_rejected")
			}
			if gErr == nil && cur.Status == billing.SellerPayoutStatusQueued && errors.Is(err, billing.ErrSellerFrozen) {
				return w.fail(cctx, p, billing.SellerFrozenFailureReason) // frozen after queueing: never broadcast
			}
			if errors.Is(err, billing.ErrSellerWorkerLeaseLost) {
				w.held = false
			}
			if errors.Is(err, billing.ErrSellerPayoutDuplicateNonce) { // another row holds this treasury nonce
				w.alertOnce("", "", int64(nonce), "payout_seller_nonce_mismatch", err, w.cfg.Now())
			}
			return fmt.Errorf("seller worker: persist submission: %w", err)
		}
	}
	w.cfg.Logger.Info().Str("event", "payout_seller_submitted").Str("severity", "INFO").Str("payout_id", p.PayoutID).Str("tx_hash", hash).Uint64("tx_nonce", nonce).Msg("seller payout persisted; broadcasting")
	w.broadcast(cctx, p.PayoutID, raw)
	return nil
}

func sellerTerminalMarkErr(err error) bool {
	return errors.Is(err, billing.ErrSellerPayoutSelfDealing) || errors.Is(err, billing.ErrSellerPayoutWalletMismatch) || errors.Is(err, billing.ErrSellerPayoutWalletRequired)
}

// signedMatches re-derives the signed envelope and checks it is exactly the built transfer.
func (w *SellerWorker) signedMatches(raw []byte, hash string, want EIP1559Tx) bool {
	if len(raw) == 0 || !strings.EqualFold(TxHash(raw), strings.TrimSpace(hash)) {
		return false
	}
	got, _, _, _, err := DecodeSignedEIP1559(raw)
	if err != nil {
		return false
	}
	from, err := RecoverTxSender(raw)
	if err != nil || !strings.EqualFold(from, w.treasury) {
		return false
	}
	return got.ChainID == want.ChainID && got.Nonce == want.Nonce && got.To == want.To && got.GasLimit == want.GasLimit &&
		got.Value != nil && got.Value.Sign() == 0 && bytes.Equal(got.Data, want.Data) &&
		got.MaxFeePerGas != nil && got.MaxFeePerGas.Cmp(want.MaxFeePerGas) == 0 &&
		got.MaxPriorityFeePerGas != nil && got.MaxPriorityFeePerGas.Cmp(want.MaxPriorityFeePerGas) == 0
}

// nextNonce requires every RPC to agree on the pending nonce and that nonce to
// continue the ledger exactly: a gap means the key was used elsewhere or the
// ledger is a stale copy, and either must stop the worker. An operator nonce
// floor (nonces consumed outside the worker) raises the expected value.
func (w *SellerWorker) nextNonce(ctx context.Context, floor int64) (uint64, error) {
	var chain uint64
	for i, c := range w.cfg.RPCs {
		id, err := c.ChainID(ctx)
		if err != nil {
			return 0, fmt.Errorf("seller worker: chain id (%s): %w", c.Label(), WithoutURL(err))
		}
		if id != BaseMainnetChainID {
			return 0, fmt.Errorf("seller worker: rpc %s chain id %d, want %d", c.Label(), id, BaseMainnetChainID)
		}
		n, err := c.TransactionCount(ctx, w.treasury)
		if err != nil {
			return 0, fmt.Errorf("seller worker: nonce (%s): %w", c.Label(), WithoutURL(err))
		}
		if i == 0 {
			chain = n
		} else if n != chain {
			return 0, fmt.Errorf("seller worker: rpc nonce disagreement (%d vs %d)", chain, n)
		}
	}
	dbMax, err := w.cfg.Ledger.MaxSellerTreasuryNonce(ctx, w.treasury)
	if err != nil {
		return 0, err
	}
	want := w.cfg.InitialNonce
	if dbMax >= 0 {
		want = uint64(dbMax) + 1
	}
	if floor >= 0 && uint64(floor) > want {
		want = uint64(floor)
	}
	if chain != want {
		// Either direction stalls payouts: above = key used elsewhere; below =
		// nonce floor too high or a mined tx reorged out.
		w.alertOnce("", "", dbMax, "payout_seller_nonce_mismatch", fmt.Errorf("chain pending nonce %d, ledger expects %d", chain, want), w.cfg.Now())
		return 0, fmt.Errorf("seller worker: chain pending nonce %d, ledger expects %d", chain, want)
	}
	return chain, nil
}

// checkFunds requires every RPC to report enough USDC and native gas; a real
// shortfall pages (rate-limited), RPC errors are returned as tick errors.
func (w *SellerWorker) checkFunds(ctx context.Context, p billing.SellerPayout) error {
	gas := new(big.Int).Mul(big.NewInt(sellerTransferGasLimit), big.NewInt(w.cfg.MaxFeeWei))
	call := usdcBalanceCalldata(w.treasury)
	for _, c := range w.cfg.RPCs {
		nat, err := c.NativeBalance(ctx, w.treasury)
		if err != nil {
			return fmt.Errorf("seller worker: native balance (%s): %w", c.Label(), WithoutURL(err))
		}
		out, err := c.CallContract(ctx, USDCContractAddressBase, call)
		if err != nil || len(out) != 32 {
			return fmt.Errorf("seller worker: usdc balance (%s): %v", c.Label(), WithoutURL(err))
		}
		if new(big.Int).SetUint64(nat).Cmp(gas) < 0 || new(big.Int).SetBytes(out).Cmp(big.NewInt(p.AmountCredits)) < 0 {
			short := errors.New("seller treasury balance below payout amount or gas reserve")
			w.alertOnce("", "", -1, "payout_seller_underfunded", short, w.cfg.Now())
			return short
		}
	}
	return nil
}
