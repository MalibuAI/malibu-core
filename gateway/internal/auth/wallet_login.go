package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	dcrecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

const (
	WalletAuthChainEVM    = "evm"
	WalletAuthChainSolana = "solana"

	WalletAuthDomain       = "malibu.tech"
	WalletAuthURI          = "https://malibu.tech"
	WalletAuthChainID      = 8453
	WalletAuthChallengeTTL = 5 * time.Minute

	walletAuthChallengeNonceBytes = 16
	base58Alphabet                = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
)

var (
	base58Indexes = buildBase58IndexTable()
	bigZero       = big.NewInt(0)
	bigBase58     = big.NewInt(58)
)

func buildBase58IndexTable() [256]int8 {
	var table [256]int8
	for i := range table {
		table[i] = -1
	}
	for i := 0; i < len(base58Alphabet); i++ {
		table[base58Alphabet[i]] = int8(i)
	}
	return table
}

// NormalizeWalletAuthChain validates and canonicalizes a wallet authentication chain identifier.
func NormalizeWalletAuthChain(chain string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(chain)) {
	case WalletAuthChainEVM:
		return WalletAuthChainEVM, nil
	case WalletAuthChainSolana:
		return WalletAuthChainSolana, nil
	default:
		return "", fmt.Errorf("unsupported wallet chain %q", chain)
	}
}

// CanonicalizeWalletAddress validates and returns the canonical representation of a wallet address.
// For EVM chains it returns the EIP-55 checksummed 0x-prefixed address and rejects corrupted mixed-case
// checksums and the zero address. For Solana it validates exact 32-byte canonical Base58 and rejects
// the all-zero address.
func CanonicalizeWalletAddress(chain, raw string) (string, error) {
	canonicalChain, err := NormalizeWalletAuthChain(chain)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("wallet address is required")
	}

	switch canonicalChain {
	case WalletAuthChainEVM:
		return canonicalizeEVMAddress(trimmed)
	case WalletAuthChainSolana:
		return canonicalizeSolanaAddress(trimmed)
	default:
		return "", fmt.Errorf("unsupported wallet chain %q", canonicalChain)
	}
}

// DecodeWalletAddressBytes validates canonical or valid raw addresses and returns their fixed-length key bytes.
func DecodeWalletAddressBytes(chain, raw string) (canonical string, keyBytes []byte, err error) {
	canonicalChain, err := NormalizeWalletAuthChain(chain)
	if err != nil {
		return "", nil, err
	}
	canonical, err = CanonicalizeWalletAddress(canonicalChain, raw)
	if err != nil {
		return "", nil, err
	}
	switch canonicalChain {
	case WalletAuthChainEVM:
		b, decErr := hex.DecodeString(canonical[2:])
		if decErr != nil {
			return "", nil, decErr
		}
		return canonical, b, nil
	case WalletAuthChainSolana:
		b, decErr := decodeBase58(canonical)
		if decErr != nil {
			return "", nil, decErr
		}
		return canonical, b, nil
	default:
		return "", nil, fmt.Errorf("unsupported wallet chain %q", canonicalChain)
	}
}

func canonicalizeEVMAddress(trimmed string) (string, error) {
	if len(trimmed) != 42 || (!strings.HasPrefix(trimmed, "0x") && !strings.HasPrefix(trimmed, "0X")) {
		return "", errors.New("invalid EVM address format")
	}
	hexPart := trimmed[2:]
	addrBytes, err := hex.DecodeString(hexPart)
	if err != nil || len(addrBytes) != 20 {
		return "", errors.New("invalid EVM address hex")
	}
	if isAllZeroBytes(addrBytes) {
		return "", errors.New("zero EVM address is not permitted")
	}
	checksummed := checksumEVMAddress(addrBytes)
	hasLower := false
	hasUpper := false
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if c >= 'a' && c <= 'f' {
			hasLower = true
		} else if c >= 'A' && c <= 'F' {
			hasUpper = true
		}
	}
	if hasLower && hasUpper && hexPart != checksummed[2:] {
		return "", errors.New("invalid EIP-55 address checksum")
	}
	return checksummed, nil
}

