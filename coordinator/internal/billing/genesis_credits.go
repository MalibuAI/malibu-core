package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

const defaultGenesisBucketPause = 5 * time.Millisecond

// GenesisPaidCreditRow is one verified, non-self-dealing, buyer-paid credit row
// owned by billing (ADR-002) and consumed by Season 1 Genesis Points scoring.
type GenesisPaidCreditRow struct {
	ProviderID       string
	TSUTC            string
	PromptTokens     int64
	CompletionTokens int64
	ProviderCredits  int64
}

type genesisBillingTables struct {
	spec022PayableCredits         bool
	spec022QualifiedCredits       bool
	ledgerRequestCredits          bool
	requestLog                    bool
	prepaidHolds                  bool
	prepaidPayments               bool
	allowanceRequestSplits        bool
	allowanceGrants               bool
	routedBillingCharges          bool
	providerOwnership             bool
	providerPayoutAddrs           bool
	referralIssuers               bool
	referralRedemptions           bool
	accountGithubLinks            bool
	ledgerQuarantineResolutions   bool
	computeIntegrityEarningsHolds bool
	earningsRollupBuckets         bool
	earningsRollupState           bool
	genesisAuxGen                 bool
	genesisPHChanges              bool
	accountClosures               bool
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type genesisRawCreditCandidate struct {
	id     int64
	row    GenesisPaidCreditRow
	acctID string
}

type genesisSelfDealContext struct {
	providerOwners     map[string]int64
	ownerProviders     map[int64]map[string]bool
	providerPayoutKeys map[string]map[[2]string]struct{}
	ownerPayoutKeys    map[int64]map[[2]string]struct{}
	walletToProviders  map[string]map[string]struct{}
	referralAdj        map[string][]string
	buyerOwners        map[string]map[int64]struct{}
	buyerWallets       map[string]map[string]struct{}
	// closedOwners are closed accounts whose erased GitHub user owned a provider.
	closedOwners map[string]struct{}
}

type cachedGenesisHourBucket struct {
	rollupGen      int64
	rollupRowCount int64
	auxGen         int64
	staleAtUTC     string
	raw            []genesisRawCreditCandidate
}

type genesisHourGen struct {
	hour string
	gen  int64
	cnt  int64
}

// GenesisPaidCreditsCache incrementally refreshes Genesis paid credits on a
// per-UTC-hour granularity backed by provider_earnings_rollup_buckets +
// genesis_paid_credits_aux_gen trigger generations, MATERIALIZED delta cursors,
// PK-first hour queries, and in-memory self-dealing filtering.
type GenesisPaidCreditsCache struct {
	mu                      sync.Mutex
	readDB                  *sql.DB
	sinceUTC                time.Time
	epoch                   int64
	buckets                 map[string]cachedGenesisHourBucket
	lastPHSeq               int64
	lastAllowanceSplitRowID int64
	lastRoutedChargeID      int64
	internPool              map[string]string
	chunkPause              time.Duration
}

// NewGenesisPaidCreditsCache constructs a per-hour incremental cache for
// QueryGenesisPaidCredits lookups.
func NewGenesisPaidCreditsCache() *GenesisPaidCreditsCache {
	return &GenesisPaidCreditsCache{
		buckets:    make(map[string]cachedGenesisHourBucket),
		internPool: make(map[string]string),
		chunkPause: defaultGenesisBucketPause,
	}
}

func (c *GenesisPaidCreditsCache) resetLocked() {
	c.readDB = nil
	c.sinceUTC = time.Time{}
	c.epoch = 0
	c.buckets = make(map[string]cachedGenesisHourBucket)
	c.lastPHSeq = 0
	c.lastAllowanceSplitRowID = 0
	c.lastRoutedChargeID = 0
	c.internPool = make(map[string]string)
}

func (c *GenesisPaidCreditsCache) clearBucketsLocked() {
	c.buckets = make(map[string]cachedGenesisHourBucket)
	c.lastPHSeq = 0
	c.lastAllowanceSplitRowID = 0
	c.lastRoutedChargeID = 0
}

func (c *GenesisPaidCreditsCache) internLocked(s string) string {
	if existing, ok := c.internPool[s]; ok {
		return existing
	}
	if len(c.internPool) > 50000 {
		c.internPool = make(map[string]string)
	}
	c.internPool[s] = s
	return s
}

func beginGenesisReadTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

func hasCoreGenesisTables(flags genesisBillingTables) bool {
	return flags.spec022PayableCredits &&
		flags.requestLog &&
		flags.providerOwnership &&
		flags.providerPayoutAddrs &&
		flags.referralIssuers &&
		flags.referralRedemptions
}

var requiredGenesisCacheTriggers = []string{
	"trg_gpc_lrc_update",
	"trg_gpc_ph_insert",
	"trg_gpc_ph_update",
	"trg_gpc_ph_delete",
	"trg_gpc_rl_delete",
	"trg_gpc_rl_update",
}

// EnsureGenesisCreditCacheTriggers creates the auxiliary invalidation tables
// and triggers required for the per-hour GenesisPaidCreditsCache on writeDB.
// Safe to call on partial schemas: triggers are created only when their target
// tables and required columns exist, and stale triggers are dropped cleanly.
func EnsureGenesisCreditCacheTriggers(ctx context.Context, writeDB *sql.DB) error {
	if writeDB == nil {
		return nil
	}
	return retrySQLiteBusy(ctx, "genesis credit cache trigger migration", providerEarningsRollupMigrationBudget, time.Sleep, func() error {
		return ensureGenesisCreditCacheTriggersOnce(ctx, writeDB)
	})
}

func ensureGenesisCreditCacheTriggersOnce(ctx context.Context, writeDB *sql.DB) error {
	flags, err := inspectGenesisBillingTables(ctx, writeDB)
	if err != nil {
		return err
	}
	var hasReqLogCols bool
	if flags.requestLog {
		hasReqLogCols, err = hasGenesisRequestLogTriggerColumns(ctx, writeDB)
		if err != nil {
			return err
		}
	}

	type triggerDef struct{ name, ddl string }
	oldHour := earningsHourKeySQL("OLD.ts_utc")
	newHour := earningsHourKeySQL("NEW.ts_utc")
	creditHour := earningsHourKeySQL("c.ts_utc")

	var triggers []triggerDef
	if flags.ledgerRequestCredits {
		triggers = append(triggers, triggerDef{
			name: "trg_gpc_lrc_update",
			ddl: `CREATE TRIGGER trg_gpc_lrc_update AFTER UPDATE ON ledger_request_credits
WHEN OLD.prompt_tokens IS NOT NEW.prompt_tokens
  OR OLD.charged_prompt_tokens IS NOT NEW.charged_prompt_tokens
  OR OLD.completion_tokens IS NOT NEW.completion_tokens
  OR OLD.estimated_completion_tokens IS NOT NEW.estimated_completion_tokens
  OR OLD.rewards_excluded IS NOT NEW.rewards_excluded
  OR OLD.positive_verification_excluded IS NOT NEW.positive_verification_excluded
BEGIN
    INSERT INTO genesis_paid_credits_aux_gen(bucket_hour, gen)
    VALUES (` + oldHour + `, 1)
    ON CONFLICT(bucket_hour) DO UPDATE SET gen = gen + 1;
    INSERT INTO genesis_paid_credits_aux_gen(bucket_hour, gen)
    SELECT ` + newHour + `, 1
     WHERE ` + newHour + ` IS NOT ` + oldHour + `
    ON CONFLICT(bucket_hour) DO UPDATE SET gen = gen + 1;
END`,
		})
	}
	if flags.prepaidHolds {
		triggers = append(triggers,
			triggerDef{
				name: "trg_gpc_ph_insert",
				ddl: `CREATE TRIGGER trg_gpc_ph_insert AFTER INSERT ON prepaid_holds
BEGIN
    INSERT INTO genesis_paid_credits_ph_changes(account_id, external_request_id)
    VALUES (NEW.account_id, NEW.request_id);
    DELETE FROM genesis_paid_credits_ph_changes
     WHERE seq <= COALESCE((SELECT MAX(seq) FROM genesis_paid_credits_ph_changes), 0) - 10000;
END`,
			},
			triggerDef{
				name: "trg_gpc_ph_update",
				ddl: `CREATE TRIGGER trg_gpc_ph_update AFTER UPDATE ON prepaid_holds
WHEN OLD.status IS NOT NEW.status
  OR OLD.charged_credits IS NOT NEW.charged_credits
  OR OLD.after_credit_id IS NOT NEW.after_credit_id
  OR OLD.account_id IS NOT NEW.account_id
  OR OLD.request_id IS NOT NEW.request_id
BEGIN
    INSERT INTO genesis_paid_credits_ph_changes(account_id, external_request_id)
    VALUES (OLD.account_id, OLD.request_id);
    INSERT INTO genesis_paid_credits_ph_changes(account_id, external_request_id)
    SELECT NEW.account_id, NEW.request_id
     WHERE OLD.account_id IS NOT NEW.account_id OR OLD.request_id IS NOT NEW.request_id;
    DELETE FROM genesis_paid_credits_ph_changes
     WHERE seq <= COALESCE((SELECT MAX(seq) FROM genesis_paid_credits_ph_changes), 0) - 10000;
END`,
			},
			triggerDef{
				name: "trg_gpc_ph_delete",
				ddl: `CREATE TRIGGER trg_gpc_ph_delete AFTER DELETE ON prepaid_holds
BEGIN
    INSERT INTO genesis_paid_credits_ph_changes(account_id, external_request_id)
    VALUES (OLD.account_id, OLD.request_id);
    DELETE FROM genesis_paid_credits_ph_changes
     WHERE seq <= COALESCE((SELECT MAX(seq) FROM genesis_paid_credits_ph_changes), 0) - 10000;
END`,
			},
		)
	}
	if flags.ledgerRequestCredits && hasReqLogCols {
		triggers = append(triggers,
			triggerDef{
				name: "trg_gpc_rl_delete",
				ddl: `CREATE TRIGGER trg_gpc_rl_delete AFTER DELETE ON request_log
BEGIN
    INSERT INTO genesis_paid_credits_aux_gen(bucket_hour, gen)
    SELECT ` + creditHour + `, 1
      FROM ledger_request_credits c
     WHERE c.request_id = OLD.request_id
    ON CONFLICT(bucket_hour) DO UPDATE SET gen = gen + 1;
END`,
			},
			triggerDef{
				name: "trg_gpc_rl_update",
				ddl: `CREATE TRIGGER trg_gpc_rl_update AFTER UPDATE ON request_log
WHEN OLD.attempt_n IS NOT NEW.attempt_n
  OR OLD.owner_self_test IS NOT NEW.owner_self_test
  OR OLD.rewards_excluded IS NOT NEW.rewards_excluded
  OR OLD.account_id IS NOT NEW.account_id
  OR OLD.external_request_id IS NOT NEW.external_request_id
  OR OLD.request_id IS NOT NEW.request_id
BEGIN
    INSERT INTO genesis_paid_credits_aux_gen(bucket_hour, gen)
    SELECT ` + creditHour + `, 1
      FROM ledger_request_credits c
     WHERE c.request_id = OLD.request_id
    ON CONFLICT(bucket_hour) DO UPDATE SET gen = gen + 1;
    INSERT INTO genesis_paid_credits_aux_gen(bucket_hour, gen)
    SELECT ` + creditHour + `, 1
      FROM ledger_request_credits c
     WHERE c.request_id = NEW.request_id AND NEW.request_id IS NOT OLD.request_id
    ON CONFLICT(bucket_hour) DO UPDATE SET gen = gen + 1;
END`,
			},
		)
	}

	return sqliteutil.Transact(ctx, writeDB, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS genesis_paid_credits_aux_gen (
    bucket_hour TEXT PRIMARY KEY,
    gen INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS genesis_paid_credits_ph_changes (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    external_request_id TEXT NOT NULL
);`); err != nil {
			return err
		}
		for _, name := range requiredGenesisCacheTriggers {
			if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+name+`"`); err != nil {
				return err
			}
		}
		for _, t := range triggers {
			if _, err := conn.ExecContext(ctx, t.ddl); err != nil {
				return fmt.Errorf("create %s: %w", t.name, err)
			}
		}
		return nil
	})
}

