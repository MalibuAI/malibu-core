package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Nonstop use of a Pass (SPEC-005 §2.1l). Once per closed UTC day the rule
// looks at how many hours each live Pass was in use. Nonstop days in a row move
// the Pass to the soft pace; calm days in a row move it back. The rule only
// ever sets soft or undoes its own soft: it never sets deep, never stops a
// renewal, never revokes and never refunds.

const (
	passPaceSourceNonstop  = "nonstop"
	passPaceSourceScorer   = "scorer"
	passPaceSourceOperator = "operator"

	PassNonstopActionNone    = "none"
	PassNonstopActionSlow    = "slow"
	PassNonstopActionRepeat  = "slow_repeat" // detected again inside repeat_window_days
	PassNonstopActionRelease = "release"
	PassNonstopActionExempt  = "exempt" // would have been slowed, but is exempt

	// passNonstopCloseDelay leaves time for requests admitted before midnight
	// to close, because usage is booked on the hour of admission.
	passNonstopCloseDelay = 30 * time.Minute
	// passNonstopNoticeMaxAge bounds the slowdown email: after a longer outage
	// it would come too late to be useful.
	passNonstopNoticeMaxAge  = 3 * 24 * time.Hour
	passNonstopKeepDays      = 90
	passNonstopPageSize      = 200
	maxPassNonstopNoticeRows = 500
	maxPassExemption         = 366 * 24 * time.Hour
)

// pass_paced_hourly counts requests that the slow lane refused. It is separate
// from pass_usage_hourly, which holds served requests and feeds every cap.
// pass_pace_events is the history of every pace change; its newest row for a
// subscription says who owns the present pace.
const passNonstopSchema = `
CREATE TABLE IF NOT EXISTS pass_paced_hourly (
    account_id TEXT NOT NULL,
    hour_bucket_ms INTEGER NOT NULL,
    refused_requests INTEGER NOT NULL DEFAULT 0 CHECK(refused_requests >= 0),
    PRIMARY KEY(account_id, hour_bucket_ms)
);
CREATE TABLE IF NOT EXISTS pass_pace_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    stripe_subscription_id TEXT NOT NULL,
    source TEXT NOT NULL CHECK(source IN ('nonstop','scorer','operator')),
    from_pace TEXT NOT NULL CHECK(from_pace IN ('none','soft','deep')),
    to_pace TEXT NOT NULL CHECK(to_pace IN ('none','soft','deep') AND (source <> 'nonstop' OR to_pace <> 'deep')),
    is_repeat INTEGER NOT NULL DEFAULT 0 CHECK(is_repeat IN (0,1)),
    reason TEXT NOT NULL CHECK(reason <> ''),
    created_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pass_pace_events_sub ON pass_pace_events(stripe_subscription_id, id);
CREATE INDEX IF NOT EXISTS idx_pass_pace_events_account ON pass_pace_events(account_id, source, created_at_ms);
CREATE INDEX IF NOT EXISTS idx_pass_pace_events_nonstop ON pass_pace_events(created_at_ms) WHERE source = 'nonstop' AND to_pace = 'soft';
CREATE TRIGGER IF NOT EXISTS pass_pace_events_no_update
BEFORE UPDATE ON pass_pace_events BEGIN SELECT RAISE(ABORT, 'pass_pace_events is append-only'); END;
CREATE TRIGGER IF NOT EXISTS pass_pace_events_no_delete
BEFORE DELETE ON pass_pace_events BEGIN SELECT RAISE(ABORT, 'pass_pace_events is append-only'); END;

CREATE TABLE IF NOT EXISTS pass_nonstop_days (
    account_id TEXT NOT NULL,
    day_start_ms INTEGER NOT NULL,
    stripe_subscription_id TEXT NOT NULL,
    tier TEXT NOT NULL,
    mode TEXT NOT NULL CHECK(mode IN ('dry_run','enforce')),
    action TEXT NOT NULL CHECK(action IN ('none','slow','slow_repeat','release','exempt')),
    active_hours INTEGER NOT NULL,
    activity_hours INTEGER NOT NULL,
    requests INTEGER NOT NULL,
    refused_requests INTEGER NOT NULL,
    fair_use_units INTEGER NOT NULL,
    rolling_active_hours INTEGER NOT NULL,
    rolling_match INTEGER NOT NULL CHECK(rolling_match IN (0,1)),
    evaluated_at_ms INTEGER NOT NULL,
    PRIMARY KEY(account_id, day_start_ms)
);

CREATE TABLE IF NOT EXISTS pass_nonstop_exemptions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    until_ms INTEGER NOT NULL,
    note TEXT NOT NULL CHECK(note <> ''),
    created_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pass_nonstop_exemptions_account ON pass_nonstop_exemptions(account_id, id);
CREATE TRIGGER IF NOT EXISTS pass_nonstop_exemptions_no_update
BEFORE UPDATE ON pass_nonstop_exemptions BEGIN SELECT RAISE(ABORT, 'pass_nonstop_exemptions is append-only'); END;
CREATE TRIGGER IF NOT EXISTS pass_nonstop_exemptions_no_delete
BEFORE DELETE ON pass_nonstop_exemptions BEGIN SELECT RAISE(ABORT, 'pass_nonstop_exemptions is append-only'); END;
`

