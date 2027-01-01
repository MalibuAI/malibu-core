package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// errRecoveryPrefilterUnresolved marks a row the batch lookups cannot answer
// exactly (a key the batch did not load, or receipt evidence the single-row
// read would pick from arbitrarily). The prefilter routes such a row to
// dirtyIDs, so the write transaction re-verifies it with the single-row reads.
var errRecoveryPrefilterUnresolved = errors.New("recovery prefilter: row needs the write path")

// recoveryIdentityKey is the UNIQUE(request_id, attempt_n,
// provider_assigned_id) key of ledger_provider_identity_snapshots.
type recoveryIdentityKey struct {
	requestID  string
	attemptN   int
	assignedID string
}

type recoveryIdentity struct {
	providerID       string
	configSnapshotID sql.NullInt64
	reportedPrompt   sql.NullInt64
}

// recoveryCreditKey is the UNIQUE(request_id, attempt_n, provider_id) key of
// ledger_request_credits.
type recoveryCreditKey struct {
	requestID  string
	attemptN   int
	providerID string
}

// recoveryRouteRow is the part of a settlement_route_snapshots row the
// prefilter reads: the settlement policy columns, and whether the row can be
// a pool_manifest route at all.
type recoveryRouteRow struct {
	accountScope      string
	mode              string
	version           string
	mayBePoolManifest bool
}

// recoveryPrefilterLookups holds one prefilter batch's reads, all taken in
// the batch's read-only transaction. A key is answered only if the batch
// queried it (the *Queried sets); an absent row under a queried key is the
// same "no rows" the single-row read returns.
type recoveryPrefilterLookups struct {
	identities map[recoveryIdentityKey]recoveryIdentity

	routes        map[SettlementReceiptIdentity]recoveryRouteRow
	routesQueried map[SettlementReceiptIdentity]bool

	credits        map[recoveryCreditKey]existingCreditRow
	creditsQueried map[recoveryCreditKey]bool

	operatorSums      map[int64]recoveryOperatorSum
	receipts          map[int64]string
	receiptAmbiguous  map[int64]bool
	archived          map[int64]bool
	evidenceQueried   map[int64]bool
	snapshots         *cachedRecoverySnapshots
	identitiesQueried map[recoveryIdentityKey]bool
}

type recoveryOperatorSum struct {
	credits sql.NullInt64
	rows    int64
}

// recoveryValuesRows returns n comma-separated VALUES rows of width
// placeholders each.
func recoveryValuesRows(n, width int) string {
	row := "(" + strings.TrimSuffix(strings.Repeat("?, ", width), ", ") + ")"
	rows := make([]string, n)
	for i := range rows {
		rows[i] = row
	}
	return strings.Join(rows, ", ")
}

// recoveryPrefilterMaxBindArgs is the most bound values one batch statement
// takes: recoverLedgerBatchRows keys of at most 4 columns. It stays below
// SQLite's historical SQLITE_MAX_VARIABLE_NUMBER (999), so no statement can
// fail on the bind limit (TestRecoveryPrefilterBindArgsBounded).
const recoveryPrefilterMaxBindArgs = 4 * recoverLedgerBatchRows

// The batch reads below drive each lookup from the batch's keys (the VALUES
// CTE k, CROSS JOIN keeps it the outer loop) into the table's UNIQUE key, so
// every key costs one index seek, as the single-row reads do. They return the
// key as bound (k.*), so a result maps back to its row exactly.

func recoveryPrefilterIdentitySQL(values string) string {
	return `
WITH k(request_id, attempt_n, provider_assigned_id) AS (VALUES ` + values + `)
SELECT k.request_id, k.attempt_n, k.provider_assigned_id,
       lpis.provider_id, lpis.config_snapshot_id, lpis.provider_reported_prompt_tokens
  FROM k
 CROSS JOIN ledger_provider_identity_snapshots lpis
    ON lpis.request_id = k.request_id
   AND lpis.attempt_n = k.attempt_n
   AND lpis.provider_assigned_id = k.provider_assigned_id`
}

