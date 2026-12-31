package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

type fakeBaseHDChain struct {
	mu             sync.Mutex
	chainID        uint64
	head           uint64
	headErr        error
	receipts       map[string]*payout.Receipt
	receiptErr     error
	logErr         error
	failRangeAbove uint64
	omitLogHashes  map[string]bool
	receiptCalls   map[string]int
	logCalls       int
}

func (c *fakeBaseHDChain) ChainID(context.Context) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chainID != 0 {
		return c.chainID, nil
	}
	return 8453, nil
}

func (c *fakeBaseHDChain) BlockNumber(context.Context) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.headErr != nil {
		return 0, c.headErr
	}
	return c.head, nil
}

func (c *fakeBaseHDChain) TransactionReceipt(_ context.Context, hash string) (*payout.Receipt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.receiptCalls == nil {
		c.receiptCalls = make(map[string]int)
	}
	hl := strings.ToLower(hash)
	c.receiptCalls[hl]++
	if c.receiptErr != nil {
		return nil, c.receiptErr
	}
	r := c.receipts[hl]
	if r == nil {
		return nil, nil
	}
	cp := *r
	if cp.TxHash == "" {
		cp.TxHash = hl
	}
	return &cp, nil
}

func (c *fakeBaseHDChain) LogTransactions(context.Context, string, []string, uint64, uint64) ([]string, error) {
	return nil, nil // no shared pay_to deposits in these tests
}

func (c *fakeBaseHDChain) TransferLogsTo(_ context.Context, token string, recipients []string, from, to uint64) ([]payout.TransferLog, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logCalls++
	if c.logErr != nil {
		return nil, c.logErr
	}
	if c.failRangeAbove > 0 && to >= from && (to-from+1) > c.failRangeAbove {
		return nil, errors.New("eth_getLogs range too large")
	}
	var out []payout.TransferLog
	for hash, r := range c.receipts {
		if r == nil || r.BlockNumber < from || r.BlockNumber > to || c.omitLogHashes[strings.ToLower(hash)] {
			continue
		}
		for _, l := range r.Logs {
			if !strings.EqualFold(l.Address, token) || len(l.Topics) < 3 || !strings.EqualFold(l.Topics[0], transferTopic) {
				continue
			}
			for _, addr := range recipients {
				if strings.EqualFold(l.Topics[2], addressTopic(addr)) {
					out = append(out, payout.TransferLog{TxHash: strings.ToLower(hash), ToLower: strings.ToLower(addr), BlockNumber: r.BlockNumber})
				}
			}
		}
	}
	return out, nil
}

func makeERC20USDCTransferReceipt(block uint64, transfers ...struct {
	from   string
	to     string
	amount int64
}) *payout.Receipt {
	usdc := strings.ToLower(payout.USDCContractAddressBase)
	logs := make([]payout.ReceiptLog, 0, len(transfers))
	for _, tr := range transfers {
		logs = append(logs, payout.ReceiptLog{
			Address: usdc,
			Topics:  []string{transferTopic, addressTopic(tr.from), addressTopic(tr.to)},
			Data:    big.NewInt(tr.amount).FillBytes(make([]byte, 32)),
		})
	}
	return &payout.Receipt{Status: 1, BlockNumber: block, BlockHash: fmt.Sprintf("0x%064x", block), Logs: logs}
}

func newTestBaseHDService(t *testing.T, withPayTo bool) (*Service, *billing.Store, *fakeBaseHDChain, *fakeBaseHDChain) {
	t.Helper()
	rlStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "req.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rlStore.Close() })

	store, err := billing.NewStore(rlStore.DB())
	if err != nil {
		t.Fatal(err)
	}

	payTo := ""
	vc := ""
	if withPayTo {
		payTo = testPayTo
		vc, _ = payout.ParseAndCanonicalizeEIP55(testPayTo)
	}
	svc := New(Config{
		GatewayServiceToken: testToken,
		PayTo:               payTo,
		VerifyingContract:   vc,
		BaseHD: BaseHDConfig{
			XPub:              bip32Vec1M0hXPub,
			MinConfirmations:  2,
			MinDepositCredits: 1_000_000,
		},
		LeaseTTL: time.Minute,
		Logger:   zerolog.Nop(),
	}, store)
	c1 := &fakeBaseHDChain{head: 1000, receipts: map[string]*payout.Receipt{}}
	c2 := &fakeBaseHDChain{head: 1000, receipts: map[string]*payout.Receipt{}}
	svc.rpcs = []chain{c1, c2}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	return svc, store, c1, c2
}

