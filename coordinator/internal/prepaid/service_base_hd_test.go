package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	mu            sync.Mutex
	head          uint64
	headErr       error
	receipts      map[string]*payout.Receipt
	receiptErr    error
	logErr        error
	omitLogHashes map[string]bool
	receiptCalls  map[string]int
}

func (c *fakeBaseHDChain) ChainID(context.Context) (uint64, error) { return 8453, nil }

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
	return c.receipts[hl], nil
}

func (c *fakeBaseHDChain) LogTransactions(_ context.Context, _ string, topics []string, from, to uint64) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logErr != nil {
		return nil, c.logErr
	}
	wantTo := ""
	if len(topics) >= 3 {
		wantTo = strings.ToLower(topics[2])
	}
	usdc := strings.ToLower(payout.USDCContractAddressBase)
	var out []string
	for hash, r := range c.receipts {
		if r == nil || r.BlockNumber < from || r.BlockNumber > to || c.omitLogHashes[strings.ToLower(hash)] {
			continue
		}
		for _, l := range r.Logs {
			if strings.EqualFold(l.Address, usdc) && len(l.Topics) >= 3 &&
				strings.EqualFold(l.Topics[0], transferTopic) &&
				(wantTo == "" || strings.EqualFold(l.Topics[2], wantTo)) {
				out = append(out, hash)
				break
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
	return &payout.Receipt{Status: 1, BlockNumber: block, Logs: logs}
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

	// If one RPC fails LogTransactions, fail closed so watermark does not advance past a blind spot.
	c2.logErr = errors.New("log RPC down")
	svc.reconcileBaseHDDeposits(context.Background(), bs)
	info0, _ := bs.GetBaseDepositAddress(context.Background(), "acct_b1")
	if info0.LastCheckedBlock != 1000 {
		t.Fatalf("watermark advanced during LogTransactions failure: got %d, want 1000", info0.LastCheckedBlock)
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

	// Recover c2 -> batch tx credits BOTH accounts, dust stays cached as rejected, watermark advances to 1008 (confirmedTip).
	c2.receiptErr = nil
	svc.reconcileBaseHDDeposits(context.Background(), bs)

	bal1, _ = store.PrepaidBalanceFor(context.Background(), "acct_b1")
	bal2, _ := store.PrepaidBalanceFor(context.Background(), "acct_b2")
	if bal1.PaidCredits != 10_123_456 || bal2.PaidCredits != 25_000_000 {
		t.Fatalf("unexpected balances after reconcile: b1=%d b2=%d", bal1.PaidCredits, bal2.PaidCredits)
	}
	info1, _ = bs.GetBaseDepositAddress(context.Background(), "acct_b1")
	if info1.LastCheckedBlock != 1008 {
		t.Fatalf("watermark = %d, want 1008", info1.LastCheckedBlock)
	}

	// Rejected dust tx is NOT re-verified on another scan over block 1006 when viewed again at lower min deposit?
	// First check with same min deposit (1M): reset watermark artificially or test RejectedBaseHDDepositTxHashes directly.
	// Advance head & test multi-RPC log union: only c2 sees a follow-up transfer log in LogTransactions,
	// while both c1 and c2 verify the receipt -> still discovered and credited!
	c1.head, c2.head = 1015, 1015
	const txUnion = "0x1212121212121212121212121212121212121212121212121212121212121212"
	rcptUnion := makeERC20USDCTransferReceipt(1012, struct {
		from, to string
		amount   int64
	}{exchangeHotWallet, addr1, 3_000_000})
	// Keep txUnion omitted from c1.LogTransactions so only c2 discovers it,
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
}
