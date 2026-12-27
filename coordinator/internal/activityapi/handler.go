// Package activityapi serves the coordinator half of the SPEC-006 §5.5.2
// request inspector (malibu-core#156): GET /internal/activity/requests, the
// gateway's read of one authenticated account's request metadata.
//
// Scope: every buyer request (malibu-core#169): fleet requests (request_log
// rows), router-backend requests including TEE (routed_billing_charges line
// items), and image and video jobs (media_billing_charges line items). The
// three lanes page under one sealed cursor that holds a position in each.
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
	"database/sql"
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
// A cursor names row ids of global counters; sealed and bound to the
// account, it tells a buyer nothing and works for no other account.
// Rotating the token invalidates outstanding cursors (400 invalid_cursor).
func cursorAEAD(token string) (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("malibu activity cursor v2"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func cursorAAD(account string) []byte { return []byte("activity-cursor-v2|" + account) }

// cursor is a walk's position: per lane, the exclusive upper bound of the
// rows still to read (laneDone when the lane has none left); the walk's
// snapshot, fixed by its first page (one past the highest fleet row id and
// routed charge id then), so a row written mid-walk neither joins the walk
// nor hides a row of it; and the walk's window start, so every page of one
// walk reads the same window as its first page.
type cursor struct {
	pos          [laneCount]int64
	fleetCeiling int64
	routedCeil   int64
	since        time.Time
}

// laneDone is the position of a lane with no rows left: every row id is at
// least 1, so "id < 1" matches none.
const laneDone = 1

const (
	laneFleet = iota
	laneRouted
	laneMedia
	laneCount
)

// cursorPlainLen is a cursor's sealed content: one position per lane, the
// two snapshot ceilings and the window start.
const cursorPlainLen = 8*laneCount + 3*8

// cursorMaxAge bounds how old a walk's window start may be: past MaxWindow
// plus a day, a cursor is stale.
const cursorMaxAge = MaxWindow + 24*time.Hour

func (h *Handler) sealCursor(account string, c cursor) (string, error) {
	nonce := make([]byte, h.aead.NonceSize(), h.aead.NonceSize()+cursorPlainLen+h.aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	var plain [cursorPlainLen]byte
	for i, p := range c.pos {
		binary.BigEndian.PutUint64(plain[8*i:], uint64(p))
	}
	binary.BigEndian.PutUint64(plain[8*laneCount:], uint64(c.fleetCeiling))
	binary.BigEndian.PutUint64(plain[8*laneCount+8:], uint64(c.routedCeil))
	binary.BigEndian.PutUint64(plain[8*laneCount+16:], uint64(c.since.UnixNano()))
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

func (h *Handler) openCursor(account, raw string, now time.Time) (cursor, error) {
	if len(raw) > 128 {
		return cursor{}, errInvalidCursor
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(b) != h.aead.NonceSize()+cursorPlainLen+h.aead.Overhead() {
		return cursor{}, errInvalidCursor
	}
	plain, err := h.aead.Open(nil, b[:h.aead.NonceSize()], b[h.aead.NonceSize():], cursorAAD(account))
	if err != nil {
		return cursor{}, errInvalidCursor
	}
	var c cursor
	open := false
	for i := range c.pos {
		p := binary.BigEndian.Uint64(plain[8*i:])
		if p == 0 || p > math.MaxInt64 {
			return cursor{}, errInvalidCursor
		}
		c.pos[i] = int64(p)
		open = open || p != laneDone
	}
	fleetCeil := binary.BigEndian.Uint64(plain[8*laneCount:])
	routedCeil := binary.BigEndian.Uint64(plain[8*laneCount+8:])
	nanos := binary.BigEndian.Uint64(plain[8*laneCount+16:])
	if !open || nanos == 0 || nanos > math.MaxInt64 ||
		fleetCeil == 0 || fleetCeil > math.MaxInt64 || routedCeil == 0 || routedCeil > math.MaxInt64 ||
		uint64(c.pos[laneFleet]) > fleetCeil || uint64(c.pos[laneRouted]) > routedCeil {
		return cursor{}, errInvalidCursor
	}
	c.fleetCeiling, c.routedCeil = int64(fleetCeil), int64(routedCeil)
	c.since = time.Unix(0, int64(nanos)).UTC()
	if c.since.After(now) || c.since.Before(now.Add(-cursorMaxAge)) {
		return cursor{}, errInvalidCursor
	}
	return c, nil
}

// Request is one request's metadata on the internal wire.
type Request struct {
	RequestID string `json:"request_id"`
	CreatedAt string `json:"created_at"`
	// Kind is "text" for chat requests (fleet and routed), else the
	// media kind: "image", "video", "speech", "transcription" or "realtime".
	Kind string `json:"kind"`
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
	// HTTPStatus is nil for routed and media requests, whose line items
	// record no response status.
	HTTPStatus    *int    `json:"http_status"`
	FailureReason *string `json:"failure_reason"`
	// BillingMode is "payg_overflow" for a routed request an Unlimited
	// subscriber's busy slots or slow lane overflowed onto PAYG credits;
	// omitted otherwise.
	BillingMode string `json:"billing_mode,omitempty"`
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
	q, walk, model, ok := h.parseQuery(w, r, account.ID())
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
	page, err := h.read(ctx, account, q, walk, model)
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

func (h *Handler) parseQuery(w http.ResponseWriter, r *http.Request, account string) (requestlog.ActivityQuery, *cursor, string, bool) {
	v := r.URL.Query()
	for name, values := range v {
		switch name {
		case "since", "limit", "cursor", "key_id", "model", "status":
		default:
			writeError(w, http.StatusBadRequest, "invalid_parameter", "Unknown parameter "+strconv.Quote(name))
			return requestlog.ActivityQuery{}, nil, "", false
		}
		if len(values) != 1 {
			writeError(w, http.StatusBadRequest, "invalid_parameter", "Parameter "+strconv.Quote(name)+" given more than once")
			return requestlog.ActivityQuery{}, nil, "", false
		}
	}
	now := h.cfg.Now().UTC()
	since, err := time.Parse(time.RFC3339, v.Get("since"))
	if err != nil || since.After(now) {
		writeError(w, http.StatusBadRequest, "invalid_since", "since must be an RFC3339 time in the past")
		return requestlog.ActivityQuery{}, nil, "", false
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
		return requestlog.ActivityQuery{}, nil, "", false
	}
	q := requestlog.ActivityQuery{Since: since, Limit: limit}
	var walk *cursor
	if c := v.Get("cursor"); c != "" {
		cur, err := h.openCursor(account, c, now)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "Invalid cursor")
			return requestlog.ActivityQuery{}, nil, "", false
		}
		// A walk keeps its first page's window: a later page never drops
		// rows because the window's lower bound moved meanwhile.
		if cur.since.Before(now.Add(-window - 24*time.Hour)) {
			// Kept past the retention: a fresh read would not reach it.
			writeError(w, http.StatusBadRequest, "invalid_cursor", "Invalid cursor")
			return requestlog.ActivityQuery{}, nil, "", false
		}
		walk = &cur
		q.Since = cur.since
	}
	if k := v.Get("key_id"); k != "" {
		if !keyIDPattern.MatchString(k) {
			writeError(w, http.StatusBadRequest, "invalid_key_id", "Invalid key_id")
			return requestlog.ActivityQuery{}, nil, "", false
		}
		q.KeyID = k
	}
	model := v.Get("model")
	if model != "" && !modelPattern.MatchString(model) {
		writeError(w, http.StatusBadRequest, "invalid_model", "Invalid model")
		return requestlog.ActivityQuery{}, nil, "", false
	}
	switch s := requestlog.ActivityStatus(v.Get("status")); s {
	case "", requestlog.ActivityStatusAll, requestlog.ActivityStatusOK, requestlog.ActivityStatusError:
		q.Status = s
	default:
		writeError(w, http.StatusBadRequest, "invalid_status", "status must be all, ok, or error")
		return requestlog.ActivityQuery{}, nil, "", false
	}
	return q, walk, model, true
}

// laneItem is one row of a lane, in the lane's newest-first order.
type laneItem struct {
	id int64
	// ended is when the request was recorded (settled), the merge key: each
	// lane is read in recording order, so merging on it keeps one slow
	// request from holding back the rest of its lane.
	ended time.Time
	req   Request
	// hidden marks a fleet attempt that spilled over to the routed lane: it
	// is consumed but never shown (billing.SpilledRequestIDs).
	hidden bool
}

type lane struct {
	items []laneItem
	more  bool
	next  int // items[:next] are consumed
}

// fleetFetchRounds bounds the fleet reads a page makes past hidden
// spillover attempts; each read is twice the size of the last, up to
// requestlog.ActivityMaxLimit.
const fleetFetchRounds = 8

// snapshotDB is a handle that can open a read transaction.
type snapshotDB interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

func (h *Handler) read(ctx context.Context, account requestlog.AuthenticatedAccount, q requestlog.ActivityQuery, walk *cursor, model string) (Page, error) {
	// One read transaction: every lane, lookup and snapshot of the page
	// sees the same database state.
	var db requestlog.ActivityQueryer = h.cfg.DB
	if sdb, ok := h.cfg.DB.(snapshotDB); ok {
		tx, err := sdb.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return Page{}, err
		}
		defer func() { _ = tx.Rollback() }()
		db = tx
	}
	var c cursor
	if walk != nil {
		c = *walk
	} else {
		var err error
		if c.fleetCeiling, err = requestlog.ActivityCeiling(ctx, db); err != nil {
			return Page{}, err
		}
		var mediaCeil int64
		if c.routedCeil, mediaCeil, err = billing.ActivitySourceCeilings(ctx, db); err != nil {
			return Page{}, err
		}
		c.pos = [laneCount]int64{c.fleetCeiling, c.routedCeil, mediaCeil}
		c.since = q.Since
	}
	var fleetModels, sourceModels []string
	if model != "" {
		var err error
		if fleetModels, sourceModels, err = matchingModels(ctx, db, account, q.Since, model); err != nil {
			return Page{}, err
		}
	}
	var lanes [laneCount]lane
	var err error
	var spillModels []string
	if model != "" {
		spillModels = sourceModels
		if spillModels == nil {
			spillModels = []string{}
		}
	}
	if lanes[laneFleet], err = h.fleetLane(ctx, db, account, q, c, fleetModels, model != "", spillModels); err != nil {
		return Page{}, err
	}
	sq := billing.ActivitySourceQuery{Since: q.Since, Limit: q.Limit, KeyID: q.KeyID, Status: string(q.Status)}
	if model != "" {
		sq.Models = sourceModels
	}
	for _, l := range []struct {
		idx  int
		list func(context.Context, billing.ActivityQueryer, string, billing.ActivitySourceQuery) (billing.ActivitySourcePage, error)
	}{
		{laneRouted, billing.ListRoutedActivity},
		{laneMedia, billing.ListMediaActivity},
	} {
		if c.pos[l.idx] == laneDone {
			continue
		}
		lq := sq
		lq.Before = c.pos[l.idx]
		page, err := l.list(ctx, db, account.ID(), lq)
		if err != nil {
			return Page{}, err
		}
		lanes[l.idx].more = page.More
		for _, row := range page.Rows {
			lanes[l.idx].items = append(lanes[l.idx].items, laneItem{id: row.ChargeID, ended: parseTime(row.ChargedAt), req: h.sourceRequest(row)})
		}
	}

	out := Page{WindowStart: q.Since.UTC().Format(time.RFC3339), Data: make([]Request, 0, q.Limit)}
merge:
	for len(out.Data) < q.Limit {
		pick := -1
		for i := range lanes {
			l := &lanes[i]
			for l.next < len(l.items) && l.items[l.next].hidden {
				l.next++
			}
			if l.next == len(l.items) {
				if l.more {
					// The lane's next row is unread: picking from the other
					// lanes now could put a row ahead of it that a single
					// larger page would not. The page ends here.
					break merge
				}
				continue
			}
			// Latest recorded first; a tie goes to the lower lane index, so
			// the merge is deterministic for the same rows.
			if pick < 0 || l.items[l.next].ended.After(lanes[pick].items[lanes[pick].next].ended) {
				pick = i
			}
		}
		if pick < 0 {
			break
		}
		out.Data = append(out.Data, lanes[pick].items[lanes[pick].next].req)
		lanes[pick].next++
	}

	next := c
	open := false
	for i := range lanes {
		l := &lanes[i]
		switch {
		case l.next == len(l.items) && !l.more:
			next.pos[i] = laneDone
		case l.next > 0:
			next.pos[i] = l.items[l.next-1].id
		}
		open = open || next.pos[i] != laneDone
	}
	if open {
		sealed, err := h.sealCursor(account.ID(), next)
		if err != nil {
			return Page{}, err
		}
		out.NextCursor = &sealed
	}
	return out, nil
}

// fleetLane reads the fleet lane below the cursor's position: rows until it
// holds a page of visible ones (hidden spillover attempts do not count), the
// lane ends, or fleetFetchRounds reads were made.
func (h *Handler) fleetLane(ctx context.Context, db requestlog.ActivityQueryer, account requestlog.AuthenticatedAccount, q requestlog.ActivityQuery, c cursor, models []string, filtered bool, spillModels []string) (lane, error) {
	pos := c.pos[laneFleet]
	if pos == laneDone {
		return lane{}, nil
	}
	q.Ceiling = c.fleetCeiling
	if filtered {
		q.Models = models
	}
	var out lane
	visible, want := 0, q.Limit
	for round := 0; round < fleetFetchRounds; round++ {
		q.Cursor = &requestlog.ActivityCursor{ID: pos}
		if round > 0 {
			q.Limit = min(2*q.Limit, requestlog.ActivityMaxLimit)
		}
		rows, err := requestlog.ListActivity(ctx, db, account, q)
		if err != nil {
			return lane{}, err
		}
		ids := make([]string, 0, len(rows.Rows))
		for _, row := range rows.Rows {
			ids = append(ids, row.RequestID)
		}
		charges, err := billing.ActivityCharges(ctx, db, account.ID(), ids)
		if err != nil {
			return lane{}, err
		}
		spilled, err := billing.SpilledRequestIDs(ctx, db, account.ID(), ids, c.routedCeil, q.Since, spillModels)
		if err != nil {
			return lane{}, err
		}
		out.more = rows.Next != nil
		for _, row := range rows.Rows {
			hidden := row.Failed && !row.Dispatched && spilled[row.RequestID]
			if !hidden {
				visible++
			}
			start := parseTime(row.TSUtc)
			out.items = append(out.items, laneItem{
				id:     row.ID,
				ended:  start.Add(time.Duration(nonNegativeMs(row.LatencyMs)) * time.Millisecond),
				req:    h.request(row, charges[row.RequestID]),
				hidden: hidden,
			})
			pos = row.ID
		}
		if !out.more || visible >= want {
			break
		}
	}
	return out, nil
}

// matchingModels resolves a model filter to the spellings of the account's
// window that name the same model under the canonical model equivalence
// (billing.NormalizeModelKey, which also maps public IDs): the request_log
// spellings for the fleet lane, the line-item spellings for the routed and
// media lanes.
func matchingModels(ctx context.Context, db requestlog.ActivityQueryer, account requestlog.AuthenticatedAccount, since time.Time, model string) ([]string, []string, error) {
	want := billing.NormalizeModelKey(model)
	match := func(seen []string) ([]string, error) {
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
	seen, err := requestlog.ActivityModels(ctx, db, account, since)
	if err != nil {
		return nil, nil, err
	}
	fleet, err := match(seen)
	if err != nil {
		return nil, nil, err
	}
	seen, err = billing.ActivitySourceModels(ctx, db, account.ID(), since, activitySourceModelScan)
	if err != nil {
		return nil, nil, err
	}
	if len(seen) > activitySourceModelScan {
		return nil, nil, fmt.Errorf("%w: over %d line-item models", requestlog.ErrActivityModelsTruncated, activitySourceModelScan)
	}
	source, err := match(seen)
	if err != nil {
		return nil, nil, err
	}
	return fleet, source, nil
}

// activitySourceModelScan bounds the distinct line-item models a model
// filter reads.
const activitySourceModelScan = 2048

// sourceRequest is a routed or media line item on the wire.
func (h *Handler) sourceRequest(row billing.ActivitySourceRow) Request {
	out := Request{
		RequestID:             row.RequestID,
		Kind:                  row.Kind,
		CreatedAt:             createdAt(row.CreatedAt),
		PromptTokens:          row.PromptTokens,
		CachedPromptTokens:    row.CachedPromptTokens,
		CompletionTokens:      row.CompletionTokens,
		CostUSDMicros:         row.CostCredits,
		CacheSavingsUSDMicros: row.CacheSavingsCredits,
		Status:                "ok",
	}
	if row.BillingMode == billing.RoutedBillingModePaygOverflow {
		out.BillingMode = row.BillingMode
	}
	if start, end := parseTime(row.CreatedAt), parseTime(row.ChargedAt); !start.IsZero() && !end.IsZero() {
		out.TotalLatencyMs = nonNegativeMs(float64(end.Sub(start)) / float64(time.Millisecond))
	}
	if modelPattern.MatchString(row.Model) {
		m := row.Model
		out.Model = &m
	}
	if row.KeyID != "" {
		k := row.KeyID
		out.KeyID = &k
	}
	if !row.OK {
		out.Status = "error"
		reason := FailureRequestFailed
		if row.FailureReason != "" && h.cfg.IsBuyerVisibleErrorCode(row.FailureReason) {
			reason = row.FailureReason
		}
		out.FailureReason = &reason
	}
	return out
}

func parseTime(ts string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (h *Handler) request(row requestlog.ActivityRow, charge billing.ActivityCharge) Request {
	out := Request{
		RequestID:             row.RequestID,
		Kind:                  "text",
		CreatedAt:             createdAt(row.TSUtc),
		TotalLatencyMs:        nonNegativeMs(row.LatencyMs),
		PromptTokens:          row.PromptTokens,
		CachedPromptTokens:    row.CachedPromptTokens,
		CompletionTokens:      row.CompletionTokens,
		CostUSDMicros:         charge.CostCredits,
		CacheSavingsUSDMicros: charge.CacheSavingsCredits,
		Status:                "ok",
	}
	if row.Status >= 100 && row.Status <= 599 {
		code := row.Status
		out.HTTPStatus = &code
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