func doPrepaidReq(svc *Service, method, path, acct string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(AccountIDHeader, acct)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func TestServiceBaseHD_IntentSubmitAndWalletFallback(t *testing.T) {
	svc, _, c1, c2 := newTestBaseHDService(t, true)
	verifyingContract, _ := payout.ParseAndCanonicalizeEIP55(testPayTo)
	payerKey, payerAddr := testWalletKeypair(t)

	// 1. Balance advertises base_hd and preserves shared PayTo deposit_address.
	balRec := doPrepaidReq(svc, http.MethodGet, Prefix+"balance", "acct_u1", nil)
	if balRec.Code != http.StatusOK {
		t.Fatalf("balance status = %d, body=%s", balRec.Code, balRec.Body.String())
	}
	var balBody map[string]any
	if err := json.Unmarshal(balRec.Body.Bytes(), &balBody); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(balBody["deposit_address"].(string), testPayTo) {
		t.Fatalf("deposit_address = %v, want %s", balBody["deposit_address"], testPayTo)
	}
	hdMeta := balBody["base_hd"].(map[string]any)
	if hdMeta["enabled"] != true || hdMeta["deposit_address"] != nil {
		t.Fatalf("unexpected initial base_hd metadata: %+v", hdMeta)
	}

	// 2. Request address-mode Base intent without even specifying an amount.
	intentRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_u1", map[string]any{
		"rail": "base_usdc",
		"mode": "address",
	})
	if intentRec.Code != http.StatusCreated {
		t.Fatalf("deposit-intent status = %d, body=%s", intentRec.Code, intentRec.Body.String())
	}
	var intentBody map[string]any
	if err := json.Unmarshal(intentRec.Body.Bytes(), &intentBody); err != nil {
		t.Fatal(err)
	}
	if intentBody["dedicated_address"] != true || intentBody["unique_usdc"] != nil || intentBody["id"] != nil {
		t.Fatalf("unexpected dedicated intent payload: %+v", intentBody)
	}
	addr1 := intentBody["deposit_address"].(string)
	if addr1 == "" || strings.EqualFold(addr1, testPayTo) {
		t.Fatalf("invalid derived address: %q", addr1)
	}

	// Subsequent GET /balance surfaces the assigned dedicated address inside base_hd.
	balRec2 := doPrepaidReq(svc, http.MethodGet, Prefix+"balance", "acct_u1", nil)
	var balBody2 map[string]any
	_ = json.Unmarshal(balRec2.Body.Bytes(), &balBody2)
	if balBody2["base_hd"].(map[string]any)["deposit_address"] != addr1 {
		t.Fatalf("base_hd.deposit_address = %v, want %s", balBody2["base_hd"], addr1)
	}

	// Second account receives a distinct immutable address.
	intent2Rec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_u2", map[string]any{"mode": "address"})
	var intent2Body map[string]any
	_ = json.Unmarshal(intent2Rec.Body.Bytes(), &intent2Body)
	addr2 := intent2Body["deposit_address"].(string)
	if strings.EqualFold(addr2, addr1) {
		t.Fatalf("two accounts received same Base HD address: %s", addr1)
	}

	// 3. Exchange withdrawal (e.g., 8.90 USDC after fee) with >= 2 confirmations credits cleanly without unique tag or signature.
	const exchangeHotWallet = "0x8888888888888888888888888888888888888888"
	const txCredited = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	c1.head, c2.head = 1005, 1005
	rcpt := makeERC20USDCTransferReceipt(1002, struct {
		from, to string
		amount   int64
	}{exchangeHotWallet, addr1, 8_900_000})
	c1.receipts[txCredited] = rcpt
	c2.receipts[txCredited] = rcpt

	subRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_u1", map[string]any{
		"tx_hash": txCredited,
	})
	if subRec.Code != http.StatusOK {
		t.Fatalf("deposit-tx status = %d, body=%s", subRec.Code, subRec.Body.String())
	}
	var subBody map[string]any
	_ = json.Unmarshal(subRec.Body.Bytes(), &subBody)
	if subBody["status"] != "credited" || subBody["credited_usdc"] != "8.900000" || subBody["dedicated_address"] != true {
		t.Fatalf("unexpected deposit-tx response: %+v", subBody)
	}

	// Replay returns 409 Conflict.
	replayRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_u1", map[string]any{"tx_hash": txCredited})
	if replayRec.Code != http.StatusConflict {
		t.Fatalf("replay status = %d, want 409", replayRec.Code)
	}

	// 4. Below min deposit returns 400 below_min_deposit.
	const txDust = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rcptDust := makeERC20USDCTransferReceipt(1002, struct {
		from, to string
		amount   int64
	}{exchangeHotWallet, addr1, 500_000})
	c1.receipts[txDust] = rcptDust
	c2.receipts[txDust] = rcptDust
	dustRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_u1", map[string]any{"tx_hash": txDust})
	if dustRec.Code != http.StatusBadRequest || !strings.Contains(dustRec.Body.String(), "below_min_deposit") {
		t.Fatalf("dust status = %d, body=%s", dustRec.Code, dustRec.Body.String())
	}

	// 5. Pending confirmations returns 202.
	const txPending = "0xcccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	rcptPending := makeERC20USDCTransferReceipt(1004, struct {
		from, to string
		amount   int64
	}{exchangeHotWallet, addr1, 2_000_000})
	c1.receipts[txPending] = rcptPending
	c2.receipts[txPending] = rcptPending
	pendRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_u1", map[string]any{"tx_hash": txPending})
	if pendRec.Code != http.StatusAccepted {
		t.Fatalf("pending status = %d, want 202", pendRec.Code)
	}

	// 6. RPC disagreement fails closed with 503.
	c2.receipts[txPending] = makeERC20USDCTransferReceipt(1002, struct {
		from, to string
		amount   int64
	}{exchangeHotWallet, addr1, 9_999_999})
	disagreeRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_u1", map[string]any{"tx_hash": txPending})
	if disagreeRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disagree status = %d, want 503", disagreeRec.Code)
	}

	// 6b. EIP-3009 AuthorizationUsed receipt must NOT double-credit via deposit-tx.
	const txX402 = "0x9999999999999999999999999999999999999999999999999999999999999999"
	usdcAddr := strings.ToLower(payout.USDCContractAddressBase)
	rcptX402 := &payout.Receipt{
		Status:      1,
		BlockNumber: 1002,
		BlockHash:   fmt.Sprintf("0x%064x", 1002),
		Logs: []payout.ReceiptLog{
			{Address: usdcAddr, Topics: []string{authorizationUsedTopic, addressTopic(exchangeHotWallet), testNonce}},
			{Address: usdcAddr, Topics: []string{transferTopic, addressTopic(exchangeHotWallet), addressTopic(addr1)}, Data: big.NewInt(5_000_000).FillBytes(make([]byte, 32))},
		},
	}
	c1.receipts[txX402] = rcptX402
	c2.receipts[txX402] = rcptX402
	x402Rec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_u1", map[string]any{"tx_hash": txX402})
	if x402Rec.Code != http.StatusBadRequest || !strings.Contains(x402Rec.Body.String(), "invalid_deposit_tx") {
		t.Fatalf("eip3009 rejection = %d, body=%s", x402Rec.Code, x402Rec.Body.String())
	}

	// 7. Wallet-mode intent & shared PayTo fallback still work even after acct_u1 has an HD address.
	ts := uint64(svc.now().Unix())
	sig := signWalletDepositIntentTest(t, payerKey, "acct_u1", payerAddr, testPayTo, verifyingContract, 5_000_000, ts)
	wIntentRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_u1", map[string]any{
		"mode":             "wallet",
		"sender_address":   payerAddr,
		"sender_signature": sig,
		"ts_utc":           ts,
		"amount":           "5.00",
	})
	if wIntentRec.Code != http.StatusCreated {
		t.Fatalf("wallet intent status = %d, body=%s", wIntentRec.Code, wIntentRec.Body.String())
	}
	c1.head, c2.head = 1008, 1008
	const txWallet = "0xdddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	rcptWallet := makeERC20USDCTransferReceipt(1006, struct {
		from, to string
		amount   int64
	}{strings.ToLower(payerAddr), testPayTo, 5_000_000})
	c1.receipts[txWallet] = rcptWallet
	c2.receipts[txWallet] = rcptWallet
	wSubRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_u1", map[string]any{
		"tx_hash": txWallet,
	})
	if wSubRec.Code != http.StatusOK || !strings.Contains(wSubRec.Body.String(), `"5.000000"`) {
		t.Fatalf("wallet fallback submit = %d, body=%s", wSubRec.Code, wSubRec.Body.String())
	}
}

