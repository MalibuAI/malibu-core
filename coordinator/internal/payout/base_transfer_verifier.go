package payout

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
)

// defaultSellerTransferMinConfirmations enforces a minimum floor of 2 Base mainnet blocks
// (~4s on Base's 2s block cadence) before crediting or confirming a seller USDC transfer.
const defaultSellerTransferMinConfirmations uint64 = 2

// BaseTransferVerifier verifies Base mainnet (chain_id = 8453) USDC ERC-20
// transfers across >= 2 independent RPCClient providers using ParseUSDCTransferReceipt.
// It intentionally avoids importing billing so payout/billing stay decoupled; downstream
// wiring binds it to the Coordinator seller-ledger verifier interface.
// Expected transfer amounts are integer 6-decimal Base USDC base units
// (micro-USD, where 1_000_000 == $1.00 USDC, matching billing/usdc.go where
// 1 credit == 10^-6 USD == 1 USDC base unit), with receipt txHash binding and
// unanimous cross-RPC consensus (fail-closed on any single-RPC error).
type BaseTransferVerifier struct {
	clients          []RPCClient
	minConfirmations uint64
}

// NewBaseTransferVerifier constructs a verifier across configured Base mainnet RPC clients
// with the default confirmation floor (defaultSellerTransferMinConfirmations = 2 blocks).
// Callers must supply at least 2 distinct, non-nil independent RPC clients.
func NewBaseTransferVerifier(clients ...RPCClient) (*BaseTransferVerifier, error) {
	return NewBaseTransferVerifierWithConfirmations(defaultSellerTransferMinConfirmations, clients...)
}

// NewBaseTransferVerifierWithConfirmations constructs a verifier enforcing at least
// minConfirmations Base mainnet blocks (>= defaultSellerTransferMinConfirmations) across
// >= 2 distinct, non-nil independent RPC clients. It rejects duplicate pointer instances,
// duplicate non-empty labels, and duplicate canonical *HTTPRPCClient scheme+host+path endpoints;
// non-*HTTPRPCClient implementations cannot be endpoint-deduped, so callers must ensure
// distinct RPCClient labels map to independent RPC providers.
func NewBaseTransferVerifierWithConfirmations(minConfirmations uint64, clients ...RPCClient) (*BaseTransferVerifier, error) {
	if minConfirmations < defaultSellerTransferMinConfirmations {
		return nil, fmt.Errorf("payout: minConfirmations %d below minimum floor %d", minConfirmations, defaultSellerTransferMinConfirmations)
	}
	if len(clients) < 2 {
		return nil, errors.New("payout: base transfer verifier requires >=2 rpc clients")
	}
	cloned := make([]RPCClient, len(clients))
	seenPtrs := make(map[uintptr]struct{}, len(clients))
	seenLabels := make(map[string]struct{}, len(clients))
	seenURLs := make(map[string]struct{}, len(clients))
	for i, c := range clients {
		if c == nil {
			return nil, fmt.Errorf("payout: base transfer verifier rpc client %d is nil", i)
		}
		rv := reflect.ValueOf(c)
		if rv.Kind() == reflect.Ptr {
			if rv.IsNil() {
				return nil, fmt.Errorf("payout: base transfer verifier rpc client %d is nil", i)
			}
			ptr := rv.Pointer()
			if _, dup := seenPtrs[ptr]; dup {
				return nil, fmt.Errorf("payout: duplicate rpc client instance at index %d", i)
			}
			seenPtrs[ptr] = struct{}{}
		}
		if label := strings.ToLower(strings.TrimSpace(c.Label())); label != "" {
			if _, dup := seenLabels[label]; dup {
				return nil, fmt.Errorf("payout: duplicate rpc client label %q at index %d", c.Label(), i)
			}
			seenLabels[label] = struct{}{}
		}
		if hc, ok := c.(*HTTPRPCClient); ok {
			endpoint := canonicalRPCEndpoint(hc.URL)
			if endpoint != "" {
				if _, dup := seenURLs[endpoint]; dup {
					return nil, fmt.Errorf("payout: duplicate rpc endpoint at index %d (%s)", i, c.Label())
				}
				seenURLs[endpoint] = struct{}{}
			}
		}
		cloned[i] = c
	}
	return &BaseTransferVerifier{
		clients:          cloned,
		minConfirmations: minConfirmations,
	}, nil
}

