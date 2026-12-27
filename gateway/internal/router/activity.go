package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-006 §5.5.2 request inspector (malibu-core#156, #169): GET /v1/activity
// pages through the caller's own requests, newest first, metadata only:
// fleet requests, router-backend (including TEE) requests, and image and
// video jobs. The coordinator owns request_log and the billing records, so
// the gateway reads them through its internal activity route for the
// caller's validated account and rebuilds every row from an explicit field
// list; nothing the coordinator sends is proxied as is.
//
// ZDR: no prompt, completion, header, tool-call or raw error text exists on
// this path, and no provider, pool or supplier identity: failure_reason is a
// registered buyer-visible error code or request_failed.

const (
	activityUpstreamPrefix    = "/internal/activity/"
	activityUpstreamRoute     = activityUpstreamPrefix + "requests"
	activityAccountHeader     = "X-MacProvider-Activity-Account-ID"
	activityDefaultLimit      = 25
	activityMaxLimit          = 100
	activityReadsPerMinute    = 30
	activityCallTimeout       = 5 * time.Second
	activityResponseByteLimit = 1 << 20
	activityDefaultWindow     = "24h"
	// activityMaxWindowStartAge bounds a coordinator window_start the
	// gateway reports: the longest window plus the coordinator's one-day
	// grace for a walk's pinned start.
	activityMaxWindowStartAge = 31 * 24 * time.Hour
)

var (
	activityCursorPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	activityKeyPattern     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	activityModelPattern   = regexp.MustCompile(`^[A-Za-z0-9_.:/@+-]{1,128}$`)
	activityFailurePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	// activityRequestIDPattern bounds a request id echoed to the buyer: the
	// X-Request-ID the gateway generated or accepted for the request.
	activityRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	errActivityUnavailable   = errors.New("activity: coordinator unavailable")
	// errActivityInvalidCursor is a cursor the coordinator refused.
	errActivityInvalidCursor = errors.New("activity: invalid cursor")
)

// activityWindows are the windows a read may ask for. The coordinator keeps
// request metadata for storage.request_log_retention_days (14 by default)
// and starts a longer window at that bound; the answer's window_start says
// where the read actually started.
var activityWindows = map[string]time.Duration{
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

// activityUpstreamRequest is one row of the coordinator's internal answer.
type activityUpstreamRequest struct {
	RequestID             string   `json:"request_id"`
	CreatedAt             string   `json:"created_at"`
	Kind                  string   `json:"kind"`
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
	// HTTPStatus is nil for routed and media requests, which record none.
	HTTPStatus    *int    `json:"http_status"`
	FailureReason *string `json:"failure_reason"`
	// BillingMode is "payg_overflow" for a routed request an Unlimited
	// subscriber's busy slots or slow lane overflowed onto PAYG credits.
	BillingMode string `json:"billing_mode,omitempty"`
}

type activityUpstreamPage struct {
	WindowStart string                    `json:"window_start"`
	Data        []activityUpstreamRequest `json:"data"`
	NextCursor  *string                   `json:"next_cursor"`
}

type activityParams struct {
	limit  int
	cursor string
	keyID  string
	model  string
	status string
	window string
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	if decision := s.usageReadLimits.allowPerMinute("activity:"+validation.AccountID, activityReadsPerMinute, s.now()); !decision.Admitted {
		setConcurrencyRateLimitHeaders(w, decision.Limit, decision.Remaining, decision.RetryAfterSeconds, s.now())
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "activity_rate_limited", "Activity read rate limit exceeded")
		return
	}
	params, code, message := parseActivityParams(r.URL.Query())
	if code != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, message)
		return
	}
	keys, err := s.readStore().ListAPIKeys(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "keys_load_failed", "Could not load API keys")
		return
	}
	prefixes := make(map[string]string, len(keys))
	for _, k := range keys {
		prefixes[k.KeyID] = k.KeyHashPrefix
	}
	now := s.now().UTC()
	since := now.Add(-activityWindows[params.window])
	empty := func() {
		writeJSON(w, http.StatusOK, activityResponseWithPolicy(params.window, since, nil, prefixes, nil, s.policy()))
	}

	// key_id names one of the caller's keys, by id or by its visible prefix.
	// A value matching none of them matches no request of the account.
	if params.keyID != "" {
		resolved, ambiguous := resolveActivityKey(keys, params.keyID)
		if ambiguous {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "ambiguous_key_id", "key_id prefix matches more than one key; pass the key_id")
			return
		}
		if resolved == "" {
			empty()
			return
		}
		params.keyID = resolved
	}
	// SPEC-052-R006 isolation: a key with a spending budget that cannot
	// manage the account's keys (keyBudgetLocked) inspects only its own
	// requests. Fails closed when budgets may exist but cannot be read.
	budgets, budgetErr := s.keyBudgetsFor(r.Context(), validation.AccountID, requestID(r))
	switch {
	case budgetErr == nil:
		if keyBudgetLocked(validation.AccountID, keys, budgets, validation.KeyID) {
			if params.keyID != "" && params.keyID != validation.KeyID {
				writeError(w, http.StatusForbidden, "permission_error", "key_budget_locked", "A key with a spending budget can inspect only its own requests")
				return
			}
			params.keyID = validation.KeyID
		}
	case errors.Is(budgetErr, errKeyBudgetsUnconfigured), errors.Is(budgetErr, errKeyBudgetsAbsent):
	default:
		writeActivityUnavailable(w)
		return
	}

	page, err := s.fetchActivity(r.Context(), validation.AccountID, requestID(r), since, params)
	if errors.Is(err, errActivityInvalidCursor) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_cursor", "cursor must be a next_cursor value from a previous page")
		return
	}
	if err != nil {
		writeActivityUnavailable(w)
		return
	}
	// window_start is where the coordinator's read started: no earlier than
	// its request_log retention (14 days by default), so a 30d window can
	// start later than asked, and on a later page the walk's first-page
	// start, which the sealed cursor carries.
	start := since
	if t, err := time.Parse(time.RFC3339, page.WindowStart); err == nil && !t.After(now) && t.After(now.Add(-activityMaxWindowStartAge)) {
		start = t
	}
	writeJSON(w, http.StatusOK, activityResponseWithPolicy(params.window, start, page.Data, prefixes, page.NextCursor, s.policy()))
}

func writeActivityUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "activity_unavailable", "Activity is unavailable; retry shortly")
}

// parseActivityParams validates and bounds the query. It returns an error
// code and message for the first invalid parameter.
func parseActivityParams(v url.Values) (activityParams, string, string) {
	p := activityParams{limit: activityDefaultLimit, status: "all", window: activityDefaultWindow}
	for _, name := range []string{"limit", "cursor", "key_id", "model", "status", "window"} {
		if len(v[name]) > 1 {
			return p, "invalid_" + name, name + " may be given once"
		}
	}
	if raw := strings.TrimSpace(v.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > activityMaxLimit {
			return p, "invalid_limit", "limit must be an integer from 1 to 100"
		}
		p.limit = n
	}
	if raw := v.Get("cursor"); raw != "" {
		if !activityCursorPattern.MatchString(raw) {
			return p, "invalid_cursor", "cursor must be a next_cursor value from a previous page"
		}
		p.cursor = raw
	}
	if raw := strings.TrimSpace(v.Get("key_id")); raw != "" {
		if !activityKeyPattern.MatchString(raw) {
			return p, "invalid_key_id", "key_id must be a key id or key prefix"
		}
		p.keyID = raw
	}
	if raw := strings.TrimSpace(v.Get("model")); raw != "" {
		if !activityModelPattern.MatchString(raw) {
			return p, "invalid_model", "model must be a model id"
		}
		p.model = raw
	}
	if raw := strings.TrimSpace(v.Get("status")); raw != "" {
		switch raw {
		case "all", "ok", "error":
			p.status = raw
		default:
			return p, "invalid_status", "status must be all, ok, or error"
		}
	}
	if raw := strings.TrimSpace(v.Get("window")); raw != "" {
		if _, ok := activityWindows[raw]; !ok {
			return p, "invalid_window", "window must be 24h, 7d, or 30d"
		}
		p.window = raw
	}
	return p, "", ""
}

