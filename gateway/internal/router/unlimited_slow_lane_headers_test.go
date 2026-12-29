package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// The gateway holds a paced request for 210 s by default, and any
// configured hold stays under the 5 minute response-header idle timeout of
// agent clients; Retry-After never exceeds the 60 s agent clients accept.
func TestUnlimitedPaceMaxWaitDefaultAndBound(t *testing.T) {
	if unlimitedPaceMaxWait != 210*time.Second {
		t.Fatalf("unlimitedPaceMaxWait = %s, want 210s", unlimitedPaceMaxWait)
	}
	if max := time.Duration(config.MaxUnlimitedPaceMaxWaitSeconds) * time.Second; max > 4*time.Minute || unlimitedPaceMaxWait > max {
		t.Fatalf("hold bound %s must stay at least 60 s under 5 min and above the default", max)
	}
	if unlimitedPacedRetryAfterMax != 60*time.Second {
		t.Fatalf("unlimitedPacedRetryAfterMax = %s, want 60s", unlimitedPacedRetryAfterMax)
	}
	s := &Server{}
	if s.paceMaxWait() != unlimitedPaceMaxWait {
		t.Fatalf("unset config must use the default hold, got %s", s.paceMaxWait())
	}
	s.cfg.RouterBackend.UnlimitedPaceMaxWaitSeconds = 240
	if s.paceMaxWait() != 4*time.Minute {
		t.Fatalf("configured hold = %s, want 4m", s.paceMaxWait())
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
		{59_200 * time.Millisecond, "60", "2026-12-19T09:01:00Z"},
		{60 * time.Second, "60", "2026-12-19T09:01:01Z"},
		{60_001 * time.Millisecond, "60", "2026-12-19T09:01:01Z"},
		{120_500 * time.Millisecond, "60", "2026-12-19T09:02:02Z"},
		{time.Hour, "60", "2026-12-19T10:00:01Z"},
	} {
		h := http.Header{}
		setUnlimitedPacedHeaders(h, tc.wait, now)
		if h.Get(shouldRetryHeader) != "true" {
			t.Fatalf("wait %s: %s = %q, want true", tc.wait, shouldRetryHeader, h.Get(shouldRetryHeader))
		}
		if h.Get("Retry-After") != tc.retryAfter || h.Get(unlimitedNextAdmitHeader) != tc.nextAdmit {
			t.Fatalf("wait %s: Retry-After %q %s %q, want %q %q", tc.wait, h.Get("Retry-After"), unlimitedNextAdmitHeader, h.Get(unlimitedNextAdmitHeader), tc.retryAfter, tc.nextAdmit)
		}
	}
}

// A paced wait within the hold is served with no 429; a wait past it is
// held to the hold's end, admitted once more, then a 429 with Retry-After
// capped at 60, X-Should-Retry: true and the true X-Malibu-Next-Admit-At,
// on /v1/chat/completions, /v1/messages and /v1/responses.
func TestUnlimitedPacedHeldOrRetryAfterOnEveryEndpoint(t *testing.T) {
	old := unlimitedPaceMaxWait
	unlimitedPaceMaxWait = 300 * time.Millisecond
	t.Cleanup(func() { unlimitedPaceMaxWait = old })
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
			e.paced, e.paceMs, e.admits = 2, 120_500, 0 // past the hold
			e.mu.Unlock()
			start := time.Now()
			rec = e.doPath(ep.path, ep.body(unlimitedTestModel, "hi"), nil)
			if held := time.Since(start); held < unlimitedPaceMaxWait || held > unlimitedPaceMaxWait+10*time.Second {
				t.Fatalf("%s: a wait past the hold must be held for the whole hold, held %s", ep.path, held)
			}
			e.mu.Lock()
			admits := e.admits
			e.mu.Unlock()
			if admits != 2 {
				t.Fatalf("%s: admits = %d, want the first and one more at the hold's end", ep.path, admits)
			}
			if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slow_lane_paced") ||
				rec.Header().Get("Retry-After") != "60" || rec.Header().Get(shouldRetryHeader) != "true" ||
				rec.Header().Get(unlimitedNextAdmitHeader) != "2026-12-19T09:02:01Z" ||
				rec.Header().Get(unlimitedPriorityHeader) != unlimitedLaneSlow {
				t.Fatalf("%s: wait past the hold: %d %v %s", ep.path, rec.Code, rec.Header(), rec.Body.String())
			}
		})
	}
}

// The encrypted (EHBP) lane never holds: a paced admit is a 429 with the
// same capped Retry-After, X-Should-Retry: true and the true
// X-Malibu-Next-Admit-At.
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
		resp.Header.Get("Retry-After") != "60" || resp.Header.Get(shouldRetryHeader) != "true" ||
		resp.Header.Get(unlimitedNextAdmitHeader) != "2026-12-19T09:06:37Z" {
		t.Fatalf("EHBP paced: %d %v %s", resp.StatusCode, resp.Header, body)
	}
}

