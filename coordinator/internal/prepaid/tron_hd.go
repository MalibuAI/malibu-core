package prepaid

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/sha3"
)

const (
	bip32XPubVersion uint32 = 0x0488B21E // xpub
	bip32XPrvVersion uint32 = 0x0488ADE4 // xprv
	bip32YPrvVersion uint32 = 0x049D7878 // yprv
	bip32ZPrvVersion uint32 = 0x04B2430C // zprv
	bip32TPrvVersion uint32 = 0x04358394 // tprv

	bip32HardenedStart uint32 = 0x80000000
	tronAddressPrefix  byte   = 0x41
)

var (
	// ErrTronXPrvForbidden is returned when a private extended key is supplied where only watch-only xpub is allowed.
	ErrTronXPrvForbidden = errors.New("tron hd: private extended keys (xprv) are forbidden; provide a watch-only xpub")
	// ErrTronHardenedChild is returned when a hardened child index (>= 2^31) is requested from an xpub.
	ErrTronHardenedChild = errors.New("tron hd: hardened child derivation is impossible from watch-only xpub")
)

// TronHDKey is a watch-only BIP-32 extended public key capable of deriving
// non-hardened child secp256k1 public keys and Tron T... deposit addresses
// without ever holding private key material.
type TronHDKey struct {
	pubKey    *secp256k1.PublicKey
	chainCode [32]byte
}

// ParseTronXPub parses and validates a watch-only BIP-32 mainnet xpub.
// Private extended keys (xprv, yprv, zprv, tprv) are loudly rejected.
func ParseTronXPub(xpub string) (*TronHDKey, error) {
	xpub = strings.TrimSpace(xpub)
	lower := strings.ToLower(xpub)
	if strings.HasPrefix(lower, "xprv") || strings.HasPrefix(lower, "yprv") ||
		strings.HasPrefix(lower, "zprv") || strings.HasPrefix(lower, "tprv") {
		return nil, ErrTronXPrvForbidden
	}
	raw, err := tronBase58CheckDecode(xpub)
	if err != nil {
		return nil, fmt.Errorf("tron hd: invalid xpub encoding: %w", err)
	}
	if len(raw) != 78 {
		return nil, fmt.Errorf("tron hd: expected 78-byte BIP-32 payload, got %d", len(raw))
	}
	ver := binary.BigEndian.Uint32(raw[0:4])
	switch ver {
	case bip32XPrvVersion, bip32YPrvVersion, bip32ZPrvVersion, bip32TPrvVersion:
		return nil, ErrTronXPrvForbidden
	case bip32XPubVersion:
	default:
		return nil, fmt.Errorf("tron hd: unsupported BIP-32 version 0x%08x", ver)
	}
	pubBytes := raw[45:78]
	if pubBytes[0] != 0x02 && pubBytes[0] != 0x03 {
		return nil, errors.New("tron hd: xpub payload does not contain a compressed secp256k1 public key")
	}
	pub, err := secp256k1.ParsePubKey(pubBytes)
	if err != nil {
		return nil, fmt.Errorf("tron hd: invalid secp256k1 public key: %w", err)
	}
	var cc [32]byte
	copy(cc[:], raw[13:45])
	return &TronHDKey{pubKey: pub, chainCode: cc}, nil
}

// DeriveChild performs standard BIP-32 non-hardened public child derivation
// CKDpub((K_par, c_par), index) for 0 <= index < 2^31.
func (k *TronHDKey) DeriveChild(index uint32) (*TronHDKey, error) {
	if k == nil || k.pubKey == nil {
		return nil, errors.New("tron hd: nil key")
	}
	if index >= bip32HardenedStart {
		return nil, ErrTronHardenedChild
	}
	var data [37]byte
	copy(data[0:33], k.pubKey.SerializeCompressed())
	binary.BigEndian.PutUint32(data[33:37], index)

	mac := hmac.New(sha512.New, k.chainCode[:])
	_, _ = mac.Write(data[:])
	ilir := mac.Sum(nil)
	il, ir := ilir[:32], ilir[32:]

	var ilScalar secp256k1.ModNScalar
	if overflow := ilScalar.SetByteSlice(il); overflow || ilScalar.IsZero() {
		return nil, fmt.Errorf("tron hd: invalid derived scalar at index %d", index)
	}

	var ilPoint, parPoint, childPoint secp256k1.JacobianPoint
	secp256k1.ScalarBaseMultNonConst(&ilScalar, &ilPoint)
	k.pubKey.AsJacobian(&parPoint)
	secp256k1.AddNonConst(&ilPoint, &parPoint, &childPoint)
	if childPoint.Z.IsZero() {
		return nil, fmt.Errorf("tron hd: derived point at infinity at index %d", index)
	}
	childPoint.ToAffine()
	childPub := secp256k1.NewPublicKey(&childPoint.X, &childPoint.Y)

	var childCC [32]byte
	copy(childCC[:], ir)
	return &TronHDKey{pubKey: childPub, chainCode: childCC}, nil
}