func recoveryPrefilterRouteSQL(values string) string {
	return `
WITH k(account_scope, request_id, attempt_n, provider_id) AS (VALUES ` + values + `)
SELECT k.account_scope, k.request_id, k.attempt_n, k.provider_id,
       srs.account_scope, srs.route_snapshot_mode, srs.route_snapshot_policy_version,
       srs.route_snapshot_json
  FROM k
 CROSS JOIN settlement_route_snapshots srs
    ON srs.account_scope = k.account_scope
   AND srs.request_id = k.request_id
   AND srs.attempt_n = k.attempt_n
   AND srs.provider_id = k.provider_id`
}

func recoveryPrefilterCreditSQL(values string) string {
	return `
WITH k(request_id, attempt_n, provider_id) AS (VALUES ` + values + `)
SELECT k.request_id, k.attempt_n, k.provider_id,
       lrc.id, lrc.gross_credits, lrc.provider_credits, lrc.usage_source, lrc.cached_prompt_tokens, lrc.estimated_completion_tokens,
       lrc.prompt_rate_per_mtok, lrc.completion_rate_per_mtok, lrc.global_multiplier_ppm,
       lrc.provider_share_bps, lrc.fault_flag, lrc.quarantined, lrc.settled, lrc.settlement_id,
       COALESCE(lrc.settlement_policy_mode, 'legacy'),
       COALESCE(lrc.member_pricing_applied, 0),
       lrc.prompt_cache_hit_rate_per_mtok,
       COALESCE(lrc.prefill_multiplier_ppm, 1000000)
  FROM k
 CROSS JOIN ledger_request_credits lrc
    ON lrc.request_id = k.request_id
   AND lrc.attempt_n = k.attempt_n
   AND lrc.provider_id = k.provider_id`
}

func recoveryPrefilterOperatorSQL(clause string) string {
	return `SELECT request_credit_id, COALESCE(SUM(operator_credits), 0), COUNT(*) FROM ledger_operator_credits WHERE request_credit_id IN (` + clause + `) GROUP BY request_credit_id`
}

// recoveryPrefilterReceiptSQL is queryVerifiedReceiptUsage's statement for a
// list of credit ids (TestRecoveryPrefilterBatchSQLMatchesSingleRowReads ties
// the two together). NOT INDEXED keeps ledger_request_credits on the
// primary-key lookup of the id list: with a list instead of one id the
// planner otherwise walks idx_lrc_spec022_payable's settlement_policy_mode =
// 'enforce' prefix, every enforce credit.
func recoveryPrefilterReceiptSQL(clause string) string {
	return `
SELECT lrc.id, sao.usage_canonical_json
  FROM ledger_request_credits lrc NOT INDEXED
  JOIN settlement_receipt_verdicts srv
    ON srv.account_scope_hash = lrc.settlement_account_scope_hash
   AND srv.request_id = lrc.request_id
   AND srv.attempt_n = lrc.attempt_n
   AND srv.provider_id = lrc.provider_id
   AND srv.route_snapshot_mode = 'enforce'
   AND srv.route_snapshot_policy_version = lrc.settlement_policy_version
   AND srv.closed = 1
  JOIN settlement_route_snapshots srs
    ON srs.request_id = lrc.request_id
   AND srs.attempt_n = lrc.attempt_n
   AND srs.provider_id = lrc.provider_id
   AND srs.route_snapshot_digest = srv.route_snapshot_digest
   AND srs.route_snapshot_mode = 'enforce'
   AND srs.route_snapshot_policy_version = lrc.settlement_policy_version
  JOIN settlement_attempt_outputs sao
    ON sao.account_scope = srs.account_scope
   AND sao.request_id = srs.request_id
   AND sao.attempt_n = srs.attempt_n
   AND sao.provider_id = srs.provider_id
   AND sao.overlapping_or_duplicate = 0
 WHERE lrc.id IN (` + clause + `)
   AND ` + payableSettlementOutcomeSQL("srv", "srs") + `
   AND lrc.settlement_policy_mode = 'enforce'
   AND lrc.settlement_account_scope_hash IS NOT NULL
   AND lrc.settlement_policy_version IS NOT NULL`
}

