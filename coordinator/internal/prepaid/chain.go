package prepaid

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/payout"
)

const (
	// Topics of USDC's EIP-3009 AuthorizationUsed(address,bytes32) and
	// ERC-20 Transfer(address,address,uint256) events (canonical owner: payout).
	authorizationUsedTopic = payout.AuthorizationUsedEventTopic
	transferTopic          = payout.TransferEventTopicHex

	// confirmations a payment needs before it is credited.
	confirmations = 2
	// paymentBlocks covers the longest an authorization is valid (10 minutes).
	// Base makes a block every 0.2 seconds, so this is about 16 minutes.
	paymentBlocks = 5_000
	// maxHeadGap is how far apart two endpoints' newest blocks may be: about
	// a minute of 0.2-second blocks.
	maxHeadGap = 300
)

// chain is the part of a Base RPC endpoint the payment check needs.
type chain interface {
	ChainID(ctx context.Context) (uint64, error)
	BlockNumber(ctx context.Context) (uint64, error)
	TransactionReceipt(ctx context.Context, txHash string) (*payout.Receipt, error)
	LogTransactions(ctx context.Context, address string, topics []string, fromBlock, toBlock uint64) ([]string, error)
	TransferLogsTo(ctx context.Context, token string, recipients []string, fromBlock, toBlock uint64) ([]payout.TransferLog, error)
}

func addressTopic(address string) string {
	return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(address), "0x")
}

// findPayment returns the transaction that moved the payment, or "" while the
// chain shows none. final reports that none can appear any more. Every endpoint
// must say the same; while they disagree the payment stays pending.
func findPayment(ctx context.Context, rpcs []chain, p billing.PrepaidPayment) (txHash string, final bool, err error) {
	if len(rpcs) == 0 {
		return "", false, errors.New("no Base RPC endpoint configured")
	}
	for i, rpc := range rpcs {
		hash, done, err := findPaymentOn(ctx, rpc, p)
		if err != nil {
			return "", false, err
		}
		if !done {
			return "", false, nil
		}
		if i > 0 && hash != txHash {
			return "", false, errors.New("Base RPC endpoints disagree about a payment")
		}
		txHash = hash
	}
	return txHash, true, nil
}

func findPaymentOn(ctx context.Context, rpc chain, p billing.PrepaidPayment) (txHash string, final bool, err error) {
	head, err := rpc.BlockNumber(ctx)
	if err != nil {
		return "", false, err
	}
	if head < confirmations+p.FromBlock+1 {
		return "", false, nil
	}
	// The authorization did not exist on chain at FromBlock, so an older
	// payment can never be claimed here.
	from, to := p.FromBlock+1, min(head-confirmations, p.FromBlock+paymentBlocks)
	hashes, err := logTransactionsSplit(ctx, rpc,
		[]string{authorizationUsedTopic, addressTopic(p.Payer), p.Nonce}, from, to)
	if err != nil {
		return "", false, err
	}
	for _, hash := range hashes {
		receipt, err := rpc.TransactionReceipt(ctx, hash)
		if err != nil {
			return "", false, err
		}
		if receipt == nil || receipt.BlockNumber < from || receipt.BlockNumber > to {
			return "", false, nil
		}
		if paidBy(receipt, p) {
			return hash, true, nil
		}
		// The nonce is spent on something else.
	}
	return "", len(hashes) > 0 || to == p.FromBlock+paymentBlocks, nil
}

// logTransactionsSplit covers the whole range of USDC logs, in halves when the
// endpoint says the range is too large.
func logTransactionsSplit(ctx context.Context, rpc chain, topics []string, from, to uint64) ([]string, error) {
	hashes, err := rpc.LogTransactions(ctx, payout.USDCContractAddressBase, topics, from, to)
	if err == nil || from >= to || ctx.Err() != nil || !isBaseLogRangeLimitError(err) {
		return hashes, err
	}
	mid := from + (to-from)/2
	older, err := logTransactionsSplit(ctx, rpc, topics, from, mid)
	if err != nil {
		return nil, err
	}
	newer, err := logTransactionsSplit(ctx, rpc, topics, mid+1, to)
	return append(older, newer...), err
}

func checkBaseRPCHeads(ctx context.Context, rpcs []chain) (lowest, highest uint64, err error) {
	if len(rpcs) == 0 {
		return 0, 0, errors.New("no Base RPC endpoint configured")
	}
	for i, rpc := range rpcs {
		id, err := rpc.ChainID(ctx)
		if err != nil {
			return 0, 0, err
		}
		if id != 8453 {
			return 0, 0, fmt.Errorf("RPC endpoint is chain %d, not Base", id)
		}
		head, err := rpc.BlockNumber(ctx)
		if err != nil {
			return 0, 0, err
		}
		if i == 0 || head < lowest {
			lowest = head
		}
		highest = max(highest, head)
	}
	if highest-lowest > maxHeadGap {
		return 0, 0, fmt.Errorf("Base RPC endpoints are %d blocks apart", highest-lowest)
	}
	return lowest, highest, nil
}

