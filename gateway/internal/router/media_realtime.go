package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// GET /v1/realtime (SPEC-006-R041): a WebSocket that speaks the OpenAI
// Realtime GA events between the caller and a configured upstream.
//
// Billing is per second in segments. Each segment is one ordinary media hold,
// admitted before the segment starts and closed for the seconds used, so an
// open session never runs on money that is not held and a crash refunds at
// most the segment in progress. When the next segment is refused, the session
// ends with budget_exhausted at the end of the one already paid for.
//
// On an upstream that bills tokens, a billed second also buys a fixed number
// of tokens (max_tokens_per_minute). A session is billed the larger of its
// length and the seconds that cover its tokens.
//
// Events are allowlisted in both directions and rebuilt from parsed JSON, so
// nothing the gateway did not check reaches the upstream.

const (
	realtimeClientMaxMessage   = 1 << 20
	realtimeUpstreamMaxMessage = 4 << 20
	realtimeDialTimeout        = 10 * time.Second
	// Sustained caller bytes and the burst allowed above it. 24 kHz PCM in
	// base64 is about 64 KiB/s.
	realtimeBytesPerSecond = 512 << 10
	realtimeBytesBurst     = 4 << 20
	// realtimeControlCost is charged to the byte budget per control frame.
	// Events cost it too, besides their size, so tiny ones cannot flood.
	realtimeControlCost = 1 << 10
	// Text is what makes a session expensive without taking time: one
	// field, one event (tools included), one session.
	realtimeTextMax        = 32 << 10
	realtimeEventTextMax   = 64 << 10
	realtimeSessionTextMax = 512 << 10
	// realtimeCreateTimeout frees the response slot when the upstream never
	// answered a response.create.
	realtimeCreateTimeout = 15 * time.Second
	// realtimeGoodbye bounds each step of ending a session.
	realtimeGoodbye = time.Second
)

// Variables so tests can shorten them.
var (
	realtimeSegment = 60 * time.Second
	// realtimeSegmentLead is how long before a segment ends the next one is
	// admitted.
	realtimeSegmentLead = 15 * time.Second
	realtimeIdleTimeout = 5 * time.Minute
	realtimePing        = 20 * time.Second
	// realtimeReadTimeout ends a connection that stopped answering pings.
	realtimeReadTimeout  = 60 * time.Second
	realtimeWriteTimeout = 10 * time.Second
	// realtimeSilentTimeout ends a session whose upstream sent no event.
	realtimeSilentTimeout = 10 * time.Second
	// realtimeUsageWait is how long an ended session waits for the usage of
	// a response it cut off.
	realtimeUsageWait = 2 * time.Second
	// realtimeSlowWrite marks a caller who reads so slowly that the upstream
	// may give up because of it (callerLag).
	realtimeSlowWrite = 5 * time.Second
	// The next segment is admitted well before it is needed, so a short
	// billing outage does not end the session.
	realtimeAdmitWaits = []time.Duration{0, 500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second, 3 * time.Second}
)

// realtimeEnd is why a session ended. An empty code is a normal close.
type realtimeEnd struct {
	status  ws.StatusCode
	code    string
	message string
}

var (
	rtClientClosed   = realtimeEnd{status: ws.StatusNormalClosure}
	rtUpstreamClosed = realtimeEnd{ws.StatusNormalClosure, "provider_closed", "The voice session ended"}
	rtUpstreamFailed = realtimeEnd{ws.StatusInternalServerError, "provider_unavailable", "The voice session failed; reconnect to start a new session"}
	rtUpstreamBig    = realtimeEnd{ws.StatusInternalServerError, "provider_event_too_large", "Received an event above the size limit"}
	rtIdle           = realtimeEnd{ws.StatusNormalClosure, "idle_timeout", "The session was idle for too long"}
	rtMaxDuration    = realtimeEnd{ws.StatusNormalClosure, "max_session_duration", "The session reached its maximum length; reconnect to continue"}
	rtBudget         = realtimeEnd{ws.StatusPolicyViolation, "budget_exhausted", "The balance or budget does not cover more session time"}
	rtBillingDown    = realtimeEnd{ws.StatusInternalServerError, "media_billing_unavailable", "Voice billing is temporarily unavailable; reconnect shortly"}
	rtRestart        = realtimeEnd{ws.StatusCode(1012), "server_restart", "The gateway is restarting; reconnect shortly"}
	rtRevoked        = realtimeEnd{ws.StatusPolicyViolation, "access_revoked", "The API key or account is no longer active"}
	rtTooFast        = realtimeEnd{ws.StatusPolicyViolation, "rate_limited", "Audio was sent too fast"}
	rtTokenLimit     = realtimeEnd{ws.StatusPolicyViolation, "usage_limit_exceeded", "The session used more model tokens than this model allows per minute"}
	rtBadFrame       = realtimeEnd{ws.StatusPolicyViolation, "client_frame_rejected", "Frames must be JSON text events of at most 1 MiB"}
)

