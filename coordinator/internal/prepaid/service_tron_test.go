package prepaid

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/billing/billingtest"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

const (
	testTronUSDTContract      = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	testTronUSDTContractHex20 = "a614f803b6fd780986a42c78ec9c7f77e6ded13c"
	testFakeUSDTContractHex20 = "1111111111111111111111111111111111111111"
	testTronSenderHex20       = "2222222222222222222222222222222222222222"
	testTronServiceToken      = "test-gw-token-tron"
)

type mockTronRPCState struct {
	mu            sync.RWMutex
	headBlock     uint64
	txs           map[string]*tronTransaction
	infos         map[string]*tronTransactionInfo
	recentByAddr  map[string][]string
	recentErr     bool
	recentValue   map[string]string // listed value per txid, when set
	hangTx        map[string]bool   // lookups of these txids never answer
	limited       bool              // refuse requests once allowance is used up
	refuseListOf  string            // always refuse to list this address
	failListOf    map[string]bool   // listings of these addresses always fail
	allowance     int
	served        int
	refused       int
	txLookupCalls map[string]int
	seenAPIKey    string
}

func newMockTronRPCServer(t *testing.T, state *mockTronRPCState) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		if k := r.Header.Get("TRON-PRO-API-KEY"); k != "" {
			state.seenAPIKey = k
		}
		refuse := state.limited && state.allowance <= 0 || state.refuseListOf != "" && strings.Contains(r.URL.Path, state.refuseListOf)
		if refuse {
			state.refused++
		} else {
			state.allowance--
			state.served++
		}
		state.mu.Unlock()
		if refuse {
			http.Error(w, `{"Error":"request credit rate exceeded, and the query server is suspended for 5 s"}`, http.StatusTooManyRequests)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wallet/getnowblock":
			state.mu.RLock()
			head := state.headBlock
			state.mu.RUnlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"block_header": map[string]any{
					"raw_data": map[string]any{"number": head, "timestamp": int64(1797768000000)},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/wallet/gettransactionbyid":
			var req struct {
				Value string `json:"value"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			key := strings.ToLower(req.Value)
			state.mu.Lock()
			if state.txLookupCalls == nil {
				state.txLookupCalls = make(map[string]int)
			}
			state.txLookupCalls[key]++
			tx := state.txs[key]
			hang := state.hangTx[key]
			state.mu.Unlock()
			if hang {
				<-r.Context().Done()
				return
			}
			if tx == nil {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_ = json.NewEncoder(w).Encode(tx)
		case r.Method == http.MethodPost && r.URL.Path == "/wallet/gettransactioninfobyid":
			var req struct {
				Value string `json:"value"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			state.mu.RLock()
			info := state.infos[strings.ToLower(req.Value)]
			state.mu.RUnlock()
			if info == nil {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_ = json.NewEncoder(w).Encode(info)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/accounts/") && strings.HasSuffix(r.URL.Path, "/transactions/trc20"):
			trimmed := strings.TrimPrefix(r.URL.Path, "/v1/accounts/")
			addr := strings.TrimSuffix(trimmed, "/transactions/trc20")
			state.mu.RLock()
			if state.recentErr || state.failListOf[addr] {
				state.mu.RUnlock()
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			ids := append([]string(nil), state.recentByAddr[addr]...)
			if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 && len(ids) > limit {
				ids = ids[:limit]
			}
			data := make([]map[string]any, 0, len(ids))
			for _, id := range ids {
				row := map[string]any{"transaction_id": id}
				if v, ok := state.recentValue[id]; ok {
					row["value"] = v
				}
				data = append(data, row)
			}
			state.mu.RUnlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func makeTronTransferFixture(txid, contractHex20, fromHex20, toHex20 string, amount *big.Int, blockNum uint64, contractRet, receiptResult string, includeReceipt bool) (*tronTransaction, *tronTransactionInfo) {
	tx := &tronTransaction{
		TxID: txid,
		Ret: []struct {
			ContractRet string `json:"contractRet"`
		}{{ContractRet: contractRet}},
	}
	valBytes := make([]byte, 32)
	if amount != nil {
		b := amount.Bytes()
		if len(b) <= 32 {
			copy(valBytes[32-len(b):], b)
		}
	}
	var receipt *tronReceipt
	if includeReceipt {
		receipt = &tronReceipt{Result: receiptResult}
	}
	info := &tronTransactionInfo{
		ID:             txid,
		BlockNumber:    blockNum,
		BlockTimeStamp: 1797767900000,
		Receipt:        receipt,
		Log: []tronEventLog{
			{
				Address: contractHex20,
				Topics: []string{
					trc20TransferTopicNoPrefix,
					strings.Repeat("0", 24) + fromHex20,
					strings.Repeat("0", 24) + toHex20,
				},
				Data: fmt.Sprintf("%064x", amount),
			},
		},
	}
	return tx, info
}

func openTestBillingStore(t *testing.T) *billing.Store {
	t.Helper()
	store, _ := openTestBillingStoreDB(t)
	return store
}

func openTestBillingStoreDB(t *testing.T) (*billing.Store, *sql.DB) {
	t.Helper()
	rl, err := requestlog.OpenStore(billingtest.MigratedPath(t))
	if err != nil {
		t.Fatalf("requestlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	store, err := billing.NewStore(rl.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	return store, rl.DB()
}

func newTestTronService(t *testing.T, s1, s2 *mockTronRPCState) (*Service, *billing.Store, *httptest.Server, *httptest.Server) {
	t.Helper()
	srv1 := newMockTronRPCServer(t, s1)
	srv2 := newMockTronRPCServer(t, s2)
	store := openTestBillingStore(t)

	svc := New(Config{
		GatewayServiceToken: testTronServiceToken,
		Tron: TronConfig{
			XPub:         testTronBIP44XPub,
			USDTContract: testTronUSDTContract,
			RPCURLs: []TronRPCEndpointConfig{
				{URL: srv1.URL, APIKey: "key-rpc-1", APIKeyHeader: "TRON-PRO-API-KEY"},
				{URL: srv2.URL},
			},
			MinConfirmations:  19,
			MinDepositCredits: 5_000_000,
		},
		Logger: zerolog.Nop(),
	}, store)
	for _, rpc := range svc.tronRPCs {
		rpc.(*httpTronRPCClient).pace.gap = 0
	}
	return svc, store, srv1, srv2
}

func doTronReq(svc *Service, method, route, accountID string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, Prefix+route, &buf)
	req.Header.Set("Authorization", "Bearer "+testTronServiceToken)
	req.Header.Set(AccountIDHeader, accountID)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func TestTronDeposits_EndToEndAndSecurityCases(t *testing.T) {
	s1 := &mockTronRPCState{headBlock: 68_000_100, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	s2 := &mockTronRPCState{headBlock: 68_000_100, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	svc, _, _, _ := newTestTronService(t, s1, s2)

	// 1. GET /balance advertises tron_trc20 rail.
	balRec := doTronReq(svc, http.MethodGet, "balance", "acct_alice", nil)
	if balRec.Code != http.StatusOK {
		t.Fatalf("balance status %d: %s", balRec.Code, balRec.Body)
	}
	var balBody map[string]any
	_ = json.Unmarshal(balRec.Body.Bytes(), &balBody)
	rails, _ := balBody["deposit_rails"].([]any)
	if len(rails) != 1 || rails[0] != "tron_trc20" {
		t.Fatalf("deposit_rails = %v, want [tron_trc20]", rails)
	}

	// 2. Create Tron deposit intents for Alice (index 0) and Bob (index 1).
	intentAlice := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_alice", map[string]any{"rail": "tron_trc20"})
	if intentAlice.Code != http.StatusCreated {
		t.Fatalf("alice intent status %d: %s", intentAlice.Code, intentAlice.Body)
	}
	var aliceResp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(intentAlice.Body.Bytes(), &aliceResp)
	if aliceResp.DepositAddress != "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH" {
		t.Fatalf("alice address = %q, want TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH", aliceResp.DepositAddress)
	}
	aliceHex20, _ := TronAddressToHex20(aliceResp.DepositAddress)

	intentBob := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_bob", map[string]any{"rail": "tron_trc20"})
	if intentBob.Code != http.StatusCreated {
		t.Fatalf("bob intent status %d: %s", intentBob.Code, intentBob.Body)
	}
	var bobResp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(intentBob.Body.Bytes(), &bobResp)
	if bobResp.DepositAddress == aliceResp.DepositAddress {
		t.Fatalf("alice and bob received identical deposit address")
	}

	addBoth := func(txid string, tx *tronTransaction, info *tronTransactionInfo) {
		s1.mu.Lock()
		s1.txs[txid], s1.infos[txid] = tx, info
		s1.mu.Unlock()
		s2.mu.Lock()
		s2.txs[txid], s2.infos[txid] = tx, info
		s2.mu.Unlock()
	}

	// 3. Valid deposit with exact net amount (19.234567 USDT after exchange withdrawal fee).
	txValid := strings.Repeat("a", 64)
	tx, info := makeTronTransferFixture(txValid, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(19_234_567), 68_000_050, "SUCCESS", "SUCCESS", true)
	addBoth(txValid, tx, info)

	// Cross-account front-run attempt: Bob submits Alice's txid -> rejected 400!
	bobFrontRun := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_bob", map[string]any{"rail": "tron_trc20", "tx_hash": txValid})
	if bobFrontRun.Code != http.StatusBadRequest {
		t.Fatalf("bob front-run status %d, want 400: %s", bobFrontRun.Code, bobFrontRun.Body)
	}

	// Alice submits her own valid txid -> 200 credited exact net amount!
	aliceOK := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txValid})
	if aliceOK.Code != http.StatusOK {
		t.Fatalf("alice submit status %d: %s", aliceOK.Code, aliceOK.Body)
	}
	var okBody map[string]any
	_ = json.Unmarshal(aliceOK.Body.Bytes(), &okBody)
	if okBody["credited_usdt"] != "19.234567" || okBody["available"] != "19.234567" {
		t.Fatalf("unexpected credit response: %v", okBody)
	}
	// Verify API key header was sent to RPC 1.
	s1.mu.RLock()
	seenKey := s1.seenAPIKey
	s1.mu.RUnlock()
	if seenKey != "key-rpc-1" {
		t.Fatalf("TRON-PRO-API-KEY not sent: got %q", seenKey)
	}

	// 4. Replay / idempotency -> 409 Conflict, balance unchanged.
	replay := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txValid})
	if replay.Code != http.StatusConflict {
		t.Fatalf("replay status %d, want 409: %s", replay.Code, replay.Body)
	}

	// 5. Concurrent double-submit of a fresh txid -> exactly 1 succeeds, 9 get 409.
	txConc := strings.Repeat("b", 64)
	txC, infoC := makeTronTransferFixture(txConc, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(10_000_000), 68_000_051, "SUCCESS", "SUCCESS", true)
	addBoth(txConc, txC, infoC)
	var wg sync.WaitGroup
	var okCount, conflictCount atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txConc})
			switch r.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusConflict:
				conflictCount.Add(1)
			default:
				t.Errorf("unexpected concurrent status %d: %s", r.Code, r.Body)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 1 || conflictCount.Load() != 9 {
		t.Fatalf("concurrent submit: ok=%d conflict=%d, want 1 and 9", okCount.Load(), conflictCount.Load())
	}

	// 6. REVERT in ret[0].contractRet -> 400 rejected.
	txRev := strings.Repeat("c", 64)
	txR, infoR := makeTronTransferFixture(txRev, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(10_000_000), 68_000_052, "REVERT", "SUCCESS", true)
	addBoth(txRev, txR, infoR)
	if r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txRev}); r.Code != http.StatusBadRequest {
		t.Fatalf("REVERT status %d, want 400", r.Code)
	}

	// 7. OUT_OF_ENERGY in receipt.result -> 400 rejected.
	txOOE := strings.Repeat("d", 64)
	txO, infoO := makeTronTransferFixture(txOOE, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(10_000_000), 68_000_053, "SUCCESS", "OUT_OF_ENERGY", true)
	addBoth(txOOE, txO, infoO)
	if r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txOOE}); r.Code != http.StatusBadRequest {
		t.Fatalf("OUT_OF_ENERGY status %d, want 400", r.Code)
	}

	// 8. Missing receipt -> 400 rejected.
	txNoRec := strings.Repeat("e", 64)
	txN, infoN := makeTronTransferFixture(txNoRec, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(10_000_000), 68_000_054, "SUCCESS", "", false)
	addBoth(txNoRec, txN, infoN)
	if r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txNoRec}); r.Code != http.StatusBadRequest {
		t.Fatalf("missing receipt status %d, want 400", r.Code)
	}

	// 9. Unconfirmed block (< 19 confirmations: head=68000100, block=68000082 -> 18 confs) -> 202 pending.
	txUnconf := strings.Repeat("f", 64)
	txU, infoU := makeTronTransferFixture(txUnconf, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(8_000_000), 68_000_082, "SUCCESS", "SUCCESS", true)
	addBoth(txUnconf, txU, infoU)
	if r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txUnconf}); r.Code != http.StatusAccepted {
		t.Fatalf("18-conf status %d, want 202: %s", r.Code, r.Body)
	}

	// 10. Fake USDT contract address -> 400 rejected.
	txFake := "1" + strings.Repeat("0", 63)
	txF, infoF := makeTronTransferFixture(txFake, testFakeUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(100_000_000), 68_000_055, "SUCCESS", "SUCCESS", true)
	addBoth(txFake, txF, infoF)
	if r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txFake}); r.Code != http.StatusBadRequest {
		t.Fatalf("fake USDT status %d, want 400", r.Code)
	}

	// 11. Under-minimum dust ($4.999999 < $5.00) -> 400 below_min_deposit.
	txDust := "2" + strings.Repeat("0", 63)
	txD, infoD := makeTronTransferFixture(txDust, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(4_999_999), 68_000_056, "SUCCESS", "SUCCESS", true)
	addBoth(txDust, txD, infoD)
	dustRec := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txDust})
	if dustRec.Code != http.StatusBadRequest || !strings.Contains(dustRec.Body.String(), "below_min_deposit") {
		t.Fatalf("dust status %d body %s, want 400 below_min_deposit", dustRec.Code, dustRec.Body)
	}

	// 12. uint256 overflow value -> 400 rejected.
	txOvf := "3" + strings.Repeat("0", 63)
	huge := new(big.Int).Lsh(big.NewInt(1), 200)
	txOv, infoOv := makeTronTransferFixture(txOvf, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, huge, 68_000_057, "SUCCESS", "SUCCESS", true)
	addBoth(txOvf, txOv, infoOv)
	if r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txOvf}); r.Code != http.StatusBadRequest {
		t.Fatalf("overflow status %d, want 400", r.Code)
	}

	// 13. Dual-RPC disagreement (RPC 1 says 10 USDT, RPC 2 says 20 USDT) -> 503 retryable, 0 credits.
	txDis := "4" + strings.Repeat("0", 63)
	txD1, infoD1 := makeTronTransferFixture(txDis, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(10_000_000), 68_000_058, "SUCCESS", "SUCCESS", true)
	txD2, infoD2 := makeTronTransferFixture(txDis, testTronUSDTContractHex20, testTronSenderHex20, aliceHex20, big.NewInt(20_000_000), 68_000_058, "SUCCESS", "SUCCESS", true)
	s1.mu.Lock()
	s1.txs[txDis], s1.infos[txDis] = txD1, infoD1
	s1.mu.Unlock()
	s2.mu.Lock()
	s2.txs[txDis], s2.infos[txDis] = txD2, infoD2
	s2.mu.Unlock()
	if r := doTronReq(svc, http.MethodPost, "deposit-tx", "acct_alice", map[string]any{"rail": "tron_trc20", "tx_hash": txDis}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("RPC disagreement status %d, want 503: %s", r.Code, r.Body)
	}

	// Verify Alice's final balance equals ONLY txValid (19.234567) + txConc (10.000000) = 29.234567!
	finalBal := doTronReq(svc, http.MethodGet, "balance", "acct_alice", nil)
	var fb map[string]any
	_ = json.Unmarshal(finalBal.Body.Bytes(), &fb)
	if fb["paid"] != "29.234567" {
		t.Fatalf("final paid = %v, want 29.234567", fb["paid"])
	}
}