// Cold slow-lane requests of 31.6k and 168k fair-use units at the 400k/h
// pace (coordinator waits of 284.4 s and 25.2 min with no debt spreading)
// keep an agent retrying: every paced 429 carries Retry-After <= 60 and
// X-Should-Retry: true, and no request is held past the hold (210 s by
// default, scaled down here).
func TestUnlimitedColdPacedRequestsKeepAgentsRetrying(t *testing.T) {
	old := unlimitedPaceMaxWait
	unlimitedPaceMaxWait = 200 * time.Millisecond
	t.Cleanup(func() { unlimitedPaceMaxWait = old })
	if old > 4*time.Minute {
		t.Fatalf("default hold %s is over 4 min", old)
	}
	for _, tc := range []struct {
		name   string
		waitMs int64
	}{
		{"31.6k units", 31_600 * 3_600_000 / 400_000},
		{"168k units", 168_000 * 3_600_000 / 400_000},
	} {
		for _, ep := range unlimitedEndpointBodies {
			t.Run(tc.name+" "+ep.name, func(t *testing.T) {
				e := newUnlimitedHarness(t, 4)
				e.mu.Lock()
				e.paced, e.paceMs = 1000, tc.waitMs
				e.mu.Unlock()
				start := time.Now()
				rec := e.doPath(ep.path, ep.body(unlimitedTestModel, "hi"), nil)
				held := time.Since(start)
				if held > unlimitedPaceMaxWait+5*time.Second {
					t.Fatalf("held %s, past the %s hold", held, unlimitedPaceMaxWait)
				}
				ra, err := strconv.Atoi(rec.Header().Get("Retry-After"))
				if rec.Code != http.StatusTooManyRequests || err != nil || ra < 1 || ra > 60 ||
					rec.Header().Get(shouldRetryHeader) != "true" || rec.Header().Get(unlimitedNextAdmitHeader) == "" {
					t.Fatalf("%s: %d %v %s", ep.path, rec.Code, rec.Header(), rec.Body.String())
				}
			})
		}
	}
}

// X-Wait-For-Slot: false opts out of the hold on every endpoint: the paced
// 429 comes at once, still with Retry-After <= 60 and X-Should-Retry: true.
func TestUnlimitedPacedOptOutAnswersAtOnceOnEveryEndpoint(t *testing.T) {
	for _, ep := range unlimitedEndpointBodies {
		t.Run(ep.name, func(t *testing.T) {
			e := newUnlimitedHarness(t, 4)
			e.mu.Lock()
			e.paced, e.paceMs = 1000, 1_512_000
			e.mu.Unlock()
			start := time.Now()
			rec := e.doPath(ep.path, ep.body(unlimitedTestModel, "hi"), map[string]string{waitForSlotHeader: "false"})
			if time.Since(start) > 5*time.Second {
				t.Fatalf("%s: opt-out must not hold", ep.path)
			}
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" || rec.Header().Get(shouldRetryHeader) != "true" {
				t.Fatalf("%s: opt-out: %d %v %s", ep.path, rec.Code, rec.Header(), rec.Body.String())
			}
		})
	}
}

