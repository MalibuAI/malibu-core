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

	"github.com/augstar/macprovider-ss58"
)

// DecodeSS58 decodes a Substrate SS58 address, validates its Blake2b-512
// SS58PRE checksum, and returns its network prefix and 32-byte public key.
// Delegates to the canonical root ss58 module (ADR-002).
func DecodeSS58(addr string) (uint16, [32]byte, error) {
	return ss58.DecodeSS58(addr)
}

// EncodeSS58 encodes a 32-byte public key into a valid SS58 address for the
// given Substrate network prefix. Delegates to the canonical root ss58 module (ADR-002).
func EncodeSS58(prefix uint16, pub [32]byte) (string, error) {
	return ss58.EncodeSS58(prefix, pub)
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

func isLoopbackEndpointURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return isLoopbackHostOrIP(u.Hostname())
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