func TestTronDeposits_BackgroundPollerAutoCredits(t *testing.T) {
	s1 := &mockTronRPCState{headBlock: 68_000_200, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	s2 := &mockTronRPCState{headBlock: 68_000_200, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	svc, store, _, _ := newTestTronService(t, s1, s2)
	svc.now = func() time.Time { return time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC) }

	// Buyer opens deposit modal -> gets assigned Tron address and added to watch list.
	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_auto", map[string]any{"rail": "tron_trc20"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("intent status %d: %s", rec.Code, rec.Body)
	}
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)

	// Confirmed 15 USDT arrives on both RPCs and appears in RPC1's TRC-20 listing.
	txAuto := "9" + strings.Repeat("8", 63)
	txA, infoA := makeTronTransferFixture(txAuto, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(15_000_000), 68_000_100, "SUCCESS", "SUCCESS", true)
	s1.mu.Lock()
	s1.txs[txAuto], s1.infos[txAuto] = txA, infoA
	s1.recentByAddr[resp.DepositAddress] = []string{txAuto}
	s1.mu.Unlock()
	s2.mu.Lock()
	s2.txs[txAuto], s2.infos[txAuto] = txA, infoA
	s2.mu.Unlock()

	// Run one background tick -> auto-credited without buyer pasting txid!
	svc.tick(context.Background())

	bal, err := store.PrepaidBalanceFor(context.Background(), "acct_auto")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PaidCredits != 15_000_000 {
		t.Fatalf("auto-credited PaidCredits = %d, want 15000000", bal.PaidCredits)
	}

	// Second tick is idempotent (no double-credit).
	svc.tick(context.Background())
	bal2, _ := store.PrepaidBalanceFor(context.Background(), "acct_auto")
	if bal2.PaidCredits != 15_000_000 {
		t.Fatalf("second tick double-credited: %d", bal2.PaidCredits)
	}
}

func TestTronDeposits_XPrvDisabledSafely(t *testing.T) {
	store := openTestBillingStore(t)

	svc := New(Config{
		GatewayServiceToken: testTronServiceToken,
		Tron: TronConfig{
			XPub: bip32Vec1MasterXPrv, // private key MUST NOT enable Tron!
			RPCURLs: []TronRPCEndpointConfig{
				{URL: "https://a.example"},
				{URL: "https://b.example"},
			},
		},
		Logger: zerolog.Nop(),
	}, store)
	if svc.tronOpen() {
		t.Fatalf("tronOpen() = true for xprv; must be disabled")
	}
	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_x", map[string]any{"rail": "tron_trc20"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when disabled", rec.Code)
	}
}