// A wait past the hold whose last admit at the hold's end succeeds is
// served (200, no paced headers), and router_backend.unlimited_pace_max_wait_s
// sets the hold.
func TestUnlimitedPacedLastAdmitAtHoldEndServedAndConfiguredHold(t *testing.T) {
	e := newUnlimitedHarness(t, 4)
	e.srv.cfg.RouterBackend.UnlimitedPaceMaxWaitSeconds = 1
	e.mu.Lock()
	e.paced, e.paceMs, e.admits = 1, 1_512_000, 0
	e.mu.Unlock()
	start := time.Now()
	rec := e.do(unlimitedTestModel, "hi", nil)
	held := time.Since(start)
	if rec.Code != http.StatusOK || rec.Header().Get(unlimitedNextAdmitHeader) != "" || rec.Header().Get(shouldRetryHeader) != "" {
		t.Fatalf("last admit at the hold's end must be served: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if held < 900*time.Millisecond || held > 6*time.Second {
		t.Fatalf("held %s, want about the configured 1 s", held)
	}
	e.mu.Lock()
	admits := e.admits
	e.mu.Unlock()
	if admits != 2 {
		t.Fatalf("admits = %d, want 2", admits)
	}
}

// The hold used is cut so that it, the Unlimited slot wait and a first-byte
// allowance (the first-token timeout, at most 60 s) fit 290 s after arrival
// (5 min client idle timeout less a margin). A long first-token timeout (a
// give-up bound, 300 s in some deployments) never turns the hold off.
func TestUnlimitedPaceHoldBudgetFitsClientHeaderTimeout(t *testing.T) {
	s := &Server{modelSlotWait: 10 * time.Second}
	for _, tc := range []struct {
		firstToken int
		maxWaitS   int
		want       time.Duration
	}{
		{0, 0, 210 * time.Second},   // derived first-token timeout (120 s)
		{120, 0, 210 * time.Second}, // default timeouts
		{300, 0, 210 * time.Second}, // long give-up bound
		{30, 0, 210 * time.Second},
		{120, 240, 220 * time.Second}, // 290 - 10 - 60
		{30, 240, 240 * time.Second},  // 290 - 10 - 30 = 250, capped by config
	} {
		s.cfg.Timeouts.FirstTokenSeconds = tc.firstToken
		s.cfg.RouterBackend.UnlimitedPaceMaxWaitSeconds = tc.maxWaitS
		got := s.paceHoldBudget()
		if got != tc.want {
			t.Fatalf("first_token_s %d, max wait %d: hold %s, want %s", tc.firstToken, tc.maxWaitS, got, tc.want)
		}
		if got < 2*time.Minute {
			t.Fatalf("hold %s below main's 2 min", got)
		}
		if total := got + s.modelSlotWait + min(s.policy().FirstTokenTimeout(), unlimitedPaceTTFBAllowance); total > unlimitedClientHeaderBudget {
			t.Fatalf("hold + slot + first-byte allowance = %s > %s", total, unlimitedClientHeaderBudget)
		}
	}
}

func captureSlogJSON(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestUnlimitedPacedRefusalLogsPlaintextDisconnectAndEHBP(t *testing.T) {
	// Plaintext 429 with opt-out and control characters in User-Agent.
	t.Run("plaintext_429", func(t *testing.T) {
		buf := captureSlogJSON(t)
		e := newUnlimitedHarness(t, 4)
		e.mu.Lock()
		e.paced, e.paceMs = 10, 120_500
		e.mu.Unlock()
		rec := e.doPath("/v1/chat/completions", unlimitedEndpointBodies[0].body(unlimitedTestModel, "hi"), map[string]string{
			waitForSlotHeader: "false",
			"User-Agent":      "claude-cli/1.2\r\n" + strings.Repeat("x", 150),
		})
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429: %s", rec.Code, rec.Body.String())
		}
		out := buf.String()
		for _, want := range []string{
			`"msg":"unlimited_paced_refusal"`,
			`"lane":"plaintext"`,
			`"outcome":"http_429"`,
			`"reported_retry_after_s":60`,
			`"retry_after_ms":120500`,
			`"wait_for_slot":false`,
			`"admit_attempts":0`,
			`"account_id":"`,
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("log missing %s: %s", want, out)
			}
		}
		if strings.Contains(out, `"user_agent"`) {
			t.Fatalf("user_agent must not be logged: %s", out)
		}
	})

	// Plaintext client disconnect mid-hold logs outcome=client_disconnect.
	t.Run("plaintext_disconnect", func(t *testing.T) {
		buf := captureSlogJSON(t)
		e := newUnlimitedHarness(t, 4)
		e.mu.Lock()
		e.paced, e.paceMs = 10, 5_000
		e.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		_ = e.doCtx(ctx, unlimitedTestModel, "hi", map[string]string{"User-Agent": "opencode/0.9"})
		out := buf.String()
		for _, want := range []string{
			`"msg":"unlimited_paced_refusal"`,
			`"lane":"plaintext"`,
			`"outcome":"client_disconnect"`,
			`"reported_retry_after_s":0`,
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("disconnect log missing %s: %s", want, out)
			}
		}
		if strings.Contains(out, `"user_agent"`) {
			t.Fatalf("disconnect log must not include user_agent: %s", out)
		}
	})

	// EHBP 429 logs lane=ehbp and outcome=http_429.
	t.Run("ehbp_429", func(t *testing.T) {
		buf := captureSlogJSON(t)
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
			http.NotFound(w, r)
		}))
		defer teeSrv.Close()
		coord := newOfflineCoordinator(t)
		coord.set(func(c *offlineCoordinator) { c.admitMode, c.paceMs = "paced", 396_009 })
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
		srv.now = func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC) }
		if err := store.CreateAccount(context.Background(), storage.Account{
			AccountID: "acct-ehbp-log", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
		}); err != nil {
			t.Fatal(err)
		}
		apiKey, _ := issueKey(t, store, cfg, "acct-ehbp-log")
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
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("EHBP status = %d, want 429", resp.StatusCode)
		}
		out := buf.String()
		for _, want := range []string{
			`"msg":"unlimited_paced_refusal"`,
			`"account_id":"acct-ehbp-log"`,
			`"lane":"ehbp"`,
			`"outcome":"http_429"`,
			`"reported_retry_after_s":60`,
			`"retry_after_ms":396009`,
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("EHBP log missing %s: %s", want, out)
			}
		}
		if strings.Contains(out, `"user_agent"`) {
			t.Fatalf("EHBP log must not include user_agent: %s", out)
		}
	})
}

func TestUnlimitedPacedLogRateLimiter(t *testing.T) {
	var lim unlimitedPacedLogLimiter
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for i := 0; i < pacedLogBurst; i++ {
		ok, sup := lim.allow("acct_rl", t0)
		if !ok || sup != 0 {
			t.Fatalf("burst call %d: got (%v, %d), want (true, 0)", i, ok, sup)
		}
	}
	for i := 0; i < 3; i++ {
		ok, sup := lim.allow("acct_rl", t0.Add(time.Second))
		if ok || sup != 0 {
			t.Fatalf("suppressed call %d: got (%v, %d), want (false, 0)", i, ok, sup)
		}
	}
	ok, sup := lim.allow("acct_rl", t0.Add(pacedLogRefillPeriod+time.Millisecond))
	if !ok || sup != 3 {
		t.Fatalf("after refill: got (%v, %d), want (true, 3)", ok, sup)
	}
	// Verify map stays bounded at pacedLogMaxAccounts.
	for i := 0; i < pacedLogMaxAccounts+25; i++ {
		lim.allow("acct_"+strconv.Itoa(i), t0.Add(time.Duration(i)*time.Millisecond))
	}
	lim.mu.Lock()
	n := len(lim.entries)
	lim.mu.Unlock()
	if n > pacedLogMaxAccounts {
		t.Fatalf("limiter map exceeded cap: got %d, max %d", n, pacedLogMaxAccounts)
	}
}

