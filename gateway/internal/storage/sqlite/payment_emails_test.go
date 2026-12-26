package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestPaymentEmailLogLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	evID := "prepaid:stripe:tx:stripe:pi_abc"
	tmpl := storage.EmailTemplatePaymentTopUpConfirmed

	claimed, err := s.ClaimPaymentEmail(ctx, evID, tmpl, "acct_1", "2026-12-26", now)
	if err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	// Duplicate claim must return false.
	again, err := s.ClaimPaymentEmail(ctx, evID, tmpl, "acct_1", "2026-12-26", now)
	if err != nil || again {
		t.Fatalf("duplicate claim: again=%v err=%v", again, err)
	}
	// HasPaymentEmail reflects claimed state.
	has, err := s.HasPaymentEmail(ctx, evID, tmpl)
	if err != nil || !has {
		t.Fatalf("HasPaymentEmail claimed: has=%v err=%v", has, err)
	}
	hasOther, err := s.HasPaymentEmail(ctx, "prepaid:other", tmpl)
	if err != nil || hasOther {
		t.Fatalf("HasPaymentEmail missing: has=%v err=%v", hasOther, err)
	}
	// Release deletes un-sent failed row so next poll can retry.
	if err := s.ReleasePaymentEmailClaim(ctx, evID, tmpl); err != nil {
		t.Fatalf("release: %v", err)
	}
	reclaimed, err := s.ClaimPaymentEmail(ctx, evID, tmpl, "acct_1", "2026-12-26", now)
	if err != nil || !reclaimed {
		t.Fatalf("reclaim after release: reclaimed=%v err=%v", reclaimed, err)
	}
	if err := s.FinishPaymentEmail(ctx, evID, tmpl, storage.EmailStatusSent, "msg_123", now); err != nil {
		t.Fatalf("finish sent: %v", err)
	}
	// Release must NEVER delete a sent row.
	if err := s.ReleasePaymentEmailClaim(ctx, evID, tmpl); err != nil {
		t.Fatalf("release after sent: %v", err)
	}
	stillClaimed, err := s.ClaimPaymentEmail(ctx, evID, tmpl, "acct_1", "2026-12-26", now)
	if err != nil || stillClaimed {
		t.Fatalf("claim after sent must be false: got=%v err=%v", stillClaimed, err)
	}

	// Counts aggregate correctly.
	counts, err := s.PaymentEmailCounts(ctx, "2026-12-25")
	if err != nil {
		t.Fatalf("counts: %v", err)
	}
	if len(counts) != 1 || counts[0].Template != tmpl || counts[0].Status != storage.EmailStatusSent || counts[0].Count != 1 {
		t.Fatalf("counts = %+v", counts)
	}

	// Stale 'claimed' row (crash between claim and finish) is eligible for reclaim.
	wallNow := time.Now().UTC()
	staleID := "prepaid:stripe:tx:stripe:pi_stale"
	if ok, err := s.ClaimPaymentEmail(ctx, staleID, tmpl, "acct_1", "2026-12-26", wallNow.Add(-11*time.Minute)); err != nil || !ok {
		t.Fatalf("seed stale claim: ok=%v err=%v", ok, err)
	}
	if has, err := s.HasPaymentEmail(ctx, staleID, tmpl); err != nil || has {
		t.Fatalf("stale claim should not block HasPaymentEmail: has=%v err=%v", has, err)
	}
	if reclaimed, err := s.ClaimPaymentEmail(ctx, staleID, tmpl, "acct_1", "2026-12-26", wallNow); err != nil || !reclaimed {
		t.Fatalf("stale claim should be reclaimable: reclaimed=%v err=%v", reclaimed, err)
	}
	if has, err := s.HasPaymentEmail(ctx, staleID, tmpl); err != nil || !has {
		t.Fatalf("fresh claim should block HasPaymentEmail: has=%v err=%v", has, err)
	}

	// Invalid status rejected.
	if err := s.FinishPaymentEmail(ctx, evID, tmpl, "bogus", "", now); err == nil {
		t.Fatal("expected invalid status error")
	}
}