// realtimePeer is one side of the session. Writes are serialized.
type realtimePeer struct {
	conn  net.Conn
	src   io.Reader
	state ws.State
	mu    sync.Mutex
	// allow charges control frames to the sender's byte budget.
	allow func(n int) bool
}

func (p *realtimePeer) writeRaw(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.conn.SetWriteDeadline(time.Now().Add(realtimeWriteTimeout))
	_, err := p.conn.Write(b)
	return err
}

func (p *realtimePeer) write(op ws.OpCode, payload []byte) error {
	var buf bytes.Buffer
	if err := wsutil.WriteMessage(&buf, p.state, op, payload); err != nil {
		return err
	}
	return p.writeRaw(buf.Bytes())
}

func (p *realtimePeer) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return p.write(ws.OpText, b)
}

// read returns the next complete text message, answering control frames.
func (p *realtimePeer) read(rd *wsutil.Reader) ([]byte, error) {
	for {
		_ = p.conn.SetReadDeadline(time.Now().Add(realtimeReadTimeout))
		h, err := rd.NextFrame()
		if err != nil {
			return nil, err
		}
		if h.OpCode.IsControl() {
			if err := p.control(h, rd); err != nil {
				return nil, err
			}
			continue
		}
		if h.OpCode != ws.OpText {
			return nil, errRealtimeNotText
		}
		return io.ReadAll(rd)
	}
}

var (
	errRealtimeNotText = errors.New("realtime message is not text")
	errRealtimeFlood   = errors.New("realtime control frames above the byte budget")
)

func (p *realtimePeer) control(h ws.Header, r io.Reader) error {
	if p.allow != nil && !p.allow(realtimeControlCost) {
		return errRealtimeFlood
	}
	_ = p.conn.SetReadDeadline(time.Now().Add(realtimeReadTimeout))
	var reply bytes.Buffer
	err := wsutil.ControlHandler{Src: r, Dst: &reply, State: p.state, DisableSrcCiphering: true}.Handle(h)
	if reply.Len() > 0 {
		if werr := p.writeRaw(reply.Bytes()); err == nil {
			err = werr
		}
	}
	return err
}

func (p *realtimePeer) continuation(ws.Header, io.Reader) error {
	if p.allow != nil && !p.allow(realtimeControlCost) {
		return errRealtimeFlood
	}
	return nil
}

func (p *realtimePeer) reader(maxMessage int64) *wsutil.Reader {
	return &wsutil.Reader{Source: p.src, State: p.state, CheckUTF8: true, MaxFrameSize: maxMessage, MaxMessageSize: maxMessage, OnIntermediate: p.control, OnContinuation: p.continuation}
}

