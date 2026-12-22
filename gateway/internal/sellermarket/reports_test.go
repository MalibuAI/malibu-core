package sellermarket

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func pendingCases(t *testing.T, s *Store) map[string]ReportAction {
	t.Helper()
	list, err := s.ListReportActions(context.Background(), ReportActionPending, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]ReportAction{}
	for _, a := range list {
		out[a.SellerAccountID] = a
	}
	return out
}

// SPEC-056 R009 store: a report stops every offer with the key, deny-lists
// it, keeps a history row and opens one case per holder (deleted offers
// included); a replay opens nothing for a seller that already has a case,
// while a later holder still gets one.
func TestStolenKeyReportStore(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	mustCreate(t, s, testOffer("off_1", "acct_a", "fpx"))
	mini := testOffer("off_2", "acct_a", "fpx")
	mini.Model = "gpt-5.1-mini"
	mustCreate(t, s, mini)
	// acct_b listed the key, then deleted the offer before the report.
	mustCreate(t, s, testOffer("off_b", "acct_b", "fpx_b"))
	if err := s.DeleteOffer(ctx, "acct_b", "off_b"); err != nil {
		t.Fatal(err)
	}

	// A key nobody listed writes nothing.
	if listed, err := s.KeyEverListed(ctx, "fp_none"); err != nil || listed {
		t.Fatalf("KeyEverListed(fp_none) = %v %v", listed, err)
	}
	if opened, _, err := s.RecordStolenKeyReport(ctx, "openai", "fp_none", "203.0.113.9", now); err != nil || len(opened) != 0 {
		t.Fatalf("no-match report = %v %v", opened, err)
	}
	if d, _ := s.IsDenied(ctx, "fp_none"); d {
		t.Fatal("no-match report must not deny-list")
	}

	opened, _, err := s.RecordStolenKeyReport(ctx, "openai", "fpx", "203.0.113.9", now)
	if err != nil || len(opened) != 1 || opened[0] != "acct_a" {
		t.Fatalf("report = %v %v", opened, err)
	}
	for _, id := range []string{"off_1", "off_2"} {
		if o, _ := s.GetOffer(ctx, id); o.Status != OfferStatusReported {
			t.Fatalf("%s status = %s", id, o.Status)
		}
	}
	if d, _ := s.IsDenied(ctx, "fpx"); !d {
		t.Fatal("reported key not deny-listed")
	}
	a := pendingCases(t, s)["acct_a"]
	if a.Action != ReportActionFreeze || !strings.HasPrefix(a.CaseID, "skr_") || a.ReporterIP != "203.0.113.9" || a.UpdatedAt != "" {
		t.Fatalf("case = %+v", a)
	}

	// Deleting before the report does not escape it.
	if listed, _ := s.KeyEverListed(ctx, "fpx_b"); !listed {
		t.Fatal("deleted holder forgotten")
	}
	if opened, _, err := s.RecordStolenKeyReport(ctx, "openai", "fpx_b", "203.0.113.9", now); err != nil || len(opened) != 1 || opened[0] != "acct_b" {
		t.Fatalf("report after delete = %v %v", opened, err)
	}

	// A replay, under any provider, opens nothing new.
	if opened, _, err := s.RecordStolenKeyReport(ctx, "other", "fpx", "198.51.100.1", now); err != nil || len(opened) != 0 {
		t.Fatalf("replay = %v %v", opened, err)
	}

	// The operator clears the entry; a later holder of the key still gets a
	// case, the cleared seller does not.
	if err := s.RemoveDenied(ctx, "fpx", "cleared after review", now); err != nil {
		t.Fatal(err)
	}
	later := testOffer("off_c", "acct_c", "fpx")
	later.Model = "gpt-5.1-nano"
	mustCreate(t, s, later)
	if opened, stopped, err := s.RecordStolenKeyReport(ctx, "openai", "fpx", "198.51.100.1", now); err != nil || len(opened) != 1 || opened[0] != "acct_c" || stopped != 1 {
		t.Fatalf("report of a later holder = %v %d %v", opened, stopped, err)
	}
	// acct_c's case exists now: a replay stops its relisted offer again but
	// opens nothing (the router then reloads and warns).
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_offers SET status = 'active' WHERE id = 'off_c'`); err != nil {
		t.Fatal(err)
	}
	if opened, stopped, err := s.RecordStolenKeyReport(ctx, "openai", "fpx", "198.51.100.1", now); err != nil || len(opened) != 0 || stopped != 1 {
		t.Fatalf("replay after relisting = %v %d %v", opened, stopped, err)
	}

	// A key the operator imported first pages instead of freezing.
	mustCreate(t, s, testOffer("off_i", "acct_i", "fpimp"))
	if _, err := s.ImportDenied(ctx, []string{"fpimp"}, now); err != nil {
		t.Fatal(err)
	}
	if opened, _, err := s.RecordStolenKeyReport(ctx, "openai", "fpimp", "203.0.113.9", now); err != nil || len(opened) != 1 {
		t.Fatalf("report of an imported key = %v %v", opened, err)
	}
	if a := pendingCases(t, s)["acct_i"]; a.Action != ReportActionPage {
		t.Fatalf("imported key case = %+v", a)
	}
}

// Report cases are claimed once per attempt, worked oldest attempt first,
// and retried no sooner than the cutoff.
func TestReportActionClaimAndFinish(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	mustCreate(t, s, testOffer("off_1", "acct_a", "fpx"))
	if _, _, err := s.RecordStolenKeyReport(ctx, "openai", "fpx", "203.0.113.9", now); err != nil {
		t.Fatal(err)
	}
	due, err := s.DueReportActions(ctx, now, 0)
	if err != nil || len(due) != 1 {
		t.Fatalf("due = %+v %v", due, err)
	}
	a := due[0]
	if won, err := s.ClaimReportAction(ctx, a, now); err != nil || !won {
		t.Fatalf("first claim = %v %v", won, err)
	}
	// A second worker (another colour) holding the same snapshot loses.
	if won, _ := s.ClaimReportAction(ctx, a, now); won {
		t.Fatal("same attempt claimed twice")
	}
	if err := s.FinishReportAction(ctx, a.CaseID, ReportActionPending, "coordinator down"); err != nil {
		t.Fatal(err)
	}
	// Not due again before the retry cutoff passes the last attempt.
	if due, _ := s.DueReportActions(ctx, now.Add(-time.Second), 0); len(due) != 0 {
		t.Fatalf("retried too soon: %+v", due)
	}
	due, _ = s.DueReportActions(ctx, now.Add(time.Minute), 0)
	if len(due) != 1 || due[0].Attempts != 1 || due[0].LastError != "coordinator down" {
		t.Fatalf("due after cutoff = %+v", due)
	}
	if won, _ := s.ClaimReportAction(ctx, due[0], now.Add(time.Minute)); !won {
		t.Fatal("second attempt not claimed")
	}
	if err := s.FinishReportAction(ctx, a.CaseID, ReportActionNeedsReview, "partner"); err != nil {
		t.Fatal(err)
	}
	if due, _ := s.DueReportActions(ctx, now.Add(time.Hour), 0); len(due) != 0 {
		t.Fatalf("finished case still due: %+v", due)
	}
	list, _ := s.ListReportActions(ctx, ReportActionNeedsReview, 0)
	if len(list) != 1 || list[0].Attempts != 2 {
		t.Fatalf("needs_review = %+v", list)
	}
	if err := s.DeleteOffer(ctx, "acct_x", "off_1"); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("delete by another seller: %v", err)
	}
}