func TestPaceWaitDurationBackoffAndWakeMargin(t *testing.T) {
	// Default schedule: 2s -> 4s -> 5s + 50ms wake margin on repeated 2s busy retries.
	w1, s1 := paceWaitDuration(2*time.Second, 0)
	if w1 != 2*time.Second+50*time.Millisecond || s1 != 1 {
		t.Fatalf("busy streak 0: got (%s, %d), want (2.05s, 1)", w1, s1)
	}
	w2, s2 := paceWaitDuration(2*time.Second, s1)
	if w2 != 4*time.Second+50*time.Millisecond || s2 != 2 {
		t.Fatalf("busy streak 1: got (%s, %d), want (4.05s, 2)", w2, s2)
	}
	w3, s3 := paceWaitDuration(2*time.Second, s2)
	if w3 != 5*time.Second+50*time.Millisecond || s3 != 3 {
		t.Fatalf("busy streak 2: got (%s, %d), want (5.05s, 3)", w3, s3)
	}
	w4, s4 := paceWaitDuration(2*time.Second, s3)
	if w4 != 5*time.Second+50*time.Millisecond || s4 != 4 {
		t.Fatalf("busy streak 3 (capped): got (%s, %d), want (5.05s, 4)", w4, s4)
	}
	// Non-busy refill wait resets streak and keeps +50ms wake margin.
	w5, s5 := paceWaitDuration(45*time.Second, s4)
	if w5 != 45*time.Second+50*time.Millisecond || s5 != 0 {
		t.Fatalf("refill wait: got (%s, %d), want (45.05s, 0)", w5, s5)
	}
}

// Verify FIFO serialization of per-account slow-lane pace waiters:
// - Only the head waiter polls the coordinator (no thundering herd).
// - Waiters are admitted in FIFO order (w1 before w2).
// - A cancelled middle waiter leaves the queue cleanly without leaking slots.
func TestUnlimitedPaceWaitFIFOOrdering(t *testing.T) {
	var slots unlimitedSlots
	acct := "acct_fifo"

	t1, ok := slots.enterPaceWait(acct)
	if !ok {
		t.Fatal("t1 enterPaceWait failed")
	}
	t2, ok := slots.enterPaceWait(acct)
	if !ok {
		t.Fatal("t2 enterPaceWait failed")
	}
	t3, ok := slots.enterPaceWait(acct)
	if !ok {
		t.Fatal("t3 enterPaceWait failed")
	}

	deadline := time.Now().Add(5 * time.Second)

	// t1 is immediately head.
	waited1, ok1 := t1.waitForTurn(context.Background(), deadline)
	if waited1 || !ok1 {
		t.Fatalf("t1 waitForTurn = (%v, %v), want (false, true)", waited1, ok1)
	}

	// Cancel t2 (middle waiter) before t1 leaves; t2 must exit cleanly.
	ctx2, cancel2 := context.WithCancel(context.Background())
	t2Done := make(chan bool, 1)
	go func() {
		_, ok := t2.waitForTurn(ctx2, deadline)
		t2.leave()
		t2Done <- ok
	}()

	// t3 waits behind t1 (and initially t2).
	type t3Res struct {
		waited bool
		ok     bool
	}
	t3Done := make(chan t3Res, 1)
	go func() {
		w, ok := t3.waitForTurn(context.Background(), deadline)
		t3Done <- t3Res{w, ok}
	}()

	time.Sleep(15 * time.Millisecond)
	cancel2()
	if ok := <-t2Done; ok {
		t.Fatal("cancelled middle waiter t2 should not become head")
	}

	// t3 must still be blocked while t1 holds head.
	select {
	case r := <-t3Done:
		t.Fatalf("t3 woke while t1 still head: %+v", r)
	case <-time.After(20 * time.Millisecond):
	}

	// t1 exits -> t3 is immediately promoted.
	t1.leave()
	select {
	case r := <-t3Done:
		if !r.waited || !r.ok {
			t.Fatalf("t3 after t1 left: got %+v, want {waited:true ok:true}", r)
		}
	case <-time.After(time.Second):
		t.Fatal("t3 was not promoted after t1 left")
	}
	t3.leave()

	slots.mu.Lock()
	leaked := len(slots.accounts)
	slots.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked account entries after FIFO leave: %d", leaked)
	}
}

