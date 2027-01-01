package router

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// First-party support chat and tickets. One conversation object serves the
// public web chat (anonymous visitors, bound by a server-issued visitor
// token), the Console chat and the Console ticket view (bound by the caller's
// API key account). Every new ticket and customer reply fires a signed,
// metadata-only webhook to the support agent, which reads content and a
// read-only account snapshot through /admin/tickets*.

const (
	supportSubjectMaxRunes            = 160
	supportTicketBodyMaxBytes         = 8 << 10
	supportChatBodyMaxBytes           = 4 << 10
	supportNoteBodyMaxBytes           = 16 << 10
	supportRequestBodyLimit           = 24 << 10
	supportMaxOpenPerAccount          = 5
	supportMaxVisitorMessages         = 40
	supportMaxAccountMessages         = 200
	supportPublicCreatePerIPPerHour   = 5
	supportPublicCreatePerSubPerHour  = 15
	supportPublicMessagePerIPPerHour  = 30
	supportPublicMessagePerSubPerHour = 90
	// Per-subnet rolling-24h budgets keep a few networks from filling the
	// global visitor cap or ceiling on their own.
	supportPublicCreatePerSubPerDay  = 20
	supportPublicMessagePerSubPerDay = 200
	// supportVisitorActiveWindow: only active visitor tickets created this
	// recently hold a slot under the global open-visitor cap.
	supportVisitorActiveWindow       = 24 * time.Hour
	supportBuyerCreatePerHour        = 10
	supportBuyerMessagePerHour       = 60
	supportBuyerActionPerHour        = 30
	supportUnpaidMaxOpenPerAccount   = 1
	supportUnpaidBuyerCreatePerDay   = 1
	supportUnpaidCreatePerIPPerHour  = 5
	supportUnpaidCreatePerSubPerHour = 15
	supportUnpaidCreatePerSubPerDay  = 20
	supportPaidHistoryTimeout        = 2 * time.Second
	supportPaidHistoryMaxBody        = 64 << 10
	supportPaidCacheTrueTTL          = 5 * time.Minute
	supportPaidCacheFalseTTL         = 30 * time.Second
	supportPaidCacheErrTTL           = 5 * time.Second
	supportPaidCacheMax              = 4096
	supportVisitorTokenHeader        = "X-Support-Visitor-Token"
	supportVisitorTokenBytes         = 32
	supportSourcePageMaxBytes        = 200
	supportEmailIdleBeforeSend       = 2 * time.Minute
	supportEmailMaxInFlight          = 8
	supportDiagnosticsTimeout        = 3 * time.Second
	supportEmailTimeout              = 20 * time.Second
	supportOperatorLabelDefault      = "Malibu Support"
	supportAgentLabelDefault         = "Malibu Support Agent"
	// supportVisitorDailySurface is the global rolling-24h visitor message
	// ceiling's durable counter (one key for all visitors).
	supportVisitorDailySurface = "support_public_chat_daily"
	supportVisitorDailyKey     = "global"
	supportAdminListDefault    = 100
	supportAdminListMax        = 200
)

var supportCategories = map[string]bool{
	"billing": true, "plans": true, "api_error": true, "account_keys": true, "general": true, "other": true,
}

var supportChannels = map[string]bool{
	"web_chat": true, "console_chat": true, "console_ticket": true, "email": true,
}

var supportStatuses = map[string]bool{
	"open": true, "waiting_on_user": true, "escalated": true, "resolved": true, "closed": true,
}

var supportHandlerModes = map[string]bool{"agent_auto": true, "agent_copilot": true, "human_only": true}

var supportPriorities = map[string]bool{"low": true, "normal": true, "high": true, "urgent": true}

// supportEmailProviders checks verified OAuth providers first, then instant_email.
var supportEmailProviders = []string{"github", "google", "apple", "email", "instant_email"}

func (s *Server) supportWebhook() *supportWebhookDispatcher {
	s.supportHookOnce.Do(func() {
		s.supportHook = newSupportWebhookDispatcher(s.cfg.Support.WebhookURL, s.cfg.Support.WebhookSecret, s.now)
	})
	return s.supportHook
}

// DrainSupportBackground stops and drains queued support webhooks and
// in-flight reply emails before store.Close().
func (s *Server) DrainSupportBackground(ctx context.Context) {
	if hook := s.supportWebhook(); hook != nil {
		hook.close(ctx)
	}
	done := make(chan struct{})
	go func() {
		s.supportEmailWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		slog.Warn("support email drain timed out")
	}
}

// supportVisitorBusyTotal counts visitor chat requests refused by the global
// open-visitor cap or daily ceiling, so operators can see the chat is full.
var supportVisitorBusyTotal atomic.Int64

// supportDraftCounters counts agent drafts by outcome for /metrics, so a
// backlog of drafts waiting for an operator is visible (created minus
// approved minus discarded).
type supportDraftCounters struct {
	created, approved, discarded atomic.Int64
}

func (c *supportDraftCounters) prometheus() string {
	return "# HELP gateway_support_drafts_total Agent reply drafts on agent_copilot tickets by outcome.\n" +
		"# TYPE gateway_support_drafts_total counter\n" +
		"gateway_support_drafts_total{state=\"created\"} " + strconv.FormatInt(c.created.Load(), 10) + "\n" +
		"gateway_support_drafts_total{state=\"approved\"} " + strconv.FormatInt(c.approved.Load(), 10) + "\n" +
		"gateway_support_drafts_total{state=\"discarded\"} " + strconv.FormatInt(c.discarded.Load(), 10) + "\n" +
		"# HELP gateway_support_visitor_busy_total Visitor chat requests refused by the global visitor cap or daily ceiling.\n" +
		"# TYPE gateway_support_visitor_busy_total counter\n" +
		"gateway_support_visitor_busy_total " + strconv.FormatInt(supportVisitorBusyTotal.Load(), 10) + "\n"
}

func (s *Server) supportDefaultHandlerMode() string {
	if m := s.cfg.Support.DefaultHandlerMode; supportHandlerModes[m] {
		return m
	}
	return "agent_copilot"
}

func hashVisitorToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newVisitorToken() (string, error) {
	b := make([]byte, supportVisitorTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sv_" + hex.EncodeToString(b), nil
}

// visitorTokenHash reads and shape-checks X-Support-Visitor-Token.
func visitorTokenHash(r *http.Request) (string, bool) {
	raw := strings.TrimSpace(r.Header.Get(supportVisitorTokenHeader))
	if !strings.HasPrefix(raw, "sv_") || len(raw) != 3+2*supportVisitorTokenBytes {
		return "", false
	}
	if _, err := hex.DecodeString(raw[3:]); err != nil {
		return "", false
	}
	return hashVisitorToken(raw), true
}

func isBidiControl(r rune) bool {
	return r == 0x200E || r == 0x200F || (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069)
}

func stripSupportControls(raw string, allowNewline bool) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if isBidiControl(r) || r == 0x7f {
			continue
		}
		if r < 0x20 {
			if allowNewline && (r == '\n' || r == '\t') {
				b.WriteRune(r)
			} else if !allowNewline {
				b.WriteByte(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// cleanSupportText validates UTF-8, strips control/bidi chars, trims, bounds
// bytes and redacts credentials, returning whether anything was redacted.
func cleanSupportText(raw string, maxBytes int) (string, bool, string) {
	if !utf8.ValidString(raw) {
		return "", false, "invalid_text"
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	cleaned := strings.TrimSpace(stripSupportControls(raw, true))
	if cleaned == "" {
		return "", false, "empty_message"
	}
	if len(cleaned) > maxBytes {
		return "", false, "message_too_long"
	}
	out, redacted := redactSupportSecrets(cleaned)
	return out, redacted, ""
}

func cleanSupportSubject(raw, fallbackBody string) (string, bool, string) {
	if !utf8.ValidString(raw) {
		return "", false, "invalid_subject"
	}
	cleaned := strings.TrimSpace(stripSupportControls(raw, false))
	redacted := false
	if cleaned == "" {
		// Redact before truncating so clipped secrets never leak prefixes.
		fb := strings.TrimSpace(stripSupportControls(fallbackBody, false))
		fb, redacted = redactSupportSecrets(fb)
		if utf8.RuneCountInString(fb) > 80 {
			fb = string([]rune(fb)[:80]) + "..."
		}
		cleaned = fb
	} else {
		if utf8.RuneCountInString(cleaned) > supportSubjectMaxRunes {
			return "", false, "subject_too_long"
		}
		cleaned, redacted = redactSupportSecrets(cleaned)
	}
	if cleaned == "" {
		return "", false, "subject_required"
	}
	return cleaned, redacted, ""
}

func cleanSupportLabel(raw, fallback string) string {
	if !utf8.ValidString(raw) {
		return fallback
	}
	cleaned := strings.TrimSpace(stripSupportControls(raw, false))
	if cleaned == "" || utf8.RuneCountInString(cleaned) > 64 {
		return fallback
	}
	return cleaned
}

func cleanSupportEmail(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", true
	}
	if len(raw) > 254 {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return "", false
		}
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Address != raw || !auth.DeliverableEmail(raw) {
		return "", false
	}
	return strings.ToLower(raw), true
}

func cleanSourcePage(raw string) string {
	raw = strings.TrimSpace(raw)
	// Strip query strings and fragments so tokens in URLs are never stored.
	if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
		raw = raw[:idx]
	}
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || len(raw) > supportSourcePageMaxBytes {
		return ""
	}
	raw = stripSupportControls(raw, false)
	for _, ch := range raw {
		if ch == '<' || ch == '>' || ch == '"' {
			return ""
		}
	}
	out, _ := redactSupportSecrets(raw)
	return out
}

func decodeSupportBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	ct := r.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, supportRequestBodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		drainIfMaxBytesExceeded(w, r, err, supportRequestBodyLimit+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_support_request", "Invalid support request body")
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_support_request", "Invalid trailing data in request body")
		return false
	}
	return true
}

// supportMemoryAllow rejects spam bursts in memory before touching SQLite's
// single writer connection.
func (s *Server) supportMemoryAllow(key string, limit int) bool {
	return s.supportMemoryAllowPeriod(key, limit, time.Hour)
}

func (s *Server) supportMemoryAllowPeriod(key string, limit int, period time.Duration) bool {
	if s.supportLimits == nil {
		return true
	}
	return s.supportLimits.allowWithRefillPeriod(key, limit, s.now(), period).Admitted
}

func (s *Server) supportDurableRateLimit(w http.ResponseWriter, r *http.Request, surface, key string, limit int) bool {
	return s.supportDurableRateLimitWindow(w, r, surface, key, limit, time.Hour)
}

func (s *Server) supportDurableRateLimitWindow(w http.ResponseWriter, r *http.Request, surface, key string, limit int, window time.Duration) bool {
	now := s.now()
	err := s.store.ReservePublicIssuance(r.Context(), storage.PublicIssuanceReservation{
		Surface: surface, ClientIP: key, WindowStart: now.Add(-window), Limit: limit, CreatedAt: now,
	})
	if errors.Is(err, storage.ErrRateLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support messages. Please wait a little and try again.")
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "support_limit_check_failed", "Could not check support rate limit")
		return false
	}
	return true
}

func (s *Server) supportPublicMemoryAllowKey(key string, limit int) bool {
	if s.supportPublicLimits == nil {
		return true
	}
	return s.supportPublicLimits.allowWithRefillPeriod(key, limit, s.now(), time.Hour).Admitted
}

func (s *Server) supportMemoryPeekPeriod(key string, limit int, period time.Duration) bool {
	if s.supportLimits == nil {
		return true
	}
	return s.supportLimits.peekWithRefillPeriod(key, limit, s.now(), period)
}

type publicIssuanceBatchStore interface {
	ReservePublicIssuanceBatch(ctx context.Context, reservations []storage.PublicIssuanceReservation) error
	DeletePublicIssuanceBatch(ctx context.Context, reservations []storage.PublicIssuanceReservation) error
}

// supportUnpaidCreateAllow peeks in-memory unpaid caps, reserves all durable
// quotas atomically in a single transaction when supported, and returns commit
// and release callbacks: call commitMem after the ticket opens/claims, or
// release to roll back the durable reservation if it fails or is a no-op.
func (s *Server) supportUnpaidCreateAllow(w http.ResponseWriter, r *http.Request, accountID, ip string) (commitMem, release func(), ok bool) {
	noop := func() {}
	now := s.now()
	ipKey := signupIPKey(ip)
	subKey := signupSubnetKey(ip)
	dayKey := "support_unpaid_ticket_create_day:" + accountID
	ipMemKey := "support_unpaid_ticket_create_ip:" + ipKey
	subMemKey := "support_unpaid_ticket_create_sub:" + subKey
	subDayMemKey := "support_unpaid_ticket_create_sub_day:" + subKey

	// Peek all in-memory buckets without mutating them so one exhausted scope
	// never drains shared IP/subnet tokens or hits SQLite needlessly.
	if !s.supportMemoryPeekPeriod(dayKey, supportUnpaidBuyerCreatePerDay, 24*time.Hour) ||
		!s.supportMemoryPeekPeriod(ipMemKey, supportUnpaidCreatePerIPPerHour, time.Hour) ||
		!s.supportMemoryPeekPeriod(subMemKey, supportUnpaidCreatePerSubPerHour, time.Hour) ||
		!s.supportMemoryPeekPeriod(subDayMemKey, supportUnpaidCreatePerSubPerDay, 24*time.Hour) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support messages. Please wait a little and try again.")
		return noop, noop, false
	}

	// Keep the per-account 24h reservation last so non-batch fallback stores
	// also avoid burning the caller's daily slot on a shared IP/subnet denial.
	reservations := []storage.PublicIssuanceReservation{
		{Surface: "support_unpaid_ticket_create_ip", ClientIP: ipKey, WindowStart: now.Add(-time.Hour), Limit: supportUnpaidCreatePerIPPerHour, CreatedAt: now},
		{Surface: "support_unpaid_ticket_create_sub", ClientIP: subKey, WindowStart: now.Add(-time.Hour), Limit: supportUnpaidCreatePerSubPerHour, CreatedAt: now},
		{Surface: "support_unpaid_ticket_create_sub_day", ClientIP: subKey, WindowStart: now.Add(-24 * time.Hour), Limit: supportUnpaidCreatePerSubPerDay, CreatedAt: now},
		{Surface: "support_unpaid_ticket_create_day", ClientIP: accountID, WindowStart: now.Add(-24 * time.Hour), Limit: supportUnpaidBuyerCreatePerDay, CreatedAt: now},
	}
	release = noop
	if bs, ok := s.store.(publicIssuanceBatchStore); ok {
		err := bs.ReservePublicIssuanceBatch(r.Context(), reservations)
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support messages. Please wait a little and try again.")
			return noop, noop, false
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "support_limit_check_failed", "Could not check support rate limit")
			return noop, noop, false
		}
		release = func() {
			rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = bs.DeletePublicIssuanceBatch(rctx, reservations)
		}
	} else {
		for _, res := range reservations {
			if !s.supportDurableRateLimitWindow(w, r, res.Surface, res.ClientIP, res.Limit, res.CreatedAt.Sub(res.WindowStart)) {
				return noop, noop, false
			}
		}
	}

	commitMem = func() {
		s.supportMemoryAllowPeriod(dayKey, supportUnpaidBuyerCreatePerDay, 24*time.Hour)
		s.supportMemoryAllowPeriod(ipMemKey, supportUnpaidCreatePerIPPerHour, time.Hour)
		s.supportMemoryAllowPeriod(subMemKey, supportUnpaidCreatePerSubPerHour, time.Hour)
		s.supportMemoryAllowPeriod(subDayMemKey, supportUnpaidCreatePerSubPerDay, 24*time.Hour)
	}
	return commitMem, release, true
}

func (s *Server) supportVisitorLimits() storage.SupportVisitorLimits {
	n := s.cfg.Support.MaxOpenVisitorTickets
	if n <= 0 {
		n = config.DefaultSupportMaxOpenVisitorTickets
	}
	return storage.SupportVisitorLimits{MaxOpenVisitorTickets: n, ActiveSince: s.now().Add(-supportVisitorActiveWindow)}
}

// supportVisitorCapacityPrecheck refuses a new visitor chat when the open
// visitor cap is already full, before any shared budget is charged. The
// create transaction re-checks the cap atomically.
func (s *Server) supportVisitorCapacityPrecheck(w http.ResponseWriter, r *http.Request) bool {
	lim := s.supportVisitorLimits()
	n, err := s.readStore().CountActiveVisitorSupportTickets(r.Context(), lim.ActiveSince)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "support_limit_check_failed", "Could not check support rate limit")
		return false
	}
	if n >= lim.MaxOpenVisitorTickets {
		writeSupportStoreError(w, storage.ErrSupportVisitorCapacity)
		return false
	}
	return true
}

// supportSubnetDailyAllow charges a per-subnet rolling-24h budget.
func (s *Server) supportSubnetDailyAllow(w http.ResponseWriter, r *http.Request, surface, ip string, limit int) bool {
	now := s.now()
	err := s.store.ReservePublicIssuance(r.Context(), storage.PublicIssuanceReservation{
		Surface: surface, ClientIP: signupSubnetKey(ip), WindowStart: now.Add(-24 * time.Hour), Limit: limit, CreatedAt: now,
	})
	if errors.Is(err, storage.ErrRateLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support messages. Please wait a little and try again.")
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "support_limit_check_failed", "Could not check support rate limit")
		return false
	}
	return true
}

// supportVisitorDailyAllow charges one anonymous visitor message against the
// global rolling-24h ceiling. Run it after the per-IP and per-subnet limits
// so a single client is throttled before it can drain the shared budget.
func (s *Server) supportVisitorDailyAllow(w http.ResponseWriter, r *http.Request) bool {
	limit := s.cfg.Support.VisitorMessagesPerDay
	if limit <= 0 {
		limit = config.DefaultSupportVisitorMessagesPerDay
	}
	now := s.now()
	err := s.store.ReservePublicIssuance(r.Context(), storage.PublicIssuanceReservation{
		Surface: supportVisitorDailySurface, ClientIP: supportVisitorDailyKey,
		WindowStart: now.Add(-24 * time.Hour), Limit: limit, CreatedAt: now,
	})
	if errors.Is(err, storage.ErrRateLimit) {
		slog.Warn("support visitor daily ceiling reached", "limit", limit)
		writeSupportStoreError(w, storage.ErrSupportVisitorCapacity)
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "support_limit_check_failed", "Could not check support rate limit")
		return false
	}
	return true
}

func (s *Server) supportRateLimit(w http.ResponseWriter, r *http.Request, surface, key string, limit int) bool {
	if !s.supportMemoryAllow(surface+":"+key, limit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support messages. Please wait a little and try again.")
		return false
	}
	return s.supportDurableRateLimit(w, r, surface, key, limit)
}

func (s *Server) supportPublicMemoryAllow(w http.ResponseWriter, surface, ip string, ipLimit, subnetLimit int) bool {
	ipKey := signupIPKey(ip)
	subKey := signupSubnetKey(ip)
	if !s.supportPublicMemoryAllowKey(surface+":ip:"+ipKey, ipLimit) || !s.supportPublicMemoryAllowKey(surface+":sub:"+subKey, subnetLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support messages. Please wait a little and try again.")
		return false
	}
	return true
}

