package buyer_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
	"github.com/rs/zerolog"
)

type recordingIntakeObserver struct {
	mu    sync.Mutex
	calls [][2]string
}

func (r *recordingIntakeObserver) Observe(rawModel, accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, [2]string{rawModel, accountID})
}

func (r *recordingIntakeObserver) snapshot() [][2]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][2]string(nil), r.calls...)
}

// SPEC-017 v0.2.1 §5.2b.2: only an authenticated (gateway-context) account
// that reaches model resolution and is not a demo subject feeds the
// aggregator; the raw requested string is passed through unchanged.
func TestIntakeHookObservesOnlyAuthenticatedUnmatchedRequests(t *testing.T) {
	registry := pool.NewRegistry(nil)
	obs := &recordingIntakeObserver{}
	server := buyer.NewServer(
		registry,
		zerolog.Nop(),
		time.Unix(1716768000, 0),
		buyer.WithGatewayServiceToken("gateway-secret"),
		buyer.WithRequireGatewayContext(true),
		buyer.WithIntakeObserver(obs),
		buyer.WithAutotuneFeeds(buyer.AutotuneFeeds{CandidateRowStatuses: map[string]string{"qwen3-8b": "listed"}}),
	)
	body := `{"model":"Qwen3-Coder-Next","messages":[{"role":"user","content":"hi"}]}`
	post := func(bearer, account string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if account != "" {
			req.Header.Set("X-MacProvider-Account", account)
		}
		rr := httptest.NewRecorder()
		server.Handler().ServeHTTP(rr, req)
		return rr
	}

	// Authenticated gateway context: observed with the raw string.
	if rr := post("gateway-secret", "acct_buyer_1"); rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "model_not_found") {
		t.Fatalf("status=%d body=%s, want 404 model_not_found", rr.Code, rr.Body.String())
	}
	// Demo subject: rejected as unmatched but never observed.
	post("gateway-secret", "demo:203.0.113.9")
	// Bare account header without the gateway bearer: no authenticated
	// account (the gateway context middleware refuses it), never observed.
	if rr := post("", "acct_buyer_2"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("bare account header: status=%d, want 401", rr.Code)
	}
	// Malformed body is rejected before model resolution: never observed.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{`))
	req.Header.Set("Authorization", "Bearer gateway-secret")
	req.Header.Set("X-MacProvider-Account", "acct_buyer_3")
	server.Handler().ServeHTTP(httptest.NewRecorder(), req)

	calls := obs.snapshot()
	if len(calls) != 1 || calls[0] != [2]string{"Qwen3-Coder-Next", "acct_buyer_1"} {
		t.Fatalf("observer calls = %v, want exactly the authenticated unmatched request", calls)
	}
}

func TestIntakeHookIsInertWithoutObserver(t *testing.T) {
	registry := pool.NewRegistry(nil)
	server := buyer.NewServer(registry, zerolog.Nop(), time.Unix(1716768000, 0), buyer.WithGatewayServiceToken("gateway-secret"), buyer.WithRequireGatewayContext(true), buyer.WithIntakeObserver(nil))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"x","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-secret")
	req.Header.Set("X-MacProvider-Account", "acct_buyer_1")
	rr := httptest.NewRecorder()
	server.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404", rr.Code)
	}
}

type panickingIntakeObserver struct{}

func (panickingIntakeObserver) Observe(string, string) { panic("aggregator bug") }

