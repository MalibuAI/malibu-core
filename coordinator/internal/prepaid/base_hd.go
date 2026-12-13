package prepaid

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/payout"
	"golang.org/x/crypto/sha3"
)

var (
	// ErrBaseXPrvForbidden is returned when a private extended key is supplied where only watch-only xpub is allowed.
	ErrBaseXPrvForbidden = ErrTronXPrvForbidden
	// ErrBaseHardenedChild is returned when a hardened child index (>= 2^31) is requested from an xpub.
	ErrBaseHardenedChild = ErrTronHardenedChild
)

// BaseHDKey is a watch-only BIP-32 extended public key capable of deriving
// non-hardened child secp256k1 public keys and Base/EVM 0x... deposit
// addresses without ever holding private key material.
type BaseHDKey struct {
	hd *TronHDKey
}

// ParseBaseXPub parses and validates a watch-only BIP-32 mainnet xpub.
// Private extended keys (xprv, yprv, zprv, tprv) are loudly rejected.
func ParseBaseXPub(xpub string) (*BaseHDKey, error) {
	hd, err := ParseTronXPub(xpub)
	if err != nil {
		return nil, err
	}
	return &BaseHDKey{hd: hd}, nil
}

// DeriveChild performs standard BIP-32 non-hardened public child derivation
// CKDpub((K_par, c_par), index) for 0 <= index < 2^31.
func (k *BaseHDKey) DeriveChild(index uint32) (*BaseHDKey, error) {
	if k == nil || k.hd == nil {
		return nil, errors.New("base hd: nil key")
	}
	child, err := k.hd.DeriveChild(index)
	if err != nil {
		return nil, err
	}
	return &BaseHDKey{hd: child}, nil
}

// EVMAddress returns the EIP-55 checksummed and lowercase 0x... EVM address
// for this key's secp256k1 public key.
func (k *BaseHDKey) EVMAddress() (eip55Address, lowerAddress string, err error) {
	if k == nil || k.hd == nil || k.hd.pubKey == nil {
		return "", "", errors.New("base hd: nil key")
	}
	uncompressed := k.hd.pubKey.SerializeUncompressed() // 65 bytes: 0x04 || X(32) || Y(32)
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(uncompressed[1:]) // 64 bytes: X || Y
	digest := h.Sum(nil)

	rawLower := "0x" + hex.EncodeToString(digest[12:32])
	canon, err := payout.ParseAndCanonicalizeEIP55(rawLower)
	if err != nil {
		return "", "", err
	}
	return canon, strings.ToLower(canon), nil
}

// DeriveAddress derives the non-hardened child at index and returns its
// EIP-55 checksummed and lowercase 0x... Base deposit address.
func (k *BaseHDKey) DeriveAddress(index uint32) (eip55Address, lowerAddress string, err error) {
	child, err := k.DeriveChild(index)
	if err != nil {
		return "", "", err
	}
	return child.EVMAddress()
}

// SameKeyMaterial reports whether k and tronKey derive from the same secp256k1
// public key and BIP-32 chain code regardless of header metadata differences.
func (k *BaseHDKey) SameKeyMaterial(tronKey *TronHDKey) bool {
	if k == nil || k.hd == nil || k.hd.pubKey == nil || tronKey == nil || tronKey.pubKey == nil {
		return false
	}
	return k.hd.chainCode == tronKey.chainCode &&
		bytes.Equal(k.hd.pubKey.SerializeCompressed(), tronKey.pubKey.SerializeCompressed())
}