func realtimeUpgradeRequested(r *http.Request) bool {
	if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" || len(r.Header.Get("Sec-WebSocket-Key")) != 24 {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), "upgrade") {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleRealtime(w http.ResponseWriter, r *http.Request) {
	cw := newFunnelCaptureWriter(w)
	w = cw
	defer func() { s.recordHTTPFunnelRejection(cw, "") }()
	if !realtimeUpgradeRequested(r) {
		w.Header().Set("Upgrade", "websocket")
		writeError(w, http.StatusUpgradeRequired, "invalid_request_error", "websocket_required", "Connect to this endpoint with a WebSocket (wss://)")
		return
	}
	limit := 0
	if s.routerBackend != nil {
		limit = s.routerBackend.cfg.RealtimeSessionLimit()
	}
	caller, ok := s.admitVoiceCaller(w, r, config.AudioKindRealtime, &s.realtimeJobs, limit)
	if !ok {
		return
	}
	defer caller.release()
	q := r.URL.Query()
	m, ok := s.matchAudioModel(config.AudioKindRealtime, q.Get("model"), caller.accountID)
	if !ok {
		audioModelNotFound().write(w)
		return
	}
	for k := range q {
		if k != "model" {
			badImageRequest(fmt.Sprintf("unsupported query parameter %q", k)).write(w)
			return
		}
	}
	if !caller.allowModel(m.ID) {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	sess := &realtimeSession{
		s: s, model: m, accountID: caller.accountID, keyID: caller.keyID, token: caller.token, req: r,
		id: "rt_" + newUUID(), ended: make(chan struct{}), tokens: realtimeBytesBurst, tokensAt: time.Now(),
	}
	w.Header().Set("X-Request-ID", sess.id)
	first := sess.admitSegment(ctx, 0)
	if first.berr != nil {
		writeVoiceBillingError(w, first.berr)
		return
	}
	untrackSession := s.trackRealtimeSession(sess)
	defer untrackSession()
	upstream, upErr := dialRealtime(ctx, m)
	if upErr != nil {
		sess.closeSegment(ctx, first, "failed", 0)
		upErr.write(w)
		return
	}
	defer upstream.conn.Close()
	// Already checked; the library reads only the first Connection header.
	r.Header.Set("Connection", "Upgrade")
	conn, rw, _, err := ws.HTTPUpgrader{Timeout: realtimeWriteTimeout, Header: http.Header{"X-Request-Id": {sess.id}}}.Upgrade(r, w)
	if err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		sess.closeSegment(ctx, first, "failed", 0)
		return
	}
	defer conn.Close()
	// The server's request read deadline is still set on the connection.
	_ = conn.SetDeadline(time.Time{})
	sess.upstream = upstream
	sess.client = &realtimePeer{conn: conn, src: rw.Reader, state: ws.StateServerSide, allow: sess.allowBytes}
	sess.run(ctx, first)
}

func dialRealtime(ctx context.Context, m config.RouterBackendAudioModelConfig) (*realtimePeer, *imageRequestError) {
	last := audioUpstreamFailed()
	for _, u := range m.Upstreams {
		target, err := url.Parse(strings.TrimRight(u.BaseURL, "/") + m.UpstreamPath(u))
		if err != nil {
			continue
		}
		target.Scheme = map[string]string{"https": "wss", "http": "ws"}[strings.ToLower(target.Scheme)]
		target.RawQuery = url.Values{"model": {u.UpstreamID}}.Encode()
		d := ws.Dialer{Timeout: realtimeDialTimeout, Header: ws.HandshakeHeaderHTTP{"Authorization": {"Bearer " + u.APIKey}}}
		conn, br, _, err := d.Dial(ctx, target.String())
		if err == nil {
			// The upstream may send its first event with the handshake.
			src := io.Reader(conn)
			if br != nil {
				src = br
			} else {
				src = bufio.NewReaderSize(src, 32<<10)
			}
			return &realtimePeer{conn: conn, src: src, state: ws.StateClientSide}, nil
		}
		var status ws.StatusError
		if errors.As(err, &status) && int(status) == http.StatusTooManyRequests {
			last = &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Service is temporarily busy. Please try again shortly. You were not charged"}
			continue
		}
		slog.Warn("realtime upstream connection failed", "model", m.ID, "upstream_status", int(status))
		last = audioUpstreamFailed()
	}
	return nil, last
}

type realtimeSession struct {
	s                *Server
	model            config.RouterBackendAudioModelConfig
	accountID, keyID string
	// token is the caller's key, checked again for every segment.
	token string
	// req is the upgrade request, for its trust header only.
	req              *http.Request
	id               string
	client, upstream *realtimePeer

	endOnce sync.Once
	end     realtimeEnd
	ended   chan struct{}

	lastData atomic.Int64 // unix ns of the last data message either way
	served   atomic.Bool  // the upstream sent at least one event that is no error
	held     atomic.Int64 // seconds held so far, the current segment included
	lag      callerLag

	// Only the caller's read loop touches these.
	tokens   float64 // byte budget
	tokensAt time.Time
	text     int // text bytes sent

	usage realtimeUsage
}

// callerLag adds up the time spent waiting for the caller to read. It fades at
// a third of the time that passes, so an early slow moment is forgotten.
type callerLag struct {
	mu  sync.Mutex
	sum time.Duration
	at  time.Time
}

func (l *callerLag) add(d time.Duration) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if !l.at.IsZero() {
		l.sum = max(0, l.sum-max(0, now.Sub(l.at)-d)/3)
	}
	l.sum, l.at = l.sum+d, now
	return l.sum
}

