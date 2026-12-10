package dbimport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultMaxCiphertextBytes caps a download (8 GiB).
	DefaultMaxCiphertextBytes int64 = 8 << 30
	// DefaultDownloadTimeout bounds the whole download.
	DefaultDownloadTimeout = 30 * time.Minute
	maxRedirects           = 3
	dialTimeout            = 30 * time.Second
	tlsHandshakeTimeout    = 30 * time.Second
	responseHeaderTimeout  = 60 * time.Second
)

// blockedPrefixes are destinations a one-shot importer inside the CVM must
// never reach, whatever DNS says: loopback, RFC 1918, ULA, link-local
// (including the cloud metadata address), CGNAT, unspecified, multicast,
// and the reserved / translation ranges that can alias any of them.
var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8",      // "this network", includes unspecified
		"10.0.0.0/8",     // RFC 1918
		"100.64.0.0/10",  // CGNAT (also some cloud metadata services)
		"127.0.0.0/8",    // loopback
		"169.254.0.0/16", // link-local, includes 169.254.169.254 metadata
		"172.16.0.0/12",  // RFC 1918
		"192.0.0.0/24",   // IETF protocol assignments
		"192.168.0.0/16", // RFC 1918
		"198.18.0.0/15",  // benchmarking
		"224.0.0.0/4",    // multicast
		"240.0.0.0/4",    // reserved, includes broadcast
		"192.88.99.0/24", // deprecated 6to4 relay anycast
		"::/96",          // IPv4-compatible (deprecated): embeds an IPv4 address; includes ::/128
		"::/128",         // unspecified
		"::1/128",        // loopback
		"64:ff9b::/96",   // NAT64: can embed any IPv4 address
		"64:ff9b:1::/48", // local-use NAT64
		"100::/64",       // discard-only
		"2001::/32",      // Teredo: embeds an IPv4 address
		"2002::/16",      // 6to4: embeds an IPv4 address
		"fc00::/7",       // ULA (includes fd00:ec2::254 metadata)
		"fe80::/10",      // link-local
		"ff00::/8",       // multicast
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// ErrBlockedAddress is returned when a destination resolves to a refused IP.
var ErrBlockedAddress = errors.New("destination address is not allowed")

// CheckIP reports whether ip may be dialed by the importer.
func CheckIP(ip netip.Addr) error {
	if !ip.IsValid() {
		return ErrBlockedAddress
	}
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return ErrBlockedAddress
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return ErrBlockedAddress
		}
	}
	return nil
}

// downloader is the hardened HTTPS client. Its test seams (ipPolicy,
// rootCAs) are unexported and set only by this package's tests: no flag or
// environment variable reaches them.
type downloader struct {
	maxBytes int64
	timeout  time.Duration
	// ipPolicy defaults to CheckIP.
	ipPolicy func(netip.Addr) error
	// rootCAs nil means the system roots.
	rootCAs  *x509.CertPool
	resolver interface {
		LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	}
}

func newDownloader(maxBytes int64, timeout time.Duration) *downloader {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCiphertextBytes
	}
	if timeout <= 0 {
		timeout = DefaultDownloadTimeout
	}
	return &downloader{maxBytes: maxBytes, timeout: timeout, ipPolicy: CheckIP, resolver: net.DefaultResolver}
}

// dialContext resolves the host itself, refuses the whole name if ANY of its
// addresses is blocked, then connects to a checked IP literal. Dialing the
// checked literal (not the name) is what defeats DNS rebinding between the
// check and the connect. It runs for the first request and every redirect,
// since all of them go through this transport.
func (d *downloader) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []netip.Addr
	if literal, perr := netip.ParseAddr(host); perr == nil {
		ips = []netip.Addr{literal}
	} else {
		ips, err = d.resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("resolve download host: %w", err)
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("resolve download host: no addresses")
	}
	for _, ip := range ips {
		if err := d.ipPolicy(ip); err != nil {
			return nil, fmt.Errorf("download host resolves to %s: %w", ip.Unmap(), err)
		}
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (d *downloader) client() *http.Client {
	transport := &http.Transport{
		Proxy:                 nil, // proxy env is ignored on purpose
		DialContext:           d.dialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: d.rootCAs},
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		MaxIdleConns:          1,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("more than %d redirects", maxRedirects)
			}
			if req.URL.Scheme != "https" {
				return errors.New("redirect to a non-https URL refused")
			}
			return nil
		},
	}
}

// RedactURL keeps scheme and host only: pre-signed URLs carry credentials in
// the query string, and the path can name the object.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<url>"
	}
	return u.Scheme + "://" + u.Host + "/<redacted>"
}

// sanitizeHTTPError strips the request URL that net/http embeds in
// *url.Error, which would otherwise leak a pre-signed query string.
func sanitizeHTTPError(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		inner := uerr.Err
		// A redirect target can be nested in the inner error text too;
		// keep only messages this package wrote or plain transport errors.
		msg := inner.Error()
		if strings.Contains(msg, "://") {
			msg = "request failed"
		}
		if uerr.Timeout() {
			return fmt.Errorf("download %s: timeout: %s", strings.ToLower(uerr.Op), msg)
		}
		return fmt.Errorf("download %s: %s", strings.ToLower(uerr.Op), msg)
	}
	return err
}

// open validates rawURL, issues the GET and returns a body reader that
// enforces the size cap while streaming. The caller closes it and the
// returned cancel func.
func (d *downloader) open(ctx context.Context, rawURL string) (io.ReadCloser, context.CancelFunc, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, errors.New("download URL does not parse")
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, nil, errors.New("download URL must be https")
	}
	if u.User != nil {
		return nil, nil, errors.New("download URL must not carry user info")
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, nil, errors.New("build download request failed")
	}
	resp, err := d.client().Do(req)
	if err != nil {
		cancel()
		return nil, nil, sanitizeHTTPError(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		return nil, nil, fmt.Errorf("download from %s returned HTTP %d", RedactURL(rawURL), resp.StatusCode)
	}
	if resp.ContentLength > d.maxBytes {
		_ = resp.Body.Close()
		cancel()
		return nil, nil, fmt.Errorf("download is %d bytes, over the %d byte cap", resp.ContentLength, d.maxBytes)
	}
	return &cappedBody{body: resp.Body, remaining: d.maxBytes, max: d.maxBytes}, cancel, nil
}

// cappedBody fails the read once more than max bytes arrive, whatever
// Content-Length claimed.
type cappedBody struct {
	body      io.ReadCloser
	remaining int64
	max       int64
}

func (c *cappedBody) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		// Probe for one more byte: exactly max bytes is allowed.
		var one [1]byte
		n, err := c.body.Read(one[:])
		if n > 0 {
			return 0, fmt.Errorf("download exceeds the %d byte cap", c.max)
		}
		return 0, err
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.body.Read(p)
	c.remaining -= int64(n)
	return n, sanitizeHTTPError(err)
}

func (c *cappedBody) Close() error { return c.body.Close() }