func hasGenesisRequestLogTriggerColumns(ctx context.Context, q sqlQuerier) (bool, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(request_log)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		cols[strings.ToLower(strings.TrimSpace(name))] = true
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, req := range []string{
		"request_id", "attempt_n", "owner_self_test",
		"rewards_excluded", "account_id", "external_request_id",
	} {
		if !cols[req] {
			return false, nil
		}
	}
	return true, nil
}

// Query returns verified buyer-paid credit rows using cached immutable UTC-hour
// buckets refreshed incrementally by trigger generation and evaluated against live
// in-memory self-dealing rules on every call.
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
	if c.readDB != readDB || !c.sinceUTC.Equal(sinceUTC) {
		c.resetLocked()
		c.readDB = readDB
		c.sinceUTC = sinceUTC
	}

	sinceStr := ""
	if !sinceUTC.IsZero() {
		sinceStr = sqliteTimeText(sinceUTC)
	}

	metaTx, err := beginGenesisReadTx(ctx, readDB)
	if err != nil {
		return nil, err
	}
	metaRolledBack := false
	rollbackMeta := func() {
		if !metaRolledBack {
			_ = metaTx.Rollback()
			metaRolledBack = true
		}
	}
	defer rollbackMeta()

	flags, err := inspectGenesisBillingTables(ctx, metaTx)
	if err != nil {
		return nil, err
	}
	if !hasCoreGenesisTables(flags) {
		c.resetLocked()
		return nil, nil
	}

	rollupReady, epoch, err := isGenesisRollupCacheReady(ctx, metaTx, flags)
	if err != nil {
		return nil, err
	}

	if !rollupReady {
		c.clearBucketsLocked()
		c.epoch = 0
		scanned, err := queryGenesisRawCreditsWindow(ctx, metaTx, flags, sinceStr, "", c.internLocked)
		if err != nil {
			return nil, err
		}
		sdCtx, err := loadGenesisSelfDealContext(ctx, metaTx, flags)
		if err != nil {
			return nil, err
		}
		rollbackMeta()
		return filterGenesisSelfDealingBuckets(ctx, [][]genesisRawCreditCandidate{scanned}, sdCtx)
	}

	if c.epoch != epoch {
		c.clearBucketsLocked()
		c.epoch = epoch
	}

	var snapshotNow string
	if err := metaTx.QueryRowContext(ctx, `SELECT `+sqliteNowText).Scan(&snapshotNow); err != nil {
		return nil, err
	}

	startHour := ""
	if !sinceUTC.IsZero() {
		startHour = earningsHourKey(sinceUTC)
	}
	curHours, err := queryCurrentRollupHours(ctx, metaTx, startHour)
	if err != nil {
		return nil, err
	}
	auxHours, err := queryGenesisAuxGenMap(ctx, metaTx, startHour)
	if err != nil {
		return nil, err
	}

	if err := c.syncAuxInvalidationsLocked(ctx, metaTx, flags); err != nil {
		return nil, err
	}
	rollbackMeta()

	curHourSet := make(map[string]struct{}, len(curHours))
	var dirtyHours []genesisHourGen
	for _, h := range curHours {
		curHourSet[h.hour] = struct{}{}
		if !isValidEarningsHour(h.hour) {
			c.clearBucketsLocked()
			return c.queryFullFallbackLocked(ctx, readDB, sinceUTC)
		}
		b, ok := c.buckets[h.hour]
		if !ok || b.rollupGen != h.gen || b.rollupRowCount != h.cnt || b.auxGen != auxHours[h.hour] || (b.staleAtUTC != "" && snapshotNow >= b.staleAtUTC) {
			dirtyHours = append(dirtyHours, h)
		}
	}
	for h := range c.buckets {
		if _, ok := curHourSet[h]; !ok {
			delete(c.buckets, h)
		}
	}

	transientDirty := make(map[string][]genesisRawCreditCandidate)
	for i, h := range dirtyHours {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rawRows, bucket, cachedOK, err := c.refreshOneHourBucket(ctx, readDB, flags, sinceUTC, h.hour)
		if err != nil {
			return nil, err
		}
		if cachedOK {
			c.buckets[h.hour] = bucket
		} else {
			delete(c.buckets, h.hour)
			transientDirty[h.hour] = rawRows
		}
		if len(dirtyHours) > 1 && i < len(dirtyHours)-1 && c.chunkPause > 0 {
			timer := time.NewTimer(c.chunkPause)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}

	sdTx, err := beginGenesisReadTx(ctx, readDB)
	if err != nil {
		return nil, err
	}
	sdCtx, err := loadGenesisSelfDealContext(ctx, sdTx, flags)
	_ = sdTx.Rollback()
	if err != nil {
		return nil, err
	}

	sliceList := make([][]genesisRawCreditCandidate, 0, len(curHours))
	for _, h := range curHours {
		if raw, ok := transientDirty[h.hour]; ok {
			sliceList = append(sliceList, raw)
			continue
		}
		sliceList = append(sliceList, c.buckets[h.hour].raw)
	}
	return filterGenesisSelfDealingBuckets(ctx, sliceList, sdCtx)
}

