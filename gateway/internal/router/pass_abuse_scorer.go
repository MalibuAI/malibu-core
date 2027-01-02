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
	"math"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	passTelemetryWindow           = time.Hour
	passTelemetryMaxAccountsTick  = 500
	passTelemetryWriteTimeout     = 2 * time.Second
	passTelemetryTickTimeout      = 30 * time.Second
	passPacePostTimeout           = 5 * time.Second
	passTelemetrySemSize          = 4
	passTelemetryThrottleInterval = 15 * time.Second
	passTelemetryBurstWindow      = time.Minute
	passTelemetryMaxPerMinute     = 4
	passTelemetryMaxTuplesTracked = 8
	passTelemetryThrottleMax      = 4096
	passTelemetryThrottleTTL      = time.Hour
	passTelemetrySweepCooldown    = time.Minute
	passTelemetryMinToolPromptTok = 500
	passSessionMinNonSpaceChars   = 8
	passPaceUpstreamPath          = plansUpstreamPrefix + "pass/pace"
)

type passTelemetryTuple struct {
	subnetHash string
	asn        string
	uaFamily   string
}

type passTelemetryTupleEntry struct {
	tuple passTelemetryTuple
	last  time.Time
}

type passTelemetrySampleState struct {
	gen          uint64
	lastRecorded time.Time
	windowStart  time.Time
	windowCount  int
	seen         [passTelemetryMaxTuplesTracked]passTelemetryTupleEntry
	seenLen      int
	seenNext     int
}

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
		return "missing"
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

func clampCacheRatioBps(promptTok, cachedTok int64) int {
	if promptTok <= 0 || cachedTok <= 0 {
		return 0
	}
	if cachedTok >= promptTok {
		return 10000
	}
	return int((cachedTok * 10000) / promptTok)
}

func (s *Server) buildPassClientTelemetryRow(r *http.Request, chat chatRequest, accountID string, promptTok, cachedTok int64) storage.PassClientTelemetryRow {
	subnetHash := ""
	if r != nil && !s.isTrustedRegionalIngress(r) {
		subnetHash = hashClientSubnet(s.passTelemetrySecret(), s.clientIP(r))
	}
	ua := ""
	if r != nil {
		ua = r.UserAgent()
	}
	return storage.PassClientTelemetryRow{
		AccountID:      strings.TrimSpace(accountID),
		TimestampMs:    s.now().UTC().UnixMilli(),
		SubnetHash:     subnetHash,
		ASN:            s.extractPassASN(r),
		UAFamily:       normalizeUAFamily(ua),
		HasToolLoop:    requestHasToolLoop(chat, promptTok),
		CacheRatioBps:  clampCacheRatioBps(promptTok, cachedTok),
		PromptTokens:   promptTok,
		SessionMissing: requestSessionMissing(r, chat),
	}
}

func toolContentNonEmpty(raw json.RawMessage, depth int) bool {
	if depth > 2 {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '"':
		var s string
		return json.Unmarshal(trimmed, &s) == nil && strings.TrimSpace(s) != ""
	case '[':
		var parts []json.RawMessage
		if json.Unmarshal(trimmed, &parts) != nil {
			return false
		}
		for _, part := range parts {
			pt := bytes.TrimSpace(part)
			if len(pt) == 0 {
				continue
			}
			switch pt[0] {
			case '"':
				var ps string
				if json.Unmarshal(pt, &ps) == nil && strings.TrimSpace(ps) != "" {
					return true
				}
			case '{':
				var obj struct {
					Text    json.RawMessage `json:"text"`
					Content json.RawMessage `json:"content"`
				}
				if json.Unmarshal(pt, &obj) == nil {
					if t := bytes.TrimSpace(obj.Text); len(t) > 0 && t[0] == '"' {
						var ts string
						if json.Unmarshal(t, &ts) == nil && strings.TrimSpace(ts) != "" {
							return true
						}
					}
					if toolContentNonEmpty(obj.Content, depth+1) {
						return true
					}
				}
			}
		}
		return false
	default:
		return false
	}
}

// keepToolLoopShape records the message shape requestHasToolLoop reads, so
// the Pass telemetry of a committed stream stays the same once forgetPrompt
// drops Messages.
func (c *chatRequest) keepToolLoopShape() {
	if c.toolLoopKnown {
		return
	}
	c.toolLoop = requestHasToolLoop(*c, math.MaxInt64)
	c.toolLoopKnown = true
}