// resolveActivityKey maps a key id or visible key prefix to one of keys.
func resolveActivityKey(keys []storage.APIKeySummary, raw string) (string, bool) {
	for _, k := range keys {
		if k.KeyID == raw {
			return k.KeyID, false
		}
	}
	match := ""
	for _, k := range keys {
		if k.KeyHashPrefix != "" && k.KeyHashPrefix == raw {
			if match != "" {
				return "", true
			}
			match = k.KeyID
		}
	}
	return match, false
}

func (s *Server) fetchActivity(ctx context.Context, accountID, reqID string, since time.Time, p activityParams) (activityUpstreamPage, error) {
	base := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	if base == "" {
		return activityUpstreamPage{}, errActivityUnavailable
	}
	timeout := s.policy().CoordinatorTimeout()
	if timeout <= 0 || timeout > activityCallTimeout {
		timeout = activityCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	q := url.Values{}
	q.Set("since", since.UTC().Format(time.RFC3339))
	q.Set("limit", strconv.Itoa(p.limit))
	q.Set("status", p.status)
	if p.cursor != "" {
		q.Set("cursor", p.cursor)
	}
	if p.keyID != "" {
		q.Set("key_id", p.keyID)
	}
	if p.model != "" {
		q.Set("model", p.model)
	}
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodGet, base+activityUpstreamRoute+"?"+q.Encode(), activityUpstreamPrefix, nil)
	if err != nil {
		return activityUpstreamPage{}, err
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(activityAccountHeader, accountID)
	upReq.Header.Set("X-Request-ID", reqID)
	resp, err := s.client.Do(upReq)
	if err != nil {
		return activityUpstreamPage{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, activityResponseByteLimit+1))
	if err != nil || len(body) > activityResponseByteLimit {
		return activityUpstreamPage{}, errActivityUnavailable
	}
	if resp.StatusCode == http.StatusBadRequest {
		// The coordinator is the one that can open a cursor; a cursor it
		// refuses (edited, another account's, or sealed before a token
		// rotation) is the buyer's 400, not a retryable outage.
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error.Code == "invalid_cursor" {
			return activityUpstreamPage{}, errActivityInvalidCursor
		}
	}
	if resp.StatusCode != http.StatusOK {
		return activityUpstreamPage{}, errActivityUnavailable
	}
	var page activityUpstreamPage
	if err := json.Unmarshal(body, &page); err != nil || len(page.Data) > p.limit {
		return activityUpstreamPage{}, errActivityUnavailable
	}
	if page.NextCursor != nil && !activityCursorPattern.MatchString(*page.NextCursor) {
		return activityUpstreamPage{}, errActivityUnavailable
	}
	for _, row := range page.Data {
		if !validActivityRow(row, p.keyID) {
			return activityUpstreamPage{}, errActivityUnavailable
		}
	}
	return page, nil
}

var activityKindPattern = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)

// validActivityRow checks a coordinator row before any of it reaches a
// buyer: well-formed values only, and under a key filter (including the one
// a budget-locked key is held to) only rows of that key.
func validActivityRow(row activityUpstreamRequest, keyID string) bool {
	// A missing or unusual model is shown as null (activityRowJSON), never
	// a reason to fail the page: blank-model rows are normal.
	if !activityRequestIDPattern.MatchString(row.RequestID) {
		return false
	}
	if _, err := time.Parse(time.RFC3339, row.CreatedAt); err != nil {
		return false
	}
	if row.Status != "ok" && row.Status != "error" {
		return false
	}
	switch row.Kind {
	case "":
		// A coordinator from before kind (malibu-core#169) sends fleet rows
		// only, each with its HTTP status.
		if row.HTTPStatus == nil {
			return false
		}
	default:
		// A kind this gateway does not know (a newer coordinator, or rows
		// from before a rollback) is shown, never a failed page.
		if !activityKindPattern.MatchString(row.Kind) {
			return false
		}
	}
	if (row.HTTPStatus != nil && (*row.HTTPStatus < 100 || *row.HTTPStatus > 599)) || row.TotalLatencyMs < 0 {
		return false
	}
	for _, v := range []*int64{row.TTFTMs, row.PromptTokens, row.CachedPromptTokens, row.CompletionTokens, row.CostUSDMicros, row.CacheSavingsUSDMicros} {
		if v != nil && *v < 0 {
			return false
		}
	}
	if row.DecodeTokPerS != nil && !(*row.DecodeTokPerS > 0 && *row.DecodeTokPerS < 1e7) {
		return false
	}
	if keyID != "" && (row.KeyID == nil || *row.KeyID != keyID) {
		return false
	}
	return true
}

