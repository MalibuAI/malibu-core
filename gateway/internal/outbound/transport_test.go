package outbound

import (
	"net/http"
	"testing"
	"time"
)

func TestNewTransportPoolSettings(t *testing.T) {
	tr := NewTransport()
	if tr.MaxIdleConnsPerHost != 512 || tr.MaxIdleConns != 1024 || tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("pool = per-host %d, total %d, idle %s; want 512, 1024, 90s", tr.MaxIdleConnsPerHost, tr.MaxIdleConns, tr.IdleConnTimeout)
	}
	if tr.MaxIdleConnsPerHost <= http.DefaultMaxIdleConnsPerHost {
		t.Fatalf("per-host idle %d not above Go's default %d", tr.MaxIdleConnsPerHost, http.DefaultMaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns < tr.MaxIdleConnsPerHost {
		t.Fatalf("total idle %d below per-host idle %d", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
	// A clone: the process-wide default transport is left alone.
	if def, ok := http.DefaultTransport.(*http.Transport); ok && (tr == def || def.MaxIdleConnsPerHost == MaxIdleConnsPerHost) {
		t.Fatal("NewTransport changed or returned http.DefaultTransport")
	}
	// Default dial/TLS behaviour is kept.
	if tr.TLSHandshakeTimeout == 0 || !tr.ForceAttemptHTTP2 || tr.DialContext == nil {
		t.Fatalf("default transport settings lost: tls=%s h2=%v dial=%v", tr.TLSHandshakeTimeout, tr.ForceAttemptHTTP2, tr.DialContext != nil)
	}
}