func isGenesisRollupCacheReady(ctx context.Context, q sqlQuerier, flags genesisBillingTables) (bool, int64, error) {
	if !flags.ledgerRequestCredits || !flags.earningsRollupBuckets || !flags.earningsRollupState ||
		!flags.genesisAuxGen || !flags.genesisPHChanges {
		return false, 0, nil
	}
	var epoch, backfillComplete int64
	err := q.QueryRowContext(ctx, `
SELECT epoch, backfill_complete
  FROM provider_earnings_rollup_state
 WHERE id = 1`).Scan(&epoch, &backfillComplete)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, 0, nil
		}
		return false, 0, err
	}
	if backfillComplete != 1 {
		return false, 0, nil
	}
	var emptyBuckets int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_earnings_rollup_buckets WHERE bucket_hour = ''`).Scan(&emptyBuckets); err != nil {
		return false, 0, err
	}
	if emptyBuckets > 0 {
		return false, 0, nil
	}
	var emptyAuxBuckets int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM genesis_paid_credits_aux_gen WHERE bucket_hour = ''`).Scan(&emptyAuxBuckets); err != nil {
		return false, 0, err
	}
	if emptyAuxBuckets > 0 {
		return false, 0, nil
	}
	names := make([]any, 0, len(requiredGenesisCacheTriggers))
	for _, n := range requiredGenesisCacheTriggers {
		names = append(names, n)
	}
	var present int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name IN (`+sqlPlaceholders(len(names))+`)`,
		names...,
	).Scan(&present); err != nil {
		return false, 0, err
	}
	if present != len(requiredGenesisCacheTriggers) {
		return false, 0, nil
	}
	var reqLogIdx int
	if err := q.QueryRowContext(ctx, `