// realtimeUsage tracks the tokens a session used and its running responses.
type realtimeUsage struct {
	mu   sync.Mutex
	used int64
	// largest is the biggest single response so far, the estimate for one
	// whose usage can no longer be learned.
	largest int64
	active  map[string]struct{}
	// createID is the gateway's event id on the last response.create;
	// callerID is the caller's own. pending is true until it is answered.
	createID, callerID string
	pending            bool
	createdAt          time.Time
	// output is true once a running response sent output.
	output bool
}

// begin takes the response slot for a response.create. One response runs at a
// time, so what a session can use beyond its hold is one response.
func (u *realtimeUsage) begin(callerID string) (eventID string, ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.active) > 0 || u.waiting() {
		return "", false
	}
	u.createID, u.callerID, u.createdAt, u.pending = "event_"+newUUID(), callerID, time.Now(), true
	return u.createID, true
}

// waiting reports whether a response.create is still unanswered. The caller
// holds mu.
func (u *realtimeUsage) waiting() bool {
	return u.pending && time.Since(u.createdAt) < realtimeCreateTimeout
}

// callerEvent maps the event id of an upstream error to the caller's. An
// error about the pending response.create frees the slot.
func (u *realtimeUsage) callerEvent(id string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if id == "" || id != u.createID {
		return id
	}
	u.pending = false
	return u.callerID
}

func (u *realtimeUsage) created(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.active == nil {
		u.active = map[string]struct{}{}
	}
	u.active[id], u.pending = struct{}{}, false
}

// add counts tokens and returns the total.
func (u *realtimeUsage) add(tokens int64) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.used += tokens
	return u.used
}

func (u *realtimeUsage) done(id string, tokens int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.active, id)
	u.pending, u.output = false, false
	u.largest = max(u.largest, tokens)
}

func (u *realtimeUsage) markOutput() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.output = true
}

func (u *realtimeUsage) sentOutput() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.output
}

// running returns the ids of running responses and whether any response is
// running or asked for, however long ago: its events can still be on the way.
func (u *realtimeUsage) running() (ids []string, any bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for id := range u.active {
		ids = append(ids, id)
	}
	return ids, len(ids) > 0 || u.pending
}

// unknown reports whether a response may have cost something that was never
// reported. A request the upstream ignored for long is not one.
func (u *realtimeUsage) unknown() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.active) > 0 || u.waiting()
}

// allowance is how many tokens the seconds held so far cover.
func (rs *realtimeSession) allowance() int64 {
	return min(rs.held.Load(), int64(rs.model.SessionSecondsLimit())) * rs.model.MaxTokensPerMinute / 60
}