func TestTronDeposits_RejectedTxIDsNotReverifiedAcrossTicks(t *testing.T) {
	s1 := &mockTronRPCState{headBlock: 68_000_200, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	s2 := &mockTronRPCState{headBlock: 68_000_200, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	svc, store, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_negcache", map[string]any{"rail": "tron_trc20"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("intent status %d: %s", rec.Code, rec.Body)
	}
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)

	txDust := "a" + strings.Repeat("1", 63)
	txRevert := "b" + strings.Repeat("2", 63)
	txWrongContract := "c" + strings.Repeat("3", 63)
	txConfirming := "d" + strings.Repeat("4", 63)

	addBoth := func(id string, tx *tronTransaction, info *tronTransactionInfo) {
		s1.mu.Lock()
		s1.txs[id], s1.infos[id] = tx, info
		s1.mu.Unlock()
		s2.mu.Lock()
		s2.txs[id], s2.infos[id] = tx, info
		s2.mu.Unlock()
	}

	tx1, info1 := makeTronTransferFixture(txDust, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(4_990_000), 68_000_100, "SUCCESS", "SUCCESS", true)
	addBoth(txDust, tx1, info1)

	tx2, info2 := makeTronTransferFixture(txRevert, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(15_000_000), 68_000_101, "REVERT", "REVERT", true)
	addBoth(txRevert, tx2, info2)

	tx3, info3 := makeTronTransferFixture(txWrongContract, testFakeUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(25_000_000), 68_000_102, "SUCCESS", "SUCCESS", true)
	addBoth(txWrongContract, tx3, info3)

	// Confirming tx has only 5 confirmations (head=68_000_200, block=68_000_195).
	tx4, info4 := makeTronTransferFixture(txConfirming, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(10_000_000), 68_000_195, "SUCCESS", "SUCCESS", true)
	addBoth(txConfirming, tx4, info4)

	s1.mu.Lock()
	s1.recentByAddr[resp.DepositAddress] = []string{txDust, txRevert, txWrongContract, txConfirming}
	s1.mu.Unlock()

	// Tick 1: all 4 candidates verified once; the 3 final rejections are persisted,
	// while txConfirming stays pending (not rejected).
	svc.tick(context.Background())

	for _, id := range []string{txDust, txRevert, txWrongContract, txConfirming} {
		if got := s1.txLookupCalls[id]; got != 1 {
			t.Fatalf("tick 1 s1 lookup count for %s = %d, want 1", id[:8], got)
		}
	}

	// Tick 2 (still unconfirmed): rejected txids MUST NOT be re-verified; confirming tx IS re-checked.
	now = now.Add(20 * time.Second)
	svc.tick(context.Background())

	for _, id := range []string{txDust, txRevert, txWrongContract} {
		if got := s1.txLookupCalls[id]; got != 1 {
			t.Fatalf("tick 2 re-verified rejected tx %s: count=%d, want 1", id[:8], got)
		}
		if got := s2.txLookupCalls[id]; got != 1 {
			t.Fatalf("tick 2 s2 re-verified rejected tx %s: count=%d, want 1", id[:8], got)
		}
	}
	if got := s1.txLookupCalls[txConfirming]; got != 2 {
		t.Fatalf("tick 2 confirming tx lookup count = %d, want 2", got)
	}

	// Advance chain head past min_confirmations -> Tick 3 credits txConfirming without touching rejected txids.
	s1.mu.Lock()
	s1.headBlock = 68_000_220
	s1.mu.Unlock()
	s2.mu.Lock()
	s2.headBlock = 68_000_220
	s2.mu.Unlock()
	now = now.Add(20 * time.Second)
	svc.tick(context.Background())

	bal, err := store.PrepaidBalanceFor(context.Background(), "acct_negcache")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PaidCredits != 10_000_000 {
		t.Fatalf("PaidCredits = %d, want 10000000", bal.PaidCredits)
	}
	for _, id := range []string{txDust, txRevert, txWrongContract} {
		if got := s1.txLookupCalls[id]; got != 1 {
			t.Fatalf("tick 3 re-verified rejected tx %s: count=%d, want 1", id[:8], got)
		}
	}

	// Tick 4: credited + rejected txids are all skipped (0 new lookups).
	confirmCallsBefore := s1.txLookupCalls[txConfirming]
	now = now.Add(20 * time.Second)
	svc.tick(context.Background())
	if s1.txLookupCalls[txConfirming] != confirmCallsBefore {
		t.Fatalf("tick 4 re-verified already-credited tx")
	}

	// Tick 5: operator lowers min_deposit_credits below $4.99 -> txDust is automatically
	// re-evaluated and auto-credited, while permanent rejections (REVERT, wrong contract) stay skipped.
	svc.tronMinDepositCredits = 1_000_000
	now = now.Add(20 * time.Second)
	svc.tick(context.Background())

	balAfterLower, err := store.PrepaidBalanceFor(context.Background(), "acct_negcache")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor(after lower): %v", err)
	}
	if balAfterLower.PaidCredits != 14_990_000 {
		t.Fatalf("PaidCredits after lowering min_deposit_credits = %d, want 14990000", balAfterLower.PaidCredits)
	}
	if got := s1.txLookupCalls[txDust]; got != 2 {
		t.Fatalf("tick 5 dust lookup count = %d, want 2 (1 initial + 1 after threshold lowered)", got)
	}
	for _, id := range []string{txRevert, txWrongContract} {
		if got := s1.txLookupCalls[id]; got != 1 {
			t.Fatalf("tick 5 re-verified permanent rejection %s: count=%d, want 1", id[:8], got)
		}
	}
}

func TestTronDeposits_BoundedPerTickAndFairAddressRotation(t *testing.T) {
	s1 := &mockTronRPCState{headBlock: 68_000_200, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	s2 := &mockTronRPCState{headBlock: 68_000_200, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	svc, store, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	recFlood := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_flood", map[string]any{"rail": "tron_trc20"})
	recReal := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_real", map[string]any{"rail": "tron_trc20"})
	var floodResp, realResp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(recFlood.Body.Bytes(), &floodResp)
	_ = json.Unmarshal(recReal.Body.Bytes(), &realResp)
	floodHex20, _ := TronAddressToHex20(floodResp.DepositAddress)
	realHex20, _ := TronAddressToHex20(realResp.DepositAddress)

	// Flood acct_flood with 12 distinct dust txids.
	floodTxIDs := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		txid := fmt.Sprintf("%064x", i+1)
		floodTxIDs = append(floodTxIDs, txid)
		tx, info := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, floodHex20, big.NewInt(1_000_000), 68_000_100+uint64(i), "SUCCESS", "SUCCESS", true)
		s1.txs[txid], s1.infos[txid] = tx, info
		s2.txs[txid], s2.infos[txid] = tx, info
	}
	// Real 12 USDT deposit on acct_real.
	txReal := "f" + strings.Repeat("e", 63)
	txR, infoR := makeTronTransferFixture(txReal, testTronUSDTContractHex20, testTronSenderHex20, realHex20, big.NewInt(12_000_000), 68_000_150, "SUCCESS", "SUCCESS", true)
	s1.txs[txReal], s1.infos[txReal] = txR, infoR
	s2.txs[txReal], s2.infos[txReal] = txR, infoR

	s1.recentByAddr[floodResp.DepositAddress] = floodTxIDs
	s1.recentByAddr[realResp.DepositAddress] = []string{txReal}

	// One tick MUST cap acct_flood at tronVerifyPerAddressPerTick AND still credit acct_real in the same tick.
	svc.tick(context.Background())

	floodVerified := 0
	for _, id := range floodTxIDs {
		floodVerified += s1.txLookupCalls[id]
	}
	if floodVerified != tronVerifyPerAddressPerTick {
		t.Fatalf("flood address verified %d txids in 1 tick, want %d", floodVerified, tronVerifyPerAddressPerTick)
	}
	totalVerified := floodVerified + s1.txLookupCalls[txReal]
	if totalVerified > tronVerifyPerTick {
		t.Fatalf("total verified %d exceeded tronVerifyPerTick=%d", totalVerified, tronVerifyPerTick)
	}
	bal, err := store.PrepaidBalanceFor(context.Background(), "acct_real")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor(acct_real): %v", err)
	}
	if bal.PaidCredits != 12_000_000 {
		t.Fatalf("acct_real PaidCredits = %d, want 12000000 (starved by flood address)", bal.PaidCredits)
	}
}

func TestTronDeposits_DuplicateRPCHostDisabledSafely(t *testing.T) {
	store := openTestBillingStore(t)
	svc := New(Config{
		GatewayServiceToken: testTronServiceToken,
		Tron: TronConfig{
			XPub: testTronBIP44XPub,
			RPCURLs: []TronRPCEndpointConfig{
				{URL: "https://rpc.example.com/a"},
				{URL: "https://rpc.example.com/b"},
			},
		},
		Logger: zerolog.Nop(),
	}, store)
	if svc.tronOpen() {
		t.Fatalf("tronOpen() = true for duplicate RPC host; must fail closed")
	}
}

func TestTronDeposits_TickBudgetPreventsStall(t *testing.T) {
	store := openTestBillingStore(t)

	// Blocking Tron RPC handler that stalls until request context is cancelled.
	stallHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	srv1 := httptest.NewServer(stallHandler)
	defer srv1.Close()
	srv2 := httptest.NewServer(stallHandler)
	defer srv2.Close()

	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc := New(Config{
		GatewayServiceToken: testTronServiceToken,
		Tron: TronConfig{
			XPub: testTronBIP44XPub,
			RPCURLs: []TronRPCEndpointConfig{
				{URL: srv1.URL},
				{URL: srv2.URL},
			},
		},
		Logger: zerolog.Nop(),
	}, store)
	svc.now = func() time.Time { return now }
	svc.tronTickBudget = 150 * time.Millisecond

	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_stall", map[string]any{"rail": "tron_trc20"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("intent status %d: %s", rec.Code, rec.Body)
	}

	// Seed an expired x402 pending payment so we can prove the post-Tron phase of tick() still runs.
	_, err := store.BeginPrepaidPayment(context.Background(), billing.PrepaidPayment{
		Payer:         "0xpayer",
		Nonce:         "0xnonce1",
		AccountID:     "acct_stall",
		PayTo:         "0xpayto",
		AmountCredits: 5_000_000,
		FromBlock:     100,
		ValidBefore:   now.Add(-time.Hour).Unix(),
	}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}

	start := time.Now()
	svc.tick(context.Background())
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("tick() stalled for %v despite 150ms tronTickBudget", elapsed)
	}
}