func requestHasToolLoop(chat chatRequest, promptTok int64) bool {
	if chat.toolLoopKnown {
		return promptTok >= passTelemetryMinToolPromptTok && chat.toolLoop
	}
	if promptTok < passTelemetryMinToolPromptTok || len(chat.Messages) < 3 {
		return false
	}
	seen := map[string]struct{}{}
	for _, raw := range chat.Messages {
		var m struct {
			Role       string          `json:"role"`
			ToolCallID string          `json:"tool_call_id"`
			Content    json.RawMessage `json:"content"`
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
			if _, ok := seen[strings.TrimSpace(m.ToolCallID)]; ok && toolContentNonEmpty(m.Content, 0) {
				return true
			}
		}
	}
	return false
}

func hasValidSessionID(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "null") {
		return false
	}
	nonSpace := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			nonSpace++
			if nonSpace >= passSessionMinNonSpaceChars {
				return true
			}
		}
	}
	return false
}

func jsonSessionIDValid(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return false
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return false
	}
	return hasValidSessionID(s)
}

func requestSessionMissing(r *http.Request, chat chatRequest) bool {
	if jsonSessionIDValid(chat.PromptCacheKey) || jsonSessionIDValid(chat.User) {
		return false
	}
	if r != nil {
		for _, h := range []string{"X-Session-ID", "X-Conversation-ID", "X-Malibu-Session-ID"} {
			if hasValidSessionID(r.Header.Get(h)) {
				return false
			}
		}
	}
	return true
}

