package payout

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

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

// NewBaseTransferVerifier constructs a verifier across configured Base mainnet RPC clients.
// Callers must supply at least 2 non-nil independent RPC clients for unanimous multi-RPC consensus.
func NewBaseTransferVerifier(clients ...RPCClient) (*BaseTransferVerifier, error) {
	if len(clients) < 2 {
		return nil, errors.New("payout: base transfer verifier requires >=2 rpc clients")
	}
	cloned := make([]RPCClient, len(clients))
	for i, c := range clients {
		if c == nil {
			return nil, fmt.Errorf("payout: base transfer verifier rpc client %d is nil", i)
		}
		cloned[i] = c
	}
	return &BaseTransferVerifier{
		clients:          cloned,
		minConfirmations: defaultSellerTransferMinConfirmations,
	}, nil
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
// RPC clients that txHash matches the returned receipt TxHash, has reached minimum
// confirmation depth, was mined at or after minBlock, succeeded, and delivered an exact
// Base USDC ERC-20 Transfer of expectedAmountUSDCBaseUnits (in integer 6-decimal Base USDC
// base units / micro-USD, where 1_000_000 == $1.00 USDC, matching billing/usdc.go)
// from expectedFrom (mandatory) to normalized expectedTo (via ParseUSDCTransferReceipt,
// enforcing receipt.Status == 1, USDCContractAddressBase, single sender, and no EIP-3009
// AuthorizationUsed events). Any single-RPC error, missing receipt, receipt txHash mismatch,
// or cross-RPC consensus divergence returns (false, err) (retryable 503); unanimous stale
// (BlockNumber < minBlock) or invalid/mismatched transfers return (false, nil) (non-retryable 422).
func (v *BaseTransferVerifier) VerifyBaseUSDCTransfer(ctx context.Context, txHash, expectedFrom, expectedTo string, expectedAmountUSDCBaseUnits int64, minBlock uint64) (bool, error) {
	wantTx := strings.ToLower(strings.TrimSpace(txHash))
	wantFrom := strings.ToLower(strings.TrimSpace(expectedFrom))
	wantTo := strings.ToLower(strings.TrimSpace(expectedTo))
	if v == nil || len(v.clients) < 2 || wantTx == "" || expectedAmountUSDCBaseUnits <= 0 || wantFrom == "" || wantTo == "" {
		return false, errors.New("payout: base transfer verifier requires >=2 rpc clients and non-empty transfer args")
	}
	if minBlock == 0 {
		return false, nil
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
		chainID, err := c.ChainID(ctx)
		if err != nil {
			return false, fmt.Errorf("payout: chainId(%s): %w", c.Label(), err)
		}
		if chainID != 8453 {
			return false, fmt.Errorf("payout: unexpected chain id %d on %s (want 8453)", chainID, c.Label())
		}
		receipt, err := c.TransactionReceipt(ctx, wantTx)
		if err != nil {
			return false, fmt.Errorf("payout: receipt(%s): %w", c.Label(), err)
		}
		if receipt == nil {
			return false, fmt.Errorf("payout: receipt not indexed yet on %s", c.Label())
		}
		if gotTx := strings.ToLower(strings.TrimSpace(receipt.TxHash)); gotTx != wantTx {
			return false, fmt.Errorf("payout: receipt txHash mismatch on %s", c.Label())
		}
		head, err := c.BlockNumber(ctx)
		if err != nil {
			return false, fmt.Errorf("payout: blockNumber(%s): %w", c.Label(), err)
		}
		if head < receipt.BlockNumber || (head-receipt.BlockNumber+1) < minConf {
			return false, fmt.Errorf("payout: insufficient confirmations on %s (block=%d head=%d want=%d)", c.Label(), receipt.BlockNumber, head, minConf)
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