func checksumEVMAddress(addrBytes []byte) string {
	lowerHex := hex.EncodeToString(addrBytes)
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(lowerHex))
	hashBytes := h.Sum(nil)

	var out strings.Builder
	out.Grow(42)
	out.WriteString("0x")
	for i := 0; i < len(lowerHex); i++ {
		c := lowerHex[i]
		if c >= '0' && c <= '9' {
			out.WriteByte(c)
			continue
		}
		nibble := hashBytes[i/2]
		if i%2 == 0 {
			nibble >>= 4
		} else {
			nibble &= 0x0f
		}
		if nibble >= 8 {
			out.WriteByte(c - 'a' + 'A')
		} else {
			out.WriteByte(c)
		}
	}
	return out.String()
}

func canonicalizeSolanaAddress(trimmed string) (string, error) {
	rawBytes, err := decodeBase58(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid Solana address: %w", err)
	}
	if len(rawBytes) != ed25519.PublicKeySize {
		return "", fmt.Errorf("invalid Solana address byte length %d", len(rawBytes))
	}
	if isAllZeroBytes(rawBytes) {
		return "", errors.New("zero Solana address is not permitted")
	}
	reencoded := encodeBase58(rawBytes)
	if reencoded != trimmed {
		return "", errors.New("non-canonical Solana Base58 address")
	}
	return reencoded, nil
}

func isAllZeroBytes(b []byte) bool {
	var acc byte
	for _, v := range b {
		acc |= v
	}
	return acc == 0
}

func decodeBase58(input string) ([]byte, error) {
	if input == "" {
		return nil, errors.New("empty base58 string")
	}
	num := new(big.Int)
	for i := 0; i < len(input); i++ {
		ch := input[i]
		idx := base58Indexes[ch]
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", ch)
		}
		num.Mul(num, bigBase58)
		num.Add(num, big.NewInt(int64(idx)))
	}
	decoded := num.Bytes()
	leadingZeros := 0
	for leadingZeros < len(input) && input[leadingZeros] == '1' {
		leadingZeros++
	}
	out := make([]byte, leadingZeros+len(decoded))
	copy(out[leadingZeros:], decoded)
	return out, nil
}