func tronPendingFromBalance(t *testing.T, svc *Service, accountID string) map[string]any {
	t.Helper()
	rec := doTronReq(svc, http.MethodGet, "balance", accountID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("balance status %d: %s", rec.Code, rec.Body)
	}
	var body struct {
		Tron struct {
			Pending map[string]any `json:"pending_deposit"`
		} `json:"tron_trc20"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode balance: %v", err)
	}
	return body.Tron.Pending
}

func TestTronDeposits_BalanceShowsConfirmingDeposit(t *testing.T) {
	s1 := &mockTronRPCState{headBlock: 68_000_108, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	s2 := &mockTronRPCState{headBlock: 68_000_108, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	svc, store, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_pending", map[string]any{"rail": "tron_trc20"})
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)
	txid := "7" + strings.Repeat("6", 63)
	tx, info := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(25_000_000), 68_000_100, "SUCCESS", "SUCCESS", true)
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.txs[txid], st.infos[txid] = tx, info
		st.recentByAddr[resp.DepositAddress] = []string{txid}
		st.mu.Unlock()
	}

	svc.tick(context.Background())
	p := tronPendingFromBalance(t, svc, "acct_pending")
	if p["confirmations"] != float64(8) || !strings.HasPrefix(p["amount_usdt"].(string), "25") {
		t.Fatalf("pending_deposit = %v, want 25 USDT with 8 confirmations", p)
	}
	if other := tronPendingFromBalance(t, svc, "acct_other"); other != nil {
		t.Fatalf("another account sees pending_deposit %v", other)
	}
	if bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_pending"); bal.PaidCredits != 0 {
		t.Fatalf("confirming deposit changed the balance: %d", bal.PaidCredits)
	}

	now = now.Add(tronPendingTTL + time.Second)
	if p := tronPendingFromBalance(t, svc, "acct_pending"); p != nil {
		t.Fatalf("stale pending_deposit still shown: %v", p)
	}

	svc.tick(context.Background())
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.headBlock = 68_000_200
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_pending"); p != nil {
		t.Fatalf("credited deposit still pending: %v", p)
	}
	if bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_pending"); bal.PaidCredits != 25_000_000 {
		t.Fatalf("PaidCredits = %d, want 25000000", bal.PaidCredits)
	}
}

func TestTronDeposits_WatchWindowSlowsThenEnds(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	viewed := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	derive := func(uint32) (string, string, error) { return "TTest", "41aa", nil }
	if _, err := store.GetOrCreateTronDepositAddress(ctx, "acct_watch", derive, viewed); err != nil {
		t.Fatal(err)
	}
	due := func(now time.Time) bool {
		t.Helper()
		got, err := store.RecentlyViewedTronDepositAddresses(ctx, tronWatchDue(now), tronWatchPerTick)
		if err != nil {
			t.Fatal(err)
		}
		return len(got) == 1
	}
	for _, tc := range []struct {
		name         string
		age, checked time.Duration
		want         bool
	}{
		{"active, just checked", time.Hour, 20 * time.Second, true},
		{"idle, just checked", 3 * time.Hour, 20 * time.Second, false},
		{"idle, checked 11 minutes ago", 3 * time.Hour, 11 * time.Minute, true},
		{"23 hours old, checked 11 minutes ago", 23 * time.Hour, 11 * time.Minute, true},
		{"25 hours old, checked 11 minutes ago", 25 * time.Hour, 11 * time.Minute, false},
		{"25 hours old, checked 61 minutes ago", 25 * time.Hour, 61 * time.Minute, true},
		{"six days old, checked 59 minutes ago", 6 * 24 * time.Hour, 59 * time.Minute, false},
		{"six days old, checked 61 minutes ago", 6 * 24 * time.Hour, 61 * time.Minute, true},
		{"over seven days old", 7*24*time.Hour + time.Minute, time.Hour, false},
	} {
		now := viewed.Add(tc.age)
		if err := store.TouchTronDepositWatchCheck(ctx, "acct_watch", now.Add(-tc.checked)); err != nil {
			t.Fatal(err)
		}
		if got := due(now); got != tc.want {
			t.Errorf("%s: due = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTronDeposits_OpenAddressIsCheckedBeforeIdleBacklog(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	start := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	add := func(accountID string, at time.Time) {
		t.Helper()
		derive := func(i uint32) (string, string, error) {
			return fmt.Sprintf("T%d", i), fmt.Sprintf("41%d", i), nil
		}
		if _, err := store.GetOrCreateTronDepositAddress(ctx, accountID, derive, at); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 60; i++ {
		add(fmt.Sprintf("idle%d", i), start)
	}
	now := start.Add(3 * time.Hour)
	add("open0", now)
	poll := func() (open, idle int) {
		t.Helper()
		got, err := store.RecentlyViewedTronDepositAddresses(ctx, tronWatchDue(now), tronWatchPerTick)
		if err != nil {
			t.Fatal(err)
		}
		for i, a := range got {
			if strings.HasPrefix(a.AccountID, "open") {
				if open++; i >= open {
					t.Fatalf("open address is at place %d, after an idle one", i)
				}
			} else {
				idle++
			}
			if err := store.TouchTronDepositWatchCheck(ctx, a.AccountID, now); err != nil {
				t.Fatal(err)
			}
		}
		now = now.Add(20 * time.Second)
		return open, idle
	}
	for i := 0; i < 3; i++ {
		if open, idle := poll(); open != 1 || idle != tronWatchPerTick-1 {
			t.Fatalf("tick %d checked %d open and %d idle addresses", i, open, idle)
		}
	}
	// Many open addresses still leave room for idle ones.
	for i := 1; i < 30; i++ {
		add(fmt.Sprintf("open%d", i), now)
	}
	now = now.Add(tronRecentCheckInterval)
	if open, idle := poll(); open != 15 || idle != 5 {
		t.Fatalf("checked %d open and %d idle addresses, want 15 and 5", open, idle)
	}
}

func TestTronDeposits_IdleAddressIsFollowedWhileConfirming(t *testing.T) {
	newState := func() *mockTronRPCState {
		return &mockTronRPCState{headBlock: 68_000_108, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	}
	s1, s2 := newState(), newState()
	svc, store, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_idle", map[string]any{"rail": "tron_trc20"})
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)

	// The list is newest first: five new small transfers, then the deposit.
	var txids []string
	for i := 0; i < 6; i++ {
		amount := int64(1)
		if i == 5 {
			amount = 25_000_000
		}
		txid := fmt.Sprintf("%064x", i+1)
		tx, info := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(amount), 68_000_100, "SUCCESS", "SUCCESS", true)
		for _, st := range []*mockTronRPCState{s1, s2} {
			st.txs[txid], st.infos[txid] = tx, info
		}
		txids = append(txids, txid)
	}
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.recentByAddr[resp.DepositAddress] = txids
		st.mu.Unlock()
	}

	now = now.Add(3 * time.Hour)
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_idle"); p == nil {
		t.Fatal("confirming deposit is hidden behind newer small transfers")
	}
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.headBlock = 68_000_200
		st.mu.Unlock()
	}
	now = now.Add(20 * time.Second)
	svc.tick(context.Background())
	if bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_idle"); bal.PaidCredits != 25_000_000 {
		t.Fatalf("PaidCredits = %d one tick later, want 25000000", bal.PaidCredits)
	}
}

func TestTronDeposits_PendingClearedOnPermanentRejectAndAbsence(t *testing.T) {
	newState := func() *mockTronRPCState {
		return &mockTronRPCState{headBlock: 68_000_108, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	}
	s1, s2 := newState(), newState()
	svc, _, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_clear", map[string]any{"rail": "tron_trc20"})
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)
	txid := "8" + strings.Repeat("6", 63)
	tx, info := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(25_000_000), 68_000_100, "SUCCESS", "SUCCESS", true)
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.txs[txid], st.infos[txid] = tx, info
		st.recentByAddr[resp.DepositAddress] = []string{txid}
		st.mu.Unlock()
	}

	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_clear"); p == nil {
		t.Fatal("expected pending_deposit after initial confirming tick")
	}

	// Discovery failure on all RPCs must preserve the pending banner.
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.recentErr = true
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_clear"); p == nil {
		t.Fatal("pending_deposit cleared on transient discovery error")
	}

	// A list that lacks it is not enough while every endpoint still has it.
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.recentErr = false
		st.recentByAddr[resp.DepositAddress] = nil
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_clear"); p == nil {
		t.Fatal("pending_deposit cleared by one short listing")
	}

	// Gone from the list and from the network: cleared immediately.
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		delete(st.txs, txid)
		delete(st.infos, txid)
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_clear"); p != nil {
		t.Fatalf("pending_deposit still shown after disappearing from the network: %v", p)
	}

	// Re-observe confirming, then permanently reject once final (contractRet=REVERT).
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.recentByAddr[resp.DepositAddress] = []string{txid}
		st.txs[txid], st.infos[txid] = tx, info
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_clear"); p == nil {
		t.Fatal("expected pending_deposit again before rejection")
	}
	badTx, badInfo := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(25_000_000), 68_000_100, "REVERT", "REVERT", true)
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.headBlock = 68_000_200
		st.txs[txid], st.infos[txid] = badTx, badInfo
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_clear"); p != nil {
		t.Fatalf("pending_deposit still shown after permanent rejection: %v", p)
	}
}

func TestTronDeposits_PendingKeepsOldestConfirming(t *testing.T) {
	newState := func() *mockTronRPCState {
		return &mockTronRPCState{headBlock: 68_000_110, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	}
	s1, s2 := newState(), newState()
	svc, store, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_multi", map[string]any{"rail": "tron_trc20"})
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)

	olderID := "9" + strings.Repeat("1", 63)
	newerID := "9" + strings.Repeat("2", 63)
	olderTx, olderInfo := makeTronTransferFixture(olderID, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(25_000_000), 68_000_100, "SUCCESS", "SUCCESS", true)
	newerTx, newerInfo := makeTronTransferFixture(newerID, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(40_000_000), 68_000_108, "SUCCESS", "SUCCESS", true)
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.txs[olderID], st.infos[olderID] = olderTx, olderInfo
		st.txs[newerID], st.infos[newerID] = newerTx, newerInfo
		// Newest first.
		st.recentByAddr[resp.DepositAddress] = []string{newerID, olderID}
		st.mu.Unlock()
	}

	svc.tick(context.Background())
	p := tronPendingFromBalance(t, svc, "acct_multi")
	if p == nil || p["confirmations"] != float64(10) || !strings.HasPrefix(p["amount_usdt"].(string), "25") {
		t.Fatalf("pending_deposit = %v, want oldest confirming (25 USDT, 10 confs)", p)
	}

	// Advance so older is final (20 confs) while newer is still confirming (12 confs).
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.headBlock = 68_000_120
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	p = tronPendingFromBalance(t, svc, "acct_multi")
	if p == nil || p["confirmations"] != float64(12) || !strings.HasPrefix(p["amount_usdt"].(string), "40") {
		t.Fatalf("pending_deposit = %v, want newer confirming (40 USDT, 12 confs) after older credited", p)
	}
	if bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_multi"); bal.PaidCredits != 25_000_000 {
		t.Fatalf("PaidCredits = %d, want 25000000", bal.PaidCredits)
	}

	// Advance so newer is also final.
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.headBlock = 68_000_200
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_multi"); p != nil {
		t.Fatalf("pending_deposit still shown after both credited: %v", p)
	}
	if bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_multi"); bal.PaidCredits != 65_000_000 {
		t.Fatalf("PaidCredits = %d, want 65000000", bal.PaidCredits)
	}
}

func TestTronDeposits_PendingRequiresDualRPCAgreement(t *testing.T) {
	newState := func(head uint64) *mockTronRPCState {
		return &mockTronRPCState{headBlock: head, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	}
	s1, s2 := newState(68_000_108), newState(68_000_108)
	svc, _, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_dual_pending", map[string]any{"rail": "tron_trc20"})
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)
	txid := "a" + strings.Repeat("1", 63)
	tx, info := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(25_000_000), 68_000_100, "SUCCESS", "SUCCESS", true)

	// Only s1 sees the unconfirmed transfer: must NOT display pending_deposit.
	s1.mu.Lock()
	s1.txs[txid], s1.infos[txid] = tx, info
	s1.recentByAddr[resp.DepositAddress] = []string{txid}
	s1.mu.Unlock()
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_dual_pending"); p != nil {
		t.Fatalf("single-RPC unconfirmed transfer displayed pending_deposit: %v", p)
	}

	// s2 sees the same transfer as REVERT: must NOT display pending_deposit.
	badTx, badInfo := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(25_000_000), 68_000_100, "REVERT", "REVERT", true)
	s2.mu.Lock()
	s2.txs[txid], s2.infos[txid] = badTx, badInfo
	s2.mu.Unlock()
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_dual_pending"); p != nil {
		t.Fatalf("disagreeing RPCs displayed pending_deposit: %v", p)
	}

	// Both agree, s2 lags by 2 blocks: displays the lower confirmation count (6).
	s2.mu.Lock()
	s2.headBlock = 68_000_106
	s2.txs[txid], s2.infos[txid] = tx, info
	s2.mu.Unlock()
	svc.tick(context.Background())
	p := tronPendingFromBalance(t, svc, "acct_dual_pending")
	if p == nil || p["confirmations"] != float64(6) || !strings.HasPrefix(p["amount_usdt"].(string), "25") {
		t.Fatalf("pending_deposit = %v, want 25 USDT with min confirmations 6", p)
	}
}

func TestTronDeposits_ActiveConfirmingBurstDoesNotStarveIdleReserve(t *testing.T) {
	newState := func() *mockTronRPCState {
		return &mockTronRPCState{headBlock: 68_000_108, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	}
	s1, s2 := newState(), newState()
	svc, store, _, _ := newTestTronService(t, s1, s2)
	start := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return start }

	// One idle account (created 3h before active burst) with a final 30 USDT deposit.
	idleRec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_idle_starve", map[string]any{"rail": "tron_trc20"})
	var idleResp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(idleRec.Body.Bytes(), &idleResp)
	idleHex, _ := TronAddressToHex20(idleResp.DepositAddress)
	idleTxID := "b" + strings.Repeat("0", 63)
	idleTx, idleInfo := makeTronTransferFixture(idleTxID, testTronUSDTContractHex20, testTronSenderHex20, idleHex, big.NewInt(30_000_000), 68_000_050, "SUCCESS", "SUCCESS", true)
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.txs[idleTxID], st.infos[idleTxID] = idleTx, idleInfo
		st.recentByAddr[idleResp.DepositAddress] = []string{idleTxID}
		st.mu.Unlock()
	}

	// Move forward 3h and create 4 active accounts, each with 4 confirming transfers (16 > tronVerifyPerTick=10).
	now := start.Add(3 * time.Hour)
	svc.now = func() time.Time { return now }
	for a := 0; a < 4; a++ {
		acct := fmt.Sprintf("acct_active_pin_%d", a)
		rec := doTronReq(svc, http.MethodPost, "deposit-intent", acct, map[string]any{"rail": "tron_trc20"})
		var resp struct {
			DepositAddress string `json:"deposit_address"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		hex20, _ := TronAddressToHex20(resp.DepositAddress)
		var ids []string
		for j := 0; j < 4; j++ {
			id := fmt.Sprintf("c%x%062x", a, j+1)
			tx, info := makeTronTransferFixture(id, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(10_000_000), 68_000_100, "SUCCESS", "SUCCESS", true)
			for _, st := range []*mockTronRPCState{s1, s2} {
				st.mu.Lock()
				st.txs[id], st.infos[id] = tx, info
				st.mu.Unlock()
			}
			ids = append(ids, id)
		}
		for _, st := range []*mockTronRPCState{s1, s2} {
			st.mu.Lock()
			st.recentByAddr[resp.DepositAddress] = ids
			st.mu.Unlock()
		}
	}

	svc.tick(context.Background())
	if bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_idle_starve"); bal.PaidCredits != 30_000_000 {
		t.Fatalf("idle reserved deposit starved by active burst: PaidCredits = %d, want 30000000", bal.PaidCredits)
	}
}