// recoveryPrefilterArchivedSQL batches creditEvidenceArchivedTx: a credit is
// archived if either marker table (the archive, or the R-15.13 never-payable
// marker) holds it. The statement binds the clause's values twice.
func recoveryPrefilterArchivedSQL(clause string) string {
	return `SELECT request_credit_id FROM settlement_evidence_archived_credits WHERE request_credit_id IN (` + clause + `)
UNION ALL
SELECT request_credit_id FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id IN (` + clause + `)`
}

// recoverySnapshotIDAtSQL is snapshotAtQueryer's selection without the rate
// card, so the per-batch cache decodes each snapshot once.
const recoverySnapshotIDAtSQL = `
SELECT id
  FROM ledger_config_snapshots
 WHERE effective_at_utc <= ?
 ORDER BY effective_at_utc DESC, id DESC
 LIMIT 1`

// loadRecoveryPrefilterLookups reads, for every row of one prefilter batch,
// what the per-row loop needs: the provider identity, then (keyed by the
// resolved provider) the settlement route snapshot and the existing credit,
// then the existing credits' operator rows, receipt-bound usage and
// evidence-archive marks. Rows that end on a quarantine branch are read too;
// that costs nothing extra per query.
func loadRecoveryPrefilterLookups(ctx context.Context, q settlementReceiptCreditSyncDB, rows []recoveryRequestRow) (*recoveryPrefilterLookups, error) {
	began := time.Now()
	defer func() {
		sqliteutil.ObserveSlowStep("ledger_recovery_prefilter_lookups", time.Since(began), int64(len(rows)))
	}()
	l := &recoveryPrefilterLookups{
		identities:        map[recoveryIdentityKey]recoveryIdentity{},
		identitiesQueried: map[recoveryIdentityKey]bool{},
		routes:            map[SettlementReceiptIdentity]recoveryRouteRow{},
		routesQueried:     map[SettlementReceiptIdentity]bool{},
		credits:           map[recoveryCreditKey]existingCreditRow{},
		creditsQueried:    map[recoveryCreditKey]bool{},
		operatorSums:      map[int64]recoveryOperatorSum{},
		receipts:          map[int64]string{},
		receiptAmbiguous:  map[int64]bool{},
		archived:          map[int64]bool{},
		evidenceQueried:   map[int64]bool{},
		snapshots:         newCachedRecoverySnapshots(q),
	}
	if err := l.loadIdentities(ctx, q, rows); err != nil {
		return nil, err
	}
	var routeKeys []SettlementReceiptIdentity
	var creditKeys []recoveryCreditKey
	for _, row := range rows {
		identity, ok := l.identities[recoveryIdentityKey{row.requestID, row.attemptN, row.assignedID}]
		if !ok {
			continue
		}
		route := SettlementReceiptIdentity{
			AccountScope: AccountScopeForSettlement(row.accountID.String),
			RequestID:    row.requestID,
			AttemptN:     int64(row.attemptN),
			ProviderID:   identity.providerID,
		}
		if !l.routesQueried[route] {
			l.routesQueried[route] = true
			routeKeys = append(routeKeys, route)
		}
		credit := recoveryCreditKey{row.requestID, row.attemptN, identity.providerID}
		if !l.creditsQueried[credit] {
			l.creditsQueried[credit] = true
			creditKeys = append(creditKeys, credit)
		}
	}
	if err := l.loadRoutes(ctx, q, routeKeys); err != nil {
		return nil, err
	}
	if err := l.loadCredits(ctx, q, creditKeys); err != nil {
		return nil, err
	}
	var evidenceIDs []int64
	for _, credit := range l.credits {
		if credit.quarantined == 1 || l.evidenceQueried[credit.id] {
			continue
		}
		l.evidenceQueried[credit.id] = true
		evidenceIDs = append(evidenceIDs, credit.id)
	}
	if err := l.loadEvidence(ctx, q, evidenceIDs); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *recoveryPrefilterLookups) loadIdentities(ctx context.Context, q settlementReceiptCreditSyncDB, rows []recoveryRequestRow) error {
	var args []any
	for _, row := range rows {
		key := recoveryIdentityKey{row.requestID, row.attemptN, row.assignedID}
		if l.identitiesQueried[key] {
			continue
		}
		l.identitiesQueried[key] = true
		args = append(args, key.requestID, key.attemptN, key.assignedID)
	}
	if len(args) == 0 {
		return nil
	}
	res, err := q.QueryContext(ctx, recoveryPrefilterIdentitySQL(recoveryValuesRows(len(args)/3, 3)), args...)
	if err != nil {
		return err
	}
	defer res.Close()
	for res.Next() {
		var key recoveryIdentityKey
		var identity recoveryIdentity
		if err := res.Scan(&key.requestID, &key.attemptN, &key.assignedID, &identity.providerID, &identity.configSnapshotID, &identity.reportedPrompt); err != nil {
			return err
		}
		l.identities[key] = identity
	}
	return res.Err()
}

