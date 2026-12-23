package billing

import (
	"context"
	"testing"
	"time"
)

// preMaturityFingerprint is what the release before SPEC-005 §7.9 stores in
// provider_earnings_rollup_state.
const preMaturityFingerprint = "17c48dd777455ffb9cf968a35043b222015564b0b820976631e6b36e421d51bc"

// installPreMaturityRollup gives the database the view, triggers, columns and
// fingerprint of that release.
func installPreMaturityRollup(t *testing.T, store *Store, dropColumns bool) {
	t.Helper()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := store.db.Exec(stmt, args...); err != nil {
			t.Fatalf("%v: %.80s", err, stmt)
		}
	}
	var qualified string
	if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='view' AND name='` + qualifiedCreditsView + `'`).Scan(&qualified); err != nil {
		t.Fatal(err)
	}
	view, triggers, fingerprint := preMaturityRollup(qualified)
	if fingerprint != preMaturityFingerprint {
		t.Fatalf("derived fingerprint=%s, want the one the earlier release stores", fingerprint)
	}
	for _, trg := range providerEarningsRollupTriggers() {
		exec(`DROP TRIGGER ` + trg.name)
	}
	exec(`DROP VIEW ` + payableCreditsView)
	exec(view)
	for _, trg := range triggers {
		exec(trg.ddl)
	}
	exec(`UPDATE provider_earnings_rollup_state SET fingerprint = ?`, fingerprint)
	if dropColumns {
		for _, col := range []string{"ageing_credits", "held_credits", "ageing_earliest_utc"} {
			exec(`ALTER TABLE provider_earnings_rollup_buckets DROP COLUMN ` + col)
		}
	}
}

func TestProviderEarningsRollupKeepsPreMaturityBuckets(t *testing.T) {
	ctx := context.Background()
	wins := rollupTestWindows(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))
	const current = `SELECT COUNT(*) FROM provider_earnings_rollup_buckets b, provider_earnings_rollup_state s WHERE b.gen = b.computed_gen AND b.computed_epoch = s.epoch`
	const epochSQL = `SELECT epoch FROM provider_earnings_rollup_state`
	for _, tc := range []struct {
		name    string
		columns bool   // the bucket columns exist already, as after a rollback
		before  string // run on the earlier schema
		keep    bool
	}{
		{name: "first upgrade", keep: true},
		{name: "after a rollback", columns: true, before: `UPDATE provider_earnings_rollup_buckets SET ageing_credits = 7, held_credits = 9, ageing_earliest_utc = '2026-09-20T00:00:00.000Z'`, keep: true},
		{name: "a marked credit", columns: true, before: `INSERT INTO card_funded_request_credits(request_credit_id, buyer_account_id, created_at_utc) VALUES (1, 'acct', '2026-09-16T00:00:00Z')`},
		{name: "a minimum age", columns: true, before: `INSERT INTO settlement_maturity_settings(id, min_age_seconds, card_funded_hold_seconds, updated_at_utc) VALUES (1, 3600, 0, '2026-09-16T00:00:00Z')`},
		{name: "a missing trigger", columns: true, before: `DROP TRIGGER trg_per_srv_update`},
		{name: "another definition", columns: true, before: `UPDATE provider_earnings_rollup_state SET fingerprint = 'other'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			seedRollupFixture(t, store)
			drainRollup(t, store)
			installPreMaturityRollup(t, store, !tc.columns)
			if tc.before != "" {
				if _, err := store.db.Exec(tc.before); err != nil {
					t.Fatal(err)
				}
			}
			filled, epoch := scalar(t, store.db, current), scalar(t, store.db, epochSQL)
			if filled == 0 {
				t.Fatal("no filled bucket")
			}
			upgraded, err := NewStore(reqStore.DB())
			if err != nil {
				t.Fatal(err)
			}
			if n := scalar(t, store.db, `SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'trg_per_%'`); n != int64(len(providerEarningsRollupTriggers())) {
				t.Fatalf("triggers after upgrade=%d", n)
			}
			if !tc.keep {
				if got := scalar(t, store.db, epochSQL); got != epoch+1 {
					t.Fatalf("epoch %d -> %d, want a reset", epoch, got)
				}
				return
			}
			// The first start and a later change of the card-funded period reach
			// no credit, so they keep the buckets too.
			for _, hours := range []int{720, 24} {
				if err := upgraded.ApplySettlementMaturity(ctx, SettlementConfig{CardFundedHoldHours: hours}); err != nil {
					t.Fatal(err)
				}
			}
			if got := scalar(t, store.db, current); got != filled || scalar(t, store.db, epochSQL) != epoch {
				t.Fatalf("current buckets %d -> %d, epoch %d -> %d", filled, got, epoch, scalar(t, store.db, epochSQL))
			}
			checkRollupMatchesView(t, upgraded, []string{"p-a", "p-b"}, wins)
			for _, provider := range []string{"", "p-a"} {
				if got, ok, err := upgraded.providerWaitingCredits(ctx, provider); err != nil || !ok || got != (waitingCredits{}) {
					t.Fatalf("waiting credits of %q = %+v ok=%v err=%v", provider, got, ok, err)
				}
			}
			// Both kinds of later change mark their bucket.
			insertRollupCredit(t, store.db, rollupCredit{requestID: "later", provider: "p-b", ts: "2026-09-16T01:30:00.000000000Z", model: "model-a", credits: 5})
			if got := scalar(t, store.db, current); got != filled-1 {
				t.Fatalf("current buckets after a new credit=%d, want %d", got, filled-1)
			}
			if _, err := store.db.Exec(`INSERT INTO card_funded_request_credits(request_credit_id, buyer_account_id, created_at_utc) VALUES (1, 'acct', '2026-09-16T00:00:00Z')`); err != nil {
				t.Fatal(err)
			}
			if got := scalar(t, store.db, current); got != filled-2 {
				t.Fatalf("current buckets after a mark=%d, want %d", got, filled-2)
			}
			drainRollup(t, upgraded)
			checkRollupMatchesView(t, upgraded, []string{"p-a", "p-b"}, wins)
			// A period change now reaches a credit.
			if err := upgraded.ApplySettlementMaturity(ctx, SettlementConfig{CardFundedHoldHours: 48}); err != nil {
				t.Fatal(err)
			}
			if got := scalar(t, store.db, epochSQL); got != epoch+1 {
				t.Fatalf("epoch after a period change=%d, want %d", got, epoch+1)
			}
		})
	}
}

