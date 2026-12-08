package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	dcrecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

func testEVMSignMessage(t *testing.T, privKey *secp256k1.PrivateKey, message string) (address, sigHex string) {
	t.Helper()
	uncompressed := privKey.PubKey().SerializeUncompressed()
	addrHash := sha3.NewLegacyKeccak256()
	_, _ = addrHash.Write(uncompressed[1:])
	addrBytes := addrHash.Sum(nil)[12:32]

	var err error
	address, err = ComputeEIP55Address(addrBytes)
	if err != nil {
		t.Fatalf("ComputeEIP55Address: %v", err)
	}

	digest := ethereumPersonalSignDigest(message)
	compact := dcrecdsa.SignCompact(privKey, digest, false)
	if len(compact) != 65 {
		t.Fatalf("expected 65-byte compact sig, got %d", len(compact))
	}
	rsv := make([]byte, 65)
	copy(rsv[:64], compact[1:65])
	rsv[64] = compact[0]
	return address, "0x" + hex.EncodeToString(rsv)
}

func TestCanonicalizeWalletAddress(t *testing.T) {
	// EIP-55 canonical test vectors
	validChecksum := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	got, err := CanonicalizeWalletAddress("evm", strings.ToLower(validChecksum))
	if err != nil {
		t.Fatalf("lowercase EVM address rejected: %v", err)
	}
	if got != validChecksum {
		t.Fatalf("canonical EVM checksum = %q, want %q", got, validChecksum)
	}

	gotUpper, err := CanonicalizeWalletAddress("EVM", "0X"+strings.ToUpper(validChecksum[2:]))
	if err != nil {
		t.Fatalf("uppercase EVM address rejected: %v", err)
	}
	if gotUpper != validChecksum {
		t.Fatalf("uppercase EVM checksum = %q, want %q", gotUpper, validChecksum)
	}

	// Bad mixed-case checksum must fail closed
	badChecksum := "0x5aaeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	if _, err := CanonicalizeWalletAddress("evm", badChecksum); err == nil {
		t.Fatalf("expected corrupted mixed-case EIP-55 address to fail")
	}
	// Zero address must fail closed
	if _, err := CanonicalizeWalletAddress("evm", "0x0000000000000000000000000000000000000000"); err == nil {
		t.Fatalf("expected zero EVM address to fail")
	}

	// Valid Solana pubkey (including leading zero byte '1')
	var solBytes [32]byte
	solBytes[0] = 0
	solBytes[31] = 42
	solAddr, err := EncodeSolanaBase58(solBytes[:])
	if err != nil {
		t.Fatalf("EncodeSolanaBase58: %v", err)
	}
	gotSol, err := CanonicalizeWalletAddress("solana", solAddr)
	if err != nil {
		t.Fatalf("CanonicalizeWalletAddress(solana): %v", err)
	}
	if gotSol != solAddr {
		t.Fatalf("solana canonical = %q, want %q", gotSol, solAddr)
	}
	// Solana all-zero 1111... must fail
	var zeroSol [32]byte
	zeroSolStr := encodeBase58(zeroSol[:])
	if _, err := CanonicalizeWalletAddress("solana", zeroSolStr); err == nil {
		t.Fatalf("expected zero Solana address to fail")
	}
	// Solana too short / wrong length must fail
	if _, err := CanonicalizeWalletAddress("solana", "9xQeWvG816bUx9EP"); err == nil {
		t.Fatalf("expected short Solana address to fail")
	}
}