func TestTronDeposits_FullPageEvictionDoesNotDropConfirmingDeposit(t *testing.T) {
	newState := func() *mockTronRPCState {
		return &mockTronRPCState{headBlock: 68_000_108, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}}
	}
	s1, s2 := newState(), newState()
	svc, store, _, _ := newTestTronService(t, s1, s2)
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	rec := doTronReq(svc, http.MethodPost, "deposit-intent", "acct_evict", map[string]any{"rail": "tron_trc20"})
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	hex20, _ := TronAddressToHex20(resp.DepositAddress)
	depositID := "d" + strings.Repeat("5", 63)
	dTx, dInfo := makeTronTransferFixture(depositID, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(50_000_000), 68_000_100, "SUCCESS", "SUCCESS", true)
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.txs[depositID], st.infos[depositID] = dTx, dInfo
		st.recentByAddr[resp.DepositAddress] = []string{depositID}
		st.mu.Unlock()
	}

	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_evict"); p == nil {
		t.Fatal("expected pending_deposit before dust burst")
	}

	// Fill the discovery page with already-rejected dust so the real deposit is pushed off the page.
	dust := make([]string, 0, tronDiscoverLimit)
	for i := 0; i < tronDiscoverLimit; i++ {
		id := fmt.Sprintf("e%063x", i+1)
		if err := store.RecordRejectedTronDepositTx(context.Background(), "acct_evict", id, "below_min_deposit", 5_000_000, now); err != nil {
			t.Fatal(err)
		}
		dust = append(dust, id)
	}
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.recentByAddr[resp.DepositAddress] = dust
		st.mu.Unlock()
	}

	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_evict"); p == nil {
		t.Fatal("pending_deposit dropped when pushed off a full page")
	}

	// Once final, the evicted deposit is verified directly and credited.
	for _, st := range []*mockTronRPCState{s1, s2} {
		st.mu.Lock()
		st.headBlock = 68_000_200
		st.mu.Unlock()
	}
	svc.tick(context.Background())
	if p := tronPendingFromBalance(t, svc, "acct_evict"); p != nil {
		t.Fatalf("pending_deposit still shown after evicted deposit credited: %v", p)
	}
	if bal, _ := store.PrepaidBalanceFor(context.Background(), "acct_evict"); bal.PaidCredits != 50_000_000 {
		t.Fatalf("PaidCredits = %d, want 50000000", bal.PaidCredits)
	}
}

func TestListRecentTRC20To_SetsOrderOmitsOnlyConfirmedAndCapsLimit(t *testing.T) {
	var seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		data := make([]map[string]any, 0, 5)
		for i := 0; i < 5; i++ {
			data = append(data, map[string]any{"transaction_id": fmt.Sprintf("%064x", i+1)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}))
	t.Cleanup(srv.Close)
	client := newHTTPTronRPCClient(TronRPCEndpointConfig{URL: srv.URL})
	got, _, err := client.ListRecentTRC20To(context.Background(), "TTest", testTronUSDTContract, 2, 5_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if !strings.Contains(seenQuery, "order_by=block_timestamp%2Cdesc") {
		t.Fatalf("query missing order_by=block_timestamp,desc: %s", seenQuery)
	}
	if strings.Contains(seenQuery, "only_confirmed") {
		t.Fatalf("query unexpectedly contains only_confirmed: %s", seenQuery)
	}
}

func TestTronDeposits_PruneExpiredTronPending(t *testing.T) {
	svc := &Service{}
	base := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	svc.tronPending.Store("expired_acct", tronPendingDeposit{txID: "1", credits: 10, confirmations: 1, seenAt: base})
	svc.tronPending.Store("fresh_acct", tronPendingDeposit{txID: "2", credits: 10, confirmations: 1, seenAt: base.Add(tronPendingTTL)})
	svc.pruneExpiredTronPending(base.Add(tronPendingTTL + time.Second))
	if _, ok := svc.tronPending.Load("expired_acct"); ok {
		t.Fatal("expired entry was not pruned")
	}
	if _, ok := svc.tronPending.Load("fresh_acct"); !ok {
		t.Fatal("fresh entry was wrongly pruned")
	}
}

func TestListRecentTRC20To_LeavesOutTransactionsBelowMinimum(t *testing.T) {
	id := func(n int) string { return fmt.Sprintf("%064x", n) }
	rows := []map[string]any{
		{"transaction_id": id(1), "value": "1"},
		{"transaction_id": id(2), "value": "3000000"},
		{"transaction_id": id(2), "value": "2000000"}, // 5 USDT in two transfers
		{"transaction_id": id(3)},                     // no value: let verification decide
		{"transaction_id": id(4), "value": "4999999"},
		{"transaction_id": id(5), "value": "5000000"},
		{"transaction_id": id(6), "value": "1", "block_timestamp": 7}, // last block of a full page: may continue
		{"transaction_id": id(7), "value": "1", "block_timestamp": 7},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": rows})
	}))
	t.Cleanup(srv.Close)
	client := newHTTPTronRPCClient(TronRPCEndpointConfig{URL: srv.URL})
	for limit, want := range map[int][]string{
		len(rows): {id(2), id(3), id(5), id(6), id(7)},
		200:       {id(2), id(3), id(5)},
	} {
		got, full, err := client.ListRecentTRC20To(context.Background(), "TTest", testTronUSDTContract, limit, 5_000_000)
		if err != nil || full != (limit == len(rows)) || !slices.Equal(got, want) {
			t.Fatalf("limit %d: got %v, %v; want %v", limit, got, err, want)
		}
	}
}

// tronDepositSim drives background ticks 20 seconds apart.
type tronDepositSim struct {
	t      *testing.T
	s1, s2 *mockTronRPCState
	svc    *Service
	store  *billing.Store
	now    time.Time
}

func newTronDepositSim(t *testing.T) *tronDepositSim {
	t.Helper()
	newState := func() *mockTronRPCState {
		return &mockTronRPCState{headBlock: 68_000_108, txs: map[string]*tronTransaction{}, infos: map[string]*tronTransactionInfo{}, recentByAddr: map[string][]string{}, recentValue: map[string]string{}, hangTx: map[string]bool{}}
	}
	sim := &tronDepositSim{t: t, s1: newState(), s2: newState(), now: time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)}
	sim.svc, sim.store, _, _ = newTestTronService(t, sim.s1, sim.s2)
	sim.svc.now = func() time.Time { return sim.now }
	return sim
}