func (s *Server) supportPublicDurableRateLimit(w http.ResponseWriter, r *http.Request, surface, ip string, ipLimit, subnetLimit int) bool {
	ipKey := signupIPKey(ip)
	subKey := signupSubnetKey(ip)
	// Charge per-IP before subnet so one abusive IP cannot exhaust the shared /24 quota.
	if !s.supportDurableRateLimit(w, r, surface, ipKey, ipLimit) {
		return false
	}
	return s.supportDurableRateLimit(w, r, surface+"_sub", subKey, subnetLimit)
}

func writeSupportJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, body)
}

func writeSupportStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
	case errors.Is(err, storage.ErrSupportOpenLimitReached):
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "too_many_open_tickets", "You already have the maximum number of open tickets. Reply to an existing ticket or close one first.")
	case errors.Is(err, storage.ErrSupportMessageLimitReached):
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "ticket_message_limit", "This conversation reached its message limit. Please start a new ticket.")
	case errors.Is(err, storage.ErrSupportTicketClosed):
		writeError(w, http.StatusConflict, "invalid_request_error", "ticket_closed", "This ticket is closed. Please open a new one.")
	case errors.Is(err, storage.ErrSupportHumanTakeover):
		writeError(w, http.StatusConflict, "invalid_request_error", "human_takeover_active", "A human has taken over this ticket")
	case errors.Is(err, storage.ErrSupportVisitorCapacity):
		supportVisitorBusyTotal.Add(1)
		slog.Warn("support visitor chat refused: global visitor limit reached")
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_chat_busy", "Support chat is busy right now. Please try again later, or sign in to the Console to open a ticket.")
	case errors.Is(err, storage.ErrSupportDraftNotPending):
		writeError(w, http.StatusConflict, "invalid_request_error", "draft_not_pending", "This draft was already approved or discarded")
	case errors.Is(err, storage.ErrSupportDraftLimitReached):
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "draft_limit", "This ticket has too many drafts waiting for review")
	default:
		writeError(w, http.StatusInternalServerError, "server_error", "support_store_failed", "Could not process support request")
	}
}

// supportTicketPath splits "<prefix><id>[/<action>]".
func supportTicketPath(path, prefix string) (id, action string, ok bool) {
	rest := strings.TrimPrefix(path, prefix)
	if rest == path || rest == "" {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) > 2 || !safeID(parts[0]) || parts[0] == "" {
		return "", "", false
	}
	if len(parts) == 2 {
		action = parts[1]
	}
	return parts[0], action, true
}

type supportThreadResponse struct {
	Object   string                         `json:"object"`
	Ticket   supportPublicTicket            `json:"ticket"`
	Messages []storage.SupportTicketMessage `json:"messages"`
	// VisitorToken is returned once, when a public chat is created.
	VisitorToken string `json:"visitor_token,omitempty"`
	Redacted     bool   `json:"redacted,omitempty"`
}

type supportPublicTicket struct {
	TicketID          string     `json:"ticket_id"`
	Channel           string     `json:"channel"`
	Category          string     `json:"category"`
	Subject           string     `json:"subject"`
	Status            string     `json:"status"`
	HumanAssigned     bool       `json:"human_assigned"`
	HasEmail          bool       `json:"has_email"`
	AttachedRequestID string     `json:"attached_request_id,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	ClosedAt          *time.Time `json:"closed_at,omitempty"`
}

func publicSupportTicket(t storage.SupportTicket) supportPublicTicket {
	var closedAt *time.Time
	if !t.ClosedAt.IsZero() {
		c := t.ClosedAt
		closedAt = &c
	}
	return supportPublicTicket{
		TicketID: t.TicketID, Channel: t.Channel, Category: t.Category, Subject: t.Subject, Status: t.Status,
		HumanAssigned: t.HandlerMode == "human_only", HasEmail: t.VisitorEmail != "" || t.AccountID != "",
		AttachedRequestID: t.AttachedRequestID, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, ClosedAt: closedAt,
	}
}

func countSupportUserMessages(msgs []storage.SupportTicketMessage) int {
	n := 0
	for _, m := range msgs {
		if m.SenderRole == "user" && !m.IsInternalNote {
			n++
		}
	}
	return n
}

func publicSupportMessages(msgs []storage.SupportTicketMessage) []storage.SupportTicketMessage {
	out := make([]storage.SupportTicketMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.IsInternalNote {
			continue
		}
		out = append(out, m)
	}
	return out
}

type supportPublicSummary struct {
	TicketID       string    `json:"ticket_id"`
	Channel        string    `json:"channel"`
	Category       string    `json:"category"`
	Subject        string    `json:"subject"`
	Status         string    `json:"status"`
	HumanAssigned  bool      `json:"human_assigned"`
	MessageCount   int       `json:"message_count"`
	LastSenderRole string    `json:"last_sender_role,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// ---------------------------------------------------------------------------
// Buyer routes: /v1/tickets, /v1/tickets/{id}[/messages|/close], /v1/tickets/claim

func (s *Server) handleTickets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleTicketsList(w, r)
	case http.MethodPost:
		s.handleTicketsCreate(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *Server) handleTicketsList(w http.ResponseWriter, r *http.Request) {
	v, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	status := r.URL.Query().Get("status")
	switch status {
	case "", "active", "resolved", "open", "waiting_on_user", "escalated", "closed":
	default:
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_status", "status filter is invalid")
		return
	}
	items, err := s.readStore().ListSupportTicketsByAccount(r.Context(), v.AccountID, status, 100)
	if err != nil {
		writeSupportStoreError(w, err)
		return
	}
	out := make([]supportPublicSummary, 0, len(items))
	for _, it := range items {
		out = append(out, supportPublicSummary{
			TicketID: it.TicketID, Channel: it.Channel, Category: it.Category, Subject: it.Subject, Status: it.Status,
			HumanAssigned: it.HandlerMode == "human_only", MessageCount: it.MessageCount, LastSenderRole: it.LastSenderRole,
			CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt,
		})
	}
	writeSupportJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
}

type supportBuyerCreateRequest struct {
	Channel    string `json:"channel"`
	Category   string `json:"category"`
	Subject    string `json:"subject"`
	Message    string `json:"message"`
	RequestID  string `json:"request_id"`
	SourcePage string `json:"source_page"`
}

func (s *Server) handleTicketsCreate(w http.ResponseWriter, r *http.Request) {
	v, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	var req supportBuyerCreateRequest
	if !decodeSupportBody(w, r, &req) {
		return
	}
	channel := req.Channel
	if channel == "" {
		channel = "console_ticket"
	}
	if channel != "console_ticket" && channel != "console_chat" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_channel", "channel must be console_ticket or console_chat")
		return
	}
	category := req.Category
	if category == "" {
		category = "general"
	}
	if !supportCategories[category] {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_category", "category is invalid")
		return
	}
	body, bodyRedacted, code := cleanSupportText(req.Message, supportTicketBodyMaxBytes)
	if code != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, "message is required and must be at most 8 KB")
		return
	}
	subject, subRedacted, code := cleanSupportSubject(req.Subject, body)
	if code != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, "subject must be 1 to 160 characters")
		return
	}
	if req.RequestID != "" {
		if _, isSecret := redactSupportSecrets(req.RequestID); isSecret || !activityRequestIDPattern.MatchString(req.RequestID) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_id", "request_id is invalid")
			return
		}
	}
	active, activeErr := s.readStore().ListSupportTicketsByAccount(r.Context(), v.AccountID, "active", supportMaxOpenPerAccount)
	if activeErr == nil && len(active) >= supportMaxOpenPerAccount {
		writeSupportStoreError(w, storage.ErrSupportOpenLimitReached)
		return
	}
	// Enforce the durable buyer hourly cap before consulting Coordinator so
	// rejected retries cannot amplify Coordinator calls across restarts/TTL.
	if !s.supportRateLimit(w, r, "support_ticket_create", v.AccountID, supportBuyerCreatePerHour) {
		return
	}
	maxOpen := supportMaxOpenPerAccount
	commitUnpaidMem, releaseUnpaid := func() {}, func() {}
	if hasPaid := s.checkAccountHasPaidHistory(r.Context(), v.AccountID); hasPaid != nil && !*hasPaid {
		maxOpen = supportUnpaidMaxOpenPerAccount
		if activeErr == nil && len(active) >= maxOpen {
			writeSupportStoreError(w, storage.ErrSupportOpenLimitReached)
			return
		}
		var allowed bool
		commitUnpaidMem, releaseUnpaid, allowed = s.supportUnpaidCreateAllow(w, r, v.AccountID, s.clientIP(r))
		if !allowed {
			return
		}
	}
	now := s.now()
	ticket := storage.SupportTicket{
		TicketID: mustID("tkt"), AccountID: v.AccountID, Channel: channel, Category: category, Subject: subject,
		Status: "open", Priority: "normal", HandlerMode: s.supportDefaultHandlerMode(),
		AttachedRequestID: req.RequestID, SourcePage: cleanSourcePage(req.SourcePage),
		LastUserActivity: now, CreatedAt: now, UpdatedAt: now,
	}
	if category == "billing" {
		ticket.Priority = "high"
	}
	msg := storage.SupportTicketMessage{
		MessageID: mustID("tmsg"), TicketID: ticket.TicketID, SenderRole: "user", SenderLabel: "You", Body: body, CreatedAt: now,
	}
	if err := s.store.CreateSupportTicket(r.Context(), ticket, msg, maxOpen, storage.SupportVisitorLimits{}); err != nil {
		releaseUnpaid()
		writeSupportStoreError(w, err)
		return
	}
	commitUnpaidMem()
	s.supportWebhook().enqueue(supportEventFor("ticket.created", ticket, msg.MessageID, now))
	writeSupportJSON(w, http.StatusCreated, supportThreadResponse{
		Object: "support.ticket", Ticket: publicSupportTicket(ticket), Messages: []storage.SupportTicketMessage{msg}, Redacted: bodyRedacted || subRedacted,
	})
}