SELECT COUNT(*) FROM sqlite_master
 WHERE type='index'
   AND tbl_name='request_log'
   AND name IN ('idx_request_log_account_external_request_id', 'idx_request_log_external_request_id')`).Scan(&reqLogIdx); err != nil {
		return false, 0, err
	}
	return reqLogIdx > 0, epoch, nil
}

func (c *GenesisPaidCreditsCache) queryFullFallbackLocked(ctx context.Context, readDB *sql.DB, sinceUTC time.Time) ([]GenesisPaidCreditRow, error) {
	tx, err := beginGenesisReadTx(ctx, readDB)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	flags, err := inspectGenesisBillingTables(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !hasCoreGenesisTables(flags) {
		return nil, nil
	}
	sinceStr := ""
	if !sinceUTC.IsZero() {
		sinceStr = sqliteTimeText(sinceUTC)
	}
	scanned, err := queryGenesisRawCreditsWindow(ctx, tx, flags, sinceStr, "", c.internLocked)
	if err != nil {
		return nil, err
	}
	sdCtx, err := loadGenesisSelfDealContext(ctx, tx, flags)
	if err != nil {
		return nil, err
	}
	return filterGenesisSelfDealingBuckets(ctx, [][]genesisRawCreditCandidate{scanned}, sdCtx)
}

func (c *GenesisPaidCreditsCache) refreshOneHourBucket(
	ctx context.Context,
	readDB *sql.DB,
	flags genesisBillingTables,
	sinceUTC time.Time,
	hour string,
) ([]genesisRawCreditCandidate, cachedGenesisHourBucket, bool, error) {
	nextH, err := nextEarningsHour(hour)
	if err != nil {
		return nil, cachedGenesisHourBucket{}, false, err
	}
	loTS := earningsHourBoundary(hour)
	hiTS := earningsHourBoundary(nextH)
	if !sinceUTC.IsZero() && hour == earningsHourKey(sinceUTC) {
		if sinceStr := sqliteTimeText(sinceUTC); sinceStr > loTS {
			loTS = sinceStr
		}
	}

	var lastRows []genesisRawCreditCandidate
	for attempt := 0; attempt < providerEarningsRollupReadAttempts; attempt++ {
		tx, err := beginGenesisReadTx(ctx, readDB)
		if err != nil {
			return nil, cachedGenesisHourBucket{}, false, err
		}
		var snapNow string
		if err := tx.QueryRowContext(ctx, `SELECT `+sqliteNowText).Scan(&snapNow); err != nil {
			_ = tx.Rollback()
			return nil, cachedGenesisHourBucket{}, false, err
		}

		var bEpoch int64
		if err := tx.QueryRowContext(ctx, `SELECT epoch FROM provider_earnings_rollup_state WHERE id = 1`).Scan(&bEpoch); err != nil {
			_ = tx.Rollback()
			return nil, cachedGenesisHourBucket{}, false, err
		}
		if bEpoch != c.epoch {
			_ = tx.Rollback()
			c.clearBucketsLocked()
			return nil, cachedGenesisHourBucket{}, false, fmt.Errorf("genesis credit cache epoch changed during refresh (%d -> %d)", c.epoch, bEpoch)
		}

		var bGen, bCnt int64
		if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(SUM(gen), 0), COUNT(*)
  FROM provider_earnings_rollup_buckets
 WHERE bucket_hour = ?`, hour).Scan(&bGen, &bCnt); err != nil {
			_ = tx.Rollback()
			return nil, cachedGenesisHourBucket{}, false, err
		}

		var bAuxGen int64
		err = tx.QueryRowContext(ctx, `SELECT gen FROM genesis_paid_credits_aux_gen WHERE bucket_hour = ?`, hour).Scan(&bAuxGen)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			return nil, cachedGenesisHourBucket{}, false, err
		}

		nextMaturity := ""
		if flags.ledgerQuarantineResolutions {
			if err := tx.QueryRowContext(ctx, `
WITH target_ids AS MATERIALIZED (
    SELECT id
      FROM ledger_request_credits
     WHERE ts_utc >= ? AND ts_utc < ?
)
SELECT COALESCE(MIN(lqr.force_credit_matures_at_utc), '')
  FROM target_ids t
  CROSS JOIN ledger_quarantine_resolutions lqr
 WHERE lqr.request_credit_id = t.id
   AND lqr.resolution_kind = 'force_credit'
   AND lqr.force_credit_matures_at_utc IS NOT NULL
   AND lqr.force_credit_matures_at_utc > ?`, loTS, hiTS, snapNow).Scan(&nextMaturity); err != nil {
				_ = tx.Rollback()
				return nil, cachedGenesisHourBucket{}, false, err
			}
		}

		rawRows, err := queryGenesisRawCreditsWindow(ctx, tx, flags, loTS, hiTS, c.internLocked)
		if err != nil {
			_ = tx.Rollback()
			return nil, cachedGenesisHourBucket{}, false, err
		}

		var postNow string
		if err := tx.QueryRowContext(ctx, `SELECT `+sqliteNowText).Scan(&postNow); err != nil {
			_ = tx.Rollback()
			return nil, cachedGenesisHourBucket{}, false, err
		}
		_ = tx.Rollback()

		lastRows = rawRows
		if nextMaturity != "" && nextMaturity <= postNow {
			continue
		}
		return rawRows, cachedGenesisHourBucket{
			rollupGen:      bGen,
			rollupRowCount: bCnt,
			auxGen:         bAuxGen,
			staleAtUTC:     nextMaturity,
			raw:            rawRows,
		}, true, nil
	}
	return lastRows, cachedGenesisHourBucket{}, false, nil
}

