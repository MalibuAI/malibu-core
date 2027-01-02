package outbound

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

// burst sends n concurrent uploads that are all in flight at once.
func (u *uploadServer) burst(t *testing.T, tr *http.Transport, n int) {
	t.Helper()
	client := &http.Client{Transport: tr}
	b := &barrier{left: n, open: make(chan struct{})}
	u.mu.Lock()
	u.barrier = b
	u.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		if i%64 == 0 { // stay below the listen backlog of small systems
			waitFor(t, "the previous uploads to arrive", func() bool { return b.remaining() <= n-i })
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Post(u.URL, "application/json", strings.NewReader(strings.Repeat("x", 4<<10)))
			if err != nil {
				t.Errorf("post: %v", err)
				b.arrive()
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
}

// barrier opens when all requests of a burst have arrived.
type barrier struct {
	mu   sync.Mutex
	left int
	open chan struct{}
}

func (b *barrier) arrive() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left--; b.left == 0 {
		close(b.open)
	}
}

func (b *barrier) remaining() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.left
}

type uploadServer struct {
	*httptest.Server
	barrier *barrier
	open    atomic.Int64
	opened  atomic.Int64
	mu      sync.Mutex
	protos  map[string]int
	addrs   map[string]bool
}

func newUploadServer(t *testing.T, https bool) *uploadServer {
	t.Helper()
	u := &uploadServer{protos: map[string]int{}, addrs: map[string]bool{}}
	u.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		u.mu.Lock()
		u.protos[r.Proto]++
		u.addrs[r.RemoteAddr] = true
		b := u.barrier
		u.mu.Unlock()
		b.arrive()
		<-b.open
	}))
	u.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			u.open.Add(1)
			u.opened.Add(1)
		case http.StateClosed, http.StateHijacked:
			u.open.Add(-1)
		}
	}
	if https {
		u.EnableHTTP2 = true
		u.StartTLS()
	} else {
		u.Start()
	}
	t.Cleanup(u.Close)
	return u
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Against a server that offers HTTP/2, the shared transport sends concurrent
// uploads over one connection and the HTTP/1.1 transport gives each its own.
func TestNewHTTP1TransportGivesEachUploadAConnection(t *testing.T) {
	const n = 8
	// A used default transport carries "h2" in its ALPN list into clones.
	http.DefaultTransport.(*http.Transport).Clone()

	for _, tc := range []struct {
		name  string
		tr    *http.Transport
		proto string
		conns func(int) bool
	}{
		{"shared", NewTransport(), "HTTP/2.0", func(c int) bool { return c < n }},
		{"http1", NewHTTP1Transport(), "HTTP/1.1", func(c int) bool { return c == n }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newUploadServer(t, true)
			if tc.tr.TLSClientConfig == nil {
				tc.tr.TLSClientConfig = &tls.Config{}
			}
			tc.tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			defer tc.tr.CloseIdleConnections()
			if tc.name == "shared" {
				srv.burst(t, tc.tr, 1) // open the HTTP/2 connection
			}
			srv.burst(t, tc.tr, n)
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if len(srv.protos) != 1 || srv.protos[tc.proto] == 0 || !tc.conns(len(srv.addrs)) {
				t.Fatalf("protos=%v connections=%d", srv.protos, len(srv.addrs))
			}
		})
	}
}

// A burst above the idle limit keeps exactly the limit, the next burst reuses
// those connections, and closing the pool leaves no connection or goroutine.
func TestNewHTTP1TransportPoolIsBoundedAndDoesNotLeak(t *testing.T) {
	srv := newUploadServer(t, false)
	before := runtime.NumGoroutine()
	tr := NewHTTP1Transport()

	srv.burst(t, tr, HTTP1MaxIdleConnsPerHost+40)
	waitFor(t, "idle connections at the limit", func() bool { return srv.open.Load() == HTTP1MaxIdleConnsPerHost })

	opened := srv.opened.Load()
	srv.burst(t, tr, HTTP1MaxIdleConnsPerHost)
	if got := srv.opened.Load(); got != opened {
		t.Fatalf("second burst opened %d new connections", got-opened)
	}

	tr.CloseIdleConnections()
	waitFor(t, "all connections closed", func() bool { return srv.open.Load() == 0 })
	waitFor(t, "goroutines back to the start", func() bool { return runtime.NumGoroutine() <= before+2 })
}

func TestNewHTTP1TransportSettings(t *testing.T) {
	tr := NewHTTP1Transport()
	if tr.ForceAttemptHTTP2 || tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() || len(tr.TLSNextProto) != 0 || tr.TLSNextProto == nil {
		t.Fatalf("HTTP/2 not disabled: force=%v protocols=%v next=%v", tr.ForceAttemptHTTP2, tr.Protocols, tr.TLSNextProto)
	}
	if tr.MaxIdleConnsPerHost != 512 || tr.MaxIdleConns != 1024 || tr.IdleConnTimeout != 50*time.Second || tr.MaxConnsPerHost != 0 {
		t.Fatalf("pool = %d/%d/%s max %d", tr.MaxIdleConnsPerHost, tr.MaxIdleConns, tr.IdleConnTimeout, tr.MaxConnsPerHost)
	}
	if tr.Proxy == nil || tr.DialContext == nil || tr.TLSHandshakeTimeout == 0 {
		t.Fatal("default proxy, dial or TLS settings lost")
	}
}