func (s *Server) handleTicketItem(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/tickets/claim" {
		s.handleTicketsClaim(w, r)
		return
	}
	id, action, ok := supportTicketPath(r.URL.Path, "/v1/tickets/")
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
	case (action == "messages" || action == "close") && r.Method == http.MethodPost:
	case action != "" && action != "messages" && action != "close":
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	default:
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	v, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	switch action {
	case "":
		t, msgs, err := s.readStore().GetSupportTicketByAccount(r.Context(), id, v.AccountID)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		writeSupportJSON(w, http.StatusOK, supportThreadResponse{Object: "support.ticket", Ticket: publicSupportTicket(t), Messages: publicSupportMessages(msgs)})
	case "messages":
		var req struct {
			Message string `json:"message"`
		}
		if !decodeSupportBody(w, r, &req) {
			return
		}
		body, redacted, code := cleanSupportText(req.Message, supportTicketBodyMaxBytes)
		if code != "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", code, "message is required and must be at most 8 KB")
			return
		}
		if !s.supportMemoryAllow("support_ticket_message:"+v.AccountID, supportBuyerMessagePerHour) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support messages. Please wait a little and try again.")
			return
		}
		existing, existingMsgs, err := s.readStore().GetSupportTicketByAccount(r.Context(), id, v.AccountID)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		if existing.Status == "closed" {
			writeSupportStoreError(w, storage.ErrSupportTicketClosed)
			return
		}
		if countSupportUserMessages(existingMsgs) >= supportMaxAccountMessages {
			writeSupportStoreError(w, storage.ErrSupportMessageLimitReached)
			return
		}
		maxOpen := supportMaxOpenPerAccount
		if existing.Status == "resolved" {
			if hasPaid := s.checkAccountHasPaidHistory(r.Context(), v.AccountID); hasPaid != nil && !*hasPaid {
				maxOpen = supportUnpaidMaxOpenPerAccount
				if active, aErr := s.readStore().ListSupportTicketsByAccount(r.Context(), v.AccountID, "active", maxOpen); aErr == nil && len(active) >= maxOpen {
					writeSupportStoreError(w, storage.ErrSupportOpenLimitReached)
					return
				}
			}
		}
		if !s.supportDurableRateLimit(w, r, "support_ticket_message", v.AccountID, supportBuyerMessagePerHour) {
			return
		}
		now := s.now()
		t, msg, err := s.store.AppendSupportUserMessage(r.Context(), storage.SupportUserMessageParams{
			TicketID: id, AccountID: v.AccountID, MaxUserMessages: supportMaxAccountMessages, MaxOpenPerAccount: maxOpen, Now: now,
			Message: storage.SupportTicketMessage{MessageID: mustID("tmsg"), SenderLabel: "You", Body: body, CreatedAt: now},
		})
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		s.supportWebhook().enqueue(supportEventFor("ticket.user_replied", t, msg.MessageID, now))
		writeSupportJSON(w, http.StatusCreated, map[string]any{"object": "support.message", "ticket": publicSupportTicket(t), "message": msg, "redacted": redacted})
	case "close":
		if !s.supportMemoryAllow("support_ticket_close:"+v.AccountID, supportBuyerActionPerHour) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support requests. Please wait a little and try again.")
			return
		}
		now := s.now()
		t, changed, err := s.store.CloseSupportTicket(r.Context(), id, v.AccountID, "", now)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		if changed {
			s.supportWebhook().enqueue(supportEventFor("ticket.closed_by_user", t, "", now))
		}
		writeSupportJSON(w, http.StatusOK, map[string]any{"object": "support.ticket", "ticket": publicSupportTicket(t)})
	}
}

func (s *Server) handleTicketsClaim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	v, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	if !s.supportMemoryAllow("support_ticket_claim:"+v.AccountID, supportBuyerActionPerHour) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support requests. Please wait a little and try again.")
		return
	}
	hash, ok := visitorTokenHash(r)
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	}
	var req struct {
		TicketID string `json:"ticket_id"`
	}
	if !decodeSupportBody(w, r, &req) {
		return
	}
	if !safeID(req.TicketID) || req.TicketID == "" {
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	}
	existing, _, err := s.readStore().GetSupportTicketByVisitorHash(r.Context(), req.TicketID, hash)
	if err != nil {
		writeSupportStoreError(w, err)
		return
	}
	if existing.Status == "closed" {
		writeSupportStoreError(w, storage.ErrSupportTicketClosed)
		return
	}
	maxOpen := supportMaxOpenPerAccount
	commitUnpaidMem, releaseUnpaid := func() {}, func() {}
	if existing.AccountID != v.AccountID {
		if hasPaid := s.checkAccountHasPaidHistory(r.Context(), v.AccountID); hasPaid != nil && !*hasPaid {
			maxOpen = supportUnpaidMaxOpenPerAccount
			if active, aErr := s.readStore().ListSupportTicketsByAccount(r.Context(), v.AccountID, "active", maxOpen); aErr == nil && len(active) >= maxOpen {
				writeSupportStoreError(w, storage.ErrSupportOpenLimitReached)
				return
			}
			var allowed bool
			commitUnpaidMem, releaseUnpaid, allowed = s.supportUnpaidCreateAllow(w, r, v.AccountID, s.clientIP(r))
			if !allowed {
				return
			}
		}
	}
	now := s.now()
	t, changed, err := s.store.ClaimVisitorSupportTicket(r.Context(), req.TicketID, hash, v.AccountID, maxOpen, now)
	if err != nil {
		releaseUnpaid()
		writeSupportStoreError(w, err)
		return
	}
	if !changed {
		releaseUnpaid()
	} else {
		commitUnpaidMem()
		s.supportWebhook().enqueue(supportEventFor("ticket.claimed", t, "", now))
	}
	writeSupportJSON(w, http.StatusOK, map[string]any{"object": "support.ticket", "ticket": publicSupportTicket(t)})
}

// ---------------------------------------------------------------------------
// Public visitor chat: /v1/support/chat, /v1/support/chat/{id}[/messages|/close]

type supportPublicCreateRequest struct {
	Category   string `json:"category"`
	Message    string `json:"message"`
	SourcePage string `json:"source_page"`
	Email      string `json:"email"`
}

func (s *Server) handleSupportChatCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	var req supportPublicCreateRequest
	if !decodeSupportBody(w, r, &req) {
		return
	}
	body, redacted, code := cleanSupportText(req.Message, supportChatBodyMaxBytes)
	if code != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, "message is required and must be at most 4 KB")
		return
	}
	email, ok := cleanSupportEmail(req.Email)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_email", "email is invalid")
		return
	}
	category := req.Category
	if category == "" {
		category = "general"
	}
	if !supportCategories[category] {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_category", "category is invalid")
		return
	}
	subject, _, _ := cleanSupportSubject("", body)
	if !s.supportPublicMemoryAllow(w, "support_public_chat_create", s.clientIP(r), supportPublicCreatePerIPPerHour, supportPublicCreatePerSubPerHour) ||
		!s.supportPublicDurableRateLimit(w, r, "support_public_chat_create", s.clientIP(r), supportPublicCreatePerIPPerHour, supportPublicCreatePerSubPerHour) ||
		!s.supportVisitorCapacityPrecheck(w, r) ||
		!s.supportSubnetDailyAllow(w, r, "support_public_chat_create_day", s.clientIP(r), supportPublicCreatePerSubPerDay) ||
		!s.supportVisitorDailyAllow(w, r) {
		return
	}
	token, err := newVisitorToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "support_token_failed", "Could not start chat")
		return
	}
	now := s.now()
	ticket := storage.SupportTicket{
		TicketID: mustID("tkt"), VisitorTokenHash: hashVisitorToken(token), VisitorEmail: email,
		Channel: "web_chat", Category: category, Subject: subject, Status: "open", Priority: "normal",
		HandlerMode: s.supportDefaultHandlerMode(), SourcePage: cleanSourcePage(req.SourcePage),
		LastUserActivity: now, CreatedAt: now, UpdatedAt: now,
	}
	msg := storage.SupportTicketMessage{
		MessageID: mustID("tmsg"), TicketID: ticket.TicketID, SenderRole: "user", SenderLabel: "You", Body: body, CreatedAt: now,
	}
	if err := s.store.CreateSupportTicket(r.Context(), ticket, msg, 0, s.supportVisitorLimits()); err != nil {
		writeSupportStoreError(w, err)
		return
	}
	s.supportWebhook().enqueue(supportEventFor("ticket.created", ticket, msg.MessageID, now))
	writeSupportJSON(w, http.StatusCreated, supportThreadResponse{
		Object: "support.ticket", Ticket: publicSupportTicket(ticket), Messages: []storage.SupportTicketMessage{msg},
		VisitorToken: token, Redacted: redacted,
	})
}