func encodeBase58(input []byte) string {
	if len(input) == 0 {
		return ""
	}
	num := new(big.Int).SetBytes(input)
	mod := new(big.Int)
	var chars []byte
	for num.Cmp(bigZero) > 0 {
		num.DivMod(num, bigBase58, mod)
		chars = append(chars, base58Alphabet[mod.Int64()])
	}
	for _, b := range input {
		if b != 0 {
			break
		}
		chars = append(chars, '1')
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

// NewWalletAuthChallengeNonce returns a 32-character lowercase alphanumeric hex nonce compatible with EIP-4361.
func NewWalletAuthChallengeNonce() (string, error) {
	buf := make([]byte, walletAuthChallengeNonceBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// FormatWalletAuthMessage constructs the deterministic domain-bound sign-in statement for Solana SIWS or EVM SIWE.
func FormatWalletAuthMessage(chain, address, domain, uri, nonce string, issuedAt, expiresAt time.Time) (string, error) {
	canonicalChain, err := NormalizeWalletAuthChain(chain)
	if err != nil {
		return "", err
	}
	canonicalAddress, err := CanonicalizeWalletAddress(canonicalChain, address)
	if err != nil {
		return "", err
	}
	domain = strings.TrimSpace(domain)
	if domain == "" || strings.ContainsAny(domain, "\r\n") {
		return "", errors.New("valid single-line domain is required")
	}
	uri = strings.TrimSpace(uri)
	if uri == "" || strings.ContainsAny(uri, "\r\n") {
		return "", errors.New("valid single-line uri is required")
	}
	nonce = strings.TrimSpace(nonce)
	if len(nonce) < 8 || !isASCIIAlphaNum(nonce) {
		return "", errors.New("nonce must be alphanumeric and at least 8 characters")
	}
	if issuedAt.IsZero() || !expiresAt.After(issuedAt) {
		return "", errors.New("valid issued_at and expires_at are required")
	}

	issuedStr := issuedAt.UTC().Format(time.RFC3339)
	expiresStr := expiresAt.UTC().Format(time.RFC3339)
	statement := "Sign in to Malibu Network (wallet-only access grants affiliate tools and paid Base USDC inference; free daily tokens require GitHub OAuth)."

	switch canonicalChain {
	case WalletAuthChainEVM:
		return fmt.Sprintf(
			"%s wants you to sign in with your Ethereum account:\n%s\n\n%s\n\nURI: %s\nVersion: 1\nChain ID: %d\nNonce: %s\nIssued At: %s\nExpiration Time: %s",
			domain,
			canonicalAddress,
			statement,
			uri,
			WalletAuthChainID,
			nonce,
			issuedStr,
			expiresStr,
		), nil
	case WalletAuthChainSolana:
		return fmt.Sprintf(
			"%s wants you to sign in with your Solana account:\n%s\n\n%s\n\nURI: %s\nVersion: 1\nNonce: %s\nIssued At: %s\nExpiration Time: %s",
			domain,
			canonicalAddress,
			statement,
			uri,
			nonce,
			issuedStr,
			expiresStr,
		), nil
	default:
		return "", fmt.Errorf("unsupported wallet chain %q", canonicalChain)
	}
}

func isASCIIAlphaNum(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

// VerifyWalletAuthSignature verifies a Phantom Solana Ed25519 signMessage signature or an EVM
// EIP-191 personal_sign secp256k1 signature against canonicalAddress and the exact challenge message.
func VerifyWalletAuthSignature(chain, address, message, signature string) error {
	canonicalChain, expectedBytes, err := decodeNormalizedChainAndAddress(chain, address)
	if err != nil {
		return err
	}
	if message == "" {
		return errors.New("challenge message is required")
	}
	trimmedSig := strings.TrimSpace(signature)
	if trimmedSig == "" {
		return errors.New("wallet signature is required")
	}

	switch canonicalChain {
	case WalletAuthChainSolana:
		return verifySolanaWalletSignature(expectedBytes, message, trimmedSig)
	case WalletAuthChainEVM:
		return verifyEVMWalletSignature(expectedBytes, message, trimmedSig)
	default:
		return fmt.Errorf("unsupported wallet chain %q", canonicalChain)
	}
}

func decodeNormalizedChainAndAddress(chain, address string) (string, []byte, error) {
	canonicalChain, err := NormalizeWalletAuthChain(chain)
	if err != nil {
		return "", nil, err
	}
	_, addrBytes, err := DecodeWalletAddressBytes(canonicalChain, address)
	if err != nil {
		return "", nil, err
	}
	return canonicalChain, addrBytes, nil
}

func verifySolanaWalletSignature(pubKeyBytes []byte, message, signature string) error {
	sigBytes, err := decodeSolanaSignatureBytes(signature)
	if err != nil {
		return err
	}
	if len(pubKeyBytes) != ed25519.PublicKeySize || len(sigBytes) != ed25519.SignatureSize {
		return errors.New("invalid Solana key or signature length")
	}
	if !ed25519.Verify(ed25519.PublicKey(pubKeyBytes), []byte(message), sigBytes) {
		return errors.New("Solana signature verification failed")
	}
	return nil
}

func decodeSolanaSignatureBytes(signature string) ([]byte, error) {
	// Check canonical Base58 before Base64 so valid 86-char Base58 signatures
	// (which also satisfy lenient 86-char unpadded Base64) are decoded losslessly.
	if b, err := decodeBase58(signature); err == nil && len(b) == ed25519.SignatureSize && encodeBase58(b) == signature {
		return b, nil
	}
	if strings.HasPrefix(signature, "0x") || strings.HasPrefix(signature, "0X") {
		rawHex := signature[2:]
		if len(rawHex) == ed25519.SignatureSize*2 {
			if b, err := hex.DecodeString(rawHex); err == nil && len(b) == ed25519.SignatureSize {
				return b, nil
			}
		}
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding.Strict(),
		base64.RawStdEncoding.Strict(),
		base64.URLEncoding.Strict(),
		base64.RawURLEncoding.Strict(),
	} {
		if b, err := enc.DecodeString(signature); err == nil && len(b) == ed25519.SignatureSize {
			return b, nil
		}
	}
	return nil, errors.New("invalid Solana signature encoding")
}

func verifyEVMWalletSignature(expectedAddrBytes []byte, message, signature string) error {
	rawHex := signature
	switch {
	case strings.HasPrefix(signature, "0x"):
		rawHex = signature[2:]
	case strings.HasPrefix(signature, "0X"):
		rawHex = signature[2:]
	}
	sigBytes, err := hex.DecodeString(rawHex)
	if err != nil || len(sigBytes) != 65 {
		return errors.New("invalid EVM signature encoding")
	}
	if isAllZeroBytes(sigBytes[:32]) || isAllZeroBytes(sigBytes[32:64]) {
		return errors.New("invalid EVM signature scalar")
	}

	v := sigBytes[64]
	switch v {
	case 0, 1:
		v += 27
	case 27, 28:
	default:
		return fmt.Errorf("unsupported EVM recovery id %d", v)
	}

	// dcrec RecoverCompact expects [header(27|28), R(32), S(32)].
	compact := make([]byte, 65)
	compact[0] = v
	copy(compact[1:65], sigBytes[:64])

	digest := ethereumPersonalSignDigest(message)
	pubKey, _, err := dcrecdsa.RecoverCompact(compact, digest)
	if err != nil {
		return fmt.Errorf("EVM signature recovery failed: %w", err)
	}
	uncompressed := pubKey.SerializeUncompressed()
	if len(uncompressed) != 65 {
		return errors.New("unexpected recovered secp256k1 public key length")
	}
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(uncompressed[1:])
	recoveredAddr := h.Sum(nil)[12:32]

	if subtle.ConstantTimeCompare(recoveredAddr, expectedAddrBytes) != 1 {
		return errors.New("EVM signature address mismatch")
	}
	return nil
}

func ethereumPersonalSignDigest(message string) []byte {
	prefix := "\x19Ethereum Signed Message:\n" + strconv.Itoa(len(message))
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(prefix))
	_, _ = h.Write([]byte(message))
	return h.Sum(nil)
}

// ComputeEIP55Address formats an arbitrary 20-byte EVM address into canonical EIP-55 form.
// Exported for callers constructing deterministic test vectors or checking checksums.
func ComputeEIP55Address(addrBytes []byte) (string, error) {
	if len(addrBytes) != 20 {
		return "", errors.New("EVM address must be 20 bytes")
	}
	if isAllZeroBytes(addrBytes) {
		return "", errors.New("zero EVM address is not permitted")
	}
	return checksumEVMAddress(addrBytes), nil
}

// EncodeSolanaBase58 encodes 32-byte Ed25519 public key bytes into canonical Solana Base58 form.
func EncodeSolanaBase58(pubKey []byte) (string, error) {
	if len(pubKey) != ed25519.PublicKeySize {
		return "", errors.New("Solana public key must be 32 bytes")
	}
	if isAllZeroBytes(pubKey) {
		return "", errors.New("zero Solana public key is not permitted")
	}
	return encodeBase58(pubKey), nil
}
