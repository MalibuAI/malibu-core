package payout

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"
)

var _ interface {
	CurrentBlockNumber(context.Context) (uint64, error)
	VerifyBaseUSDCTransfer(context.Context, string, string, string, int64, uint64) (bool, error)
	VerifyBaseTxInvalidated(context.Context, string, string, int64, string, uint64) (bool, error)
} = (*BaseTransferVerifier)(nil)

func makeERC20TransferReceiptFrom(from, to string, amount int64, blockNum, status uint64, extraTopic0 string) *Receipt {
	fromBytes, _ := AddressBytes(from)
	toBytes, _ := AddressBytes(to)
	var amtBuf [32]byte
	amtBytes := big.NewInt(amount).Bytes()
	copy(amtBuf[32-len(amtBytes):], amtBytes)
	logs := []ReceiptLog{{
		Address: strings.ToLower(USDCContractAddressBase),
		Topics: []string{
			TransferEventTopicHex,
			"0x" + strings.Repeat("0", 24) + hex.EncodeToString(fromBytes[:]),
			"0x" + strings.Repeat("0", 24) + hex.EncodeToString(toBytes[:]),
		},
		Data: amtBuf[:],
	}}
	if extraTopic0 != "" {
		logs = append(logs, ReceiptLog{Address: strings.ToLower(USDCContractAddressBase), Topics: []string{extraTopic0}})
	}
	return &Receipt{
		TxHash:      "0x" + strings.Repeat("1", 64),
		BlockHash:   "0x" + strings.Repeat("a", 64),
		Status:      status,
		BlockNumber: blockNum,
		Logs:        logs,
	}
}

func makeERC20TransferReceipt(to string, amount int64, status uint64, extraTopic0 string) *Receipt {
	return makeERC20TransferReceiptFrom("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", to, amount, 100, status, extraTopic0)
}

