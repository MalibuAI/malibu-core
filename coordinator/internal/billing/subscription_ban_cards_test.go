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
	refusedBefore := now.Add(-24 * time.Hour)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, listID, activeListID string, toList, toUnlist int) {
		t.Helper()
		add, err := store.BannedCardsToList(ctx, listID, refusedBefore, 10)
		must(err)
		remove, err := store.ReleasedCardsToUnlist(ctx, listID, activeListID, refusedBefore, 10)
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
	check("never on", "rsl_1", "rsl_1", 0, 0)
	if claimed, err := store.ClaimBannedCardToList(ctx, "rsl_1", "fp_1"); err != nil || claimed {
		t.Fatalf("claim while off: %v %v", claimed, err)
	}
	must(store.SetSubscriptionBanMatching(ctx, true, now))
	check("on", "rsl_1", "rsl_1", 2, 0)
	if claimed, err := store.ClaimBannedCardToList(ctx, "rsl_1", "fp_1"); err != nil || !claimed {
		t.Fatalf("claim while on: %v %v", claimed, err)
	}
	must(store.ForgetReleasedCard(ctx, "rsl_1", "fp_1")) // still banned + matching on: cleared to ''
	check("cleared after forget while active", "rsl_1", "rsl_1", 2, 0)
	if claimed, err := store.ClaimBannedCardToList(ctx, "rsl_1", "fp_1"); err != nil || !claimed {
		t.Fatalf("re-claim: %v %v", claimed, err)
	}
	check("one listed", "rsl_1", "rsl_1", 1, 0)
	if lists, err := store.BannedCardLists(ctx); err != nil || len(lists) != 1 || lists[0] != "rsl_1" {
		t.Fatalf("lists %v %v", lists, err)
	}

	// Rotation moves fp_1 off rsl_1 before listing it on rsl_2.
	check("rotate old list", "rsl_1", "rsl_2", 1, 1)
	check("rotate new list", "rsl_2", "rsl_2", 1, 0)

	// Refused add/remove defer the card until backoff elapses.
	must(store.MarkBannedCardAddRefused(ctx, "rsl_1", "fp_2", now))
	check("add refused deferred", "rsl_1", "rsl_1", 0, 0)
	if add, err := store.BannedCardsToList(ctx, "rsl_1", now.Add(time.Minute), 10); err != nil || len(add) != 1 || add[0] != "fp_2" {
		t.Fatalf("add refused retry after backoff: %v %v", add, err)
	}
	must(store.SetSubscriptionBanMatching(ctx, false, now))
	signals("off", 1)
	check("off", "rsl_1", "rsl_1", 0, 1)
	must(store.MarkBannedCardRemoveRefused(ctx, "rsl_1", "fp_1", now))
	check("remove refused deferred", "rsl_1", "rsl_1", 0, 0)
	refusedBefore = now.Add(time.Minute) // backoff elapsed
	if remove, err := store.ReleasedCardsToUnlist(ctx, "rsl_1", "rsl_1", refusedBefore, 10); err != nil || len(remove) != 1 || remove[0] != "fp_1" {
		t.Fatalf("remove refused retry after backoff: %v %v", remove, err)
	}

	must(store.SetSubscriptionBanMatching(ctx, true, now))
	check("on again", "rsl_1", "rsl_1", 1, 0)
	// ForgetReleasedCard is scoped by listID.
	must(store.ForgetReleasedCard(ctx, "rsl_other", "fp_1"))
	if lists, err := store.BannedCardLists(ctx); err != nil || len(lists) != 1 || lists[0] != "rsl_1" {
		t.Fatalf("wrong list cleared %v %v", lists, err)
	}

	_, err := store.UnbanSubscriptions(ctx, "acct_fp_1", "reviewed", now)
	must(err)
	signals("released", 2)
	check("released", "rsl_1", "rsl_1", 1, 1)
	if active, err := store.ReleaseBannedCardClaim(ctx, "rsl_1", "fp_1"); err != nil || active {
		t.Fatalf("release inactive claim: active=%v err=%v", active, err)
	}
	signals("released claim kept until removed", 2)
	check("released claim still listed", "rsl_1", "rsl_1", 1, 1)
	must(store.ForgetReleasedCard(ctx, "rsl_1", "fp_1"))
	signals("off the list", 1)
	check("off the list", "rsl_1", "rsl_1", 1, 0)
}
