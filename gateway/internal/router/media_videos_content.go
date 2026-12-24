package router

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Some video upstreams answer GET /v1/videos/{id}/content with a redirect to
// the file on an asset host instead of the bytes. The content download alone
// follows such redirects, under these rules:
//
//   - at most videoContentMaxRedirects hops, each to an https URL without
//     userinfo;
//   - the upstream API key never leaves the configured upstream host:port: a
//     hop to any other host or port is sent without Authorization (Range is kept, so resumed
//     downloads still work);
//   - every connection to a host:port other than the configured upstream is
//     dialed only after its name resolves to public addresses, so a redirect
//     cannot reach loopback, private, link-local or other reserved ranges
//     (the CVM's internal services included). The dial uses the address that
//     was checked, so a second DNS answer cannot swap it.
//
// Content downloads always dial directly: proxy environment variables are
// ignored (the first hop to the configured upstream included), so the dial
// check always sees the real destination. Hops away from the upstream may
// only use port 443, and Referer is never sent on a hop.
const (
	videoContentMaxRedirects = 3
	videoContentDialTimeout  = 30 * time.Second
	// videoContentMaxDialAddrs bounds how many checked addresses one dial
	// tries, so a long DNS answer cannot hold a download slot.
	videoContentMaxDialAddrs = 4
)

var (
	errVideoRedirectRefused = errors.New("video content redirect refused")
	errVideoDialRefused     = errors.New("video content destination address refused")

	videoContentTransport = newVideoContentTransport()

	// Test seams, set only by this package's tests.
	videoRedirectSchemes     = map[string]bool{"https": true}
	videoRedirectAnyPort     = false
	videoRedirectAddrAllowed = func(a netip.Addr) bool { return !isForbiddenRoutedImageIP(a) }
	videoContentResolver     interface {
		LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	} = net.DefaultResolver
)

// videoTrustedHostKey carries, in a content request's context, the host:port
// of the configured upstream: the one destination that may use the direct
// (unchecked) connection pool.
type videoTrustedHostKey struct{}

// videoContentRoundTripper keeps two connection pools, so trust is never
// carried by a pooled connection: a request to its own configured upstream
// host:port uses the direct pool; every other request (every redirect hop
// to another host, and a request with no configured upstream) uses the
// checked pool, whose every dial resolves and checks the destination.
type videoContentRoundTripper struct {
	direct  *http.Transport
	checked *http.Transport
}

func (rt *videoContentRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if trusted, _ := req.Context().Value(videoTrustedHostKey{}).(string); trusted != "" && req.URL != nil && videoHostPort(req.URL) == trusted {
		return rt.direct.RoundTrip(req)
	}
	return rt.checked.RoundTrip(req)
}

func newVideoContentTransport() *videoContentRoundTripper {
	dialer := &net.Dialer{Timeout: videoContentDialTimeout, KeepAlive: 30 * time.Second}
	direct := cloneTransportWithHeaderTimeout(videoUpstreamCreateTimeout)
	direct.Proxy = nil
	direct.DialContext = dialer.DialContext
	checked := cloneTransportWithHeaderTimeout(videoUpstreamCreateTimeout)
	checked.Proxy = nil
	checked.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialCheckedVideoContent(ctx, dialer, network, addr)
	}
	return &videoContentRoundTripper{direct: direct, checked: checked}
}

// dialCheckedPublicAddr resolves addr's host once, refuses unless every answer
// passes addrAllowed, strips IPv6 zone identifiers, caps dial attempts, and
// dials only the checked IP literals.
func dialCheckedPublicAddr(
	ctx context.Context,
	dialer *net.Dialer,
	timeout time.Duration,
	maxAddrs int,
	resolver interface {
		LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	},
	addrAllowed func(netip.Addr) bool,
	refusedErr error,
	network, addr string,
) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, refusedErr
	}
	for _, ip := range ips {
		if !addrAllowed(ip) {
			return nil, refusedErr
		}
	}
	if len(ips) > maxAddrs {
		ips = ips[:maxAddrs]
	}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.WithZone("").Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// dialCheckedVideoContent resolves addr's host, refuses it unless every
// answer is a public address, and dials the checked addresses.
func dialCheckedVideoContent(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	return dialCheckedPublicAddr(ctx, dialer, videoContentDialTimeout, videoContentMaxDialAddrs, videoContentResolver, videoRedirectAddrAllowed, errVideoDialRefused, network, addr)
}

// videoContentClient is the content-download client: it follows redirects
// under the rules above. Every other upstream video call keeps
// videoUpstreamClient, which follows none.
func videoContentClient() *http.Client {
	return &http.Client{Transport: videoContentTransport, CheckRedirect: checkVideoContentRedirect}
}

func checkVideoContentRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > videoContentMaxRedirects {
		return errVideoRedirectRefused
	}
	if req.URL == nil || !videoRedirectSchemes[strings.ToLower(req.URL.Scheme)] || req.URL.User != nil || req.URL.Hostname() == "" {
		return errVideoRedirectRefused
	}
	if videoHostPort(req.URL) != videoHostPort(via[0].URL) {
		req.Header.Del("Authorization")
		// Hops away from the upstream may only reach the default https port.
		if !videoRedirectAnyPort && req.URL.Port() != "" && req.URL.Port() != "443" {
			return errVideoRedirectRefused
		}
	}
	// A presigned asset URL must not leak to the next hop.
	req.Header.Del("Referer")
	return nil
}

// videoHostPort is a URL's lowercase host:port, with the scheme's default
// port filled in: hosts are compared with their port, since another port is
// another service.
func videoHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// withVideoTrustedHost marks target's host as the configured upstream host
// for the content transport's dial check.
func withVideoTrustedHost(ctx context.Context, target string) context.Context {
	u, err := url.Parse(target)
	if err != nil || u.Hostname() == "" {
		return ctx
	}
	return context.WithValue(ctx, videoTrustedHostKey{}, videoHostPort(u))
}