// TronAddress returns the Base58Check T... address and 42-char lowercase 41...
// hex address for this key's secp256k1 public key.
func (k *TronHDKey) TronAddress() (tronAddress, tronHexAddress string) {
	uncompressed := k.pubKey.SerializeUncompressed() // 65 bytes: 0x04 || X(32) || Y(32)
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(uncompressed[1:]) // 64 bytes: X || Y
	digest := h.Sum(nil)

	var raw21 [21]byte
	raw21[0] = tronAddressPrefix
	copy(raw21[1:], digest[12:32])

	return tronBase58CheckEncode(raw21[:]), hex.EncodeToString(raw21[:])
}

// DeriveAddress derives the non-hardened child at index and returns its
// Base58Check Tron T... address and 42-char lowercase 41... hex address.
func (k *TronHDKey) DeriveAddress(index uint32) (tronAddress, tronHexAddress string, err error) {
	child, err := k.DeriveChild(index)
	if err != nil {
		return "", "", err
	}
	addr, hexAddr := child.TronAddress()
	return addr, hexAddr, nil
}

// TronAddressToHex20 decodes a Base58Check Tron T... address to its 40-char
// lowercase 20-byte EVM-style hex address (without 0x or 41 prefix).
func TronAddressToHex20(base58Addr string) (string, error) {
	base58Addr = strings.TrimSpace(base58Addr)
	if !strings.HasPrefix(base58Addr, "T") {
		return "", fmt.Errorf("invalid Tron address %q: must start with T", base58Addr)
	}
	raw, err := tronBase58CheckDecode(base58Addr)
	if err != nil {
		return "", fmt.Errorf("invalid Tron address: %w", err)
	}
	if len(raw) != 21 || raw[0] != tronAddressPrefix {
		return "", errors.New("invalid Tron address: expected 21 bytes with 0x41 prefix")
	}
	return hex.EncodeToString(raw[1:]), nil
}

// TronHex20ToBase58 encodes a 40-char hex 20-byte address (or 42-char 41... hex)
// into a Base58Check Tron T... address.
func TronHex20ToBase58(hexAddr string) (string, error) {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hexAddr), "0x"))
	if len(s) == 42 && strings.HasPrefix(s, "41") {
		s = s[2:]
	}
	if len(s) != 40 {
		return "", fmt.Errorf("expected 40-char hex address, got %d", len(s))
	}
	addr20, err := hex.DecodeString(s)
	if err != nil {
		return "", err
	}
	var raw21 [21]byte
	raw21[0] = tronAddressPrefix
	copy(raw21[1:], addr20)
	return tronBase58CheckEncode(raw21[:]), nil
}

const tronBase58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func tronBase58CheckEncode(payload []byte) string {
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	full := make([]byte, len(payload)+4)
	copy(full, payload)
	copy(full[len(payload):], h2[:4])

	n := new(big.Int).SetBytes(full)
	radix := big.NewInt(58)
	mod := new(big.Int)
	var chars []byte
	for n.Sign() > 0 {
		n.QuoRem(n, radix, mod)
		chars = append(chars, tronBase58Alphabet[mod.Int64()])
	}
	for _, b := range full {
		if b != 0 {
			break
		}
		chars = append(chars, tronBase58Alphabet[0])
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

func tronBase58CheckDecode(s string) ([]byte, error) {
	if s == "" {
		return nil, errors.New("empty base58 string")
	}
	n := new(big.Int)
	radix := big.NewInt(58)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(tronBase58Alphabet, s[i])
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", s[i])
		}
		n.Mul(n, radix)
		n.Add(n, big.NewInt(int64(idx)))
	}
	leadingZeros := 0
	for leadingZeros < len(s) && s[leadingZeros] == '1' {
		leadingZeros++
	}
	decoded := n.Bytes()
	out := make([]byte, leadingZeros+len(decoded))
	copy(out[leadingZeros:], decoded)
	if len(out) < 5 {
		return nil, errors.New("decoded payload too short")
	}
	payload := out[:len(out)-4]
	checksum := out[len(out)-4:]
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	if !bytes.Equal(checksum, h2[:4]) {
		return nil, errors.New("checksum mismatch")
	}
	return payload, nil
}
