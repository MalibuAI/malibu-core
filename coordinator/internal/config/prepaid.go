package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"gopkg.in/yaml.v3"
)

const (
	// DefaultTronUSDTContract is the canonical Tron mainnet TRC-20 USDT contract.
	DefaultTronUSDTContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	// DefaultTronMinConfirmations is the Tron solidification finality floor.
	DefaultTronMinConfirmations = 19
	// DefaultTronMinDepositCredits is $5.00 in micro-USD credits (1 USDT = 1,000,000 credits).
	DefaultTronMinDepositCredits int64 = 5_000_000
	// DefaultTronAPIKeyHeader is the default HTTP header for TronGrid/FullNode API keys.
	DefaultTronAPIKeyHeader = "TRON-PRO-API-KEY"
)

// TronRPCEndpoint configures one Tron FullNode HTTP API endpoint.
// In YAML, entries may be either a plain HTTPS URL string or a mapping with
// url, optional api_key (supports env:NAME), and optional api_key_header.
type TronRPCEndpoint struct {
	URL          string `yaml:"url"`
	APIKey       string `yaml:"api_key,omitempty"`
	APIKeyHeader string `yaml:"api_key_header,omitempty"`
}

// UnmarshalYAML supports both plain string URLs and structured endpoint objects.
func (e *TronRPCEndpoint) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		e.URL = strings.TrimSpace(raw)
		return nil
	}
	type plain TronRPCEndpoint
	var p plain
	if err := value.Decode(&p); err != nil {
		return err
	}
	e.URL = strings.TrimSpace(p.URL)
	e.APIKey = strings.TrimSpace(p.APIKey)
	e.APIKeyHeader = strings.TrimSpace(p.APIKeyHeader)
	return nil
}

// PrepaidTronConfig configures watch-only BIP-44 HD USDT (Tron TRC-20) prepaid
// deposits alongside Base USDC. Disabled cleanly when XPub is omitted.
type PrepaidTronConfig struct {
	XPub              string            `yaml:"xpub"`
	USDTContract      string            `yaml:"usdt_contract"`
	RPCURLs           []TronRPCEndpoint `yaml:"rpc_urls"`
	MinConfirmations  int               `yaml:"min_confirmations"`
	MinDepositCredits int64             `yaml:"min_deposit_credits"`
}

// EffectiveUSDTContract returns the configured TRC-20 USDT contract or the mainnet default.
func (t PrepaidTronConfig) EffectiveUSDTContract() string {
	if v := strings.TrimSpace(t.USDTContract); v != "" {
		return v
	}
	return DefaultTronUSDTContract
}

// EffectiveMinConfirmations returns the configured confirmation floor or the default (19).
func (t PrepaidTronConfig) EffectiveMinConfirmations() int {
	if t.MinConfirmations > 0 {
		return t.MinConfirmations
	}
	return DefaultTronMinConfirmations
}

// EffectiveMinDepositCredits returns the configured minimum deposit in micro-USD credits or $5.00.
func (t PrepaidTronConfig) EffectiveMinDepositCredits() int64 {
	if t.MinDepositCredits > 0 {
		return t.MinDepositCredits
	}
	return DefaultTronMinDepositCredits
}

// PrepaidConfig is the SPEC-052 wallet top-up. PayTo is the Base address that
// receives buyers' USDC; without it no Base payment is taken. Tron configures
// optional watch-only TRC-20 USDT deposits. Values apply at coordinator start.
type PrepaidConfig struct {
	PayTo          string            `yaml:"pay_to"`
	FacilitatorURL string            `yaml:"facilitator_url"`
	RPCURLs        []string          `yaml:"rpc_urls"`
	Tron           PrepaidTronConfig `yaml:"tron"`
}

var evmAddressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

func (c Config) validatePrepaid() error {
	p := c.Prepaid
	if p.PayTo != "" {
		if !evmAddressPattern.MatchString(p.PayTo) {
			return fmt.Errorf("prepaid.pay_to must be a 0x address")
		}
		hosts := map[string]bool{}
		for i, raw := range append([]string{p.FacilitatorURL}, p.RPCURLs...) {
			if u, err := url.Parse(raw); err != nil || u.Scheme != "https" || u.Host == "" {
				return fmt.Errorf("prepaid.facilitator_url and prepaid.rpc_urls must be https URLs")
			} else if i > 0 {
				hosts[strings.ToLower(u.Hostname())] = true
			}
		}
		// One endpoint alone could invent a payment.
		if len(hosts) < 2 || len(hosts) != len(p.RPCURLs) {
			return fmt.Errorf("prepaid.rpc_urls needs at least two endpoints, each on its own host")
		}
	}
	return c.validatePrepaidTron()
}