func TestServiceBaseHD_ReconcileBatchWatermarkAndRejectedCache(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	var bs BaseHDDepositStore = store

	rec1 := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_b1", map[string]any{"mode": "address"})
	rec2 := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_b2", map[string]any{"mode": "address"})
	if rec1.Code != http.StatusCreated || rec2.Code != http.StatusCreated {
		t.Fatalf("intent create failed: %d %d", rec1.Code, rec2.Code)
	}
	var b1, b2 map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &b1)
	_ = json.Unmarshal(rec2.Body.Bytes(), &b2)
	addr1 := strings.ToLower(b1["deposit_address"].(string))
	addr2 := strings.ToLower(b2["deposit_address"].(string))

	// Advance chain and simulate one exchange batch tx paying BOTH accounts plus one dust tx to addr1.
	c1.head, c2.head = 1010, 1010
	const exchangeHotWallet = "0x7777777777777777777777777777777777777777"
	const batchTx = "0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	const dustTx = "0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	rcptBatch := makeERC20USDCTransferReceipt(1005,
		struct {
			from, to string
			amount   int64
		}{exchangeHotWallet, addr1, 10_123_456},
		struct {
			from, to string
			amount   int64
		}{exchangeHotWallet, addr2, 25_000_000},
	)
	rcptDust := makeERC20USDCTransferReceipt(1006, struct {
		from, to string
		amount   int64
	}{exchangeHotWallet, addr1, 400_000})
	c1.receipts[batchTx] = rcptBatch
	c2.receipts[batchTx] = rcptBatch
	c1.receipts[dustTx] = rcptDust
	c2.receipts[dustTx] = rcptDust

	// If one RPC fails the log lookup, fail closed so watermark does not advance past initial anchor (1000 - 10 = 990).
	c2.logErr = errors.New("log RPC down")
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	info0, _ := bs.GetBaseDepositAddress(context.Background(), "acct_b1")
	if info0.LastCheckedBlock != 990 {
		t.Fatalf("watermark advanced during log lookup failure: got %d, want 990", info0.LastCheckedBlock)
	}
	c2.logErr = nil

	// Inject transient error on c2 to prove watermark stops strictly before the retryable block (1005 -> 1004).
	c2.receiptErr = errors.New("temporary rpc error")
	svc.reconcileBaseHDDeposits(context.Background(), bs)

	bal1, _ := store.PrepaidBalanceFor(context.Background(), "acct_b1")
	if bal1.PaidCredits != 0 {
		t.Fatalf("expected 0 credits during retryable RPC failure, got %d", bal1.PaidCredits)
	}
	info1, _ := bs.GetBaseDepositAddress(context.Background(), "acct_b1")
	if info1.LastCheckedBlock != 1004 {
		t.Fatalf("watermark = %d, want 1004 (strictly before block 1005 retryable tx)", info1.LastCheckedBlock)
	}

	// Recover c2 -> batch tx credits BOTH accounts, dust stays cached as rejected, watermark advances to 1005 (confirmedTip 1008 minus 3-block overlap).
	c2.receiptErr = nil
	svc.reconcileBaseHDDeposits(context.Background(), bs)

	bal1, _ = store.PrepaidBalanceFor(context.Background(), "acct_b1")
	bal2, _ := store.PrepaidBalanceFor(context.Background(), "acct_b2")
	if bal1.PaidCredits != 10_123_456 || bal2.PaidCredits != 25_000_000 {
		t.Fatalf("unexpected balances after reconcile: b1=%d b2=%d", bal1.PaidCredits, bal2.PaidCredits)
	}
	info1, _ = bs.GetBaseDepositAddress(context.Background(), "acct_b1")
	if info1.LastCheckedBlock != 1005 {
		t.Fatalf("watermark = %d, want 1005 (1008 - 3 overlap)", info1.LastCheckedBlock)
	}

	// Rejected dust tx is NOT re-verified on another scan over block 1006 when viewed again at lower min deposit?
	// First check with same min deposit (1M): reset watermark artificially or test RejectedBaseHDDepositTxHashes directly.
	// Advance head & test multi-RPC log union: only c2 sees a follow-up transfer log,
	// while both c1 and c2 verify the receipt -> still discovered and credited!
	c1.head, c2.head = 1015, 1015
	const txUnion = "0x1212121212121212121212121212121212121212121212121212121212121212"
	rcptUnion := makeERC20USDCTransferReceipt(1012, struct {
		from, to string
		amount   int64
	}{exchangeHotWallet, addr1, 3_000_000})
	// Keep txUnion omitted from the logs of c1 so only c2 discovers it,
	// while both c1 and c2 verify the receipt.
	c1.omitLogHashes = map[string]bool{txUnion: true}
	c1.receipts[txUnion] = rcptUnion
	c2.receipts[txUnion] = rcptUnion
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	bal1After, _ := store.PrepaidBalanceFor(context.Background(), "acct_b1")
	if bal1After.PaidCredits != 13_123_456 {
		t.Fatalf("expected 13123456 after union top-up, got %d", bal1After.PaidCredits)
	}

	rej, err := bs.RejectedBaseHDDepositTxHashes(context.Background(), "acct_b1", []string{dustTx}, 1_000_000)
	if err != nil || !rej[dustTx] {
		t.Fatalf("expected dustTx cached rejected at $1 floor: %+v, %v", rej, err)
	}
	rejLowered, err := bs.RejectedBaseHDDepositTxHashes(context.Background(), "acct_b1", []string{dustTx}, 250_000)
	if err != nil || rejLowered[dustTx] {
		t.Fatalf("expected dustTx re-evaluated after floor lowered: %+v, %v", rejLowered, err)
	}

	// Lowering min deposit floor lets reconcileBaseHDDeposits re-evaluate and credit dustTx automatically!
	svc.baseHDMinDepositCredits = 250_000
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	bal1Reeval, _ := store.PrepaidBalanceFor(context.Background(), "acct_b1")
	if bal1Reeval.PaidCredits != 13_523_456 {
		t.Fatalf("expected 13523456 after min_deposit floor lowered to credit dustTx, got %d", bal1Reeval.PaidCredits)
	}
}