// End-to-end test: repeated busy-retry responses back off (instead of polling
// at a flat interval) and paced 429 error text references Retry-After and
// X-Malibu-Next-Admit-At.
func TestUnlimitedPaceBusyBackoffAndErrorCopy(t *testing.T) {
	oldMax := unlimitedPaceMaxWait
	oldThresh := unlimitedPaceBusyRetryThreshold
	oldBackoff := unlimitedPaceBusyBackoff
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceMaxWait = 2 * time.Second
	unlimitedPaceBusyRetryThreshold = 20 * time.Millisecond
	unlimitedPaceBusyBackoff = []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 100 * time.Millisecond}
	unlimitedPaceWakeMargin = 5 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceMaxWait = oldMax
		unlimitedPaceBusyRetryThreshold = oldThresh
		unlimitedPaceBusyBackoff = oldBackoff
		unlimitedPaceWakeMargin = oldMargin
	})

	e := newUnlimitedHarness(t, 4)
	e.mu.Lock()
	e.paced, e.paceMs = 3, 20 // 3 paced refusals (initial + 2 re-admits) then admit on 4th
	e.mu.Unlock()

	start := time.Now()
	rec := e.do(unlimitedTestModel, "hi", nil)
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after backoff retries, got %d %s", rec.Code, rec.Body.String())
	}
	// Expected sleeps: (20+5) + (60+5) + (100+5) = 195ms. Flat 20ms would be ~60ms.
	if elapsed < 150*time.Millisecond {
		t.Fatalf("busy-retry backoff did not apply: elapsed=%s, want >= 150ms", elapsed)
	}

	// Verify paced 429 message references Retry-After and X-Malibu-Next-Admit-At.
	e.mu.Lock()
	e.paced, e.paceMs = 10, 90_000
	e.mu.Unlock()
	rec = e.do(unlimitedTestModel, "hi", map[string]string{waitForSlotHeader: "false"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 with X-Wait-For-Slot: false, got %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Retry-After") || !strings.Contains(body, "X-Malibu-Next-Admit-At") || !strings.Contains(body, "https://malibu.tech/console/unlimited") {
		t.Fatalf("plan_slow_lane_paced message must reference Retry-After, X-Malibu-Next-Admit-At, and overflow URL: %s", body)
	}
}

// End-to-end FIFO test with two concurrent paced HTTP requests on the same
// account: while head sleeps, the second request does not hammer the
// coordinator; once head is admitted, the second request is promoted promptly.
func TestUnlimitedPaceConcurrentRequestsSerializedFIFO(t *testing.T) {
	oldMax := unlimitedPaceMaxWait
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceMaxWait = 2 * time.Second
	unlimitedPaceWakeMargin = 10 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceMaxWait = oldMax
		unlimitedPaceWakeMargin = oldMargin
	})

	e := newUnlimitedHarness(t, 4)
	e.mu.Lock()
	e.paced, e.paceMs = 2, 120 // both initial admits get paced (120ms); next 2 admits succeed
	e.mu.Unlock()

	var wg sync.WaitGroup
	codes := make([]int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		codes[0] = e.do(unlimitedTestModel, "req1", nil).Code
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		defer wg.Done()
		codes[1] = e.do(unlimitedTestModel, "req2", nil).Code
	}()
	wg.Wait()

	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Fatalf("both serialized FIFO requests must succeed: codes=%v", codes)
	}
	e.mu.Lock()
	admits := e.admits
	e.mu.Unlock()
	// Initial admit x2 (both paced) + re-admit x2 (both admitted) = 4 total admits.
	if admits != 4 {
		t.Fatalf("admits = %d, want 4 (no extra polling while queued)", admits)
	}
}

// Verify head cancellation promotes the waiting follower promptly and
// releases the routed slot on both the cancelled head and the promoted follower.
func TestUnlimitedPaceHeadCancelPromotesFollower(t *testing.T) {
	oldMax := unlimitedPaceMaxWait
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceMaxWait = 2 * time.Second
	unlimitedPaceWakeMargin = 10 * time.Millisecond
	t.Cleanup(func() {
		unlimitedPaceMaxWait = oldMax
		unlimitedPaceWakeMargin = oldMargin
	})

	// Verify head cancellation promotes the waiting follower promptly and probes
	// immediately instead of sleeping on its stale initial RetryAfter (5s).
	e := newUnlimitedHarness(t, 4)
	e.mu.Lock()
	e.paced, e.paceMs = 2, 5_000 // both initial admits get 5s paced; follower's post-promotion probe succeeds immediately
	e.mu.Unlock()

	ctxHead, cancelHead := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	var followerCode int
	var followerElapsed time.Duration
	go func() {
		defer wg.Done()
		_ = e.doCtx(ctxHead, unlimitedTestModel, "head", nil)
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		defer wg.Done()
		start := time.Now()
		followerCode = e.do(unlimitedTestModel, "follower", nil).Code
		followerElapsed = time.Since(start)
	}()
	time.Sleep(25 * time.Millisecond)
	cancelHead()
	wg.Wait()

	if followerCode != http.StatusOK {
		t.Fatalf("follower after head cancel: code=%d, want 200", followerCode)
	}
	if followerElapsed >= 500*time.Millisecond {
		t.Fatalf("follower waited %s after head cancel instead of probing promptly (stale 5s RetryAfter)", followerElapsed)
	}
	e.srv.unlimitedSlots.mu.Lock()
	leaked := len(e.srv.unlimitedSlots.accounts)
	e.srv.unlimitedSlots.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked unlimited slot entries after head cancel: %d", leaked)
	}
}

