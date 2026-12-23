package router

import (
	"net/http"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/outbound"
)

func assertOutboundPool(t *testing.T, name string, rt http.RoundTripper) {
	t.Helper()
	tr, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("%s transport is %T", name, rt)
	}
	if tr.MaxIdleConnsPerHost != outbound.MaxIdleConnsPerHost || tr.MaxIdleConns != outbound.MaxIdleConns || tr.IdleConnTimeout != outbound.IdleConnTimeout {
		t.Fatalf("%s pool = %d/%d/%s", name, tr.MaxIdleConnsPerHost, tr.MaxIdleConns, tr.IdleConnTimeout)
	}
}

func assertRoutedHTTP1Pool(t *testing.T, name string, rt http.RoundTripper) {
	t.Helper()
	tr, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("%s transport is %T", name, rt)
	}
	if tr.ForceAttemptHTTP2 || tr.Protocols == nil || tr.Protocols.HTTP2() || !tr.Protocols.HTTP1() {
		t.Fatalf("%s transport may use HTTP/2", name)
	}
	if tr.MaxIdleConnsPerHost != outbound.HTTP1MaxIdleConnsPerHost || tr.MaxIdleConns != outbound.HTTP1MaxIdleConns || tr.IdleConnTimeout != outbound.HTTP1IdleConnTimeout {
		t.Fatalf("%s pool = %d/%d/%s", name, tr.MaxIdleConnsPerHost, tr.MaxIdleConns, tr.IdleConnTimeout)
	}
}

// Every routed chat client uses the HTTP/1.1 pool; coordinator billing and
// media upstreams keep the shared HTTP/2-capable pool.
func TestRoutedTransportsAreHTTP1AndOthersAreNot(t *testing.T) {
	m := newRouterBackendManager(config.RouterBackendConfig{Enabled: true, BaseURL: "http://127.0.0.1:1", TimeoutSeconds: 5, MaxConcurrency: 1, PerModelConcurrency: 1}, "secret", 30*time.Second)
	assertRoutedHTTP1Pool(t, "routed stream", m.client.Transport)
	assertRoutedHTTP1Pool(t, "routed non-stream", m.nonStreamClient.Transport)
	assertRoutedHTTP1Pool(t, "routed attempt", m.clientForAttempt(2*time.Second, true).Transport)
	assertRoutedHTTP1Pool(t, "routed dynamic non-stream", m.clientForNonStreamHeader(m.nonStreamHeaderTimeout+time.Second).Transport)
	for name, tr := range map[string]*http.Transport{
		"image upstream": imageUpstreamTransport,
		"video upstream": videoUpstreamTransport,
		"audio upstream": audioUpstreamTransport,
	} {
		assertOutboundPool(t, name, tr)
		if !tr.ForceAttemptHTTP2 {
			t.Fatalf("%s lost HTTP/2", name)
		}
	}
}