func TestServiceBaseHD_FailClosedReceiptsChainIDConfirmationsAndCache(t *testing.T) {
	// Case 1: BlockHash mismatch, TxHash mismatch, wrong ChainID, cached address offline & ignores amount.
	svc, _, c1, c2 := newTestBaseHDService(t, false)
	// Before an address is assigned and without shared PayTo, deposit-tx fails closed with base_address_not_assigned.
	noAddrRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_no_addr", map[string]any{
		"tx_hash": "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	})
	if noAddrRec.Code != http.StatusBadRequest || !strings.Contains(noAddrRec.Body.String(), "base_address_not_assigned") {
		t.Fatalf("expected 400 base_address_not_assigned, got %d body=%s", noAddrRec.Code, noAddrRec.Body.String())
	}

	// Assign address while ignoring oversized "amount": "2500".
	assignRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_sec", map[string]any{
		"mode":   "address",
		"amount": "2500",
	})
	if assignRec.Code != http.StatusCreated {
		t.Fatalf("assign failed: %d body=%s", assignRec.Code, assignRec.Body.String())
	}
	var assignBody map[string]any
	_ = json.Unmarshal(assignRec.Body.Bytes(), &assignBody)
	addr := strings.ToLower(assignBody["deposit_address"].(string))

	// Cached address is returned even if Base RPC heads fail.
	c1.headErr = errors.New("rpc1 down")
	c2.headErr = errors.New("rpc2 down")
	cachedRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_sec", map[string]any{
		"mode": "address",
	})
	if cachedRec.Code != http.StatusCreated {
		t.Fatalf("cached assign failed during RPC outage: %d body=%s", cachedRec.Code, cachedRec.Body.String())
	}
	var cachedBody map[string]any
	_ = json.Unmarshal(cachedRec.Body.Bytes(), &cachedBody)
	if !strings.EqualFold(cachedBody["deposit_address"].(string), addr) {
		t.Fatalf("cached address changed: got %v want %s", cachedBody["deposit_address"], addr)
	}
	c1.headErr, c2.headErr = nil, nil

	// Cross-RPC BlockHash mismatch -> 503.
	c1.head, c2.head = 1010, 1010
	const txHash = "0x1111111111111111111111111111111111111111111111111111111111111111"
	r1 := makeERC20USDCTransferReceipt(1005, struct {
		from, to string
		amount   int64
	}{"0x8888888888888888888888888888888888888888", addr, 2_000_000})
	r2 := makeERC20USDCTransferReceipt(1005, struct {
		from, to string
		amount   int64
	}{"0x8888888888888888888888888888888888888888", addr, 2_000_000})
	r2.BlockHash = "0x" + strings.Repeat("99", 32)
	c1.receipts[txHash], c2.receipts[txHash] = r1, r2
	bhRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_sec", map[string]any{"tx_hash": txHash})
	if bhRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("BlockHash mismatch status = %d, want 503 body=%s", bhRec.Code, bhRec.Body.String())
	}
	r2.BlockHash = r1.BlockHash

	// Receipt TxHash mismatch -> 503.
	r1.TxHash = "0x" + strings.Repeat("22", 32)
	thRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_sec", map[string]any{"tx_hash": txHash})
	if thRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("TxHash mismatch status = %d, want 503 body=%s", thRec.Code, thRec.Body.String())
	}
	r1.TxHash = txHash

	// Wrong ChainID (Base Sepolia 84532 instead of Base mainnet 8453) -> 503 & watcher skips cleanly.
	c2.chainID = 84532
	cidRec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-tx", "acct_sec", map[string]any{"tx_hash": txHash})
	if cidRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("wrong ChainID status = %d, want 503 body=%s", cidRec.Code, cidRec.Body.String())
	}
	c2.chainID = 8453

	// Case 2: MinConfirmations=6 keeps HD deposit pending at 2 confs, so shared PayTo intent still works at 2 confs!
	svc6, _, k1, k2 := newTestBaseHDService(t, true)
	svc6.baseHDMinConfirmations = 6
	assign6 := doPrepaidReq(svc6, http.MethodPost, Prefix+"deposit-intent", "acct_fb", map[string]any{"mode": "address"})
	if assign6.Code != http.StatusCreated {
		t.Fatalf("assign6 failed: %d", assign6.Code)
	}
	payerKey, payerAddr := testWalletKeypair(t)
	vc, _ := payout.ParseAndCanonicalizeEIP55(testPayTo)
	ts := uint64(svc6.now().Unix())
	sig := signWalletDepositIntentTest(t, payerKey, "acct_fb", payerAddr, testPayTo, vc, 3_000_000, ts)
	wi := doPrepaidReq(svc6, http.MethodPost, Prefix+"deposit-intent", "acct_fb", map[string]any{
		"mode":             "wallet",
		"sender_address":   payerAddr,
		"sender_signature": sig,
		"ts_utc":           ts,
		"amount":           "3.00",
	})
	if wi.Code != http.StatusCreated {
		t.Fatalf("wallet intent failed: %d body=%s", wi.Code, wi.Body.String())
	}
	k1.head, k2.head = 1009, 1009 // block 1007 has 2 confs (< 6 for BaseHD, >= 2 for PayTo)
	const txPayTo = "0x3333333333333333333333333333333333333333333333333333333333333333"
	rcptPayTo := makeERC20USDCTransferReceipt(1007, struct {
		from, to string
		amount   int64
	}{strings.ToLower(payerAddr), testPayTo, 3_000_000})
	k1.receipts[txPayTo], k2.receipts[txPayTo] = rcptPayTo, rcptPayTo
	fbSub := doPrepaidReq(svc6, http.MethodPost, Prefix+"deposit-tx", "acct_fb", map[string]any{"tx_hash": txPayTo})
	if fbSub.Code != http.StatusOK || !strings.Contains(fbSub.Body.String(), `"3.000000"`) {
		t.Fatalf("PayTo fallback at 2 confs with baseHD minConfirmations=6 failed: %d body=%s", fbSub.Code, fbSub.Body.String())
	}
}

