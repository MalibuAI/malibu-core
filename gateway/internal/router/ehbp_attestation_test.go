package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	testAttestationBody = `{"key_id":"kid-1","ohttp_keys_sha256":"ab","report_data_hex":"cd","boundary":"tee"}`
	testQuoteErrorBody  = `{"error":{"code":"tdx_quote_unavailable","message":"Hardware attestation quote unavailable","type":"api_error"}}`
)

// attestationUpstream is a stand-in tee-router: it serves the attestation
// route (configurable), the key route, and an empty model list (so the
// coordinator, served from the same URL, does not claim the model).
type attestationUpstream struct {
	srv             *httptest.Server
	status          int
	contentType     string
	contentEncoding string
	body            string
	attestCalls     atomic.Int32
	keysCalls       atomic.Int32
	sawAuth         atomic.Bool
}

func newAttestationUpstream(t *testing.T, status int, contentType, body string) *attestationUpstream {
	t.Helper()
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	cfgBytes, err := id.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	u := &attestationUpstream{status: status, contentType: contentType, body: body}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbpAttestationPath:
			u.attestCalls.Add(1)
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
				u.sawAuth.Store(true)
			}
			w.Header().Set("Content-Type", u.contentType)
			if u.contentEncoding != "" {
				w.Header().Set("Content-Encoding", u.contentEncoding)
			}
			w.WriteHeader(u.status)
			_, _ = io.WriteString(w, u.body)
		case ehbp.KeysPath:
			u.keysCalls.Add(1)
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			_, _ = w.Write(cfgBytes)
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

type attestationGatewayOpts struct {
	disabled  bool
	noTEE     bool
	upstreams []string // EHBP upstream per model; default: the coordinator URL
	now       func() time.Time
}

