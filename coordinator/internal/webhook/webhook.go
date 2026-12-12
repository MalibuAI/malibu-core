// Package webhook delivers signed JSON events to buyer-supplied HTTPS URLs
// without letting a buyer reach the coordinator's own network (SPEC-052-R007).
//
// A URL is checked when it is saved (ValidateURL), and every address the
// client connects to is checked again at dial time (PublicAddr), so a host
// that later resolves to a private address, or rebinds between lookup and
// connect, is refused. The client sends through no proxy, follows no
// redirect, reads at most a small part of the answer and never returns it.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// MaxURLLength bounds a stored webhook URL.
	MaxURLLength = 2048
	// SignatureHeader carries "t=<unix seconds>,v1=<hex HMAC-SHA256>" over
	// "<t>.<body>" with the account's signing secret.
	SignatureHeader  = "Malibu-Signature"
	XSignatureHeader = "X-Malibu-Signature"
	XTimestampHeader = "X-Malibu-Timestamp"
	EventHeader      = "Malibu-Event"
	DeliveryHeader   = "Malibu-Delivery"
	userAgent        = "Malibu-Webhook/1"

	// DefaultTimeout bounds a whole delivery: connect, TLS, headers and body.
	DefaultTimeout = 5 * time.Second
	answerLimit    = 4 << 10
	secretPrefix   = "whsec_"
)

var (
	ErrInvalidURL     = errors.New("webhook: URL must be https://, at most 2048 characters, with a public host name, no credentials and no fragment")
	ErrBlockedAddress = errors.New("webhook: destination address is not public")
)

// blockedPrefixes are not covered by netip's Is* predicates but must never be
// reached: shared/CGNAT, IETF and benchmarking ranges, the reserved block,
// and IPv6 prefixes that embed or tunnel to an IPv4 address.
var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/96", "::ffff:0:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
		"2002::/16", "3fff::/20", "5f00::/16", "fec0::/10",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

// PublicAddr reports whether a is a globally routable unicast address.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() ||
		a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// ValidateURL checks a URL before it is stored: https on the default port,
// a host name with a dot (or a public IP literal), no credentials, no
// fragment. It does not resolve the host; the dial-time check does.
func ValidateURL(raw string) error {
	if raw == "" || len(raw) > MaxURLLength || strings.TrimSpace(raw) != raw {
		return ErrInvalidURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || u.RawFragment != "" {
		return ErrInvalidURL
	}
	if port := u.Port(); port != "" && port != "443" {
		return ErrInvalidURL
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ErrInvalidURL
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !PublicAddr(addr) {
			return ErrInvalidURL
		}
		return nil
	}
	if !strings.Contains(host, ".") || strings.ContainsAny(host, "%\\") {
		return ErrInvalidURL
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa", ".in-addr.arpa", ".ip6.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return ErrInvalidURL
		}
	}
	return nil
}

// NewSecret returns a fresh signing secret.
func NewSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return secretPrefix + hex.EncodeToString(b[:]), nil
}

// Sign returns the SignatureHeader value for body at t.
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte{'.'})
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature checks a "t=<unix>,v1=<hex>" signature header against secret
// and body in constant time, enforcing maxAge if maxAge > 0.
func VerifySignature(secret, header string, body []byte, now time.Time, maxAge time.Duration) bool {
	if secret == "" || header == "" {
		return false
	}
	var tsStr, sigHex string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			tsStr = v
		case "v1":
			sigHex = v
		}
	}
	if tsStr == "" || sigHex == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return false
	}
	if maxAge > 0 {
		diff := now.Unix() - ts
		if diff < 0 {
			diff = -diff
		}
		if time.Duration(diff)*time.Second > maxAge {
			return false
		}
	}
	got, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tsStr))
	mac.Write([]byte{'.'})
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// Client posts events. The zero value is not usable; use NewClient.
type Client struct {
	http *http.Client
}

// Options configure a Client. AllowAddr replaces PublicAddr and exists for
// tests against a local server; production leaves it nil.
type Options struct {
	Timeout   time.Duration
	AllowAddr func(netip.Addr) bool
	TLSConfig *tls.Config
	// Dial, for tests only, replaces the dialer (and so the address check).
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

func NewClient(o Options) *Client {
	allow := o.AllowAddr
	if allow == nil {
		allow = PublicAddr
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	dialer := &net.Dialer{
		Timeout: timeout,
		// Control runs for each address actually dialed, after resolution,
		// so a rebinding host cannot slip a private address past the check.
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !allow(ap.Addr()) {
				return ErrBlockedAddress
			}
			return nil
		},
	}
	dial := dialer.DialContext
	if o.Dial != nil {
		dial = o.Dial
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dial,
		TLSHandshakeTimeout:    timeout,
		ResponseHeaderTimeout:  timeout,
		MaxIdleConns:           8,
		IdleConnTimeout:        30 * time.Second,
		DisableCompression:     true,
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: 16 << 10,
	}
	if o.TLSConfig != nil {
		transport.TLSClientConfig = o.TLSConfig
	}
	return &Client{http: &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// Result is what a delivery may tell the account: whether it was accepted
// (2xx) and the status, never the answer's body or headers.
type Result struct {
	Delivered bool
	Status    int
	Err       string
}

// Post sends body as one event. It re-validates the URL, signs the body and
// reports the outcome; transport errors are reduced to a fixed category.
func (c *Client) Post(ctx context.Context, rawURL, secret, event, deliveryID string, body []byte, now time.Time) Result {
	if err := ValidateURL(rawURL); err != nil {
		return Result{Err: "invalid_url"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return Result{Err: "invalid_url"}
	}
	sig := Sign(secret, now, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set(EventHeader, event)
	req.Header.Set(DeliveryHeader, deliveryID)
	req.Header.Set(SignatureHeader, sig)
	req.Header.Set(XSignatureHeader, sig)
	req.Header.Set(XTimestampHeader, strconv.FormatInt(now.Unix(), 10))
	resp, err := c.http.Do(req)
	if err != nil {
		return Result{Err: errorCategory(err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, answerLimit))
	return Result{Delivered: resp.StatusCode/100 == 2, Status: resp.StatusCode}
}

func isDNSError(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

func errorCategory(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, ErrBlockedAddress):
		// Reported like any unreachable host, so the answer cannot tell
		// an internal name that resolves privately from one that does not
		// resolve.
		return "connection_error"
	case isDNSError(err):
		// Likewise for every lookup failure, a lookup timeout included.
		return "connection_error"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return "timeout"
	default:
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return "tls_error"
		}
		return "connection_error"
	}
}

// String keeps a Result readable in logs.
func (r Result) String() string {
	if r.Err != "" {
		return r.Err
	}
	return fmt.Sprintf("http_%d", r.Status)
}