// ScorePassAccount computes a passive abuse heuristic in [0,100] -> ""|"soft"|"deep".
// Client-supplied headers (User-Agent, session IDs) and message tool-call structure are
// unauthenticated passive observations, not proof of identity. Shared-subnet points are
// capped at <=25 and never trigger alone; the -20 coding-agent discount is restricted to
// high-cache, monotonic, multi-tool traffic with low subnet and UA churn. The scorer only
// escalates pacing tiers and never revokes accounts.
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
	if sig.AvgCacheRatioBps >= 5000 && sig.ToolLoopCount >= 3 && sig.MonotonicGrowthRatio >= 0.5 && sig.DistinctSubnets <= 2 && sig.DistinctUAFamilies <= 2 {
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

func (s *Server) allowPassTelemetryRecord(accountID, subnetHash, asn, uaFamily string, now time.Time) bool {
	_, _, _, ok := s.tryClaimPassTelemetrySlot(accountID, subnetHash, asn, uaFamily, now)
	return ok
}

func (s *Server) tryClaimPassTelemetrySlot(accountID, subnetHash, asn, uaFamily string, now time.Time) (passTelemetrySampleState, bool, uint64, bool) {
	s.passTelemetryThrottleMu.Lock()
	defer s.passTelemetryThrottleMu.Unlock()
	if s.passTelemetryThrottle == nil {
		s.passTelemetryThrottle = make(map[string]passTelemetrySampleState)
	}
	tuple := passTelemetryTuple{subnetHash: subnetHash, asn: asn, uaFamily: uaFamily}
	prev, ok := s.passTelemetryThrottle[accountID]
	if ok {
		next := prev
		// Hard per-account burst cap (4/min) regardless of attribute changes,
		// preventing alternating UA/ingress spam from bypassing throttling or
		// flushing the 200-row scoring window.
		winElapsed := now.Sub(next.windowStart)
		if next.windowStart.IsZero() || winElapsed >= passTelemetryBurstWindow || winElapsed <= -passTelemetryBurstWindow {
			next.windowStart = now
			next.windowCount = 0
		} else if next.windowCount >= passTelemetryMaxPerMinute {
			return prev, true, 0, false
		}
		// Suppress duplicate tuples seen within +/-15s (handles minor out-of-order timestamps).
		matchIdx := -1
		for i := 0; i < next.seenLen; i++ {
			if next.seen[i].tuple == tuple {
				matchIdx = i
				elapsed := now.Sub(next.seen[i].last)
				if elapsed > -passTelemetryThrottleInterval && elapsed < passTelemetryThrottleInterval {
					return prev, true, 0, false
				}
				break
			}
		}
		if matchIdx >= 0 {
			if now.After(next.seen[matchIdx].last) {
				next.seen[matchIdx].last = now
			}
		} else {
			next.seen[next.seenNext] = passTelemetryTupleEntry{tuple: tuple, last: now}
			next.seenNext = (next.seenNext + 1) % passTelemetryMaxTuplesTracked
			if next.seenLen < passTelemetryMaxTuplesTracked {
				next.seenLen++
			}
		}
		if now.After(next.lastRecorded) {
			next.lastRecorded = now
		}
		next.windowCount++
		next.gen++
		s.passTelemetryThrottle[accountID] = next
		return prev, true, next.gen, true
	}
	if len(s.passTelemetryThrottle) >= passTelemetryThrottleMax {
		if s.passTelemetryLastSweep.IsZero() || now.Sub(s.passTelemetryLastSweep) >= passTelemetrySweepCooldown {
			s.passTelemetryLastSweep = now
			for k, st := range s.passTelemetryThrottle {
				if now.Sub(st.lastRecorded) > passTelemetryThrottleTTL {
					delete(s.passTelemetryThrottle, k)
				}
			}
		}
		if len(s.passTelemetryThrottle) >= passTelemetryThrottleMax {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, st := range s.passTelemetryThrottle {
				if first || st.lastRecorded.Before(oldestTime) {
					oldestKey, oldestTime, first = k, st.lastRecorded, false
				}
			}
			if !first {
				delete(s.passTelemetryThrottle, oldestKey)
			}
		}
	}
	var st passTelemetrySampleState
	st.gen = 1
	st.lastRecorded = now
	st.windowStart = now
	st.windowCount = 1
	st.seen[0] = passTelemetryTupleEntry{tuple: tuple, last: now}
	st.seenLen = 1
	st.seenNext = 1 % passTelemetryMaxTuplesTracked
	s.passTelemetryThrottle[accountID] = st
	return passTelemetrySampleState{}, false, st.gen, true
}

func (s *Server) rollbackPassTelemetrySlot(accountID string, prev passTelemetrySampleState, existed bool, claimedGen uint64) {
	s.passTelemetryThrottleMu.Lock()
	defer s.passTelemetryThrottleMu.Unlock()
	if s.passTelemetryThrottle == nil {
		return
	}
	cur, ok := s.passTelemetryThrottle[accountID]
	if !ok || cur.gen != claimedGen {
		return
	}
	if existed {
		s.passTelemetryThrottle[accountID] = prev
		return
	}
	delete(s.passTelemetryThrottle, accountID)
}

func (s *Server) recordPassClientTelemetryFromRequest(r *http.Request, chat chatRequest, accountID string, promptTok, cachedTok int64) {
	if s == nil || !s.cfg.RouterBackend.PassAbuseScoring.Enabled || s.passTelemetrySem == nil {
		return
	}
	acct := strings.TrimSpace(accountID)
	if acct == "" {
		return
	}
	tw, ok := s.store.(passTelemetryWriter)
	if !ok {
		return
	}
	regional := r != nil && s.isTrustedRegionalIngress(r)
	subnetHash := ""
	if r != nil && !regional {
		subnetHash = hashClientSubnet(s.passTelemetrySecret(), s.clientIP(r))
		if subnetHash == "" {
			return
		}
	}
	asn := strings.TrimSpace(s.extractPassASN(r))
	ua := ""
	if r != nil {
		ua = r.UserAgent()
	}
	uaFamily := normalizeUAFamily(ua)
	now := s.now().UTC()
	tsMs := now.UnixMilli()
	if tsMs <= 0 {
		return
	}
	prev, existed, gen, allowed := s.tryClaimPassTelemetrySlot(acct, subnetHash, asn, uaFamily, now)
	if !allowed {
		return
	}
	select {
	case s.passTelemetrySem <- struct{}{}:
	default:
		s.rollbackPassTelemetrySlot(acct, prev, existed, gen)
		return
	}
	row := storage.PassClientTelemetryRow{
		AccountID:      acct,
		TimestampMs:    tsMs,
		SubnetHash:     subnetHash,
		ASN:            asn,
		UAFamily:       uaFamily,
		HasToolLoop:    requestHasToolLoop(chat, promptTok),
		CacheRatioBps:  clampCacheRatioBps(promptTok, cachedTok),
		PromptTokens:   promptTok,
		SessionMissing: requestSessionMissing(r, chat),
	}
	go s.writePassTelemetryRow(tw, row)
}

func (s *Server) recordPassClientTelemetryAsync(row storage.PassClientTelemetryRow) {
	if s == nil || !s.cfg.RouterBackend.PassAbuseScoring.Enabled || s.passTelemetrySem == nil {
		return
	}
	row.AccountID = strings.TrimSpace(row.AccountID)
	row.SubnetHash = strings.TrimSpace(row.SubnetHash)
	row.ASN = strings.TrimSpace(row.ASN)
	row.UAFamily = strings.TrimSpace(row.UAFamily)
	if row.AccountID == "" || row.TimestampMs <= 0 {
		return
	}
	tw, ok := s.store.(passTelemetryWriter)
	if !ok {
		return
	}
	prev, existed, gen, allowed := s.tryClaimPassTelemetrySlot(row.AccountID, row.SubnetHash, row.ASN, row.UAFamily, s.now().UTC())
	if !allowed {
		return
	}
	select {
	case s.passTelemetrySem <- struct{}{}:
	default:
		s.rollbackPassTelemetrySlot(row.AccountID, prev, existed, gen)
		return
	}
	go s.writePassTelemetryRow(tw, row)
}

func (s *Server) writePassTelemetryRow(tw passTelemetryWriter, row storage.PassClientTelemetryRow) {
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
	for {
		s.passAbuseMu.Lock()
		if s.passAbuseStop != nil {
			s.passAbuseMu.Unlock()
			return
		}
		if s.passAbuseStopping != nil {
			stopping := s.passAbuseStopping
			s.passAbuseMu.Unlock()
			<-stopping
			continue
		}
		stop := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		s.passAbuseStop, s.passAbuseCancel = stop, cancel
		s.passAbuseWG.Add(1)
		s.passAbuseMu.Unlock()
		go func(stop <-chan struct{}, ctx context.Context, d time.Duration) {
			defer s.passAbuseWG.Done()
			t := time.NewTicker(d)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					if ctx.Err() != nil {
						return
					}
					s.runPassAbuseScoreTick(ctx)
				case <-stop:
					return
				}
			}
		}(stop, ctx, s.cfg.RouterBackend.PassAbuseScoring.EffectiveInterval())
		return
	}
}