func (s *Server) handleSupportChatItem(w http.ResponseWriter, r *http.Request) {
	id, action, ok := supportTicketPath(r.URL.Path, "/v1/support/chat/")
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
	case (action == "messages" || action == "close") && r.Method == http.MethodPost:
	case action != "" && action != "messages" && action != "close":
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	default:
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	hash, ok := visitorTokenHash(r)
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	}
	switch action {
	case "":
		t, msgs, err := s.readStore().GetSupportTicketByVisitorHash(r.Context(), id, hash)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		writeSupportJSON(w, http.StatusOK, supportThreadResponse{Object: "support.ticket", Ticket: publicSupportTicket(t), Messages: publicSupportMessages(msgs)})
	case "messages":
		var req struct {
			Message string `json:"message"`
			Email   string `json:"email"`
		}
		if !decodeSupportBody(w, r, &req) {
			return
		}
		email, ok := cleanSupportEmail(req.Email)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_email", "email is invalid")
			return
		}
		body := ""
		redacted := false
		if strings.TrimSpace(req.Message) != "" || email == "" {
			var code string
			body, redacted, code = cleanSupportText(req.Message, supportChatBodyMaxBytes)
			if code != "" {
				writeError(w, http.StatusBadRequest, "invalid_request_error", code, "message is required and must be at most 4 KB")
				return
			}
		}
		if body == "" {
			body = "Please email me updates at this address."
		}
		ip := s.clientIP(r)
		if !s.supportPublicMemoryAllow(w, "support_public_chat_message", ip, supportPublicMessagePerIPPerHour, supportPublicMessagePerSubPerHour) {
			return
		}
		existing, existingMsgs, err := s.readStore().GetSupportTicketByVisitorHash(r.Context(), id, hash)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		if existing.Status == "closed" {
			writeSupportStoreError(w, storage.ErrSupportTicketClosed)
			return
		}
		if countSupportUserMessages(existingMsgs) >= supportMaxVisitorMessages {
			writeSupportStoreError(w, storage.ErrSupportMessageLimitReached)
			return
		}
		if !s.supportPublicDurableRateLimit(w, r, "support_public_chat_message", ip, supportPublicMessagePerIPPerHour, supportPublicMessagePerSubPerHour) ||
			!s.supportSubnetDailyAllow(w, r, "support_public_chat_message_day", ip, supportPublicMessagePerSubPerDay) ||
			!s.supportVisitorDailyAllow(w, r) {
			return
		}
		now := s.now()
		t, msg, err := s.store.AppendSupportUserMessage(r.Context(), storage.SupportUserMessageParams{
			TicketID: id, VisitorTokenHash: hash, VisitorEmail: email, MaxUserMessages: supportMaxVisitorMessages,
			VisitorLimits: s.supportVisitorLimits(), Now: now,
			Message: storage.SupportTicketMessage{MessageID: mustID("tmsg"), SenderLabel: "You", Body: body, CreatedAt: now},
		})
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		s.supportWebhook().enqueue(supportEventFor("ticket.user_replied", t, msg.MessageID, now))
		writeSupportJSON(w, http.StatusCreated, map[string]any{"object": "support.message", "ticket": publicSupportTicket(t), "message": msg, "redacted": redacted})
	case "close":
		if !s.supportPublicMemoryAllowKey("support_public_chat_close:ip:"+signupIPKey(s.clientIP(r)), supportPublicMessagePerIPPerHour) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "support_rate_limited", "Too many support requests. Please wait a little and try again.")
			return
		}
		now := s.now()
		t, changed, err := s.store.CloseSupportTicket(r.Context(), id, "", hash, now)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		if changed {
			s.supportWebhook().enqueue(supportEventFor("ticket.closed_by_user", t, "", now))
		}
		writeSupportJSON(w, http.StatusOK, map[string]any{"object": "support.ticket", "ticket": publicSupportTicket(t)})
	}
}

// ---------------------------------------------------------------------------
// Admin / support agent routes: /admin/tickets, /admin/tickets/{id}[/reply]

// supportAdminRole identifies which credential authenticated an /admin/tickets* call.
type supportAdminRole string

const (
	supportRoleOperator supportAdminRole = "operator"
	supportRoleApprover supportAdminRole = "approver"
	supportRoleAgent    supportAdminRole = "agent"
)

// supportAdminAuthorized distinguishes full operator credentials, the
// ticket-scoped support approver token, and the narrowly scoped support agent token.
func (s *Server) supportAdminAuthorized(w http.ResponseWriter, r *http.Request) (supportAdminRole, bool) {
	if ok, legacy := adminBearerMatch(r.Header, &s.cfg, adminScopeTickets); ok {
		if legacy {
			s.adminAuth.recordLegacy(adminScopeTickets)
		}
		return supportRoleOperator, true
	}
	if operatorBearerAuthorized(r.Header, s.cfg.Support.ApproverToken) {
		return supportRoleApprover, true
	}
	if operatorBearerAuthorized(r.Header, s.cfg.Support.AgentToken) {
		return supportRoleAgent, true
	}
	s.adminAuth.recordFailure(adminScopeTickets)
	writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_operator_token", "Invalid operator token")
	return "", false
}

func (s *Server) handleAdminTickets(w http.ResponseWriter, r *http.Request) {
	role, ok := s.supportAdminAuthorized(w, r)
	if !ok {
		return
	}
	isOperator := role == supportRoleOperator
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	q := r.URL.Query()
	filter := storage.SupportTicketAdminFilter{
		Status: q.Get("status"), Category: q.Get("category"), Channel: q.Get("channel"),
		HandlerMode: q.Get("handler_mode"), AccountID: q.Get("account_id"), HasAccount: q.Get("has_account"),
		AgentScope: !isOperator, Limit: supportAdminListDefault,
	}
	if (filter.Status != "" && !supportStatuses[filter.Status]) ||
		(filter.Category != "" && !supportCategories[filter.Category]) ||
		(filter.Channel != "" && !supportChannels[filter.Channel]) ||
		(filter.HandlerMode != "" && !supportHandlerModes[filter.HandlerMode]) ||
		(filter.AccountID != "" && !safeID(filter.AccountID)) ||
		(filter.HasAccount != "" && filter.HasAccount != "true" && filter.HasAccount != "false") {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_filter", "filter is invalid")
		return
	}
	if !isOperator && filter.AccountID != "" {
		// The agent works ticket by ticket; it may not enumerate an
		// account's whole support history.
		writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support agent token cannot filter by account")
		return
	}
	var bad bool
	if filter.PendingDraft, bad = parseSupportBoolParam(q.Get("pending_draft")); bad {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_filter", "pending_draft must be true or false")
		return
	}
	if filter.AwaitingReply, bad = parseSupportBoolParam(q.Get("awaiting_reply")); bad {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_filter", "awaiting_reply must be true or false")
		return
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > supportAdminListMax {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", fmt.Sprintf("limit must be 1 to %d", supportAdminListMax))
			return
		}
		filter.Limit = n
	}
	if raw := q.Get("cursor"); raw != "" {
		at, id, ok := parseSupportAdminCursor(raw)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_cursor", "cursor is invalid")
			return
		}
		filter.BeforeUpdatedAt, filter.BeforeTicketID = at, id
	}
	// Ask for one more row than the page to know whether another page exists.
	want := filter.Limit
	filter.Limit = want + 1
	items, err := s.readStore().AdminListSupportTickets(r.Context(), filter)
	if err != nil {
		writeSupportStoreError(w, err)
		return
	}
	nextCursor := ""
	if len(items) > want {
		items = items[:want]
		last := items[len(items)-1]
		nextCursor = formatSupportAdminCursor(last.UpdatedAt, last.TicketID)
	}
	if !isOperator {
		for i := range items {
			items[i].VisitorEmail = ""
			items[i].AccountID = ""
		}
	}
	resp := map[string]any{"object": "list", "data": items, "has_more": nextCursor != ""}
	if nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	writeSupportJSON(w, http.StatusOK, resp)
}

// parseSupportBoolParam reads an optional "true"/"false" query value; the
// second result reports an invalid value.
func parseSupportBoolParam(raw string) (bool, bool) {
	switch raw {
	case "":
		return false, false
	case "true":
		return true, false
	case "false":
		return false, false
	default:
		return false, true
	}
}

// formatSupportAdminCursor encodes a keyset position as "<unix_nanos>.<ticket_id>".
func formatSupportAdminCursor(at time.Time, ticketID string) string {
	return strconv.FormatInt(at.UTC().UnixNano(), 10) + "." + ticketID
}

func parseSupportAdminCursor(raw string) (time.Time, string, bool) {
	if len(raw) > 128 {
		return time.Time{}, "", false
	}
	nanos, id, ok := strings.Cut(raw, ".")
	if !ok || id == "" || !safeID(id) {
		return time.Time{}, "", false
	}
	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, "", false
	}
	return time.Unix(0, n).UTC(), id, true
}

type supportDiagnostics struct {
	Available       bool                        `json:"available"`
	Error           string                      `json:"error,omitempty"`
	HasPaidHistory  *bool                       `json:"has_paid_history,omitempty"`
	AccountStatus   string                      `json:"account_status,omitempty"`
	QuotaClass      string                      `json:"quota_class,omitempty"`
	AccountCreated  *time.Time                  `json:"account_created_at,omitempty"`
	TokensToday     int64                       `json:"tokens_today"`
	Tokens24h       int64                       `json:"tokens_24h"`
	ActiveReserved  int64                       `json:"active_reserved_tokens"`
	ActiveKeyCount  int                         `json:"active_key_count"`
	APIKeys         []supportDiagKey            `json:"api_keys"`
	RecentRequests  []supportDiagRequest        `json:"recent_requests"`
	AttachedRequest *supportDiagAttachedRequest `json:"attached_request,omitempty"`
	AttachedFound   bool                        `json:"attached_request_found"`
}

type supportDiagKey struct {
	Prefix  string `json:"prefix,omitempty"`
	Status  string `json:"status"`
	Created string `json:"created_at"`
}

type supportDiagAttachedRequest struct {
	RequestID        string    `json:"request_id"`
	Outcome          string    `json:"outcome"`
	PromptTokens     int64     `json:"prompt_tokens"`
	CompletionTokens int64     `json:"completion_tokens"`
	TotalTokens      int64     `json:"total_tokens"`
	TokenSource      string    `json:"token_source"`
	CreatedAt        time.Time `json:"created_at"`
}

type supportDiagRequest struct {
	RequestID   string    `json:"request_id"`
	Outcome     string    `json:"outcome"`
	TotalTokens int64     `json:"total_tokens"`
	CreatedAt   time.Time `json:"created_at"`
}

func rawJSONPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

type supportPaidCacheEntry struct {
	val       *bool
	expiresAt time.Time
}

func (s *Server) getCachedPaidHistory(accountID string, now time.Time) (*bool, bool) {
	s.supportPaidCacheMu.Lock()
	defer s.supportPaidCacheMu.Unlock()
	if s.supportPaidCache == nil {
		return nil, false
	}
	entry, ok := s.supportPaidCache[accountID]
	if !ok || !now.Before(entry.expiresAt) {
		delete(s.supportPaidCache, accountID)
		return nil, false
	}
	if entry.val == nil {
		return nil, true
	}
	v := *entry.val
	return &v, true
}

func (s *Server) setCachedPaidHistory(accountID string, val *bool, now time.Time) {
	ttl := supportPaidCacheErrTTL
	var stored *bool
	if val != nil {
		v := *val
		stored = &v
		if v {
			ttl = supportPaidCacheTrueTTL
		} else {
			ttl = supportPaidCacheFalseTTL
		}
	}
	s.supportPaidCacheMu.Lock()
	defer s.supportPaidCacheMu.Unlock()
	if s.supportPaidCache == nil {
		s.supportPaidCache = make(map[string]supportPaidCacheEntry)
	}
	if len(s.supportPaidCache) >= supportPaidCacheMax {
		for k, e := range s.supportPaidCache {
			if !now.Before(e.expiresAt) {
				delete(s.supportPaidCache, k)
			}
		}
		if len(s.supportPaidCache) >= supportPaidCacheMax {
			target := (supportPaidCacheMax * 3) / 4
			for k := range s.supportPaidCache {
				delete(s.supportPaidCache, k)
				if len(s.supportPaidCache) <= target {
					break
				}
			}
		}
	}
	s.supportPaidCache[accountID] = supportPaidCacheEntry{val: stored, expiresAt: now.Add(ttl)}
}

func parsePrepaidPaidHistory(payload []byte) (bool, error) {
	var r struct {
		Paid               json.RawMessage `json:"paid"`
		StripeFrozen       json.RawMessage `json:"stripe_dispute_frozen"`
		StripeClawbackOwed json.RawMessage `json:"stripe_clawback_owed_usd"`
		AccountFrozen      json.RawMessage `json:"account_frozen"`
	}
	if err := json.Unmarshal(payload, &r); err != nil {
		return false, err
	}
	decPaid, okPaid := rawDecimal(r.Paid)
	if !okPaid || decPaid == "" {
		return false, errors.New("prepaid paid field missing or invalid")
	}
	paidVal, err := strconv.ParseFloat(strings.TrimSpace(decPaid), 64)
	if err != nil || math.IsNaN(paidVal) || math.IsInf(paidVal, 0) || paidVal < 0 {
		return false, errors.New("prepaid paid field invalid")
	}
	frozen, okFrozen := rawBool(r.StripeFrozen)
	if !okFrozen {
		return false, errors.New("prepaid stripe_dispute_frozen invalid")
	}
	acctFrozen, okAcctFrozen := rawBool(r.AccountFrozen)
	if !okAcctFrozen {
		return false, errors.New("prepaid account_frozen invalid")
	}
	decClawback, okClawback := rawDecimal(r.StripeClawbackOwed)
	if !okClawback {
		return false, errors.New("prepaid stripe_clawback_owed_usd invalid")
	}
	return paidVal > 0 || frozen || acctFrozen || positiveDecimal(decClawback), nil
}

// parsePlansPaidHistory returns (hasPaid, authoritative, err). When Coordinator
// populates the explicit has_paid_history boolean (derived from realized money
// tables), authoritative is true and callers should trust hasPaid directly
// without calling /internal/prepaid/balance.
func parsePlansPaidHistory(payload []byte) (hasPaid bool, authoritative bool, err error) {
	var r struct {
		HasPaidHistory *bool           `json:"has_paid_history"`
		Active         bool            `json:"active"`
		Subscription   json.RawMessage `json:"subscription"`
		PaidCredits    *int64          `json:"paid_credits"`
		Unlimited      *struct {
			Active             bool   `json:"active"`
			SubscriptionStatus string `json:"subscription_status"`
			PeriodStartUTC     string `json:"period_start_utc"`
			PeriodEndUTC       string `json:"period_end_utc"`
			PaidThroughUTC     string `json:"paid_through_utc"`
			TrialActive        bool   `json:"trial_active"`
		} `json:"unlimited"`
		Member *struct {
			Tier               string `json:"tier"`
			ActiveUntilUTC     string `json:"active_until_utc"`
			Deposits30dCredits int64  `json:"deposits_30d_credits"`
		} `json:"member"`
	}
	if err := json.Unmarshal(payload, &r); err != nil {
		return false, false, err
	}
	if r.HasPaidHistory != nil {
		return *r.HasPaidHistory, true, nil
	}
	if r.PaidCredits == nil || *r.PaidCredits < 0 {
		return false, false, errors.New("plans paid_credits missing or invalid")
	}
	if *r.PaidCredits > 0 || r.Active || rawJSONPresent(r.Subscription) {
		return true, false, nil
	}
	if r.Unlimited != nil {
		subStatus := strings.ToLower(strings.TrimSpace(r.Unlimited.SubscriptionStatus))
		hasPeriod := strings.TrimSpace(r.Unlimited.PeriodStartUTC) != "" ||
			strings.TrimSpace(r.Unlimited.PeriodEndUTC) != "" ||
			strings.TrimSpace(r.Unlimited.PaidThroughUTC) != ""
		// Legacy rolling-deploy fallback (when Coordinator omits has_paid_history):
		// exclude unpaid/incomplete/trial states so only realized-paid statuses
		// qualify (canceled requires paid period timestamps).
		subStatusPaid := subStatus != "" && subStatus != "incomplete" && subStatus != "trialing" && (subStatus != "canceled" || hasPeriod)
		if subStatusPaid {
			return true, false, nil
		}
	}
	if r.Member != nil && (strings.TrimSpace(r.Member.Tier) != "" ||
		strings.TrimSpace(r.Member.ActiveUntilUTC) != "" ||
		r.Member.Deposits30dCredits > 0) {
		return true, false, nil
	}
	return false, false, nil
}

// checkAccountHasPaidHistory queries Coordinator's read-only /internal/plans/me
// endpoint (falling back to /internal/prepaid/balance only when running against
// an older Coordinator that omits has_paid_history) to determine whether
// accountID has any realized paid deposit or paid plan/subscription history.
//
// Returns true if paid history is confirmed, false only when Coordinator
// confirms zero paid history, and nil (fail open) on any error, timeout,
// malformed/incomplete response, or missing Coordinator config.
func (s *Server) checkAccountHasPaidHistory(ctx context.Context, accountID string) *bool {
	if s == nil || s.client == nil || accountID == "" {
		return nil
	}
	baseURL := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	bearer := strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer())
	if baseURL == "" || bearer == "" {
		return nil
	}
	now := s.now()
	if cached, hit := s.getCachedPaidHistory(accountID, now); hit {
		return cached
	}
	cctx, cancel := context.WithTimeout(ctx, supportPaidHistoryTimeout)
	defer cancel()

	// 1. Check /internal/plans/me first (single read-only call with no write
	// side effects; authoritative when Coordinator emits has_paid_history).
	upReq, err := newInternalUpstreamRequest(cctx, http.MethodGet, baseURL+plansUpstreamPrefix+"me", plansUpstreamPrefix, nil)
	if err != nil {
		s.setCachedPaidHistory(accountID, nil, now)
		return nil
	}
	upReq.Header.Set("Authorization", "Bearer "+bearer)
	upReq.Header.Set(affiliateAccountHeader, accountID)
	resp, err := s.client.Do(upReq)
	if err != nil {
		s.setCachedPaidHistory(accountID, nil, now)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		s.setCachedPaidHistory(accountID, nil, now)
		return nil
	}
	plansPayload, err := io.ReadAll(io.LimitReader(resp.Body, supportPaidHistoryMaxBody+1))
	if err != nil || len(plansPayload) > supportPaidHistoryMaxBody {
		s.setCachedPaidHistory(accountID, nil, now)
		return nil
	}
	plansPaid, authoritative, err := parsePlansPaidHistory(plansPayload)
	if err != nil {
		s.setCachedPaidHistory(accountID, nil, now)
		return nil
	}
	if authoritative || plansPaid {
		s.setCachedPaidHistory(accountID, &plansPaid, now)
		return &plansPaid
	}

	// 2. Legacy rolling-deploy fallback: check /internal/prepaid/balance when
	// Coordinator did not emit has_paid_history.
	balPayload, err := s.fetchInternalPrepaidBalance(cctx, accountID)
	if err != nil {
		s.setCachedPaidHistory(accountID, nil, now)
		return nil
	}
	balPaid, err := parsePrepaidPaidHistory(balPayload)
	if err != nil {
		s.setCachedPaidHistory(accountID, nil, now)
		return nil
	}
	s.setCachedPaidHistory(accountID, &balPaid, now)
	return &balPaid
}

type supportDiagnosticsReader interface {
	SupportAccountDiagnostics(ctx context.Context, accountID string, now time.Time, recentLimit int) (storage.SupportAccountDiagnosticsData, error)
}

func classifySupportDiagnosticsError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "account_snapshot_timeout"
	case errors.Is(err, storage.ErrNotFound):
		return "account_not_found"
	default:
		return "account_snapshot_query_error"
	}
}

