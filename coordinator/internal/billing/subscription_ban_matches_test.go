package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Off is the default: a ban covers its own account only and keeps nothing. On
// covers the bans that exist, and off again stops at once and drops the data.
func TestSubscriptionBanMatchingSwitch(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	count := func(table string) (n int) {
		t.Helper()
		must(store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n))
		return n
	}
	hash := strings.Repeat("a", 64)
	for _, acct := range []string{"acct_a", "acct_closed", "acct_card", "acct_card2"} {
		fp := map[string]string{"acct_a": "fp_1", "acct_card": "fp_1"}[acct]
		if fp == "" {
			fp = "fp_2"
		}
		_, err := store.db.ExecContext(ctx, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES (?, ?, 'x')`, acct, fp)
		must(err)
	}
	// use is what the gateway, the webhooks and the background pass do.
	use := func() {
		t.Helper()
		must(store.NoteSubscriptionSignIns(ctx, "acct_a", hash, now))
		must(store.NoteSubscriptionSignIns(ctx, "acct_sign_in", hash, now))
		must(store.NoteSubscriptionCard(ctx, "acct_pay", "fp_1", now))
		must(store.RefreshSubscriptionBans(ctx, now))
	}
	check := func(when string, matched bool) {
		t.Helper()
		if err := subscriptionsAllowedQ(ctx, store.db, "acct_a"); !errors.Is(err, ErrSubscriptionsUnavailable) {
			t.Fatalf("%s: the banned account: %v", when, err)
		}
		for _, acct := range []string{"acct_card", "acct_card2", "acct_sign_in", "acct_pay"} {
			if err := subscriptionsAllowedQ(ctx, store.db, acct); errors.Is(err, ErrSubscriptionsUnavailable) != matched || (!matched && err != nil) {
				t.Fatalf("%s: %s: %v", when, acct, err)
			}
			st, err := store.RenewalLockStatusFor(ctx, acct, now)
			if err != nil || st.SubscriptionsMatched != matched || st.MatchingEnabled != matched {
				t.Fatalf("%s: state of %s: %+v %v", when, acct, st, err)
			}
		}
	}
	nothingToSend := func(when string) {
		t.Helper()
		bans, err := store.BansWithoutSignIns(ctx, 10)
		must(err)
		if len(bans) != 0 {
			t.Fatalf("%s: asks for %v", when, bans)
		}
	}

	for _, acct := range []string{"acct_a", "acct_closed"} {
		_, err := store.BanSubscriptions(ctx, acct, "terms", now)
		must(err)
	}
	_, err := store.CloseAccount(ctx, "acct_closed", now)
	must(err)
	_, err = store.EraseClosedAccount(ctx, "acct_closed", now)
	must(err)
	use()
	must(store.NoteSubscriptionSignIns(ctx, "acct_a", "not a hash", now))
	check("never set", false)
	nothingToSend("never set")
	must(store.SetSubscriptionBanMatching(ctx, false, now))
	use()
	check("off", false)
	if n := count("subscription_ban_signals") + count("subscription_ban_matches"); n != 0 {
		t.Fatalf("%d rows written while off", n)
	}

	// The bans above are covered from now on, the closed account's by its card.
	must(store.SetSubscriptionBanMatching(ctx, true, now))
	if got, err := store.BansWithoutSignIns(ctx, 10); err != nil || len(got) != 2 {
		t.Fatalf("on: without sign-ins %v %v", got, err)
	}
	if err := subscriptionsAllowedQ(ctx, store.db, "acct_card2"); !errors.Is(err, ErrSubscriptionsUnavailable) {
		t.Fatalf("on: the card of a ban from before: %v", err)
	}
	use()
	check("on", true)
	matches := count("subscription_ban_matches")

	must(store.SetSubscriptionBanMatching(ctx, false, now))
	check("off again", false)
	use()
	nothingToSend("off again")
	if n := count("subscription_ban_signals"); n != 0 || count("subscription_ban_matches") != matches {
		t.Fatalf("off again: %d signals, want none; %d matches, want %d", n, count("subscription_ban_matches"), matches)
	}

	must(store.SetSubscriptionBanMatching(ctx, true, now))
	check("on again", true)
	use()
	if n := count("subscription_ban_signals"); n != 3 {
		t.Fatalf("%d signals rebuilt, want 2 cards and a sign-in", n)
	}
}

func TestSubscriptionBanMatches(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if err := store.SetSubscriptionBanMatching(ctx, true, now); err != nil {
		t.Fatal(err)
	}
	card := func(acct, fp string) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES (?, ?, 'x')`, acct, fp); err != nil {
			t.Fatal(err)
		}
	}
	signals := func() (n int) {
		t.Helper()
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM subscription_ban_signals`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	allowed := func(acct string, want bool) {
		t.Helper()
		if err := subscriptionsAllowedQ(ctx, store.db, acct); (err == nil) != want || (err != nil && !errors.Is(err, ErrSubscriptionsUnavailable)) {
			t.Fatalf("%s allowed: %v, want %v", acct, err, want)
		}
	}
	h := func(c string) string { return strings.Repeat(c, 64) }
	signIn := func(acct string, hashes ...string) {
		t.Helper()
		if err := store.NoteSubscriptionSignIns(ctx, acct, strings.Join(hashes, ","), now); err != nil {
			t.Fatal(err)
		}
	}

	card("acct_a", "fp_1")
	card("acct_same_card", "fp_1")
	signIn("acct_a", h("a"))
	if signals() != 0 {
		t.Fatal("sign-ins of an account without a ban were kept")
	}
	if _, err := store.BanSubscriptions(ctx, "acct_a", "terms", now); err != nil {
		t.Fatal(err)
	}
	allowed("acct_same_card", false)
	if stopped, err := store.PlanStopped(ctx, "acct_same_card", "unlimited", "sub"); err != nil || stopped {
		t.Fatalf("a match stops a running plan: %v %v", stopped, err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_same_card", now); err != nil || st.RenewalLocked || !st.SubscriptionsUnavailable {
		t.Fatalf("matched status %+v %v", st, err)
	}

	// Sign-ins: the gateway sends those of the banned account, then a new
	// account with one of them is refused.
	if got, err := store.BansWithoutSignIns(ctx, 10); err != nil || len(got) != 1 || got[0] != "acct_a" {
		t.Fatalf("without sign-ins %v %v", got, err)
	}
	signIn("acct_a", h("a"), h("b"))
	if got, err := store.BansWithoutSignIns(ctx, 10); err != nil || len(got) != 0 {
		t.Fatalf("without sign-ins %v %v", got, err)
	}
	signIn("acct_new", h("c"), h("b"))
	signIn("acct_other", h("c"))
	allowed("acct_new", false)
	allowed("acct_other", true)
	allowed("acct_late", true)

	// A card seen later, on either side.
	card("acct_a", "fp_2")
	card("acct_late", "fp_2")
	if err := store.RefreshSubscriptionBans(ctx, now); err != nil {
		t.Fatal(err)
	}
	allowed("acct_late", false)
	allowed("acct_pay", true)
	if err := store.NoteSubscriptionCard(ctx, "acct_pay", "fp_2", now); err != nil {
		t.Fatal(err)
	}
	allowed("acct_pay", false)

	// A wrong match is lifted for good; the ban itself stays.
	if _, err := store.ReleaseSubscriptionMatches(ctx, "acct_new", " ", now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("a note is required: %v", err)
	}
	if changed, err := store.ReleaseSubscriptionMatches(ctx, "acct_new", "family", now); err != nil || !changed {
		t.Fatalf("release %v %v", changed, err)
	}
	signIn("acct_new", h("b"))
	allowed("acct_new", true)
	allowed("acct_a", false)
	if _, err := store.db.ExecContext(ctx, `DELETE FROM subscription_ban_matches`); err == nil {
		t.Fatal("matches can be deleted")
	}
	st, err := store.RenewalLockStatusFor(ctx, "acct_a", now)
	if err != nil || len(st.Matches) != 4 || st.SubscriptionsMatched || !st.SubscriptionsBanned {
		t.Fatalf("status of the banned account %+v %v", st, err)
	}
	if st, err := store.RenewalLockStatusFor(ctx, "acct_late", now); err != nil || len(st.Matches) != 1 || !st.SubscriptionsMatched || st.Matches[0].BannedAccountID != "acct_a" || st.Matches[0].Kind != "card" {
		t.Fatalf("status of a matched account %+v %v", st, err)
	}

	// Closing the account keeps the ban, its cards and its sign-ins.
	card("acct_a", "fp_3")
	if _, err := store.CloseAccount(ctx, "acct_a", now); err != nil {
		t.Fatal(err)
	}
	if c, err := store.EraseClosedAccount(ctx, "acct_a", now); err != nil || !c.Erased {
		t.Fatalf("erase %+v %v", c, err)
	}
	signIn("acct_back", h("a"))
	allowed("acct_back", false)
	if err := store.NoteSubscriptionCard(ctx, "acct_back_card", "fp_3", now); err != nil {
		t.Fatal(err)
	}
	allowed("acct_back_card", false)

	if _, err := store.UnbanSubscriptions(ctx, "acct_a", "reviewed", now); err != nil {
		t.Fatal(err)
	}
	for _, acct := range []string{"acct_a", "acct_same_card", "acct_late", "acct_pay", "acct_back"} {
		allowed(acct, true)
	}
	if n := signals(); n != 0 {
		t.Fatalf("%d signals kept after the ban", n)
	}
}

func TestParseSignInHashes(t *testing.T) {
	a := strings.Repeat("a", 64)
	if got, err := ParseSignInHashes(a + "," + a); err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := ParseSignInHashes(" "); err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	for _, raw := range []string{"x", a + ",", strings.ToUpper(a), strings.Repeat(a+",", SubscriptionBanMaxSignInHashes) + a} {
		if _, err := ParseSignInHashes(raw); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("%.20q: %v", raw, err)
		}
	}
}

// A matched account cannot buy the next period, so it is not reminded to. That
// ends with the match and with the switch, and so does its missing trial.
func TestMatchedAccountGetsNoReminder(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.WalletEnabled, cfg.TrialEnabled = true, true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	seedPrepaidAccount(t, store, "acct_m", 100_000_000)
	if _, err := store.SubscribeUnlimitedAgents(ctx, "acct_m", 1, "k1", now); err != nil {
		t.Fatal(err)
	}
	check := func(when string, matched bool) {
		t.Helper()
		p, err := store.ListUnlimitedEndingPeriods(ctx, 3*24*time.Hour, 0, 100, now.Add(PlanDuration-24*time.Hour))
		if err != nil || (len(p) == 0) != matched {
			t.Fatalf("%s: reminders %+v %v", when, p, err)
		}
		if st, err := store.GetUnlimitedStatus(ctx, "acct_m", now); err != nil || st.TrialEligible == matched || st.RenewalLocked {
			t.Fatalf("%s: status %+v %v", when, st, err)
		}
	}
	set := func(on bool) {
		t.Helper()
		if err := store.SetSubscriptionBanMatching(ctx, on, now); err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	if _, err := store.BanSubscriptions(ctx, "acct_a", "terms", now); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	check("before", false)
	for _, acct := range []string{"acct_a", "acct_m"} {
		if err := store.NoteSubscriptionSignIns(ctx, acct, hash, now); err != nil {
			t.Fatal(err)
		}
	}
	check("matched", true)
	set(false)
	check("off", false)
	set(true)
	check("on again", true)
	if _, err := store.db.ExecContext(ctx, `INSERT OR REPLACE INTO subscription_ban_matches (ban_id, account_id, kind, matched_at_utc, released_at_utc) SELECT ban_id, account_id, kind, 'x', 'x' FROM subscription_ban_matches`); err != nil {
		t.Fatal(err)
	}
	check("after a replacement", true)
	if changed, err := store.ReleaseSubscriptionMatches(ctx, "acct_m", "family", now); err != nil || !changed {
		t.Fatalf("release %v %v", changed, err)
	}
	check("released", false)
}