// RPCClients returns the verifier's pinned RPC clients (for the seller payout worker).
func (v *BaseTransferVerifier) RPCClients() []RPCClient {
	if v == nil {
		return nil
	}
	return append([]RPCClient(nil), v.clients...)
}

func canonicalRPCEndpoint(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return strings.TrimRight(strings.ToLower(trimmed), "/")
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String()
}

// CurrentBlockNumber queries the confirmed Base mainnet (chain 8453) block height
// across >= 2 configured RPC clients and returns the minimum height, failing closed
// on any single-RPC failure so callers treat transient provider errors as retryable.
func (v *BaseTransferVerifier) CurrentBlockNumber(ctx context.Context) (uint64, error) {
	if v == nil || len(v.clients) < 2 {
		return 0, errors.New("payout: base transfer verifier requires >=2 rpc clients")
	}
	var minBlock uint64
	for _, c := range v.clients {
		chainID, err := c.ChainID(ctx)
		if err != nil {
			return 0, fmt.Errorf("payout: chainId(%s): %w", c.Label(), err)
		}
		if chainID != 8453 {
			return 0, fmt.Errorf("payout: unexpected chain id %d on %s (want 8453)", chainID, c.Label())
		}
		head, err := c.BlockNumber(ctx)
		if err != nil {
			return 0, fmt.Errorf("payout: blockNumber(%s): %w", c.Label(), err)
		}
		if head == 0 {
			return 0, fmt.Errorf("payout: zero block number on %s", c.Label())
		}
		if minBlock == 0 || head < minBlock {
			minBlock = head
		}
	}
	if minBlock == 0 {
		return 0, errors.New("payout: no base block number available")
	}
	return minBlock, nil
}

// VerifyBaseUSDCTransfer confirms on Base mainnet (chain 8453) across >= 2 configured
// RPC clients that txHash matches the returned receipt TxHash, has a non-empty BlockHash,
// has reached minimum confirmation depth, was mined at or after positive minBlock (> 0),
// succeeded, and delivered an exact Base USDC ERC-20 Transfer of expectedAmountUSDCBaseUnits
// (in integer 6-decimal Base USDC base units / micro-USD, where 1_000_000 == $1.00 USDC,
// matching billing/usdc.go) from expectedFrom (mandatory) to normalized expectedTo (via
// ParseUSDCTransferReceipt, enforcing receipt.Status == 1, USDCContractAddressBase, single
// sender, and no EIP-3009 AuthorizationUsed events). Invalid arguments (including minBlock == 0),
// any single-RPC error, missing receipt, blank receipt.BlockHash, receipt txHash mismatch,
// or cross-RPC consensus divergence return (false, err) (retryable 503; bounded retry
// scheduling is managed by the caller so a single glitchy RPC cannot terminally reject
// a valid transfer); unanimous stale (BlockNumber < minBlock) or invalid/mismatched
// transfers return (false, nil) (non-retryable 422).
func (v *BaseTransferVerifier) VerifyBaseUSDCTransfer(ctx context.Context, txHash, expectedFrom, expectedTo string, expectedAmountUSDCBaseUnits int64, minBlock uint64) (bool, error) {
	wantTx := strings.ToLower(strings.TrimSpace(txHash))
	wantFrom := strings.ToLower(strings.TrimSpace(expectedFrom))
	wantTo := strings.ToLower(strings.TrimSpace(expectedTo))
	if v == nil || len(v.clients) < 2 || wantTx == "" || expectedAmountUSDCBaseUnits <= 0 || wantFrom == "" || wantTo == "" || minBlock == 0 {
		return false, errors.New("payout: base transfer verifier requires >=2 rpc clients and positive transfer args")
	}
	minConf := v.minConfirmations
	if minConf == 0 {
		minConf = defaultSellerTransferMinConfirmations
	}
	var (
		refFrom      string
		refBlockHash string
		refBlockNum  uint64
		refStatus    uint64
		refAmt       int64
		refOK        bool
	)

	for i, c := range v.clients {
		receipt, err := confirmedBaseReceipt(ctx, c, wantTx, minConf)
		if err != nil {
			return false, err
		}
		fromLower, amt, ok := ParseUSDCTransferReceipt(receipt, wantTo)
		bh := strings.ToLower(strings.TrimSpace(receipt.BlockHash))
		if i == 0 {
			refFrom = fromLower
			refBlockHash = bh
			refBlockNum = receipt.BlockNumber
			refStatus = receipt.Status
			refAmt = amt
			refOK = ok
		} else if receipt.BlockNumber != refBlockNum || bh != refBlockHash || receipt.Status != refStatus || ok != refOK || amt != refAmt || fromLower != refFrom {
			return false, fmt.Errorf("payout: rpc consensus disagreement on %s", wantTx)
		}
	}
	if refBlockNum < minBlock || !refOK || refAmt != expectedAmountUSDCBaseUnits || !strings.EqualFold(refFrom, wantFrom) {
		return false, nil
	}
	return true, nil
}