func (sim *tronDepositSim) open(account string) string {
	sim.t.Helper()
	rec := doTronReq(sim.svc, http.MethodPost, "deposit-intent", account, map[string]any{"rail": "tron_trc20"})
	var resp struct {
		DepositAddress string `json:"deposit_address"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.DepositAddress == "" {
		sim.t.Fatalf("deposit-intent for %s: %d %s", account, rec.Code, rec.Body)
	}
	return resp.DepositAddress
}

// pay puts a 10 USDT transfer on the given endpoints and at the top of their lists.
func (sim *tronDepositSim) pay(address, txid string, block uint64, states ...*mockTronRPCState) {
	hex20, _ := TronAddressToHex20(address)
	tx, info := makeTronTransferFixture(txid, testTronUSDTContractHex20, testTronSenderHex20, hex20, big.NewInt(10_000_000), block, "SUCCESS", "SUCCESS", true)
	for _, st := range states {
		st.mu.Lock()
		st.txs[txid], st.infos[txid] = tx, info
		if !slices.Contains(st.recentByAddr[address], txid) {
			st.recentByAddr[address] = append([]string{txid}, st.recentByAddr[address]...)
		}
		st.mu.Unlock()
	}
}

func (sim *tronDepositSim) tick() {
	sim.svc.tick(context.Background())
	sim.now = sim.now.Add(20 * time.Second)
}

func (sim *tronDepositSim) paid(account string) int64 {
	bal, err := sim.store.PrepaidBalanceFor(context.Background(), account)
	if err != nil {
		sim.t.Fatal(err)
	}
	return bal.PaidCredits
}

func simTxID(prefix string, n int) string { return fmt.Sprintf("%s%0*x", prefix, 64-len(prefix), n) }

const (
	simFinalBlock      = 68_000_050
	simConfirmingBlock = 68_000_100
)

func TestTronDeposits_SlowAddressDoesNotHoldUpOthers(t *testing.T) {
	for _, age := range []time.Duration{0, 3 * time.Hour} {
		sim := newTronDepositSim(t)
		other := sim.open("acct_other")
		sim.now = sim.now.Add(time.Second)
		slow := sim.open("acct_slow") // viewed last, so checked first
		sim.now = sim.now.Add(age)
		hanging := simTxID("a", 1)
		sim.pay(slow, hanging, simFinalBlock, sim.s1, sim.s2)
		sim.s2.hangTx[hanging] = true
		sim.pay(other, simTxID("b", 1), simFinalBlock, sim.s1, sim.s2)
		sim.svc.tronTickBudget = 500 * time.Millisecond

		sim.tick()
		if got := sim.paid("acct_other"); got != 0 {
			t.Fatalf("age %v: the slow address was not checked first", age)
		}
		sim.tick()
		if got := sim.paid("acct_other"); got != 10_000_000 {
			t.Fatalf("age %v: PaidCredits = %d after 2 ticks, want 10000000", age, got)
		}
	}
}

func TestTronDeposits_CutOffAddressGoesFirstNextTick(t *testing.T) {
	sim := newTronDepositSim(t)
	// Checked last in the first tick, with 2 of the 10 verifications left.
	late := sim.open("acct_late")
	for i := 0; i < 3; i++ {
		sim.pay(late, simTxID("c", i+1), simConfirmingBlock, sim.s1, sim.s2)
	}
	sim.pay(late, simTxID("c", 9), simFinalBlock, sim.s1, sim.s2)
	for a, account := range []string{"acct_busy_1", "acct_busy_2"} {
		sim.now = sim.now.Add(time.Second)
		address := sim.open(account)
		for i := 0; i < 4; i++ {
			sim.pay(address, simTxID(fmt.Sprintf("d%d", a), i+1), simConfirmingBlock, sim.s1, sim.s2)
		}
	}
	sim.tick()
	if got := sim.paid("acct_late"); got != 0 {
		t.Fatal("the late address was not cut off")
	}
	sim.tick()
	if got := sim.paid("acct_late"); got != 10_000_000 {
		t.Fatalf("PaidCredits = %d after 2 ticks, want 10000000", got)
	}
}

func TestTronDeposits_IdleAddressIsRecheckedSoonAfterAnIncompleteCheck(t *testing.T) {
	// The recheck comes once more than a minute has passed: on tick 5.
	const ticks = 5
	t.Run("second endpoint lags", func(t *testing.T) {
		sim := newTronDepositSim(t)
		address := sim.open("acct_lag")
		sim.now = sim.now.Add(3 * time.Hour)
		sim.pay(address, simTxID("e", 1), simFinalBlock, sim.s1)
		sim.tick()
		sim.pay(address, simTxID("e", 1), simFinalBlock, sim.s2)
		for i := 1; i < ticks; i++ {
			sim.tick()
		}
		if got := sim.paid("acct_lag"); got != 10_000_000 {
			t.Fatalf("PaidCredits = %d, want 10000000", got)
		}
	})
	t.Run("lists fail", func(t *testing.T) {
		sim := newTronDepositSim(t)
		address := sim.open("acct_list")
		sim.now = sim.now.Add(3 * time.Hour)
		sim.pay(address, simTxID("e", 1), simFinalBlock, sim.s1, sim.s2)
		sim.s1.recentErr, sim.s2.recentErr = true, true
		sim.tick()
		sim.s1.recentErr, sim.s2.recentErr = false, false
		for i := 1; i < ticks; i++ {
			sim.tick()
		}
		if got := sim.paid("acct_list"); got != 10_000_000 {
			t.Fatalf("PaidCredits = %d, want 10000000", got)
		}
	})
	t.Run("more transfers than one check allows", func(t *testing.T) {
		sim := newTronDepositSim(t)
		address := sim.open("acct_many")
		sim.now = sim.now.Add(3 * time.Hour)
		for i := 0; i < 6; i++ {
			sim.pay(address, simTxID("e", i+1), simFinalBlock, sim.s1, sim.s2)
		}
		for i := 0; i < ticks; i++ {
			sim.tick()
		}
		if got := sim.paid("acct_many"); got != 60_000_000 {
			t.Fatalf("PaidCredits = %d, want 60000000", got)
		}
	})
	t.Run("nothing to decide waits the full interval", func(t *testing.T) {
		sim := newTronDepositSim(t)
		address := sim.open("acct_quiet")
		sim.now = sim.now.Add(3 * time.Hour)
		sim.tick()
		sim.pay(address, simTxID("e", 1), simFinalBlock, sim.s1, sim.s2)
		for i := 0; i < 10; i++ {
			sim.tick()
		}
		if got := sim.paid("acct_quiet"); got != 0 {
			t.Fatalf("PaidCredits = %d, want 0 before the next idle check", got)
		}
	})
}

func TestTronDeposits_IdleConfirmingSurvivesOneShortList(t *testing.T) {
	sim := newTronDepositSim(t)
	address := sim.open("acct_short")
	sim.now = sim.now.Add(3 * time.Hour)
	txid := simTxID("f", 1)
	sim.pay(address, txid, simConfirmingBlock, sim.s1, sim.s2)
	sim.tick()
	sim.s1.recentByAddr[address], sim.s2.recentByAddr[address] = nil, nil
	sim.tick()
	if p := tronPendingFromBalance(t, sim.svc, "acct_short"); p == nil {
		t.Fatal("pending_deposit dropped by one short list")
	}
	sim.s1.headBlock, sim.s2.headBlock = 68_000_200, 68_000_200
	sim.tick()
	if got := sim.paid("acct_short"); got != 10_000_000 {
		t.Fatalf("PaidCredits = %d, want 10000000", got)
	}
}

func TestTronDeposits_DustDoesNotHideARealDeposit(t *testing.T) {
	t.Run("before the deposit was seen", func(t *testing.T) {
		sim := newTronDepositSim(t)
		address := sim.open("acct_dust")
		sim.pay(address, simTxID("1", 1), simFinalBlock, sim.s1, sim.s2)
		var dust []string
		for i := 0; i < 100; i++ {
			id := simTxID("2", i+1)
			sim.s1.recentValue[id] = "1"
			dust = append(dust, id)
		}
		sim.s1.recentByAddr[address] = append(dust, sim.s1.recentByAddr[address]...)
		sim.tick()
		if got := sim.paid("acct_dust"); got != 10_000_000 {
			t.Fatalf("PaidCredits = %d, want 10000000", got)
		}
		if n := sim.s1.txLookupCalls[dust[0]]; n != 0 {
			t.Fatalf("dust was verified %d times, want 0", n)
		}
	})
	t.Run("one transaction fills the page while confirming", func(t *testing.T) {
		sim := newTronDepositSim(t)
		address := sim.open("acct_page")
		sim.pay(address, simTxID("1", 1), simConfirmingBlock, sim.s1, sim.s2)
		sim.tick()
		dust := simTxID("2", 1)
		for _, st := range []*mockTronRPCState{sim.s1, sim.s2} {
			st.recentValue[dust] = "1"
			st.recentByAddr[address] = append(slices.Repeat([]string{dust}, tronDiscoverLimit), st.recentByAddr[address]...)
			st.headBlock = 68_000_200
		}
		sim.tick()
		if got := sim.paid("acct_page"); got != 10_000_000 {
			t.Fatalf("PaidCredits = %d, want 10000000", got)
		}
	})
}

func TestTronDeposits_IncompleteChecksAreLogged(t *testing.T) {
	sim := newTronDepositSim(t)
	var out bytes.Buffer
	sim.svc.cfg.Logger = zerolog.New(&out)
	address := sim.open("acct_log")
	sim.tick()
	if strings.Contains(out.String(), "tron deposit check incomplete") {
		t.Fatalf("a clean pass was logged as incomplete: %s", out.String())
	}
	sim.s1.recentErr, sim.s2.recentErr = true, true
	sim.tick()
	if !strings.Contains(out.String(), `"list_failed":1`) {
		t.Fatalf("failed lists were not logged: %s", out.String())
	}
	sim.s1.recentErr, sim.s2.recentErr = false, false
	sim.pay(address, simTxID("a", 1), simFinalBlock, sim.s1)
	sim.tick()
	if !strings.Contains(out.String(), `"missing_on_endpoint":1`) {
		t.Fatalf("a transfer missing on one endpoint was not logged: %s", out.String())
	}
	if strings.Contains(out.String(), address) || strings.Contains(out.String(), "127.0.0.1") {
		t.Fatalf("log names the address or the endpoint: %s", out.String())
	}
}

func TestTronDeposits_ConfirmingIsFollowedAcrossTheActiveWindow(t *testing.T) {
	sim := newTronDepositSim(t)
	address := sim.open("acct_edge")
	// The last active check, one tick before the 2-hour window ends.
	sim.now = sim.now.Add(tronActiveWindow - 10*time.Second)
	sim.pay(address, simTxID("a", 1), simConfirmingBlock, sim.s1, sim.s2)
	sim.tick()
	sim.s1.headBlock, sim.s2.headBlock = 68_000_200, 68_000_200
	sim.tick()
	if got := sim.paid("acct_edge"); got != 10_000_000 {
		t.Fatalf("PaidCredits = %d, want 10000000", got)
	}
}

func TestTronDeposits_ShownDepositSurvivesFullPageAndOneMiss(t *testing.T) {
	sim := newTronDepositSim(t)
	address := sim.open("acct_miss")
	txid := simTxID("1", 1)
	sim.pay(address, txid, simConfirmingBlock, sim.s1, sim.s2)
	sim.tick()
	dust := simTxID("2", 1)
	for _, st := range []*mockTronRPCState{sim.s1, sim.s2} {
		st.recentValue[dust] = "1"
		st.recentByAddr[address] = slices.Repeat([]string{dust}, tronDiscoverLimit)
	}
	info := sim.s2.infos[txid]
	delete(sim.s2.infos, txid)
	sim.tick()
	sim.s2.infos[txid] = info
	sim.s1.headBlock, sim.s2.headBlock = 68_000_200, 68_000_200
	sim.tick()
	if got := sim.paid("acct_miss"); got != 10_000_000 {
		t.Fatalf("PaidCredits = %d, want 10000000", got)
	}
}

func TestTronDeposits_ShowsTheOlderTransferWhenItAppearsLate(t *testing.T) {
	sim := newTronDepositSim(t)
	address := sim.open("acct_late_older")
	older, newer := simTxID("1", 1), simTxID("1", 2)
	sim.pay(address, older, simConfirmingBlock-2, sim.s1)
	sim.pay(address, newer, simConfirmingBlock, sim.s1, sim.s2)
	sim.tick()
	if p := tronPendingFromBalance(t, sim.svc, "acct_late_older"); p == nil || p["confirmations"] != float64(8) {
		t.Fatalf("pending_deposit = %v, want the newer transfer with 8 confirmations", p)
	}
	sim.pay(address, older, simConfirmingBlock-2, sim.s2)
	sim.tick()
	if p := tronPendingFromBalance(t, sim.svc, "acct_late_older"); p == nil || p["confirmations"] != float64(10) {
		t.Fatalf("pending_deposit = %v, want the older transfer with 10 confirmations", p)
	}
}

func TestTronDeposits_SubmittedLookupsHaveOneHourlyLimit(t *testing.T) {
	sim := newTronDepositSim(t)
	address := sim.open("acct_paying")
	sim.open("acct_flood")
	submit := func(account, txid string) int {
		return doTronReq(sim.svc, http.MethodPost, "deposit-tx", account, map[string]any{"rail": "tron_trc20", "tx_hash": txid}).Code
	}
	for i := range tronSubmitPerHour {
		if code := submit("acct_flood", simTxID("a", i+1)); code != http.StatusAccepted {
			t.Fatalf("submission %d: status %d", i+1, code)
		}
	}
	over := simTxID("b", 1)
	if code := submit("acct_flood", over); code != http.StatusServiceUnavailable {
		t.Fatalf("over the limit: status %d, want 503", code)
	}
	sim.s1.mu.RLock()
	n := sim.s1.txLookupCalls[over]
	sim.s1.mu.RUnlock()
	if n != 0 {
		t.Fatalf("a refused submission was looked up %d times", n)
	}
	// Automatic crediting keeps working, and the limit ends with the hour.
	sim.pay(address, simTxID("c", 1), simFinalBlock, sim.s1, sim.s2)
	sim.tick()
	if got := sim.paid("acct_paying"); got != 10_000_000 {
		t.Fatalf("PaidCredits = %d, want 10000000", got)
	}
	sim.now = sim.now.Add(time.Hour)
	if code := submit("acct_flood", over); code != http.StatusAccepted {
		t.Fatalf("an hour later: status %d, want 202", code)
	}
}

func TestTronDeposits_KeepsCheckingWhenTheProviderRefuses(t *testing.T) {
	sim := newTronDepositSim(t)
	const idle = 69
	addresses := make([]string, idle)
	for i := range addresses {
		addresses[i] = sim.open(fmt.Sprintf("acct_idle_%d", i))
	}
	sim.now = sim.now.Add(3 * time.Hour)
	for i, address := range addresses {
		sim.pay(address, simTxID("a", i+1), simFinalBlock, sim.s1, sim.s2)
	}
	// Endpoint 1 accepts 8 requests per pass, endpoint 2 has no list.
	sim.s1.limited, sim.s2.recentErr = true, true
	tick := func() {
		sim.s1.mu.Lock()
		sim.s1.allowance = 8
		sim.s1.mu.Unlock()
		sim.svc.tronRPCs[0].(*httpTronRPCClient).pace.pausedUntil = time.Time{} // 20 seconds passed
		sim.tick()
	}
	paid := func() (n int) {
		for i := range addresses {
			if sim.paid(fmt.Sprintf("acct_idle_%d", i)) > 0 {
				n++
			}
		}
		return n
	}
	// 4 requests per deposit: 2 deposits per pass.
	for range idle/2 + 5 {
		tick()
	}
	if got := paid(); got != idle {
		t.Fatalf("%d of %d deposits credited", got, idle)
	}
	// One refused request ends a pass: no further ones are sent.
	if most := idle/2 + 5; sim.s1.refused > most {
		t.Fatalf("%d refused requests, want at most %d", sim.s1.refused, most)
	}
	// An open page is checked first even while the provider keeps refusing.
	active := sim.open("acct_active")
	sim.pay(active, simTxID("b", 1), simFinalBlock, sim.s1, sim.s2)
	tick()
	if got := sim.paid("acct_active"); got != 10_000_000 {
		t.Fatalf("PaidCredits = %d, want 10000000", got)
	}
}

func TestTronDeposits_RefusedPassIsLoggedWithTheEndpoint(t *testing.T) {
	sim := newTronDepositSim(t)
	var out bytes.Buffer
	sim.svc.cfg.Logger = zerolog.New(&out)
	sim.open("acct_a")
	sim.s1.limited, sim.s2.recentErr = true, true
	sim.tick()
	for _, want := range []string{`"refused":1`, "endpoint 1: tron rpc rate limited: HTTP 429", "endpoint 2: tron rpc HTTP 503"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("log lacks %q: %s", want, out.String())
		}
	}
}

func TestTronRPCClient_SpacesRequestsAndWaitsOutARefusal(t *testing.T) {
	var mu sync.Mutex
	var starts []time.Time
	refuse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		starts = append(starts, time.Now())
		if refuse {
			http.Error(w, "suspended for 1 s", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"block_header":{"raw_data":{"number":1}}}`))
	}))
	t.Cleanup(srv.Close)
	if tronRPCRequestGap != 600*time.Millisecond {
		t.Fatalf("tronRPCRequestGap = %v, want 600ms", tronRPCRequestGap)
	}
	client := newHTTPTronRPCClient(TronRPCEndpointConfig{URL: srv.URL})
	if client.pace.gap != tronRPCRequestGap {
		t.Fatalf("gap = %v, want %v", client.pace.gap, tronRPCRequestGap)
	}
	// Three consecutive requests on the default client pacing must span at
	// least 2*tronRPCRequestGap (> 1s) so 3 calls cannot land in a single 1s
	// rate-limit window.
	began := time.Now()
	for range 3 {
		if _, err := client.GetNowBlock(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	took := time.Since(began)
	mu.Lock()
	gotStarts := slices.Clone(starts)
	starts = nil
	mu.Unlock()
	if took < 2*tronRPCRequestGap || took <= time.Second {
		t.Fatalf("3 default-paced requests took %v, want at least %v (> 1s)", took, 2*tronRPCRequestGap)
	}
	if len(gotStarts) != 3 || gotStarts[2].Sub(gotStarts[0]) <= time.Second {
		t.Fatalf("3 default-paced requests hit server at %v, want span > 1s", gotStarts)
	}
	client.pace.gap = 60 * time.Millisecond
	client.pace.next = time.Time{}
	began = time.Now()
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { _, _ = client.GetNowBlock(context.Background()) })
	}
	wg.Wait()
	if took := time.Since(began); took < 240*time.Millisecond {
		t.Fatalf("5 requests took %v, want at least 240ms", took)
	}
	mu.Lock()
	burstStarts := slices.Clone(starts)
	starts = nil
	mu.Unlock()
	if len(burstStarts) != 5 || burstStarts[4].Sub(burstStarts[0]) < 200*time.Millisecond {
		t.Fatalf("5 concurrent requests hit server at %v, want span >= 200ms", burstStarts)
	}

	mu.Lock()
	refuse, starts = true, nil
	mu.Unlock()
	if _, err := client.GetNowBlock(context.Background()); !errors.Is(err, errTronRateLimited) {
		t.Fatalf("err = %v, want rate limited", err)
	}
	mu.Lock()
	refuse = false
	mu.Unlock()
	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began = time.Now()
	if _, err := client.GetNowBlock(short); !errors.Is(err, errTronRateLimited) || time.Since(began) > 200*time.Millisecond {
		t.Fatalf("err = %v after %v, want an immediate refusal", err, time.Since(began))
	}
	if _, err := client.GetNowBlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(starts) != 2 || starts[1].Sub(starts[0]) < 900*time.Millisecond {
		t.Fatalf("requests sent at %v, want 2 about a second apart", starts)
	}
}

