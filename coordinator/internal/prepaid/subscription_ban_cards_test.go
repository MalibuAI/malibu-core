package prepaid

import (
	"context"
	"testing"
)

func TestBannedCardsRadarList(t *testing.T) {
	svc, store, _, radar, now := newTrialCardService(t)
	ctx := context.Background()
	if err := store.SetSubscriptionBanMatching(ctx, true, *now); err != nil {
		t.Fatal(err)
	}
	svc.syncBannedCards(ctx, store, "")
	if _, err := store.BanSubscriptions(ctx, "acct_x", "terms", *now); err != nil {
		t.Fatal(err)
	}
	for _, fp := range []string{"fp_bad", "fp_ok"} {
		if err := store.NoteSubscriptionCard(ctx, "acct_x", fp, *now); err != nil {
			t.Fatal(err)
		}
	}
	radar.refuse = "fp_bad"
	svc.syncBannedCards(ctx, store, testTrialList)
	if !radar.items["fp_ok"] || radar.items["fp_bad"] {
		t.Fatalf("items %v", radar.items)
	}
	if left, err := store.BannedCardsToList(ctx, testTrialList, 10); err != nil || len(left) != 1 || left[0] != "fp_bad" {
		t.Fatalf("a refused card is tried again: %v %v", left, err)
	}
	// Turned off, the cards leave the list even when it is not configured any
	// more, and none is added. Turned on, they come back.
	for _, on := range []bool{false, true} {
		if err := store.SetSubscriptionBanMatching(ctx, on, *now); err != nil {
			t.Fatal(err)
		}
		if on {
			if err := store.NoteSubscriptionCard(ctx, "acct_x", "fp_ok", *now); err != nil {
				t.Fatal(err)
			}
		} else {
			svc.syncBannedCards(ctx, store, "")
		}
		svc.syncBannedCards(ctx, store, testTrialList)
		if radar.items["fp_ok"] != on {
			t.Fatalf("matching %v: items %v", on, radar.items)
		}
	}
	if _, err := store.UnbanSubscriptions(ctx, "acct_x", "reviewed", *now); err != nil {
		t.Fatal(err)
	}
	svc.syncBannedCards(ctx, store, testTrialList)
	if radar.items["fp_ok"] {
		t.Fatal("card still on the list after the ban")
	}
}
