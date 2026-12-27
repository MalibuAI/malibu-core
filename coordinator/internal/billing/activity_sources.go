package billing

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// SPEC-006 §5.5.2 request inspector, routed and media lanes (malibu-core#169):
// a buyer's own router-backend (including TEE) requests and image and video
// jobs, read from their append-only settlement line items. Each settled
// request has exactly one line item (routed_billing_charges and
// media_billing_charges are UNIQUE on request_id), written when it settles,
// so paging on charge_id, as fleet paging uses request_log.id, never skips
// a row and never repeats one.
//
// ZDR: only metadata columns are selected. Neither table holds prompts,
// completions, headers, tool payloads, upstream names or route hosts; the
// rate, multiplier and bound columns are read only to recompute cache
// savings and are never returned.

// ActivitySource names a line-item lane.
type ActivitySource string

const (
	ActivitySourceRouted ActivitySource = "routed"
	ActivitySourceMedia  ActivitySource = "media"
)

// ActivitySourceQuery selects one lane's page. Before is the exclusive
// charge_id upper bound (0 for the first page); Models as in
// requestlog.ActivityQuery (nil all, empty none).
type ActivitySourceQuery struct {
	Since  time.Time
	Limit  int
	Before int64
	KeyID  string
	Models []string
	Status string // "", "all", "ok", "error"
}

// ActivitySourceRow is one settled routed request or media job.
type ActivitySourceRow struct {
	Source    ActivitySource
	ChargeID  int64
	CreatedAt string
	RequestID string
	Model     string
	KeyID     string
	// ChargedAt is when the request settled; minus CreatedAt it is the
	// request's total latency.
	ChargedAt string
	// Kind is "text" for routed requests, else the media kind.
	Kind                string
	PromptTokens        *int64
	CachedPromptTokens  *int64
	CompletionTokens    *int64
	CostCredits         *int64
	CacheSavingsCredits *int64
	OK                  bool
	FailureReason       string
	// BillingMode is RoutedBillingModePaygOverflow for a routed request an
	// Unlimited subscriber's busy slots or slow lane overflowed onto PAYG
	// credits, else "" (media rows: always "").
	BillingMode string
}

// ActivitySourcePage is one lane's page; More reports rows past it.
type ActivitySourcePage struct {
	Rows []ActivitySourceRow
	More bool
}

// ActivityMaxSourceModels bounds a lane's model IN list.
const ActivityMaxSourceModels = 256

var activitySourceKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// routedOKReasons are the settle reasons of a routed request that completed.
var routedOKReasons = []string{"completed", "completed_without_usage"}

func validateSourceQuery(accountID string, q ActivitySourceQuery) error {
	if strings.TrimSpace(accountID) == "" {
		return fmt.Errorf("billing: account is required")
	}
	if q.Limit <= 0 || q.Limit > ActivityMaxRequests {
		return fmt.Errorf("billing: activity limit %d outside 1..%d", q.Limit, ActivityMaxRequests)
	}
	if q.Before < 0 {
		return fmt.Errorf("billing: invalid activity position")
	}
	if q.KeyID != "" && !activitySourceKeyPattern.MatchString(q.KeyID) {
		return fmt.Errorf("billing: invalid key id")
	}
	if len(q.Models) > ActivityMaxSourceModels {
		return fmt.Errorf("billing: model filter expands to %d models, max %d", len(q.Models), ActivityMaxSourceModels)
	}
	switch q.Status {
	case "", "all", "ok", "error":
	default:
		return fmt.Errorf("billing: invalid activity status %q", q.Status)
	}
	return nil
}

// sinceText is q.Since truncated to the second, without a zone: every stored
// created_at is UTC RFC3339Nano ("…:05Z", "…:05.123Z"), so a text comparison
// against "…:05" is exact at second granularity, where comparing against a
// variable-length fraction would not be. The window grows by under a second.
func sinceText(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05")
}

