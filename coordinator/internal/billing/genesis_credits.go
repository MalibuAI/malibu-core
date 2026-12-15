package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

const (
	defaultGenesisHotTailWindow        = 25 * time.Minute
	defaultGenesisFullReconcileInterval = 15 * time.Minute
	defaultGenesisReconcileChunkSize    = int64(5000)
	defaultGenesisChunkPause            = 10 * time.Millisecond
	genesisStartIDBackoff               = int64(1000)
)

// GenesisPaidCreditRow is one verified, non-self-dealing, buyer-paid credit row
// owned by billing (ADR-002) and consumed by Season 1 Genesis Points scoring.
type GenesisPaidCreditRow struct {
	ID               int64
	ProviderID       string
	TSUTC            string
	PromptTokens     int64
	CompletionTokens int64
	ProviderCredits  int64
}

type genesisBillingTables struct {
	spec022PayableCredits         bool
	ledgerRequestCredits          bool
	requestLog                    bool
	prepaidHolds                 bool
	prepaidPayments              bool
	allowanceRequestSplits       bool
	allowanceGrants              bool
	routedBillingCharges         bool
	providerOwnership            bool
	providerPayoutAddrs          bool
	referralIssuers              bool
	referralRedemptions          bool
	accountGithubLinks           bool
	ledgerQuarantineResolutions  bool
	computeIntegrityEarningsHolds bool
}

type genesisRawCreditCandidate struct {
	row    GenesisPaidCreditRow
	acctID string
}

type genesisSelfDealContext struct {
	providerOwners    map[string]int64
	walletToProviders map[string]map[string]struct{}
	buyerOwners       map[string]map[int64]struct{}
	buyerWallets      map[string]map[string]struct{}
}

// GenesisPaidCreditsCache incrementally refreshes Genesis paid credits by
// caching only immutable raw historical credits strictly older than the
// hot-tail window, scanning only lrc.id > freezeBoundaryID on fast ticks, and
// evaluating live self-dealing rules on every tick.
type GenesisPaidCreditsCache struct {
	mu                sync.Mutex
	initialized       bool
	sinceUTC          time.Time
	freezeBoundaryID  int64
	frozenRaw         []genesisRawCreditCandidate
	lastReconcileAt   time.Time
	lastOperatorFP    string
	hotTailWindow     time.Duration
	reconcileInterval time.Duration
	chunkSize         int64
	chunkPause        time.Duration
	nowFn             func() time.Time
}

// NewGenesisPaidCreditsCache constructs a bounded incremental cache for
// QueryGenesisPaidCredits lookups.
func NewGenesisPaidCreditsCache(nowFn func() time.Time) *GenesisPaidCreditsCache {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &GenesisPaidCreditsCache{
		hotTailWindow:     defaultGenesisHotTailWindow,
		reconcileInterval: defaultGenesisFullReconcileInterval,
		chunkSize:         defaultGenesisReconcileChunkSize,
		chunkPause:        defaultGenesisChunkPause,
		nowFn:             nowFn,
	}
}

func (c *GenesisPaidCreditsCache) resetLocked() {
	c.initialized = false
	c.sinceUTC = time.Time{}
	c.freezeBoundaryID = 0
	c.frozenRaw = nil
	c.lastReconcileAt = time.Time{}
	c.lastOperatorFP = ""
}

