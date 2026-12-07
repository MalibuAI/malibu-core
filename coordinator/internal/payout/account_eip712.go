package payout

import (
	"fmt"
	"strings"
)

var (
	accountDomainNameHash   = keccak256OfString("malibu-payout")
	accountWalletBindType   = keccak256OfString("AccountPayoutWalletBinding(string accountId,address address,string chain,bytes32 nonce,uint64 tsUtc)")
	walletDepositIntentType = keccak256OfString("WalletDepositIntent(string accountId,address sender,address payTo,uint256 amountUnits,uint64 tsUtc)")
	directDepositClaimType  = keccak256OfString("DirectDepositClaim(string accountId,bytes32 txHash,uint64 tsUtc)")
)

// AccountWalletEIP712Inputs is the typed-data payload for binding a Base payout
// wallet to a Malibu Console account (#2709 / #2710).
type AccountWalletEIP712Inputs struct {
	AccountID         string
	CanonicalAddr     string
	Chain             string // "base-mainnet"
	Nonce32           [32]byte
	TsUtc             uint64
	VerifyingContract string
}

// VerifyAccountWalletEIP712 verifies an EIP-712 AccountPayoutWalletBinding
// signature on Base (chainId 8453) and confirms recovered signer == CanonicalAddr.
func VerifyAccountWalletEIP712(inputs AccountWalletEIP712Inputs, signatureHex string) ([32]byte, error) {
	sig, err := decodeSignatureHex(signatureHex)
	if err != nil {
		return [32]byte{}, err
	}
	domainSeparator, err := accountDomainSeparator(inputs.VerifyingContract)
	if err != nil {
		return [32]byte{}, err
	}
	accountHash := keccak256OfString(inputs.AccountID)
	chainHash := keccak256OfString(inputs.Chain)
	addrBytes, err := AddressBytes(inputs.CanonicalAddr)
	if err != nil {
		return [32]byte{}, fmt.Errorf("address: %w", err)
	}
	addrBuf := leftPadAddress(addrBytes)
	tsBuf := uint256BE(inputs.TsUtc)
	structHash := keccak256(
		accountWalletBindType[:],
		accountHash[:],
		addrBuf[:],
		chainHash[:],
		inputs.Nonce32[:],
		tsBuf[:],
	)
	digest := keccak256([]byte{0x19, 0x01}, domainSeparator[:], structHash[:])
	return verifyRecoveredMatch(digest, sig, inputs.CanonicalAddr)
}

// WalletDepositIntentEIP712Inputs proves control of the sending Base wallet
// before opening a wallet-mode direct USDC deposit intent (SPEC-053).
type WalletDepositIntentEIP712Inputs struct {
	AccountID         string
	SenderAddr        string
	PayToAddr         string
	AmountUnits       uint64
	TsUtc             uint64
	VerifyingContract string
}

// VerifyWalletDepositIntentEIP712 verifies an EIP-712 WalletDepositIntent
// signature on Base (chainId 8453) and confirms recovered signer == SenderAddr.
func VerifyWalletDepositIntentEIP712(inputs WalletDepositIntentEIP712Inputs, signatureHex string) ([32]byte, error) {
	sig, err := decodeSignatureHex(signatureHex)
	if err != nil {
		return [32]byte{}, err
	}
	domainSeparator, err := accountDomainSeparator(inputs.VerifyingContract)
	if err != nil {
		return [32]byte{}, err
	}
	senderBytes, err := AddressBytes(inputs.SenderAddr)
	if err != nil {
		return [32]byte{}, fmt.Errorf("sender: %w", err)
	}
	payToBytes, err := AddressBytes(inputs.PayToAddr)
	if err != nil {
		return [32]byte{}, fmt.Errorf("payTo: %w", err)
	}
	accountHash := keccak256OfString(inputs.AccountID)
	senderBuf := leftPadAddress(senderBytes)
	payToBuf := leftPadAddress(payToBytes)
	amtBuf := uint256BE(inputs.AmountUnits)
	tsBuf := uint256BE(inputs.TsUtc)
	structHash := keccak256(
		walletDepositIntentType[:],
		accountHash[:],
		senderBuf[:],
		payToBuf[:],
		amtBuf[:],
		tsBuf[:],
	)
	digest := keccak256([]byte{0x19, 0x01}, domainSeparator[:], structHash[:])
	return verifyRecoveredMatch(digest, sig, inputs.SenderAddr)
}

// DirectDepositClaimEIP712Inputs proves control of the Transfer.From Base
// wallet when claiming a confirmed direct USDC transfer (SPEC-053).
type DirectDepositClaimEIP712Inputs struct {
	AccountID         string
	TxHash32          [32]byte
	TsUtc             uint64
	VerifyingContract string
}

// VerifyDirectDepositClaimEIP712 verifies an EIP-712 DirectDepositClaim
// signature on Base (chainId 8453) and confirms recovered signer == expectedSender.
func VerifyDirectDepositClaimEIP712(expectedSender string, inputs DirectDepositClaimEIP712Inputs, signatureHex string) ([32]byte, error) {
	sig, err := decodeSignatureHex(signatureHex)
	if err != nil {
		return [32]byte{}, err
	}
	domainSeparator, err := accountDomainSeparator(inputs.VerifyingContract)
	if err != nil {
		return [32]byte{}, err
	}
	accountHash := keccak256OfString(inputs.AccountID)
	tsBuf := uint256BE(inputs.TsUtc)
	structHash := keccak256(
		directDepositClaimType[:],
		accountHash[:],
		inputs.TxHash32[:],
		tsBuf[:],
	)
	digest := keccak256([]byte{0x19, 0x01}, domainSeparator[:], structHash[:])
	return verifyRecoveredMatch(digest, sig, expectedSender)
}

func accountDomainSeparator(verifyingContract string) ([32]byte, error) {
	verifyingBytes, err := AddressBytes(verifyingContract)
	if err != nil {
		return [32]byte{}, fmt.Errorf("verifyingContract: %w", err)
	}
	chainIDBuf := uint256BE(PayoutChainID)
	verifyingBuf := leftPadAddress(verifyingBytes)
	return keccak256(
		domainTypeHash[:],
		accountDomainNameHash[:],
		domainVersionHash[:],
		chainIDBuf[:],
		verifyingBuf[:],
	), nil
}

func verifyRecoveredMatch(digest [32]byte, sig []byte, expectedAddr string) ([32]byte, error) {
	recovered, err := ecrecover(digest[:], sig)
	if err != nil {
		return [32]byte{}, ErrSignatureMismatch
	}
	expectedLower, err := NormalizeAddress(expectedAddr)
	if err != nil {
		return [32]byte{}, err
	}
	if !strings.EqualFold(recovered, expectedLower) {
		return [32]byte{}, ErrSignatureMismatch
	}
	return digest, nil
}
