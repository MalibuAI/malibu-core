package billing

import (
	"context"
	"testing"
	"time"
)

// A listed card outlives its ban, or the switch, only until it is off the list.
func TestBannedCardListing(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, toList, toUnlist int) {
		t.Helper()
		add, err := store.BannedCardsToList(ctx, "rsl_1", 10)
		must(err)
		remove, err := store.ReleasedCardsToUnlist(ctx, "rsl_1", 10)
		must(err)
		if len(add) != toList || len(remove) != toUnlist {
			t.Fatalf("%s: to list %v, want %d; to unlist %v, want %d", when, add, toList, remove, toUnlist)
		}
	}
	signals := func(when string, want int) {
		t.Helper()
		var n int
		must(store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM subscription_ban_signals`).Scan(&n))
		if n != want {
			t.Fatalf("%s: %d signals, want %d", when, n, want)
		}
	}
	for _, fp := range []string{"fp_1", "fp_2"} {
		_, err := store.db.ExecContext(ctx, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES (?, ?, 'x')`, "acct_"+fp, fp)
		must(err)
		_, err = store.BanSubscriptions(ctx, "acct_"+fp, "terms", now)
		must(err)
	}
	check("never on", 0, 0)
	must(store.SetSubscriptionBanMatching(ctx, true, now))
	check("on", 2, 0)
	must(store.MarkBannedCardListed(ctx, "rsl_1", "fp_1"))
	must(store.ForgetReleasedCard(ctx, "fp_1")) // still banned: kept
	check("one listed", 1, 0)
	if lists, err := store.BannedCardLists(ctx); err != nil || len(lists) != 1 || lists[0] != "rsl_1" {
		t.Fatalf("lists %v %v", lists, err)
	}

	must(store.SetSubscriptionBanMatching(ctx, false, now))
	signals("off", 1)
	check("off", 0, 1)
	must(store.SetSubscriptionBanMatching(ctx, true, now))
	check("on again", 1, 0)

	_, err := store.UnbanSubscriptions(ctx, "acct_fp_1", "reviewed", now)
	must(err)
	signals("released", 2)
	check("released", 1, 1)
	must(store.ForgetReleasedCard(ctx, "fp_1"))
	signals("off the list", 1)
	check("off the list", 1, 0)
}