// lowestChargeID is a lower bound on the charge_id of any of accountID's
// line items whose request started at or after since, read from the
// (account_id, funding, day) index (charge_id is the rowid, so the read is
// covering; INDEXED BY keeps the planner off the (account_id, charge_id)
// index, which would walk the account's whole history). day is the UTC day of admission or the day before it, so
// day >= the UTC day before since covers every such row. It bounds a page's
// scan to the window instead of the account's whole history.
func lowestChargeID(ctx context.Context, db ActivityQueryer, table, accountID string, since time.Time) (int64, bool, error) {
	index, ok := map[string]string{
		"routed_billing_charges": "idx_routed_charges_account",
		"media_billing_charges":  "idx_media_charges_account",
	}[table]
	if !ok {
		return 0, false, fmt.Errorf("billing: no activity bound for %s", table)
	}
	var low sql.NullInt64
	day := since.UTC().Add(-24 * time.Hour).Format("2006-01-02")
	if err := db.QueryRowContext(ctx, `SELECT MIN(charge_id) FROM `+table+` INDEXED BY `+index+`
 WHERE account_id = ? AND funding IN ('prepaid', 'allowance') AND day >= ?`, accountID, day).Scan(&low); err != nil {
		return 0, false, err
	}
	return low.Int64, low.Valid, nil
}

// ListRoutedActivity reads one page of accountID's settled routed requests
// (router-backend, including TEE) that started at or after q.Since, newest
// line item first.
func ListRoutedActivity(ctx context.Context, db ActivityQueryer, accountID string, q ActivitySourceQuery) (ActivitySourcePage, error) {
	if db == nil {
		return ActivitySourcePage{}, fmt.Errorf("billing: activity read handle is required")
	}
	if err := validateSourceQuery(accountID, q); err != nil {
		return ActivitySourcePage{}, err
	}
	if q.Models != nil && len(q.Models) == 0 {
		return ActivitySourcePage{}, nil
	}
	tables, err := activityTables(ctx, db)
	if err != nil {
		return ActivitySourcePage{}, err
	}
	if !tables["routed_billing_charges"] || !tables["routed_holds"] {
		return ActivitySourcePage{}, nil
	}
	if q.KeyID != "" && !tables["prepaid_request_keys"] {
		return ActivitySourcePage{}, nil
	}
	low, found, err := lowestChargeID(ctx, db, "routed_billing_charges", accountID, q.Since)
	if err != nil || !found {
		return ActivitySourcePage{}, err
	}
	var sb strings.Builder
	args := []any{}
	keyCol := `''`
	if tables["prepaid_request_keys"] {
		keyCol = `COALESCE(prk.key_id, '')`
	}
	sb.WriteString(`
SELECT c.charge_id, h.created_at, c.charged_at, c.request_id, c.model, ` + keyCol + `,
       c.prompt_tokens, c.cached_prompt_tokens, c.completion_tokens,
       c.funding, c.gross_credits, c.settle_reason,
       c.prompt_rate_per_mtok, c.prompt_cache_hit_rate_per_mtok, c.completion_rate_per_mtok,
       c.global_multiplier_ppm, c.video_credits, h.bound_credits,
       c.cache_write_prompt_tokens, c.prompt_cache_write_rate_per_mtok,
       h.payg_overflow
  FROM routed_billing_charges c
  CROSS JOIN routed_holds h ON h.hold_id = c.hold_id AND h.account_id = c.account_id`)
	if tables["prepaid_request_keys"] {
		// SPEC-052-R006: a prepaid routed request is attributed to its key
		// under the gateway request id, the line item's request_id.
		sb.WriteString(`
  LEFT JOIN prepaid_request_keys prk ON prk.account_id = c.account_id AND prk.request_id = c.request_id`)
	}
	sb.WriteString(`
 WHERE c.account_id = ? AND c.charge_id >= ? AND h.created_at >= ?`)
	args = append(args, accountID, low, sinceText(q.Since))
	if q.Before > 0 {
		sb.WriteString(` AND c.charge_id < ?`)
		args = append(args, q.Before)
	}
	if q.KeyID != "" {
		sb.WriteString(` AND prk.key_id = ?`)
		args = append(args, q.KeyID)
	}
	args = appendModelFilter(&sb, args, "c.model", q.Models)
	okList := `('` + strings.Join(routedOKReasons, `', '`) + `')`
	switch q.Status {
	case "ok":
		sb.WriteString(` AND c.settle_reason IN ` + okList)
	case "error":
		sb.WriteString(` AND c.settle_reason NOT IN ` + okList)
	}
	sb.WriteString(`
 ORDER BY c.charge_id DESC
 LIMIT ?`)
	args = append(args, q.Limit+1)
	rows, err := db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return ActivitySourcePage{}, err
	}
	defer rows.Close()
	var out ActivitySourcePage
	for rows.Next() {
		var r ActivitySourceRow
		var prompt, cached, completion, gross, promptRate, cacheRate, compRate, mul, videoCredits, bound, write, writeRate int64
		var paygOverflow int
		var funding, reason string
		if err := rows.Scan(&r.ChargeID, &r.CreatedAt, &r.ChargedAt, &r.RequestID, &r.Model, &r.KeyID,
			&prompt, &cached, &completion, &funding, &gross, &reason,
			&promptRate, &cacheRate, &compRate, &mul, &videoCredits, &bound, &write, &writeRate, &paygOverflow); err != nil {
			return ActivitySourcePage{}, err
		}
		if paygOverflow == 1 {
			r.BillingMode = RoutedBillingModePaygOverflow
		}
		r.Source, r.Kind = ActivitySourceRouted, "text"
		r.PromptTokens, r.CachedPromptTokens, r.CompletionTokens = int64Ref(prompt), int64Ref(cached), int64Ref(completion)
		if funding == RoutedFundingPrepaid {
			// Prepaid funding only: an allowance-funded request cost no
			// prepaid balance.
			r.CostCredits = int64Ref(gross)
		}
		r.CacheSavingsCredits = routedCacheSavings(prompt, cached, write, completion, promptRate, cacheRate, writeRate, compRate, mul, videoCredits, bound, gross)
		r.OK = isRoutedOK(reason)
		if !r.OK {
			r.FailureReason = routedFailureReason(reason)
		}
		out.Rows = append(out.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return ActivitySourcePage{}, err
	}
	if len(out.Rows) > q.Limit {
		out.Rows, out.More = out.Rows[:q.Limit], true
	}
	return out, nil
}

