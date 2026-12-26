package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

var grantTestNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func seedGoogleSignInForTest(t *testing.T, store *Store, accountID, googleID string) {
	t.Helper()
	if err := store.SyncAccountGoogle(context.Background(), accountID, googleID, grantTestNow); err != nil {
		t.Fatal(err)
	}
}

func grantUnlimitedForTest(t *testing.T, store *Store, accountID, key string, now time.Time) GrantUnlimitedResult {
	t.Helper()
	res, err := store.GrantUnlimited(context.Background(), GrantUnlimitedInput{AccountID: accountID, Note: "goodwill", IdempotencyKey: key}, now)
	if err != nil {
		t.Fatalf("GrantUnlimited(%s): %v", accountID, err)
	}
	return res
}

func TestGrantUnlimitedGivesOneFreePeriod(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.SalesEnabled = false // sales state does not gate an operator grant
	store.SetUnlimitedPlanConfig(cfg)
	seedGoogleSignInForTest(t, store, "acct_g", "1001")

	res := grantUnlimitedForTest(t, store, "acct_g", "k1", grantTestNow)
	if res.Replayed || !res.Unlimited.Active || res.Unlimited.Agents != 1 || res.PeriodEndUTC != "2027-01-25T12:00:00Z" {
		t.Fatalf("grant = %+v", res)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_g")
	if err != nil || bal.PaidCredits != 0 || bal.SpentCredits != 0 {
		t.Fatalf("a grant moved money: %+v %v", bal, err)
	}
	hold, err := admitUnlimitedTest(t, store, "acct_g", "r1", unlimitedTestModel, grantTestNow.Add(time.Minute))
	if err != nil || !hold.UnlimitedApplied || hold.BoundCredits != 0 {
		t.Fatalf("covered admit = %+v %v", hold, err)
	}
	if c := closeUnlimitedTest(t, store, hold.HoldID, 1000, 0, 100, grantTestNow.Add(2*time.Minute)); c.GrossCredits != 0 {
		t.Fatalf("covered close charged %d", c.GrossCredits)
	}

	// The same key answers for the same period, also after it is live.
	again := grantUnlimitedForTest(t, store, "acct_g", "k1", grantTestNow.Add(time.Hour))
	if !again.Replayed || again.ChargeID != res.ChargeID || again.PeriodEndUTC != res.PeriodEndUTC {
		t.Fatalf("replay = %+v", again)
	}
	if _, err := store.GrantUnlimited(ctx, GrantUnlimitedInput{AccountID: "acct_g", Note: "other", IdempotencyKey: "k1"}, grantTestNow); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("key reuse with another note: %v", err)
	}
	if _, err := store.GrantUnlimited(ctx, GrantUnlimitedInput{AccountID: "acct_g", Note: "goodwill", IdempotencyKey: "k2"}, grantTestNow); !errors.Is(err, ErrUnlimitedGrantPlanLive) {
		t.Fatalf("second grant while live: %v", err)
	}
	var rows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id='acct_g'`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("fee rows = %d %v", rows, err)
	}

	// It does not renew: the account is without a plan at the end.
	st, err := store.GetUnlimitedStatus(ctx, "acct_g", grantTestNow.Add(PlanDuration))
	if err != nil || st.Active {
		t.Fatalf("after the period: %+v %v", st, err)
	}
}

func TestGrantUnlimitedRefusals(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	cfg := enableUnlimitedSalesForTest(t, store)
	grant := func(in GrantUnlimitedInput) error {
		_, err := store.GrantUnlimited(ctx, in, grantTestNow)
		return err
	}
	for name, in := range map[string]GrantUnlimitedInput{
		"no key":      {AccountID: "acct_a", Note: "n"},
		"no note":     {AccountID: "acct_a", IdempotencyKey: "k"},
		"control":     {AccountID: "acct_a", Note: "a\nb", IdempotencyKey: "k"},
		"long key":    {AccountID: "acct_a", Note: "n", IdempotencyKey: strings.Repeat("k", maxPlanIdempotencyKeyLen)},
		"bad account": {AccountID: "acct a", Note: "n", IdempotencyKey: "k"},
	} {
		if err := grant(in); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := grant(GrantUnlimitedInput{AccountID: "acct_typo", Note: "n", IdempotencyKey: "k"}); !errors.Is(err, ErrUnlimitedGrantUnknownAccount) {
		t.Fatalf("unknown account: %v", err)
	}

	seedGoogleSignInForTest(t, store, "acct_frozen", "1002")
	if _, err := store.FreezeAccount(ctx, "acct_frozen", "review", grantTestNow); err != nil {
		t.Fatal(err)
	}
	if err := grant(GrantUnlimitedInput{AccountID: "acct_frozen", Note: "n", IdempotencyKey: "k"}); !errors.Is(err, ErrUnlimitedGrantBlocked) {
		t.Fatalf("frozen account: %v", err)
	}

	seedGoogleSignInForTest(t, store, "acct_card", "1003")
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, uInv("in_card", "sub_card", "acct_card", "pi_card", grantTestNow), grantTestNow); err != nil {
		t.Fatal(err)
	}
	if err := grant(GrantUnlimitedInput{AccountID: "acct_card", Note: "n", IdempotencyKey: "k"}); !errors.Is(err, ErrUnlimitedGrantPlanLive) {
		t.Fatalf("live card plan: %v", err)
	}

	cfg.RevocationEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	if err := grant(GrantUnlimitedInput{AccountID: "acct_typo", Note: "n", IdempotencyKey: "k"}); !errors.Is(err, ErrUnlimitedRevocationDisabled) {
		t.Fatalf("revocation off: %v", err)
	}
	cfg.RevocationEnabled = true
	cfg.MaxActiveSubscribers = 1
	store.SetUnlimitedPlanConfig(cfg)
	seedGoogleSignInForTest(t, store, "acct_cap", "1004")
	if err := grant(GrantUnlimitedInput{AccountID: "acct_cap", Note: "n", IdempotencyKey: "k"}); !errors.Is(err, ErrUnlimitedSoldOut) {
		t.Fatalf("cap: %v", err)
	}
}

// A gift is not a purchase: it keeps first-purchase promos and referral
// attribution open, and a card payment that lands during it grants nothing
// (the caller refunds it) instead of overlapping it.
func TestGrantUnlimitedIsNotAPurchase(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	enableUnlimitedSalesForTest(t, store)
	seedGoogleSignInForTest(t, store, "acct_g", "1001")
	grantUnlimitedForTest(t, store, "acct_g", "k1", grantTestNow)

	if prior, err := hasPriorPurchaseTx(ctx, store.db, "acct_g"); err != nil || prior {
		t.Fatalf("prior purchase = %v %v", prior, err)
	}
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := hasPriorPurchaseExcludingStripePITx(ctx, conn, "acct_g", "pi_other")
	if cerr := conn.Close(); err != nil || cerr != nil || prior {
		t.Fatalf("prior purchase excluding pi = %v %v %v", prior, err, cerr)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, created_at_utc, updated_at_utc) VALUES ('acct_ref','refcode1',?,?)`, "2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct_g", 0, "refcode1", grantTestNow, "link", grantTestNow.Add(time.Minute)); err != nil {
		t.Fatalf("referral after a grant: %v", err)
	}

	during := grantTestNow.Add(24 * time.Hour)
	if _, err := store.UnlimitedCheckoutPrecheck(ctx, "acct_g", UnlimitedModeMonthly, 1, during); !errors.Is(err, ErrUnlimitedBalancePeriodActive) {
		t.Fatalf("checkout during a grant: %v", err)
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, uInv("in_1", "sub_1", "acct_g", "pi_1", during), during); err != nil {
		t.Fatal(err)
	}
	if g, err := store.GetUnlimitedInvoiceGrant(ctx, "in_1"); err != nil || !g.Found || g.Granted {
		t.Fatalf("card invoice during a grant = %+v %v", g, err)
	}

	// Near the end the buyer can go on from the balance, right after the gift.
	seedPrepaidAccount(t, store, "acct_g", UnlimitedPriceCredits)
	late := grantTestNow.Add(PlanDuration - 24*time.Hour)
	st, err := store.SubscribeUnlimited(ctx, "acct_g", "grant:k9", late)
	if err != nil || st.Agents != 1 || st.PaidThroughUTC != grantTestNow.Add(2*PlanDuration).Format(time.RFC3339) {
		t.Fatalf("renewal after a grant = %+v %v", st, err)
	}
	// A purchase that already used the stored key is not reported as a grant.
	if _, err := store.GrantUnlimited(ctx, GrantUnlimitedInput{AccountID: "acct_g", Note: "goodwill", IdempotencyKey: "k9"}, late); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("grant on a purchase key: %v", err)
	}

	// Ending the gift and the paid renewal together returns only the paid fee.
	res, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_g", Reason: UnlimitedRevokeReasonOperatorOther, RestoreCredits: true, IdempotencyKey: "rv"}, late)
	if err != nil || res.RevokedCount != 2 || res.RestoredCredits != UnlimitedPriceCredits {
		t.Fatalf("revoke gift and renewal = %+v %v", res, err)
	}
	// The grant key still answers for the ended period and does not grant again.
	again := grantUnlimitedForTest(t, store, "acct_g", "k1", late.Add(time.Minute))
	if !again.Replayed || again.Unlimited.Active {
		t.Fatalf("replay after revoke = %+v", again)
	}
}