func (s *Store) ensurePassNonstopTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, passNonstopSchema); err != nil {
		return fmt.Errorf("pass nonstop schema: %w", err)
	}
	return nil
}

// errPassPacedSlotsBusy is ErrPassSlotsBusy under the slow lane's single slot.
var errPassPacedSlotsBusy = fmt.Errorf("%w while paced", ErrPassSlotsBusy)

type passHourKey struct {
	accountID string
	bucketMs  int64
}

// passPacedCounter collects refusals in memory. A refusal rolls its admission
// back, and a loop can cause many, so they are not written one by one.
type passPacedCounter struct {
	mu     sync.Mutex
	counts map[passHourKey]int64
}

func (c *passPacedCounter) add(k passHourKey, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = map[passHourKey]int64{}
	}
	c.counts[k] += n
}

func (c *passPacedCounter) take() map[passHourKey]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.counts
	c.counts = nil
	return out
}

// notePassPacedRefusal counts err when the slow lane refused the request.
func (s *Store) notePassPacedRefusal(err error, accountID string, now time.Time) {
	if err == nil || (!errors.Is(err, ErrPassSlowLanePaced) && !errors.Is(err, errPassPacedSlotsBusy)) {
		return
	}
	if p := s.passCfg.Load(); p == nil || !p.AbusePacing.Nonstop.On() {
		return
	}
	s.passPaced.add(passHourKey{accountID, unlimitedHourBucketMs(utcNow(now).UnixMilli())}, 1)
}