// settleUsage makes the token count final once the session has ended.
func (rs *realtimeSession) settleUsage(upstreamDone <-chan struct{}) {
	if rs.model.MaxTokensPerMinute <= 0 {
		return
	}
	ids, running := rs.usage.running()
	if !running {
		return
	}
	// rtUpstreamBig is not among these (SPEC-005 §2.1e item 12).
	upstreamGone := rs.end.code == rtUpstreamFailed.code || rs.end.code == rtUpstreamClosed.code
	if rs.end.code == rtRestart.code || (upstreamGone && rs.lag.add(0) < realtimeSlowWrite) {
		// Not the caller's doing, and there is nobody or no time to ask.
		if rs.usage.unknown() {
			rs.usage.mu.Lock()
			rs.usage.used += rs.usage.largest
			rs.usage.mu.Unlock()
		}
		return
	}
	for _, id := range ids {
		rs.cancelResponse(id)
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(realtimeUsageWait)
wait:
	for {
		select {
		case <-tick.C:
			if _, running := rs.usage.running(); !running {
				return
			}
		case <-upstreamDone:
			break wait
		case <-timeout:
			break wait
		}
	}
	if rs.usage.unknown() {
		// The caller left a response whose cost is unknown: it is covered
		// by what is held.
		rs.usage.fill(rs.allowance())
	}
}

// fill raises the count to at least tokens.
func (u *realtimeUsage) fill(tokens int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.used = max(u.used, tokens)
}

func (rs *realtimeSession) cancelResponse(id string) {
	_ = rs.upstream.writeJSON(map[string]string{"type": "response.cancel", "response_id": id})
}

// billedSeconds is what the whole session costs in seconds.
func (rs *realtimeSession) billedSeconds(elapsed time.Duration) int64 {
	seconds := int64(math.Ceil(elapsed.Seconds()))
	if rate := rs.model.MaxTokensPerMinute; rate > 0 {
		seconds = max(seconds, (rs.usage.add(0)*60+rate-1)/rate)
	}
	return min(seconds, int64(rs.model.SessionSecondsLimit()))
}

func (rs *realtimeSession) finish(e realtimeEnd) {
	rs.endOnce.Do(func() {
		rs.end = e
		close(rs.ended)
	})
}

// realtimeHold is one billing segment.
type realtimeHold struct {
	requestID string
	hold      mediaBillingHold
	untrack   func()
	berr      *mediaBillingError
}

func realtimeSegmentUnits() int64 { return max(1, int64(realtimeSegment/time.Second)) }

func (rs *realtimeSession) admitSegment(ctx context.Context, n int) realtimeHold {
	h := realtimeHold{requestID: fmt.Sprintf("%s_%d", rs.id, n)}
	if n > 0 {
		for _, wait := range realtimeAdmitWaits {
			select {
			case <-rs.ended:
				h.berr = mediaBillingUnavailable()
				return h
			case <-time.After(wait):
			}
			if h.berr = rs.recheckAccess(ctx); h.berr == nil || h.berr.code == rtRevoked.code {
				break
			}
		}
		if h.berr != nil {
			return h
		}
	}
	req := mediaBillingAdmitRequest{
		AccountID: rs.accountID, RequestID: h.requestID, Model: rs.model.ID, Kind: config.AudioKindRealtime,
		Size: mediaAudioSize, Units: realtimeSegmentUnits(), Funding: "auto", KeyID: rs.keyID,
	}
	if n == 0 {
		h.hold, h.untrack, h.berr = rs.s.admitMediaHold(ctx, req)
	} else {
		h.hold, h.untrack, h.berr = rs.s.admitMediaHoldAttempt(ctx, req, realtimeAdmitWaits, rs.ended)
	}
	return h
}

// recheckAccess applies the checks of the upgrade again, so a key that was
// revoked, restricted or moved to another trust tier, or a blocked account,
// gets no new time.
func (rs *realtimeSession) recheckAccess(ctx context.Context) *mediaBillingError {
	v, err := rs.s.keyMgr.Validate(ctx, rs.s.readStore(), rs.token)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return mediaBillingUnavailable()
	}
	ok := err == nil && v.Active && v.AccountStatus != "blocked" && v.KeyStatus != "revoked" && rs.model.AllowsAccount(v.AccountID)
	if ok {
		meta, merr := rs.s.lookupResellerKeyMeta(ctx, v.KeyID)
		if merr != nil {
			return mediaBillingUnavailable()
		}
		if meta.KeyKind == storage.KeyKindResellerChild || meta.KeyKind == storage.KeyKindResellerProvisioning {
			rs.finish(rtRevoked)
			return &mediaBillingError{status: http.StatusForbidden, typ: "permission_error", code: rtRevoked.code, msg: rtRevoked.message}
		}
		if err := rs.s.syncKeyAllowedModelsWithChild(ctx, &v, rs.id, false); err != nil {
			return mediaBillingUnavailable()
		}
		tier, _, _, code, _ := rs.s.resolveRequestTrustTier(rs.req, &v)
		mode, _ := requestedPrivacyMode(rs.req)
		ok = code == "" && tier == trustTierStandard && !rs.s.publicPaused(rs.req.URL.Path) &&
			rs.s.routedLaneRefusalFor(rs.req, v.AccountID, mode, v.PrivacyRequired) == nil &&
			(len(v.AllowedModels) == 0 || keyModelAllowedWithPolicy(v.AllowedModels, rs.model.ID, rs.s.policy()))
	}
	if !ok {
		rs.finish(rtRevoked)
		return &mediaBillingError{status: http.StatusForbidden, typ: "permission_error", code: rtRevoked.code, msg: rtRevoked.message}
	}
	return nil
}

// segmentRefused is how a session ends when its next segment was refused.
func segmentRefused(e *mediaBillingError) realtimeEnd {
	switch e.code {
	case "insufficient_balance", "crypto_funding_required", "key_budget_exceeded", "allowance_exhausted":
		return rtBudget
	}
	if e.status >= 400 && e.status < 500 && rtErrorTokenRE.MatchString(e.code) && len(e.code) <= 64 {
		return realtimeEnd{ws.StatusPolicyViolation, e.code, "More session time was refused"}
	}
	return rtBillingDown
}