func TestBaseTransferVerifier(t *testing.T) {
	ctx := context.Background()
	const sender = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const recipient = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	txHash := "0x" + strings.Repeat("1", 64)
	rpcRec := func(chain, head uint64, r *Receipt) RPCClient {
		return &mockRPCClient{
			chain:      chain,
			blockNumFn: func(context.Context) (uint64, error) { return head, nil },
			receiptFn:  func(context.Context, string) (*Receipt, error) { return r, nil },
		}
	}
	withBlockHash := func(r *Receipt, ch string) *Receipt {
		if ch == "" {
			r.BlockHash = ""
		} else {
			r.BlockHash = "0x" + strings.Repeat(ch, 64)
		}
		return r
	}

	t.Run("constructor validation and zero-value fail closed", func(t *testing.T) {
		okRec := makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 100, 1, "")
		if _, err := NewBaseTransferVerifier(); err == nil {
			t.Fatal("expected 0-RPC constructor to return error")
		}
		if _, err := NewBaseTransferVerifier(rpcRec(8453, 102, okRec)); err == nil {
			t.Fatal("expected 1-RPC constructor to return error")
		}
		if _, err := NewBaseTransferVerifier(rpcRec(8453, 102, okRec), nil); err == nil {
			t.Fatal("expected nil-client constructor to return error")
		}
		var typedNil *HTTPRPCClient
		if _, err := NewBaseTransferVerifier(rpcRec(8453, 102, okRec), typedNil); err == nil {
			t.Fatal("expected typed-nil client constructor to return error")
		}
		sameClient := rpcRec(8453, 102, okRec)
		if _, err := NewBaseTransferVerifier(sameClient, sameClient); err == nil {
			t.Fatal("expected duplicate client pointer constructor to return error")
		}
		c1 := &mockRPCClient{label: "Primary", chain: 8453}
		c2 := &mockRPCClient{label: "primary", chain: 8453}
		if _, err := NewBaseTransferVerifier(c1, c2); err == nil {
			t.Fatal("expected duplicate client label constructor to return error")
		}
		h1 := NewHTTPRPCClient("https://Base-RPC.example/v1/", "p1", nil, time.Second)
		h2 := NewHTTPRPCClient("https://base-rpc.example/v1", "p2", nil, time.Second)
		if _, err := NewBaseTransferVerifier(h1, h2); err == nil {
			t.Fatal("expected duplicate HTTPRPCClient endpoint constructor to return error")
		}
		h3 := NewHTTPRPCClient("https://Base-RPC.example/v1/?k=v1", "p1", nil, time.Second)
		h4 := NewHTTPRPCClient("https://user:pass@base-rpc.example/v1?k=v2#frag", "p2", nil, time.Second)
		if _, err := NewBaseTransferVerifier(h3, h4); err == nil {
			t.Fatal("expected query/userinfo duplicate HTTPRPCClient endpoint constructor to return error")
		}
		if _, err := NewBaseTransferVerifierWithConfirmations(1, rpcRec(8453, 102, okRec), rpcRec(8453, 102, okRec)); err == nil {
			t.Fatal("expected minConfirmations < 2 to be rejected")
		}
		vHighConf, err := NewBaseTransferVerifierWithConfirmations(5, rpcRec(8453, 102, okRec), rpcRec(8453, 102, okRec))
		if err != nil {
			t.Fatalf("NewBaseTransferVerifierWithConfirmations(5): %v", err)
		}
		if ok, err := vHighConf.VerifyBaseUSDCTransfer(ctx, txHash, sender, recipient, 5_000_000, 100); err == nil || ok {
			t.Fatalf("expected 3 confs with minConfirmations=5 to fail closed, got ok=%v err=%v", ok, err)
		}
		var zero BaseTransferVerifier
		if _, err := zero.CurrentBlockNumber(ctx); err == nil {
			t.Fatal("expected zero-value CurrentBlockNumber to fail closed")
		}
		if ok, err := zero.VerifyBaseUSDCTransfer(ctx, txHash, sender, recipient, 5_000_000, 100); err == nil || ok {
			t.Fatalf("expected zero-value VerifyBaseUSDCTransfer to fail closed, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("CurrentBlockNumber and valid Base 8453 transfer with >=2 RPCs", func(t *testing.T) {
		okRec := makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 100, 1, "")
		v, err := NewBaseTransferVerifier(rpcRec(8453, 102, okRec), rpcRec(8453, 103, okRec))
		if err != nil {
			t.Fatalf("NewBaseTransferVerifier: %v", err)
		}
		if head, err := v.CurrentBlockNumber(ctx); err != nil || head != 102 {
			t.Fatalf("expected min CurrentBlockNumber=102, got head=%d err=%v", head, err)
		}
		if ok, err := v.VerifyBaseUSDCTransfer(ctx, txHash, sender, strings.ToLower(recipient), 5_000_000, 100); err != nil || !ok {
			t.Fatalf("expected lowercase expectedTo verification to pass, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("rejects invalid chain block sender recipient amount status txHash auth", func(t *testing.T) {
		badTxHashRec := makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 100, 1, "")
		badTxHashRec.TxHash = "0x" + strings.Repeat("2", 64)
		cases := []struct {
			name        string
			chain, head uint64
			receipt     *Receipt
			from, to    string
			amt         int64
			minBlock    uint64
			wantErr     bool
		}{
			{"empty sender", 8453, 102, makeERC20TransferReceipt(recipient, 5_000_000, 1, ""), "", recipient, 5_000_000, 100, true},
			{"empty recipient", 8453, 102, makeERC20TransferReceipt(recipient, 5_000_000, 1, ""), sender, "", 5_000_000, 100, true},
			{"wrong receipt txHash", 8453, 102, badTxHashRec, sender, recipient, 5_000_000, 100, true},
			{"wrong chain", 1, 102, makeERC20TransferReceipt(recipient, 5_000_000, 1, ""), sender, recipient, 5_000_000, 100, true},
			{"<2 confs", 8453, 100, makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 100, 1, ""), sender, recipient, 5_000_000, 100, true},
			{"stale block", 8453, 102, makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 99, 1, ""), sender, recipient, 5_000_000, 100, false},
			{"zero minBlock", 8453, 102, makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 100, 1, ""), sender, recipient, 5_000_000, 0, true},
			{"failed status", 8453, 102, makeERC20TransferReceipt(recipient, 5_000_000, 0, ""), sender, recipient, 5_000_000, 100, false},
			{"wrong sender", 8453, 102, makeERC20TransferReceiptFrom("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", recipient, 5_000_000, 100, 1, ""), sender, recipient, 5_000_000, 100, false},
			{"wrong recipient", 8453, 102, makeERC20TransferReceipt("0x1111111111111111111111111111111111111111", 5_000_000, 1, ""), sender, recipient, 5_000_000, 100, false},
			{"wrong amount", 8453, 102, makeERC20TransferReceipt(recipient, 4_999_999, 1, ""), sender, recipient, 5_000_000, 100, false},
			{"eip3009 auth", 8453, 102, makeERC20TransferReceipt(recipient, 5_000_000, 1, AuthorizationUsedEventTopic), sender, recipient, 5_000_000, 100, false},
		}
		for _, tc := range cases {
			c := rpcRec(tc.chain, tc.head, tc.receipt)
			v, err := NewBaseTransferVerifier(c, rpcRec(tc.chain, tc.head, tc.receipt))
			if err != nil {
				t.Fatalf("%s: NewBaseTransferVerifier: %v", tc.name, err)
			}
			ok, err := v.VerifyBaseUSDCTransfer(ctx, txHash, tc.from, tc.to, tc.amt, tc.minBlock)
			if ok || (tc.wantErr && err == nil) || (!tc.wantErr && err != nil) {
				t.Fatalf("%s: ok=%v err=%v wantErr=%v", tc.name, ok, err, tc.wantErr)
			}
		}
	})

	t.Run("multi-RPC consensus 503 divergence vs 422 unanimous stale", func(t *testing.T) {
		okRec := makeERC20TransferReceiptFrom(sender, recipient, 6_000_000, 100, 1, "")
		staleRec := makeERC20TransferReceiptFrom(sender, recipient, 6_000_000, 99, 1, "")
		cases := []struct {
			name            string
			r1, r2          *Receipt
			wantOK, wantErr bool
		}{
			{"missing receipt", nil, okRec, false, true},
			{"empty blockHash", withBlockHash(makeERC20TransferReceiptFrom(sender, recipient, 6_000_000, 100, 1, ""), ""), withBlockHash(makeERC20TransferReceiptFrom(sender, recipient, 6_000_000, 100, 1, ""), ""), false, true},
			{"amt disagree", okRec, makeERC20TransferReceiptFrom(sender, recipient, 5_999_999, 100, 1, ""), false, true},
			{"reorg blockHash", withBlockHash(makeERC20TransferReceiptFrom(sender, recipient, 6_000_000, 100, 1, ""), "a"), withBlockHash(makeERC20TransferReceiptFrom(sender, recipient, 6_000_000, 100, 1, ""), "b"), false, true},
			{"unanimous stale", staleRec, staleRec, false, false},
			{"consensus pass", okRec, okRec, true, false},
		}
		for _, tc := range cases {
			v, err := NewBaseTransferVerifier(rpcRec(8453, 102, tc.r1), rpcRec(8453, 102, tc.r2))
			if err != nil {
				t.Fatalf("%s: NewBaseTransferVerifier: %v", tc.name, err)
			}
			ok, err := v.VerifyBaseUSDCTransfer(ctx, txHash, sender, recipient, 6_000_000, 100)
			if ok != tc.wantOK || (err != nil) != tc.wantErr {
				t.Fatalf("%s: got ok=%v err=%v, wantOK=%v wantErr=%v", tc.name, ok, err, tc.wantOK, tc.wantErr)
			}
		}
	})

	t.Run("fail closed on RPC errors and zero block number", func(t *testing.T) {
		okRec := makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 100, 1, "")
		healthy := rpcRec(8453, 102, okRec)

		blockErrClient := &mockRPCClient{
			chain:      8453,
			blockNumFn: func(context.Context) (uint64, error) { return 0, errors.New("rpc timeout") },
			receiptFn:  func(context.Context, string) (*Receipt, error) { return okRec, nil },
		}
		vBlockErr, err := NewBaseTransferVerifier(healthy, blockErrClient)
		if err != nil {
			t.Fatalf("NewBaseTransferVerifier: %v", err)
		}
		if _, err := vBlockErr.CurrentBlockNumber(ctx); err == nil {
			t.Fatal("expected BlockNumber error in CurrentBlockNumber to fail closed")
		}
		if ok, err := vBlockErr.VerifyBaseUSDCTransfer(ctx, txHash, sender, recipient, 5_000_000, 100); err == nil || ok {
			t.Fatalf("expected BlockNumber error in VerifyBaseUSDCTransfer to return (false, err), got ok=%v err=%v", ok, err)
		}

		zeroHeadClient := rpcRec(8453, 0, okRec)
		vZeroHead, err := NewBaseTransferVerifier(healthy, zeroHeadClient)
		if err != nil {
			t.Fatalf("NewBaseTransferVerifier: %v", err)
		}
		if _, err := vZeroHead.CurrentBlockNumber(ctx); err == nil {
			t.Fatal("expected zero head block in CurrentBlockNumber to fail closed")
		}

		receiptErrClient := &mockRPCClient{
			chain:      8453,
			blockNumFn: func(context.Context) (uint64, error) { return 102, nil },
			receiptFn:  func(context.Context, string) (*Receipt, error) { return nil, errors.New("502 bad gateway") },
		}
		vReceiptErr, err := NewBaseTransferVerifier(healthy, receiptErrClient)
		if err != nil {
			t.Fatalf("NewBaseTransferVerifier: %v", err)
		}
		if ok, err := vReceiptErr.VerifyBaseUSDCTransfer(ctx, txHash, sender, recipient, 5_000_000, 100); err == nil || ok {
			t.Fatalf("expected TransactionReceipt error to return (false, err), got ok=%v err=%v", ok, err)
		}

		chainErrClient := &mockRPCClient{
			chain:      999, // mockRPCClient treats chain == 0 as 8453; test wrong chain in CurrentBlockNumber too
			blockNumFn: func(context.Context) (uint64, error) { return 102, nil },
			receiptFn:  func(context.Context, string) (*Receipt, error) { return okRec, nil },
		}
		vChainErr, err := NewBaseTransferVerifier(healthy, chainErrClient)
		if err != nil {
			t.Fatalf("NewBaseTransferVerifier: %v", err)
		}
		if _, err := vChainErr.CurrentBlockNumber(ctx); err == nil {
			t.Fatal("expected wrong chain in CurrentBlockNumber to fail closed")
		}
	})
}

