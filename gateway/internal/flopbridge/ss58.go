package flopbridge

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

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
// given Substrate network prefix. Used primarily by tests and fixtures.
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
	// Work in big-endian base-256 accumulator with bounded size for 36-byte SS58.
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
	// Reverse digits in place.
	for i, j := 0, len(encoded)-1; i < j; i, j = i+1, j-1 {
		encoded[i], encoded[j] = encoded[j], encoded[i]
	}
	return string(encoded)
}

// ValidateEndpointURL validates an external FLOP endpoint URL (catalog, picker,
// or miner origin), rejecting userinfo, queries, fragments, non-HTTPS schemes,
// and non-public IP literals unless allowLoopback is enabled for local tests.
func ValidateEndpointURL(raw string, allowLoopback bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("endpoint URL is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse URL: %w", err)
	}
	if u.User != nil {
		return "", errors.New("URL userinfo is not allowed")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("URL query and fragment are not allowed")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("URL host is required")
	}
	isLoopbackHost := isLoopbackHostOrIP(host)
	switch u.Scheme {
	case "https":
	case "http":
		if !allowLoopback || !isLoopbackHost {
			return "", errors.New("insecure http:// endpoint requires allow_loopback_miners and a loopback host")
		}
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !isAllowedRemoteIP(ip, allowLoopback) {
			return "", fmt.Errorf("non-public IP literal %q is not allowed", host)
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

// ValidateWSURL validates a Substrate RPC websocket URL (`wss://`, or loopback
// `ws://` when allowLoopback is enabled).
func ValidateWSURL(raw string, allowLoopback bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("RPC URL is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse RPC URL: %w", err)
	}
	if u.User != nil {
		return "", errors.New("RPC URL userinfo is not allowed")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("RPC URL host is required")
	}
	switch u.Scheme {
	case "wss":
	case "ws":
		if !allowLoopback || !isLoopbackHostOrIP(host) {
			return "", errors.New("insecure ws:// RPC requires allow_loopback_miners and a loopback host")
		}
	default:
		return "", fmt.Errorf("unsupported RPC URL scheme %q", u.Scheme)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !isAllowedRemoteIP(ip, allowLoopback) {
			return "", fmt.Errorf("non-public RPC IP literal %q is not allowed", host)
		}
	}
	return strings.TrimRight(trimmed, "/"), nil
}

func isLoopbackHostOrIP(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func isAllowedRemoteIP(ip netip.Addr, allowLoopback bool) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return false
	}
	if ip.IsLoopback() {
		return allowLoopback
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	// Reject CGNAT / Tailscale carrier-grade NAT range (100.64.0.0/10) by default.
	if ip.Is4() {
		b := ip.As4()
		if b[0] == 100 && b[1] >= 64 && b[1] <= 127 {
			return false
		}
	}
	return ip.IsGlobalUnicast()
}

// NewSafeHTTPClient builds an HTTP client whose dialer rejects private/link-local/
// CGNAT destinations (defending against DNS rebinding in third-party catalogs)
// and refuses cross-origin redirects.
func NewSafeHTTPClient(timeout time.Duration, allowLoopback bool) *http.Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			var allowedIP netip.Addr
			for _, ip := range ips {
				if isAllowedRemoteIP(ip, allowLoopback) {
					allowedIP = ip.Unmap()
					break
				}
			}
			if !allowedIP.IsValid() {
				return nil, fmt.Errorf("blocked dial to non-public address for host %q", host)
			}
			target := net.JoinHostPort(allowedIP.String(), port)
			return dialer.DialContext(ctx, network, target)
		},
		MaxIdleConns:        32,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if len(via) > 0 && req.URL.Scheme != "https" && !(allowLoopback && isLoopbackHostOrIP(req.URL.Hostname())) {
				return errors.New("blocked insecure redirect")
			}
			// Never follow redirects off-origin for POST requests.
			if req.Method == http.MethodPost && len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return errors.New("blocked cross-host redirect on POST")
			}
			return nil
		},
	}
}

// ParsePubkeyList parses a newline-delimited file (supporting '#' comments)
// into a canonical map of excluded 32-byte SS58 public keys.
func ParsePubkeyList(content string) (map[[32]byte]string, error) {
	out := make(map[[32]byte]string)
	lines := strings.Split(content, "\n")
	for idx, line := range lines {
		if hash := strings.IndexByte(line, '#'); hash >= 0 {
			line = line[:hash]
		}
		addr := strings.TrimSpace(line)
		if addr == "" {
			continue
		}
		_, pub, err := DecodeSS58(addr)
		if err != nil {
			return nil, fmt.Errorf("line %d (%q): %w", idx+1, addr, err)
		}
		out[pub] = addr
	}
	return out, nil
}