func TestWalletAuthMessageAndVerifySolanaAndEVM(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	expires := now.Add(WalletAuthChallengeTTL)
	nonce, err := NewWalletAuthChallengeNonce()
	if err != nil {
		t.Fatalf("NewWalletAuthChallengeNonce: %v", err)
	}
	if len(nonce) != 32 || !isASCIIAlphaNum(nonce) {
		t.Fatalf("unexpected nonce format: %q", nonce)
	}

	// --- Solana SIWS ---
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	solAddr, err := EncodeSolanaBase58(pub)
	if err != nil {
		t.Fatalf("EncodeSolanaBase58: %v", err)
	}
	solMsg, err := FormatWalletAuthMessage(WalletAuthChainSolana, solAddr, WalletAuthDomain, WalletAuthURI, nonce, now, expires)
	if err != nil {
		t.Fatalf("FormatWalletAuthMessage(solana): %v", err)
	}
	if !strings.Contains(solMsg, WalletAuthDomain+" wants you to sign in with your Solana account:") {
		t.Fatalf("missing Solana header in message:\n%s", solMsg)
	}
	solSig := ed25519.Sign(priv, []byte(solMsg))

	for name, encSig := range map[string]string{
		"base64": base64.StdEncoding.EncodeToString(solSig),
		"base58": encodeBase58(solSig),
		"hex":    "0x" + hex.EncodeToString(solSig),
	} {
		if err := VerifyWalletAuthSignature(WalletAuthChainSolana, solAddr, solMsg, encSig); err != nil {
			t.Fatalf("VerifyWalletAuthSignature(solana, %s): %v", name, err)
		}
	}
	if err := VerifyWalletAuthSignature(WalletAuthChainSolana, solAddr, solMsg+"x", base64.StdEncoding.EncodeToString(solSig)); err == nil {
		t.Fatalf("expected tampered Solana message to fail")
	}
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	otherSolAddr, _ := EncodeSolanaBase58(otherPub)
	if err := VerifyWalletAuthSignature(WalletAuthChainSolana, otherSolAddr, solMsg, base64.StdEncoding.EncodeToString(solSig)); err == nil {
		t.Fatalf("expected wrong Solana signer to fail")
	}

	// --- EVM SIWE ---
	evmPriv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("secp256k1.GeneratePrivateKey: %v", err)
	}
	tmpAddr, _ := testEVMSignMessage(t, evmPriv, "probe")
	evmMsg, err := FormatWalletAuthMessage(WalletAuthChainEVM, tmpAddr, WalletAuthDomain, WalletAuthURI, nonce, now, expires)
	if err != nil {
		t.Fatalf("FormatWalletAuthMessage(evm): %v", err)
	}
	if !strings.Contains(evmMsg, "Chain ID: 8453") {
		t.Fatalf("expected Base Chain ID 8453 in EVM SIWE message:\n%s", evmMsg)
	}
	evmAddr, evmSigHex := testEVMSignMessage(t, evmPriv, evmMsg)
	if err := VerifyWalletAuthSignature(WalletAuthChainEVM, evmAddr, evmMsg, evmSigHex); err != nil {
		t.Fatalf("VerifyWalletAuthSignature(evm v=27/28): %v", err)
	}
	// Also test Ledger-style v = 0/1 normalization and lowercase address input.
	rawSig, _ := hex.DecodeString(evmSigHex[2:])
	rawSig[64] -= 27
	ledgerSig := "0x" + hex.EncodeToString(rawSig)
	if err := VerifyWalletAuthSignature(WalletAuthChainEVM, strings.ToLower(evmAddr), evmMsg, ledgerSig); err != nil {
		t.Fatalf("VerifyWalletAuthSignature(evm v=0/1): %v", err)
	}
	// Tampered message & wrong signer must fail closed.
	if err := VerifyWalletAuthSignature(WalletAuthChainEVM, evmAddr, evmMsg+" ", evmSigHex); err == nil {
		t.Fatalf("expected tampered EVM message to fail")
	}
	otherEVMPriv, _ := secp256k1.GeneratePrivateKey()
	otherEVMAddr, _ := testEVMSignMessage(t, otherEVMPriv, evmMsg)
	if err := VerifyWalletAuthSignature(WalletAuthChainEVM, otherEVMAddr, evmMsg, evmSigHex); err == nil {
		t.Fatalf("expected wrong EVM signer to fail")
	}
	// Double "0x0X" prefix must fail closed.
	if err := VerifyWalletAuthSignature(WalletAuthChainEVM, evmAddr, evmMsg, "0x"+evmSigHex); err == nil {
		t.Fatalf("expected double 0x prefix to fail")
	}
	// CR/LF injection in domain/uri must fail closed.
	if _, err := FormatWalletAuthMessage(WalletAuthChainSolana, solAddr, "malibu.tech\nevil", WalletAuthURI, nonce, now, expires); err == nil {
		t.Fatalf("expected newline in domain to fail")
	}
	// Verify leading-zero-byte 86-char Base58 Solana signatures decode via Base58 without Base64 shadowing.
	sig86 := make([]byte, 64)
	sig86[0] = 0
	sig86[1] = 0
	sig86[63] = 7
	b58 := encodeBase58(sig86)
	decoded, decErr := decodeSolanaSignatureBytes(b58)
	if decErr != nil || len(decoded) != 64 || decoded[0] != 0 || decoded[63] != 7 {
		t.Fatalf("86-char Base58 signature decode failed: b58=%q len=%d err=%v", b58, len(b58), decErr)
	}
}

// FuzzGoldenBuyerAuthWalletLogin fuzzes buyer-auth wallet canonicalization and
// signature verification boundaries so malformed EVM/Solana inputs never panic.
func FuzzGoldenBuyerAuthWalletLogin(f *testing.F) {
	f.Add("evm", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "msg", "0x00")
	f.Add("solana", "11111111111111111111111111111111", "msg", "bad")
	f.Add("bitcoin", "", "", "")
	f.Fuzz(func(t *testing.T, chain, addr, msg, sig string) {
		canonical, err := CanonicalizeWalletAddress(chain, addr)
		if err == nil && canonical == "" {
			t.Fatalf("CanonicalizeWalletAddress returned empty canonical string without error")
		}
		_ = VerifyWalletAuthSignature(chain, addr, msg, sig)
	})
}