// paymentStartBlock is the newest block any endpoint knows: the payment must be
// mined after it.
func paymentStartBlock(ctx context.Context, rpcs []chain) (uint64, error) {
	_, highest, err := checkBaseRPCHeads(ctx, rpcs)
	return highest, err
}

// paymentStartBlockMin returns the lowest verified Base head block across all RPCs,
// ensuring dedicated HD deposit addresses never skip immediate transfers due to RPC skew.
func paymentStartBlockMin(ctx context.Context, rpcs []chain) (uint64, error) {
	if len(rpcs) < 2 {
		return 0, errors.New("at least two Base RPC endpoints are required")
	}
	lowest, _, err := checkBaseRPCHeads(ctx, rpcs)
	return lowest, err
}

// paidBy reports whether the transaction used the payment's authorization to
// move its amount to its receiver. USDC emits the Transfer directly after
// AuthorizationUsed; requiring that order keeps one transfer from paying for
// two authorizations in the same transaction.
func paidBy(receipt *payout.Receipt, p billing.PrepaidPayment) bool {
	if receipt.Status != 1 {
		return false
	}
	usdc := strings.ToLower(payout.USDCContractAddressBase)
	value := hex.EncodeToString(big.NewInt(p.AmountCredits).FillBytes(make([]byte, 32)))
	for i := 0; i+1 < len(receipt.Logs); i++ {
		used, moved := receipt.Logs[i], receipt.Logs[i+1]
		if used.Address == usdc && topicsEqual(used.Topics, authorizationUsedTopic, addressTopic(p.Payer), p.Nonce) &&
			moved.Address == usdc && topicsEqual(moved.Topics, transferTopic, addressTopic(p.Payer), addressTopic(p.PayTo)) &&
			hex.EncodeToString(moved.Data) == value {
			return true
		}
	}
	return false
}

func topicsEqual(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

var (
	errDirectTransferNotCreditable = errors.New("transaction does not contain a confirmed Base USDC transfer to deposit address")
	errBaseHDBelowMinDeposit       = errors.New("transaction Base USDC transfer amount is below minimum deposit")
)

type directTransferVerification struct {
	fromLower     string
	amountCredits int64
	blockNumber   uint64
	confirmations uint64
	final         bool
	retryable     bool
	err           error
}

// verifyDirectTransferTx checks all configured Base RPCs to confirm txHash has
// at least `confirmations` confirmations and transfers USDC to payTo.
func verifyDirectTransferTx(ctx context.Context, rpcs []chain, txHash, payTo string) directTransferVerification {
	if len(rpcs) == 0 {
		return directTransferVerification{retryable: true, err: errors.New("no Base RPC endpoint configured")}
	}
	var (
		firstOK       bool
		fromLower     string
		amountCredits int64
		blockNumber   uint64
		hintBlock     uint64
	)
	for i, rpc := range rpcs {
		head, err := rpc.BlockNumber(ctx)
		if err != nil {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: err}
		}
		receipt, err := rpc.TransactionReceipt(ctx, txHash)
		if err != nil {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: err}
		}
		if receipt != nil && (hintBlock == 0 || receipt.BlockNumber < hintBlock) {
			hintBlock = receipt.BlockNumber
		}
		if receipt == nil || head < receipt.BlockNumber+confirmations {
			return directTransferVerification{blockNumber: hintBlock, final: false, retryable: true}
		}
		sender, amt, ok := payout.ParseUSDCTransferReceipt(receipt, payTo)
		if i == 0 {
			firstOK, fromLower, amountCredits, blockNumber = ok, sender, amt, receipt.BlockNumber
			continue
		}
		if ok != firstOK || receipt.BlockNumber != blockNumber || (ok && (sender != fromLower || amt != amountCredits)) {
			blk := hintBlock
			if blockNumber > 0 && (blk == 0 || blockNumber < blk) {
				blk = blockNumber
			}
			return directTransferVerification{
				blockNumber: blk,
				final:       false,
				retryable:   true,
				err:         errors.New("Base RPC endpoints disagree about transfer transaction"),
			}
		}
	}
	if !firstOK {
		return directTransferVerification{blockNumber: blockNumber, final: true, retryable: false, err: errDirectTransferNotCreditable}
	}
	return directTransferVerification{
		fromLower:     fromLower,
		amountCredits: amountCredits,
		blockNumber:   blockNumber,
		final:         true,
		retryable:     false,
	}
}

