package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	passTelemetryWindow          = time.Hour
	passTelemetryMaxAccountsTick = 500
	passTelemetryWriteTimeout    = 2 * time.Second
	passTelemetrySemSize         = 16
	passPaceUpstreamPath         = plansUpstreamPrefix + "pass/pace"
)

type passTelemetryWriter interface {
	RecordPassClientTelemetry(context.Context, storage.PassClientTelemetryRow) error
}
type passTelemetryPruner interface {
	PrunePassClientTelemetryRetention(context.Context, int, time.Time) (int64, error)
}
type passTelemetryReader interface {
	QueryPassTelemetryWindow(context.Context, int64, int64, int) ([]storage.PassAccountTelemetrySignals, error)
}

var uaFamilyTokens = [][2]string{
	{"claude-code", "claude-code"}, {"cursor", "cursor"}, {"codex", "codex"}, {"cline", "cline"}, {"aider", "aider"},
	{"anthropic", "anthropic-sdk"}, {"openai", "openai-sdk"}, {"python-httpx", "python-httpx"}, {"python-requests", "python-requests"},
	{"aiohttp", "python-aiohttp"}, {"go-http-client", "go-http"}, {"undici", "node"}, {"node", "node"}, {"curl/", "curl"},
	{"firefox/", "firefox"}, {"edg/", "edge"}, {"chrome/", "chrome"}, {"safari/", "safari"},
}

func hashClientSubnet(secret, rawIP string) string {
	secret = strings.TrimSpace(secret)
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if secret == "" || err != nil || addr.Zone() != "" {
		return ""
	}
	addr, bits := addr.Unmap(), 48
	if addr.Is4() {
		bits = 24
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("pass-subnet-v1:" + netip.PrefixFrom(addr, bits).Masked().String()))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func normalizeUAFamily(ua string) string {
	s := strings.ToLower(strings.TrimSpace(ua))
	if s == "" {
		return ""
	}
	for _, p := range uaFamilyTokens {
		if strings.Contains(s, p[0]) {
			return p[1]
		}
	}
	return "other"
}

func sanitizePassASN(raw string) string {
	s := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(raw)), "AS")
	if s == "" || len(s) > 12 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return ""
		}
	}
	return s
}

func (s *Server) extractPassASN(r *http.Request) string {
	if r == nil || !s.cfg.RouterBackend.PassAbuseScoring.TrustASNHeader || !s.requestFromTrustedProxy(r) {
		return ""
	}
	for _, h := range []string{"CF-Connecting-ASN", "X-Malibu-Client-ASN"} {
		if asn := sanitizePassASN(r.Header.Get(h)); asn != "" {
			return asn
		}
	}
	return ""
}

func (s *Server) passTelemetrySecret() string {
	if sec := strings.TrimSpace(s.cfg.RouterBackend.CacheKeySecret); sec != "" {
		return sec
	}
	return strings.TrimSpace(s.cfg.Auth.KeyHashSecret)
}

func requestHasToolLoop(chat chatRequest) bool {
	if len(chat.Messages) < 3 {
		return false
	}
	seen := map[string]struct{}{}
	for _, raw := range chat.Messages {
		var m struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(m.Role)) {
		case "assistant":
			for _, tc := range m.ToolCalls {
				if id := strings.TrimSpace(tc.ID); id != "" {
					seen[id] = struct{}{}
				}
			}
		case "tool":
			if _, ok := seen[strings.TrimSpace(m.ToolCallID)]; ok {
				return true
			}
		}
	}
	return false
}

func requestSessionMissing(r *http.Request, chat chatRequest) bool {
	if pck := bytes.TrimSpace(chat.PromptCacheKey); len(pck) > 2 && string(pck) != "null" {
		return false
	}
	if u := bytes.TrimSpace(chat.User); len(u) > 2 && string(u) != "null" {
		return false
	}
	if r != nil {
		for _, h := range []string{"X-Session-ID", "X-Conversation-ID", "X-Malibu-Session-ID"} {
			if strings.TrimSpace(r.Header.Get(h)) != "" {
				return false
			}
		}
	}
	return true
}

// ScorePassAccount scores [0,100] -> ""|"soft"|"deep"; shared-subnet is capped <=25 and never triggers alone.
func ScorePassAccount(sig storage.PassAccountTelemetrySignals, cfg config.PassAbuseScoringConfig) (int, string) {
	if sig.RequestCount <= 0 {
		return 0, ""
	}
	subnetPts, nonSubnet := 0, 0
	if cp := min(cfg.EffectiveSharedSubnetMaxPoints(), 25); sig.SharedSubnetPeers >= 2 && cp > 0 {
		subnetPts = min(sig.SharedSubnetPeers*8, cp)
	}
	if sig.DistinctSubnets >= 4 {
		nonSubnet += 25
	} else if sig.DistinctSubnets >= 2 {
		nonSubnet += 10
	}
	if sig.DistinctASNs >= 3 {
		nonSubnet += 15
	}
	if sig.DistinctUAFamilies >= 3 {
		nonSubnet += 15
	}
	if sig.RequestCount >= 6 && (sig.DistinctSubnets >= 2 || sig.DistinctASNs >= 2) {
		if float64(sig.SessionMissingCount)/float64(sig.RequestCount) >= 0.8 {
			nonSubnet += 15
		}
		if sig.AvgCacheRatioBps < 1000 && sig.ToolLoopCount < 2 {
			nonSubnet += 15
		}
	}
	if nonSubnet == 0 {
		return subnetPts, ""
	}
	score := subnetPts + nonSubnet
	if sig.ToolLoopCount >= 2 && sig.MonotonicGrowthRatio >= 0.5 && sig.AvgCacheRatioBps >= 3000 {
		score -= 20
	}
	score = min(max(score, 0), 100)
	if score >= cfg.EffectiveDeepThreshold() {
		return score, "deep"
	}
	if score >= cfg.EffectiveSoftThreshold() {
		return score, "soft"
	}
	return score, ""
}