func (l *recoveryPrefilterLookups) loadRoutes(ctx context.Context, q settlementReceiptCreditSyncDB, keys []SettlementReceiptIdentity) error {
	if len(keys) == 0 {
		return nil
	}
	args := make([]any, 0, 4*len(keys))
	for _, k := range keys {
		args = append(args, k.AccountScope, k.RequestID, k.AttemptN, k.ProviderID)
	}
	res, err := q.QueryContext(ctx, recoveryPrefilterRouteSQL(recoveryValuesRows(len(keys), 4)), args...)
	if err != nil {
		return err
	}
	defer res.Close()
	for res.Next() {
		var key SettlementReceiptIdentity
		var route recoveryRouteRow
		var routeJSON string
		if err := res.Scan(&key.AccountScope, &key.RequestID, &key.AttemptN, &key.ProviderID, &route.accountScope, &route.mode, &route.version, &routeJSON); err != nil {
			return err
		}
		route.mayBePoolManifest = routeSnapshotJSONMayBePoolManifest(routeJSON)
		l.routes[key] = route
	}
	return res.Err()
}

// routeSnapshotJSONMayBePoolManifest reports whether a route snapshot's JSON
// can load as a pool_manifest route. loadSettlementRouteSnapshotConn takes
// RouteSnapshot.ExpectedModelHashSource from this same JSON member, so a
// snapshot whose member decodes to anything else is never one; a snapshot
// that claims it, or whose JSON does not decode here, gets the full load.
func routeSnapshotJSONMayBePoolManifest(routeJSON string) bool {
	var member struct {
		ExpectedModelHashSource string `json:"expected_model_hash_source"`
	}
	if err := json.Unmarshal([]byte(routeJSON), &member); err != nil {
		return true
	}
	return member.ExpectedModelHashSource == ExpectedModelHashSourcePoolManifest
}

func (l *recoveryPrefilterLookups) loadCredits(ctx context.Context, q settlementReceiptCreditSyncDB, keys []recoveryCreditKey) error {
	if len(keys) == 0 {
		return nil
	}
	args := make([]any, 0, 3*len(keys))
	for _, k := range keys {
		args = append(args, k.requestID, k.attemptN, k.providerID)
	}
	res, err := q.QueryContext(ctx, recoveryPrefilterCreditSQL(recoveryValuesRows(len(keys), 3)), args...)
	if err != nil {
		return err
	}
	defer res.Close()
	for res.Next() {
		var key recoveryCreditKey
		var credit existingCreditRow
		dest := append([]any{&key.requestID, &key.attemptN, &key.providerID}, credit.scanDest()...)
		if err := res.Scan(dest...); err != nil {
			return err
		}
		l.credits[key] = credit
	}
	return res.Err()
}