func (rs *realtimeSession) closeSegment(ctx context.Context, h realtimeHold, outcome string, units int64) {
	defer h.untrack()
	rs.s.closeMediaHold(ctx, rs.accountID, h.requestID, mediaBillingCloseRequest{HoldID: h.hold.HoldID, Outcome: outcome, DeliveredUnits: units})
}

// run relays until the session ends, then settles it. It returns only when
// every hold of the session is closed or journaled.
func (rs *realtimeSession) run(ctx context.Context, cur realtimeHold) {
	start := time.Now()
	limit := time.Duration(rs.model.SessionSecondsLimit()) * time.Second
	fullUnits := realtimeSegmentUnits()
	rs.lastData.Store(start.UnixNano())
	rs.held.Store(fullUnits)
	clientDone, upstreamDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(clientDone); rs.pumpClient() }()
	go func() { defer close(upstreamDone); rs.pumpUpstream() }()
	// Its writes can block on a slow reader, so it is not in the loop below.
	alive := make(chan struct{})
	go func() { defer close(alive); rs.keepAlive() }()

	stopAbort := context.AfterFunc(rs.s.imageDrain.aborted(), func() { rs.finish(rtRestart) })
	defer stopAbort()
	maxTimer := time.NewTimer(limit)
	defer maxTimer.Stop()
	silent := time.NewTimer(realtimeSilentTimeout)
	defer silent.Stop()

	var closes sync.WaitGroup
	n := 0 // completed segments
	var next *realtimeHold
	var pending chan realtimeHold
	var lead, segEnd <-chan time.Time
	arm := func() {
		end := start.Add(time.Duration(n+1) * realtimeSegment)
		lead, segEnd = nil, nil
		// No segment starts at or after the maximum length.
		if end.Before(start.Add(limit)) {
			lead, segEnd = time.After(time.Until(end.Add(-realtimeSegmentLead))), time.After(time.Until(end))
		}
	}
	arm()

loop:
	for {
		select {
		case <-rs.ended:
			break loop
		case <-maxTimer.C:
			rs.finish(rtMaxDuration)
		case <-silent.C:
			if !rs.served.Load() {
				rs.finish(rtUpstreamFailed)
			}
		case <-lead:
			ch, seg := make(chan realtimeHold, 1), n+1
			pending = ch
			go func() { ch <- rs.admitSegment(ctx, seg) }()
		case h := <-pending:
			next, pending = &h, nil
		case <-segEnd:
			if next == nil && pending != nil {
				select {
				case h := <-pending:
					next, pending = &h, nil
				default:
				}
			}
			switch {
			case !rs.served.Load():
				rs.finish(rtUpstreamFailed)
			case next == nil:
				rs.finish(rtBillingDown)
			case next.berr != nil:
				rs.finish(segmentRefused(next.berr))
			default:
				done := cur
				closes.Add(1)
				go func() { defer closes.Done(); rs.closeSegment(ctx, done, "succeeded", fullUnits) }()
				cur, next = *next, nil
				n++
				rs.held.Add(fullUnits)
				arm()
			}
		}
	}
	elapsed := min(time.Since(start), limit)

	// The goodbye runs beside the settlement, so a caller who stopped
	// reading cannot delay it. Nothing keeps a connection open past it.
	said := make(chan struct{})
	go func() {
		defer close(said)
		hard := time.AfterFunc(2*realtimeGoodbye, func() { _ = rs.client.conn.Close() })
		defer hard.Stop()
		_ = rs.client.conn.SetWriteDeadline(time.Now().Add(realtimeGoodbye))
		rs.sendEnd()
		select {
		case <-clientDone:
		case <-time.After(realtimeGoodbye):
		}
		_ = rs.client.conn.Close()
		<-clientDone
	}()
	hard := time.AfterFunc(realtimeUsageWait+realtimeGoodbye, func() { _ = rs.upstream.conn.Close() })
	defer hard.Stop()
	rs.settleUsage(upstreamDone)

	units := min(fullUnits, rs.billedSeconds(elapsed)-int64(n)*fullUnits)
	switch {
	case !rs.served.Load():
		// The upstream never answered: nothing was delivered.
		rs.closeSegment(ctx, cur, "failed", 0)
	case units < 1:
		rs.closeSegment(ctx, cur, "cancelled", 0)
	default:
		rs.closeSegment(ctx, cur, "succeeded", units)
	}
	if pending != nil {
		h := <-pending
		next = &h
	}
	if next != nil && next.berr == nil {
		rs.closeSegment(ctx, *next, "cancelled", 0)
	}
	closes.Wait()
	_ = rs.upstream.write(ws.OpClose, ws.NewCloseFrameBody(ws.StatusNormalClosure, ""))
	_ = rs.upstream.conn.Close()
	<-upstreamDone
	<-said
	<-alive
	slog.Info("realtime session ended", "session_id", rs.id, "account_id", rs.accountID, "model", rs.model.ID,
		"reason", rs.end.code, "seconds", int64(elapsed.Seconds()), "segments", n+1)
}