// ListMediaActivity reads one page of accountID's settled image and video
// jobs that started at or after q.Since, newest line item first.
func ListMediaActivity(ctx context.Context, db ActivityQueryer, accountID string, q ActivitySourceQuery) (ActivitySourcePage, error) {
	if db == nil {
		return ActivitySourcePage{}, fmt.Errorf("billing: activity read handle is required")
	}
	if err := validateSourceQuery(accountID, q); err != nil {
		return ActivitySourcePage{}, err
	}
	if q.Models != nil && len(q.Models) == 0 {
		return ActivitySourcePage{}, nil
	}
	tables, err := activityTables(ctx, db)
	if err != nil {
		return ActivitySourcePage{}, err
	}
	if !tables["media_billing_charges"] || !tables["media_holds"] {
		return ActivitySourcePage{}, nil
	}
	low, found, err := lowestChargeID(ctx, db, "media_billing_charges", accountID, q.Since)
	if err != nil || !found {
		return ActivitySourcePage{}, err
	}
	var sb strings.Builder
	sb.WriteString(`
SELECT c.charge_id, h.created_at, c.charged_at, c.request_id, c.model, h.key_id, c.kind,
       c.funding, c.gross_credits, c.outcome
  FROM media_billing_charges c
  CROSS JOIN media_holds h ON h.hold_id = c.hold_id AND h.account_id = c.account_id
 WHERE c.account_id = ? AND c.charge_id >= ? AND h.created_at >= ?
   AND NOT (c.kind = 'realtime' AND c.outcome = 'cancelled')`)
	// A cancelled realtime segment is time held ahead and never used, not a
	// job of the buyer's.
	args := []any{accountID, low, sinceText(q.Since)}
	if q.Before > 0 {
		sb.WriteString(` AND c.charge_id < ?`)
		args = append(args, q.Before)
	}
	if q.KeyID != "" {
		sb.WriteString(` AND h.key_id = ?`)
		args = append(args, q.KeyID)
	}
	args = appendModelFilter(&sb, args, "c.model", q.Models)
	switch q.Status {
	case "ok":
		sb.WriteString(` AND c.outcome = 'succeeded'`)
	case "error":
		sb.WriteString(` AND c.outcome <> 'succeeded'`)
	}
	sb.WriteString(`
 ORDER BY c.charge_id DESC
 LIMIT ?`)
	args = append(args, q.Limit+1)
	rows, err := db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return ActivitySourcePage{}, err
	}
	defer rows.Close()
	var out ActivitySourcePage
	for rows.Next() {
		var r ActivitySourceRow
		var gross int64
		var funding, outcome string
		if err := rows.Scan(&r.ChargeID, &r.CreatedAt, &r.ChargedAt, &r.RequestID, &r.Model, &r.KeyID, &r.Kind,
			&funding, &gross, &outcome); err != nil {
			return ActivitySourcePage{}, err
		}
		r.Source = ActivitySourceMedia
		if funding == RoutedFundingPrepaid {
			r.CostCredits = int64Ref(gross)
		}
		r.OK = outcome == "succeeded"
		if !r.OK {
			r.FailureReason = mediaFailureReason(outcome)
		}
		out.Rows = append(out.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return ActivitySourcePage{}, err
	}
	if len(out.Rows) > q.Limit {
		out.Rows, out.More = out.Rows[:q.Limit], true
	}
	return out, nil
}