// verifyBaseHDTransferTx checks ALL configured Base RPC endpoints (>= 2)
// to verify txHash transfers at least minDepositCredits of Base USDC to
// payToLower with at least minConfirmations (>= 2) and full multi-RPC consensus.
func verifyBaseHDTransferTx(
	ctx context.Context,
	rpcs []chain,
	txHash, payToLower string,
	minConfirmations int,
	minDepositCredits int64,
) directTransferVerification {
	if len(rpcs) < 2 {
		return directTransferVerification{retryable: true, err: errors.New("at least two Base RPC endpoints are required")}
	}
	if minConfirmations < confirmations {
		minConfirmations = confirmations
	}
	var (
		firstOK        bool
		fromLower      string
		amountCredits  int64
		blockNumber    uint64
		firstBlockHash string
		minConfs       uint64
		hintBlock      uint64
	)
	for i, rpc := range rpcs {
		chainID, cErr := rpc.ChainID(ctx)
		if cErr != nil {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: cErr}
		}
		if chainID != 8453 {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: fmt.Errorf("RPC endpoint is chain %d, not Base", chainID)}
		}
		head, err := rpc.BlockNumber(ctx)
		if err != nil {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: err}
		}
		receipt, err := rpc.TransactionReceipt(ctx, txHash)
		if err != nil {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: err}
		}
		if receipt != nil && (hintBlock == 0 || receipt.BlockNumber < hintBlock) {
			hintBlock = receipt.BlockNumber
		}
		if receipt == nil || receipt.BlockNumber == 0 {
			return directTransferVerification{blockNumber: hintBlock, final: false, retryable: true}
		}
		if !strings.EqualFold(strings.TrimSpace(receipt.TxHash), txHash) {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: errors.New("Base RPC returned mismatched receipt tx hash")}
		}
		if strings.TrimSpace(receipt.BlockHash) == "" {
			return directTransferVerification{blockNumber: hintBlock, retryable: true, err: errors.New("Base RPC receipt missing block hash")}
		}
		var confs uint64
		if head >= receipt.BlockNumber {
			confs = head - receipt.BlockNumber
		}
		if i == 0 || confs < minConfs {
			minConfs = confs
		}
		sender, amt, ok := payout.ParseUSDCTransferReceipt(receipt, payToLower)
		if i == 0 {
			firstOK, fromLower, amountCredits, blockNumber, firstBlockHash = ok, sender, amt, receipt.BlockNumber, receipt.BlockHash
			continue
		}
		if ok != firstOK || receipt.BlockNumber != blockNumber || !strings.EqualFold(receipt.BlockHash, firstBlockHash) || (ok && (sender != fromLower || amt != amountCredits)) {
			blk := hintBlock
			if blockNumber > 0 && (blk == 0 || blockNumber < blk) {
				blk = blockNumber
			}
			return directTransferVerification{
				blockNumber:   blk,
				confirmations: minConfs,
				final:         false,
				retryable:     true,
				err:           errors.New("Base RPC endpoints disagree about transfer transaction"),
			}
		}
	}
	if !firstOK {
		if minConfs < confirmations {
			return directTransferVerification{
				blockNumber:   blockNumber,
				confirmations: minConfs,
				final:         false,
				retryable:     true,
			}
		}
		return directTransferVerification{
			blockNumber:   blockNumber,
			confirmations: minConfs,
			final:         true,
			retryable:     false,
			err:           errDirectTransferNotCreditable,
		}
	}
	if minConfs < uint64(minConfirmations) {
		return directTransferVerification{
			blockNumber:   blockNumber,
			confirmations: minConfs,
			final:         false,
			retryable:     true,
		}
	}
	if minDepositCredits > 0 && amountCredits < minDepositCredits {
		return directTransferVerification{
			fromLower:     fromLower,
			amountCredits: amountCredits,
			blockNumber:   blockNumber,
			confirmations: minConfs,
			final:         true,
			retryable:     false,
			err:           errBaseHDBelowMinDeposit,
		}
	}
	return directTransferVerification{
		fromLower:     fromLower,
		amountCredits: amountCredits,
		blockNumber:   blockNumber,
		confirmations: minConfs,
		final:         true,
		retryable:     false,
	}
}

// directTransferMatch represents a confirmed Base USDC transfer matched to an open intent.
type directTransferMatch struct {
	Intent        billing.DepositIntent
	TxHash        string
	FromLower     string
	AmountCredits int64
	BlockNumber   uint64
}

