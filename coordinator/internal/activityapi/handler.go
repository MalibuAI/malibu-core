// Package activityapi serves the coordinator half of the SPEC-006 §5.5.2
// request inspector (malibu-core#156): GET /internal/activity/requests, the
// gateway's read of one authenticated account's request metadata.
//
// Scope: fleet requests, the ones that write a request_log row. Gateway-routed
// (router-backend, TEE) and media requests are not listed yet.
//
// ZDR: the response carries metadata only. No prompt, completion, header,
// tool-call, buyer IP, provider id, pool id or raw error text is read or
// returned; failure_reason is an allowlisted buyer-visible error code.
package activityapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

const (
	// Prefix is the internal coordinator mount.
	Prefix = "/internal/activity/"
	// AccountIDHeader carries the gateway-authenticated account. The gateway
	// sets it from the caller's validated key, never from client input.
	AccountIDHeader = "X-MacProvider-Activity-Account-ID"
	// MaxWindow is the oldest request a read may reach, further bounded by
	// the request_log retention (Config.Retention).
	MaxWindow = 30 * 24 * time.Hour
	// readTimeout bounds one read, both queries included.
	readTimeout = 3 * time.Second
	// FailureRequestFailed stands for a failure whose code is not a
	// registered buyer-visible error code.
	FailureRequestFailed = "request_failed"
	// MaxConcurrentReads bounds inspector reads in flight across all
	// accounts, so they never hold every connection of the shared read pool;
	// a read past it is refused at once with 503. One account has at most
	// one read in flight, so it cannot take every slot.
	MaxConcurrentReads = 2
)

var (
	accountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	keyIDPattern     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	modelPattern     = regexp.MustCompile(`^[A-Za-z0-9_.:/@+-]{1,128}$`)
)

// Config wires the handler.
type Config struct {
	GatewayServiceToken string
	// DB is the read handle on the coordinator database (request_log and the
	// billing tables share it). A read-only handle keeps inspector reads off
	// the request-log writer connection.
	DB requestlog.ActivityQueryer
	// IsBuyerVisibleErrorCode reports a code the buyer API already emits; any
	// other recorded code is reported as FailureRequestFailed.
	IsBuyerVisibleErrorCode func(string) bool
	// Retention is how long request_log keeps an account's requests
	// (storage.request_log_retention_days); a read never starts earlier.
	Retention time.Duration
	Logger    zerolog.Logger
	Now       func() time.Time
}

// Handler serves Prefix.
type Handler struct {
	cfg   Config
	aead  cipher.AEAD
	slots chan struct{}

	mu       sync.Mutex
	inFlight map[string]struct{}
}

