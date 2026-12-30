package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type fakePassTelemetryReader struct {
	Store
	signals []storage.PassAccountTelemetrySignals
}

func (f fakePassTelemetryReader) QueryPassTelemetryWindow(_ context.Context, _, _ int64, _ int) ([]storage.PassAccountTelemetrySignals, error) {
	return f.signals, nil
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
	if requestHasToolLoop(chatRequest{Messages: []json.RawMessage{json.RawMessage(`{"role":"user","content":"hi"}`), json.RawMessage(`{"role":"assistant","tool_calls":[0]}`), json.RawMessage(`{"role":"tool","content":"x"}`)}}) {
		t.Fatal("unpaired tool loop")
	}
	if !requestHasToolLoop(chatRequest{Messages: []json.RawMessage{json.RawMessage(`{"role":"user","content":"hi"}`), json.RawMessage(`{"role":"assistant","tool_calls":[{"id":"c1"}]}`), json.RawMessage(`{"role":"tool","tool_call_id":"c1","content":"ok"}`)}}) {
		t.Fatal("paired tool loop")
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
	if sc, tr := ScorePassAccount(storage.PassAccountTelemetrySignals{AccountID: "ag", RequestCount: 12, DistinctSubnets: 4, DistinctASNs: 3, DistinctUAFamilies: 1, SharedSubnetPeers: 2, AvgCacheRatioBps: 7000, ToolLoopCount: 10, MonotonicGrowthRatio: 0.9}, cfg); tr != "" || sc >= 50 {
		t.Fatalf("agent: %d %q", sc, tr)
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
