package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type fakePassTelemetryReader struct {
	Store
	signals []storage.PassAccountTelemetrySignals
	queryFn func(ctx context.Context, sinceMs, untilMs int64, maxAccounts int) ([]storage.PassAccountTelemetrySignals, error)
}

func (f fakePassTelemetryReader) QueryPassTelemetryWindow(ctx context.Context, sinceMs, untilMs int64, maxAccounts int) ([]storage.PassAccountTelemetrySignals, error) {
	if f.queryFn != nil {
		return f.queryFn(ctx, sinceMs, untilMs, maxAccounts)
	}
	return f.signals, nil
}

type fakePassTelemetryWriter struct{ Store }

func (fakePassTelemetryWriter) RecordPassClientTelemetry(context.Context, storage.PassClientTelemetryRow) error {
	return nil
}

func intPtr(v int) *int { return &v }

func TestPassSubnetHashAndUAFamily(t *testing.T) {
	h1, h2 := hashClientSubnet("k", "203.0.113.10"), hashClientSubnet("k", "203.0.113.250")
	if h1 == "" || h1 != h2 || h1 == hashClientSubnet("k", "203.0.114.10") || strings.Contains(h1, "203.0.113") {
		t.Fatal("bad v4 /24")
	}
	if v6 := hashClientSubnet("k", "2001:db8:abcd:1::1"); v6 == "" || v6 != hashClientSubnet("k", "2001:db8:abcd:ffff::9") {
		t.Fatal("bad v6 /48")
	}
	if normalizeUAFamily("Claude-Code/1.2.3") != "claude-code" || normalizeUAFamily("X/9") != "other" {
		t.Fatal("bad ua")
	}
}