func TestBaseTransferVerifier_VerifyBaseTxInvalidated(t *testing.T) {
	ctx := context.Background()
	const sender = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const recipient = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	txHash := "0x" + strings.Repeat("1", 64)
	cancelHash := "0x" + strings.Repeat("2", 64)
	mkClient := func(recs map[string]*Receipt, txs map[string]*Transaction, recErr, txErr error) RPCClient {
		return &mockRPCClient{
			chain:      8453,
			blockNumFn: func(context.Context) (uint64, error) { return 110, nil },
			receiptFn: func(_ context.Context, h string) (*Receipt, error) {
				if recErr != nil {
					return nil, recErr
				}
				return recs[strings.ToLower(h)], nil
			},
			txByHashFn: func(_ context.Context, h string) (*Transaction, error) {
				if txErr != nil {
					return nil, txErr
				}
				return txs[strings.ToLower(h)], nil
			},
		}
	}
	revertRec := &Receipt{TxHash: txHash, BlockHash: "0x" + strings.Repeat("a", 64), BlockNumber: 105, Status: 0}
	revertTx := &Transaction{Hash: txHash, From: sender, To: recipient, Nonce: 7, ChainID: 8453}
	settledRec := makeERC20TransferReceiptFrom(sender, recipient, 5_000_000, 105, 1, "")
	settledTx := &Transaction{Hash: txHash, From: sender, To: recipient, Nonce: 7, ChainID: 8453}
	cancelRec := &Receipt{TxHash: cancelHash, BlockHash: "0x" + strings.Repeat("b", 64), BlockNumber: 106, Status: 1, From: sender, To: sender}
	cancelTx := &Transaction{Hash: cancelHash, From: sender, To: sender, Nonce: 7, ChainID: 8453}
	txNotFoundClient := &mockRPCClient{
		chain:      8453,
		blockNumFn: func(context.Context) (uint64, error) { return 110, nil },
		receiptFn: func(_ context.Context, h string) (*Receipt, error) {
			if strings.EqualFold(h, cancelHash) {
				return cancelRec, nil
			}
			return nil, &RPCError{Code: -32000, Message: "transaction not found"}
		},
		txByHashFn: func(_ context.Context, h string) (*Transaction, error) {
			if strings.EqualFold(h, cancelHash) {
				return cancelTx, nil
			}
			return nil, &RPCError{Code: -32000, Message: "transaction not found"}
		},
	}

	cases := []struct {
		name            string
		c1, c2          RPCClient
		nonce           int64
		cancel          string
		wantOK, wantErr bool
	}{
		{"unanimous revert (no receipt.From)", mkClient(map[string]*Receipt{txHash: revertRec}, map[string]*Transaction{txHash: revertTx}, nil, nil), mkClient(map[string]*Receipt{txHash: revertRec}, map[string]*Transaction{txHash: revertTx}, nil, nil), 7, "", true, false},
		{"revert consensus split", mkClient(map[string]*Receipt{txHash: revertRec}, map[string]*Transaction{txHash: revertTx}, nil, nil), mkClient(map[string]*Receipt{txHash: {TxHash: txHash, BlockHash: "0x" + strings.Repeat("c", 64), BlockNumber: 105, Status: 0}}, map[string]*Transaction{txHash: revertTx}, nil, nil), 7, "", false, true},
		{"revert wrong chainId rejected", mkClient(map[string]*Receipt{txHash: revertRec}, map[string]*Transaction{txHash: revertTx}, nil, nil), &mockRPCClient{chain: 999, blockNumFn: func(context.Context) (uint64, error) { return 110, nil }}, 7, "", false, true},
		{"revert receipt/tx sender mismatch", mkClient(map[string]*Receipt{txHash: {TxHash: txHash, BlockHash: revertRec.BlockHash, BlockNumber: 105, Status: 0, From: recipient}}, map[string]*Transaction{txHash: revertTx}, nil, nil), mkClient(map[string]*Receipt{txHash: revertRec}, map[string]*Transaction{txHash: revertTx}, nil, nil), 7, "", false, true},
		{"mined success rejected", mkClient(map[string]*Receipt{txHash: settledRec}, map[string]*Transaction{txHash: settledTx}, nil, nil), mkClient(map[string]*Receipt{txHash: settledRec}, map[string]*Transaction{txHash: settledTx}, nil, nil), 7, "", false, false},
		{"c0 nil c1 settled fail closed", mkClient(nil, nil, nil, nil), mkClient(map[string]*Receipt{txHash: settledRec}, map[string]*Transaction{txHash: settledTx}, nil, nil), 7, "", false, true},
		{"c0 settled c1 nil fail closed", mkClient(map[string]*Receipt{txHash: settledRec}, map[string]*Transaction{txHash: settledTx}, nil, nil), mkClient(nil, nil, nil, nil), 7, "", false, true},
		{"unanimous cancel replacement", mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, true, false},
		{"cancel allows RPC -32000 tx not found on orig", txNotFoundClient, mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, true, false},
		{"cancel rejects header not found RPC error", mkClient(nil, nil, &RPCError{Code: -32000, Message: "header not found"}, nil), mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, false, true},
		{"cancel rejects when c1 sees tx settled", mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), mkClient(map[string]*Receipt{txHash: settledRec, cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, false, false},
		{"cancel rejects when tx still in mempool", mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{txHash: {Hash: txHash, From: sender, To: recipient, Nonce: 7}, cancelHash: cancelTx}, nil, nil), mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, false, true},
		{"cancel rejects wrong nonce", mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 8, cancelHash, false, false},
		{"cancel rejects non-self to", mkClient(map[string]*Receipt{cancelHash: {TxHash: cancelHash, BlockHash: cancelRec.BlockHash, BlockNumber: 106, Status: 1, From: sender, To: recipient}}, map[string]*Transaction{cancelHash: {Hash: cancelHash, From: sender, To: recipient, Nonce: 7, ChainID: 8453}}, nil, nil), mkClient(map[string]*Receipt{cancelHash: {TxHash: cancelHash, BlockHash: cancelRec.BlockHash, BlockNumber: 106, Status: 1, From: sender, To: recipient}}, map[string]*Transaction{cancelHash: {Hash: cancelHash, From: sender, To: recipient, Nonce: 7, ChainID: 8453}}, nil, nil), 7, cancelHash, false, false},
		{"cancel rejects non-empty input", mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: {Hash: cancelHash, From: sender, To: sender, Input: []byte{1}, Nonce: 7, ChainID: 8453}}, nil, nil), mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: {Hash: cancelHash, From: sender, To: sender, Input: []byte{1}, Nonce: 7, ChainID: 8453}}, nil, nil), 7, cancelHash, false, false},
		{"cancel rejects non-empty logs", mkClient(map[string]*Receipt{cancelHash: {TxHash: cancelHash, BlockHash: cancelRec.BlockHash, BlockNumber: 106, Status: 1, Logs: []ReceiptLog{{Address: sender}}}}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), mkClient(map[string]*Receipt{cancelHash: {TxHash: cancelHash, BlockHash: cancelRec.BlockHash, BlockNumber: 106, Status: 1, Logs: []ReceiptLog{{Address: sender}}}}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, false, false},
		{"cancel rejects block before minBlock", mkClient(map[string]*Receipt{cancelHash: {TxHash: cancelHash, BlockHash: cancelRec.BlockHash, BlockNumber: 99, Status: 1}}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), mkClient(map[string]*Receipt{cancelHash: {TxHash: cancelHash, BlockHash: cancelRec.BlockHash, BlockNumber: 99, Status: 1}}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, false, false},
		{"cancel rejects negative nonce", mkClient(nil, nil, nil, nil), mkClient(nil, nil, nil, nil), -1, cancelHash, false, true},
		{"cancel rejects same tx hash", mkClient(nil, nil, nil, nil), mkClient(nil, nil, nil, nil), 7, txHash, false, false},
		{"cancel rejects rpc consensus split", mkClient(map[string]*Receipt{cancelHash: cancelRec}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), mkClient(map[string]*Receipt{cancelHash: {TxHash: cancelHash, BlockHash: "0x" + strings.Repeat("c", 64), BlockNumber: 106, Status: 1}}, map[string]*Transaction{cancelHash: cancelTx}, nil, nil), 7, cancelHash, false, true},
	}
	for _, tc := range cases {
		v, err := NewBaseTransferVerifier(tc.c1, tc.c2)
		if err != nil {
			t.Fatalf("%s: NewBaseTransferVerifier: %v", tc.name, err)
		}
		ok, err := v.VerifyBaseTxInvalidated(ctx, txHash, sender, tc.nonce, tc.cancel, 100)
		if ok != tc.wantOK || (err != nil) != tc.wantErr {
			t.Fatalf("%s: got ok=%v err=%v, wantOK=%v wantErr=%v", tc.name, ok, err, tc.wantOK, tc.wantErr)
		}
	}
}