func (s *Server) buildSupportDiagnostics(ctx context.Context, t storage.SupportTicket, isOperator bool) *supportDiagnostics {
	if t.AccountID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, supportDiagnosticsTimeout)
	defer cancel()
	now := s.now()
	d := &supportDiagnostics{APIKeys: []supportDiagKey{}, RecentRequests: []supportDiagRequest{}}
	diagStore, ok := s.readStore().(supportDiagnosticsReader)
	if !ok {
		reason := "account_snapshot_query_error"
		slog.Warn("support diagnostics failed", "reason", reason, "error", "store does not support diagnostics snapshot")
		d.Error = reason
		return d
	}
	snap, err := diagStore.SupportAccountDiagnostics(ctx, t.AccountID, now, 10)
	if err != nil {
		reason := classifySupportDiagnosticsError(err)
		slog.Warn("support diagnostics failed", "reason", reason, "error", err)
		d.Error = reason
		return d
	}
	d.Available = true
	d.AccountStatus = snap.Account.Status
	d.QuotaClass = snap.Account.QuotaClass
	if !snap.Account.CreatedAt.IsZero() {
		c := snap.Account.CreatedAt
		d.AccountCreated = &c
	}
	d.TokensToday = snap.TokensToday
	d.Tokens24h = snap.Tokens24h
	d.ActiveReserved = snap.ActiveReservedTokens
	for _, k := range snap.APIKeys {
		if k.Status == "active" {
			d.ActiveKeyCount++
		}
		prefix := ""
		if isOperator {
			prefix = k.KeyHashPrefix
		}
		d.APIKeys = append(d.APIKeys, supportDiagKey{Prefix: prefix, Status: k.Status, Created: k.CreatedAt.UTC().Format(time.RFC3339)})
	}
	for i, ev := range snap.RecentRequests {
		if i >= 10 {
			break
		}
		d.RecentRequests = append(d.RecentRequests, supportDiagRequest{RequestID: ev.RequestID, Outcome: ev.Outcome, TotalTokens: ev.TotalTokens, CreatedAt: ev.CreatedAt})
	}
	// Resolve local attached-request lookup before calling Coordinator so slow
	// upstream responses never starve local diagnostics.
	if t.AttachedRequestID != "" {
		sd, err := s.readStore().ExplorerSessionDetail(ctx, t.AccountID, t.AttachedRequestID)
		if err == nil && sd.UsageEvent != nil && sd.UsageEvent.AccountID == t.AccountID {
			ev := sd.UsageEvent
			d.AttachedRequest = &supportDiagAttachedRequest{
				RequestID: ev.RequestID, Outcome: ev.Outcome,
				PromptTokens: ev.PromptTokens, CompletionTokens: ev.CompletionTokens,
				TotalTokens: ev.TotalTokens, TokenSource: ev.TokenSource, CreatedAt: ev.CreatedAt,
			}
			d.AttachedFound = true
		}
	}
	d.HasPaidHistory = s.checkAccountHasPaidHistory(ctx, t.AccountID)
	return d
}

type supportAdminThread struct {
	Object      string                         `json:"object"`
	Ticket      storage.SupportTicket          `json:"ticket"`
	Messages    []storage.SupportTicketMessage `json:"messages"`
	Drafts      []storage.SupportTicketDraft   `json:"drafts"`
	Diagnostics *supportDiagnostics            `json:"diagnostics,omitempty"`
}

// supportAgentMayWork reports whether the agent token may act on t, and so
// whether it may see the account snapshot for it. Tickets a human owns or
// that are closed are out of the agent's scope.
func supportAgentMayWork(t storage.SupportTicket) bool {
	return t.HandlerMode != "human_only" && t.Status != "escalated" && t.Status != "closed"
}

// supportTicketForAgent drops contact details and the account id from
// ticket metadata returned to the agent token, so its views cannot be
// grouped by account.
func supportTicketForAgent(t storage.SupportTicket) storage.SupportTicket {
	t.VisitorEmail = ""
	t.AccountID = ""
	return t
}

// supportAdminDraftPath splits "<ticket_id>/drafts/<draft_id>/<approve|discard>".
func supportAdminDraftPath(rest string) (ticketID, draftID, decision string, ok bool) {
	parts := strings.Split(rest, "/")
	if len(parts) != 4 || parts[1] != "drafts" || parts[0] == "" || parts[2] == "" ||
		!safeID(parts[0]) || !safeID(parts[2]) || (parts[3] != "approve" && parts[3] != "discard") {
		return "", "", "", false
	}
	return parts[0], parts[2], parts[3], true
}

func (s *Server) handleAdminTicketItem(w http.ResponseWriter, r *http.Request) {
	role, ok := s.supportAdminAuthorized(w, r)
	if !ok {
		return
	}
	isOperator := role == supportRoleOperator
	if ticketID, draftID, decision, ok := supportAdminDraftPath(strings.TrimPrefix(r.URL.Path, "/admin/tickets/")); ok {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if role == supportRoleAgent {
			writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support agent token cannot approve or discard drafts")
			return
		}
		s.handleAdminDraftDecision(w, r, ticketID, draftID, decision == "approve", role)
		return
	}
	id, action, ok := supportTicketPath(r.URL.Path, "/admin/tickets/")
	if !ok || (action != "" && action != "reply") {
		writeError(w, http.StatusNotFound, "invalid_request_error", "ticket_not_found", "Ticket not found")
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		t, msgs, err := s.readStore().AdminGetSupportTicket(r.Context(), id)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		if !isOperator && !supportAgentMayWork(t) {
			// Out of the agent/approver read scope (closed or owned by a human): state
			// only, no thread, notes, drafts or account snapshot.
			writeSupportJSON(w, http.StatusOK, supportAdminThread{Object: "admin.support.ticket", Ticket: supportTicketForAgent(t),
				Messages: []storage.SupportTicketMessage{}, Drafts: []storage.SupportTicketDraft{}})
			return
		}
		drafts, err := s.readStore().AdminListSupportDrafts(r.Context(), id)
		if err != nil {
			writeSupportStoreError(w, err)
			return
		}
		diag := s.buildSupportDiagnostics(r.Context(), t, isOperator)
		if !isOperator {
			t = supportTicketForAgent(t)
		}
		writeSupportJSON(w, http.StatusOK, supportAdminThread{Object: "admin.support.ticket", Ticket: t, Messages: msgs, Drafts: drafts, Diagnostics: diag})
	case action == "" && r.Method == http.MethodPatch:
		s.handleAdminTicketPatch(w, r, id, role)
	case action == "reply" && r.Method == http.MethodPost:
		s.handleAdminTicketReply(w, r, id, role)
	default:
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *Server) handleAdminTicketPatch(w http.ResponseWriter, r *http.Request, id string, role supportAdminRole) {
	isOperator := role == supportRoleOperator
	isAgent := role == supportRoleAgent
	var req struct {
		Status       string `json:"status"`
		Priority     string `json:"priority"`
		HandlerMode  string `json:"handler_mode"`
		Category     string `json:"category"`
		InternalNote string `json:"internal_note"`
		NoteLabel    string `json:"note_label"`
	}
	if !decodeSupportBody(w, r, &req) {
		return
	}
	if (req.Status != "" && !supportStatuses[req.Status]) ||
		(req.Priority != "" && !supportPriorities[req.Priority]) ||
		(req.HandlerMode != "" && !supportHandlerModes[req.HandlerMode]) ||
		(req.Category != "" && !supportCategories[req.Category]) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_patch", "patch field is invalid")
		return
	}
	if isAgent && req.HandlerMode != "" && req.HandlerMode != "human_only" {
		writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support agent token cannot clear human takeover")
		return
	}
	if isAgent && req.Status == "closed" {
		writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support agent token cannot close tickets")
		return
	}
	now := s.now()
	params := storage.SupportAdminPatchParams{
		TicketID: id, Status: req.Status, Priority: req.Priority, HandlerMode: req.HandlerMode, Category: req.Category,
		RequireOperatorForReopen: !isOperator, ApproverToken: role == supportRoleApprover, Now: now,
	}
	if strings.TrimSpace(req.InternalNote) != "" {
		body, _, code := cleanSupportText(req.InternalNote, supportNoteBodyMaxBytes)
		if code != "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", code, "internal_note must be at most 16 KB")
			return
		}
		label := supportAgentLabelDefault
		if !isAgent {
			label = cleanSupportLabel(req.NoteLabel, supportOperatorLabelDefault)
		}
		params.InternalNote = &storage.SupportTicketMessage{MessageID: mustID("tmsg"), SenderRole: string(role), SenderLabel: label, Body: body, CreatedAt: now}
	}
	if params.Status == "" && params.Priority == "" && params.HandlerMode == "" && params.Category == "" && params.InternalNote == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "empty_patch", "nothing to update")
		return
	}
	t, note, err := s.store.AdminPatchSupportTicket(r.Context(), params)
	if err != nil {
		writeSupportStoreError(w, err)
		return
	}
	if !isOperator {
		t = supportTicketForAgent(t)
	}
	writeSupportJSON(w, http.StatusOK, map[string]any{"object": "admin.support.ticket", "ticket": t, "internal_note": note})
}

