package payout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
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

const (
	defaultSellerWorkerPollInterval   = 30 * time.Second
	defaultSellerWorkerStuckThreshold = 30 * time.Minute
	defaultSellerMaxPriorityFeeWei    = 10_000_000    // 0.01 gwei
	defaultSellerMaxFeeWei            = 1_000_000_000 // 1 gwei
	sellerTransferGasLimit            = 80_000
	sellerWorkerListLimit             = 50
	sellerWorkerCriticalTimeout       = 30 * time.Second
)

// SellerPayoutLedger is the narrow billing surface the worker drives.
// *billing.Store satisfies it.
type SellerPayoutLedger interface {
	ListSponsoredSellerPayoutsForTreasury(ctx context.Context, status, treasury string, limit int) ([]billing.SellerPayout, error)
	MaxSellerTreasuryNonce(ctx context.Context, treasury string) (int64, error)
	GetSellerPayout(ctx context.Context, sellerAccountID, payoutID string) (billing.SellerPayout, error)
	MarkSellerPayoutSubmitted(ctx context.Context, payoutID, txHash string, nonce int64, now time.Time) (billing.SellerPayout, error)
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
	signed    map[string]sellerSignedTx // payout_id -> last signed tx (process lifetime only)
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
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &SellerWorker{cfg: cfg, treasury: tr, deny: deny, signed: map[string]sellerSignedTx{}, lastAlert: map[sellerAlertKey]time.Time{}}, nil
}

// Run polls until ctx is cancelled.
func (w *SellerWorker) Run(ctx context.Context) {
	t := time.NewTicker(w.cfg.PollInterval)
	defer t.Stop()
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

// RunOnce confirms submitted payouts, then signs at most one queued payout
// once every earlier submission has been mined.
func (w *SellerWorker) RunOnce(ctx context.Context) error {
	mu := sellerTreasuryLock(w.treasury)
	mu.Lock()
	defer mu.Unlock()
	sub, err := w.cfg.Ledger.ListSponsoredSellerPayoutsForTreasury(ctx, billing.SellerPayoutStatusSubmitted, w.treasury, sellerWorkerListLimit)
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
	for k := range w.lastAlert {
		if k.pid != "" && !live[k.pid] {
			delete(w.lastAlert, k)
		}
	}
	now := w.cfg.Now()
	hold := len(sub) >= sellerWorkerListLimit
	if hold {
		w.alertOnce("", "", -1, "payout_seller_backlog", errors.New("submitted backlog at list limit"), now)
	}
	for _, p := range sub {
		if !w.confirm(ctx, p) && !w.mined(ctx, p.TxHash) {
			hold = true
		}
	}
	if hold {
		return nil
	}
	q, err := w.cfg.Ledger.ListSponsoredSellerPayoutsForTreasury(ctx, billing.SellerPayoutStatusQueued, w.treasury, 1)
	if err != nil || len(q) == 0 {
		return err
	}
	return w.send(ctx, q[0])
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

// confirm finalizes a submitted payout; it reports whether the row is now paid.
func (w *SellerWorker) confirm(ctx context.Context, p billing.SellerPayout) bool {
	now := w.cfg.Now()
	_, err := w.cfg.Ledger.MarkSellerPayoutPaid(ctx, p.PayoutID, w.treasury, p.TxHash, now, w.cfg.Verifier)
	switch {
	case err == nil:
		delete(w.signed, p.PayoutID)
		w.cfg.Logger.Info().Str("event", "payout_seller_paid").Str("severity", "INFO").Str("payout_id", p.PayoutID).Str("tx_hash", p.TxHash).Msg("seller payout confirmed on-chain")
		return true
	case errors.Is(err, billing.ErrSellerTransferVerificationFailed):
		w.alertOnce(p.PayoutID, p.TxHash, p.TxNonce, "payout_seller_tx_verification_failed", err, now)
		return false
	case !errors.Is(err, billing.ErrSellerTransferVerifierUnavailable):
		w.alertOnce(p.PayoutID, p.TxHash, p.TxNonce, "payout_seller_confirm_blocked", err, now)
		return false
	}
	if !w.mined(ctx, p.TxHash) {
		if raw := w.signedFor(ctx, p); raw != nil {
			w.broadcast(ctx, p.PayoutID, raw)
		}
	}
	if ts, perr := time.Parse(time.RFC3339Nano, p.UpdatedAtUTC); perr != nil || now.Sub(ts) >= w.cfg.StuckThreshold {
		w.alertOnce(p.PayoutID, p.TxHash, p.TxNonce, "payout_seller_stuck", err, now)
	}
	return false
}

// mined reports whether every RPC returns a receipt for txHash (the nonce is consumed).
func (w *SellerWorker) mined(ctx context.Context, txHash string) bool {
	for _, c := range w.cfg.RPCs {
		r, err := c.TransactionReceipt(ctx, txHash)
		if err != nil || r == nil || r.BlockNumber == 0 || !strings.EqualFold(r.TxHash, txHash) {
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

func (w *SellerWorker) send(ctx context.Context, p billing.SellerPayout) error {
	if p.Status != billing.SellerPayoutStatusQueued || p.Mode != "sponsored" || !strings.EqualFold(p.TreasuryAddress, w.treasury) {
		return nil
	}
	if r := w.rowRejectReason(p); r != "" {
		return w.fail(ctx, p, r)
	}
	nonce, err := w.nextNonce(ctx)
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
	if _, err := w.cfg.Ledger.MarkSellerPayoutSubmitted(cctx, p.PayoutID, hash, int64(nonce), w.cfg.Now()); err != nil {
		cur, gErr := w.cfg.Ledger.GetSellerPayout(cctx, p.SellerAccountID, p.PayoutID)
		if gErr != nil || cur.Status != billing.SellerPayoutStatusSubmitted || !strings.EqualFold(cur.TxHash, hash) || cur.TxNonce != int64(nonce) {
			if gErr == nil && cur.Status == billing.SellerPayoutStatusQueued && sellerTerminalMarkErr(err) {
				return w.fail(cctx, p, "seller_worker_wallet_rejected")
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
// ledger is a stale copy, and either must stop the worker.
func (w *SellerWorker) nextNonce(ctx context.Context) (uint64, error) {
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
	if chain != want {
		if chain > want {
			w.alertOnce("", "", dbMax, "payout_seller_nonce_mismatch", fmt.Errorf("chain pending nonce %d, ledger expects %d", chain, want), w.cfg.Now())
		}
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