func activityResponse(window string, since time.Time, rows []activityUpstreamRequest, prefixes map[string]string, next *string) map[string]any {
	return activityResponseWithPolicy(window, since, rows, prefixes, next, nil)
}

func activityResponseWithPolicy(window string, since time.Time, rows []activityUpstreamRequest, prefixes map[string]string, next *string, pol *RuntimePolicy) map[string]any {
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, activityRowJSONWithPolicy(row, prefixes, pol))
	}
	return map[string]any{
		"object":       "list",
		"window":       window,
		"window_start": since.UTC().Format(time.RFC3339),
		"data":         data,
		"has_more":     next != nil,
		"next_cursor":  next,
	}
}

// activityRowJSON is the public row: an explicit field list, so a field the
// coordinator adds never reaches a buyer without a SPEC change here.
func activityRowJSON(row activityUpstreamRequest, prefixes map[string]string) map[string]any {
	return activityRowJSONWithPolicy(row, prefixes, nil)
}

func activityRowJSONWithPolicy(row activityUpstreamRequest, prefixes map[string]string, pol *RuntimePolicy) map[string]any {
	var keyID, keyPrefix any
	if row.KeyID != nil {
		if prefix, ok := prefixes[*row.KeyID]; ok {
			keyID = *row.KeyID
			if prefix != "" {
				keyPrefix = prefix
			}
		}
	}
	status := "ok"
	var failure any
	if row.Status != "ok" {
		status = "error"
		reason := "request_failed"
		if row.FailureReason != nil && activityFailurePattern.MatchString(*row.FailureReason) {
			reason = *row.FailureReason
		}
		failure = reason
	}
	return map[string]any{
		"request_id":               row.RequestID,
		"created_at":               row.CreatedAt,
		"kind":                     activityRowKind(row.Kind),
		"model":                    activityRowModelWithPolicy(row.Model, pol),
		"key_id":                   keyID,
		"key_prefix":               keyPrefix,
		"ttft_ms":                  row.TTFTMs,
		"total_latency_ms":         row.TotalLatencyMs,
		"decode_tok_per_s":         row.DecodeTokPerS,
		"prompt_tokens":            row.PromptTokens,
		"cached_prompt_tokens":     row.CachedPromptTokens,
		"completion_tokens":        row.CompletionTokens,
		"cost_usd_micros":          row.CostUSDMicros,
		"cache_savings_usd_micros": row.CacheSavingsUSDMicros,
		"status":                   status,
		"http_status":              row.HTTPStatus,
		"failure_reason":           failure,
		"billing_mode":             activityRowBillingMode(row.BillingMode),
	}
}

// activityRowBillingMode is the row's public billing mode: "payg_overflow"
// for a PAYG overflow of an Unlimited subscriber, else nil (any other value
// the coordinator may send stays internal).
func activityRowBillingMode(mode string) any {
	if mode == billingModePaygOverflow {
		return billingModePaygOverflow
	}
	return nil
}

// activityRowModel is the row's public model, or nil when the coordinator
// sent none or a value outside the model alphabet.
func activityRowModel(model *string) any {
	return activityRowModelWithPolicy(model, nil)
}

func activityRowModelWithPolicy(model *string, pol *RuntimePolicy) any {
	if model == nil || !activityModelPattern.MatchString(*model) {
		return nil
	}
	return activityPublicModelWithPolicy(*model, pol)
}

// activityPublicModel is the canonical public model ID (#117) when one is
// registered and live, else the model as the request named it.
func activityPublicModel(model string) string {
	return activityPublicModelWithPolicy(model, nil)
}

func activityPublicModelWithPolicy(model string, pol *RuntimePolicy) string {
	if pub := pol.PublicModelIDFor(model); pub != "" && isPublicModelID(pub) {
		return pub
	}
	return model
}

// activityRowKind is the row's kind; a row from a coordinator that predates
// kind is a fleet text request.
func activityRowKind(kind string) string {
	if kind == "" {
		return "text"
	}
	return kind
}