// VerifyBaseTxInvalidated proves across >= 2 independent Base mainnet RPCs that txHash from
// expectedFrom can no longer deliver value: either (1) txHash itself reverted unanimously on-chain
// (Status == 0, BlockNumber >= minBlock, cancelTxHash == ""), or (2) txHash is unanimously absent
// from receipts and mempool across all RPCs AND cancelTxHash is a unanimously confirmed 0-data/0-log
// self-transfer at expectedNonce (BlockNumber >= minBlock, Status == 1, From == To == expectedFrom).
//
// Security precondition: when cancelTxHash != "", txHash must be absent across RPCs so it cannot
// independently attest its own sender or nonce on-chain. Callers MUST derive expectedFrom and
// expectedNonce exclusively from the persisted submission record (never from untrusted input).
func (v *BaseTransferVerifier) VerifyBaseTxInvalidated(ctx context.Context, txHash, expectedFrom string, expectedNonce int64, cancelTxHash string, minBlock uint64) (bool, error) {
	wantTx := strings.ToLower(strings.TrimSpace(txHash))
	wantFrom := strings.ToLower(strings.TrimSpace(expectedFrom))
	wantCancel := strings.ToLower(strings.TrimSpace(cancelTxHash))
	if v == nil || len(v.clients) < 2 || wantTx == "" || wantFrom == "" || minBlock == 0 || (wantCancel != "" && expectedNonce < 0) {
		return false, errors.New("payout: base transfer verifier requires >=2 rpc clients and valid invalidation args")
	}
	if wantCancel != "" && wantCancel == wantTx {
		return false, nil
	}
	minConf := v.minConfirmations
	if minConf == 0 {
		minConf = defaultSellerTransferMinConfirmations
	}
	if wantCancel == "" {
		var refBlockNum, refStatus uint64
		var refBlockHash, refFrom string
		for i, c := range v.clients {
			rec, tx, err := confirmedBaseTxAndReceipt(ctx, c, wantTx, minConf, "reverted")
			if err != nil {
				return false, err
			}
			bh := strings.ToLower(strings.TrimSpace(rec.BlockHash))
			fromLower := strings.ToLower(strings.TrimSpace(tx.From))
			if i == 0 {
				refBlockNum, refBlockHash, refStatus, refFrom = rec.BlockNumber, bh, rec.Status, fromLower
			} else if rec.BlockNumber != refBlockNum || bh != refBlockHash || rec.Status != refStatus || fromLower != refFrom {
				return false, fmt.Errorf("payout: rpc consensus disagreement on %s", wantTx)
			}
		}
		return refStatus == 0 && refBlockNum >= minBlock && refFrom == wantFrom, nil
	}

	var refBlockNum, refStatus, refNonce uint64
	var refBlockHash, refFrom, refTo string
	var refInputLen, refLogsLen int
	for i, c := range v.clients {
		if err := requireBaseChainID(ctx, c); err != nil {
			return false, err
		}
		if rec, err := c.TransactionReceipt(ctx, wantTx); err != nil {
			if !isTxNotFoundRPCError(err) {
				return false, fmt.Errorf("payout: receipt(%s): %w", c.Label(), err)
			}
		} else if rec != nil {
			return false, nil
		}
		if tx, err := c.TransactionByHash(ctx, wantTx); err != nil {
			if !isTxNotFoundRPCError(err) {
				return false, fmt.Errorf("payout: txByHash(%s): %w", c.Label(), err)
			}
		} else if tx != nil {
			return false, fmt.Errorf("payout: original tx still in mempool on %s", c.Label())
		}
		cRec, cTx, err := confirmedBaseTxAndReceipt(ctx, c, wantCancel, minConf, "cancel")
		if err != nil {
			return false, err
		}
		bh := strings.ToLower(strings.TrimSpace(cRec.BlockHash))
		fromLower := strings.ToLower(strings.TrimSpace(cTx.From))
		toLower := strings.ToLower(strings.TrimSpace(cTx.To))
		if i == 0 {
			refBlockNum, refBlockHash, refStatus = cRec.BlockNumber, bh, cRec.Status
			refFrom, refTo, refNonce = fromLower, toLower, cTx.Nonce
			refInputLen, refLogsLen = len(cTx.Input), len(cRec.Logs)
		} else if cRec.BlockNumber != refBlockNum || bh != refBlockHash || cRec.Status != refStatus ||
			fromLower != refFrom || toLower != refTo || cTx.Nonce != refNonce ||
			len(cTx.Input) != refInputLen || len(cRec.Logs) != refLogsLen {
			return false, fmt.Errorf("payout: rpc consensus disagreement on cancel tx %s", wantCancel)
		}
	}
	return refStatus == 1 && refBlockNum >= minBlock && refFrom == wantFrom && refTo == wantFrom &&
		refNonce == uint64(expectedNonce) && refInputLen == 0 && refLogsLen == 0, nil
}