func (l *recoveryPrefilterLookups) loadEvidence(ctx context.Context, q settlementReceiptCreditSyncDB, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	clause, args := recoveryIDClause(ids)
	if err := scanRecoveryRows(ctx, q, recoveryPrefilterOperatorSQL(clause), args, func(res *sql.Rows) error {
		var id int64
		var sum recoveryOperatorSum
		if err := res.Scan(&id, &sum.credits, &sum.rows); err != nil {
			return err
		}
		l.operatorSums[id] = sum
		return nil
	}); err != nil {
		return err
	}
	if err := scanRecoveryRows(ctx, q, recoveryPrefilterReceiptSQL(clause), args, func(res *sql.Rows) error {
		var id int64
		var usageJSON string
		if err := res.Scan(&id, &usageJSON); err != nil {
			return err
		}
		if prior, seen := l.receipts[id]; seen && prior != usageJSON {
			// Defensive: one verdict per credit key and the digest-bound
			// route join make this unreachable today. The single-row read
			// would take LIMIT 1 of these without an order; leave the choice
			// to the write path.
			l.receiptAmbiguous[id] = true
		}
		l.receipts[id] = usageJSON
		return nil
	}); err != nil {
		return err
	}
	return scanRecoveryRows(ctx, q, recoveryPrefilterArchivedSQL(clause), append(append([]any{}, args...), args...), func(res *sql.Rows) error {
		var id int64
		if err := res.Scan(&id); err != nil {
			return err
		}
		l.archived[id] = true
		return nil
	})
}

func scanRecoveryRows(ctx context.Context, q settlementReceiptCreditSyncDB, query string, args []any, scan func(*sql.Rows) error) error {
	res, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer res.Close()
	for res.Next() {
		if err := scan(res); err != nil {
			return err
		}
	}
	return res.Err()
}

// identity is lookupRecoveryProviderIdentityQueryer for a batch row; found
// is false where that read returns sql.ErrNoRows.
func (l *recoveryPrefilterLookups) identity(row recoveryRequestRow) (recoveryIdentity, bool) {
	key := recoveryIdentityKey{row.requestID, row.attemptN, row.assignedID}
	identity, ok := l.identities[key]
	return identity, ok && l.identitiesQueried[key]
}

// settlementPolicy is recoveredSettlementPolicyTx for a batch row; resolved
// is false for a key the batch did not query.
func (l *recoveryPrefilterLookups) settlementPolicy(id SettlementReceiptIdentity, accountID string) (string, string, string, bool) {
	if !l.routesQueried[id] {
		return "", "", "", false
	}
	route, ok := l.routes[id]
	hash, mode, version := settlementPolicyFromRoute(ok, route.accountScope, route.mode, route.version, accountID)
	return hash, mode, version, true
}

// poolManifestRoute is recoveredPoolManifestRouteQueryer for a batch row. It
// reads the full route snapshot (digest check included) only for a snapshot
// that can be a pool_manifest route; a missing snapshot, or one whose
// expected_model_hash_source is another value, is not one either way.
func (l *recoveryPrefilterLookups) poolManifestRoute(ctx context.Context, q settlementReceiptCreditSyncDB, id SettlementReceiptIdentity) (RouteSnapshot, string, bool) {
	route, ok := l.routes[id]
	if l.routesQueried[id] && (!ok || !route.mayBePoolManifest) {
		return RouteSnapshot{}, "", false
	}
	return recoveredPoolManifestRouteQueryer(ctx, q, id)
}

