// Package outbound owns the connection-pool settings of the gateway's
// outbound HTTP transports (coordinator, routed upstreams, media upstreams,
// and the TEE router's upstream).
//
// Go's default transport keeps at most 2 idle connections per host. Under
// concurrent load to one host (the coordinator, one routed upstream) every
// request past the second then opens a fresh TCP + TLS connection, and the
// extra connections are closed again as soon as they go idle. NewTransport
// keeps enough idle connections per host to cover the gateway's routed slot
// caps instead.
package outbound

import (
	"net/http"
	"time"
)

const (
	// MaxIdleConnsPerHost bounds idle (kept-alive) connections per host.
	// It matches the routed global slot cap, so a burst that fills every
	// routed slot against one upstream can reuse its connections.
	MaxIdleConnsPerHost = 64
	// MaxIdleConns bounds idle connections across all hosts of one
	// transport.
	MaxIdleConns = 256
	// IdleConnTimeout closes a connection that stayed idle this long.
	IdleConnTimeout = 90 * time.Second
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