// flushPassPacedRefusals stores the refusals counted since the last flush.
// Counts that could not be stored are kept for the next one.
func (s *Store) flushPassPacedRefusals(ctx context.Context) error {
	counts := s.passPaced.take()
	var errs []error
	for k, n := range counts {
		err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_paced_hourly (account_id, hour_bucket_ms, refused_requests) VALUES (?, ?, ?)
ON CONFLICT(account_id, hour_bucket_ms) DO UPDATE SET
    refused_requests = pass_paced_hourly.refused_requests + excluded.refused_requests`, k.accountID, k.bucketMs, n); err != nil {
				return err
			}
			_, err := conn.ExecContext(ctx, `
DELETE FROM pass_paced_hourly
 WHERE rowid IN (
     SELECT rowid FROM pass_paced_hourly
      WHERE account_id = ? AND hour_bucket_ms < ?
      LIMIT 64
 )`, k.accountID, k.bucketMs-60*passDayMs)
			return err
		})
		if err != nil {
			s.passPaced.add(k, n)
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("pass nonstop: store paced refusals: %w", err)
	}
	return nil
}

// PassNonstopDecision is the result for one Pass on one UTC day.
type PassNonstopDecision struct {
	AccountID          string
	SubscriptionID     string
	Tier               string
	DayStartMs         int64
	DryRun             bool
	Action             string
	ActiveHours        int   // hours with enough served requests
	ActivityHours      int   // the same, counting paced refusals too
	Requests           int64 // served
	Refused            int64 // refused by the slow lane
	Units              int64
	RollingActiveHours int // most active hours in any rolling window that ends on the day
	RollingMatch       bool
}

// PassNonstopRun reports one call of RunPassNonstop.
type PassNonstopRun struct {
	Evaluated int
	Decisions []PassNonstopDecision // those with an action or a rolling match
}

// passNonstopMode is the mode in force. Without the slow lane the rule could
// only write and email about a pace that has no effect, so it does not enforce.
func passNonstopMode(cfg config.PassPlanConfig) string {
	n := cfg.AbusePacing.Nonstop
	switch {
	case !n.On():
		return config.PassNonstopOff
	case n.Mode == config.PassNonstopEnforce && cfg.AbusePacing.Enabled:
		return config.PassNonstopEnforce
	default:
		return config.PassNonstopDryRun
	}
}

const passNonstopSubsSQL = `
SELECT id, account_id FROM pass_subscriptions
 WHERE id > ? AND status IN (` + passLiveStatusSQL + `) AND current_period_end_ms > ?
 ORDER BY id LIMIT ?`

// RunPassNonstop stores the paced refusals counted so far and, once per closed
// UTC day, applies the nonstop rule to every live Pass. It is safe to call often
// and from more than one coordinator: a day is decided once per account.
func (s *Store) RunPassNonstop(ctx context.Context, now time.Time) (PassNonstopRun, error) {
	var run PassNonstopRun
	now = utcNow(now)
	flushErr := s.flushPassPacedRefusals(ctx)
	cfg := s.PassPlanConfig()
	mode := passNonstopMode(cfg)
	if mode == config.PassNonstopOff {
		return run, flushErr
	}
	today := now.Add(-passNonstopCloseDelay).UnixMilli()
	day := today - today%passDayMs - passDayMs
	if flushErr != nil || s.passNonstopDone.Load() == day {
		return run, flushErr
	}
	var errs []error
	for afterID := int64(0); ; {
		subs, err := s.passNonstopPage(ctx, afterID, now.UnixMilli())
		if err != nil {
			return run, errors.Join(append(errs, err)...)
		}
		for _, sub := range subs {
			afterID = sub.ID
			d, evaluated, err := s.evaluatePassNonstop(ctx, cfg, mode, sub.ID, sub.AccountID, day, now)
			if ctx.Err() != nil {
				return run, errors.Join(append(errs, ctx.Err())...)
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !evaluated {
				continue
			}
			run.Evaluated++
			if d.Action != PassNonstopActionNone || d.RollingMatch {
				run.Decisions = append(run.Decisions, d)
			}
		}
		if len(subs) < passNonstopPageSize {
			break
		}
	}
	if len(errs) == 0 {
		s.passNonstopDone.Store(day)
	}
	return run, errors.Join(errs...)
}

func (s *Store) passNonstopPage(ctx context.Context, afterID, nowMs int64) ([]PassSubscriptionRow, error) {
	rows, err := s.db.QueryContext(ctx, passNonstopSubsSQL, afterID, nowMs, passNonstopPageSize)
	if err != nil {
		return nil, fmt.Errorf("pass nonstop: list subscriptions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PassSubscriptionRow
	for rows.Next() {
		var r PassSubscriptionRow
		if err := rows.Scan(&r.ID, &r.AccountID); err != nil {
			return nil, fmt.Errorf("pass nonstop: scan subscription: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type passHourUse struct{ served, refused, units int64 }

const (
	passNonstopServedSQL = `
SELECT hour_bucket_ms, requests, fair_use_units FROM pass_usage_hourly
 WHERE account_id = ? AND hour_bucket_ms >= ? AND hour_bucket_ms < ? LIMIT ?`
	passNonstopRefusedSQL = `
SELECT hour_bucket_ms, refused_requests, 0 FROM pass_paced_hourly
 WHERE account_id = ? AND hour_bucket_ms >= ? AND hour_bucket_ms < ? LIMIT ?`
)

// passHoursQ returns one entry for each hour from startMs.
func passHoursQ(ctx context.Context, q allowanceDB, accountID string, startMs int64, days int) ([]passHourUse, error) {
	hours := make([]passHourUse, days*24)
	for i, query := range []string{passNonstopServedSQL, passNonstopRefusedSQL} {
		rows, err := q.QueryContext(ctx, query, accountID, startMs, startMs+int64(days)*passDayMs, len(hours))
		if err != nil {
			return nil, fmt.Errorf("pass nonstop: read hours: %w", err)
		}
		for rows.Next() {
			var bucket, requests, units int64
			if err := rows.Scan(&bucket, &requests, &units); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("pass nonstop: scan hour: %w", err)
			}
			h := &hours[(bucket-startMs)/passHourMs]
			if i == 0 {
				h.served, h.units = requests, units
			} else {
				h.refused = requests
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("pass nonstop: iterate hours: %w", err)
		}
	}
	return hours, nil
}

// passNonstopUse sums up the hours that end with the evaluated day.
type passNonstopUse struct {
	PassNonstopDecision
	nonstopDays int // days in a row, back from the evaluated one, of nonstop use
	calmDays    int // the same for days below the limit, refusals included
}

func summarizePassHours(n config.PassNonstopConfig, minUnits int64, hours []passHourUse) passNonstopUse {
	var out passNonstopUse
	days := len(hours) / 24
	nonstop, calm := true, true
	for back := 0; back < days; back++ {
		var active, activity int
		var requests, refused, units int64
		for _, h := range hours[(days-back-1)*24 : (days-back)*24] {
			if h.served >= n.MinRequestsPerHour {
				active++
			}
			if h.served+h.refused >= n.MinRequestsPerHour {
				activity++
			}
			requests, refused, units = requests+h.served, refused+h.refused, saturatingAddInt64(units, h.units)
		}
		if back == 0 {
			out.ActiveHours, out.ActivityHours = active, activity
			out.Requests, out.Refused, out.Units = requests, refused, units
		}
		if nonstop = nonstop && active >= n.MinActiveHours && units >= minUnits; nonstop {
			out.nonstopDays++
		}
		// No minimum usage here: a loop whose requests are mostly refused uses little.
		if calm = calm && activity < n.MinActiveHours; calm {
			out.calmDays++
		}
	}
	if n.RollingHours > 0 {
		for end := len(hours) - 23; end <= len(hours); end++ {
			active := 0
			for _, h := range hours[max(end-n.RollingHours, 0):end] {
				if h.served >= n.MinRequestsPerHour {
					active++
				}
			}
			out.RollingActiveHours = max(out.RollingActiveHours, active)
		}
		out.RollingMatch = out.RollingActiveHours >= n.RollingMinActiveHours
	}
	return out
}

// passPaceState is what earlier decisions mean for the evaluated day.
type passPaceState struct {
	pace          string
	source        string // of the newest pace change; empty without one
	changedMs     int64
	exemptUntilMs int64
	recentSlow    bool // the rule already slowed the account inside the repeat window
}

func decidePassNonstop(n config.PassNonstopConfig, use passNonstopUse, st passPaceState, day int64) string {
	// daysSince counts the days up to the evaluated one that started at or after ms.
	daysSince := func(ms int64) int {
		if ms > day {
			return 0
		}
		return int((day-ms)/passDayMs) + 1
	}
	changed := st.changedMs
	if st.source == passPaceSourceNonstop {
		// The rule acts just after midnight, so the day it acts on counts in full.
		changed -= changed % passDayMs
	}
	switch st.pace {
	case PassAbusePaceSoft:
		if st.source == passPaceSourceNonstop && min(use.calmDays, daysSince(changed)) >= n.ReleaseDays {
			return PassNonstopActionRelease
		}
	case PassAbusePaceNone:
		// Use before the last change was already judged, by the rule or by a person.
		if min(use.nonstopDays, daysSince(changed)) < n.ConsecutiveDays {
			break
		}
		switch {
		case daysSince(st.exemptUntilMs) < n.ConsecutiveDays:
			return PassNonstopActionExempt
		case st.recentSlow:
			return PassNonstopActionRepeat
		default:
			return PassNonstopActionSlow
		}
	}
	return PassNonstopActionNone
}

const (
	passPaceOwnerSQL = `
SELECT source, created_at_ms FROM pass_pace_events WHERE stripe_subscription_id = ? ORDER BY id DESC LIMIT 1`
	passNonstopExemptSQL = `
SELECT until_ms FROM pass_nonstop_exemptions WHERE account_id = ? ORDER BY id DESC LIMIT 1`
	passNonstopRecentSQL = `
SELECT EXISTS(SELECT 1 FROM pass_pace_events
 WHERE account_id = ? AND source = 'nonstop' AND created_at_ms > ? AND to_pace = 'soft')`
	passNonstopSeenSQL = `SELECT EXISTS(SELECT 1 FROM pass_nonstop_days WHERE account_id = ? AND day_start_ms = ?)`
)

func passPaceOwnerQ(ctx context.Context, q allowanceDB, subID string) (source string, changedMs int64, err error) {
	err = q.QueryRowContext(ctx, passPaceOwnerSQL, subID).Scan(&source, &changedMs)
	if err != nil && !unlimNoRows(err) {
		return "", 0, fmt.Errorf("pass: pace owner: %w", err)
	}
	return source, changedMs, nil
}

func (s *Store) evaluatePassNonstop(ctx context.Context, cfg config.PassPlanConfig, mode string, rowID int64, accountID string, day int64, now time.Time) (PassNonstopDecision, bool, error) {
	n, nowMs := cfg.AbusePacing.Nonstop, now.UnixMilli()
	seen, err := hasRow(ctx, s.db, "pass nonstop day", passNonstopSeenSQL, accountID, day)
	if err != nil || seen {
		return PassNonstopDecision{}, false, err
	}
	// Closed hours do not change any more, so they are read before the write lock.
	days := max(n.ConsecutiveDays, n.ReleaseDays, (n.RollingHours+23)/24+1)
	hours, err := passHoursQ(ctx, s.db, accountID, day-int64(days-1)*passDayMs, days)
	if err != nil {
		return PassNonstopDecision{}, false, err
	}
	var d PassNonstopDecision
	evaluated := false
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		sub, active, err := currentPassSubscriptionTx(ctx, conn, accountID, nowMs)
		if err != nil || !active || sub.ID != rowID {
			return err
		}
		use := summarizePassHours(n, n.MinUnitsPerDay.For(sub.Tier), hours)
		st := passPaceState{pace: strings.ToLower(strings.TrimSpace(sub.AbusePaceTier))}
		if st.source, st.changedMs, err = passPaceOwnerQ(ctx, conn, sub.StripeSubscriptionID); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, passNonstopExemptSQL, accountID).Scan(&st.exemptUntilMs); err != nil && !unlimNoRows(err) {
			return fmt.Errorf("pass nonstop: exemption: %w", err)
		}
		if st.recentSlow, err = hasRow(ctx, conn, "pass nonstop repeat", passNonstopRecentSQL, accountID, nowMs-int64(n.RepeatWindowDays)*passDayMs); err != nil {
			return err
		}
		d = use.PassNonstopDecision
		d.AccountID, d.SubscriptionID, d.Tier, d.DayStartMs = accountID, sub.StripeSubscriptionID, sub.Tier, day
		d.DryRun = mode != config.PassNonstopEnforce
		d.Action = decidePassNonstop(n, use, st, day)
		res, err := conn.ExecContext(ctx, `
INSERT INTO pass_nonstop_days (
    account_id, day_start_ms, stripe_subscription_id, tier, mode, action, active_hours, activity_hours,
    requests, refused_requests, fair_use_units, rolling_active_hours, rolling_match, evaluated_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, day_start_ms) DO NOTHING`,
			accountID, day, d.SubscriptionID, d.Tier, mode, d.Action, d.ActiveHours, d.ActivityHours,
			d.Requests, d.Refused, d.Units, d.RollingActiveHours, d.RollingMatch, nowMs)
		if err != nil {
			return fmt.Errorf("pass nonstop: record day: %w", err)
		}
		if inserted, err := res.RowsAffected(); err != nil || inserted == 0 {
			return err // another coordinator decided this day
		}
		evaluated = true
		if _, err := conn.ExecContext(ctx, `DELETE FROM pass_nonstop_days WHERE account_id = ? AND day_start_ms < ?`, accountID, day-passNonstopKeepDays*passDayMs); err != nil {
			return fmt.Errorf("pass nonstop: prune days: %w", err)
		}
		if d.DryRun {
			return nil
		}
		dayName := time.UnixMilli(day).UTC().Format(time.DateOnly)
		switch d.Action {
		case PassNonstopActionSlow, PassNonstopActionRepeat:
			return changePassPaceTx(ctx, conn, sub, PassAbusePaceSoft, passPaceSourceNonstop, "nonstop use up to "+dayName, d.Action == PassNonstopActionRepeat, now)
		case PassNonstopActionRelease:
			return changePassPaceTx(ctx, conn, sub, PassAbusePaceNone, passPaceSourceNonstop, "regular use up to "+dayName, false, now)
		}
		return nil
	})
	if err != nil {
		return PassNonstopDecision{}, false, err
	}
	return d, evaluated, nil
}

// changePassPaceTx sets the pace and records who changed it, why and when.
func changePassPaceTx(ctx context.Context, conn *sql.Conn, sub PassSubscriptionRow, pace, source, reason string, repeat bool, now time.Time) error {
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
		return fmt.Errorf("pass: compat floor: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE pass_subscriptions SET abuse_pace_tier = ?, updated_at_utc = ? WHERE id = ?`, pace, now.Format(unlimTSFmt), sub.ID); err != nil {
		return fmt.Errorf("pass: update abuse_pace_tier: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_pace_events (account_id, stripe_subscription_id, source, from_pace, to_pace, is_repeat, reason, created_at_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		sub.AccountID, sub.StripeSubscriptionID, source, sub.AbusePaceTier, pace, repeat, reason, now.UnixMilli()); err != nil {
		return fmt.Errorf("pass: record pace change: %w", err)
	}
	return nil
}

// PassNonstopNotice is one customer to email that the rule slowed their Pass.
type PassNonstopNotice struct {
	ID          int64  `json:"id"`
	AccountID   string `json:"account_id"`
	Tier        string `json:"tier"`
	SlowedAtUTC string `json:"slowed_at_utc"`
	// PaygFallback reports that requests above the slower limit use credits.
	PaygFallback bool `json:"payg_fallback"`
}

// A repeat is not listed: a person decides what the customer is told then. A
// Pass that is back at its normal pace, or whose pace somebody else has taken
// over since, is not listed either.
const passNonstopNoticesSQL = `
SELECT e.id, e.account_id, p.tier, e.created_at_ms, p.payg_fallback
  FROM pass_pace_events e
  JOIN pass_subscriptions p ON p.stripe_subscription_id = e.stripe_subscription_id
 WHERE e.source = 'nonstop' AND e.to_pace = 'soft' AND e.is_repeat = 0
   AND e.created_at_ms > ?1 AND e.id > ?2
   AND p.abuse_pace_tier = 'soft' AND p.status IN (` + passLiveStatusSQL + `) AND p.current_period_end_ms > ?3
   AND NOT EXISTS (SELECT 1 FROM pass_pace_events l WHERE l.stripe_subscription_id = e.stripe_subscription_id AND l.id > e.id)
 ORDER BY e.id LIMIT ?4`

// ListPassNonstopNotices returns, by ascending id above afterID, the customers
// to email that their Pass was slowed. The gateway emails each one once.
func (s *Store) ListPassNonstopNotices(ctx context.Context, afterID int64, limit int, now time.Time) ([]PassNonstopNotice, error) {
	if afterID < 0 || limit < 1 || limit > maxPassNonstopNoticeRows {
		return nil, ErrPlanInvalidInput
	}
	out := []PassNonstopNotice{}
	if passNonstopMode(s.PassPlanConfig()) != config.PassNonstopEnforce {
		return out, nil
	}
	now = utcNow(now)
	rows, err := s.reader().QueryContext(ctx, passNonstopNoticesSQL, now.Add(-passNonstopNoticeMaxAge).UnixMilli(), afterID, now.UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("pass nonstop: notices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var n PassNonstopNotice
		var slowedMs int64
		if err := rows.Scan(&n.ID, &n.AccountID, &n.Tier, &slowedMs, &n.PaygFallback); err != nil {
			return nil, fmt.Errorf("pass nonstop: scan notice: %w", err)
		}
		n.SlowedAtUTC = time.UnixMilli(slowedMs).UTC().Format(time.RFC3339)
		out = append(out, n)
	}
	return out, rows.Err()
}

// SetPassNonstopExemption keeps the nonstop rule from slowing the account until
// the given time; a time that is not in the future ends a running exemption. It
// does not change the present pace, which it returns ("" without a live Pass).
func (s *Store) SetPassNonstopExemption(ctx context.Context, accountID string, until time.Time, note string, now time.Time) (pace string, err error) {
	accountID, note, now = unlimTrim(accountID), strings.TrimSpace(note), utcNow(now)
	if !unlimitedAccountIDPattern.MatchString(accountID) || !validAccountFreezeNote(note) || until.After(now.Add(maxPassExemption)) {
		return "", ErrPlanInvalidInput
	}
	if until.Before(now) {
		until = now
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_nonstop_exemptions (account_id, until_ms, note, created_at_ms) VALUES (?, ?, ?, ?)`,
			accountID, until.UnixMilli(), note, now.UnixMilli()); err != nil {
			return fmt.Errorf("pass nonstop: record exemption: %w", err)
		}
		sub, active, err := currentPassSubscriptionTx(ctx, conn, accountID, now.UnixMilli())
		if active {
			pace = sub.AbusePaceTier
		}
		return err
	})
	return pace, err
}