// Query returns verified buyer-paid credit rows using a frozen historical
// prefix combined with a live hot-tail query and live self-dealing filtering.
func (c *GenesisPaidCreditsCache) Query(ctx context.Context, readDB *sql.DB, sinceUTC time.Time) ([]GenesisPaidCreditRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if readDB == nil {
		c.resetLocked()
		return nil, nil
	}
	flags, err := inspectGenesisBillingTables(ctx, readDB)
	if err != nil {
		return nil, err
	}
	if !flags.spec022PayableCredits || !flags.requestLog ||
		!flags.providerOwnership || !flags.providerPayoutAddrs ||
		!flags.referralIssuers || !flags.referralRedemptions {
		c.resetLocked()
		return nil, nil
	}

	opFP, err := queryGenesisOperatorFingerprint(ctx, readDB, flags)
	if err != nil {
		return nil, err
	}

	nowFn := c.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	hotTail := c.hotTailWindow
	if hotTail <= 0 {
		hotTail = defaultGenesisHotTailWindow
	}
	reconcileEvery := c.reconcileInterval
	if reconcileEvery <= 0 {
		reconcileEvery = defaultGenesisFullReconcileInterval
	}
	chunkSize := c.chunkSize
	if chunkSize <= 0 {
		chunkSize = defaultGenesisReconcileChunkSize
	}

	needFull := !c.initialized ||
		!c.sinceUTC.Equal(sinceUTC) ||
		c.lastOperatorFP != opFP ||
		now.Sub(c.lastReconcileAt) >= reconcileEvery ||
		now.Before(c.lastReconcileAt)

	if !needFull {
		tailRaw, err := queryGenesisRawCreditsRange(ctx, readDB, flags, sinceUTC, c.freezeBoundaryID, 0)
		if err != nil {
			return nil, err
		}
		sdCtx, err := loadGenesisSelfDealContext(ctx, readDB, flags)
		if err != nil {
			return nil, err
		}
		combined := make([]genesisRawCreditCandidate, 0, len(c.frozenRaw)+len(tailRaw))
		combined = append(combined, c.frozenRaw...)
		combined = append(combined, tailRaw...)
		return filterGenesisSelfDealing(ctx, readDB, combined, sdCtx, now)
	}

	creditSourceTable := "spec022_payable_request_credits"
	if flags.ledgerRequestCredits {
		creditSourceTable = "ledger_request_credits"
	}

	var maxID int64
	if err := readDB.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM `+creditSourceTable).Scan(&maxID); err != nil {
		return nil, err
	}

	startAfterID := int64(0)
	if !sinceUTC.IsZero() {
		firstSeasonID, ok, err := findFirstCreditIDAtOrAfter(ctx, readDB, creditSourceTable, sinceUTC.UTC().Format(time.RFC3339))
		if err != nil {
			return nil, err
		}
		if !ok {
			c.initialized = true
			c.sinceUTC = sinceUTC
			c.freezeBoundaryID = maxID
			c.frozenRaw = nil
			c.lastReconcileAt = now
			c.lastOperatorFP = opFP
			return nil, nil
		}
		if firstSeasonID-1 > genesisStartIDBackoff {
			startAfterID = firstSeasonID - 1 - genesisStartIDBackoff
		}
	}

	var allRaw []genesisRawCreditCandidate
	for lo := startAfterID; lo < maxID; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hi := lo + chunkSize
		if hi > maxID {
			hi = maxID
		}
		chunk, err := queryGenesisRawCreditsRange(ctx, readDB, flags, sinceUTC, lo, hi)
		if err != nil {
			return nil, err
		}
		allRaw = append(allRaw, chunk...)
		lo = hi
		if lo < maxID && c.chunkPause > 0 {
			timer := time.NewTimer(c.chunkPause)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}

	liveTail, err := queryGenesisRawCreditsRange(ctx, readDB, flags, sinceUTC, maxID, 0)
	if err != nil {
		return nil, err
	}
	allRaw = append(allRaw, liveTail...)

	freezeCutoff := now.Add(-hotTail)
	freezeBoundaryID := maxID
	firstTailID, found, err := findFirstCreditIDAtOrAfter(ctx, readDB, creditSourceTable, freezeCutoff.UTC().Add(-time.Second).Format("2006-01-02T15:04:05"))
	if err != nil {
		return nil, err
	}
	if found && firstTailID-1 < freezeBoundaryID {
		freezeBoundaryID = firstTailID - 1
	}
	for _, cand := range allRaw {
		ts, ok := parseGenesisCreditTS(cand.row.TSUTC)
		if !ok || !ts.Before(freezeCutoff) {
			if cand.row.ID-1 < freezeBoundaryID {
				freezeBoundaryID = cand.row.ID - 1
			}
		}
	}
	if freezeBoundaryID < 0 {
		freezeBoundaryID = 0
	}

	frozenRaw := make([]genesisRawCreditCandidate, 0, len(allRaw))
	for _, cand := range allRaw {
		if cand.row.ID <= freezeBoundaryID {
			frozenRaw = append(frozenRaw, cand)
		}
	}

	sdCtx, err := loadGenesisSelfDealContext(ctx, readDB, flags)
	if err != nil {
		return nil, err
	}
	out, err := filterGenesisSelfDealing(ctx, readDB, allRaw, sdCtx, now)
	if err != nil {
		return nil, err
	}

	c.initialized = true
	c.sinceUTC = sinceUTC
	c.freezeBoundaryID = freezeBoundaryID
	c.frozenRaw = frozenRaw
	c.lastReconcileAt = now
	c.lastOperatorFP = opFP
	return out, nil
}

// QueryGenesisPaidCredits returns verified buyer-paid credit rows from
// spec022_payable_request_credits (preserving SPEC-022 payability including
// matured force_credit quarantine resolutions), safely coalescing NULL token
// counts (e.g. mid-stream disconnects using estimated_completion_tokens),
// deduplicated 1-to-1 against request_log attempts so retried requests are
// never double-counted, bounded to ts_utc >= sinceUTC when non-zero, and
// filtered via billing's canonical fail-closed self-dealing checks (ownership,
// payout wallets, payer wallets, and referral-cluster BFS).
//
// Callers MUST pass a read-only DB pool (billingReadDB) so periodic reads
// never contend with the single-connection request_log writer.
func QueryGenesisPaidCredits(ctx context.Context, readDB *sql.DB, sinceUTC time.Time) ([]GenesisPaidCreditRow, error) {
	if readDB == nil {
		return nil, nil
	}
	flags, err := inspectGenesisBillingTables(ctx, readDB)
	if err != nil {
		return nil, err
	}
	if !flags.spec022PayableCredits || !flags.requestLog {
		return nil, nil
	}
	// Fail closed (matching AllowanceSelfDealing): if core self-dealing tables
	// are absent, we cannot prove traffic is non-self-dealing, so earn 0.
	if !flags.providerOwnership || !flags.providerPayoutAddrs || !flags.referralIssuers || !flags.referralRedemptions {
		return nil, nil
	}

	scanned, err := queryGenesisRawCreditsRange(ctx, readDB, flags, sinceUTC, 0, 0)
	if err != nil {
		return nil, err
	}
	sdCtx, err := loadGenesisSelfDealContext(ctx, readDB, flags)
	if err != nil {
		return nil, err
	}
	return filterGenesisSelfDealing(ctx, readDB, scanned, sdCtx, time.Now())
}

func loadGenesisSelfDealContext(ctx context.Context, readDB *sql.DB, flags genesisBillingTables) (genesisSelfDealContext, error) {
	sdCtx := genesisSelfDealContext{
		providerOwners:    make(map[string]int64),
		walletToProviders: make(map[string]map[string]struct{}),
		buyerOwners:       make(map[string]map[int64]struct{}),
		buyerWallets:      make(map[string]map[string]struct{}),
	}
	if err := loadProviderOwners(ctx, readDB, sdCtx.providerOwners); err != nil {
		return genesisSelfDealContext{}, err
	}
	providerWallets := make(map[string]map[string]struct{})
	if err := loadProviderPayoutWallets(ctx, readDB, providerWallets); err != nil {
		return genesisSelfDealContext{}, err
	}
	for pid, wallets := range providerWallets {
		for w := range wallets {
			if sdCtx.walletToProviders[w] == nil {
				sdCtx.walletToProviders[w] = make(map[string]struct{})
			}
			sdCtx.walletToProviders[w][pid] = struct{}{}
		}
	}
	if flags.allowanceGrants {
		if err := loadAccountGithubOwners(ctx, readDB, `SELECT DISTINCT account_id, github_user_id FROM allowance_grants WHERE github_user_id > 0 AND COALESCE(account_id, '') != ''`, sdCtx.buyerOwners); err != nil {
			return genesisSelfDealContext{}, err
		}
	}
	if flags.accountGithubLinks {
		if err := loadAccountGithubOwners(ctx, readDB, `SELECT DISTINCT account_id, github_user_id FROM account_github_links WHERE github_user_id > 0 AND COALESCE(account_id, '') != ''`, sdCtx.buyerOwners); err != nil {
			return genesisSelfDealContext{}, err
		}
	}
	if flags.prepaidPayments {
		if err := loadAccountPayerWallets(ctx, readDB, sdCtx.buyerWallets); err != nil {
			return genesisSelfDealContext{}, err
		}
	}
	return sdCtx, nil
}

func queryGenesisRawCreditsRange(ctx context.Context, readDB *sql.DB, flags genesisBillingTables, sinceUTC time.Time, afterID, maxID int64) ([]genesisRawCreditCandidate, error) {
	var paidClauses []string
	if flags.prepaidHolds {
		paidClauses = append(paidClauses, `EXISTS (
			SELECT 1 FROM prepaid_holds ph
			 WHERE ph.account_id = rl.account_id
			   AND ph.request_id = rl.external_request_id
			   AND lrc.id > ph.after_credit_id
			   AND ph.status = 'charged'
			   AND ph.charged_credits > 0
		)`)
		// Operator-funded continuous buyer-runner & wholesale accounts (acct_ops_*)
		// settle directly into spec022_payable_request_credits without a prepaid_holds row.
		paidClauses = append(paidClauses, `(lower(rl.account_id) LIKE 'acct_ops_%' AND NOT EXISTS (
			SELECT 1 FROM prepaid_holds ph_any
			 WHERE ph_any.account_id = rl.account_id
			   AND ph_any.request_id = rl.external_request_id
		))`)
	} else {
		paidClauses = append(paidClauses, `lrc.provider_credits > 0`)
	}
	if flags.allowanceRequestSplits {
		paidClauses = append(paidClauses, `EXISTS (
			SELECT 1 FROM allowance_request_splits ars
			 WHERE ars.request_id = lrc.request_id
			   AND ars.attempt_n = lrc.attempt_n
			   AND ars.provider_id = lrc.provider_id
			   AND ars.funding = 'paid'
			   AND ars.paid_credits > 0
			   AND ars.rewards_excluded = 0
		)`)
	}
	if flags.routedBillingCharges {
		// Strictly scope routed_billing_charges to the SAME account_id and
		// internal request_id (never buyer-chosen external_request_id across accounts).
		paidClauses = append(paidClauses, `EXISTS (
			SELECT 1 FROM routed_billing_charges rbc
			 WHERE rbc.account_id = rl.account_id
			   AND rbc.request_id = rl.request_id
			   AND rbc.funding = 'prepaid'
			   AND rbc.gross_credits > 0
		)`)
	}
	if len(paidClauses) == 0 {
		return nil, nil
	}

	allowanceExclusion := ""
	if flags.allowanceRequestSplits {
		allowanceExclusion = `
   AND NOT EXISTS (
        SELECT 1 FROM allowance_request_splits ars_free
         WHERE ars_free.request_id = lrc.request_id
           AND ars_free.attempt_n = lrc.attempt_n
           AND ars_free.provider_id = lrc.provider_id
           AND ars_free.funding = 'allowance'
   )`
	}

	var args []any
	var extraFilters strings.Builder
	if !sinceUTC.IsZero() {
		extraFilters.WriteString("\n   AND lrc.ts_utc >= ?")
		args = append(args, sinceUTC.UTC().Format(time.RFC3339))
	}
	if afterID > 0 {
		extraFilters.WriteString("\n   AND lrc.id > ?")
		args = append(args, afterID)
	}
	if maxID > 0 {
		extraFilters.WriteString("\n   AND lrc.id <= ?")
		args = append(args, maxID)
	}

	// Match each spec022_payable_request_credits row to AT MOST ONE request_log
	// row via exact attempt_n match (falling back to latest NULL-attempt legacy
	// row) so retried requests with multiple request_log rows are never
	// double-counted. Token counts use the billed amounts (charged_prompt_tokens
	// when present, and MIN(completion_tokens, estimated_completion_tokens) when
	// both are present) so inflated self-reported token counts cannot farm points.
	query := `
SELECT lrc.id,
       lrc.provider_id,
       rl.account_id,
       lrc.ts_utc,
       CASE
           WHEN lrc.charged_prompt_tokens IS NOT NULL THEN lrc.charged_prompt_tokens
           ELSE COALESCE(lrc.prompt_tokens, 0)
       END,
       CASE
           WHEN lrc.completion_tokens IS NOT NULL AND lrc.estimated_completion_tokens IS NOT NULL
               THEN MIN(lrc.completion_tokens, lrc.estimated_completion_tokens)
           ELSE COALESCE(lrc.completion_tokens, lrc.estimated_completion_tokens, 0)
       END,
       lrc.provider_credits
  FROM spec022_payable_request_credits lrc
  JOIN request_log rl
    ON rl.id = (
        SELECT rl2.id
          FROM request_log rl2
         WHERE rl2.request_id = lrc.request_id
           AND (rl2.attempt_n = lrc.attempt_n OR rl2.attempt_n IS NULL)
         ORDER BY CASE WHEN rl2.attempt_n = lrc.attempt_n THEN 0 ELSE 1 END, rl2.id DESC
         LIMIT 1
    )
 WHERE COALESCE(lrc.fault_flag, 'none') = 'none'
   AND COALESCE(lrc.rewards_excluded, 0) = 0
   AND COALESCE(lrc.positive_verification_excluded, 0) = 0
   AND lrc.provider_credits > 0` + extraFilters.String() + `
   AND COALESCE(rl.owner_self_test, 0) = 0
   AND COALESCE(rl.rewards_excluded, 0) = 0
   AND COALESCE(rl.account_id, '') != ''
   AND lower(rl.account_id) NOT LIKE 'demo:%'` + allowanceExclusion + `
   AND (` + strings.Join(paidClauses, " OR ") + `)`

	rows, err := readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}

	poolStrings := make(map[string]string)
	intern := func(s string) string {
		if existing, ok := poolStrings[s]; ok {
			return existing
		}
		poolStrings[s] = s
		return s
	}

	var scanned []genesisRawCreditCandidate
	for rows.Next() {
		var r GenesisPaidCreditRow
		var acctID string
		var promptTok, completionTok, provCredits sql.NullInt64
		if err := rows.Scan(&r.ID, &r.ProviderID, &acctID, &r.TSUTC, &promptTok, &completionTok, &provCredits); err != nil {
			rows.Close()
			return nil, err
		}
		r.ProviderID = strings.TrimSpace(r.ProviderID)
		acctID = strings.TrimSpace(acctID)
		if r.ProviderID == "" || acctID == "" || !provCredits.Valid || provCredits.Int64 <= 0 {
			continue
		}
		r.ProviderID = intern(r.ProviderID)
		acctID = intern(acctID)
		if promptTok.Valid && promptTok.Int64 > 0 {
			r.PromptTokens = promptTok.Int64
		}
		if completionTok.Valid && completionTok.Int64 > 0 {
			r.CompletionTokens = completionTok.Int64
		}
		r.ProviderCredits = provCredits.Int64
		scanned = append(scanned, genesisRawCreditCandidate{row: r, acctID: acctID})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	// Release the SQLite connection BEFORE issuing nested self-dealing queries
	// so single-connection read pools never deadlock.
	rows.Close()
	return scanned, nil
}

func filterGenesisSelfDealing(
	ctx context.Context,
	readDB *sql.DB,
	scanned []genesisRawCreditCandidate,
	sdCtx genesisSelfDealContext,
	now time.Time,
) ([]GenesisPaidCreditRow, error) {
	// Reuse billing.Store's canonical fail-closed self-dealing engine
	// (ownership + shared payout wallet + 8-hop referral cluster BFS) on readDB.
	roStore := &Store{db: readDB}
	pairMemo := make(map[[2]string]bool)

	out := make([]GenesisPaidCreditRow, 0, len(scanned))
	for _, cand := range scanned {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pair := [2]string{cand.row.ProviderID, cand.acctID}
		selfDealt, ok := pairMemo[pair]
		if !ok {
			var err error
			selfDealt, err = isGenesisBuyerSelfDealing(
				ctx, roStore, cand.row.ProviderID, cand.acctID,
				sdCtx.buyerOwners, sdCtx.providerOwners, sdCtx.walletToProviders, sdCtx.buyerWallets, now,
			)
			if err != nil {
				return nil, err
			}
			pairMemo[pair] = selfDealt
		}
		if selfDealt {
			continue
		}
		out = append(out, cand.row)
	}
	return out, nil
}

func queryGenesisOperatorFingerprint(ctx context.Context, readDB *sql.DB, flags genesisBillingTables) (string, error) {
	var lqrCount, lqrMax, lqrMatured int64
	if flags.ledgerQuarantineResolutions {
		if err := readDB.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(MAX(id), 0),
       COALESCE(SUM(CASE
           WHEN resolution_kind = 'force_credit'
            AND force_credit_matures_at_utc IS NOT NULL
            AND force_credit_matures_at_utc <= strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
           THEN 1 ELSE 0 END), 0)
  FROM ledger_quarantine_resolutions`).Scan(&lqrCount, &lqrMax, &lqrMatured); err != nil {
			return "", err
		}
	}
	var ciehCount, ciehMax, ciehHeld int64
	if flags.computeIntegrityEarningsHolds {
		if err := readDB.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(MAX(id), 0),
       COALESCE(SUM(CASE WHEN status = 'held' THEN 1 ELSE 0 END), 0)
  FROM compute_integrity_earnings_holds`).Scan(&ciehCount, &ciehMax, &ciehHeld); err != nil {
			return "", err
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("lqr:%d:%d:%d|cieh:%d:%d:%d",
		lqrCount, lqrMax, lqrMatured, ciehCount, ciehMax, ciehHeld)))
	return hex.EncodeToString(sum[:]), nil
}

func findFirstCreditIDAtOrAfter(ctx context.Context, readDB *sql.DB, creditSourceTable, tsCutoff string) (int64, bool, error) {
	var id int64
	err := readDB.QueryRowContext(ctx,
		`SELECT id FROM `+creditSourceTable+` WHERE ts_utc >= ? ORDER BY ts_utc ASC, id ASC LIMIT 1`,
		tsCutoff,
	).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

func parseGenesisCreditTS(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// isGenesisBuyerSelfDealing delegates GitHub-owner, payout-wallet, and
// referral-cluster checks to billing.Store.allowanceSelfDealing (fail-closed on
// non-cancellation lookup errors, while propagating context cancellation so a
// cancelled refresh aborts instead of publishing a truncated leaderboard).
func isGenesisBuyerSelfDealing(
	ctx context.Context,
	roStore *Store,
	providerID, buyerAccountID string,
	buyerOwners map[string]map[int64]struct{},
	providerOwners map[string]int64,
	walletToProviders map[string]map[string]struct{},
	buyerWallets map[string]map[string]struct{},
	now time.Time,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	checkOwner := func(gid int64) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if dealt, ok := roStore.selfDealMemo.get(gid, providerID, now); ok {
			return dealt, nil
		}
		dealt, err := roStore.allowanceSelfDealing(ctx, gid, providerID)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		}
		roStore.selfDealMemo.put(gid, providerID, dealt, now)
		return dealt, nil
	}

	// 1. Canonical billing self-dealing for GitHub-linked buyer accounts
	// (owned provider, shared payout wallet, or 8-hop referral cluster).
	for gid := range buyerOwners[buyerAccountID] {
		dealt, err := checkOwner(gid)
		if err != nil || dealt {
			return dealt, err
		}
	}

	// 2. Base deposit payer wallet matching ANY registered provider's payout
	// address: blocks direct wallet self-dealing, cross-provider shared-owner
	// self-dealing, and 8-hop referral-cluster self-dealing even for prepaid-only
	// buyers without a linked GitHub account.
	if bWallets := buyerWallets[buyerAccountID]; len(bWallets) > 0 {
		linkedProviders := make(map[string]bool)
		linkedOwners := make(map[int64]struct{})
		for w := range bWallets {
			for linkedPID := range walletToProviders[w] {
				if linkedPID == providerID {
					return true, nil
				}
				linkedProviders[linkedPID] = true
				if gid := providerOwners[linkedPID]; gid > 0 {
					linkedOwners[gid] = struct{}{}
				}
			}
		}
		for gid := range linkedOwners {
			if _, already := buyerOwners[buyerAccountID][gid]; already {
				continue
			}
			dealt, err := checkOwner(gid)
			if err != nil || dealt {
				return dealt, err
			}
		}
		if len(linkedProviders) > 0 {
			touched, err := roStore.referralClusterTouches(ctx, providerID, linkedProviders)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return true, nil
			}
			if touched {
				return true, nil
			}
		}
	}
	return false, nil
}

// EffectiveGenesisTokens computes prompt-stuffing-resistant weighted tokens for one verified paid request.
func EffectiveGenesisTokens(promptTokens, completionTokens int64) float64 {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	cappedPrompt := math.Min(float64(promptTokens), float64(4*completionTokens+256))
	return float64(completionTokens) + 0.25*cappedPrompt
}

// ProvidersShareOwnerOrWallet returns canonical ownership and payout-wallet maps
// plus a fail-closed boolean indicating whether the underlying tables are present.
func ProvidersShareOwnerOrWallet(ctx context.Context, readDB *sql.DB) (map[string]int64, map[string]map[string]struct{}, bool, error) {
	owners := make(map[string]int64)
	wallets := make(map[string]map[string]struct{})
	if readDB == nil {
		return owners, wallets, false, nil
	}
	flags, err := inspectGenesisBillingTables(ctx, readDB)
	if err != nil {
		return owners, wallets, false, err
	}
	if !flags.providerOwnership || !flags.providerPayoutAddrs {
		return owners, wallets, false, nil
	}
	if err := loadProviderOwners(ctx, readDB, owners); err != nil {
		return owners, wallets, false, err
	}
	if err := loadProviderPayoutWallets(ctx, readDB, wallets); err != nil {
		return owners, wallets, false, err
	}
	return owners, wallets, true, nil
}

// ProvidersInSameReferralCluster runs billing's canonical fail-closed 8-hop
// provider-referral BFS to report whether providerID shares a referral cluster
// with any provider in targetProviders. Returns (true, nil) if referral tables
// are absent so callers fail closed.
func ProvidersInSameReferralCluster(ctx context.Context, readDB *sql.DB, providerID string, targetProviders map[string]bool) (bool, error) {
	if readDB == nil || strings.TrimSpace(providerID) == "" || len(targetProviders) == 0 {
		return false, nil
	}
	flags, err := inspectGenesisBillingTables(ctx, readDB)
	if err != nil {
		return true, err
	}
	if !flags.referralIssuers || !flags.referralRedemptions {
		return true, nil
	}
	roStore := &Store{db: readDB}
	return roStore.referralClusterTouches(ctx, strings.TrimSpace(providerID), targetProviders)
}

func inspectGenesisBillingTables(ctx context.Context, db *sql.DB) (genesisBillingTables, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type IN ('table', 'view')`)
	if err != nil {
		return genesisBillingTables{}, err
	}
	defer rows.Close()
	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return genesisBillingTables{}, err
		}
		present[strings.ToLower(strings.TrimSpace(name))] = true
	}
	if err := rows.Err(); err != nil {
		return genesisBillingTables{}, err
	}
	return genesisBillingTables{
		spec022PayableCredits:         present["spec022_payable_request_credits"],
		ledgerRequestCredits:          present["ledger_request_credits"],
		requestLog:                    present["request_log"],
		prepaidHolds:                  present["prepaid_holds"],
		prepaidPayments:               present["prepaid_payments"],
		allowanceRequestSplits:        present["allowance_request_splits"],
		allowanceGrants:               present["allowance_grants"],
		routedBillingCharges:          present["routed_billing_charges"],
		providerOwnership:             present["provider_ownership"],
		providerPayoutAddrs:           present["provider_payout_addresses"],
		referralIssuers:               present["referral_issuers"],
		referralRedemptions:           present["referral_redemptions"],
		accountGithubLinks:            present["account_github_links"],
		ledgerQuarantineResolutions:   present["ledger_quarantine_resolutions"],
		computeIntegrityEarningsHolds: present["compute_integrity_earnings_holds"],
	}, nil
}

