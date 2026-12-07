package payout

import (
	"encoding/hex"
	"math/big"
	"strings"
)

const (
	// AuthorizationUsedEventTopic is the EIP-3009 AuthorizationUsed(address,bytes32) topic.
	AuthorizationUsedEventTopic = "0x98de503528ee59b575ef0c0a2576a82497bfc029a5685b209e9ec333479b10a5"
	// TransferEventTopicHex is the ERC-20 Transfer(address,address,uint256) topic.
	TransferEventTopicHex = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
)

// ParseUSDCTransferReceipt extracts a single-sender confirmed Base USDC ERC-20
// Transfer to payTo from receipt, rejecting EIP-3009 AuthorizationUsed receipts,
// overflow, and multi-sender ambiguity. Single canonical Transfer-log parser (ADR-002).
func ParseUSDCTransferReceipt(receipt *Receipt, payTo string) (fromLower string, amountCredits int64, ok bool) {
	if receipt == nil || receipt.Status != 1 {
		return "", 0, false
	}
	payToBytes, err := AddressBytes(payTo)
	if err != nil {
		return "", 0, false
	}
	usdc := strings.ToLower(USDCContractAddressBase)
	wantToTopic := "0x" + strings.Repeat("0", 24) + hex.EncodeToString(payToBytes[:])
	for _, l := range receipt.Logs {
		if !strings.EqualFold(l.Address, usdc) || len(l.Topics) == 0 {
			continue
		}
		if strings.EqualFold(l.Topics[0], AuthorizationUsedEventTopic) {
			return "", 0, false
		}
	}
	var total int64
	for _, l := range receipt.Logs {
		if !strings.EqualFold(l.Address, usdc) || len(l.Topics) != 3 {
			continue
		}
		if !strings.EqualFold(l.Topics[0], TransferEventTopicHex) || !strings.EqualFold(l.Topics[2], wantToTopic) {
			continue
		}
		t := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(l.Topics[1])), "0x")
		if len(t) != 64 || len(l.Data) != 32 {
			continue
		}
		sender := "0x" + t[24:]
		val := new(big.Int).SetBytes(l.Data)
		if val.Sign() <= 0 {
			continue
		}
		if !val.IsInt64() {
			return "", 0, false
		}
		if fromLower == "" {
			fromLower = sender
		} else if fromLower != sender {
			return "", 0, false
		}
		amt := val.Int64()
		if total > (1<<62)-amt {
			return "", 0, false
		}
		total += amt
	}
	if total <= 0 || fromLower == "" {
		return "", 0, false
	}
	return fromLower, total, true
}