func TestServiceBaseHD_AdaptiveBlockRangeAndErrorRotation(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	var bs BaseHDDepositStore = store

	rec1 := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_rot1", map[string]any{"mode": "address"})
	rec2 := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_rot2", map[string]any{"mode": "address"})
	if rec1.Code != http.StatusCreated || rec2.Code != http.StatusCreated {
		t.Fatalf("assign failed: %d %d", rec1.Code, rec2.Code)
	}
	var b1, b2 map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &b1)
	_ = json.Unmarshal(rec2.Body.Bytes(), &b2)
	addr2 := strings.ToLower(b2["deposit_address"].(string))

	// Block range spans 991..1000 (10 blocks); failRangeAbove=5 forces adaptive halving to 991..995 (5 blocks).
	c1.head, c2.head = 1002, 1002
	c1.failRangeAbove = 5
	const txSplit = "0x4444444444444444444444444444444444444444444444444444444444444444"
	rcpt := makeERC20USDCTransferReceipt(994, struct {
		from, to string
		amount   int64
	}{"0x8888888888888888888888888888888888888888", addr2, 4_000_000})
	c1.receipts[txSplit], c2.receipts[txSplit] = rcpt, rcpt

	svc.reconcileBaseHDDeposits(context.Background(), bs)
	bal2, _ := store.PrepaidBalanceFor(context.Background(), "acct_rot2")
	info2, _ := bs.GetBaseDepositAddress(context.Background(), "acct_rot2")
	if bal2.PaidCredits != 4_000_000 {
		t.Fatalf("adaptive range halving failed to credit acct_rot2: got %d, watch=%+v", bal2.PaidCredits, info2)
	}

	// Simulate an RPC failure that prevents watermark from advancing, and confirm checked_at_utc STILL updates
	// so the failing account rotates behind freshly added unchecked accounts in RecentlyViewedBaseDepositAddresses.
	c1.failRangeAbove = 0
	c1.logErr = errors.New("persistent log outage")
	svc.reconcileBaseHDDeposits(context.Background(), bs)

	rec3 := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_rot3", map[string]any{"mode": "address"})
	if rec3.Code != http.StatusCreated {
		t.Fatalf("assign3 failed: %d", rec3.Code)
	}
	due, err := bs.RecentlyViewedBaseDepositAddresses(context.Background(), svc.now().Add(-time.Hour), 10)
	if err != nil || len(due) != 3 {
		t.Fatalf("RecentlyViewedBaseDepositAddresses = (%+v, %v)", due, err)
	}
	if due[0].AccountID != "acct_rot3" {
		t.Fatalf("expected unchecked acct_rot3 first ahead of rotated failing accounts, got %q", due[0].AccountID)
	}
}