func loadProviderOwners(ctx context.Context, db *sql.DB, out map[string]int64) error {
	rows, err := db.QueryContext(ctx, `SELECT provider_id, github_user_id FROM provider_ownership WHERE github_user_id > 0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pid string
		var gid int64
		if err := rows.Scan(&pid, &gid); err != nil {
			return err
		}
		if pid = strings.TrimSpace(pid); pid != "" {
			out[pid] = gid
		}
	}
	return rows.Err()
}

func loadProviderPayoutWallets(ctx context.Context, db *sql.DB, out map[string]map[string]struct{}) error {
	rows, err := db.QueryContext(ctx, `SELECT provider_id, lower(address) FROM provider_payout_addresses WHERE COALESCE(address, '') != ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pid, addr string
		if err := rows.Scan(&pid, &addr); err != nil {
			return err
		}
		pid = strings.TrimSpace(pid)
		addr = strings.TrimSpace(addr)
		if pid == "" || addr == "" {
			continue
		}
		if out[pid] == nil {
			out[pid] = make(map[string]struct{})
		}
		out[pid][addr] = struct{}{}
	}
	return rows.Err()
}

func loadAccountGithubOwners(ctx context.Context, db *sql.DB, q string, out map[string]map[int64]struct{}) error {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var acct string
		var gid int64
		if err := rows.Scan(&acct, &gid); err != nil {
			return err
		}
		acct = strings.TrimSpace(acct)
		if acct == "" || gid <= 0 {
			continue
		}
		if out[acct] == nil {
			out[acct] = make(map[int64]struct{})
		}
		out[acct][gid] = struct{}{}
	}
	return rows.Err()
}

func loadAccountPayerWallets(ctx context.Context, db *sql.DB, out map[string]map[string]struct{}) error {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT account_id, lower(payer) FROM prepaid_payments WHERE COALESCE(account_id, '') != '' AND COALESCE(payer, '') != ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var acct, payer string
		if err := rows.Scan(&acct, &payer); err != nil {
			return err
		}
		acct = strings.TrimSpace(acct)
		payer = strings.TrimSpace(payer)
		if acct == "" || payer == "" {
			continue
		}
		if out[acct] == nil {
			out[acct] = make(map[string]struct{})
		}
		out[acct][payer] = struct{}{}
	}
	return rows.Err()
}