func TestTronPauseFor(t *testing.T) {
	for _, tc := range []struct {
		header, body string
		want         time.Duration
	}{
		{"", `{"Error":"request credit rate exceeded the allowed_credit(300 credits/s), and the query server is suspended for 4 s. To"}`, 4 * time.Second},
		{"7", "", 7 * time.Second},
		{"", "slow down", tronRPCDefaultPause},
		{"-1", "", tronRPCDefaultPause},
		{"9999999", "", tronRPCMaxPause},
	} {
		header := http.Header{}
		if tc.header != "" {
			header.Set("Retry-After", tc.header)
		}
		if got := tronPauseFor(header, []byte(tc.body)); got != tc.want {
			t.Errorf("tronPauseFor(%q, %q) = %v, want %v", tc.header, tc.body, got, tc.want)
		}
	}
}

func TestTronDeposits_SubmissionsAreLookedUpOneAtATime(t *testing.T) {
	sim := newTronDepositSim(t)
	sim.open("acct_busy")
	submit := func(ctx context.Context) int {
		body := strings.NewReader(`{"rail":"tron_trc20","tx_hash":"` + simTxID("a", 1) + `"}`)
		req := httptest.NewRequest(http.MethodPost, Prefix+"deposit-tx", body).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testTronServiceToken)
		req.Header.Set(AccountIDHeader, "acct_busy")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		sim.svc.ServeHTTP(rec, req)
		return rec.Code
	}
	sim.svc.tronSubmitSlot <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if code := submit(ctx); code != http.StatusServiceUnavailable {
		t.Fatalf("while another lookup runs: status %d, want 503", code)
	}
	if sim.svc.tronSubmits.used != 0 {
		t.Fatal("a submission that was never looked up used the hourly allowance")
	}
	<-sim.svc.tronSubmitSlot
	if code := submit(context.Background()); code != http.StatusAccepted {
		t.Fatalf("status %d, want 202", code)
	}
	if len(sim.svc.tronSubmitSlot) != 0 {
		t.Fatal("the slot was not given back")
	}
}