func (s *Server) handleAdminTicketReply(w http.ResponseWriter, r *http.Request, id string, role supportAdminRole) {
	isOperator := role == supportRoleOperator
	isAgent := role == supportRoleAgent
	var req struct {
		SenderRole     string `json:"sender_role"`
		SenderLabel    string `json:"sender_label"`
		Message        string `json:"message"`
		NextStatus     string `json:"next_status"`
		SetHandlerMode string `json:"set_handler_mode"`
		NotifyEmail    bool   `json:"notify_email"`
	}
	if !decodeSupportBody(w, r, &req) {
		return
	}
	if req.SenderRole != "agent" && req.SenderRole != "approver" && req.SenderRole != "operator" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_sender_role", "sender_role must be agent, approver, or operator")
		return
	}
	if isAgent && req.SenderRole != "agent" {
		writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support agent token cannot reply as operator or approver")
		return
	}
	if role == supportRoleApprover && req.SenderRole == "operator" {
		writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support approver token cannot reply as operator")
		return
	}
	if isAgent && req.SetHandlerMode != "" && req.SetHandlerMode != "human_only" {
		writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support agent token cannot clear human takeover")
		return
	}
	if isAgent && req.NextStatus == "closed" {
		writeError(w, http.StatusForbidden, "permission_error", "agent_operator_role_forbidden", "Support agent token cannot close tickets")
		return
	}
	if (req.NextStatus != "" && !supportStatuses[req.NextStatus]) || (req.SetHandlerMode != "" && !supportHandlerModes[req.SetHandlerMode]) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_reply", "next_status or set_handler_mode is invalid")
		return
	}
	body, _, code := cleanSupportText(req.Message, supportTicketBodyMaxBytes)
	if code != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, "message is required and must be at most 8 KB")
		return
	}
	label := supportAgentLabelDefault
	if req.SenderRole != "agent" {
		label = cleanSupportLabel(req.SenderLabel, supportOperatorLabelDefault)
	}
	now := s.now()
	res, err := s.store.AdminReplySupportTicket(r.Context(), storage.SupportAdminReplyParams{
		TicketID: id, NextStatus: req.NextStatus, SetHandlerMode: req.SetHandlerMode, Now: now,
		AgentToken: isAgent, RequireOperatorForReopen: !isOperator, DraftID: mustID("tdft"),
		Message: storage.SupportTicketMessage{MessageID: mustID("tmsg"), SenderRole: req.SenderRole, SenderLabel: label, Body: body, CreatedAt: now},
	})
	if err != nil {
		writeSupportStoreError(w, err)
		return
	}
	hookTicket := res.Ticket
	if !isOperator {
		res.Ticket = supportTicketForAgent(res.Ticket)
	}
	if res.Draft != nil {
		// agent_copilot: held for operator/approver approval, nothing sent to the customer.
		s.supportDrafts.created.Add(1)
		slog.Info("support draft pending operator approval", "ticket_id", res.Ticket.TicketID, "draft_id", res.Draft.DraftID, "role", string(role))
		s.supportWebhook().enqueue(supportEventFor("ticket.draft_pending", hookTicket, "", now))
		writeSupportJSON(w, http.StatusAccepted, map[string]any{"object": "admin.support.draft", "ticket": res.Ticket, "draft": res.Draft, "email_queued": false})
		return
	}
	emailQueued := false
	if req.NotifyEmail && ((role == supportRoleOperator && res.Message.SenderRole == "operator") || (role == supportRoleApprover && res.Message.SenderRole == "approver")) {
		emailQueued = s.sendSupportReplyEmail(r.Context(), hookTicket, *res.Message)
	}
	writeSupportJSON(w, http.StatusCreated, map[string]any{"object": "admin.support.message", "ticket": res.Ticket, "message": res.Message, "email_queued": emailQueued})
}

// handleAdminDraftDecision lets an operator or approver approve (optionally
// edited) or discard an agent draft held on an agent_copilot ticket.
func (s *Server) handleAdminDraftDecision(w http.ResponseWriter, r *http.Request, ticketID, draftID string, approve bool, role supportAdminRole) {
	var req struct {
		Message     string `json:"message"`
		NextStatus  string `json:"next_status"`
		NotifyEmail bool   `json:"notify_email"`
	}
	if r.ContentLength != 0 || r.Header.Get("Content-Type") != "" {
		if !decodeSupportBody(w, r, &req) {
			return
		}
	}
	if !approve && (req.Message != "" || req.NextStatus != "" || req.NotifyEmail) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_draft_decision", "discard takes no fields")
		return
	}
	switch req.NextStatus {
	case "", "open", "waiting_on_user", "resolved", "escalated":
	default:
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_draft_decision", "next_status must be open, waiting_on_user, resolved or escalated")
		return
	}
	edited := ""
	if strings.TrimSpace(req.Message) != "" {
		var code string
		edited, _, code = cleanSupportText(req.Message, supportTicketBodyMaxBytes)
		if code != "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", code, "message must be at most 8 KB")
			return
		}
	}
	now := s.now()
	t, draft, msg, err := s.store.AdminDecideSupportDraft(r.Context(), storage.SupportDraftDecisionParams{
		TicketID: ticketID, DraftID: draftID, Approve: approve, EditedBody: edited, NextStatus: req.NextStatus,
		MessageID: mustID("tmsg"), Now: now,
	})
	if err != nil {
		writeSupportStoreError(w, err)
		return
	}
	decisionName := "discard"
	if approve {
		decisionName = "approve"
		s.supportDrafts.approved.Add(1)
	} else {
		s.supportDrafts.discarded.Add(1)
	}
	slog.Info("support draft decided", "ticket_id", ticketID, "draft_id", draftID, "decision", decisionName, "role", string(role))
	emailQueued := false
	if msg != nil && req.NotifyEmail {
		// An operator or approver read and approved this text, so it may be emailed.
		emailQueued = s.sendSupportReplyEmailApproved(r.Context(), t, *msg)
	}
	if role != supportRoleOperator {
		t = supportTicketForAgent(t)
	}
	writeSupportJSON(w, http.StatusOK, map[string]any{"object": "admin.support.draft", "ticket": t, "draft": draft, "message": msg, "email_queued": emailQueued})
}

func (s *Server) resolveSupportRecipientEmail(ctx context.Context, t storage.SupportTicket, msg storage.SupportTicketMessage, operatorApproved bool) string {
	// Only human operators or approvers may trigger outbound reply emails:
	// their own replies, or agent drafts they approved.
	if msg.SenderRole != "operator" && msg.SenderRole != "approver" && !operatorApproved {
		return ""
	}
	if t.AccountID != "" {
		if idStore, ok := s.readStore().(identityByProviderStore); ok {
			for _, provider := range supportEmailProviders {
				identity, err := idStore.LookupAccountIdentityByProvider(ctx, t.AccountID, provider)
				if err == nil && auth.DeliverableEmail(identity.Email) {
					return identity.Email
				}
			}
		}
		// Never fall back to unverified visitor_email on an account-bound ticket.
		return ""
	}
	return t.VisitorEmail
}

// sendSupportReplyEmail resolves the recipient synchronously via readStore and
// dispatches through a bounded, drainable goroutine pool.
func (s *Server) sendSupportReplyEmail(ctx context.Context, t storage.SupportTicket, msg storage.SupportTicketMessage) bool {
	return s.sendSupportReplyEmailVetted(ctx, t, msg, false)
}

// sendSupportReplyEmailApproved emails an agent message an operator approved.
func (s *Server) sendSupportReplyEmailApproved(ctx context.Context, t storage.SupportTicket, msg storage.SupportTicketMessage) bool {
	return s.sendSupportReplyEmailVetted(ctx, t, msg, true)
}

func (s *Server) sendSupportReplyEmailVetted(ctx context.Context, t storage.SupportTicket, msg storage.SupportTicketMessage, operatorApproved bool) bool {
	cfg := s.cfg.Notifications
	if !cfg.Enabled || (cfg.APIKey == "" && !cfg.DryRun) {
		return false
	}
	if !t.LastUserActivity.IsZero() && s.now().Sub(t.LastUserActivity) < supportEmailIdleBeforeSend {
		return false
	}
	to := s.resolveSupportRecipientEmail(ctx, t, msg, operatorApproved)
	if to == "" {
		return false
	}
	emailMsg := s.supportReplyMessage(to, t, msg)
	select {
	case s.supportEmailSem <- struct{}{}:
	default:
		slog.Warn("support email queue saturated; skipped", "ticket_id", t.TicketID)
		return false
	}
	s.supportEmailWG.Add(1)
	go func() {
		defer s.supportEmailWG.Done()
		defer func() { <-s.supportEmailSem }()
		sendCtx, cancel := context.WithTimeout(context.Background(), supportEmailTimeout)
		defer cancel()
		sender := notifications.ResendClient{APIURL: cfg.APIURL, APIKey: cfg.APIKey, From: cfg.From, ReplyTo: cfg.ReplyTo, DryRun: cfg.DryRun}
		if _, err := sender.Send(sendCtx, emailMsg); err != nil {
			slog.Warn("support reply email failed", "ticket_id", t.TicketID, "error", err)
		}
	}()
	return true
}

func (s *Server) supportReplyMessage(to string, t storage.SupportTicket, msg storage.SupportTicketMessage) notifications.Message {
	link := ""
	subject := "Re: " + t.Subject
	if t.AccountID != "" && s.cfg.Support.ConsoleBaseURL != "" {
		link = strings.TrimRight(s.cfg.Support.ConsoleBaseURL, "/") + "/#ticket=" + t.TicketID
	} else {
		// Fixed subject for anonymous unverified web_chat threads prevents phishing subjects.
		subject = "Re: Your Malibu support chat"
	}
	text := fmt.Sprintf("%s replied to your Malibu support request:\n\n%s\n\n", msg.SenderLabel, msg.Body)
	htmlBody := fmt.Sprintf("<p>%s replied to your Malibu support request:</p><blockquote style=\"white-space:pre-wrap\">%s</blockquote>",
		html.EscapeString(msg.SenderLabel), html.EscapeString(msg.Body))
	if link != "" {
		text += "View and reply: " + link + "\n"
		htmlBody += fmt.Sprintf("<p><a href=\"%s\">View and reply in Console</a></p>", html.EscapeString(link))
	} else {
		text += "Reply from the chat on malibu.tech to continue.\n"
		htmlBody += "<p>Reply from the chat on malibu.tech to continue.</p>"
	}
	return notifications.Message{
		To: to, Subject: subject, Text: text, HTML: htmlBody,
		IdempotencyKey: "ticket-reply:" + msg.MessageID, Transactional: true,
	}
}
