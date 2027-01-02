// Package outbound owns the connection-pool settings of the gateway's
// outbound HTTP transports: NewTransport for the coordinator, media upstreams
// and the TEE router's upstream, NewHTTP1Transport for routed chat backends.
//
// Go's default transport keeps at most 2 idle connections per host. Under
// concurrent load to one host (the coordinator, one routed upstream) every
// request past the second then opens a fresh TCP + TLS connection, and the
// extra connections are closed again as soon as they go idle. NewTransport
// keeps enough idle connections per host to cover the gateway's routed slot
// caps instead.
package outbound

import (
	"crypto/tls"
	"net/http"
	"time"
)

const (
	// MaxIdleConnsPerHost bounds idle (kept-alive) connections per host.
	// Sized above the routed global slot cap (256) so concurrent bursts
	// against one upstream reuse kept-alive connections.
	MaxIdleConnsPerHost = 512
	// MaxIdleConns bounds idle connections across all hosts of one
	// transport.
	MaxIdleConns = 1024
	// IdleConnTimeout closes a connection that stayed idle this long.
	IdleConnTimeout = 90 * time.Second

	// HTTP1MaxIdleConnsPerHost and HTTP1MaxIdleConns bound the idle
	// connections of NewHTTP1Transport. Every request in flight has a
	// connection of its own there. The per-host limit fits 512 routed
	// requests in flight (router_backend.max_concurrency in production);
	// above that, extra connections close after use.
	HTTP1MaxIdleConnsPerHost = 512
	HTTP1MaxIdleConns        = 1024
	// HTTP1IdleConnTimeout stays below the common 60 s server keep-alive
	// timeout. HTTP/1.1 has no GOAWAY: a POST written while the server closes
	// the idle connection fails, and is not replayed by the transport because
	// the server may have read it.
	HTTP1IdleConnTimeout = 50 * time.Second
)

// NewTransport returns a clone of http.DefaultTransport (proxy from the
// environment, dial and TLS handshake timeouts, HTTP/2 attempt) with the
// pool settings above applied. Callers set their own timeouts, dialer and
// TLS configuration on the result.
func NewTransport() *http.Transport {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.MaxIdleConns = MaxIdleConns
	tr.MaxIdleConnsPerHost = MaxIdleConnsPerHost
	tr.IdleConnTimeout = IdleConnTimeout
	tr.ForceAttemptHTTP2 = true
	return tr
}

// NewHTTP1Transport is NewTransport limited to HTTP/1.1 keep-alive
// connections. HTTP/2 sends all concurrent uploads to a host over a few TCP
// connections, so one lost packet stalls all of them; here each request in
// flight has its own connection and congestion window.
//
// There is no MaxConnsPerHost: it would make requests wait inside the
// transport, unseen by the caller. Connections in use are bounded by the
// caller's own concurrency limit, idle ones by the constants above.
func NewHTTP1Transport() *http.Transport {
	tr := NewTransport()
	tr.MaxIdleConns = HTTP1MaxIdleConns
	tr.MaxIdleConnsPerHost = HTTP1MaxIdleConnsPerHost
	tr.IdleConnTimeout = HTTP1IdleConnTimeout
	tr.ForceAttemptHTTP2 = false
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	// http.DefaultTransport offers "h2" in ALPN once it has been used, and a
	// clone keeps that. A server that picks it would answer in HTTP/2.
	if tr.TLSClientConfig != nil {
		tr.TLSClientConfig.NextProtos = nil
	}
	return tr
}