// SPEC-017 v0.2.1 §5.2b.2 items 1–4 at the buyer boundary: an
// operator-excluded account is never observed; a key that normalizes onto a
// listed or recommendable catalog row is never observed even when no
// provider serves it; an admission-rejected (listed-but-not-recommendable
// status such as "watch") row IS observed; and a panicking aggregator
// neither fails nor alters the buyer request.
func TestIntakeHookAppliesExclusionAndAdmittedCatalogPredicate(t *testing.T) {
	registry := pool.NewRegistry(nil)
	obs := &recordingIntakeObserver{}
	server := buyer.NewServer(
		registry,
		zerolog.Nop(),
		time.Unix(1716768000, 0),
		buyer.WithGatewayServiceToken("gateway-secret"),
		buyer.WithRequireGatewayContext(true),
		buyer.WithIntakeObserver(obs),
		buyer.WithIntakeExcludedAccounts([]string{" acct_keepwarm ", ""}),
		buyer.WithAutotuneFeeds(buyer.AutotuneFeeds{CandidateRowStatuses: map[string]string{
			billing.NormalizeModelKey("qwen/qwen3-coder-30b"): "listed",
			billing.NormalizeModelKey("meta/llama-3-8b"):      "recommendable",
			billing.NormalizeModelKey("acme/watched-1b"):      "watch",
		}}),
	)
	post := func(account, model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		req.Header.Set("X-MacProvider-Account", account)
		rr := httptest.NewRecorder()
		server.Handler().ServeHTTP(rr, req)
		return rr
	}
	post("acct_keepwarm", "Some-Unknown")             // excluded account: not observed
	post("cip_0123456789abcdef", "Some-Unknown")      // SPEC-036 verification account: not observed
	post("acct_buyer_1", "Qwen/Qwen3-Coder-30B")      // listed row (case-normalized): not observed
	post("acct_buyer_1", "meta/llama-3-8b")           // recommendable row: not observed
	post("acct_buyer_1", "acme/watched-1b")           // listed-but-not-admitted: observed
	rr := post("acct_buyer_1", "Some-Unknown\u009bX") // unknown: observed with the raw string
	if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "Some-Unknown") {
		t.Fatalf("unserved model response must not echo the buyer string: %d %s", rr.Code, rr.Body.String())
	}
	calls := obs.snapshot()
	want := [][2]string{{"acme/watched-1b", "acct_buyer_1"}, {"Some-Unknown\u009bX", "acct_buyer_1"}}
	if len(calls) != len(want) {
		t.Fatalf("observer calls = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("observer calls = %v, want %v", calls, want)
		}
	}

	// No admitted catalog loaded: nothing can be unmatched, nothing is observed.
	noCatalog := &recordingIntakeObserver{}
	bare := buyer.NewServer(registry, zerolog.Nop(), time.Unix(1716768000, 0), buyer.WithGatewayServiceToken("gateway-secret"), buyer.WithRequireGatewayContext(true), buyer.WithIntakeObserver(noCatalog))
	req0 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"anything","messages":[{"role":"user","content":"hi"}]}`))
	req0.Header.Set("Authorization", "Bearer gateway-secret")
	req0.Header.Set("X-MacProvider-Account", "acct_buyer_1")
	bare.Handler().ServeHTTP(httptest.NewRecorder(), req0)
	if len(noCatalog.snapshot()) != 0 {
		t.Fatalf("without an admitted catalog the hook must contribute nothing: %v", noCatalog.snapshot())
	}

	panicky := buyer.NewServer(registry, zerolog.Nop(), time.Unix(1716768000, 0), buyer.WithGatewayServiceToken("gateway-secret"), buyer.WithRequireGatewayContext(true), buyer.WithIntakeObserver(panickingIntakeObserver{}), buyer.WithAutotuneFeeds(buyer.AutotuneFeeds{CandidateRowStatuses: map[string]string{"qwen3-8b": "listed"}}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"x","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-secret")
	req.Header.Set("X-MacProvider-Account", "acct_buyer_1")
	rr = httptest.NewRecorder()
	panicky.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "model_not_found") {
		t.Fatalf("a panicking aggregator must not alter the buyer response: %d %s", rr.Code, rr.Body.String())
	}
}

type recordingFunnelMetrics struct {
	mu    sync.Mutex
	calls [][3]string
}

func (r *recordingFunnelMetrics) IncBuyerFunnelRejection(status, code, modelCategory string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, [3]string{status, code, modelCategory})
}

func TestBuyerFunnelRejectionsClassifyAndBoundLabels(t *testing.T) {
	registry := pool.NewRegistry(nil)
	fm := &recordingFunnelMetrics{}
	server := buyer.NewServer(
		registry,
		zerolog.Nop(),
		time.Unix(1716768000, 0),
		buyer.WithGatewayServiceToken("gateway-secret"),
		buyer.WithRequireGatewayContext(true),
		buyer.WithBuyerFunnelMetrics(fm),
		buyer.WithAutotuneFeeds(buyer.AutotuneFeeds{CandidateRowStatuses: map[string]string{
			billing.NormalizeModelKey("qwen/qwen3-8b"): "listed",
		}}),
	)
	post := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		req.Header.Set("X-MacProvider-Account", "acct_funnel_1")
		rr := httptest.NewRecorder()
		server.Handler().ServeHTTP(rr, req)
		return rr
	}
	if rr := post("qwen/qwen3-8b"); rr.Code != http.StatusNotFound {
		t.Fatalf("known unadvertised status=%d", rr.Code)
	}
	if rr := post("secret-custom-unmatched-model"); rr.Code != http.StatusNotFound {
		t.Fatalf("unmatched status=%d", rr.Code)
	}
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if len(fm.calls) != 2 ||
		fm.calls[0] != [3]string{"404", "model_not_found", "unadvertised_known"} ||
		fm.calls[1] != [3]string{"404", "model_not_found", "unmatched_catalog"} {
		t.Fatalf("unexpected funnel calls=%v", fm.calls)
	}
}

func TestClassifyNotFoundModelCategoryBoundsAndEmptyCatalog(t *testing.T) {
	registry := pool.NewRegistry(nil)
	fmEmpty := &recordingFunnelMetrics{}
	bare := buyer.NewServer(
		registry,
		zerolog.Nop(),
		time.Unix(1716768000, 0),
		buyer.WithGatewayServiceToken("gateway-secret"),
		buyer.WithRequireGatewayContext(true),
		buyer.WithBuyerFunnelMetrics(fmEmpty),
	)
	post := func(srv *buyer.Server, model string) {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		req.Header.Set("X-MacProvider-Account", "acct_funnel_empty")
		srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}
	// Empty CandidateRowStatuses falls back cleanly to static public allowlist.
	post(bare, "glm-5.3-uncensored")
	post(bare, "unknown-bare-model")
	post(bare, strings.Repeat("x", 300))

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			post(bare, "glm-5.3-uncensored")
		}()
	}
	wg.Wait()

	fmEmpty.mu.Lock()
	defer fmEmpty.mu.Unlock()
	if len(fmEmpty.calls) != 11 ||
		fmEmpty.calls[0] != [3]string{"404", "model_not_found", "unadvertised_known"} ||
		fmEmpty.calls[1] != [3]string{"404", "model_not_found", "other"} ||
		fmEmpty.calls[2] != [3]string{"404", "model_not_found", "unmatched_catalog"} {
		t.Fatalf("unexpected empty-catalog funnel calls=%v", fmEmpty.calls)
	}
	for i, c := range fmEmpty.calls[3:] {
		if c != [3]string{"404", "model_not_found", "unadvertised_known"} {
			t.Fatalf("concurrent empty-catalog call %d=%v, want unadvertised_known", i, c)
		}
	}
}

func TestCapacityShedFunnelCountOnce(t *testing.T) {
	registry := pool.NewRegistry(nil)
	registry.Register(&pool.Provider{
		ProviderID:       "p-cap-1",
		AssignedID:       "s-cap-1",
		ModelID:          "glm-5.3-flash-uncensored",
		State:            pool.StateReady,
		Tier:             pool.TierPinned,
		MaxContextTokens: 20000,
		MaxConcurrency:   1,
		SlotsTotal:       1,
		SlotsFree:        1,
		InferencePath:    pool.InferencePathWSTunneled,
		LastHeartbeatAt:  time.Now().UTC(),
		ConnectedAt:      time.Now().UTC(),
		TrustedPoolV1:    true,
	}, nil)
	fm := &recordingFunnelMetrics{}
	server := buyer.NewServer(
		registry,
		zerolog.Nop(),
		time.Now().UTC(),
		buyer.WithGatewayServiceToken("gateway-secret"),
		buyer.WithRequireGatewayContext(true),
		buyer.WithBuyerFunnelMetrics(fm),
		buyer.WithRelay(func(context.Context, pool.Provider, string, []byte, bool) (*providerws.RelayStream, error) {
			return nil, providerws.ErrRelayBackpressure
		}, 5*time.Second),
	)
	for _, stream := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"zai-org/glm-5.3-flash-uncensored","messages":[{"role":"user","content":"hi"}],"stream":`+map[bool]string{false: "false", true: "true"}[stream]+`}`,
		))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		req.Header.Set("X-MacProvider-Account", "acct_cap_once")
		req.Header.Set("X-MacProvider-Capacity-Shed-429", "1")
		rr := httptest.NewRecorder()
		server.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("stream=%v status=%d body=%s, want 429", stream, rr.Code, rr.Body.String())
		}
	}
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if len(fm.calls) != 2 ||
		fm.calls[0] != [3]string{"429", "no_provider_available", "other"} ||
		fm.calls[1] != [3]string{"429", "no_provider_available", "other"} {
		t.Fatalf("expected exactly one capacity_shed 429 count per request (non-stream + stream), got %v", fm.calls)
	}
}
