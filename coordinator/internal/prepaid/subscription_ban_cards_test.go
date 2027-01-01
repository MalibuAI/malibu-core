package prepaid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBannedCardsRadarList(t *testing.T) {
	svc, store, _, radar, now := newTrialCardService(t)
	ctx := context.Background()
	// Nil client must never panic.
	savedClient := svc.stripeClient
	svc.stripeClient = nil
	svc.syncBannedCards(ctx, store, testTrialList)
	svc.stripeClient = savedClient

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
	// Refused card is deferred during backoff so it never starves healthy cards.
	if left, err := store.BannedCardsToList(ctx, testTrialList, now.Add(-trialCardRefusedWait), 10); err != nil || len(left) != 0 {
		t.Fatalf("a refused card waits for backoff: %v %v", left, err)
	}
	*now = now.Add(trialCardRefusedWait + time.Minute)
	if left, err := store.BannedCardsToList(ctx, testTrialList, now.Add(-trialCardRefusedWait), 10); err != nil || len(left) != 1 || left[0] != "fp_bad" {
		t.Fatalf("a refused card is tried again after backoff: %v %v", left, err)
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

func TestBannedCardsListRotation(t *testing.T) {
	svc, store, _, _, now := newTrialCardService(t)
	ctx := context.Background()
	var mu sync.Mutex
	lists := map[string]map[string]bool{"rsl_a": {}, "rsl_b": {}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if id, ok := strings.CutPrefix(r.URL.Path, "/v1/radar/value_list_items/rsli_"); ok && r.Method == http.MethodDelete {
			listID, fp, _ := strings.Cut(id, ":")
			delete(lists[listID], fp)
			_, _ = w.Write([]byte(`{"deleted":true}`))
			return
		}
		listID := r.FormValue("value_list")
		v := r.FormValue("value")
		if r.Method == http.MethodGet {
			data := []any{}
			for it := range lists[listID] {
				if strings.HasPrefix(it, v) {
					data = append(data, map[string]any{"id": "rsli_" + listID + ":" + it, "value": it})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		lists[listID][v] = true
		_, _ = w.Write([]byte(`{"id":"rsli_1"}`))
	}))
	defer srv.Close()
	svc.stripeClient = newStripeAPIClient(srv.URL, "sk_test_123456")

	if err := store.SetSubscriptionBanMatching(ctx, true, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BanSubscriptions(ctx, "acct_r", "terms", *now); err != nil {
		t.Fatal(err)
	}
	if err := store.NoteSubscriptionCard(ctx, "acct_r", "fp_rot", *now); err != nil {
		t.Fatal(err)
	}
	svc.syncBannedCards(ctx, store, "rsl_a")
	if !lists["rsl_a"]["fp_rot"] || lists["rsl_b"]["fp_rot"] {
		t.Fatalf("before rotation: %v", lists)
	}
	svc.syncBannedCards(ctx, store, "rsl_b")
	if lists["rsl_a"]["fp_rot"] || !lists["rsl_b"]["fp_rot"] {
		t.Fatalf("after rotation: %v", lists)
	}
}