func (c *GenesisPaidCreditsCache) syncAuxInvalidationsLocked(ctx context.Context, q sqlQuerier, flags genesisBillingTables) error {
	if flags.prepaidHolds && flags.genesisPHChanges {
		var maxSeq, minSeq int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE((SELECT MAX(seq) FROM genesis_paid_credits_ph_changes), 0), COALESCE((SELECT MIN(seq) FROM genesis_paid_credits_ph_changes), 0)`).Scan(&maxSeq, &minSeq); err != nil {
			return err
		}
		if len(c.buckets) > 0 {
			if maxSeq < c.lastPHSeq || (minSeq > 0 && c.lastPHSeq+1 < minSeq) {
				c.buckets = make(map[string]cachedGenesisHourBucket)
			} else if maxSeq > c.lastPHSeq {
				if err := invalidateHoursFromDeltaQuery(ctx, q, c.buckets, `
WITH changed AS MATERIALIZED (
    SELECT DISTINCT account_id, external_request_id
      FROM genesis_paid_credits_ph_changes
     WHERE seq > ?
)
SELECT DISTINCT COALESCE(`+earningsHourKeySQL("lrc.ts_utc")+`, '')
  FROM changed ch
  JOIN request_log rl
    ON rl.external_request_id = ch.external_request_id
   AND rl.account_id = ch.account_id
   AND rl.external_request_id IS NOT NULL
   AND rl.account_id IS NOT NULL
  JOIN ledger_request_credits lrc
    ON lrc.request_id = rl.request_id`, c.lastPHSeq); err != nil {
					return err
				}
			}
		}
		c.lastPHSeq = maxSeq
	}

	if flags.allowanceRequestSplits {
		var maxRowID int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid), 0) FROM allowance_request_splits`).Scan(&maxRowID); err != nil {
			return err
		}
		if len(c.buckets) > 0 {
			if maxRowID < c.lastAllowanceSplitRowID {
				c.buckets = make(map[string]cachedGenesisHourBucket)
			} else if maxRowID > c.lastAllowanceSplitRowID {
				if err := invalidateHoursFromDeltaQuery(ctx, q, c.buckets, `
WITH new_splits AS MATERIALIZED (
    SELECT request_id, attempt_n, provider_id
      FROM allowance_request_splits
     WHERE rowid > ?
)
SELECT DISTINCT COALESCE(`+earningsHourKeySQL("lrc.ts_utc")+`, '')
  FROM new_splits ns
  JOIN ledger_request_credits lrc
    ON lrc.request_id = ns.request_id
   AND lrc.attempt_n = ns.attempt_n
   AND lrc.provider_id = ns.provider_id`, c.lastAllowanceSplitRowID); err != nil {
					return err
				}
			}
		}
		c.lastAllowanceSplitRowID = maxRowID
	}

	if flags.routedBillingCharges {
		var maxChargeID int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(charge_id), 0) FROM routed_billing_charges`).Scan(&maxChargeID); err != nil {
			return err
		}
		if len(c.buckets) > 0 {
			if maxChargeID < c.lastRoutedChargeID {
				c.buckets = make(map[string]cachedGenesisHourBucket)
			} else if maxChargeID > c.lastRoutedChargeID {
				if err := invalidateHoursFromDeltaQuery(ctx, q, c.buckets, `
WITH new_charges AS MATERIALIZED (
    SELECT request_id
      FROM routed_billing_charges
     WHERE charge_id > ?
)
SELECT DISTINCT COALESCE(`+earningsHourKeySQL("lrc.ts_utc")+`, '')
  FROM new_charges nc
  JOIN ledger_request_credits lrc
    ON lrc.request_id = nc.request_id`, c.lastRoutedChargeID); err != nil {
					return err
				}
			}
		}
		c.lastRoutedChargeID = maxChargeID
	}
	return nil
}

func invalidateHoursFromDeltaQuery(
	ctx context.Context,
	q sqlQuerier,
	buckets map[string]cachedGenesisHourBucket,
	query string,
	afterID int64,
) error {
	rows, err := q.QueryContext(ctx, query, afterID)
	if err != nil {
		return err
	}
	var hours []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return err
		}
		hours = append(hours, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, h := range hours {
		if h == "" {
			for k := range buckets {
				delete(buckets, k)
			}
			return nil
		}
		delete(buckets, h)
	}
	return nil
}

func queryGenesisAuxGenMap(ctx context.Context, q sqlQuerier, startHour string) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, `
SELECT bucket_hour, gen
  FROM genesis_paid_credits_aux_gen
 WHERE bucket_hour >= ?`, startHour)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64)
	for rows.Next() {
		var h string
		var g int64
		if err := rows.Scan(&h, &g); err != nil {
			rows.Close()
			return nil, err
		}
		out[h] = g
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return out, nil
}

func queryCurrentRollupHours(ctx context.Context, q sqlQuerier, startHour string) ([]genesisHourGen, error) {
	rows, err := q.QueryContext(ctx, `
