package requestlog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SPEC-006 §5.5.2 request inspector (malibu-core#156): a buyer's own request
// metadata, one row per logical request.
//
// A logical request is (account_id, X-Request-ID): request_log keeps the
// gateway's X-Request-ID as external_request_id, shared by every attempt of
// the request, while request_id is a coordinator id that pinned retries renew
// (SPEC-002 §11). Billing keys prepaid holds and key attribution by the
// X-Request-ID too. A row without one (a legacy direct call) is its own
// logical request under its request_id.
//
// Order is insertion order, newest first: a row is written when its attempt
// ends, so paging on the row id never skips a row that lands while a buyer
// walks the pages (it appears above the first page instead). ts_utc is the
// attempt's start, so adjacent rows can be slightly out of created_at order.
//
// ZDR: the read selects metadata columns only. request_log holds no prompt or
// completion text; its error, buyer_ip, provider_assigned_id, pref_header,
// provider_header, pool_id and relay-blind digest columns are never selected
// here, so they cannot reach a response. Relay-blind requests are left out
// entirely, as they are from GET /v1/usage.

const (
	// ActivityMaxLimit bounds one page.
	ActivityMaxLimit = 100
	// ActivityMaxModels bounds the IN list a model filter expands to.
	ActivityMaxModels = 256
	// ActivityModelScanLimit bounds the distinct-model read a model filter
	// resolves against.
	ActivityModelScanLimit = 2048
)

// ActivityStatus filters by request outcome.
type ActivityStatus string

const (
	ActivityStatusAll   ActivityStatus = "all"
	ActivityStatusOK    ActivityStatus = "ok"
	ActivityStatusError ActivityStatus = "error"
)

// ActivityCursor is a keyset position: the request_log id of the last row a
// page returned. It is a global row counter, so callers MUST NOT hand it to a
// buyer as is (activityapi seals it, bound to the account).
type ActivityCursor struct {
	ID int64
}

var (
	// ErrActivityModelsTruncated reports a model filter that could not be
	// resolved completely within the scan bounds.
	ErrActivityModelsTruncated = errors.New("requestlog: model filter exceeds its scan bounds")
	activityKeyIDPattern       = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
)

// ActivityQuery selects one page. Models is the exact request_log.model
// spellings to match (the caller resolves a public or canonical model ID to
// them with ActivityModels); nil means every model, an empty non-nil slice
// matches nothing.
type ActivityQuery struct {
	Since  time.Time
	Limit  int
	Cursor *ActivityCursor
	KeyID  string
	Models []string
	Status ActivityStatus
	// Ceiling, when set, is the walk's snapshot: one past the highest
	// request_log id when its first page was read. Rows at or above it are
	// neither listed nor allowed to hide an older attempt, so an attempt
	// written mid-walk (a retry of a request the walk has not reached yet)
	// never makes that request vanish from the walk.
	Ceiling int64
}

// ActivityRow is one logical request's metadata, from the attempt that
// stands for it (activityShownAttempt).
// Pointers are nil when unknown.
type ActivityRow struct {
	ID                 int64
	TSUtc              string
	RequestID          string
	Model              string
	KeyID              string
	PromptTokens       *int64
	CachedPromptTokens *int64
	CompletionTokens   *int64
	LatencyMs          float64
	TTFTMs             *float64
	DecodeMs           *float64
	Status             int
	ErrorCode          string
	Failed             bool
	// Dispatched reports that the shown attempt reached a provider.
	Dispatched bool
}

// ActivityPage is one page and the cursor for the next, nil on the last page.
type ActivityPage struct {
	Rows []ActivityRow
	Next *ActivityCursor
}

// ActivityQueryer is the read handle: *sql.DB, *sql.Conn or *sql.Tx.
type ActivityQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// activityShownAttempt keeps the one row that stands for its logical
// request: the latest attempt that reached a provider, or the latest attempt
// when none did. An attempt that did no provider work (an idempotent replay's
// 409, an admission refusal, a no-dispatch 404) never hides one that ran.
// provider_assigned_id is read only to rank attempts here; it is never
// selected.
//
// A row stays when no later attempt ranks at least as high and, if it did
// not reach a provider, no earlier attempt did. Every probe carries an id
// range so it seeks the (account_id, external_request_id) index (whose rows
// end in the rowid) rather than walking every attempt of the request; the
// legacy probes use (request_id, id), with the account test kept a filter
// (+) so the planner never walks the account's rows instead.
func activityShownAttempt(ceiling int64) string {
	// The ceiling is a server-side integer, never buyer text.
	later := "other.id > rl.id"
	if ceiling > 0 {
		later += " AND other.id < " + strconv.FormatInt(ceiling, 10)
	}
	return `
   AND NOT EXISTS (
       SELECT 1 FROM request_log other
        WHERE other.account_id = rl.account_id
          AND other.external_request_id = rl.external_request_id
          AND ` + later + `
          AND ` + activityDispatched("other") + ` >= ` + activityDispatched("rl") + `)
   AND (` + activityDispatched("rl") + ` OR NOT EXISTS (
       SELECT 1 FROM request_log other
        WHERE other.account_id = rl.account_id
          AND other.external_request_id = rl.external_request_id
          AND other.id < rl.id
          AND ` + activityDispatched("other") + `))
   AND NOT (rl.external_request_id IS NULL AND EXISTS (
       SELECT 1 FROM request_log other
        WHERE other.request_id = rl.request_id
          AND +other.account_id = rl.account_id
          AND other.external_request_id IS NULL
          AND ` + later + `
          AND ` + activityDispatched("other") + ` >= ` + activityDispatched("rl") + `))
   AND NOT (rl.external_request_id IS NULL AND NOT ` + activityDispatched("rl") + ` AND EXISTS (
       SELECT 1 FROM request_log other
        WHERE other.request_id = rl.request_id
          AND +other.account_id = rl.account_id
          AND other.external_request_id IS NULL
          AND other.id < rl.id
          AND ` + activityDispatched("other") + `))`
}

// activityDispatched is 1 when the attempt reached a provider.
func activityDispatched(alias string) string {
	return "(COALESCE(" + alias + ".provider_assigned_id, '') <> '')"
}

// ListActivity reads one page of account's logical requests whose shown
// attempt (activityShownAttempt) started at or after q.Since, newest row
// first.
func ListActivity(ctx context.Context, db ActivityQueryer, account AuthenticatedAccount, q ActivityQuery) (ActivityPage, error) {
	if db == nil {
		return ActivityPage{}, fmt.Errorf("requestlog: activity read handle is required")
	}
	accountID := account.ID()
	if accountID == "" {
		return ActivityPage{}, fmt.Errorf("requestlog: authenticated account is required")
	}
	if q.Limit <= 0 || q.Limit > ActivityMaxLimit {
		return ActivityPage{}, fmt.Errorf("requestlog: activity limit %d outside 1..%d", q.Limit, ActivityMaxLimit)
	}
	if q.KeyID != "" && !activityKeyIDPattern.MatchString(q.KeyID) {
		return ActivityPage{}, fmt.Errorf("requestlog: invalid key id")
	}
	if (q.Cursor != nil && q.Cursor.ID <= 0) || q.Ceiling < 0 {
		return ActivityPage{}, fmt.Errorf("requestlog: invalid activity cursor")
	}
	if len(q.Models) > ActivityMaxModels {
		return ActivityPage{}, fmt.Errorf("requestlog: model filter expands to %d models, max %d", len(q.Models), ActivityMaxModels)
	}
	if q.Models != nil && len(q.Models) == 0 {
		return ActivityPage{}, nil
	}
	keysJoined, err := tableExists(ctx, db, "prepaid_request_keys")
	if err != nil {
		return ActivityPage{}, err
	}
	if q.KeyID != "" && !keysJoined {
		// No key attribution table: no request is attributed to any key.
		return ActivityPage{}, nil
	}

	var sb strings.Builder
	args := make([]any, 0, 8+len(q.Models))
	sb.WriteString(`
SELECT rl.id, rl.ts_utc, COALESCE(rl.external_request_id, rl.request_id), rl.model,
       rl.prompt_tokens, rl.cached_prompt_tokens, rl.completion_tokens,
       rl.latency_ms, rl.ttft_ms, rl.decode_ms, rl.status,
       COALESCE(rl.error_code, ''),
       CASE WHEN ` + activityOKPredicate + ` THEN 0 ELSE 1 END,
       ` + activityDispatched("rl") + `,
       `)
	if keysJoined {
		// SPEC-052-R006: billing attributes a request to a key under its
		// X-Request-ID. A row without one was never attributed.
		sb.WriteString(`COALESCE(prk.key_id, '')
  FROM request_log rl
  LEFT JOIN prepaid_request_keys prk
    ON prk.account_id = rl.account_id AND prk.request_id = rl.external_request_id`)
	} else {
		sb.WriteString(`''
  FROM request_log rl`)
	}
	sb.WriteString(`
 WHERE rl.account_id = ?
   AND rl.ts_utc >= ?
   AND rl.requested_privacy_mode = 'none'`)
	args = append(args, accountID, sqliteTimeText(q.Since))
	sb.WriteString(activityShownAttempt(q.Ceiling))
	if q.Ceiling > 0 {
		sb.WriteString(`
   AND rl.id < ?`)
		args = append(args, q.Ceiling)
	}
	if q.Cursor != nil {
		sb.WriteString(`
   AND rl.id < ?`)
		args = append(args, q.Cursor.ID)
	}
	if q.KeyID != "" {
		sb.WriteString(`
   AND prk.key_id = ?`)
		args = append(args, q.KeyID)
	}
	if len(q.Models) > 0 {
		sb.WriteString(`
   AND rl.model IN (?` + strings.Repeat(",?", len(q.Models)-1) + `)`)
		for _, m := range q.Models {
			args = append(args, m)
		}
	}
	switch q.Status {
	case "", ActivityStatusAll:
	case ActivityStatusOK:
		sb.WriteString(`
   AND ` + activityOKPredicate)
	case ActivityStatusError:
		sb.WriteString(`
   AND NOT (` + activityOKPredicate + `)`)
	default:
		return ActivityPage{}, fmt.Errorf("requestlog: invalid activity status %q", q.Status)
	}
	sb.WriteString(`
 ORDER BY rl.id DESC
 LIMIT ?`)
	args = append(args, q.Limit+1)

	rows, err := db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return ActivityPage{}, err
	}
	defer rows.Close()
	out := ActivityPage{Rows: make([]ActivityRow, 0, q.Limit)}
	for rows.Next() {
		var r ActivityRow
		var prompt, cached, completion sql.NullInt64
		var ttft, decode sql.NullFloat64
		var failed, dispatched int
		if err := rows.Scan(&r.ID, &r.TSUtc, &r.RequestID, &r.Model, &prompt, &cached, &completion,
			&r.LatencyMs, &ttft, &decode, &r.Status, &r.ErrorCode, &failed, &dispatched, &r.KeyID); err != nil {
			return ActivityPage{}, err
		}
		r.PromptTokens = int64Ptr(prompt)
		r.CachedPromptTokens = int64Ptr(cached)
		r.CompletionTokens = int64Ptr(completion)
		r.TTFTMs = float64Ptr(ttft)
		r.DecodeMs = float64Ptr(decode)
		r.Failed = failed != 0
		r.Dispatched = dispatched != 0
		out.Rows = append(out.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return ActivityPage{}, err
	}
	if len(out.Rows) > q.Limit {
		out.Rows = out.Rows[:q.Limit]
		out.Next = &ActivityCursor{ID: out.Rows[len(out.Rows)-1].ID}
	}
	return out, nil
}

// activityOKPredicate is a 2xx request that recorded no error.
const activityOKPredicate = `(rl.status BETWEEN 200 AND 299 AND COALESCE(rl.error_code, '') = '' AND COALESCE(rl.error, '') = '')`

// ActivityModels returns the distinct request_log.model spellings of
// account's requests at or after since, so a caller can resolve a model
// filter to exact spellings. It returns ErrActivityModelsTruncated rather
// than a partial list.
func ActivityModels(ctx context.Context, db ActivityQueryer, account AuthenticatedAccount, since time.Time) ([]string, error) {
	if db == nil {
		return nil, fmt.Errorf("requestlog: activity read handle is required")
	}
	if account.ID() == "" {
		return nil, fmt.Errorf("requestlog: authenticated account is required")
	}
	rows, err := db.QueryContext(ctx, `
SELECT DISTINCT model FROM request_log
 WHERE account_id = ? AND ts_utc >= ? AND requested_privacy_mode = 'none'
 LIMIT ?`, account.ID(), sqliteTimeText(since), ActivityModelScanLimit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > ActivityModelScanLimit {
		return nil, ErrActivityModelsTruncated
	}
	return out, nil
}

func tableExists(ctx context.Context, db ActivityQueryer, name string) (bool, error) {
	var found string
	switch err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found); {
	case err == nil:
		return true, nil
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	default:
		return false, err
	}
}

func int64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

func float64Ptr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	out := v.Float64
	return &out
}

// ActivityCeiling is one past the highest request_log id: a walk's fleet
// snapshot (ActivityQuery.Ceiling).
func ActivityCeiling(ctx context.Context, db ActivityQueryer) (int64, error) {
	var top sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MAX(id) FROM request_log`).Scan(&top); err != nil {
		return 0, err
	}
	return top.Int64 + 1, nil
}