// ActivitySourceModels returns the distinct models of accountID's routed and
// media line items whose requests started at or after since, at most
// limit+1 of them (more than limit means the caller's scan is truncated).
func ActivitySourceModels(ctx context.Context, db ActivityQueryer, accountID string, since time.Time, limit int) ([]string, error) {
	if db == nil || strings.TrimSpace(accountID) == "" || limit <= 0 {
		return nil, fmt.Errorf("billing: invalid activity model read")
	}
	tables, err := activityTables(ctx, db)
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	for _, src := range []struct{ charges, holds string }{
		{"routed_billing_charges", "routed_holds"},
		{"media_billing_charges", "media_holds"},
	} {
		if !tables[src.charges] || !tables[src.holds] {
			continue
		}
		low, found, err := lowestChargeID(ctx, db, src.charges, accountID, since)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		rows, err := db.QueryContext(ctx, `
SELECT DISTINCT c.model FROM `+src.charges+` c
  CROSS JOIN `+src.holds+` h ON h.hold_id = c.hold_id AND h.account_id = c.account_id
 WHERE c.account_id = ? AND c.charge_id >= ? AND h.created_at >= ?
 LIMIT ?`, accountID, low, sinceText(since), limit+1)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var m string
			if err := rows.Scan(&m); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if len(out) > limit {
			return out, nil
		}
	}
	return out, nil
}