SELECT bucket_hour, SUM(gen), COUNT(*)
  FROM provider_earnings_rollup_buckets
 WHERE bucket_hour >= ?
 GROUP BY bucket_hour
 ORDER BY bucket_hour ASC`, startHour)
	if err != nil {
		return nil, err
	}
	var out []genesisHourGen
	for rows.Next() {
		var item genesisHourGen
		if err := rows.Scan(&item.hour, &item.gen, &item.cnt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return out, nil
}

func isValidEarningsHour(hour string) bool {
	if len(hour) != len(earningsHourLayout) {
		return false
	}
	t, err := time.Parse(earningsHourLayout, hour)
	if err != nil {
		return false
	}
	return t.UTC().Format(earningsHourLayout) == hour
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
	tx, err := beginGenesisReadTx(ctx, readDB)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	flags, err := inspectGenesisBillingTables(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Fail closed (matching AllowanceSelfDealing): if core billing or
	// self-dealing tables are absent, we cannot prove traffic is non-self-dealing, so earn 0.
	if !hasCoreGenesisTables(flags) {
		return nil, nil
	}

	sinceStr := ""
	if !sinceUTC.IsZero() {
		sinceStr = sqliteTimeText(sinceUTC)
	}
	scanned, err := queryGenesisRawCreditsWindow(ctx, tx, flags, sinceStr, "", nil)
	if err != nil {
		return nil, err
	}
	sdCtx, err := loadGenesisSelfDealContext(ctx, tx, flags)
	if err != nil {
		return nil, err
	}
	return filterGenesisSelfDealingBuckets(ctx, [][]genesisRawCreditCandidate{scanned}, sdCtx)
}

func loadGenesisSelfDealContext(ctx context.Context, q sqlQuerier, flags genesisBillingTables) (genesisSelfDealContext, error) {
	sdCtx := genesisSelfDealContext{
		providerOwners:     make(map[string]int64),
		ownerProviders:     make(map[int64]map[string]bool),
		providerPayoutKeys: make(map[string]map[[2]string]struct{}),
		ownerPayoutKeys:    make(map[int64]map[[2]string]struct{}),
		walletToProviders:  make(map[string]map[string]struct{}),
		referralAdj:        make(map[string][]string),
		buyerOwners:        make(map[string]map[int64]struct{}),
		buyerWallets:       make(map[string]map[string]struct{}),
		closedOwners:       make(map[string]struct{}),
	}
	if err := loadProviderOwners(ctx, q, sdCtx.providerOwners); err != nil {
		return genesisSelfDealContext{}, err
	}
	for pid, gid := range sdCtx.providerOwners {
		if sdCtx.ownerProviders[gid] == nil {
			sdCtx.ownerProviders[gid] = make(map[string]bool)
		}
		sdCtx.ownerProviders[gid][pid] = true
	}

	if err := loadProviderPayoutKeys(ctx, q, &sdCtx); err != nil {
		return genesisSelfDealContext{}, err
	}
	if err := loadReferralAdjacency(ctx, q, sdCtx.referralAdj); err != nil {
		return genesisSelfDealContext{}, err
	}
	if flags.allowanceGrants {
		if err := loadAccountGithubOwners(ctx, q, `SELECT DISTINCT account_id, github_user_id FROM allowance_grants WHERE github_user_id > 0 AND COALESCE(account_id, '') != ''`, sdCtx.buyerOwners); err != nil {
			return genesisSelfDealContext{}, err
		}
	}
	if flags.accountGithubLinks {
		if err := loadAccountGithubOwners(ctx, q, `SELECT DISTINCT account_id, github_user_id FROM account_github_links WHERE github_user_id > 0 AND COALESCE(account_id, '') != ''`, sdCtx.buyerOwners); err != nil {
			return genesisSelfDealContext{}, err
		}
	}
	if flags.accountClosures {
		if err := loadClosedProviderOwners(ctx, q, sdCtx.closedOwners); err != nil {
			return genesisSelfDealContext{}, err
		}
	}
	if flags.prepaidPayments {
		if err := loadAccountPayerWallets(ctx, q, sdCtx.buyerWallets); err != nil {
			return genesisSelfDealContext{}, err
		}
	}
	return sdCtx, nil
}

func queryGenesisRawCreditsWindow(
	ctx context.Context,
	q sqlQuerier,
	flags genesisBillingTables,
	loTS, hiTS string,
	intern func(string) string,
) ([]genesisRawCreditCandidate, error) {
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

	// Points follow qualified work; when a credit becomes payable to the
	// provider (SPEC-005 §7.9) does not matter here.
	creditsView := payableCreditsView
	if flags.spec022QualifiedCredits {
		creditsView = qualifiedCreditsView
	}
	var args []any
	var ctePrefix, fromClause, tsFilter string
	if flags.ledgerRequestCredits && loTS != "" && hiTS != "" {
		// Force SQLite to drive the query from primary keys in [loTS, hiTS) via
		// idx_lrc_recovery_ts_id, preventing the un-analyzed planner from
		// picking idx_lrc_quarantine and scanning the whole season.
		ctePrefix = `