// findDirectIntentTransfersBatch scans confirmed Base USDC Transfer logs to payTo
// ONCE per tick across up to 2,000 blocks from the earliest open intent watermark,
// bounded by the minimum head across all configured RPCs, dropping already-credited
// txs before matching, matching wallet-mode intents before address-mode intents,
// and never advancing the returned safe watermark past any unverified/retryable tx.
func findDirectIntentTransfersBatch(
	ctx context.Context,
	rpcs []chain,
	payTo string,
	intents []billing.DepositIntent,
	creditedBatch func([]string) (map[string]bool, error),
) ([]directTransferMatch, uint64, error) {
	if len(rpcs) == 0 || len(intents) == 0 {
		return nil, 0, nil
	}
	var minStart uint64
	for i, d := range intents {
		st := max(d.FromBlock, d.LastCheckedBlock)
		if i == 0 || st < minStart {
			minStart = st
		}
	}
	var minHead uint64
	for i, rpc := range rpcs {
		h, err := rpc.BlockNumber(ctx)
		if err != nil {
			return nil, minStart, err
		}
		if i == 0 || h < minHead {
			minHead = h
		}
	}
	if minHead < confirmations+minStart+1 {
		return nil, minStart, nil
	}
	from := minStart + 1
	to := min(minHead-confirmations, from+2_000-1)
	topics := []string{transferTopic, "", addressTopic(payTo)}
	hashes, err := rpcs[0].LogTransactions(ctx, payout.USDCContractAddressBase, topics, from, to)
	if err != nil {
		return nil, minStart, err
	}
	seenHash := make(map[string]struct{}, len(hashes))
	uniqueHashes := make([]string, 0, len(hashes))
	for _, h := range hashes {
		hl := strings.ToLower(h)
		if _, dup := seenHash[hl]; dup {
			continue
		}
		seenHash[hl] = struct{}{}
		uniqueHashes = append(uniqueHashes, hl)
	}
	var alreadyCredited map[string]bool
	if creditedBatch != nil && len(uniqueHashes) > 0 {
		var cErr error
		alreadyCredited, cErr = creditedBatch(uniqueHashes)
		if cErr != nil {
			return nil, minStart, cErr
		}
	}

	type verifiedTx struct {
		hash   string
		sender string
		amt    int64
		blk    uint64
	}
	safeWatermark := to
	var verified []verifiedTx
	for _, hl := range uniqueHashes {
		if alreadyCredited[hl] {
			continue
		}
		v := verifyDirectTransferTx(ctx, rpcs, hl, payTo)
		if v.retryable || !v.final {
			if v.blockNumber > minStart {
				safeWatermark = min(safeWatermark, v.blockNumber-1)
			} else {
				safeWatermark = minStart
			}
			continue
		}
		if v.err != nil {
			continue
		}
		verified = append(verified, verifiedTx{hash: hl, sender: v.fromLower, amt: v.amountCredits, blk: v.blockNumber})
	}
	if len(verified) == 0 {
		return nil, safeWatermark, nil
	}

	// Pass 1: Match EIP-712 verified wallet-mode intents FIRST (prevents any address tag from
	// ever claiming a wallet-intent user's transfer on amount mismatch).
	usedTx := make(map[string]bool, len(verified))
	usedIntent := make(map[string]bool, len(intents))
	var matches []directTransferMatch
	for _, d := range intents {
		if d.Mode != "wallet" || d.SenderAddress == "" {
			continue
		}
		for _, tx := range verified {
			if usedTx[tx.hash] || tx.blk <= d.FromBlock {
				continue
			}
			if strings.EqualFold(tx.sender, d.SenderAddress) {
				usedTx[tx.hash] = true
				usedIntent[d.ID] = true
				matches = append(matches, directTransferMatch{
					Intent: d, TxHash: tx.hash, FromLower: tx.sender, AmountCredits: tx.amt, BlockNumber: tx.blk,
				})
				break
			}
		}
	}
	// Pass 2: Match address-mode intents strictly on non-whole-cent unique micro-USDC tags.
	for _, d := range intents {
		if d.Mode != "address" || usedIntent[d.ID] || d.UniqueCredits%10_000 == 0 {
			continue
		}
		for _, tx := range verified {
			if usedTx[tx.hash] || tx.blk <= d.FromBlock || tx.amt%10_000 == 0 {
				continue
			}
			if tx.amt == d.UniqueCredits {
				usedTx[tx.hash] = true
				usedIntent[d.ID] = true
				matches = append(matches, directTransferMatch{
					Intent: d, TxHash: tx.hash, FromLower: tx.sender, AmountCredits: tx.amt, BlockNumber: tx.blk,
				})
				break
			}
		}
	}
	return matches, safeWatermark, nil
}
