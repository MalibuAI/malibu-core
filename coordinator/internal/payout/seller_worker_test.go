package payout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

const (
	swHot   = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	swBuyer = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
)

var swT0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

type swLedger struct {
	rows     map[string]*billing.SellerPayout
	ops      *[]string
	markErr  error // returned by MarkSellerPayoutSubmitted without changing state
	markCmt  bool  // when set with markErr, the update commits anyway (ambiguous)
	paidErr  error
	failed   map[string]string
	maxNonce int64
	onMark   func()
	holder   string // lease token
	ctl      billing.SellerWorkerControl
	lists    int
}

func (l *swLedger) ListSponsoredSellerPayoutsForTreasuryAfter(_ context.Context, status, tr string, after billing.SellerPayoutCursor, limit int) ([]billing.SellerPayout, error) {
	l.lists++
	var out []billing.SellerPayout
	for _, r := range l.rows {
		if r.Status == status && r.Mode == "sponsored" && strings.EqualFold(r.TreasuryAddress, tr) &&
			(r.RequestedAtUTC > after.RequestedAtUTC || (r.RequestedAtUTC == after.RequestedAtUTC && r.PayoutID > after.PayoutID)) {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RequestedAtUTC != out[j].RequestedAtUTC {
			return out[i].RequestedAtUTC < out[j].RequestedAtUTC
		}
		return out[i].PayoutID < out[j].PayoutID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (l *swLedger) AcquireSellerWorkerLease(_ context.Context, ls billing.SellerWorkerLease, _ time.Duration, _ time.Time) (billing.SellerWorkerLeaseResult, error) {
	if l.holder != "" && l.holder != ls.Token {
		return billing.SellerWorkerLeaseResult{}, nil
	}
	l.holder = ls.Token
	return billing.SellerWorkerLeaseResult{Held: true}, nil
}
func (l *swLedger) ReleaseSellerWorkerLease(_ context.Context, _, tok string) error {
	if l.holder == tok {
		l.holder = ""
	}
	return nil
}
func (l *swLedger) GetSellerWorkerControl(context.Context, string) (billing.SellerWorkerControl, error) {
	c := l.ctl
	if c.Treasury == "" {
		c.NonceFloor = -1
	}
	return c, nil
}
func (l *swLedger) MaxSellerTreasuryNonce(context.Context, string) (int64, error) {
	return l.maxNonce, nil
}
func (l *swLedger) GetSellerPayout(_ context.Context, _, pid string) (billing.SellerPayout, error) {
	if r, ok := l.rows[pid]; ok {
		return *r, nil
	}
	return billing.SellerPayout{}, billing.ErrSellerPayoutNotFound
}
func (l *swLedger) MarkSellerPayoutSubmittedLeased(_ context.Context, pid, h string, n int64, now time.Time, tok string) (billing.SellerPayout, error) {
	*l.ops = append(*l.ops, "mark:"+pid)
	if l.onMark != nil {
		l.onMark()
	}
	if tok == "" || tok != l.holder {
		return billing.SellerPayout{}, billing.ErrSellerWorkerLeaseLost
	}
	r := l.rows[pid]
	if l.markErr != nil && !l.markCmt {
		return billing.SellerPayout{}, l.markErr
	}
	if r.Status != billing.SellerPayoutStatusQueued {
		return billing.SellerPayout{}, billing.ErrSellerPayoutStateInvalid
	}
	r.Status, r.TxHash, r.TxNonce, r.UpdatedAtUTC = billing.SellerPayoutStatusSubmitted, h, n, now.Format(time.RFC3339Nano)
	if n > l.maxNonce {
		l.maxNonce = n
	}
	return *r, l.markErr
}
func (l *swLedger) FailSellerPayoutAndRelease(_ context.Context, pid, rsn string, _ time.Time) (billing.SellerPayout, error) {
	*l.ops = append(*l.ops, "fail:"+pid)
	r := l.rows[pid]
	if r.Status != billing.SellerPayoutStatusQueued {
		return billing.SellerPayout{}, billing.ErrSellerPayoutStateInvalid
	}
	r.Status, r.FailureReason = billing.SellerPayoutStatusFailed, rsn
	l.failed[pid] = rsn
	return *r, nil
}
func (l *swLedger) MarkSellerPayoutPaid(_ context.Context, pid, from, h string, _ time.Time, v billing.BaseTransferVerifier) (billing.SellerPayout, error) {
	*l.ops = append(*l.ops, "paid?:"+pid)
	if v == nil {
		return billing.SellerPayout{}, billing.ErrSellerTransferVerifierUnavailable
	}
	if l.paidErr != nil {
		return billing.SellerPayout{}, l.paidErr
	}
	r := l.rows[pid]
	r.Status = billing.SellerPayoutStatusPaid
	return *r, nil
}

type swRPC struct {
	label   string
	nonce   uint64
	chainID uint64
	native  uint64
	usdc    int64
	ops     *[]string
	sent    [][]byte
	sendErr error
	mined   map[string]bool
}

func (r *swRPC) ChainID(context.Context) (uint64, error) { return r.chainID, nil }
func (r *swRPC) TransactionCount(context.Context, string) (uint64, error) {
	return r.nonce, nil
}
func (r *swRPC) SendRawTransaction(_ context.Context, raw []byte) (string, error) {
	*r.ops = append(*r.ops, "send:"+r.label)
	r.sent = append(r.sent, append([]byte(nil), raw...))
	return TxHash(raw), r.sendErr
}
func (r *swRPC) TransactionReceipt(_ context.Context, h string) (*Receipt, error) {
	if r.mined[strings.ToLower(h)] {
		return &Receipt{TxHash: strings.ToLower(h), BlockNumber: 99}, nil
	}
	return nil, nil
}
func (r *swRPC) TransactionByHash(context.Context, string) (*Transaction, error) { return nil, nil }
func (r *swRPC) BlockNumber(context.Context) (uint64, error)                     { return 100, nil }
func (r *swRPC) NativeBalance(context.Context, string) (uint64, error)           { return r.native, nil }
func (r *swRPC) Label() string                                                   { return r.label }
func (r *swRPC) CallContract(_ context.Context, to string, data []byte) ([]byte, error) {
	out := make([]byte, 32)
	big.NewInt(r.usdc).FillBytes(out)
	return out, nil
}

type swVerifier struct{}

func (swVerifier) CurrentBlockNumber(context.Context) (uint64, error) { return 100, nil }
func (swVerifier) VerifyBaseUSDCTransfer(context.Context, string, string, string, int64, uint64) (bool, error) {
	return false, errors.New("unused")
}
func (swVerifier) VerifyBaseTxInvalidated(context.Context, string, string, int64, string, uint64) (bool, error) {
	return false, errors.New("unused")
}

type swHarness struct {
	w      *SellerWorker
	l      *swLedger
	a, b   *swRPC
	ops    []string
	logs   *bytes.Buffer
	signer *LocalFileSigner
	now    time.Time
	mined  map[string]bool
}

func newSWHarness(t *testing.T, rows ...billing.SellerPayout) *swHarness {
	t.Helper()
	signer, err := NewLocalFileSignerFromKey(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	h := &swHarness{signer: signer, logs: &bytes.Buffer{}, now: swT0, mined: map[string]bool{}}
	h.l = &swLedger{rows: map[string]*billing.SellerPayout{}, ops: &h.ops, failed: map[string]string{}, maxNonce: -1}
	for i := range rows {
		r := rows[i]
		if r.TreasuryAddress == "" {
			r.TreasuryAddress = signer.FromAddress()
		}
		h.l.rows[r.PayoutID] = &r
	}
	mk := func(label string) *swRPC {
		return &swRPC{label: label, nonce: 7, chainID: BaseMainnetChainID, native: 1e15, usdc: 1_000_000_000, ops: &h.ops, mined: h.mined}
	}
	h.a, h.b = mk("a"), mk("b")
	h.w, err = NewSellerWorker(SellerWorkerConfig{
		Ledger: h.l, Signer: signer, TreasuryAddress: strings.ToLower(signer.FromAddress()), ProviderHotWallet: swHot,
		RPCs: []RPCClient{h.a, h.b}, Verifier: swVerifier{}, Now: func() time.Time { return h.now }, InitialNonce: 7, MinConfirmations: 2,
		Logger: zerolog.New(h.logs),
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func swQueued(id string, amt int64) billing.SellerPayout {
	return billing.SellerPayout{PayoutID: id, SellerAccountID: "s-" + id, PayoutAddress: swBuyer, AmountCredits: amt, MinBlockNumber: 90, Status: billing.SellerPayoutStatusQueued, Mode: "sponsored", TxNonce: -1, UpdatedAtUTC: swT0.Format(time.RFC3339Nano)}
}

func (h *swHarness) run(t *testing.T) {
	t.Helper()
	if err := h.w.RunOnce(context.Background()); err != nil {
		t.Logf("RunOnce: %v", err)
	}
}

func TestSellerWorkerPersistsBeforeBroadcastThenConfirms(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000), swQueued("p2", 2_000_000))
	h.l.paidErr = billing.ErrSellerTransferVerifierUnavailable
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "mark:p1,send:a,send:b" {
		t.Fatalf("ops = %s (want persist before broadcast, single payout)", got)
	}
	p1 := h.l.rows["p1"]
	if p1.Status != billing.SellerPayoutStatusSubmitted || p1.TxNonce != 7 {
		t.Fatalf("p1 = %+v", p1)
	}
	raw := h.a.sent[0]
	if !strings.EqualFold(TxHash(raw), p1.TxHash) || !bytes.Equal(raw, h.b.sent[0]) {
		t.Fatal("broadcast bytes must hash to the persisted tx_hash on every rpc")
	}
	tx, _, _, _, err := DecodeSignedEIP1559(raw)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := USDCTransferCalldata(swBuyer, 5_000_000)
	usdc, _ := AddressBytes(USDCContractAddressBase)
	if tx.ChainID != BaseMainnetChainID || tx.To != usdc || !bytes.Equal(tx.Data, want) || tx.Value.Sign() != 0 || tx.Nonce != 7 {
		t.Fatalf("tx = %+v", tx)
	}
	if from, _ := RecoverTxSender(raw); !strings.EqualFold(from, h.signer.FromAddress()) {
		t.Fatal(from)
	}

	// Unconfirmed: rebroadcast the same bytes, never sign p2 (serial nonce discipline).
	h.ops, h.a.nonce, h.b.nonce = nil, 8, 8
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "paid?:p1,send:a,send:b" {
		t.Fatalf("pending tick ops = %s", got)
	}
	if !bytes.Equal(h.a.sent[1], raw) || h.l.rows["p2"].Status != billing.SellerPayoutStatusQueued {
		t.Fatal("pending tick must only rebroadcast p1")
	}

	// Confirmed: p1 paid, then p2 signed at the next nonce.
	h.ops, h.l.paidErr = nil, nil
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "paid?:p1,mark:p2,send:a,send:b" {
		t.Fatalf("confirm tick ops = %s", got)
	}
	if h.l.rows["p1"].Status != billing.SellerPayoutStatusPaid || h.l.rows["p2"].TxNonce != 8 {
		t.Fatalf("p1=%+v p2=%+v", h.l.rows["p1"], h.l.rows["p2"])
	}
}

func TestSellerWorkerFrozenSellerFailsQueuedWithoutBroadcast(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.markErr = billing.ErrSellerFrozen
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "mark:p1,fail:p1" || h.l.failed["p1"] != billing.SellerFrozenFailureReason {
		t.Fatalf("ops = %s failed=%v", got, h.l.failed)
	}
}

func TestSellerWorkerMarkFailureNeverBroadcasts(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.markErr = errors.New("database is locked")
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "mark:p1" {
		t.Fatalf("ops = %s", got)
	}
	if r := h.l.rows["p1"]; r.Status != billing.SellerPayoutStatusQueued || len(h.l.failed) != 0 {
		t.Fatalf("transient persist failure must leave the row queued: %+v", r)
	}

	// Terminal wallet rejection before broadcast releases the row.
	h.ops, h.l.markErr = nil, billing.ErrSellerPayoutSelfDealing
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "mark:p1,fail:p1" || h.l.failed["p1"] == "" {
		t.Fatalf("ops = %s failed=%v", got, h.l.failed)
	}
}

func TestSellerWorkerAmbiguousPersistRebroadcastsOnlyPersistedHash(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.markErr, h.l.markCmt = errors.New("commit result unknown"), true
	h.l.paidErr = billing.ErrSellerTransferVerifierUnavailable
	h.run(t) // committed despite the error: re-read confirms and broadcasts
	if got := strings.Join(h.ops, ","); got != "mark:p1,send:a,send:b" {
		t.Fatalf("ops = %s", got)
	}
	h.ops = nil
	h.l.rows["p1"].TxHash = "0x" + strings.Repeat("e", 64) // ledger says a different tx
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "paid?:p1" {
		t.Fatalf("must not broadcast bytes whose hash is not persisted: %s", got)
	}
}

func TestSellerWorkerRejectsBadRowsBeforeSigning(t *testing.T) {
	treasuryRow := swQueued("p3", 5_000_000)
	h := newSWHarness(t, swQueued("p1", billing.DefaultMaxSellerPayoutPerTxCredits+1), swQueued("p2", 5_000_000), treasuryRow)
	h.l.rows["p2"].MinBlockNumber = 0
	h.l.rows["p3"].PayoutAddress = h.signer.FromAddress()
	for i := 0; i < 3; i++ {
		h.run(t)
	}
	if got := strings.Join(h.ops, ","); got != "fail:p1,fail:p2,fail:p3" {
		t.Fatalf("ops = %s", got)
	}
	if len(h.a.sent) != 0 {
		t.Fatal("rejected rows must never be broadcast")
	}
}

func TestSellerWorkerHoldsOnNonceAndFundingProblems(t *testing.T) {
	for name, mut := range map[string]func(h *swHarness){
		"rpc_disagree":   func(h *swHarness) { h.b.nonce = 8 },
		"ledger_ahead":   func(h *swHarness) { h.l.maxNonce = 7 },
		"chain_ahead":    func(h *swHarness) { h.l.maxNonce = 5 },
		"fresh_mismatch": func(h *swHarness) { h.w.cfg.InitialNonce = 0 },
		"wrong_chain":    func(h *swHarness) { h.b.chainID = 1 },
		"no_usdc":        func(h *swHarness) { h.b.usdc = 4_999_999 },
		"no_gas":         func(h *swHarness) { h.a.native = 1 },
	} {
		h := newSWHarness(t, swQueued("p1", 5_000_000))
		mut(h)
		h.run(t)
		for _, op := range h.ops {
			if strings.HasPrefix(op, "mark:") || strings.HasPrefix(op, "send:") || strings.HasPrefix(op, "fail:") {
				t.Fatalf("%s: must hold without signing or releasing: %v", name, h.ops)
			}
		}
		if h.l.rows["p1"].Status != billing.SellerPayoutStatusQueued {
			t.Fatalf("%s: p1 = %+v", name, h.l.rows["p1"])
		}
	}
}

func TestSellerWorkerStuckAndFailedVerificationAlert(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.paidErr = billing.ErrSellerTransferVerifierUnavailable
	h.run(t)
	h.now = swT0.Add(31 * time.Minute)
	h.run(t)
	h.run(t) // rate-limited: one alert per threshold window
	if n := strings.Count(h.logs.String(), `"payout_seller_stuck"`); n != 1 {
		t.Fatalf("stuck alerts = %d\n%s", n, h.logs.String())
	}
	h.l.paidErr = billing.ErrSellerTransferVerificationFailed
	h.run(t)
	if !strings.Contains(h.logs.String(), `"payout_seller_tx_verification_failed"`) || h.l.rows["p1"].Status != billing.SellerPayoutStatusSubmitted {
		t.Fatal("failed verification must alert and never release a submitted row")
	}
	for _, op := range h.ops {
		if strings.HasPrefix(op, "fail:") {
			t.Fatal("submitted row released")
		}
	}
}

type swTamperSigner struct{ *LocalFileSigner }

func (s swTamperSigner) SignTx(ctx context.Context, unsigned []byte) ([]byte, string, error) {
	tx, err := decodeUnsignedForSigning(mustItems(unsigned))
	if err != nil {
		return nil, "", err
	}
	tx.Data[len(tx.Data)-1]++ // different amount
	u, _ := tx.UnsignedRLP()
	return s.LocalFileSigner.SignTx(ctx, u)
}

func mustItems(unsigned []byte) [][]byte {
	items, _, _ := rlpDecodeList(unsigned[1:])
	return items
}

func TestSellerWorkerRejectsTamperedSignature(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.w.cfg.Signer = swTamperSigner{h.signer}
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "fail:p1" || h.l.failed["p1"] != "seller_worker_signed_tx_mismatch" {
		t.Fatalf("ops = %s failed=%v", got, h.l.failed)
	}
}

func TestNewSellerWorkerFailsClosed(t *testing.T) {
	signer, _ := NewLocalFileSignerFromKey(bytes.Repeat([]byte{0x42}, 32))
	hotSigner, _ := NewLocalFileSignerFromKey(bytes.Repeat([]byte{0x43}, 32))
	ops := []string{}
	l := &swLedger{ops: &ops}
	rpcs := []RPCClient{&swRPC{label: "a", ops: &ops}, &swRPC{label: "b", ops: &ops}}
	base := SellerWorkerConfig{Ledger: l, Signer: signer, TreasuryAddress: signer.FromAddress(), ProviderHotWallet: swHot, RPCs: rpcs, Verifier: swVerifier{}}
	if w, err := NewSellerWorker(base); err != nil || w.cfg.MinConfirmations != 3 {
		t.Fatal("default depth must match config's default of 3:", err)
	}
	for name, mut := range map[string]func(*SellerWorkerConfig){
		"confs_below_floor": func(c *SellerWorkerConfig) { c.MinConfirmations = 1 },
		"signer_mismatch":   func(c *SellerWorkerConfig) { c.TreasuryAddress = swBuyer },
		"treasury_is_hot": func(c *SellerWorkerConfig) {
			c.Signer, c.TreasuryAddress, c.ProviderHotWallet = hotSigner, hotSigner.FromAddress(), strings.ToLower(hotSigner.FromAddress())
		},
		"one_rpc":      func(c *SellerWorkerConfig) { c.RPCs = rpcs[:1] },
		"nil_rpc":      func(c *SellerWorkerConfig) { c.RPCs = []RPCClient{rpcs[0], nil} },
		"no_verifier":  func(c *SellerWorkerConfig) { c.Verifier = nil },
		"bad_hot":      func(c *SellerWorkerConfig) { c.ProviderHotWallet = "nope" },
		"fee_inverted": func(c *SellerWorkerConfig) { c.MaxPriorityFeeWei, c.MaxFeeWei = 10, 5 },
	} {
		c := base
		mut(&c)
		if _, err := NewSellerWorker(c); !errors.Is(err, ErrSellerWorkerConfig) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

func TestSellerWorkerParkedMinedRowDoesNotBlock(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	s := swQueued("p2", 1_000_000)
	s.Status, s.TreasuryAddress, s.TxHash, s.TxNonce = billing.SellerPayoutStatusSubmitted, h.signer.FromAddress(), "0x"+strings.Repeat("d", 64), 6
	h.l.rows["p2"], h.l.maxNonce, h.mined[s.TxHash] = &s, 6, true
	h.l.paidErr = billing.ErrSellerPayoutSelfDealing // landed but finalization refused
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "paid?:p2,mark:p1,send:a,send:b" || h.l.rows["p1"].TxNonce != 7 {
		t.Fatalf("ops = %s", got)
	}
	if !strings.Contains(h.logs.String(), `"payout_seller_confirm_blocked"`) || h.l.rows["p2"].Status != billing.SellerPayoutStatusSubmitted {
		t.Fatal("parked row must alert and stay submitted")
	}
}

func TestSellerWorkerRestartRebuildsIdenticalTx(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.paidErr = billing.ErrSellerTransferVerifierUnavailable
	h.run(t)
	raw := h.a.sent[0]
	h.w.Release(context.Background()) // clean shutdown hands the lease over
	fresh, err := NewSellerWorker(h.w.cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.w, h.ops = fresh, nil
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "paid?:p1,send:a,send:b" || !bytes.Equal(h.a.sent[1], raw) {
		t.Fatalf("restart must rebroadcast the persisted tx: %s", got)
	}
}

func TestSellerWorkerShutdownDoesNotSplitPersistAndBroadcast(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	ctx, cancel := context.WithCancel(context.Background())
	h.l.onMark = cancel
	_ = h.w.RunOnce(ctx)
	if got := strings.Join(h.ops, ","); got != "mark:p1,send:a,send:b" {
		t.Fatalf("ops = %s", got)
	}
}

type swErrSigner struct{ *LocalFileSigner }

func (swErrSigner) SignTx(context.Context, []byte) ([]byte, string, error) {
	return nil, "", ErrSignerUnavailable
}

func TestSellerWorkerTransientSignErrorKeepsQueued(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.w.cfg.Signer = swErrSigner{h.signer}
	h.run(t)
	if len(h.ops) != 0 || h.l.rows["p1"].Status != billing.SellerPayoutStatusQueued {
		t.Fatalf("ops=%v row=%+v", h.ops, h.l.rows["p1"])
	}
}

func TestSellerWorkerTreasuryAlertsPageOnce(t *testing.T) {
	for ev, mut := range map[string]func(*swHarness){
		"payout_seller_underfunded":    func(h *swHarness) { h.a.usdc = 1 },
		"payout_seller_nonce_mismatch": func(h *swHarness) { h.l.maxNonce = 5 }, // stale ledger copy or out-of-band key use
	} {
		h := newSWHarness(t, swQueued("p1", 5_000_000))
		mut(h)
		h.run(t)
		h.run(t)
		if n := strings.Count(h.logs.String(), `"`+ev+`"`); n != 1 || len(h.ops) != 0 {
			t.Fatalf("%s: alerts=%d ops=%v", ev, n, h.ops)
		}
	}
}

func TestSellerWorkerBroadcastNonceTooLowIsNotAccepted(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.a.sendErr, h.b.sendErr = &RPCError{Code: -32000, Message: "nonce too low"}, &RPCError{Code: -32000, Message: "nonce too low"}
	h.run(t)
	if !strings.Contains(h.logs.String(), `"payout_seller_broadcast_failed"`) {
		t.Fatal("nonce too low must not count as an accepted broadcast")
	}
}

func TestSellerWorkerDuplicateNoncePages(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.markErr = billing.ErrSellerPayoutDuplicateNonce // e.g. a self_submit row already holds nonce 7
	h.run(t)
	h.run(t)
	if n := strings.Count(h.logs.String(), `"payout_seller_nonce_mismatch"`); n != 1 || len(h.a.sent) != 0 || h.l.rows["p1"].Status != billing.SellerPayoutStatusQueued {
		t.Fatalf("alerts=%d sent=%d row=%+v", n, len(h.a.sent), h.l.rows["p1"])
	}
}

func TestSellerWorkerShallowReceiptHoldsNextNonce(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	s := swQueued("p2", 1_000_000)
	s.Status, s.TreasuryAddress, s.TxHash, s.TxNonce = billing.SellerPayoutStatusSubmitted, h.signer.FromAddress(), "0x"+strings.Repeat("d", 64), 6
	h.l.rows["p2"], h.l.maxNonce, h.mined[s.TxHash] = &s, 6, true
	h.l.paidErr = billing.ErrSellerPayoutSelfDealing
	h.w.cfg.MinConfirmations = 3 // receipt at 99, head 100: depth 2
	h.run(t)
	if h.l.rows["p1"].Status != billing.SellerPayoutStatusQueued || len(h.a.sent) != 0 {
		t.Fatal("a receipt shallower than MinConfirmations must hold the next nonce")
	}
	h.w.cfg.MinConfirmations = 2
	h.run(t)
	if h.l.rows["p1"].TxNonce != 7 {
		t.Fatal("depth 2 meets MinConfirmations 2")
	}
}

func TestSellerWorkerTransientConfirmErrorDoesNotPark(t *testing.T) {
	h := newSWHarness(t)
	s := swQueued("p2", 1_000_000)
	s.Status, s.TreasuryAddress, s.TxHash, s.TxNonce = billing.SellerPayoutStatusSubmitted, h.signer.FromAddress(), "0x"+strings.Repeat("d", 64), 6
	h.l.rows["p2"], h.l.maxNonce, h.mined[s.TxHash] = &s, 6, true
	h.l.paidErr = errors.New("database is locked")
	h.run(t)
	if _, parked := h.w.parked["p2"]; parked {
		t.Fatal("a transient finalization error must be retried next tick, not parked")
	}
	h.l.paidErr = billing.ErrSellerPayoutSelfDealing
	h.run(t)
	if _, parked := h.w.parked["p2"]; !parked {
		t.Fatal("a terminal refusal parks the mined row")
	}
}

func TestSellerWorkerPausedConfirmsButNeverSigns(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.ctl = billing.SellerWorkerControl{Treasury: "x", Paused: true, NonceFloor: -1, Reason: "incident"}
	h.run(t)
	if len(h.ops) != 0 || h.l.lists == 0 || h.l.holder == "" {
		t.Fatalf("a paused worker keeps its lease and confirm pass but never signs: ops=%v lists=%d holder=%q", h.ops, h.l.lists, h.l.holder)
	}
	h.l.ctl.Paused = false
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "mark:p1,send:a,send:b" {
		t.Fatalf("resumed ops = %s", got)
	}
	// Paused again: the in-flight row is still confirmed, nothing new is signed.
	h.ops = h.ops[:0]
	h.l.ctl.Paused = true
	p2 := swQueued("p2", 1_000_000)
	h.l.rows["p2"] = &p2
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "paid?:p1" || h.l.rows["p1"].Status != billing.SellerPayoutStatusPaid {
		t.Fatalf("paused tick ops = %s, p1 = %s", got, h.l.rows["p1"].Status)
	}
}

func TestSellerWorkerStandsByWithoutLease(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.holder = "other-colour"
	h.run(t)
	if len(h.ops) != 0 || h.l.lists != 0 {
		t.Fatalf("non-holder must not list or broadcast: %v", h.ops)
	}
}

func TestSellerWorkerLostLeaseNeverBroadcasts(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.l.onMark = func() { h.l.holder = "taken-over" }
	h.run(t)
	if got := strings.Join(h.ops, ","); got != "mark:p1" || h.l.rows["p1"].Status != billing.SellerPayoutStatusQueued || h.w.held {
		t.Fatalf("fenced persist must not broadcast: %s", got)
	}
}

func TestSellerWorkerNonceFloorAfterExternalSend(t *testing.T) {
	h := newSWHarness(t, swQueued("p1", 5_000_000))
	h.a.nonce, h.b.nonce = 9, 9 // two treasury txs sent outside the worker
	h.run(t)
	if len(h.a.sent) != 0 {
		t.Fatal("gap without a floor must hold")
	}
	h.l.ctl = billing.SellerWorkerControl{Treasury: "x", NonceFloor: 9}
	h.run(t)
	if h.l.rows["p1"].TxNonce != 9 || len(h.a.sent) != 1 {
		t.Fatalf("floor must resume at nonce 9: %+v", h.l.rows["p1"])
	}
}

func TestSellerWorkerParkedRowsDoNotStarveQueued(t *testing.T) {
	h := newSWHarness(t)
	const parked = 3*sellerWorkerListLimit/2 + 1
	for i := 0; i < parked; i++ {
		s := swQueued(fmt.Sprintf("s%03d", i), 1_000_000)
		s.Status, s.TreasuryAddress, s.TxNonce = billing.SellerPayoutStatusSubmitted, h.signer.FromAddress(), int64(i)
		s.TxHash, s.RequestedAtUTC = fmt.Sprintf("0x%064x", i+1), swT0.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano)
		h.l.rows[s.PayoutID], h.mined[s.TxHash] = &s, true
	}
	q := swQueued("q", 2_000_000)
	q.TreasuryAddress, q.RequestedAtUTC = h.signer.FromAddress(), swT0.Add(time.Hour).Format(time.RFC3339Nano)
	h.l.rows["q"] = &q
	h.l.maxNonce, h.a.nonce, h.b.nonce = parked-1, parked, parked
	h.l.paidErr = billing.ErrSellerPayoutSelfDealing
	h.run(t)
	if h.l.rows["q"].Status != billing.SellerPayoutStatusSubmitted || h.l.rows["q"].TxNonce != parked || len(h.a.sent) != 1 {
		t.Fatalf("queued payout behind %d parked rows must be sent: %+v", parked, h.l.rows["q"])
	}
	if strings.Contains(h.logs.String(), `"payout_seller_backlog"`) {
		t.Fatal("parked rows within the scan bound must not page backlog")
	}
	h.ops = nil
	h.now = h.now.Add(time.Minute)
	h.run(t)
	if n := strings.Count(strings.Join(h.ops, ","), "paid?:s"); n != 0 {
		t.Fatalf("parked rows re-verified %d times inside StuckThreshold", n)
	}
}

func TestSellerWorkersShareOneLeaseOnRealStore(t *testing.T) {
	ctx := context.Background()
	rl, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	db := rl.DB()
	store, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewLocalFileSignerFromKey(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	st := swT0.Format("2006-01-02T15:04:05.000000000Z")
	for _, q := range []string{
		`INSERT INTO seller_earnings (charge_id,hold_id,offer_id,request_id,seller_account_id,amount_credits,created_at_utc,mature_at_utc) VALUES (1,'h1','o1','r1','s1',9000000,'` + st + `','` + st + `')`,
		`INSERT INTO seller_payouts (payout_id,seller_account_id,payout_address,treasury_address,amount_credits,min_block_number,status,mode,requested_at_utc,updated_at_utc) VALUES ('p1','s1','` + swBuyer + `','` + signer.FromAddress() + `',5000000,90,'queued','sponsored','` + st + `','` + st + `')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	type colour struct {
		w    *SellerWorker
		a, b *swRPC
		ops  []string
	}
	mk := func(name string) *colour {
		c := &colour{}
		rpc := func(l string) *swRPC {
			return &swRPC{label: name + l, nonce: 7, chainID: BaseMainnetChainID, native: 1e15, usdc: 1e9, ops: &c.ops, mined: map[string]bool{}}
		}
		c.a, c.b = rpc("a"), rpc("b")
		c.w, err = NewSellerWorker(SellerWorkerConfig{Ledger: store, Signer: signer, TreasuryAddress: signer.FromAddress(), ProviderHotWallet: swHot,
			RPCs: []RPCClient{c.a, c.b}, Verifier: swVerifier{}, Now: func() time.Time { return swT0 }, InitialNonce: 7, MinConfirmations: 2, Logger: zerolog.Nop()})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	blue, green := mk("blue"), mk("green")
	_ = blue.w.RunOnce(ctx)
	var wg sync.WaitGroup
	for _, c := range []*colour{blue, green} {
		wg.Add(1)
		go func(c *colour) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				_ = c.w.RunOnce(ctx)
			}
		}(c)
	}
	wg.Wait()
	if len(green.ops) != 0 || len(blue.a.sent) == 0 {
		t.Fatalf("only the lease holder may broadcast: blue=%d green=%v", len(blue.a.sent), green.ops)
	}
	p, err := store.GetSellerPayout(ctx, "s1", "p1")
	if err != nil || p.TxNonce != 7 || p.Status != billing.SellerPayoutStatusSubmitted {
		t.Fatalf("p1 = %+v, %v", p, err)
	}
	for _, raw := range blue.a.sent {
		if !strings.EqualFold(TxHash(raw), p.TxHash) {
			t.Fatal("holder broadcast a tx other than the persisted one")
		}
	}
	blue.w.Release(ctx)
	_ = green.w.RunOnce(ctx)
	if len(green.a.sent) != 1 || !strings.EqualFold(TxHash(green.a.sent[0]), p.TxHash) {
		t.Fatal("after handover the new holder must only rebroadcast the persisted tx")
	}
	if _, err := store.MarkSellerPayoutSubmittedLeased(ctx, "p1", p.TxHash, 7, swT0, blue.w.lease.Token); err != nil {
		t.Fatalf("idempotent re-mark of the same submission: %v", err)
	}
}