WITH target_ids AS MATERIALIZED (
    SELECT id
      FROM ledger_request_credits
     WHERE ts_utc >= ? AND ts_utc < ?
)
`
		args = append(args, loTS, hiTS)
		fromClause = `
  FROM target_ids t
  JOIN ` + creditsView + ` lrc ON lrc.id = t.id`
	} else {
		fromClause = `
  FROM ` + creditsView + ` lrc`
		if loTS != "" {
			tsFilter += "\n   AND lrc.ts_utc >= ?"
			args = append(args, loTS)
		}
		if hiTS != "" {
			tsFilter += "\n   AND lrc.ts_utc < ?"
			args = append(args, hiTS)
		}
	}

	// Match each spec022_payable_request_credits row to AT MOST ONE request_log
	// row via exact attempt_n match (falling back to latest NULL-attempt legacy
	// row) so retried requests with multiple request_log rows are never
	// double-counted. Token counts use the billed amounts (charged_prompt_tokens
	// when present, and MIN(completion_tokens, estimated_completion_tokens) when
	// both are present) so inflated self-reported token counts cannot farm points.
	query := ctePrefix + `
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
       lrc.provider_credits` + fromClause + `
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
   AND lrc.provider_credits > 0` + tsFilter + `
   AND COALESCE(rl.owner_self_test, 0) = 0
   AND COALESCE(rl.rewards_excluded, 0) = 0
   AND COALESCE(rl.account_id, '') != ''
   AND lower(rl.account_id) NOT LIKE 'demo:%'` + allowanceExclusion + `
   AND (` + strings.Join(paidClauses, " OR ") + `)`

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}

	if intern == nil {
		localPool := make(map[string]string)
		intern = func(s string) string {
			if existing, ok := localPool[s]; ok {
				return existing
			}
			localPool[s] = s
			return s
		}
	}

	var scanned []genesisRawCreditCandidate
	for rows.Next() {
		var cand genesisRawCreditCandidate
		var promptTok, completionTok, provCredits sql.NullInt64
		if err := rows.Scan(
			&cand.id, &cand.row.ProviderID, &cand.acctID, &cand.row.TSUTC,
			&promptTok, &completionTok, &provCredits,
		); err != nil {
			rows.Close()
			return nil, err
		}
		cand.row.ProviderID = strings.TrimSpace(cand.row.ProviderID)
		cand.acctID = strings.TrimSpace(cand.acctID)
		if cand.row.ProviderID == "" || cand.acctID == "" || !provCredits.Valid || provCredits.Int64 <= 0 {
			continue
		}
		cand.row.ProviderID = intern(cand.row.ProviderID)
		cand.acctID = intern(cand.acctID)
		if promptTok.Valid && promptTok.Int64 > 0 {
			cand.row.PromptTokens = promptTok.Int64
		}
		if completionTok.Valid && completionTok.Int64 > 0 {
			cand.row.CompletionTokens = completionTok.Int64
		}
		cand.row.ProviderCredits = provCredits.Int64
		scanned = append(scanned, cand)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return scanned, nil
}

func filterGenesisSelfDealingBuckets(
	ctx context.Context,
	buckets [][]genesisRawCreditCandidate,
	sdCtx genesisSelfDealContext,
) ([]GenesisPaidCreditRow, error) {
	totalCap := 0
	for _, b := range buckets {
		totalCap += len(b)
	}
	out := make([]GenesisPaidCreditRow, 0, totalCap)
	pairMemo := make(map[[2]string]bool)
	ownerMemo := make(map[selfDealKey]bool)

	for _, b := range buckets {
		for _, cand := range b {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pair := [2]string{cand.row.ProviderID, cand.acctID}
			selfDealt, ok := pairMemo[pair]
			if !ok {
				selfDealt = isGenesisBuyerSelfDealingInMem(cand.row.ProviderID, cand.acctID, sdCtx, ownerMemo)
				pairMemo[pair] = selfDealt
			}
			if selfDealt {
				continue
			}
			out = append(out, cand.row)
		}
	}
	return out, nil
}

func isGenesisBuyerSelfDealingInMem(
	providerID, buyerAccountID string,
	sdCtx genesisSelfDealContext,
	ownerMemo map[selfDealKey]bool,
) bool {
	checkOwner := func(gid int64) bool {
		key := selfDealKey{githubUserID: gid, providerID: providerID}
		if dealt, ok := ownerMemo[key]; ok {
			return dealt
		}
		dealt := inMemOwnerSelfDealing(sdCtx, gid, providerID)
		ownerMemo[key] = dealt
		return dealt
	}

	// 0. The GitHub user of a closed account is erased, so self-dealing can no
	// longer be ruled out if that user owned a provider: fail closed.
	if _, closed := sdCtx.closedOwners[buyerAccountID]; closed {
		return true
	}

	// 1. Canonical billing self-dealing for GitHub-linked buyer accounts
	// (owned provider, shared payout wallet, or 8-hop referral cluster).
	for gid := range sdCtx.buyerOwners[buyerAccountID] {
		if checkOwner(gid) {
			return true
		}
	}

	// 2. Base deposit payer wallet matching ANY registered provider's payout
	// address: blocks direct wallet self-dealing, cross-provider shared-owner
	// self-dealing, and 8-hop referral-cluster self-dealing even for prepaid-only
	// buyers without a linked GitHub account.
	if bWallets := sdCtx.buyerWallets[buyerAccountID]; len(bWallets) > 0 {
		linkedProviders := make(map[string]bool)
		linkedOwners := make(map[int64]struct{})
		for w := range bWallets {
			for linkedPID := range sdCtx.walletToProviders[w] {
				if linkedPID == providerID {
					return true
				}
				linkedProviders[linkedPID] = true
				if gid := sdCtx.providerOwners[linkedPID]; gid > 0 {
					linkedOwners[gid] = struct{}{}
				}
			}
		}
		for gid := range linkedOwners {
			if _, already := sdCtx.buyerOwners[buyerAccountID][gid]; already {
				continue
			}
			if checkOwner(gid) {
				return true
			}
		}
		if len(linkedProviders) > 0 && inMemReferralClusterTouches(sdCtx.referralAdj, providerID, linkedProviders) {
			return true
		}
	}
	return false
}

func inMemOwnerSelfDealing(sdCtx genesisSelfDealContext, githubUserID int64, providerID string) bool {
	owned := sdCtx.ownerProviders[githubUserID]
	if owned[providerID] {
		return true
	}
	if len(owned) == 0 {
		return false
	}
	ownerKeys := sdCtx.ownerPayoutKeys[githubUserID]
	for k := range sdCtx.providerPayoutKeys[providerID] {
		if _, ok := ownerKeys[k]; ok {
			return true
		}
	}
	return inMemReferralClusterTouches(sdCtx.referralAdj, providerID, owned)
}

func inMemReferralClusterTouches(adj map[string][]string, providerID string, targets map[string]bool) bool {
	seen := map[string]bool{providerID: true}
	frontier := []string{providerID}
	for depth := 0; depth < selfDealReferralMaxDepth && len(frontier) > 0; depth++ {
		var next []string
		for _, id := range frontier {
			for _, n := range adj[id] {
				if targets[n] {
					return true
				}
				if seen[n] {
					continue
				}
				seen[n] = true
				if len(seen) > selfDealReferralMaxNodes {
					return true
				}
				next = append(next, n)
			}
		}
		frontier = next
	}
	return len(frontier) > 0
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

func inspectGenesisBillingTables(ctx context.Context, q sqlQuerier) (genesisBillingTables, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type IN ('table', 'view')`)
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
		spec022PayableCredits:         present[payableCreditsView],
		spec022QualifiedCredits:       present[qualifiedCreditsView],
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
		earningsRollupBuckets:         present["provider_earnings_rollup_buckets"],
		earningsRollupState:           present["provider_earnings_rollup_state"],
		genesisAuxGen:                 present["genesis_paid_credits_aux_gen"],
		genesisPHChanges:              present["genesis_paid_credits_ph_changes"],
		accountClosures:               present["account_closures"],
	}, nil
}

