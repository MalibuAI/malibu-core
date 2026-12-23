package billing

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/poolmanifest"
)

// SPEC-006 §5.5.2 request inspector (malibu-core#156): what a buyer was
// charged for each of its fleet requests, and what prompt caching saved it,
// read from the billing records billing already keeps. Credits are 1e-6 USDC,
// so a credit count is also a USD-micros count.
//
// Requests are named by their logical id: the gateway X-Request-ID
// (request_log.external_request_id), the id prepaid holds and key attribution
// are keyed by, or request_log.request_id for a row without one.

// ActivityMaxRequests bounds one ActivityCharges lookup.
const ActivityMaxRequests = 100

// ActivityCharge is one request's charge. Nil means unknown.
//
// CostCredits is the amount charged to the prepaid balance for the request:
// its prepaid hold's charged_credits (the gross of its payable ledger rows,
// promo and USDC parts together) once the hold is charged. It is nil while
// the hold is open or reopened by a retry, and for a request no prepaid hold
// paid (allowance or plan funded).
//
// CacheSavingsCredits is what the cached prompt tokens saved against the
// uncached prompt rate, summed over the request's payable fleet attempts and
// priced with each attempt's config-snapshot rate card (SPEC-005-R015) and
// the canonical formula. An attempt is priced only when that recomputation
// reproduces the gross the ledger recorded for it; otherwise, or for a pool
// model or an attempt without a snapshot, the request has no savings figure.
// It is reported whatever paid for the request.
type ActivityCharge struct {
	CostCredits         *int64
	CacheSavingsCredits *int64
}