// inspectExistingCredit is inspectExistingCreditQueryer for a batch row.
func (l *recoveryPrefilterLookups) inspectExistingCredit(ctx context.Context, input HotPathInput, expected BilledRow) (int64, int64, int64, bool, bool, error, error) {
	key := recoveryCreditKey{input.RequestID, input.AttemptN, input.ProviderID}
	if !l.creditsQueried[key] {
		return 0, 0, 0, false, false, nil, errRecoveryPrefilterUnresolved
	}
	credit, ok := l.credits[key]
	if !ok {
		return 0, 0, 0, false, false, nil, nil
	}
	return inspectExistingCreditRow(ctx, l, credit, input, expected)
}

func (l *recoveryPrefilterLookups) operatorCredits(_ context.Context, requestCreditID int64) (sql.NullInt64, int64, error) {
	if !l.evidenceQueried[requestCreditID] {
		return sql.NullInt64{}, 0, errRecoveryPrefilterUnresolved
	}
	sum, ok := l.operatorSums[requestCreditID]
	if !ok {
		// COALESCE(SUM(...), 0), COUNT(*) over no rows.
		return sql.NullInt64{Int64: 0, Valid: true}, 0, nil
	}
	return sum.credits, sum.rows, nil
}

func (l *recoveryPrefilterLookups) receiptUsage(_ context.Context, requestCreditID int64) (string, bool, error) {
	if !l.evidenceQueried[requestCreditID] || l.receiptAmbiguous[requestCreditID] {
		return "", false, errRecoveryPrefilterUnresolved
	}
	usageJSON, ok := l.receipts[requestCreditID]
	return usageJSON, ok, nil
}

func (l *recoveryPrefilterLookups) evidenceArchived(_ context.Context, requestCreditID int64) (bool, error) {
	if !l.evidenceQueried[requestCreditID] {
		return false, errRecoveryPrefilterUnresolved
	}
	return l.archived[requestCreditID], nil
}

// cachedRecoverySnapshots is the prefilter's per-batch config snapshot
// cache: a batch's rows almost always share one or two snapshots, and each
// rate card is decoded once instead of once per row. It lives for one
// prefilter call (one read-only transaction), so it never outlives the
// snapshot it read.
type cachedRecoverySnapshots struct {
	q    snapshotQueryer
	byID map[int64]cachedRecoverySnapshot
	atTS map[string]int64
}

type cachedRecoverySnapshot struct {
	rewards    RewardsConfig
	multiplier int64
	share      int64
	err        error
}

func newCachedRecoverySnapshots(q snapshotQueryer) *cachedRecoverySnapshots {
	return &cachedRecoverySnapshots{q: q, byID: map[int64]cachedRecoverySnapshot{}, atTS: map[string]int64{}}
}

func (c *cachedRecoverySnapshots) snapshotByID(ctx context.Context, id int64) (RewardsConfig, int64, int64, error) {
	if v, ok := c.byID[id]; ok {
		return v.rewards, v.multiplier, v.share, v.err
	}
	rewards, multiplier, share, err := snapshotByIDQueryer(ctx, c.q, id)
	if err == nil || errors.Is(err, ErrNoSnapshot) {
		c.byID[id] = cachedRecoverySnapshot{rewards: rewards, multiplier: multiplier, share: share, err: err}
	}
	return rewards, multiplier, share, err
}

// snapshotAt selects the snapshot in effect at ts exactly as
// snapshotAtQueryer does (same WHERE and ORDER BY), then reads it through the
// id cache.
func (c *cachedRecoverySnapshots) snapshotAt(ctx context.Context, ts time.Time) (int64, RewardsConfig, int64, int64, error) {
	tsText := sqliteTimeText(ts)
	id, ok := c.atTS[tsText]
	if !ok {
		err := c.q.QueryRowContext(ctx, recoverySnapshotIDAtSQL, tsText).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, RewardsConfig{}, 0, 0, ErrNoSnapshot
		}
		if err != nil {
			return 0, RewardsConfig{}, 0, 0, err
		}
		c.atTS[tsText] = id
	}
	rewards, multiplier, share, err := c.snapshotByID(ctx, id)
	if err != nil {
		return 0, RewardsConfig{}, 0, 0, err
	}
	return id, rewards, multiplier, share, nil
}