func TestClampUnlimitedRequestBudget(t *testing.T) {
	if got := clampUnlimitedRequestBudget(61*time.Minute, true, 0); got != 20*time.Minute {
		t.Fatalf("unlimited 61m elapsed=0: %s, want 20m", got)
	}
	if got := clampUnlimitedRequestBudget(61*time.Minute, true, time.Minute); got != 19*time.Minute {
		t.Fatalf("unlimited 61m elapsed=1m: %s, want 19m", got)
	}
	if got := clampUnlimitedRequestBudget(10*time.Minute, true, 15*time.Minute); got != 5*time.Minute {
		t.Fatalf("unlimited 10m elapsed=15m: %s, want 5m", got)
	}
	if got := clampUnlimitedRequestBudget(10*time.Minute, true, 25*time.Minute); got != 0 {
		t.Fatalf("unlimited 10m elapsed=25m: %s, want 0", got)
	}
	if got := clampUnlimitedRequestBudget(10*time.Minute, true, 0); got != 10*time.Minute {
		t.Fatalf("unlimited 10m elapsed=0: %s, want 10m", got)
	}
	if got := clampUnlimitedRequestBudget(61*time.Minute, false, 5*time.Minute); got != 61*time.Minute {
		t.Fatalf("paid 61m = %s, want 61m", got)
	}
}

func TestPaceWaitDurationForReason(t *testing.T) {
	oldMargin := unlimitedPaceWakeMargin
	unlimitedPaceWakeMargin = 50 * time.Millisecond
	t.Cleanup(func() { unlimitedPaceWakeMargin = oldMargin })

	// Busy reasons trigger backoff schedule (2s -> 4s -> 5s).
	for _, reason := range []string{"daily_boundary_open_hold", "slow_lane_inflight", "slow_lane_provisional"} {
		w1, s1 := paceWaitDurationForReason(2*time.Second, reason, 0)
		w2, s2 := paceWaitDurationForReason(2*time.Second, reason, s1)
		if w1 != 2050*time.Millisecond || w2 != 4050*time.Millisecond || s2 != 2 {
			t.Fatalf("reason %s: got (%s,%d) (%s,%d)", reason, w1, s1, w2, s2)
		}
	}

	// Real bucket/clock waits NEVER trigger busy backoff even when exactly 2s.
	for _, reason := range []string{"slow_lane_bucket", "slow_lane_clock"} {
		w1, s1 := paceWaitDurationForReason(2*time.Second, reason, 2)
		if w1 != 2050*time.Millisecond || s1 != 0 {
			t.Fatalf("reason %s at 2s: got (%s,%d), want (2.05s, 0)", reason, w1, s1)
		}
	}

	// Empty reason (older coordinator) falls back to retryAfter == 2s.
	w, s := paceWaitDurationForReason(2*time.Second, "", 1)
	if w != 4050*time.Millisecond || s != 2 {
		t.Fatalf("empty reason fallback: got (%s,%d), want (4.05s, 2)", w, s)
	}

	// Unknown reason string is rejected by normalizeInternalPaceReason.
	if got := normalizeInternalPaceReason("something_else"); got != "" {
		t.Fatalf("normalizeInternalPaceReason(something_else) = %q, want empty", got)
	}
}

func TestComputeUnlimitedPacedTimingCanonical(t *testing.T) {
	now := time.Date(2026, 12, 25, 14, 0, 0, 500_000_000, time.UTC)
	for _, tc := range []struct {
		wait   time.Duration
		wantMs int64
		wantS  int64
		wantAt string
	}{
		{0, 1000, 1, "2026-12-25T14:00:02Z"},
		{200 * time.Millisecond, 1000, 1, "2026-12-25T14:00:02Z"},
		{90_500 * time.Millisecond, 90_500, 60, "2026-12-25T14:01:31Z"},
		{2 * time.Hour, 3_600_000, 60, "2026-12-25T16:00:01Z"},
	} {
		got := computeUnlimitedPacedTiming(tc.wait, now)
		if got.retryAfterMs != tc.wantMs || got.retryAfterS != tc.wantS || got.nextAdmitAt != tc.wantAt {
			t.Fatalf("wait %s: got %+v, want ms=%d s=%d at=%s", tc.wait, got, tc.wantMs, tc.wantS, tc.wantAt)
		}
		h := http.Header{}
		setUnlimitedPacedHeaders(h, tc.wait, now)
		if h.Get(unlimitedNextAdmitHeader) != got.nextAdmitAt {
			t.Fatalf("wait %s: header %q != timing %q", tc.wait, h.Get(unlimitedNextAdmitHeader), got.nextAdmitAt)
		}
	}
}

