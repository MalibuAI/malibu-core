package router

import (
	"context"
	"testing"
	"time"
)

// Offline admit paths that run whatever the offline_admit flag says (hold
// ids, ambiguous-admit cancels) and the paced replay drain.

type poolzTestTimeout struct{}

func (poolzTestTimeout) Error() string   { return "i/o timeout" }
func (poolzTestTimeout) Timeout() bool   { return true }
func (poolzTestTimeout) Temporary() bool { return true }

// An ambiguous first admit's cancel stops the same request id from being
// admitted offline afterwards (an id-less retry that adopted it would
// otherwise be served under a new hold whose late admit finds the request
// settled by the cancel, and go uncharged), also after a restart.
func TestAmbiguousAdmitCancelBlocksOfflineReadmit(t *testing.T) {
	coord := newOfflineCoordinator(t)
	dir := t.TempDir()
	h := newOfflineHarness(t, coord, "", dir, true)
	h.startup(t)
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	first := offlineAdmitReq("acct", "rid", "k1", 1, 1)
	h.srv.journalAmbiguousAdmitCancel(first, outage)
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "rid", "k1", 1, 1), outage, ""); ok {
		t.Fatal("request admitted offline after its first admit was cancelled as ambiguous")
	}
	if h.srv.offlineAdmit.outcomes["refused_duplicate_request"] != 1 {
		t.Fatalf("outcomes %v", h.srv.offlineAdmit.outcomes)
	}
	// A scan before the cancel is sealed keeps it.
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "rid", "k1", 1, 1), outage, ""); ok {
		t.Fatal("admitted after a recovery scan")
	}
	// After the grace the cancel is sent and sealed; a restarted process
	// still refuses the request id from the journal.
	h.advance(5 * time.Minute)
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if n := len(h.unsealed(t)); n != 0 {
		t.Fatalf("cancel not sealed: %d unsealed", n)
	}
	_ = h.jnl.Close()
	h2 := newOfflineHarness(t, coord, "", dir, true)
	h2.startup(t)
	h2.eligibleAdmit("acct", "k1", 10_000_000, nil)
	if _, ok := h2.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "rid", "k1", 1, 1), outage, ""); ok {
		t.Fatal("admitted after a restart")
	}
	if _, ok := h2.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "other", "k1", 1, 1), outage, ""); !ok {
		t.Fatalf("an unrelated request refused: %v", h2.srv.offlineAdmit.outcomes)
	}
}

// A first admit that never reached the coordinator (refused connection)
// journals no cancel: no hold can exist, and an outage would otherwise fill
// the journal and the recovery passes with useless closes.
func TestAmbiguousAdmitCancelSkippedWhenNeverConnected(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", false)
	h.startup(t)
	coord.srv.Close() // connection refused from now on
	req := offlineAdmitReq("acct", "rid-down", "k1", 1, 1)
	_, admitErr := h.srv.admitRoutedBilling(context.Background(), req)
	if admitErr == nil || !routedOfflineTrigger(admitErr) || !admitErr.NeverConnected {
		t.Fatalf("admit against a closed coordinator: %+v", admitErr)
	}
	h.srv.journalAmbiguousAdmitCancel(req, admitErr)
	if n := len(h.unsealed(t)); n != 0 {
		t.Fatalf("cancel journaled for a never-connected admit: %d records", n)
	}
	// A 5xx or a timeout is ambiguous and still journals the cancel.
	h.srv.journalAmbiguousAdmitCancel(req, &routedBillingHTTPError{Status: 503, RawStatus: 503})
	if n := len(h.unsealed(t)); n != 1 {
		t.Fatalf("cancel for a 503 admit: %d records", n)
	}
}

// A sealed hold no longer counts as exposure, but it still spent the
// snapshot current when it sealed: a coordinator that flaps without a fresh
// admit answer, or whose fresh answer predates the hold's late admit,
// cannot hand the same headroom out twice.
func TestOfflineSealedHoldKeepsSpendingItsSnapshot(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	s := h.srv
	h.startup(t)
	ctx := context.Background()
	admit := func(id string, prompt, output int64) bool {
		_, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", id, "k1", prompt, output), outage, "")
		return ok
	}
	replay := func() {
		t.Helper()
		h.advance(6 * time.Minute)
		if _, err := s.RecoverSettlementJournal(ctx, 100); err != nil {
			t.Fatal(err)
		}
		if got := s.offlineAdmit.accountExposure("acct"); got != 0 {
			t.Fatalf("hold not sealed by replay: exposure %d", got)
		}
	}
	// Sealed by this process's own replay, no fresh answer in between.
	h.eligibleAdmit("acct", "k1", 10_000_000, nil) // cap 1_000_000
	if !admit("c1", 100_000, 500_000) {
		t.Fatal("first offline admit refused")
	}
	replay()
	if admit("c2", 100_000, 500_000) {
		t.Fatal("re-admitted past the snapshot's cap after a seal")
	}
	if !admit("c3", 0, 400_000) {
		t.Fatal("the snapshot's remaining headroom refused")
	}
	// A fresh answer that predates the late admit (the hold is still
	// unsealed when it arrives) does not forget the hold once it seals.
	replay()
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	if !admit("c4", 100_000, 500_000) {
		t.Fatal("refused after a fresh snapshot")
	}
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	replay()
	if admit("c5", 100_000, 500_000) {
		t.Fatal("a hold sealed after a fresh answer was handed out again")
	}
}