// SpilledRequestIDs reports which of ids (gateway request ids) are listed
// in accountID's routed lane of a walk: a routed line item below ceiling
// (the walk's routed snapshot) whose hold was admitted at or after since. A
// fleet request the coordinator refused before any dispatch
// (no_provider_available) can spill over to the routed lane under the same
// request id; the inspector shows that request once, as its routed row, and
// only when the walk lists that row.
//
// models, when non-nil, are the routed spellings a model filter matches: a
// spilled attempt is then hidden only when its routed row has one of them,
// so a filter never drops the request from both lanes for a spelling that
// differs between them.
func SpilledRequestIDs(ctx context.Context, db ActivityQueryer, accountID string, ids []string, ceiling int64, since time.Time, models []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 || ceiling <= 1 {
		return out, nil
	}
	if db == nil || strings.TrimSpace(accountID) == "" || len(ids) > ActivityMaxRequests {
		return nil, fmt.Errorf("billing: invalid routed request lookup")
	}
	tables, err := activityTables(ctx, db)
	if err != nil || !tables["routed_billing_charges"] || !tables["routed_holds"] {
		return out, err
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	// One point lookup per id on the UNIQUE request_id (an IN list may
	// plan as a scan); account, ceiling and window are checked on each row
	// found, so another account's line item never matches.
	point := `SELECT c.request_id, c.account_id, c.charge_id, h.created_at, c.model FROM routed_billing_charges c
  JOIN routed_holds h ON h.hold_id = c.hold_id WHERE c.request_id = ?`
	rows, err := db.QueryContext(ctx, point+strings.Repeat("\nUNION ALL "+point, len(ids)-1), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	from := sinceText(since)
	var match map[string]bool
	if models != nil {
		match = make(map[string]bool, len(models))
		for _, m := range models {
			match[m] = true
		}
	}
	for rows.Next() {
		var id, account, created, model string
		var charge int64
		if err := rows.Scan(&id, &account, &charge, &created, &model); err != nil {
			return nil, err
		}
		if account == accountID && charge < ceiling && created >= from && (match == nil || match[model]) {
			out[id] = true
		}
	}
	return out, rows.Err()
}

// ActivitySourceCeilings are one past the highest routed and media
// charge_id: a walk's snapshot of the two line-item lanes (1 when a table is
// empty or absent).
func ActivitySourceCeilings(ctx context.Context, db ActivityQueryer) (routed, media int64, err error) {
	tables, err := activityTables(ctx, db)
	if err != nil {
		return 0, 0, err
	}
	top := func(table string) (int64, error) {
		if !tables[table] {
			return 1, nil
		}
		var v sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT MAX(charge_id) FROM `+table).Scan(&v); err != nil {
			return 0, err
		}
		return v.Int64 + 1, nil
	}
	if routed, err = top("routed_billing_charges"); err != nil {
		return 0, 0, err
	}
	if media, err = top("media_billing_charges"); err != nil {
		return 0, 0, err
	}
	return routed, media, nil
}

func appendModelFilter(sb *strings.Builder, args []any, col string, models []string) []any {
	if len(models) == 0 {
		return args
	}
	sb.WriteString(` AND ` + col + ` IN (?` + strings.Repeat(",?", len(models)-1) + `)`)
	for _, m := range models {
		args = append(args, m)
	}
	return args
}

func isRoutedOK(reason string) bool {
	for _, ok := range routedOKReasons {
		if reason == ok {
			return true
		}
	}
	return false
}

// routedFailureReason maps a routed settle reason, which names gateway and
// upstream internals, to a registered buyer-visible error code (SPEC-018).
func routedFailureReason(reason string) string {
	switch {
	case strings.HasPrefix(reason, "client_disconnect"):
		return "request_canceled"
	case reason == "upstream_header_timeout":
		return "provider_timeout"
	case strings.HasPrefix(reason, "upstream_"), strings.HasPrefix(reason, "stream_"):
		return "provider_error"
	default:
		return "request_failed"
	}
}

// mediaFailureReason maps a media job outcome (the table's CHECK list) to a
// registered buyer-visible error code.
func mediaFailureReason(outcome string) string {
	switch outcome {
	case "cancelled":
		return "request_canceled"
	case "timed_out":
		return "provider_timeout"
	default:
		return "request_failed"
	}
}

// routedCacheSavings is what the cached prompt tokens saved a routed request:
// its charge recomputed with every cache-read token at the uncached rate
// (cache-write tokens keep their rate), capped at the hold's bound as
// settlement caps it, minus the charge. Settlement's own formula
// (ComputeRoutedCreditsWithCacheWrite, plus video credits, capped at the
// bound) must reproduce the recorded gross from the recorded tokens and
// frozen rates; otherwise (a bound settlement, a restatement) the request
// has no savings figure.
func routedCacheSavings(prompt, cached, write, completion, promptRate, cacheRate, writeRate, compRate, mul, videoCredits, bound, gross int64) *int64 {
	if cached < 0 || cached > prompt || write < 0 || write > prompt-cached {
		return nil
	}
	rate := RateCardEntry{PromptCreditsPerMtok: promptRate, PromptCacheHitCreditsPerMtok: effectiveRoutedCacheRate(promptRate, cacheRate), CompletionCreditsPerMtok: compRate}
	withCacheText, err := ComputeRoutedCreditsWithCacheWrite(prompt, cached, write, completion, rate, writeRate, mul)
	if err != nil {
		return nil
	}
	withCache, ok := checkedAdd(withCacheText, videoCredits)
	if !ok {
		return nil
	}
	if withCache > bound {
		withCache = bound
	}
	if withCache != gross {
		return nil
	}
	if cached == 0 {
		return int64Ref(0)
	}
	withoutCacheText, err := ComputeRoutedCreditsWithCacheWrite(prompt, 0, write, completion, rate, writeRate, mul)
	if err != nil {
		return nil
	}
	withoutCache, ok := checkedAdd(withoutCacheText, videoCredits)
	if !ok {
		return nil
	}
	if withoutCache > bound {
		withoutCache = bound
	}
	if withoutCache < gross {
		return nil
	}
	return int64Ref(withoutCache - gross)
}

func int64Ref(v int64) *int64 { return &v }