func isTxNotFoundRPCError(err error) bool {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	msg := strings.ToLower(rpcErr.Message)
	return strings.Contains(msg, "transaction not found") || strings.Contains(msg, "tx not found") || strings.Contains(msg, "unknown transaction")
}

func confirmedBaseTxAndReceipt(ctx context.Context, c RPCClient, wantTx string, minConf uint64, label string) (*Receipt, *Transaction, error) {
	rec, err := confirmedBaseReceipt(ctx, c, wantTx, minConf)
	if err != nil {
		return nil, nil, err
	}
	tx, err := c.TransactionByHash(ctx, wantTx)
	if err != nil {
		return nil, nil, fmt.Errorf("payout: %s txByHash(%s): %w", label, c.Label(), err)
	}
	if tx == nil || !strings.EqualFold(strings.TrimSpace(tx.Hash), wantTx) {
		return nil, nil, fmt.Errorf("payout: %s tx missing or hash mismatch on %s", label, c.Label())
	}
	if tx.ChainID != 0 && tx.ChainID != 8453 {
		return nil, nil, fmt.Errorf("payout: %s tx chain id %d on %s (want 8453)", label, tx.ChainID, c.Label())
	}
	if rec.From != "" && !strings.EqualFold(strings.TrimSpace(rec.From), strings.TrimSpace(tx.From)) {
		return nil, nil, fmt.Errorf("payout: %s receipt/tx sender mismatch on %s", label, c.Label())
	}
	if rec.To != "" && !strings.EqualFold(strings.TrimSpace(rec.To), strings.TrimSpace(tx.To)) {
		return nil, nil, fmt.Errorf("payout: %s receipt/tx recipient mismatch on %s", label, c.Label())
	}
	return rec, tx, nil
}

func requireBaseChainID(ctx context.Context, c RPCClient) error {
	if c == nil {
		return errors.New("payout: nil rpc client")
	}
	chainID, err := c.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("payout: chainId(%s): %w", c.Label(), err)
	}
	if chainID != 8453 {
		return fmt.Errorf("payout: unexpected chain id %d on %s (want 8453)", chainID, c.Label())
	}
	return nil
}

func confirmedBaseReceipt(ctx context.Context, c RPCClient, wantTx string, minConf uint64) (*Receipt, error) {
	if err := requireBaseChainID(ctx, c); err != nil {
		return nil, err
	}
	receipt, err := c.TransactionReceipt(ctx, wantTx)
	if err != nil {
		return nil, fmt.Errorf("payout: receipt(%s): %w", c.Label(), err)
	}
	if receipt == nil {
		return nil, fmt.Errorf("payout: receipt not indexed yet on %s", c.Label())
	}
	if !strings.EqualFold(strings.TrimSpace(receipt.TxHash), wantTx) {
		return nil, fmt.Errorf("payout: receipt txHash mismatch on %s", c.Label())
	}
	head, err := c.BlockNumber(ctx)
	if err != nil {
		return nil, fmt.Errorf("payout: blockNumber(%s): %w", c.Label(), err)
	}
	if head < receipt.BlockNumber || (head-receipt.BlockNumber+1) < minConf {
		return nil, fmt.Errorf("payout: insufficient confirmations on %s (block=%d head=%d want=%d)", c.Label(), receipt.BlockNumber, head, minConf)
	}
	if strings.TrimSpace(receipt.BlockHash) == "" {
		return nil, fmt.Errorf("payout: empty receipt blockHash on %s", c.Label())
	}
	return receipt, nil
}