func TestGrantUnlimitedRevoke(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	enableUnlimitedSalesForTest(t, store)
	for i, restore := range []bool{false, true} {
		acct := []string{"acct_n", "acct_r"}[i]
		seedGoogleSignInForTest(t, store, acct, []string{"1001", "1002"}[i])
		// A card top-up does not make the gift refundable through Stripe.
		if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, source, credited_credits, created_at_utc, updated_at_utc) VALUES (?,?,'checkout',5000000,'t','t')`,
			"pi_"+acct, acct); err != nil {
			t.Fatal(err)
		}
		grantUnlimitedForTest(t, store, acct, "k1", grantTestNow)
		in := RevokeUnlimitedInput{AccountID: acct, Reason: UnlimitedRevokeReasonOperatorOther, RestoreCredits: restore, IdempotencyKey: "rv"}
		for range 2 { // the second call is the idempotent replay
			res, err := store.RevokeUnlimited(ctx, in, grantTestNow.Add(time.Hour))
			if err != nil || res.RevokedCount != 1 || res.RestoredCredits != 0 || res.Unlimited.Active {
				t.Fatalf("restore=%v: %+v %v", restore, res, err)
			}
		}
		in.RestoreCredits = !restore
		if _, err := store.RevokeUnlimited(ctx, in, grantTestNow.Add(time.Hour)); !errors.Is(err, ErrPlanIdempotencyConflict) {
			t.Fatalf("restore=%v: key reuse: %v", restore, err)
		}
	}
}

// A database with the older CHECKs keeps its rows, takes a grant after the
// widening, records no new compat floor, and still refuses a free paid row.
func TestGrantUnlimitedWidensLegacyChecks(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	enableUnlimitedSalesForTest(t, store)
	seedPrepaidAccount(t, store, "acct_old", UnlimitedPriceCredits)
	if _, err := store.SubscribeUnlimited(ctx, "acct_old", "", grantTestNow); err != nil {
		t.Fatal(err)
	}
	if err := store.widenSchemaChecks(ctx, []schemaCheckWidening{
		{table: "plan_fee_charges", from: planFeeFundingCheckV2, to: planFeeFundingCheckV1},
		{table: "plan_fee_charges", from: planFeePriceCheckV2, to: planFeePriceCheckV1},
	}, 0); err != nil {
		t.Fatal(err)
	}
	seedGoogleSignInForTest(t, store, "acct_g", "1001")
	in := GrantUnlimitedInput{AccountID: "acct_g", Note: "n", IdempotencyKey: "k"}
	if _, err := store.GrantUnlimited(ctx, in, grantTestNow); err == nil {
		t.Fatal("the legacy CHECK accepted a grant; the test does not exercise the widening")
	}
	floor := func() (n int64) {
		if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(contract), 0) FROM billing_compat_floor`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := floor()
	for range 2 { // idempotent
		if err := store.ensureUnlimitedPlanTables(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.GrantUnlimited(ctx, in, grantTestNow); err != nil {
		t.Fatalf("grant after widening: %v", err)
	}
	if after := floor(); after != before {
		t.Fatalf("compat floor %d -> %d", before, after)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_old", grantTestNow); err != nil || !st.Active {
		t.Fatalf("existing plan after widening: %+v %v", st, err)
	}
	insert := `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,funding,period_start_ms,period_end_ms,created_at_utc) VALUES ('acct_x','unlimited','subscribe','m',?,?,1,2,'t')`
	for _, bad := range []struct {
		price   int64
		funding string
	}{{0, "balance"}, {0, "stripe_subscription"}, {1, "operator_grant"}, {-1, "operator_grant"}, {1, "other"}} {
		if _, err := store.db.ExecContext(ctx, insert, bad.price, bad.funding); err == nil {
			t.Fatalf("accepted price %d with funding %s", bad.price, bad.funding)
		}
	}
	for _, stmt := range []string{`UPDATE plan_fee_grants SET note='x'`, `DELETE FROM plan_fee_grants`} {
		if _, err := store.db.ExecContext(ctx, stmt); err == nil {
			t.Fatalf("append-only table accepted %q", stmt)
		}
	}
}

// The first production shape of the fee table had no agents or funding column;
// both arrive through ALTER TABLE before the grant CHECKs are widened.
func TestGrantUnlimitedMigratesOriginalFeeTable(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	enableUnlimitedSalesForTest(t, store)
	for _, stmt := range []string{
		`DROP TABLE plan_fee_grants`, `DROP TABLE plan_fee_revocations`, `DROP TABLE plan_fee_charges`,
		`CREATE TABLE plan_fee_charges (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier = 'unlimited'),
    event_type TEXT NOT NULL CHECK(event_type IN ('subscribe','renew')),
    model TEXT NOT NULL,
    price_credits INTEGER NOT NULL CHECK(price_credits > 0),
    period_start_ms INTEGER NOT NULL CHECK(period_start_ms > 0),
    period_end_ms INTEGER NOT NULL CHECK(period_end_ms > period_start_ms),
    idempotency_key TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
)`,
	} {
		if _, err := store.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,period_start_ms,period_end_ms,created_at_utc) VALUES ('acct_old','unlimited','subscribe',?,29000000,?,?,'t')`,
		UnlimitedModel, grantTestNow.UnixMilli(), grantTestNow.Add(PlanDuration).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.ensureUnlimitedPlanTables(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_old", grantTestNow); err != nil || !st.Active {
		t.Fatalf("existing plan: %+v %v", st, err)
	}
	seedGoogleSignInForTest(t, store, "acct_g", "1001")
	if res := grantUnlimitedForTest(t, store, "acct_g", "k1", grantTestNow); !res.Unlimited.Active {
		t.Fatalf("grant = %+v", res)
	}
	var check string
	if err := store.db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check = %q %v", check, err)
	}
}