func loadProviderOwners(ctx context.Context, q sqlQuerier, out map[string]int64) error {
	rows, err := q.QueryContext(ctx, `SELECT provider_id, github_user_id FROM provider_ownership WHERE github_user_id > 0`)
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

func loadClosedProviderOwners(ctx context.Context, q sqlQuerier, out map[string]struct{}) error {
	rows, err := q.QueryContext(ctx, `SELECT account_id FROM account_closures WHERE owned_provider = 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var accountID string
		if err := rows.Scan(&accountID); err != nil {
			return err
		}
		out[accountID] = struct{}{}
	}
	return rows.Err()
}

func loadProviderPayoutWallets(ctx context.Context, q sqlQuerier, out map[string]map[string]struct{}) error {
	rows, err := q.QueryContext(ctx, `SELECT provider_id, lower(address) FROM provider_payout_addresses WHERE COALESCE(address, '') != ''`)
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

func loadProviderPayoutKeys(ctx context.Context, q sqlQuerier, sdCtx *genesisSelfDealContext) error {
	rows, err := q.QueryContext(ctx, `SELECT provider_id, chain, lower(address) FROM provider_payout_addresses WHERE COALESCE(address, '') != ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pid, chain, addr string
		if err := rows.Scan(&pid, &chain, &addr); err != nil {
			return err
		}
		pid = strings.TrimSpace(pid)
		addr = strings.TrimSpace(addr)
		if pid == "" || addr == "" {
			continue
		}
		if sdCtx.walletToProviders[addr] == nil {
			sdCtx.walletToProviders[addr] = make(map[string]struct{})
		}
		sdCtx.walletToProviders[addr][pid] = struct{}{}

		key := [2]string{chain, addr}
		if sdCtx.providerPayoutKeys[pid] == nil {
			sdCtx.providerPayoutKeys[pid] = make(map[[2]string]struct{})
		}
		sdCtx.providerPayoutKeys[pid][key] = struct{}{}

		if gid := sdCtx.providerOwners[pid]; gid > 0 {
			if sdCtx.ownerPayoutKeys[gid] == nil {
				sdCtx.ownerPayoutKeys[gid] = make(map[[2]string]struct{})
			}
			sdCtx.ownerPayoutKeys[gid][key] = struct{}{}
		}
	}
	return rows.Err()
}

func loadReferralAdjacency(ctx context.Context, q sqlQuerier, adj map[string][]string) error {
	rows, err := q.QueryContext(ctx, `
SELECT DISTINCT trim(ri.provider_id), trim(rr.provider_id)
  FROM referral_redemptions rr
  JOIN referral_issuers ri ON ri.issuer_id = rr.issuer_id
 WHERE ri.code_type = 'P'
   AND ri.provider_id IS NOT NULL AND trim(ri.provider_id) <> ''
   AND rr.provider_id IS NOT NULL AND trim(rr.provider_id) <> ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	seenEdges := make(map[[2]string]struct{})
	addEdge := func(u, v string) {
		k := [2]string{u, v}
		if _, ok := seenEdges[k]; ok {
			return
		}
		seenEdges[k] = struct{}{}
		adj[u] = append(adj[u], v)
	}
	for rows.Next() {
		var issuerPID, redeemedPID string
		if err := rows.Scan(&issuerPID, &redeemedPID); err != nil {
			return err
		}
		if issuerPID == "" || redeemedPID == "" {
			continue
		}
		addEdge(issuerPID, redeemedPID)
		addEdge(redeemedPID, issuerPID)
	}
	return rows.Err()
}

func loadAccountGithubOwners(ctx context.Context, q sqlQuerier, query string, out map[string]map[int64]struct{}) error {
	rows, err := q.QueryContext(ctx, query)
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

func loadAccountPayerWallets(ctx context.Context, q sqlQuerier, out map[string]map[string]struct{}) error {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT account_id, lower(payer) FROM prepaid_payments WHERE COALESCE(account_id, '') != '' AND COALESCE(payer, '') != ''`)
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