func TestNormalizeUAFamily(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "missing"},
		{"   \t  ", "missing"},
		{"Claude-Code/1.2.3", "claude-code"},
		{"curl/8.7.1", "curl"},
		{"CustomClient/1.0", "other"},
	} {
		if got := normalizeUAFamily(tc.in); got != tc.want {
			t.Fatalf("normalizeUAFamily(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRequestHasToolLoop(t *testing.T) {
	paired := func(toolContent string) chatRequest {
		return chatRequest{Messages: []json.RawMessage{
			json.RawMessage(`{"role":"user","content":"hi"}`),
			json.RawMessage(`{"role":"assistant","tool_calls":[{"id":"c1"}]}`),
			json.RawMessage(`{"role":"tool","tool_call_id":"c1","content":` + toolContent + `}`),
		}}
	}
	if requestHasToolLoop(paired(`"ok"`), 499) {
		t.Fatal("prompt below 500 must not count as tool loop")
	}
	if requestHasToolLoop(chatRequest{Messages: []json.RawMessage{
		json.RawMessage(`{"role":"user","content":"hi"}`),
		json.RawMessage(`{"role":"assistant","tool_calls":[0]}`),
		json.RawMessage(`{"role":"tool","content":"x"}`),
	}}, 600) {
		t.Fatal("unpaired tool loop must not count")
	}
	for _, empty := range []string{`""`, `"   "`, `null`, `[]`, `[{"type":"text","text":"   "}]`} {
		if requestHasToolLoop(paired(empty), 600) {
			t.Fatalf("empty tool content %s must not count as tool loop", empty)
		}
	}
	if !requestHasToolLoop(paired(`"ok"`), 500) {
		t.Fatal("paired tool loop with string content at 500 tokens must count")
	}
	if !requestHasToolLoop(paired(`[{"type":"text","text":"done"}]`), 750) {
		t.Fatal("paired tool loop with array text content must count")
	}
	if !requestHasToolLoop(paired(`["plain"]`), 750) {
		t.Fatal("paired tool loop with string array content must count")
	}
	if !requestHasToolLoop(paired(`[{"text":123,"content":"nested"}]`), 750) {
		t.Fatal("paired tool loop with non-string text and valid nested content must count")
	}
}

func TestRequestSessionMissing(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdrs map[string]string
		chat chatRequest
		want bool
	}{
		{"none", nil, chatRequest{}, true},
		{"short_header", map[string]string{"X-Session-ID": "abc1234"}, chatRequest{}, true},
		{"padded_short_header", map[string]string{"X-Conversation-ID": "  a b c d e f g  "}, chatRequest{}, true},
		{"null_header", map[string]string{"X-Malibu-Session-ID": "null"}, chatRequest{}, true},
		{"short_prompt_cache_key", nil, chatRequest{PromptCacheKey: json.RawMessage(`"1234567"`)}, true},
		{"quoted_null_user", nil, chatRequest{User: json.RawMessage(`"  null  "`)}, true},
		{"non_string_json_user", nil, chatRequest{User: json.RawMessage(`{"id":"1234567890"}`)}, true},
		{"valid_header", map[string]string{"X-Session-ID": "sess-1234"}, chatRequest{}, false},
		{"valid_prompt_cache_key", nil, chatRequest{PromptCacheKey: json.RawMessage(`"cache-key-1"`)}, false},
		{"valid_user", nil, chatRequest{User: json.RawMessage(`"user-9999"`)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			for k, v := range tc.hdrs {
				r.Header.Set(k, v)
			}
			if got := requestSessionMissing(r, tc.chat); got != tc.want {
				t.Fatalf("requestSessionMissing = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPassAbuseScoringRules(t *testing.T) {
	cfg := config.PassAbuseScoringConfig{Enabled: true, SoftScoreThreshold: 50, DeepScoreThreshold: 75, SharedSubnetMaxPoints: intPtr(25)}
	if sc, tr := ScorePassAccount(storage.PassAccountTelemetrySignals{AccountID: "nat", RequestCount: 20, DistinctSubnets: 1, DistinctASNs: 1, DistinctUAFamilies: 1, SharedSubnetPeers: 99, AvgCacheRatioBps: 6000}, cfg); sc > 25 || tr != "" {
		t.Fatalf("nat: %d %q", sc, tr)
	}
	z := cfg
	z.SharedSubnetMaxPoints = intPtr(0)
	if sc, _ := ScorePassAccount(storage.PassAccountTelemetrySignals{AccountID: "z", RequestCount: 10, DistinctSubnets: 2, SharedSubnetPeers: 10, AvgCacheRatioBps: 5000}, z); sc != 10 {
		t.Fatalf("zero cap: %d", sc)
	}
	if sc, tr := ScorePassAccount(storage.PassAccountTelemetrySignals{AccountID: "ab", RequestCount: 12, DistinctSubnets: 5, DistinctASNs: 4, DistinctUAFamilies: 4, SharedSubnetPeers: 3, SessionMissingCount: 12, AvgCacheRatioBps: 200, ToolLoopCount: 10, MonotonicGrowthRatio: 1}, cfg); tr != "deep" || sc < 75 {
		t.Fatalf("abuse: %d %q", sc, tr)
	}
	// High-subnet traffic must NOT receive the -20 coding-agent discount.
	if sc, tr := ScorePassAccount(storage.PassAccountTelemetrySignals{AccountID: "ag_hi_sub", RequestCount: 12, DistinctSubnets: 4, DistinctASNs: 3, DistinctUAFamilies: 1, SharedSubnetPeers: 2, AvgCacheRatioBps: 7000, ToolLoopCount: 10, MonotonicGrowthRatio: 0.9}, cfg); sc != 56 || tr != "soft" {
		t.Fatalf("high-subnet discount must be denied: %d %q", sc, tr)
	}
	// High-UA churn must NOT receive the -20 coding-agent discount.
	if sc, tr := ScorePassAccount(storage.PassAccountTelemetrySignals{AccountID: "ag_hi_ua", RequestCount: 12, DistinctSubnets: 2, DistinctASNs: 3, DistinctUAFamilies: 3, SharedSubnetPeers: 2, AvgCacheRatioBps: 7000, ToolLoopCount: 10, MonotonicGrowthRatio: 0.9}, cfg); sc != 56 || tr != "soft" {
		t.Fatalf("high-ua discount must be denied: %d %q", sc, tr)
	}
	// Legitimate coding agent with low subnet and UA churn gets the -20 discount.
	if sc, tr := ScorePassAccount(storage.PassAccountTelemetrySignals{AccountID: "ag_ok", RequestCount: 12, DistinctSubnets: 2, DistinctASNs: 3, DistinctUAFamilies: 2, SharedSubnetPeers: 2, SessionMissingCount: 10, AvgCacheRatioBps: 7000, ToolLoopCount: 3, MonotonicGrowthRatio: 0.6}, cfg); sc != 36 || tr != "" {
		t.Fatalf("legit agent discount: %d %q", sc, tr)
	}
}

func TestPassAbuseRegionalIngressExcludesSubnetHash(t *testing.T) {
	_, srv := newReadinessHarness(t, func(c *config.Config) {
		c.Proxy.TrustedCIDRs = []string{"172.30.250.2/32"}
		c.RouterBackend.CacheKeySecret = "secret-key"
		c.RouterBackend.PassAbuseScoring.Enabled = true
	})
	srv.now = func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) }

	regReq := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "172.30.250.2:443", "198.51.100.7", "regional", "")
	if row := srv.buildPassClientTelemetryRow(regReq, chatRequest{}, "acct-1", 600, 100); row.SubnetHash != "" {
		t.Fatalf("trusted regional ingress must record empty subnet_hash, got %q", row.SubnetHash)
	}

	spoofReq := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "203.0.113.99:443", "198.51.100.7", "regional", "")
	if row := srv.buildPassClientTelemetryRow(spoofReq, chatRequest{}, "acct-1", 600, 100); row.SubnetHash == "" {
		t.Fatal("untrusted peer spoofing regional header must still hash subnet")
	}

	directReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	directReq.RemoteAddr = "203.0.113.10:54321"
	if row := srv.buildPassClientTelemetryRow(directReq, chatRequest{}, "acct-1", 600, 100); row.SubnetHash == "" {
		t.Fatal("direct request must hash subnet")
	}
}

func TestPassAbuseTelemetryThrottleAndSemSize(t *testing.T) {
	if passTelemetrySemSize != 4 {
		t.Fatalf("passTelemetrySemSize = %d, want 4", passTelemetrySemSize)
	}
	srv := &Server{}
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if !srv.allowPassTelemetryRecord("a1", "sh1", "", "claude-code", base) {
		t.Fatal("first sample must be allowed")
	}
	if srv.allowPassTelemetryRecord("a1", "sh1", "", "claude-code", base.Add(14*time.Second)) {
		t.Fatal("identical sample within 15s must be throttled")
	}
	if srv.allowPassTelemetryRecord("a1", "sh1", "", "claude-code", base.Add(-2*time.Second)) {
		t.Fatal("minor out-of-order identical sample within 15s must be throttled")
	}
	if !srv.allowPassTelemetryRecord("a1", "sh2", "", "claude-code", base.Add(14*time.Second)) {
		t.Fatal("subnet change must bypass 15s throttle")
	}
	if !srv.allowPassTelemetryRecord("a1", "sh2", "13335", "claude-code", base.Add(14*time.Second)) {
		t.Fatal("ASN change must bypass 15s throttle")
	}
	if !srv.allowPassTelemetryRecord("a1", "sh2", "13335", "curl", base.Add(14*time.Second)) {
		t.Fatal("UA family change must bypass 15s throttle")
	}
	// Hard per-minute burst cap (4/min) blocks alternating UA/subnet bypass spam.
	if srv.allowPassTelemetryRecord("a1", "sh3", "15169", "node", base.Add(14*time.Second)) {
		t.Fatal("5th sample within 1m must be blocked by burst cap")
	}
	// Alternating UA right after a fresh minute must also stop once the tuple was seen within 15s.
	if !srv.allowPassTelemetryRecord("a2", "", "", "claude-code", base) {
		t.Fatal("a2 first sample must be allowed")
	}
	if !srv.allowPassTelemetryRecord("a2", "", "", "curl", base.Add(1*time.Second)) {
		t.Fatal("a2 unseen UA switch must be allowed")
	}
	if srv.allowPassTelemetryRecord("a2", "", "", "claude-code", base.Add(2*time.Second)) {
		t.Fatal("a2 alternating back to recently seen UA within 15s must be throttled")
	}
	// After 1m window rolls over, same tuple >15s later is allowed again and resets the burst counter.
	if !srv.allowPassTelemetryRecord("a1", "sh2", "13335", "curl", base.Add(61*time.Second)) {
		t.Fatal("sample after burst window and 15s interval must be allowed")
	}
	if !srv.allowPassTelemetryRecord("a1", "sh4", "13335", "curl", base.Add(62*time.Second)) {
		t.Fatal("second sample in rolled-over burst window must be allowed")
	}
	// Throttled samples must not acquire a semaphore slot.
	fullSem := &Server{
		cfg:              config.Default(),
		now:              func() time.Time { return base },
		passTelemetrySem: make(chan struct{}, passTelemetrySemSize),
		store:            fakePassTelemetryWriter{},
	}
	fullSem.cfg.RouterBackend.PassAbuseScoring.Enabled = true
	fullSem.cfg.RouterBackend.CacheKeySecret = "secret-key"
	if !fullSem.allowPassTelemetryRecord("a-sem", "", "", "claude-code", base) {
		t.Fatal("seed throttle entry")
	}
	for i := 0; i < passTelemetrySemSize; i++ {
		fullSem.passTelemetrySem <- struct{}{}
	}
	// Drain not blocked; simply verify throttled call returns cleanly without altering sem len.
	fullSem.recordPassClientTelemetryAsync(storage.PassClientTelemetryRow{
		AccountID: "a-sem", TimestampMs: base.Add(time.Second).UnixMilli(), UAFamily: "claude-code",
	})
	// Dropped samples on a full semaphore must roll back their throttle claim.
	fullSem.recordPassClientTelemetryAsync(storage.PassClientTelemetryRow{
		AccountID: "a-sem-drop", TimestampMs: base.Add(time.Second).UnixMilli(), UAFamily: "curl",
	})
	fullSem.passTelemetryThrottleMu.Lock()
	_, droppedExists := fullSem.passTelemetryThrottle["a-sem-drop"]
	fullSem.passTelemetryThrottleMu.Unlock()
	if droppedExists {
		t.Fatal("semaphore-dropped sample must roll back throttle claim")
	}
	if got := len(fullSem.passTelemetrySem); got != passTelemetrySemSize {
		t.Fatalf("sem len changed: got %d, want %d", got, passTelemetrySemSize)
	}
	// Rollover clears burst counter while retaining recent-tuple 15s suppression.
	if !srv.allowPassTelemetryRecord("a-roll", "", "", "claude-code", base.Add(55*time.Second)) {
		t.Fatal("seed a-roll")
	}
	if srv.allowPassTelemetryRecord("a-roll", "", "", "claude-code", base.Add(62*time.Second)) {
		t.Fatal("a-roll tuple within 15s must remain suppressed across burst rollover")
	}
	if !srv.allowPassTelemetryRecord("a-roll", "", "", "curl", base.Add(62*time.Second)) {
		t.Fatal("a-roll unseen tuple after rollover must be allowed")
	}
	// Fill map to max with stale entries (>1h) and verify eviction keeps map bounded.
	srv.passTelemetryThrottle = make(map[string]passTelemetrySampleState, passTelemetryThrottleMax)
	srv.passTelemetryLastSweep = time.Time{}
	stale := base.Add(-2 * time.Hour)
	for i := 0; i < passTelemetryThrottleMax; i++ {
		srv.passTelemetryThrottle[fmt.Sprintf("stale-%d", i)] = passTelemetrySampleState{lastRecorded: stale}
	}
	if !srv.allowPassTelemetryRecord("fresh", "sh", "", "missing", base) {
		t.Fatal("fresh entry must be accepted after evicting stale entries")
	}
	if len(srv.passTelemetryThrottle) > passTelemetryThrottleMax {
		t.Fatalf("throttle map exceeded max: %d", len(srv.passTelemetryThrottle))
	}
	// Fill map with fresh entries (<1h) and verify oldest-entry eviction keeps map bounded.
	srv.passTelemetryThrottle = make(map[string]passTelemetrySampleState, passTelemetryThrottleMax)
	for i := 0; i < passTelemetryThrottleMax; i++ {
		srv.passTelemetryThrottle[fmt.Sprintf("fresh-%d", i)] = passTelemetrySampleState{lastRecorded: base.Add(-time.Duration(i) * time.Millisecond)}
	}
	if !srv.allowPassTelemetryRecord("overflow", "sh", "", "missing", base) {
		t.Fatal("overflow entry must be accepted after oldest eviction")
	}
	if len(srv.passTelemetryThrottle) != passTelemetryThrottleMax {
		t.Fatalf("throttle map size = %d, want %d", len(srv.passTelemetryThrottle), passTelemetryThrottleMax)
	}
}

func TestPassAbuseScorerFenceAndStopWait(t *testing.T) {
	var hits atomic.Int32
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer coord.Close()
	cfg := config.Default()
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Coordinator.ServiceToken = "gw-tok"
	cfg.RouterBackend.PassAbuseScoring.Enabled = true
	cfg.RouterBackend.PassAbuseScoring.ScorerIntervalSeconds = 1
	badSig := []storage.PassAccountTelemetrySignals{{
		AccountID: "bad", RequestCount: 15, DistinctSubnets: 5, DistinctASNs: 4, DistinctUAFamilies: 4,
		SharedSubnetPeers: 4, SessionMissingCount: 15, AvgCacheRatioBps: 100,
	}}
	srv := &Server{
		cfg: cfg, client: coord.Client(), now: func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) },
		store: fakePassTelemetryReader{signals: badSig},
	}
	srv.replicationFence.fenced.Store(true)
	if n := srv.runPassAbuseScoreTick(context.Background()); n != 0 || hits.Load() != 0 {
		t.Fatalf("fenced tick must skip without posting: n=%d hits=%d", n, hits.Load())
	}
	srv.replicationFence.fenced.Store(false)
	// Non-2xx pace post must not increment n.
	if n := srv.runPassAbuseScoreTick(context.Background()); n != 0 || hits.Load() != 1 {
		t.Fatalf("failed post must return n=0 hits=1, got n=%d hits=%d", n, hits.Load())
	}

	// Verify per-POST replication-fence guard is held during each outbound POST and stopPassAbuseScorer waits cleanly.
	var fenceDuringPost atomic.Int64
	coordFence := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fenceDuringPost.Store(srv.replicationFence.bgInFlight.Load())
		_, _ = w.Write([]byte(`{}`))
	}))
	defer coordFence.Close()
	srv.cfg.Coordinator.BuyerURL = coordFence.URL
	srv.client = coordFence.Client()
	if n := srv.runPassAbuseScoreTick(context.Background()); n != 1 || fenceDuringPost.Load() != 1 || srv.replicationFence.bgInFlight.Load() != 0 {
		t.Fatalf("expected n=1 with bgInFlight=1 during POST and 0 after, got n=%d during=%d after=%d", n, fenceDuringPost.Load(), srv.replicationFence.bgInFlight.Load())
	}

	entered := make(chan struct{})
	var enteredOnce sync.Once
	var finished atomic.Bool
	srv.store = fakePassTelemetryReader{queryFn: func(ctx context.Context, _, _ int64, _ int) ([]storage.PassAccountTelemetrySignals, error) {
		enteredOnce.Do(func() { close(entered) })
		<-ctx.Done()
		time.Sleep(25 * time.Millisecond)
		finished.Store(true)
		return nil, ctx.Err()
	}}
	srv.startPassAbuseScorer()
	<-entered
	srv.stopPassAbuseScorer()
	if !finished.Load() {
		t.Fatal("stopPassAbuseScorer returned before in-flight tick finished")
	}
}