// ActivityQueryer is a read handle: *sql.DB, *sql.Conn or *sql.Tx.
type ActivityQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ActivityCharges returns the charge of each of logicalIDs that belongs to
// accountID, keyed by logical id. Every lookup is scoped by accountID: holds
// directly, ledger rows through accountID's own request_log rows.
func ActivityCharges(ctx context.Context, db ActivityQueryer, accountID string, logicalIDs []string) (map[string]ActivityCharge, error) {
	if db == nil {
		return nil, fmt.Errorf("billing: activity read handle is required")
	}
	if strings.TrimSpace(accountID) == "" {
		return nil, fmt.Errorf("billing: account is required")
	}
	if len(logicalIDs) > ActivityMaxRequests {
		return nil, fmt.Errorf("billing: %d activity requests, max %d", len(logicalIDs), ActivityMaxRequests)
	}
	out := make(map[string]ActivityCharge, len(logicalIDs))
	if len(logicalIDs) == 0 {
		return out, nil
	}
	tables, err := activityTables(ctx, db)
	if err != nil {
		return nil, err
	}
	placeholders := "?" + strings.Repeat(",?", len(logicalIDs)-1)
	ids := make([]any, 0, len(logicalIDs))
	for _, id := range logicalIDs {
		ids = append(ids, id)
	}

	if tables["prepaid_holds"] {
		args := append([]any{accountID}, ids...)
		rows, err := db.QueryContext(ctx, `
SELECT request_id, charged_credits FROM prepaid_holds
 WHERE account_id = ? AND status = 'charged' AND request_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var credits int64
			if err := rows.Scan(&id, &credits); err != nil {
				rows.Close()
				return nil, err
			}
			if credits >= 0 {
				v := credits
				c := out[id]
				c.CostCredits = &v
				out[id] = c
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	if tables["ledger_request_credits"] && tables["request_log"] {
		savings, err := fleetCacheSavings(ctx, db, accountID, ids, placeholders, tables)
		if err != nil {
			return nil, err
		}
		for id, v := range savings {
			v := v
			c := out[id]
			c.CacheSavingsCredits = &v
			out[id] = c
		}
	}
	return out, nil
}

func activityTables(ctx context.Context, db ActivityQueryer) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `
SELECT name FROM sqlite_master WHERE type IN ('table', 'view') AND name IN (
  'prepaid_holds', 'request_log', 'ledger_request_credits', 'spec022_payable_request_credits', 'spec022_qualified_request_credits',
  'ledger_provider_identity_snapshots', 'ledger_config_snapshots',
  'routed_billing_charges', 'routed_holds', 'media_billing_charges', 'media_holds', 'prepaid_request_keys')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

type fleetCreditRow struct {
	logicalID              string
	model                  string
	usageSource, faultFlag string
	prompt, cached         sql.NullInt64
	completion, estimated  sql.NullInt64
	promptRate, compRate   int64
	mul, share, gross      int64
	configSnapshotID       sql.NullInt64
}

// fleetCacheSavings sums, per logical request, the cache savings of each of
// its qualified fleet attempts: billing's own view
// (spec022_qualified_request_credits), the rows a prepaid charge sums, or the
// payable view in a database that predates it.
func fleetCacheSavings(ctx context.Context, db ActivityQueryer, accountID string, ids []any, placeholders string, tables map[string]bool) (map[string]int64, error) {
	source := `ledger_request_credits`
	payableFilter := `lrc.quarantined = 0`
	switch {
	case tables[qualifiedCreditsView]:
		source, payableFilter = qualifiedCreditsView, `1 = 1`
	case tables[payableCreditsView]:
		source, payableFilter = payableCreditsView, `1 = 1`
	}
	snapshotCol := `NULL`
	if tables["ledger_provider_identity_snapshots"] && tables["ledger_config_snapshots"] {
		snapshotCol = `(
           SELECT lpis.config_snapshot_id
             FROM ledger_provider_identity_snapshots lpis
            WHERE lpis.request_id = lrc.request_id
              AND lpis.attempt_n = lrc.attempt_n
              AND lpis.provider_id = lrc.provider_id
              AND lpis.provider_assigned_id = lrc.provider_assigned_id
         ORDER BY lpis.id DESC
            LIMIT 1)`
	}
	args := make([]any, 0, 1+2*len(ids))
	args = append(args, accountID)
	args = append(args, ids...)
	args = append(args, ids...)
	rows, err := db.QueryContext(ctx, `
SELECT m.logical_id, lrc.model, lrc.usage_source, lrc.fault_flag,
       lrc.prompt_tokens, lrc.cached_prompt_tokens, lrc.completion_tokens, lrc.estimated_completion_tokens,
       lrc.prompt_rate_per_mtok, lrc.completion_rate_per_mtok, lrc.global_multiplier_ppm, lrc.provider_share_bps,
       lrc.gross_credits, `+snapshotCol+`
  FROM `+source+` lrc
  -- Each branch is a point lookup per id: (account_id, external_request_id)
  -- and request_id. The unary + keeps the account test a filter so the
  -- planner never walks the account's rows instead.
  JOIN (SELECT request_id, external_request_id AS logical_id
          FROM request_log
         WHERE account_id = ?1 AND external_request_id IN (`+placeholders+`)
        UNION
        SELECT request_id, request_id AS logical_id
          FROM request_log
         WHERE request_id IN (`+placeholders+`) AND +account_id = ?1 AND external_request_id IS NULL) m
    ON m.request_id = lrc.request_id
 WHERE `+payableFilter+`
 ORDER BY lrc.id`, args...)
	if err != nil {
		return nil, err
	}
	var credits []fleetCreditRow
	for rows.Next() {
		var r fleetCreditRow
		if err := rows.Scan(&r.logicalID, &r.model, &r.usageSource, &r.faultFlag,
			&r.prompt, &r.cached, &r.completion, &r.estimated,
			&r.promptRate, &r.compRate, &r.mul, &r.share, &r.gross, &r.configSnapshotID); err != nil {
			rows.Close()
			return nil, err
		}
		credits = append(credits, r)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	type snapshotRates struct {
		rewards RewardsConfig
		mul     int64
		share   int64
		ok      bool
	}
	type rateKey struct {
		snapshot int64
		model    string
	}
	snapshots := map[int64]snapshotRates{}
	rates := map[rateKey]RateCardEntry{}
	out := map[string]int64{}
	unpriced := map[string]bool{}
	for _, r := range credits {
		if unpriced[r.logicalID] {
			continue
		}
		if !r.cached.Valid || r.cached.Int64 <= 0 {
			// A payable attempt with no cached tokens saved nothing.
			out[r.logicalID] += 0
			continue
		}
		if poolmanifest.IsPoolModelID(r.model) || !r.configSnapshotID.Valid {
			unpriced[r.logicalID] = true
			continue
		}
		snap, seen := snapshots[r.configSnapshotID.Int64]
		if !seen {
			rewards, mul, share, err := snapshotByIDQueryer(ctx, db, r.configSnapshotID.Int64)
			switch {
			case err == nil:
				snap = snapshotRates{rewards: rewards, mul: mul, share: share, ok: true}
			case ctx.Err() != nil:
				return nil, ctx.Err()
			default:
				// A missing or unreadable snapshot leaves this request
				// without a savings figure; it never fails the page.
			}
			snapshots[r.configSnapshotID.Int64] = snap
		}
		if !snap.ok {
			unpriced[r.logicalID] = true
			continue
		}
		key := rateKey{r.configSnapshotID.Int64, r.model}
		rate, known := rates[key]
		if !known {
			rate = RateFor(snap.rewards.RateCard, r.model)
			rates[key] = rate
		}
		if rate.PromptCreditsPerMtok != r.promptRate || rate.CompletionCreditsPerMtok != r.compRate || snap.mul != r.mul || snap.share != r.share {
			unpriced[r.logicalID] = true
			continue
		}
		cachedTokens := r.cached.Int64
		withCache := ComputeCreditsWithCache(intPtrFromNull(r.prompt), &cachedTokens, intPtrFromNull(r.completion), intPtrFromNull(r.estimated), r.usageSource, r.faultFlag, rate, r.mul, r.share)
		if withCache.GrossCredits != r.gross {
			// The ledger was not priced this way (receipt-bound usage, a
			// restatement): do not guess.
			unpriced[r.logicalID] = true
			continue
		}
		withoutCache := ComputeCreditsWithCache(intPtrFromNull(r.prompt), nil, intPtrFromNull(r.completion), intPtrFromNull(r.estimated), r.usageSource, r.faultFlag, rate, r.mul, r.share)
		if withCache.FaultFlag != withoutCache.FaultFlag || withoutCache.GrossCredits < withCache.GrossCredits {
			unpriced[r.logicalID] = true
			continue
		}
		out[r.logicalID] += withoutCache.GrossCredits - withCache.GrossCredits
	}
	for id := range unpriced {
		delete(out, id)
	}
	return out, nil
}