func TestCallRoutedBillingJSONPaceReasonPropagation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		want     string
		wantWait time.Duration
		wantMsg  string
	}{
		{
			name:     "known_reason",
			body:     `{"error":{"type":"rate_limit_exceeded","code":"plan_slow_lane_paced","message":"paced","retry_after_ms":2000,"pace_reason":"daily_boundary_open_hold"}}`,
			want:     "daily_boundary_open_hold",
			wantWait: 2 * time.Second,
			wantMsg:  unlimitedPacedHTTPMessage(false),
		},
		{
			name:     "unknown_reason_normalized_empty",
			body:     `{"error":{"type":"rate_limit_exceeded","code":"plan_slow_lane_paced","message":"paced","retry_after_ms":2000,"pace_reason":"future_reason"}}`,
			want:     "",
			wantWait: 2 * time.Second,
			wantMsg:  unlimitedPacedHTTPMessage(false),
		},
		{
			name:     "absent_reason_older_coordinator",
			body:     `{"error":{"type":"rate_limit_exceeded","code":"plan_slow_lane_paced","message":"paced","retry_after_ms":3500}}`,
			want:     "",
			wantWait: 3500 * time.Millisecond,
			wantMsg:  unlimitedPacedHTTPMessage(false),
		},
		{
			name:     "overflow_declined_guidance",
			body:     `{"error":{"type":"rate_limit_exceeded","code":"plan_slow_lane_paced","message":"paced","retry_after_ms":4000,"overflow_declined":true}}`,
			want:     "",
			wantWait: 4 * time.Second,
			wantMsg:  unlimitedPacedHTTPMessage(true),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(coord.Close)
			s := &Server{}
			s.cfg.Coordinator.BuyerURL = coord.URL
			s.cfg.Coordinator.ServiceToken = "svc-tok"
			var out routedBillingAdmitResponse
			err := s.callRoutedBillingJSON(context.Background(), routedBillingAdmitPath, routedBillingAdmitRequest{AccountID: "acct", RequestID: "req"}, &out)
			if err == nil {
				t.Fatal("expected *routedBillingHTTPError, got nil")
			}
			if err.Code != "plan_slow_lane_paced" || err.PaceReason != tc.want || err.RetryAfter != tc.wantWait {
				t.Fatalf("got code=%q pace_reason=%q retry_after=%s; want pace_reason=%q retry_after=%s",
					err.Code, err.PaceReason, err.RetryAfter, tc.want, tc.wantWait)
			}
			if err.Message != tc.wantMsg {
				t.Fatalf("got message=%q, want %q", err.Message, tc.wantMsg)
			}
		})
	}
}

