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