// A rollup that was not up to date at the upgrade carries on: a backfill from
// its cursor, a changed bucket by being computed again.
func TestProviderEarningsRollupUpgradeWithWorkLeft(t *testing.T) {
	wins := rollupTestWindows(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))
	const stateSQL = `SELECT epoch * 1000000 + backfill_cursor_id * 10 + backfill_complete FROM provider_earnings_rollup_state`
	const dirtySQL = `SELECT COUNT(*) FROM provider_earnings_rollup_buckets WHERE gen <> computed_gen`
	for _, tc := range []struct {
		name     string
		before   func(t *testing.T, store *Store)
		complete int64
	}{
		{name: "running backfill", before: func(t *testing.T, store *Store) {
			// Half of the ledger is marked, the rest has no bucket yet.
			for _, stmt := range []string{
				`UPDATE provider_earnings_rollup_state SET backfill_complete = 0, backfill_high_id = (SELECT MAX(id) FROM ledger_request_credits), backfill_cursor_id = (SELECT MAX(id) / 2 FROM ledger_request_credits)`,
				`DELETE FROM provider_earnings_rollup_buckets WHERE NOT EXISTS (SELECT 1 FROM ledger_request_credits lrc, provider_earnings_rollup_state s
				  WHERE lrc.id <= s.backfill_cursor_id AND lrc.provider_id = provider_earnings_rollup_buckets.provider_id
				    AND substr(lrc.ts_utc, 1, 13) = provider_earnings_rollup_buckets.bucket_hour)`,
			} {
				if _, err := store.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "changed bucket", complete: 1, before: func(t *testing.T, store *Store) {
			insertRollupCredit(t, store.db, rollupCredit{requestID: "late", provider: "p-b", ts: "2026-09-16T01:30:00.000000000Z", model: "model-a", credits: 5})
			if scalar(t, store.db, dirtySQL) == 0 {
				t.Fatal("no changed bucket")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			seedRollupFixture(t, store)
			drainRollup(t, store)
			installPreMaturityRollup(t, store, true)
			tc.before(t, store)
			state, dirty := scalar(t, store.db, stateSQL), scalar(t, store.db, dirtySQL)
			if state%10 != tc.complete {
				t.Fatalf("state %d", state)
			}
			upgraded, err := NewStore(reqStore.DB())
			if err != nil {
				t.Fatal(err)
			}
			if got := scalar(t, store.db, stateSQL); got != state || scalar(t, store.db, dirtySQL) != dirty {
				t.Fatalf("state %d -> %d, changed buckets %d -> %d", state, got, dirty, scalar(t, store.db, dirtySQL))
			}
			drainRollup(t, upgraded)
			checkRollupMatchesView(t, upgraded, []string{"p-a", "p-b"}, wins)
		})
	}
}