// keepAlive pings both sides and ends an idle session.
func (rs *realtimeSession) keepAlive() {
	ping := time.NewTicker(realtimePing)
	defer ping.Stop()
	for {
		select {
		case <-rs.ended:
			return
		case <-ping.C:
			if time.Since(time.Unix(0, rs.lastData.Load())) >= realtimeIdleTimeout {
				rs.finish(rtIdle)
				return
			}
			_ = rs.client.write(ws.OpPing, nil)
			_ = rs.upstream.write(ws.OpPing, nil)
		}
	}
}

func (rs *realtimeSession) hasEnded() bool {
	select {
	case <-rs.ended:
		return true
	default:
		return false
	}
}

func (rs *realtimeSession) sendEnd() {
	if rs.end.code != "" {
		typ := "server_error"
		if rs.end.status == ws.StatusPolicyViolation {
			typ = "invalid_request_error"
		}
		_ = rs.client.writeJSON(realtimeErrorEvent(typ, rs.end.code, rs.end.message, ""))
	}
	_ = rs.client.write(ws.OpClose, ws.NewCloseFrameBody(rs.end.status, rs.end.code))
}

func realtimeErrorEvent(typ, code, message, eventID string) map[string]any {
	e := map[string]any{"type": typ, "code": code, "message": message}
	if eventID != "" {
		e["event_id"] = eventID
	}
	return map[string]any{"type": "error", "event_id": "event_" + newUUID(), "error": e}
}

func (rs *realtimeSession) allowBytes(n int) bool {
	now := time.Now()
	rs.tokens = math.Min(realtimeBytesBurst, rs.tokens+now.Sub(rs.tokensAt).Seconds()*realtimeBytesPerSecond)
	rs.tokensAt = now
	rs.tokens -= float64(n)
	return rs.tokens >= 0
}

func (rs *realtimeSession) pumpClient() {
	rd := rs.client.reader(realtimeClientMaxMessage)
	for {
		msg, err := rs.client.read(rd)
		if err != nil {
			if errors.Is(err, errRealtimeNotText) || errors.Is(err, wsutil.ErrFrameTooLarge) || errors.Is(err, wsutil.ErrMessageTooLarge) || errors.Is(err, wsutil.ErrInvalidUTF8) {
				rs.finish(rtBadFrame)
			} else if errors.Is(err, errRealtimeFlood) {
				rs.finish(rtTooFast)
			} else {
				rs.finish(rtClientClosed)
			}
			return
		}
		if rs.hasEnded() {
			// Read on until the caller answers the close frame: closing with
			// unread data can destroy it on the way.
			continue
		}
		rs.lastData.Store(time.Now().UnixNano())
		if !rs.allowBytes(len(msg) + realtimeControlCost) {
			rs.finish(rtTooFast)
			return
		}
		var ev map[string]json.RawMessage
		if json.Unmarshal(msg, &ev) != nil || ev == nil {
			rs.finish(rtBadFrame)
			return
		}
		callerID := rawString(ev["event_id"])
		out, text, reject := sanitizeRealtimeClientEvent(rs.model, ev, realtimeSessionTextMax-rs.text)
		// Text refused by the check counts too: checking it took work.
		rs.text += text
		if reject == nil && rawString(ev["type"]) == "response.create" {
			if id, ok := rs.usage.begin(callerID); ok {
				ev["event_id"] = rtRaw(id)
				out = rtRaw(ev)
			} else {
				reject = &realtimeReject{"conversation_already_has_active_response", "A response is already in progress; wait for response.done or cancel it"}
			}
		}
		if reject != nil {
			// The event is refused; the session goes on.
			if rs.client.writeJSON(realtimeErrorEvent("invalid_request_error", reject.code, reject.msg, callerID)) != nil {
				rs.finish(rtClientClosed)
				return
			}
			continue
		}
		if rs.upstream.write(ws.OpText, out) != nil {
			rs.finish(rtUpstreamFailed)
			return
		}
	}
}