func (c Config) validatePrepaidTron() error {
	t := c.Prepaid.Tron
	xpub := strings.TrimSpace(t.XPub)
	if xpub == "" {
		return nil
	}
	if err := validateTronXPub(xpub); err != nil {
		return fmt.Errorf("prepaid.tron.xpub: %w", err)
	}
	contract := t.EffectiveUSDTContract()
	if err := validateTronBase58Address(contract); err != nil {
		return fmt.Errorf("prepaid.tron.usdt_contract: %w", err)
	}
	if t.MinConfirmations < 0 {
		return fmt.Errorf("prepaid.tron.min_confirmations must be >= 0")
	}
	if t.MinDepositCredits < 0 {
		return fmt.Errorf("prepaid.tron.min_deposit_credits must be >= 0")
	}
	hosts := map[string]bool{}
	for i, ep := range t.RPCURLs {
		u, err := url.Parse(strings.TrimSpace(ep.URL))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("prepaid.tron.rpc_urls[%d] must be an https URL", i)
		}
		if strings.TrimSpace(ep.APIKeyHeader) != "" && strings.ContainsAny(ep.APIKeyHeader, "\r\n:") {
			return fmt.Errorf("prepaid.tron.rpc_urls[%d].api_key_header is invalid", i)
		}
		hosts[strings.ToLower(u.Hostname())] = true
	}
	if len(hosts) < 2 || len(hosts) != len(t.RPCURLs) {
		return fmt.Errorf("prepaid.tron.rpc_urls needs at least two endpoints, each on its own host")
	}
	return nil
}

const (
	bip32XPubVersion uint32 = 0x0488B21E // xpub
	bip32XPrvVersion uint32 = 0x0488ADE4 // xprv
	bip32YPrvVersion uint32 = 0x049D7878 // yprv
	bip32ZPrvVersion uint32 = 0x04B2430C // zprv
	bip32TPrvVersion uint32 = 0x04358394 // tprv
)

func validateTronXPub(xpub string) error {
	lower := strings.ToLower(xpub)
	if strings.HasPrefix(lower, "xprv") || strings.HasPrefix(lower, "yprv") ||
		strings.HasPrefix(lower, "zprv") || strings.HasPrefix(lower, "tprv") {
		return fmt.Errorf("private extended keys (xprv) are forbidden; provide a watch-only xpub")
	}
	raw, err := decodeBase58Check(xpub)
	if err != nil {
		return fmt.Errorf("invalid Base58Check encoding: %w", err)
	}
	if len(raw) != 78 {
		return fmt.Errorf("expected 78-byte BIP-32 extended key payload, got %d", len(raw))
	}
	ver := binary.BigEndian.Uint32(raw[0:4])
	switch ver {
	case bip32XPrvVersion, bip32YPrvVersion, bip32ZPrvVersion, bip32TPrvVersion:
		return fmt.Errorf("private extended keys (xprv) are forbidden; provide a watch-only xpub")
	case bip32XPubVersion:
	default:
		return fmt.Errorf("unsupported BIP-32 extended key version 0x%08x (expected xpub)", ver)
	}
	pubBytes := raw[45:78]
	if pubBytes[0] != 0x02 && pubBytes[0] != 0x03 {
		return fmt.Errorf("extended key does not contain a compressed secp256k1 public key")
	}
	if _, err := secp256k1.ParsePubKey(pubBytes); err != nil {
		return fmt.Errorf("invalid secp256k1 public key in xpub: %w", err)
	}
	return nil
}

func validateTronBase58Address(addr string) error {
	if !strings.HasPrefix(addr, "T") {
		return fmt.Errorf("must be a Base58Check Tron address starting with T")
	}
	raw, err := decodeBase58Check(addr)
	if err != nil {
		return fmt.Errorf("invalid Tron Base58Check address: %w", err)
	}
	if len(raw) != 21 || raw[0] != 0x41 {
		return fmt.Errorf("must decode to a 21-byte Tron mainnet address (0x41 prefix)")
	}
	return nil
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func decodeBase58Check(s string) ([]byte, error) {
	if s == "" {
		return nil, fmt.Errorf("empty string")
	}
	n := new(big.Int)
	radix := big.NewInt(58)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(base58Alphabet, s[i])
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
		return nil, fmt.Errorf("decoded payload too short")
	}
	payload := out[:len(out)-4]
	checksum := out[len(out)-4:]
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	if !bytes.Equal(checksum, h2[:4]) {
		return nil, fmt.Errorf("checksum mismatch")
	}
	return payload, nil
}