func TestUnlimitedPacedMessagesPreservedAcrossAdaptersAndSanitizer(t *testing.T) {
	now := time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name             string
		overflowDeclined bool
		wantHTTP         string
		wantSSE          string
	}{
		{
			name:             "default_enable_overflow",
			overflowDeclined: false,
			wantHTTP:         "Unlimited Plan slow lane is pacing requests after the 24h full-speed allowance; retry after Retry-After (see X-Malibu-Next-Admit-At for the full wait), or enable PAYG overflow at https://malibu.tech/console/unlimited to run immediately on credit balance.",
			wantSSE:          "Unlimited Plan slow lane is pacing requests after the 24h full-speed allowance; retry after retry_after_ms (see next_admit_at for the full wait), or enable PAYG overflow at https://malibu.tech/console/unlimited to run immediately on credit balance.",
		},
		{
			name:             "overflow_declined_top_up",
			overflowDeclined: true,
			wantHTTP:         "Unlimited Plan slow lane is pacing requests and your PAYG credit balance could not cover overflow; retry after Retry-After (see X-Malibu-Next-Admit-At for the full wait) or top up credits at https://malibu.tech/console/balance.",
			wantSSE:          "Unlimited Plan slow lane is pacing requests and your PAYG credit balance could not cover overflow; retry after retry_after_ms (see next_admit_at for the full wait) or top up credits at https://malibu.tech/console/balance.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unlimitedPacedHTTPMessage(tc.overflowDeclined); got != tc.wantHTTP {
				t.Fatalf("HTTP message mismatch:\ngot:  %q\nwant: %q", got, tc.wantHTTP)
			}
			if got := unlimitedPacedSSEMessageFor(tc.overflowDeclined); got != tc.wantSSE {
				t.Fatalf("SSE message mismatch:\ngot:  %q\nwant: %q", got, tc.wantSSE)
			}

			for _, msg := range []string{tc.wantHTTP, tc.wantSSE} {
				raw, err := json.Marshal(map[string]any{
					"error": map[string]any{
						"type":      "rate_limit_exceeded",
						"code":      "plan_slow_lane_paced",
						"message":   msg,
						"retryable": true,
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				outStatus, sanitized := sanitizeErrorEnvelopeWithOptions(http.StatusTooManyRequests, raw, sanitizeErrorOptions{
					AllowCoordExtras:      true,
					AllowUsage:            true,
					TrustGatewayCodes:     true,
					RemapAuthToBadGateway: false,
					PreserveAdapterFields: true,
				})
				if outStatus != http.StatusTooManyRequests {
					t.Fatalf("sanitize status = %d, want 429", outStatus)
				}
				var parsed struct {
					Error struct {
						Code      string `json:"code"`
						Message   string `json:"message"`
						Retryable bool   `json:"retryable"`
					} `json:"error"`
				}
				if err := json.Unmarshal(sanitized, &parsed); err != nil {
					t.Fatalf("unmarshal sanitized: %v (%s)", err, sanitized)
				}
				if parsed.Error.Code != "plan_slow_lane_paced" || !parsed.Error.Retryable || parsed.Error.Message != msg {
					t.Fatalf("sanitize mutated paced error: got=%+v wantMsg=%q", parsed.Error, msg)
				}
			}

			// Verify /v1/chat/completions, /v1/messages, and /v1/responses HTTP 429 paths.
			rawHTTP := func(w http.ResponseWriter) {
				setUnlimitedPacedHeaders(w.Header(), 90*time.Second, now)
				w.Header().Set(unlimitedPriorityHeader, unlimitedLaneSlow)
				writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "plan_slow_lane_paced", tc.wantHTTP)
			}

			chatRec := httptest.NewRecorder()
			rawHTTP(chatRec)
			if chatRec.Code != http.StatusTooManyRequests ||
				chatRec.Header().Get("Retry-After") != "60" ||
				chatRec.Header().Get(shouldRetryHeader) != "true" ||
				chatRec.Header().Get(unlimitedNextAdmitHeader) != "2026-12-25T15:01:30Z" ||
				!strings.Contains(chatRec.Body.String(), tc.wantHTTP) {
				t.Fatalf("chat 429 mismatch: code=%d hdr=%v body=%s", chatRec.Code, chatRec.Header(), chatRec.Body.String())
			}

			msgRec := httptest.NewRecorder()
			msgAdapter := newAnthropicMessagesAdapter(msgRec, "req-msg", func() time.Time { return now })
			rawHTTP(msgAdapter)
			msgAdapter.finish()
			var msgEnv struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(msgRec.Body.Bytes(), &msgEnv); err != nil {
				t.Fatalf("messages 429 unmarshal failed: %v body=%s", err, msgRec.Body.String())
			}
			if msgRec.Code != http.StatusTooManyRequests ||
				msgRec.Header().Get("Retry-After") != "60" ||
				msgRec.Header().Get(shouldRetryHeader) != "true" ||
				msgRec.Header().Get(unlimitedNextAdmitHeader) != "2026-12-25T15:01:30Z" ||
				msgEnv.Error.Message != tc.wantHTTP {
				t.Fatalf("messages 429 mismatch: code=%d hdr=%v msg=%q want=%q body=%s", msgRec.Code, msgRec.Header(), msgEnv.Error.Message, tc.wantHTTP, msgRec.Body.String())
			}

			respRec := httptest.NewRecorder()
			respAdapter := newResponsesAdapter(respRec, "req-resp", func() time.Time { return now })
			rawHTTP(respAdapter)
			respAdapter.finish()
			var respEnv struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(respRec.Body.Bytes(), &respEnv); err != nil {
				t.Fatalf("responses 429 unmarshal failed: %v body=%s", err, respRec.Body.String())
			}
			if respRec.Code != http.StatusTooManyRequests ||
				respRec.Header().Get("Retry-After") != "60" ||
				respRec.Header().Get(shouldRetryHeader) != "true" ||
				respRec.Header().Get(unlimitedNextAdmitHeader) != "2026-12-25T15:01:30Z" ||
				respEnv.Error.Message != tc.wantHTTP {
				t.Fatalf("responses 429 mismatch: code=%d hdr=%v msg=%q want=%q body=%s", respRec.Code, respRec.Header(), respEnv.Error.Message, tc.wantHTTP, respRec.Body.String())
			}
		})
	}

	if strings.Contains(unlimitedPacedHTTPMessageBase, "PAYG") || strings.Contains(unlimitedPacedHTTPMessageBase, "https://") {
		t.Fatalf("base (EHBP) paced message must not promise PAYG overflow: %q", unlimitedPacedHTTPMessageBase)
	}
	if !strings.Contains(unlimitedPacedHTTPMessageBase, "Retry-After") || !strings.Contains(unlimitedPacedHTTPMessageBase, "X-Malibu-Next-Admit-At") {
		t.Fatalf("base (EHBP) paced message must reference Retry-After and X-Malibu-Next-Admit-At: %q", unlimitedPacedHTTPMessageBase)
	}
	if !isSafeUpstreamErrorMessage(unlimitedPacedHTTPMessageBase) {
		t.Fatalf("base (EHBP) paced message failed sanitizer safety check: %q", unlimitedPacedHTTPMessageBase)
	}
}

func TestUnlimitedBudgetExhaustedBeforeDispatchClosesHold(t *testing.T) {
	e := newUnlimitedHarness(t, 4)
	t0 := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	var afterAdmitCalls int
	e.srv.now = func() time.Time {
		e.mu.Lock()
		admitted := e.admits > 0
		e.mu.Unlock()
		if admitted {
			afterAdmitCalls++
			// First post-admit call records admitCompletedAt; subsequent calls
			// jump past 20m so the pre-dispatch exhausted-budget guard fires.
			if afterAdmitCalls >= 2 {
				return t0.Add(21 * time.Minute)
			}
		}
		return t0
	}
	rec := e.do(unlimitedTestModel, "hi", nil)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("exhausted unlimited budget: status=%d body=%s, want 504", rec.Code, rec.Body.String())
	}
	e.mu.Lock()
	upCalls := len(e.classes[unlimitedTestModel])
	var lastReason string
	if len(e.closed) > 0 {
		lastReason = e.closed[len(e.closed)-1].SettleReason
	}
	e.mu.Unlock()
	if upCalls != 0 {
		t.Fatalf("expected 0 upstream calls when budget exhausted before dispatch, got %d", upCalls)
	}
	if lastReason != "unlimited_budget_exhausted" {
		t.Fatalf("close settle_reason = %q, want unlimited_budget_exhausted", lastReason)
	}
}