func TestTronDeposits_SpacingKeepsTheTimeForIdleAddresses(t *testing.T) {
	sim := newTronDepositSim(t)
	// The real limits, ten times faster.
	sim.svc.tronTickBudget = tronReconcileTickBudget / 10
	for _, rpc := range sim.svc.tronRPCs {
		rpc.(*httpTronRPCClient).pace.gap = tronRPCRequestGap / 10
	}
	var out bytes.Buffer
	sim.svc.cfg.Logger = zerolog.New(&out)
	const idle = 3
	for i := range idle {
		address := sim.open(fmt.Sprintf("acct_idle_%d", i))
		sim.pay(address, simTxID("a", i+1), simFinalBlock, sim.s1, sim.s2)
	}
	sim.now = sim.now.Add(3 * time.Hour)
	// More open pages with confirming transfers than fit in their share.
	for i := range 10 {
		address := sim.open(fmt.Sprintf("acct_active_%d", i))
		sim.pay(address, simTxID("b", i+1), simConfirmingBlock, sim.s1, sim.s2)
	}
	for range 6 {
		sim.tick()
	}
	for i := range idle {
		if sim.paid(fmt.Sprintf("acct_idle_%d", i)) == 0 {
			t.Errorf("idle deposit %d not credited", i)
		}
	}
	if !strings.Contains(out.String(), `"refused":0`) || strings.Contains(out.String(), `"refused":1`) {
		t.Errorf("spacing was logged as a refusal: %s", out.String())
	}
}

func TestTronDeposits_IdleFinishesWithActiveCarryoverAndRTT(t *testing.T) {
	sim := newTronDepositSim(t)
	// Real limits ten times faster: 1200ms tick (800ms active, 400ms idle) and
	// 60ms spacing, with a 25ms HTTP delay per call (250ms real RTT) so the old
	// 200ms idle reserve would fail on the 4th call (3*60ms + 25ms = 205ms).
	sim.svc.tronTickBudget = tronReconcileTickBudget / 10
	for _, rpc := range sim.svc.tronRPCs {
		c := rpc.(*httpTronRPCClient)
		c.pace.gap = tronRPCRequestGap / 10
		c.client.Transport = delayRoundTripper{delay: 25 * time.Millisecond, base: http.DefaultTransport}
	}
	idleAddr := sim.open("acct_idle")
	sim.pay(idleAddr, simTxID("a", 1), simFinalBlock, sim.s1, sim.s2)
	sim.now = sim.now.Add(3 * time.Hour)
	for i := range 10 {
		addr := sim.open(fmt.Sprintf("acct_active_%d", i))
		sim.pay(addr, simTxID("b", i+1), simConfirmingBlock, sim.s1, sim.s2)
	}
	sim.tick()
	if got := sim.paid("acct_idle"); got != 10_000_000 {
		t.Fatalf("idle PaidCredits = %d, want 10000000 (starved by active carryover + RTT)", got)
	}
}

type delayRoundTripper struct {
	delay time.Duration
	base  http.RoundTripper
}

func (d delayRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	timer := time.NewTimer(d.delay)
	defer timer.Stop()
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-timer.C:
	}
	return d.base.RoundTrip(req)
}

func TestTronDeposits_OneRefusedAddressDoesNotBlockOthers(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{{"open page", 0}, {"idle", 3 * time.Hour}} {
		t.Run(tc.name, func(t *testing.T) {
			sim := newTronDepositSim(t)
			sim.s2.recentErr = true
			sim.s1.refuseListOf = sim.open("acct_refused")
			for i := range 4 {
				address := sim.open(fmt.Sprintf("acct_%d", i))
				sim.pay(address, simTxID("a", i+1), simFinalBlock, sim.s1, sim.s2)
			}
			sim.now = sim.now.Add(tc.age)
			for range 6 {
				sim.svc.tronRPCs[0].(*httpTronRPCClient).pace.pausedUntil = time.Time{} // 20 seconds passed
				sim.tick()
			}
			for i := range 4 {
				if sim.paid(fmt.Sprintf("acct_%d", i)) == 0 {
					t.Errorf("deposit %d not credited", i)
				}
			}
		})
	}
}

func TestTronRequestPace_QueuedRequestWaitsForAPauseThatStartsLater(t *testing.T) {
	p := &tronRequestPace{gap: 50 * time.Millisecond}
	if err := p.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	done := make(chan error, 1)
	go func() { done <- p.wait(context.Background()) }()
	time.Sleep(10 * time.Millisecond)
	p.pause(400 * time.Millisecond)
	if err := <-done; err != nil || time.Since(began) < 400*time.Millisecond {
		t.Fatalf("err = %v after %v, want the request to wait for the pause", err, time.Since(began))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.wait(ctx); !errors.Is(err, errTronNoTurn) {
		t.Fatalf("err = %v, want no turn", err)
	}
}

func TestTronDeposits_OldAddressIsFollowedClosely(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{
		{"old", 3 * 24 * time.Hour},
		{"becomes old while confirming", tronRecentWindow - 10*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sim := newTronDepositSim(t)
			address := sim.open("acct_old")
			sim.now = sim.now.Add(tc.age)
			sim.pay(address, simTxID("a", 1), simConfirmingBlock, sim.s1, sim.s2)
			sim.tick()
			for _, st := range []*mockTronRPCState{sim.s1, sim.s2} {
				st.mu.Lock()
				st.headBlock = simConfirmingBlock + 100
				st.mu.Unlock()
			}
			sim.now = sim.now.Add(20 * time.Second)
			sim.tick()
			if got := sim.paid("acct_old"); got != 10_000_000 {
				t.Fatalf("PaidCredits = %d one tick later, want 10000000", got)
			}
		})
	}
	t.Run("failed check is repeated after a minute", func(t *testing.T) {
		sim := newTronDepositSim(t)
		address := sim.open("acct_old")
		sim.now = sim.now.Add(3 * 24 * time.Hour)
		sim.pay(address, simTxID("a", 1), simFinalBlock, sim.s1, sim.s2)
		sim.s1.recentErr, sim.s2.recentErr = true, true
		sim.tick()
		sim.s1.recentErr, sim.s2.recentErr = false, false
		sim.now = sim.now.Add(61 * time.Second)
		sim.tick()
		if got := sim.paid("acct_old"); got != 10_000_000 {
			t.Fatalf("PaidCredits = %d a minute later, want 10000000", got)
		}
	})
}

// Providers limit requests per day. This counts the scheduled listings of a
// sample load: addresses opened once, every check successful.
func TestTronDeposits_ScheduledListingsPerDayStayBounded(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	derive := func(i uint32) (string, string, error) {
		return fmt.Sprintf("T%d", i), fmt.Sprintf("41%d", i), nil
	}
	// Count the last day.
	const perDay, days = 10, 8
	opened, listings := 0, 0
	for now := start; now.Before(start.Add(days * 24 * time.Hour)); now = now.Add(time.Minute) {
		for opened < perDay*days && !start.Add(time.Duration(opened)*24*time.Hour/perDay).After(now) {
			if _, err := store.GetOrCreateTronDepositAddress(ctx, fmt.Sprintf("acct_%d", opened), derive, now); err != nil {
				t.Fatal(err)
			}
			opened++
		}
		got, err := store.RecentlyViewedTronDepositAddresses(ctx, tronWatchDue(now), tronWatchPerTick)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range got {
			if !now.Before(start.Add((days - 1) * 24 * time.Hour)) {
				listings++
				if !a.IsIdle { // checked every tick
					listings += int(time.Minute/chargeInterval) - 1
				}
			}
			if err := store.TouchTronDepositWatchCheck(ctx, a.AccountID, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 360 + 132 + 144 per address, and 1,224 with a check every 10 minutes.
	if perAddress := listings / perDay; perAddress < 500 || perAddress > 700 {
		t.Fatalf("%d listings per address, want 500 to 700", perAddress)
	}
}

func TestTronDeposits_FailingRecentAddressesDoNotHoldUpOldOnes(t *testing.T) {
	sim := newTronDepositSim(t)
	sim.s2.recentErr = true
	old := sim.open("acct_old")
	sim.now = sim.now.Add(3 * 24 * time.Hour)
	// The listing of every recent address keeps failing.
	sim.s1.failListOf = map[string]bool{}
	for i := range 6 {
		sim.s1.failListOf[sim.open(fmt.Sprintf("acct_recent_%d", i))] = true
	}
	sim.now = sim.now.Add(3 * time.Hour)
	sim.pay(old, simTxID("a", 1), simFinalBlock, sim.s1, sim.s2)
	for range 12 {
		sim.tick()
		sim.now = sim.now.Add(20 * time.Second)
	}
	if got := sim.paid("acct_old"); got != 10_000_000 {
		t.Fatalf("PaidCredits = %d after 4 minutes, want 10000000", got)
	}
}

func TestTronDeposits_FailedCheckJustBeforeTheHourlyIntervalIsRepeatedSoon(t *testing.T) {
	for before := 50 * time.Second; before <= 90*time.Second; before += 5 * time.Second {
		sim := newTronDepositSim(t)
		address := sim.open("acct_a")
		sim.now = sim.now.Add(tronRecentWindow - before)
		sim.pay(address, simTxID("a", 1), simFinalBlock, sim.s1, sim.s2)
		sim.s1.recentErr, sim.s2.recentErr = true, true
		sim.tick()
		sim.s1.recentErr, sim.s2.recentErr = false, false
		for range 6 {
			sim.now = sim.now.Add(20 * time.Second)
			sim.tick()
		}
		if got := sim.paid("acct_a"); got != 10_000_000 {
			t.Errorf("failed %v before: PaidCredits = %d two minutes later, want 10000000", before, got)
		}
	}
}