func newAttestationGateway(t *testing.T, coordinator string, o attestationGatewayOpts) *httptest.Server {
	t.Helper()
	upstreams := o.upstreams
	if len(upstreams) == 0 {
		upstreams = []string{coordinator}
	}
	var opts []Option
	if o.now != nil {
		opts = append(opts, WithNow(o.now))
	}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordinator
		c.Coordinator.OperatorURL = coordinator
		c.Features.EHBP = config.EHBPConfig{Enabled: !o.disabled, MaxRequestBytes: 4 << 20}
		var models []config.RouterBackendModelConfig
		for i, up := range upstreams {
			m := config.RouterBackendModelConfig{
				ID:              "tee-model-" + string(rune('a'+i)),
				UpstreamID:      "tee-upstream",
				MaxOutputTokens: 1024,
				ContextWindow:   65536,
			}
			if !o.noTEE {
				m.EHBPEnabled = true
				m.EHBPUpstreamURL = up
			}
			models = append(models, m)
		}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:             true,
			BaseURL:             upstreams[0],
			APIKey:              "tee-secret",
			TimeoutSeconds:      10,
			MaxConcurrency:      4,
			PerModelConcurrency: 2,
			Models:              models,
		}
	}, opts...)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func doGet(t *testing.T, url, method string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func getAttestation(t *testing.T, gw *httptest.Server) (*http.Response, string) {
	t.Helper()
	return doGet(t, gw.URL+ehbpAttestationPath, http.MethodGet, nil)
}

func TestEHBPAttestationPassThrough(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	gw := newAttestationGateway(t, up.srv.URL, attestationGatewayOpts{})

	h := http.Header{}
	h.Set("Authorization", "Bearer client-token")
	h.Set(ehbpModelHeader, "tee-model-a")
	resp, body := doGet(t, gw.URL+ehbpAttestationPath, http.MethodGet, h)
	if resp.StatusCode != http.StatusOK || body != testAttestationBody {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type=%q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache-control=%q", cc)
	}
	if up.sawAuth.Load() {
		t.Fatal("client credentials were forwarded upstream")
	}
	resp, body = doGet(t, gw.URL+ehbpAttestationPath+"?model=tee-model-a", http.MethodGet, nil)
	if resp.StatusCode != http.StatusOK || body != testAttestationBody {
		t.Fatalf("anonymous status=%d body=%q", resp.StatusCode, body)
	}
}

func TestEHBPAttestationDefaultModelMatchesKeysRoute(t *testing.T) {
	coord := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	first := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	second := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	gw := newAttestationGateway(t, coord.srv.URL, attestationGatewayOpts{upstreams: []string{first.srv.URL, second.srv.URL}})

	if resp, body := doGet(t, gw.URL+"/v1/ehbp/keys", http.MethodGet, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("keys status=%d body=%q", resp.StatusCode, body)
	}
	if resp, body := getAttestation(t, gw); resp.StatusCode != http.StatusOK {
		t.Fatalf("attestation status=%d body=%q", resp.StatusCode, body)
	}
	if first.keysCalls.Load() != 1 || first.attestCalls.Load() != 1 {
		t.Fatalf("default upstream keys=%d attestation=%d, want 1 and 1", first.keysCalls.Load(), first.attestCalls.Load())
	}
	if second.keysCalls.Load()+second.attestCalls.Load()+coord.attestCalls.Load() != 0 {
		t.Fatal("a request reached an upstream other than the default model's")
	}
}

func TestEHBPAttestationQuoteUnavailablePassedThrough(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusServiceUnavailable, "application/json", testQuoteErrorBody)
	gw := newAttestationGateway(t, up.srv.URL, attestationGatewayOpts{})
	resp, body := getAttestation(t, gw)
	if resp.StatusCode != http.StatusServiceUnavailable || body != testQuoteErrorBody {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

func TestEHBPAttestationUpstreamUnusable(t *testing.T) {
	// Valid JSON, ehbpMaxAttestationBytes+2 bytes long.
	overCap := `"` + strings.Repeat("a", ehbpMaxAttestationBytes) + `"`
	cases := []struct {
		name            string
		status          int
		contentType     string
		contentEncoding string
		body            string
	}{
		{"not json", http.StatusOK, "application/json", "", "not-json"},
		{"wrong content type", http.StatusOK, "text/html", "", testAttestationBody},
		{"gzip encoding", http.StatusOK, "application/json", "gzip", testAttestationBody},
		{"valid json over the size cap", http.StatusOK, "application/json", "", overCap},
		{"redirect", http.StatusFound, "application/json", "", "{}"},
		{"server error", http.StatusInternalServerError, "application/json", "", testQuoteErrorBody},
		{"not found", http.StatusNotFound, "application/json", "", `{"error":{"code":"x"}}`},
		{"unauthorized", http.StatusUnauthorized, "application/json", "", `{"error":{"code":"unauthorized"}}`},
		{"accepted", http.StatusAccepted, "application/json", "", testAttestationBody},
		{"503 with another error", http.StatusServiceUnavailable, "application/json", "", `{"error":{"code":"ehbp_key_unavailable"}}`},
		{"503 not an error object", http.StatusServiceUnavailable, "application/json", "", `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newAttestationUpstream(t, tc.status, tc.contentType, tc.body)
			up.contentEncoding = tc.contentEncoding
			gw := newAttestationGateway(t, up.srv.URL, attestationGatewayOpts{})
			resp, body := getAttestation(t, gw)
			if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "ehbp_attestation_unavailable") {
				t.Fatalf("status=%d body=%q", resp.StatusCode, body)
			}
			if up.attestCalls.Load() != 1 {
				t.Fatalf("upstream calls=%d", up.attestCalls.Load())
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		coord := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
		closed := httptest.NewServer(http.NotFoundHandler())
		closedURL := closed.URL
		closed.Close()
		gw := newAttestationGateway(t, coord.srv.URL, attestationGatewayOpts{upstreams: []string{closedURL}})
		if resp, body := getAttestation(t, gw); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status=%d body=%q", resp.StatusCode, body)
		}
	})
}

func TestEHBPAttestationMethodNotAllowed(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	gw := newAttestationGateway(t, up.srv.URL, attestationGatewayOpts{})
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if resp, _ := doGet(t, gw.URL+ehbpAttestationPath, m, nil); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s status=%d", m, resp.StatusCode)
		}
	}
	if up.attestCalls.Load() != 0 {
		t.Fatal("upstream was called")
	}
}

func TestEHBPAttestationNotConfigured(t *testing.T) {
	for name, o := range map[string]attestationGatewayOpts{
		"no TEE EHBP model": {noTEE: true},
		"EHBP disabled":     {disabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
			gw := newAttestationGateway(t, up.srv.URL, o)
			if resp, body := getAttestation(t, gw); resp.StatusCode != http.StatusNotFound {
				t.Fatalf("status=%d body=%q", resp.StatusCode, body)
			}
			if up.attestCalls.Load() != 0 {
				t.Fatal("upstream was called")
			}
		})
	}
}

func TestEHBPAttestationCachesSuccessBriefly(t *testing.T) {
	var mu sync.Mutex
	now := fixedNow()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	gw := newAttestationGateway(t, up.srv.URL, attestationGatewayOpts{now: clock})
	for i := 0; i < 3; i++ {
		if resp, body := getAttestation(t, gw); resp.StatusCode != http.StatusOK || body != testAttestationBody {
			t.Fatalf("status=%d body=%q", resp.StatusCode, body)
		}
	}
	if got := up.attestCalls.Load(); got != 1 {
		t.Fatalf("upstream calls within the cache window=%d, want 1", got)
	}
	advance(ehbpAttestationCacheTTL)
	if resp, _ := getAttestation(t, gw); resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if got := up.attestCalls.Load(); got != 2 {
		t.Fatalf("upstream calls after the cache window=%d, want 2", got)
	}
}

func TestEHBPAttestationErrorsAreNotCached(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusServiceUnavailable, "application/json", testQuoteErrorBody)
	gw := newAttestationGateway(t, up.srv.URL, attestationGatewayOpts{})
	for i := 0; i < 2; i++ {
		if resp, _ := getAttestation(t, gw); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status=%d", resp.StatusCode)
		}
	}
	if got := up.attestCalls.Load(); got != 2 {
		t.Fatalf("upstream calls=%d, want 2", got)
	}
}

// waitForWaiters blocks until n callers have joined the in-flight fetch for key.
func waitForWaiters(t *testing.T, st *ehbpAttestationState, key string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st.mu.Lock()
		waiting := -1
		if f := st.flights[key]; f != nil {
			waiting = f.waiters
		}
		st.mu.Unlock()
		if waiting == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiters=%d, want %d", waiting, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// blockingFetch returns a fetch that signals entry, then waits for release
// before returning result (or panicking when result is nil).
func blockingFetch(result *ehbpAttestationResult) (fetch func(context.Context, string) (int, []byte, error), entered, release chan struct{}, calls *atomic.Int32) {
	entered = make(chan struct{})
	release = make(chan struct{})
	calls = new(atomic.Int32)
	fetch = func(context.Context, string) (int, []byte, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		if result == nil {
			panic("fetch failed")
		}
		return result.status, result.body, result.err
	}
	return fetch, entered, release, calls
}

func TestEHBPAttestationSingleFlightSharesErrors(t *testing.T) {
	var st ehbpAttestationState
	start := fixedNow()
	// The clock moves past the cache window on every read, so only the
	// single-flight can share the one upstream fetch.
	var ticks atomic.Int64
	clock := func() time.Time { return start.Add(time.Duration(ticks.Add(1)) * ehbpAttestationCacheTTL) }
	fetch, entered, release, calls := blockingFetch(&ehbpAttestationResult{err: errors.New("upstream unusable")})

	const callers = 8
	results := make(chan ehbpAttestationResult, callers)
	go func() { results <- st.get(context.Background(), "http://tee", clock, fetch) }()
	<-entered
	for i := 1; i < callers; i++ {
		go func() { results <- st.get(context.Background(), "http://tee", clock, fetch) }()
	}
	waitForWaiters(t, &st, "http://tee", callers-1)

	// A canceled caller that joins returns without waiting for the fetch.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res := st.get(ctx, "http://tee", clock, fetch); !errors.Is(res.err, context.Canceled) {
		t.Fatalf("canceled caller err=%v", res.err)
	}

	close(release)
	for i := 0; i < callers; i++ {
		if res := <-results; res.err == nil {
			t.Fatal("expected the shared error")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("fetches=%d, want 1", got)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.flights) != 0 || len(st.cache) != 0 {
		t.Fatalf("flights=%d cache=%d after an error, want 0 and 0", len(st.flights), len(st.cache))
	}
}

func TestEHBPAttestationSingleFlightSharesSuccessAndFillsCache(t *testing.T) {
	var st ehbpAttestationState
	clock := func() time.Time { return fixedNow() }
	fetch, entered, release, calls := blockingFetch(&ehbpAttestationResult{status: http.StatusOK, body: []byte(testAttestationBody)})

	const callers = 6
	results := make(chan ehbpAttestationResult, callers)
	go func() { results <- st.get(context.Background(), "http://tee", clock, fetch) }()
	<-entered
	for i := 1; i < callers; i++ {
		go func() { results <- st.get(context.Background(), "http://tee", clock, fetch) }()
	}
	waitForWaiters(t, &st, "http://tee", callers-1)
	close(release)
	for i := 0; i < callers; i++ {
		res := <-results
		if res.err != nil || res.status != http.StatusOK || string(res.body) != testAttestationBody {
			t.Fatalf("result=%+v", res)
		}
	}
	st.mu.Lock()
	entry, cached := st.cache["http://tee"]
	flights := len(st.flights)
	st.mu.Unlock()
	if !cached || string(entry.body) != testAttestationBody || !entry.expiresAt.Equal(fixedNow().Add(ehbpAttestationCacheTTL)) {
		t.Fatalf("cache entry=%+v cached=%v", entry, cached)
	}
	if flights != 0 {
		t.Fatalf("flights=%d, want 0", flights)
	}
	// Served from the cache: no further fetch.
	if res := st.get(context.Background(), "http://tee", clock, fetch); res.status != http.StatusOK {
		t.Fatalf("cached result=%+v", res)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("fetches=%d, want 1", got)
	}
}

func TestEHBPAttestationPanickingFetchReleasesWaiters(t *testing.T) {
	var st ehbpAttestationState
	clock := func() time.Time { return fixedNow() }
	fetch, entered, release, _ := blockingFetch(nil)

	leaderPanic := make(chan any, 1)
	go func() {
		defer func() { leaderPanic <- recover() }()
		st.get(context.Background(), "http://tee", clock, fetch)
	}()
	<-entered
	waiter := make(chan ehbpAttestationResult, 1)
	go func() { waiter <- st.get(context.Background(), "http://tee", clock, fetch) }()
	waitForWaiters(t, &st, "http://tee", 1)
	close(release)

	if p := <-leaderPanic; p == nil {
		t.Fatal("the leader's panic was swallowed")
	}
	if res := <-waiter; !errors.Is(res.err, errEHBPAttestationUpstream) {
		t.Fatalf("waiter err=%v", res.err)
	}
	// Later callers start a new fetch instead of waiting on a stale flight.
	ok := func(context.Context, string) (int, []byte, error) {
		return http.StatusOK, []byte(testAttestationBody), nil
	}
	if res := st.get(context.Background(), "http://tee", clock, ok); res.err != nil || res.status != http.StatusOK {
		t.Fatalf("later caller result=%+v", res)
	}
}

func TestEHBPAttestationRateLimited(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	gw := newAttestationGateway(t, up.srv.URL, attestationGatewayOpts{})
	for i := 0; i < publicStatsRPM; i++ {
		if resp, body := getAttestation(t, gw); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status=%d body=%q", i, resp.StatusCode, body)
		}
	}
	resp, body := getAttestation(t, gw)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("status=%d retry-after=%q body=%q", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
}
