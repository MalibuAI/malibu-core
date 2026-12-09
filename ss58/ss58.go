package ss58

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/blake2b"
)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

var base58DecodeTable = func() [256]int8 {
	var table [256]int8
	for i := range table {
		table[i] = -1
	}
	for i := 0; i < len(base58Alphabet); i++ {
		table[base58Alphabet[i]] = int8(i)
	}
	return table
}()

// DecodeSS58 decodes a Substrate SS58 address, validates its Blake2b-512
// SS58PRE checksum, and returns its network prefix and 32-byte public key.
func DecodeSS58(addr string) (uint16, [32]byte, error) {
	var zero [32]byte
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return 0, zero, errors.New("empty SS58 address")
	}
	raw, err := decodeBase58(trimmed)
	if err != nil {
		return 0, zero, fmt.Errorf("decode SS58 base58: %w", err)
	}
	prefixLen, prefix, err := parseSS58Prefix(raw)
	if err != nil {
		return 0, zero, err
	}
	if len(raw) != prefixLen+32+2 {
		return 0, zero, fmt.Errorf("unexpected SS58 byte length %d for prefix len %d", len(raw), prefixLen)
	}
	expected := ss58Checksum(raw[:prefixLen+32])
	got := raw[prefixLen+32:]
	if expected[0] != got[0] || expected[1] != got[1] {
		return 0, zero, errors.New("invalid SS58 checksum")
	}
	var pub [32]byte
	copy(pub[:], raw[prefixLen:prefixLen+32])
	return prefix, pub, nil
}

// EncodeSS58 encodes a 32-byte public key into a valid SS58 address for the
// given Substrate network prefix.
func EncodeSS58(prefix uint16, pub [32]byte) (string, error) {
	if prefix >= 16384 {
		return "", fmt.Errorf("SS58 prefix %d out of range", prefix)
	}
	var buf []byte
	if prefix < 64 {
		buf = make([]byte, 0, 1+32+2)
		buf = append(buf, byte(prefix))
	} else {
		buf = make([]byte, 0, 2+32+2)
		first := byte(((prefix & 0b0000_0000_1111_1100) >> 2) | 0b0100_0000)
		second := byte((prefix >> 8) | ((prefix & 0b0000_0000_0000_0011) << 6))
		buf = append(buf, first, second)
	}
	buf = append(buf, pub[:]...)
	sum := ss58Checksum(buf)
	buf = append(buf, sum[0], sum[1])
	return encodeBase58(buf), nil
}

// CanonicalPubkeyHex returns the canonical 64-character lowercase hex
// representation of a 32-byte sr25519 public key.
func CanonicalPubkeyHex(pub [32]byte) string {
	return hex.EncodeToString(pub[:])
}

// TruncateSS58 returns a shortened display form of an SS58 address (e.g.
// "5Grwva...utQY") suitable for compact leaderboard tables.
func TruncateSS58(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if len(trimmed) <= 13 {
		return trimmed
	}
	return trimmed[:6] + "..." + trimmed[len(trimmed)-6:]
}

func parseSS58Prefix(raw []byte) (int, uint16, error) {
	if len(raw) < 35 {
		return 0, 0, errors.New("SS58 payload too short")
	}
	first := raw[0]
	if first < 64 {
		return 1, uint16(first), nil
	}
	if first < 128 {
		if len(raw) < 36 {
			return 0, 0, errors.New("SS58 two-byte prefix payload too short")
		}
		second := raw[1]
		lower := ((uint16(first) & 0x3f) << 2) | (uint16(second) >> 6)
		upper := uint16(second) & 0x3f
		prefix := lower | (upper << 8)
		return 2, prefix, nil
	}
	return 0, 0, fmt.Errorf("unsupported SS58 prefix byte 0x%02x", first)
}

func ss58Checksum(payload []byte) [2]byte {
	h, _ := blake2b.New512(nil)
	_, _ = h.Write([]byte("SS58PRE"))
	_, _ = h.Write(payload)
	sum := h.Sum(nil)
	var out [2]byte
	out[0] = sum[0]
	out[1] = sum[1]
	return out
}

func decodeBase58(s string) ([]byte, error) {
	if len(s) == 0 {
		return nil, errors.New("empty base58 input")
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		digit := int(base58DecodeTable[c])
		if digit < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", c)
		}
		carry := digit
		for j := len(out) - 1; j >= 0; j-- {
			carry += int(out[j]) * 58
			out[j] = byte(carry)
			carry >>= 8
		}
		for carry > 0 {
			out = append([]byte{byte(carry)}, out...)
			carry >>= 8
		}
	}
	leadingZeros := 0
	for leadingZeros < len(s) && s[leadingZeros] == '1' {
		leadingZeros++
	}
	if leadingZeros == 0 {
		return out, nil
	}
	prefixed := make([]byte, leadingZeros+len(out))
	copy(prefixed[leadingZeros:], out)
	return prefixed, nil
}

func encodeBase58(input []byte) string {
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	buf := append([]byte(nil), input...)
	var encoded []byte
	for len(buf) > 0 {
		var rem int
		var next []byte
		for _, b := range buf {
			acc := rem*256 + int(b)
			q := acc / 58
			rem = acc % 58
			if len(next) > 0 || q > 0 {
				next = append(next, byte(q))
			}
		}
		encoded = append(encoded, base58Alphabet[rem])
		buf = next
	}
	for i := 0; i < zeros; i++ {
		encoded = append(encoded, '1')
	}
	for i, j := 0, len(encoded)-1; i < j; i, j = i+1, j-1 {
		encoded[i], encoded[j] = encoded[j], encoded[i]
	}
	return string(encoded)
}