func (s *Server) recordPassClientTelemetryAsync(row storage.PassClientTelemetryRow) {
	if s == nil || !s.cfg.RouterBackend.PassAbuseScoring.Enabled || row.SubnetHash == "" || s.passTelemetrySem == nil {
		return
	}
	tw, ok := s.store.(passTelemetryWriter)
	if !ok {
		return
	}
	select {
	case s.passTelemetrySem <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-s.passTelemetrySem }()
		leave, ok := s.EnterBackgroundWriter()
		if !ok {
			return
		}
		defer leave()
		ctx, cancel := context.WithTimeout(context.Background(), passTelemetryWriteTimeout)
		defer cancel()
		if err := tw.RecordPassClientTelemetry(ctx, row); err != nil {
			slog.Warn("pass telemetry insert failed", "error", err)
		}
	}()
}

func (s *Server) prunePassClientTelemetryRetention(ctx context.Context, budget time.Duration) {
	if s == nil {
		return
	}
	pruner, ok := s.store.(passTelemetryPruner)
	if !ok {
		return
	}
	if budget <= 0 {
		budget = 5 * time.Second
	}
	pCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if _, err := pruner.PrunePassClientTelemetryRetention(pCtx, s.cfg.RouterBackend.PassAbuseScoring.EffectiveRetentionHours(), s.now()); err != nil {
		slog.Warn("pass telemetry retention prune failed", "error", err)
	}
}

func (s *Server) startPassAbuseScorer() {
	if s == nil || !s.cfg.RouterBackend.PassAbuseScoring.Enabled {
		return
	}
	s.passAbuseMu.Lock()
	if s.passAbuseStop != nil {
		s.passAbuseMu.Unlock()
		return
	}
	stop := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	s.passAbuseStop, s.passAbuseCancel = stop, cancel
	s.passAbuseMu.Unlock()
	go func(stop <-chan struct{}, ctx context.Context, d time.Duration) {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				s.runPassAbuseScoreTick(ctx)
			case <-stop:
				return
			}
		}
	}(stop, ctx, s.cfg.RouterBackend.PassAbuseScoring.EffectiveInterval())
}

func (s *Server) stopPassAbuseScorer() {
	if s == nil {
		return
	}
	s.passAbuseMu.Lock()
	defer s.passAbuseMu.Unlock()
	if s.passAbuseCancel != nil {
		s.passAbuseCancel()
		s.passAbuseCancel = nil
	}
	if s.passAbuseStop != nil {
		close(s.passAbuseStop)
		s.passAbuseStop = nil
	}
}

// runPassAbuseScoreTick escalates to /internal/plans/pass/pace (NEVER revokes).
func (s *Server) runPassAbuseScoreTick(ctx context.Context) int {
	if s == nil || !s.cfg.RouterBackend.PassAbuseScoring.Enabled {
		return 0
	}
	r, ok := s.readStore().(passTelemetryReader)
	if !ok {
		if r, ok = s.store.(passTelemetryReader); !ok {
			return 0
		}
	}
	now := s.now().UTC()
	sigs, err := r.QueryPassTelemetryWindow(ctx, now.Add(-passTelemetryWindow).UnixMilli(), now.UnixMilli(), passTelemetryMaxAccountsTick)
	if err != nil {
		slog.Warn("pass abuse scorer query failed", "error", err)
		return 0
	}
	n := 0
	for _, sig := range sigs {
		if ctx.Err() != nil {
			return n
		}
		if _, tier := ScorePassAccount(sig, s.cfg.RouterBackend.PassAbuseScoring); tier != "" && s.postPassPaceTier(ctx, sig.AccountID, tier) == nil {
			n++
		}
	}
	return n
}

func (s *Server) postPassPaceTier(ctx context.Context, accountID, tier string) error {
	if tier != "soft" && tier != "deep" {
		return nil
	}
	rCtx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	body, _ := json.Marshal(map[string]string{"tier": tier})
	req, err := newInternalUpstreamRequest(rCtx, http.MethodPost, strings.TrimRight(s.coordinatorBuyerURL(), "/")+passPaceUpstreamPath, plansUpstreamPrefix, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	req.Header.Set(affiliateAccountHeader, accountID)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return &routedBillingHTTPError{Status: resp.StatusCode, Code: "pass_pace_escalation_failed", Message: "rejected"}
	}
	return nil
}