func TestServiceBaseHD_ReevaluateSixDustTxsWithoutStarvation(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	var bs BaseHDDepositStore = store

	rec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_dust6", map[string]any{"mode": "address"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("assign failed: %d", rec.Code)
	}
	var b map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	addr := strings.ToLower(b["deposit_address"].(string))

	c1.head, c2.head = 1020, 1020
	for i := 1; i <= 6; i++ {
		tx := fmt.Sprintf("0x%064d", i+50)
		rcpt := makeERC20USDCTransferReceipt(uint64(1000+i), struct {
			from, to string
			amount   int64
		}{"0x8888888888888888888888888888888888888888", addr, 400_000})
		c1.receipts[tx], c2.receipts[tx] = rcpt, rcpt
	}

	// First pass at $1.00 floor records all 6 txs as below_min_deposit across two ticks (4 verified per address tick).
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	bal0, _ := store.PrepaidBalanceFor(context.Background(), "acct_dust6")
	if bal0.PaidCredits != 0 {
		t.Fatalf("expected 0 credits at $1.00 floor, got %d", bal0.PaidCredits)
	}

	// Lower floor to $0.25 -> first tick credits 4 (pruning rejected rows), second tick credits remaining 2 (no LIMIT 4 starvation).
	svc.baseHDMinDepositCredits = 250_000
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	svc.reconcileBaseHDDeposits(context.Background(), bs)

	balAfter, _ := store.PrepaidBalanceFor(context.Background(), "acct_dust6")
	if balAfter.PaidCredits != 2_400_000 {
		t.Fatalf("expected all 6 dust txs (2400000) credited without LIMIT 4 starvation, got %d", balAfter.PaidCredits)
	}
	rem, err := bs.ReevaluableBaseHDRejectedTxHashes(context.Background(), "acct_dust6", 250_000, 10)
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected all rejected dust rows pruned after crediting, got %+v err=%v", rem, err)
	}
}

func TestServiceBaseHD_PrunedReevalDoesNotFreezeWatermarkAndNonRangeFailsFast(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	var bs BaseHDDepositStore = store

	rec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", "acct_pruned", map[string]any{"mode": "address"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("assign failed: %d", rec.Code)
	}
	var b map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	addr := strings.ToLower(b["deposit_address"].(string))

	// Record a dust tx at block 1002 and advance LastCheckedBlock to 1005.
	c1.head, c2.head = 1010, 1010
	const dustPruned = "0x5555555555555555555555555555555555555555555555555555555555555555"
	rcptDust := makeERC20USDCTransferReceipt(1002, struct {
		from, to string
		amount   int64
	}{"0x8888888888888888888888888888888888888888", addr, 400_000})
	c1.receipts[dustPruned], c2.receipts[dustPruned] = rcptDust, rcptDust
	svc.reconcileBaseHDDeposits(context.Background(), bs)

	// Lower min deposit and simulate RPC pruning old receipt for block 1002 while adding live deposit at 1010.
	svc.baseHDMinDepositCredits = 250_000
	delete(c1.receipts, dustPruned)
	delete(c2.receipts, dustPruned)
	c1.head, c2.head = 1014, 1014
	const liveTx = "0x6666666666666666666666666666666666666666666666666666666666666666"
	rcptLive := makeERC20USDCTransferReceipt(1010, struct {
		from, to string
		amount   int64
	}{"0x8888888888888888888888888888888888888888", addr, 5_000_000})
	c1.receipts[liveTx], c2.receipts[liveTx] = rcptLive, rcptLive

	svc.reconcileBaseHDDeposits(context.Background(), bs)
	bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_pruned")
	if bal.PaidCredits != 5_000_000 {
		t.Fatalf("expected liveTx credited despite pruned historical dust retryable: got %d", bal.PaidCredits)
	}
	info, _ := bs.GetBaseDepositAddress(context.Background(), "acct_pruned")
	if info.LastCheckedBlock != 1009 {
		t.Fatalf("watermark frozen by historical pruned re-eval: got %d, want 1009", info.LastCheckedBlock)
	}

	// Non-range RPC errors (like 429 rate limit exceeded) fail fast in a single call instead of bisecting.
	c1.head, c2.head = 1100, 1100
	c1.logErr = errors.New("429 rate limit exceeded")
	callsBefore := c1.logCalls
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	// One lookup for the newest blocks and one for older blocks, neither halved.
	if got := c1.logCalls - callsBefore; got > 2 {
		t.Fatalf("expected non-range 429 error to fail fast without halving, got %d log lookups", got)
	}
}