// New returns the handler, or nil when it cannot serve (no gateway token or
// no database), so the caller leaves the route unmounted.
func New(cfg Config) *Handler {
	if cfg.GatewayServiceToken == "" || cfg.DB == nil {
		return nil
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.IsBuyerVisibleErrorCode == nil {
		cfg.IsBuyerVisibleErrorCode = func(string) bool { return false }
	}
	aead, err := cursorAEAD(cfg.GatewayServiceToken)
	if err != nil {
		return nil
	}
	return &Handler{cfg: cfg, aead: aead, slots: make(chan struct{}, MaxConcurrentReads), inFlight: map[string]struct{}{}}
}

// cursorAEAD seals cursors with a key derived from the gateway service token.
// A cursor names a request_log row id, a global counter; sealed and bound to
// the account, it tells a buyer nothing and works for no other account.
// Rotating the token invalidates outstanding cursors (400 invalid_cursor).
func cursorAEAD(token string) (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("malibu activity cursor v1"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func cursorAAD(account string) []byte { return []byte("activity-cursor|" + account) }

// cursorPlainLen is a cursor's sealed content: the position (a request_log
// row id) and the walk's window start, so every page of one walk reads the
// same window as its first page.
const cursorPlainLen = 16

// cursorMaxAge bounds how old a walk's window start may be: past MaxWindow
// plus a day, a cursor is stale.
const cursorMaxAge = MaxWindow + 24*time.Hour

func (h *Handler) sealCursor(account string, c requestlog.ActivityCursor, since time.Time) (string, error) {
	nonce := make([]byte, h.aead.NonceSize(), h.aead.NonceSize()+cursorPlainLen+h.aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	var plain [cursorPlainLen]byte
	binary.BigEndian.PutUint64(plain[:8], uint64(c.ID))
	binary.BigEndian.PutUint64(plain[8:], uint64(since.UnixNano()))
	return base64.RawURLEncoding.EncodeToString(h.aead.Seal(nonce, nonce, plain[:], cursorAAD(account))), nil
}

// acquire takes the account's single read and one global slot, without
// waiting.
func (h *Handler) acquire(account string) (func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, busy := h.inFlight[account]; busy {
		return nil, false
	}
	select {
	case h.slots <- struct{}{}:
	default:
		return nil, false
	}
	h.inFlight[account] = struct{}{}
	return func() {
		h.mu.Lock()
		delete(h.inFlight, account)
		h.mu.Unlock()
		<-h.slots
	}, true
}

var errInvalidCursor = errors.New("activityapi: invalid cursor")

func (h *Handler) openCursor(account, raw string, now time.Time) (requestlog.ActivityCursor, time.Time, error) {
	if len(raw) > 128 {
		return requestlog.ActivityCursor{}, time.Time{}, errInvalidCursor
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(b) != h.aead.NonceSize()+cursorPlainLen+h.aead.Overhead() {
		return requestlog.ActivityCursor{}, time.Time{}, errInvalidCursor
	}
	plain, err := h.aead.Open(nil, b[:h.aead.NonceSize()], b[h.aead.NonceSize():], cursorAAD(account))
	if err != nil {
		return requestlog.ActivityCursor{}, time.Time{}, errInvalidCursor
	}
	id := binary.BigEndian.Uint64(plain[:8])
	nanos := binary.BigEndian.Uint64(plain[8:])
	if id == 0 || id > math.MaxInt64 || nanos == 0 || nanos > math.MaxInt64 {
		return requestlog.ActivityCursor{}, time.Time{}, errInvalidCursor
	}
	since := time.Unix(0, int64(nanos)).UTC()
	if since.After(now) || since.Before(now.Add(-cursorMaxAge)) {
		return requestlog.ActivityCursor{}, time.Time{}, errInvalidCursor
	}
	return requestlog.ActivityCursor{ID: int64(id)}, since, nil
}

// Request is one request's metadata on the internal wire.
type Request struct {
	RequestID string `json:"request_id"`
	CreatedAt string `json:"created_at"`
	// Model is nil when the request recorded none (model_not_found and
	// pool-unavailable rows are written with a blank model) or recorded a
	// spelling outside the model alphabet (a malformed request's raw text).
	Model                 *string  `json:"model"`
	KeyID                 *string  `json:"key_id"`
	TTFTMs                *int64   `json:"ttft_ms"`
	TotalLatencyMs        int64    `json:"total_latency_ms"`
	DecodeTokPerS         *float64 `json:"decode_tok_per_s"`
	PromptTokens          *int64   `json:"prompt_tokens"`
	CachedPromptTokens    *int64   `json:"cached_prompt_tokens"`
	CompletionTokens      *int64   `json:"completion_tokens"`
	CostUSDMicros         *int64   `json:"cost_usd_micros"`
	CacheSavingsUSDMicros *int64   `json:"cache_savings_usd_micros"`
	Status                string   `json:"status"`
	HTTPStatus            int      `json:"http_status"`
	FailureReason         *string  `json:"failure_reason"`
}

// Page is the internal response body.
type Page struct {
	// WindowStart is where the read actually started: the asked-for since,
	// moved forward to the retention and MaxWindow bounds.
	WindowStart string    `json:"window_start"`
	Data        []Request `json:"data"`
	NextCursor  *string   `json:"next_cursor"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if auth.GatewayInternalBearerMatches(r.Header, h.cfg.GatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Unauthorized")
		return
	}
	if strings.TrimPrefix(r.URL.Path, Prefix) != "requests" {
		writeError(w, http.StatusNotFound, "not_found", "Not found")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	accounts := r.Header.Values(AccountIDHeader)
	if len(accounts) != 1 || !accountIDPattern.MatchString(accounts[0]) {
		writeError(w, http.StatusBadRequest, "invalid_account", "Invalid account")
		return
	}
	account, err := requestlog.NewAuthenticatedAccount(accounts[0])
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_account", "Invalid account")
		return
	}
	q, model, ok := h.parseQuery(w, r, account.ID())
	if !ok {
		return
	}
	release, ok := h.acquire(account.ID())
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "activity_unavailable", "Activity is unavailable; retry shortly")
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	page, err := h.read(ctx, account, q, model)
	if err != nil {
		h.cfg.Logger.Warn().Err(err).Msg("activity read failed")
		writeError(w, http.StatusServiceUnavailable, "activity_unavailable", "Activity is unavailable; retry shortly")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(page)
}

func (h *Handler) parseQuery(w http.ResponseWriter, r *http.Request, account string) (requestlog.ActivityQuery, string, bool) {
	v := r.URL.Query()
	for name, values := range v {
		switch name {
		case "since", "limit", "cursor", "key_id", "model", "status":
		default:
			writeError(w, http.StatusBadRequest, "invalid_parameter", "Unknown parameter "+strconv.Quote(name))
			return requestlog.ActivityQuery{}, "", false
		}
		if len(values) != 1 {
			writeError(w, http.StatusBadRequest, "invalid_parameter", "Parameter "+strconv.Quote(name)+" given more than once")
			return requestlog.ActivityQuery{}, "", false
		}
	}
	now := h.cfg.Now().UTC()
	since, err := time.Parse(time.RFC3339, v.Get("since"))
	if err != nil || since.After(now) {
		writeError(w, http.StatusBadRequest, "invalid_since", "since must be an RFC3339 time in the past")
		return requestlog.ActivityQuery{}, "", false
	}
	window := MaxWindow
	if h.cfg.Retention > 0 && h.cfg.Retention < window {
		window = h.cfg.Retention
	}
	if oldest := now.Add(-window); since.Before(oldest) {
		since = oldest
	}
	limit, err := strconv.Atoi(v.Get("limit"))
	if err != nil || limit < 1 || limit > requestlog.ActivityMaxLimit {
		writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be 1 to 100")
		return requestlog.ActivityQuery{}, "", false
	}
	q := requestlog.ActivityQuery{Since: since, Limit: limit}
	if c := v.Get("cursor"); c != "" {
		cur, walkSince, err := h.openCursor(account, c, now)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "Invalid cursor")
			return requestlog.ActivityQuery{}, "", false
		}
		// A walk keeps its first page's window: a later page never drops
		// rows because the window's lower bound moved meanwhile.
		q.Cursor = &cur
		q.Since = walkSince
	}
	if k := v.Get("key_id"); k != "" {
		if !keyIDPattern.MatchString(k) {
			writeError(w, http.StatusBadRequest, "invalid_key_id", "Invalid key_id")
			return requestlog.ActivityQuery{}, "", false
		}
		q.KeyID = k
	}
	model := v.Get("model")
	if model != "" && !modelPattern.MatchString(model) {
		writeError(w, http.StatusBadRequest, "invalid_model", "Invalid model")
		return requestlog.ActivityQuery{}, "", false
	}
	switch s := requestlog.ActivityStatus(v.Get("status")); s {
	case "", requestlog.ActivityStatusAll, requestlog.ActivityStatusOK, requestlog.ActivityStatusError:
		q.Status = s
	default:
		writeError(w, http.StatusBadRequest, "invalid_status", "status must be all, ok, or error")
		return requestlog.ActivityQuery{}, "", false
	}
	return q, model, true
}

func (h *Handler) read(ctx context.Context, account requestlog.AuthenticatedAccount, q requestlog.ActivityQuery, model string) (Page, error) {
	if model != "" {
		models, err := matchingModels(ctx, h.cfg.DB, account, q.Since, model)
		if err != nil {
			return Page{}, err
		}
		q.Models = models
	}
	rows, err := requestlog.ListActivity(ctx, h.cfg.DB, account, q)
	if err != nil {
		return Page{}, err
	}
	ids := make([]string, 0, len(rows.Rows))
	for _, row := range rows.Rows {
		ids = append(ids, row.RequestID)
	}
	charges, err := billing.ActivityCharges(ctx, h.cfg.DB, account.ID(), ids)
	if err != nil {
		return Page{}, err
	}
	out := Page{WindowStart: q.Since.UTC().Format(time.RFC3339), Data: make([]Request, 0, len(rows.Rows))}
	for _, row := range rows.Rows {
		out.Data = append(out.Data, h.request(row, charges[row.RequestID]))
	}
	if rows.Next != nil {
		next, err := h.sealCursor(account.ID(), *rows.Next, q.Since)
		if err != nil {
			return Page{}, err
		}
		out.NextCursor = &next
	}
	return out, nil
}

// matchingModels resolves a model filter to the request_log spellings of the
// account's window that name the same model under the canonical model
// equivalence (billing.NormalizeModelKey, which also maps public IDs).
func matchingModels(ctx context.Context, db requestlog.ActivityQueryer, account requestlog.AuthenticatedAccount, since time.Time, model string) ([]string, error) {
	want := billing.NormalizeModelKey(model)
	seen, err := requestlog.ActivityModels(ctx, db, account, since)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, m := range seen {
		if m == model || billing.NormalizeModelKey(m) == want {
			out = append(out, m)
		}
	}
	if len(out) > requestlog.ActivityMaxModels {
		// Never answer with a silently partial filter.
		return nil, fmt.Errorf("%w: %d spellings", requestlog.ErrActivityModelsTruncated, len(out))
	}
	return out, nil
}

func (h *Handler) request(row requestlog.ActivityRow, charge billing.ActivityCharge) Request {
	out := Request{
		RequestID:             row.RequestID,
		CreatedAt:             createdAt(row.TSUtc),
		TotalLatencyMs:        nonNegativeMs(row.LatencyMs),
		PromptTokens:          row.PromptTokens,
		CachedPromptTokens:    row.CachedPromptTokens,
		CompletionTokens:      row.CompletionTokens,
		CostUSDMicros:         charge.CostCredits,
		CacheSavingsUSDMicros: charge.CacheSavingsCredits,
		Status:                "ok",
		HTTPStatus:            row.Status,
	}
	if modelPattern.MatchString(row.Model) {
		m := row.Model
		out.Model = &m
	}
	if row.KeyID != "" {
		k := row.KeyID
		out.KeyID = &k
	}
	if row.TTFTMs != nil {
		v := nonNegativeMs(*row.TTFTMs)
		out.TTFTMs = &v
	}
	out.DecodeTokPerS = decodeRate(row.CompletionTokens, row.DecodeMs)
	if row.Failed {
		out.Status = "error"
		reason := FailureRequestFailed
		if row.ErrorCode != "" && h.cfg.IsBuyerVisibleErrorCode(row.ErrorCode) {
			reason = row.ErrorCode
		}
		out.FailureReason = &reason
	}
	return out
}

// decodeRate is completion tokens per second of decode time, rounded to
// 0.01, or nil when either is unknown or zero.
func decodeRate(completion *int64, decodeMs *float64) *float64 {
	if completion == nil || decodeMs == nil || *completion <= 0 || *decodeMs <= 0 {
		return nil
	}
	rate := math.Round(float64(*completion)/(*decodeMs/1000)*100) / 100
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate > maxDecodeRate {
		return nil
	}
	return &rate
}

// maxDecodeRate drops a physically impossible decode rate (a corrupt or
// near-zero decode time) instead of reporting it.
const maxDecodeRate = 1e7

// maxReportedMs caps a duration at about 31 years: past it, and for NaN, a
// float-to-int conversion is implementation-defined.
const maxReportedMs = 1e12

func nonNegativeMs(v float64) int64 {
	if !(v > 0) {
		return 0
	}
	if v > maxReportedMs {
		v = maxReportedMs
	}
	return int64(math.Round(v))
}

func createdAt(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return t.UTC().Format(time.RFC3339)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}