func (s *Server) stopPassAbuseScorer() {
	if s == nil {
		return
	}
	s.passAbuseMu.Lock()
	cancel := s.passAbuseCancel
	stop := s.passAbuseStop
	if stop == nil {
		stopping := s.passAbuseStopping
		s.passAbuseMu.Unlock()
		if stopping != nil {
			<-stopping
		}
		return
	}
	stopping := make(chan struct{})
	s.passAbuseStopping = stopping
	s.passAbuseCancel = nil
	s.passAbuseStop = nil
	s.passAbuseMu.Unlock()
	if cancel != nil {
		cancel()
	}
	close(stop)
	s.passAbuseWG.Wait()
	s.passAbuseMu.Lock()
	s.passAbuseStopping = nil
	close(stopping)
	s.passAbuseMu.Unlock()
}

// runPassAbuseScoreTick escalates to /internal/plans/pass/pace (NEVER revokes).
func (s *Server) runPassAbuseScoreTick(ctx context.Context) int {
	if s == nil || !s.cfg.RouterBackend.PassAbuseScoring.Enabled || ctx.Err() != nil {
		return 0
	}
	leave, ok := s.EnterBackgroundWriter()
	if !ok {
		return 0
	}
	tickCtx, cancel := context.WithTimeout(ctx, passTelemetryTickTimeout)
	defer cancel()
	r, ok := s.readStore().(passTelemetryReader)
	if !ok {
		if r, ok = s.store.(passTelemetryReader); !ok {
			leave()
			return 0
		}
	}
	now := s.now().UTC()
	sigs, err := r.QueryPassTelemetryWindow(tickCtx, now.Add(-passTelemetryWindow).UnixMilli(), now.UnixMilli(), passTelemetryMaxAccountsTick)
	// Release the replication-fence background-writer guard before any outbound HTTP POSTs.
	leave()
	if err != nil {
		slog.Warn("pass abuse scorer query failed", "error", err)
		return 0
	}
	n := 0
	for i, sig := range sigs {
		if tickCtx.Err() != nil {
			slog.Warn("pass abuse scorer tick timed out", "posted", n, "remaining", len(sigs)-i)
			return n
		}
		if !s.replicationFence.open() {
			return n
		}
		if _, tier := ScorePassAccount(sig, s.cfg.RouterBackend.PassAbuseScoring); tier != "" {
			leavePost, ok := s.EnterBackgroundWriter()
			if !ok {
				return n
			}
			err := s.postPassPaceTier(tickCtx, sig.AccountID, tier)
			leavePost()
			if err != nil {
				slog.Warn("pass abuse pace post failed", "account_id", sig.AccountID, "tier", tier, "error", err)
				continue
			}
			n++
		}
	}
	return n
}

func (s *Server) postPassPaceTier(ctx context.Context, accountID, tier string) error {
	if tier != "soft" && tier != "deep" {
		return nil
	}
	timeout := min(s.policy().CoordinatorTimeout(), passPacePostTimeout)
	if timeout <= 0 {
		timeout = passPacePostTimeout
	}
	rCtx, cancel := context.WithTimeout(ctx, timeout)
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