func TestPassAbuseScorerNeverRevokes(t *testing.T) {
	var paths, tiers []string
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if strings.Contains(strings.ToLower(r.URL.Path), "revoke") {
			t.Errorf("scorer MUST NEVER call revoke: %s", r.URL.Path)
		}
		var b struct {
			Tier string `json:"tier"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		tiers = append(tiers, b.Tier)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer coord.Close()
	cfg := config.Default()
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Coordinator.ServiceToken = "gw-tok"
	cfg.RouterBackend.PassAbuseScoring.Enabled = true
	srv := &Server{
		cfg: cfg, client: coord.Client(), now: func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) },
		store: fakePassTelemetryReader{signals: []storage.PassAccountTelemetrySignals{{
			AccountID: "bad", RequestCount: 15, DistinctSubnets: 5, DistinctASNs: 4, DistinctUAFamilies: 4,
			SharedSubnetPeers: 4, SessionMissingCount: 15, AvgCacheRatioBps: 100,
		}}},
	}
	if n := srv.runPassAbuseScoreTick(context.Background()); n != 1 || len(paths) != 1 || paths[0] != "/internal/plans/pass/pace" || tiers[0] != "deep" {
		t.Fatalf("unexpected scorer result: n=%d paths=%v tiers=%v", n, paths, tiers)
	}
}
