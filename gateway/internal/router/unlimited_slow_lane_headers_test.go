package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// The gateway holds a paced request for at most two minutes.
func TestUnlimitedPaceMaxWaitIsTwoMinutes(t *testing.T) {
	if unlimitedPaceMaxWait != 2*time.Minute {
		t.Fatalf("unlimitedPaceMaxWait = %s, want 2m", unlimitedPaceMaxWait)
	}
}

func TestSetUnlimitedPacedHeaders(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 700_000_000, time.UTC)
	for _, tc := range []struct {
		wait       time.Duration
		retryAfter string
		nextAdmit  string
	}{
		{0, "1", "2026-12-19T09:00:02Z"},
		{1500 * time.Millisecond, "2", "2026-12-19T09:00:03Z"},
		{120_500 * time.Millisecond, "121", "2026-12-19T09:02:02Z"},
		{time.Hour, "3600", "2026-12-19T10:00:01Z"},
	} {
		h := http.Header{}
		setUnlimitedPacedHeaders(h, tc.wait, now)
		if h.Get("Retry-After") != tc.retryAfter || h.Get(unlimitedNextAdmitHeader) != tc.nextAdmit {
			t.Fatalf("wait %s: Retry-After %q %s %q, want %q %q", tc.wait, h.Get("Retry-After"), unlimitedNextAdmitHeader, h.Get(unlimitedNextAdmitHeader), tc.retryAfter, tc.nextAdmit)
		}
	}
}

// A paced wait within the hold is served with no 429; a wait past it is a
// 429 at once with Retry-After = ceil(seconds) and X-Malibu-Next-Admit-At,
// on /v1/chat/completions, /v1/messages and /v1/responses.
func TestUnlimitedPacedHeldOrRetryAfterOnEveryEndpoint(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	for _, ep := range unlimitedEndpointBodies {
		t.Run(ep.name, func(t *testing.T) {
			e := newUnlimitedHarness(t, 4)
			e.srv.now = func() time.Time { return now }
			e.mu.Lock()
			e.paced, e.paceMs = 1, 25
			e.mu.Unlock()
			rec := e.doPath(ep.path, ep.body(unlimitedTestModel, "hi"), nil)
			if rec.Code != http.StatusOK || rec.Header().Get(unlimitedNextAdmitHeader) != "" {
				t.Fatalf("%s: a wait within the hold must be served: %d %v %s", ep.path, rec.Code, rec.Header(), rec.Body.String())
			}

			e.mu.Lock()
			e.paced, e.paceMs = 1, 120_500 // past the 2 minute hold
			e.mu.Unlock()
			start := time.Now()
			rec = e.doPath(ep.path, ep.body(unlimitedTestModel, "hi"), nil)
			if time.Since(start) > 30*time.Second {
				t.Fatalf("%s: a wait past the hold must answer at once", ep.path)
			}
			if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slow_lane_paced") ||
				rec.Header().Get("Retry-After") != "121" || rec.Header().Get(unlimitedNextAdmitHeader) != "2026-12-19T09:02:01Z" ||
				rec.Header().Get(unlimitedPriorityHeader) != unlimitedLaneSlow {
				t.Fatalf("%s: wait past the hold: %d %v %s", ep.path, rec.Code, rec.Header(), rec.Body.String())
			}
		})
	}
}

// The encrypted (EHBP) lane never holds: a paced admit is a 429 with the
// same Retry-After and X-Malibu-Next-Admit-At.
func TestUnlimitedPacedEHBPRetryAfter(t *testing.T) {
	teeIdentity, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	teeConfig, err := teeIdentity.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	teeFP := ehbp.ConfigFingerprint(teeConfig)
	teeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == ehbp.KeysPath {
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			w.Header().Set(ehbpKeyIDHeader, teeFP)
			_, _ = w.Write(teeConfig)
			return
		}
		t.Errorf("a paced request reached the TEE: %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer teeSrv.Close()

	coord := newOfflineCoordinator(t)
	coord.set(func(c *offlineCoordinator) { c.admitMode, c.paceMs = "paced", 396_009 })
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coord.srv.URL
		c.Coordinator.OperatorURL = coord.srv.URL
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: teeSrv.URL, APIKey: "tee-secret", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{{
				ID: "deepseek-v4.1-flash-uncensored-tee", UpstreamID: "deepseek-v4.1",
				MaxOutputTokens: 65536, ContextWindow: 131072,
				EHBPEnabled: true, EHBPUpstreamURL: teeSrv.URL,
			}},
		}
	}, func(s *Server) { srv = s })
	srv.now = func() time.Time { return now }
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-ehbp-paced", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	apiKey, _ := issueKey(t, store, cfg, "acct-ehbp-paced")
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()
	teeTransport, err := ehbp.NewTransport(gwSrv.URL, ehbp.WithKeysQuery("model=deepseek-v4.1-flash-uncensored-tee"))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-tee","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ehbpModelHeader, "deepseek-v4.1-flash-uncensored-tee")
	req.Header.Set(ehbpMaxTokensHeader, "1000")
	resp, err := (&http.Client{Transport: teeTransport}).Do(req)
	if err != nil {
		t.Fatalf("teeClient.Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), "plan_slow_lane_paced") ||
		resp.Header.Get("Retry-After") != "397" || resp.Header.Get(unlimitedNextAdmitHeader) != "2026-12-19T09:06:37Z" {
		t.Fatalf("EHBP paced: %d %v %s", resp.StatusCode, resp.Header, body)
	}
}
