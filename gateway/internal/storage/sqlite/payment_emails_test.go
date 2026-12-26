package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestPaymentEmailLogLifecycle(t *testing.T) {
	s, ctx, now := newTestStore(t), context.Background(), time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	id, tmpl := "prepaid:stripe:tx:stripe:pi_abc", storage.EmailTemplatePaymentTopUpConfirmed
	if ok, err := s.ClaimPaymentEmail(ctx, id, tmpl, "acct_1", "2026-12-26", now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := s.ClaimPaymentEmail(ctx, id, tmpl, "acct_1", "2026-12-26", now); err != nil || ok {
		t.Fatalf("dup claim: %v %v", ok, err)
	}
	if has, err := s.HasPaymentEmail(ctx, id, tmpl, now); err != nil || !has {
		t.Fatalf("has: %v %v", has, err)
	}
	if err := s.ReleasePaymentEmailClaim(ctx, id, tmpl); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimPaymentEmail(ctx, id, tmpl, "acct_1", "2026-12-26", now); err != nil || !ok {
		t.Fatalf("reclaim: %v %v", ok, err)
	}
	if err := s.FinishPaymentEmail(ctx, id, tmpl, storage.EmailStatusSent, "msg_1", now); err != nil {
		t.Fatal(err)
	}
	_ = s.ReleasePaymentEmailClaim(ctx, id, tmpl)
	if ok, err := s.ClaimPaymentEmail(ctx, id, tmpl, "acct_1", "2026-12-26", now); err != nil || ok {
		t.Fatalf("claim after sent: %v %v", ok, err)
	}
	counts, err := s.PaymentEmailCounts(ctx, "2026-12-25")
	if err != nil || len(counts) != 1 || counts[0].Count != 1 || counts[0].Status != storage.EmailStatusSent {
		t.Fatalf("counts: %+v %v", counts, err)
	}
	stale := "prepaid:stripe:tx:stripe:pi_stale"
	if ok, err := s.ClaimPaymentEmail(ctx, stale, tmpl, "acct_1", "2026-12-26", now.Add(-11*time.Minute)); err != nil || !ok {
		t.Fatalf("seed stale: %v %v", ok, err)
	}
	if has, err := s.HasPaymentEmail(ctx, stale, tmpl, now); err != nil || has {
		t.Fatalf("stale has: %v %v", has, err)
	}
	if ok, err := s.ClaimPaymentEmail(ctx, stale, tmpl, "acct_1", "2026-12-26", now); err != nil || !ok {
		t.Fatalf("stale reclaim 2: %v %v", ok, err)
	}
	if ok, err := s.ClaimPaymentEmail(ctx, stale, tmpl, "acct_1", "2026-12-26", now.Add(11*time.Minute)); err != nil || !ok {
		t.Fatalf("stale reclaim 3: %v %v", ok, err)
	}
	if ok, err := s.ClaimPaymentEmail(ctx, stale, tmpl, "acct_1", "2026-12-26", now.Add(22*time.Minute)); err != nil || ok {
		t.Fatalf("stale reclaim must stop after max attempts: %v %v", ok, err)
	}
	if has, err := s.HasPaymentEmail(ctx, stale, tmpl, now.Add(22*time.Minute)); err != nil || !has {
		t.Fatalf("exhausted stale claim must report handled: %v %v", has, err)
	}
	if err := s.FinishPaymentEmail(ctx, id, tmpl, "bogus", "", now); err == nil {
		t.Fatal("expected invalid status error")
	}
	failID := "prepaid:stripe:tx:stripe:pi_term_fail"
	if ok, err := s.ClaimPaymentEmail(ctx, failID, tmpl, "acct_1", "2026-12-26", now); err != nil || !ok {
		t.Fatalf("claim fail: %v %v", ok, err)
	}
	if err := s.FinishPaymentEmail(ctx, failID, tmpl, storage.EmailStatusFailed, "", now); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleasePaymentEmailClaim(ctx, failID, tmpl); err != nil {
		t.Fatal(err)
	}
	if has, err := s.HasPaymentEmail(ctx, failID, tmpl, now); err != nil || !has {
		t.Fatalf("terminal failed row must survive ReleasePaymentEmailClaim: has=%v err=%v", has, err)
	}
}
