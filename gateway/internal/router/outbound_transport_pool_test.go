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

// Routed upstream, per-attempt, dynamic non-stream and media upstream
// clients all keep the shared outbound pool settings.
func TestRoutedAndMediaTransportsUseOutboundPool(t *testing.T) {
	m := newRouterBackendManager(config.RouterBackendConfig{Enabled: true, BaseURL: "http://127.0.0.1:1", TimeoutSeconds: 5, MaxConcurrency: 1, PerModelConcurrency: 1}, "secret", 30*time.Second)
	assertOutboundPool(t, "routed stream", m.client.Transport)
	assertOutboundPool(t, "routed non-stream", m.nonStreamClient.Transport)
	assertOutboundPool(t, "routed attempt", m.clientForAttempt(2*time.Second, true).Transport)
	assertOutboundPool(t, "image upstream", imageUpstreamTransport)
	assertOutboundPool(t, "video upstream", videoUpstreamTransport)
}