// pumpUpstream reads until the upstream connection closes. After the session
// has ended it only counts usage.
func (rs *realtimeSession) pumpUpstream() {
	rd := rs.upstream.reader(realtimeUpstreamMaxMessage)
	for {
		msg, err := rs.upstream.read(rd)
		if err != nil {
			var closed wsutil.ClosedError
			if errors.As(err, &closed) && closed.Code == ws.StatusNormalClosure {
				rs.finish(rtUpstreamClosed)
			} else if errors.Is(err, wsutil.ErrFrameTooLarge) || errors.Is(err, wsutil.ErrMessageTooLarge) {
				rs.finish(rtUpstreamBig)
			} else {
				rs.finish(rtUpstreamFailed)
			}
			return
		}
		ev, ok := filterRealtimeServerEvent(rs.model.ID, msg, rs.usage.callerEvent)
		if !ok {
			continue
		}
		rs.lastData.Store(time.Now().UnixNano())
		if ev.typ != "error" {
			rs.served.Store(true)
		}
		rs.count(ev)
		if rs.hasEnded() {
			continue
		}
		began := time.Now()
		if rs.client.write(ws.OpText, ev.out) != nil {
			rs.finish(rtClientClosed)
		}
		rs.lag.add(time.Since(began))
	}
}

// count follows the responses of the session and what they use.
func (rs *realtimeSession) count(ev realtimeServerEvent) {
	rated := rs.model.MaxTokensPerMinute > 0
	switch ev.typ {
	case "response.created":
		rs.usage.created(ev.responseID)
		if rated && rs.hasEnded() {
			rs.cancelResponse(ev.responseID)
		}
	case "response.done":
		// A response refused or cancelled before any output may well have
		// used nothing.
		if rated && ev.tokens == 0 && ev.status != "failed" && (ev.hasOutput || rs.usage.sentOutput()) {
			slog.Error("realtime upstream finished a response without usage; it is billed as the time held", "model", rs.model.ID, "session_id", rs.id)
			rs.usage.fill(rs.allowance())
		}
		// Counted before the response is marked done: settleUsage reads the
		// total as soon as nothing is running.
		defer rs.usage.done(ev.responseID, ev.tokens)
	}
	if strings.HasPrefix(ev.typ, "response.") && ev.typ != "response.done" && (strings.HasSuffix(ev.typ, ".delta") || strings.HasSuffix(ev.typ, ".done")) {
		rs.usage.markOutput()
	}
	if used := rs.usage.add(ev.tokens); rated && used > rs.allowance() {
		rs.finish(rtTokenLimit)
	}
}

// trackRealtimeSession lets a shutdown end and wait for sessions, which
// http.Server.Shutdown does not see once their connection is hijacked.
func (s *Server) trackRealtimeSession(rs *realtimeSession) func() {
	s.realtimeMu.Lock()
	defer s.realtimeMu.Unlock()
	if s.realtimeSessions == nil {
		s.realtimeSessions = map[*realtimeSession]struct{}{}
	}
	s.realtimeSessions[rs] = struct{}{}
	return func() {
		s.realtimeMu.Lock()
		defer s.realtimeMu.Unlock()
		delete(s.realtimeSessions, rs)
	}
}

// endRealtimeSessions tells every open session to end with server_restart and
// returns how many are still settling.
func (s *Server) endRealtimeSessions() int {
	s.realtimeMu.Lock()
	defer s.realtimeMu.Unlock()
	for rs := range s.realtimeSessions {
		rs.finish(rtRestart)
	}
	return len(s.realtimeSessions)
}

// DrainRealtimeSessions ends every open session and waits for its holds to
// close. A segment cut off by ctx is refunded by journal recovery.
func (s *Server) DrainRealtimeSessions(ctx context.Context) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		open := s.endRealtimeSessions()
		if open == 0 {
			return
		}
		select {
		case <-ctx.Done():
			slog.Warn("realtime sessions were still settling at shutdown; the journal closes their holds", "sessions", open)
			return
		case <-tick.C:
		}
	}
}