// baseHDTestAddress assigns an address to the account and returns it.
func baseHDTestAddress(t *testing.T, svc *Service, acct string) string {
	t.Helper()
	rec := doPrepaidReq(svc, http.MethodPost, Prefix+"deposit-intent", acct, map[string]any{"mode": "address"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("assign %s: %d %s", acct, rec.Code, rec.Body)
	}
	var body struct {
		Address string `json:"deposit_address"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return strings.ToLower(body.Address)
}

func baseHDTestDeposit(tx string, block uint64, to string, amount int64, chains ...*fakeBaseHDChain) {
	r := makeERC20USDCTransferReceipt(block, struct {
		from, to string
		amount   int64
	}{"0x8888888888888888888888888888888888888888", to, amount})
	for _, c := range chains {
		c.receipts[tx] = r
	}
}

func baseHDTestTx(i int) string { return fmt.Sprintf("0x%064x", i) }

func baseHDTestPaid(t *testing.T, store *billing.Store, acct string) int64 {
	t.Helper()
	b, err := store.PrepaidBalanceFor(context.Background(), acct)
	if err != nil {
		t.Fatal(err)
	}
	return b.PaidCredits
}

func baseHDTestCursor(t *testing.T, store *billing.Store, acct string) uint64 {
	t.Helper()
	a, err := store.GetBaseDepositAddress(context.Background(), acct)
	if err != nil {
		t.Fatal(err)
	}
	return a.LastCheckedBlock
}

// A buyer who comes back after a week has millions of unchecked blocks. A new
// deposit is credited on the next tick, one sent while nobody watched is found
// during catch-up, and the cursor never skips the blocks in between.
func TestServiceBaseHD_ReturningAddressCreditsNowAndCatchesUp(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	addr := baseHDTestAddress(t, svc, "acct_back")
	const head = 200_000
	c1.head, c2.head = head, head
	baseHDTestDeposit(baseHDTestTx(1), 90_000, addr, 7_000_000, c1, c2)
	baseHDTestDeposit(baseHDTestTx(2), head-10, addr, 5_000_000, c1, c2)

	svc.reconcileBaseHDDeposits(context.Background(), store)
	if got := baseHDTestPaid(t, store, "acct_back"); got != 5_000_000 {
		t.Fatalf("after one tick paid = %d, want the new deposit only", got)
	}
	if got := baseHDTestCursor(t, store, "acct_back"); got >= 90_000 {
		t.Fatalf("cursor %d skipped unchecked blocks", got)
	}
	for range 10 {
		svc.reconcileBaseHDDeposits(context.Background(), store)
	}
	if got := baseHDTestPaid(t, store, "acct_back"); got != 12_000_000 {
		t.Fatalf("after catch-up paid = %d, want both deposits once", got)
	}
	if got := baseHDTestCursor(t, store, "acct_back"); got != head-2-baseHDScanOverlapBlocks {
		t.Fatalf("cursor = %d, want caught up", got)
	}
}

// Base makes 100 blocks per 20-second tick. More watched addresses than one
// tick reads must all stay current, with a bounded number of lookups.
func TestServiceBaseHD_ManyAddressesKeepUpWithTheChain(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	const accounts, perTick = 150, 100
	addrs := make([]string, accounts)
	for i := range addrs {
		addrs[i] = baseHDTestAddress(t, svc, fmt.Sprintf("acct_many%03d", i))
	}
	now := svc.now()
	const ticks = 12
	for range ticks {
		c1.head += perTick
		c2.head += perTick
		now = now.Add(20 * time.Second)
		svc.now = func() time.Time { return now }
		svc.reconcileBaseHDDeposits(context.Background(), store)
	}
	if limit := ticks * (2 + baseHDCatchUpScansPerTick); c1.logCalls > limit {
		t.Fatalf("%d log lookups, want at most %d", c1.logCalls, limit)
	}
	for i := range addrs {
		if got := baseHDTestCursor(t, store, fmt.Sprintf("acct_many%03d", i)); got+2*perTick < c1.head {
			t.Fatalf("account %d fell behind: cursor %d, head %d", i, got, c1.head)
		}
	}
}

// An address whose transfer cannot be verified yet, and addresses flooded with
// small transfers, must not hold up anyone else.
func TestServiceBaseHD_StuckAndNoisyAddressesDoNotStarveOthers(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	tx := 100
	for i := range 4 {
		addr := baseHDTestAddress(t, svc, fmt.Sprintf("acct_noisy%d", i))
		for range 40 {
			tx++
			baseHDTestDeposit(baseHDTestTx(tx), 99_000, addr, 1, c1, c2)
		}
	}
	stuck := baseHDTestAddress(t, svc, "acct_stuck")
	baseHDTestDeposit(baseHDTestTx(1), 1_500, stuck, 9_000_000, c1)
	baseHDTestDeposit(baseHDTestTx(1), 1_501, stuck, 9_000_000, c2) // the endpoints disagree
	good := baseHDTestAddress(t, svc, "acct_good")
	baseHDTestDeposit(baseHDTestTx(2), 60_000, good, 3_000_000, c1, c2)
	baseHDTestDeposit(baseHDTestTx(3), 99_500, good, 4_000_000, c1, c2)
	c1.head, c2.head = 100_000, 100_000

	now := svc.now()
	tick := func() {
		now = now.Add(20 * time.Second)
		svc.now = func() time.Time { return now }
		svc.reconcileBaseHDDeposits(context.Background(), store)
	}
	tick()
	tick()
	if got := baseHDTestPaid(t, store, "acct_good"); got != 4_000_000 {
		t.Fatalf("new deposit behind noisy addresses: paid %d after two ticks", got)
	}
	for range 15 {
		tick()
	}
	if got := baseHDTestPaid(t, store, "acct_good"); got != 7_000_000 {
		t.Fatalf("older deposit behind a stuck address: paid %d", got)
	}
	if got := baseHDTestCursor(t, store, "acct_stuck"); got != 1_499 {
		t.Fatalf("stuck cursor = %d, want just before its open transfer", got)
	}
}

// When an endpoint only allows short ranges, the newest blocks still come first.
func TestServiceBaseHD_ShortRangeLimitKeepsNewestBlocks(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	addr := baseHDTestAddress(t, svc, "acct_short")
	c1.head, c2.head = 100_000, 100_000
	c2.failRangeAbove = 200
	baseHDTestDeposit(baseHDTestTx(1), 99_950, addr, 2_000_000, c1, c2)
	svc.reconcileBaseHDDeposits(context.Background(), store)
	if got := baseHDTestPaid(t, store, "acct_short"); got != 2_000_000 {
		t.Fatalf("paid %d, want the new deposit credited", got)
	}
}

// floodedChain times out on every lookup that covers a flooded address's block,
// as an endpoint does when the answer holds too many transfers.
type floodedChain struct {
	*fakeBaseHDChain
	flooded map[string]uint64
}

func (c *floodedChain) TransferLogsTo(ctx context.Context, token string, recipients []string, from, to uint64) ([]payout.TransferLog, error) {
	for _, r := range recipients {
		if block, ok := c.flooded[r]; ok && from <= block && block <= to {
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	return c.fakeBaseHDChain.TransferLogsTo(ctx, token, recipients, from, to)
}

// Addresses flooded with transfers are isolated: new and older deposits to
// every other address are still credited, wherever the flooded ones sit.
func TestServiceBaseHD_FloodedAddressesAreIsolated(t *testing.T) {
	for _, flooded := range [][]int{{0}, {30}, {59}, {0, 20, 40}} {
		t.Run(fmt.Sprint(flooded), func(t *testing.T) {
			svc, store, c1, c2 := newTestBaseHDService(t, false)
			svc.baseHDTickBudget = 400 * time.Millisecond
			svc.baseHDLookupTimeout = 30 * time.Millisecond
			now := svc.now()
			svc.now = func() time.Time { return now }
			slow := &floodedChain{fakeBaseHDChain: c1, flooded: map[string]uint64{}}
			svc.rpcs = []chain{slow, c2}
			addrs := make([]string, 60)
			for i := range addrs {
				now = now.Add(time.Millisecond)
				addrs[i] = baseHDTestAddress(t, svc, fmt.Sprintf("acct_f%02d", i))
			}
			// One flood is older, like a returning address's backlog; the other
			// stays in the newest blocks for the whole test.
			head := uint64(20_000)
			for n, i := range flooded {
				slow.flooded[addrs[i]] = map[bool]uint64{true: 1_100, false: head - 100}[n%2 == 0]
			}
			c1.head, c2.head = head, head
			baseHDTestDeposit(baseHDTestTx(1), 1_050, addrs[10], 6_000_000, c1, c2)
			baseHDTestDeposit(baseHDTestTx(2), head-50, addrs[11], 5_000_000, c1, c2)
			for range 40 {
				now = now.Add(20 * time.Second)
				head += 10
				c1.head, c2.head = head, head
				svc.reconcileBaseHDDeposits(context.Background(), store)
			}
			if got := baseHDTestPaid(t, store, "acct_f10"); got != 6_000_000 {
				t.Errorf("older deposit next to a flooded address: paid %d", got)
			}
			if got := baseHDTestPaid(t, store, "acct_f11"); got != 5_000_000 {
				t.Errorf("new deposit next to a flooded address: paid %d", got)
			}
			for i := range addrs {
				if _, bad := slow.flooded[addrs[i]]; bad {
					continue
				}
				if got := baseHDTestCursor(t, store, fmt.Sprintf("acct_f%02d", i)); got+200 < head {
					t.Errorf("account %d is stuck at %d, head %d", i, got, head)
				}
			}
		})
	}
}

// New small transfers on every tick must not use up the verifications that
// older deposits need.
func TestServiceBaseHD_SustainedDustLeavesRoomForOlderDeposits(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	good := baseHDTestAddress(t, svc, "acct_good")
	var noisy []string
	for i := range 5 {
		noisy = append(noisy, baseHDTestAddress(t, svc, fmt.Sprintf("acct_dust%d", i)))
	}
	baseHDTestDeposit(baseHDTestTx(1), 2_000, good, 3_000_000, c1, c2)
	head, tx, now := uint64(10_000), 10, svc.now()
	svc.now = func() time.Time { return now }
	for range 20 {
		head += 100
		c1.head, c2.head = head, head
		for range 4 {
			for _, addr := range noisy {
				tx++
				baseHDTestDeposit(baseHDTestTx(tx), head-50, addr, 1, c1, c2)
			}
		}
		now = now.Add(20 * time.Second)
		svc.reconcileBaseHDDeposits(context.Background(), store)
	}
	if got := baseHDTestPaid(t, store, "acct_good"); got != 3_000_000 {
		t.Fatalf("older deposit paid %d", got)
	}
}

// latentChain adds a delay to every call of a chain.
type latentChain struct {
	chain
	delay time.Duration
}

func (c latentChain) ChainID(ctx context.Context) (uint64, error) {
	time.Sleep(c.delay)
	return c.chain.ChainID(ctx)
}

func (c latentChain) BlockNumber(ctx context.Context) (uint64, error) {
	time.Sleep(c.delay)
	return c.chain.BlockNumber(ctx)
}

func (c latentChain) TransactionReceipt(ctx context.Context, hash string) (*payout.Receipt, error) {
	time.Sleep(c.delay)
	return c.chain.TransactionReceipt(ctx, hash)
}

// Slow endpoints and floods that use up the time for the newest blocks must
// still leave catch-up enough time to isolate a flooded address. The limits are
// one tenth of production.
func TestServiceBaseHD_CatchUpIsolatesFloodsUnderTimePressure(t *testing.T) {
	svc, store, c1, c2 := newTestBaseHDService(t, false)
	svc.baseHDTickBudget = baseHDReconcileTickBudget / 10
	svc.baseHDLookupTimeout = baseHDScanTimeout / 10
	now, head := svc.now(), uint64(20_000)
	svc.now = func() time.Time { return now }
	slow := &floodedChain{fakeBaseHDChain: c1, flooded: map[string]uint64{}}
	svc.rpcs = []chain{latentChain{slow, 15 * time.Millisecond}, latentChain{c2, 15 * time.Millisecond}}
	addrs := make([]string, 60)
	for i := range addrs {
		now = now.Add(time.Millisecond)
		addrs[i] = baseHDTestAddress(t, svc, fmt.Sprintf("acct_p%02d", i))
	}
	for i := range 8 {
		slow.flooded[addrs[i*7]] = head
	}
	slow.flooded[addrs[5]] = 1_100
	baseHDTestDeposit(baseHDTestTx(1), 1_200, addrs[10], 6_000_000, c1, c2)
	for range 40 {
		now = now.Add(20 * time.Second)
		head += 10
		c1.head, c2.head = head, head
		svc.reconcileBaseHDDeposits(context.Background(), store)
	}
	if got := baseHDTestPaid(t, store, "acct_p10"); got != 6_000_000 {
		t.Errorf("older deposit paid %d", got)
	}
	for i := range addrs {
		if _, bad := slow.flooded[addrs[i]]; bad {
			continue
		}
		if got := baseHDTestCursor(t, store, fmt.Sprintf("acct_p%02d", i)); got+1_000 < head {
			t.Errorf("account %d is stuck at %d, head %d", i, got, head)
		}
	}
	// Flooded addresses stay out of the groups the others share.
	for i := range 8 {
		if n := svc.baseHDHeadStrikes[fmt.Sprintf("acct_p%02d", i*7)]; n < baseHDSoloStrikes {
			t.Errorf("flooded account %d has %d strikes, want it alone", i*7, n)
		}
	}
}
