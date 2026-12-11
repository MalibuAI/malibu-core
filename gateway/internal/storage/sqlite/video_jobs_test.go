package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func testVideoJob(id, account string, now time.Time) storage.VideoJob {
	return storage.VideoJob{JobID: id, AccountID: account, RequestID: "vid_" + id, HoldID: "mh_" + id, Model: "m", Size: "720x1280",
		UpstreamBase: "https://up.example", UpstreamID: "up_" + id, Seconds: 8, Status: storage.VideoStatusQueued, CreatedAt: now, DeadlineAt: now.Add(time.Hour), NextPollAt: now, UpdatedAt: now}
}

func TestVideoJobsStore(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for i, id := range []string{"a", "b"} {
		if ok, err := s.InsertVideoJob(ctx, testVideoJob(id, "acct", now.Add(time.Duration(i)*time.Second)), 2, 3); err != nil || !ok {
			t.Fatalf("insert %s: %v %v", id, ok, err)
		}
	}
	if ok, err := s.InsertVideoJob(ctx, testVideoJob("c", "acct", now), 2, 3); err != nil || ok {
		t.Fatalf("per-account cap not enforced: %v %v", ok, err)
	}
	if ok, _ := s.InsertVideoJob(ctx, testVideoJob("d", "other", now), 2, 3); !ok {
		t.Fatal("another account refused under the cap")
	}
	if ok, _ := s.InsertVideoJob(ctx, testVideoJob("e", "third", now), 2, 3); ok {
		t.Fatal("total cap not enforced")
	}
	if acct, total, err := s.CountOpenVideoJobs(ctx, "acct"); err != nil || acct != 2 || total != 3 {
		t.Fatalf("counts = %d %d %v", acct, total, err)
	}
	if _, err := s.GetVideoJob(ctx, "zz"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing job: %v", err)
	}
	j, err := s.GetVideoJobByRequest(ctx, "vid_a")
	if err != nil || j.JobID != "a" || !j.CreatedAt.Equal(now) || j.Version != 0 {
		t.Fatalf("by request = %+v %v", j, err)
	}

	// Leases: one owner at a time until the lease lapses.
	if got, _ := s.ClaimVideoJobs(ctx, "o1", now, now.Add(time.Minute), 10); len(got) != 2 {
		t.Fatalf("claimed %d jobs, want only the 2 due", len(got))
	}
	now = now.Add(time.Second)
	claimed, err := s.ClaimVideoJobs(ctx, "o1", now, now.Add(time.Minute), 10)
	if err != nil || len(claimed) != 3 {
		t.Fatalf("claim o1 = %d %v", len(claimed), err)
	}
	if got, _ := s.ClaimVideoJobs(ctx, "o2", now, now.Add(time.Minute), 10); len(got) != 0 {
		t.Fatalf("o2 claimed %d leased jobs", len(got))
	}
	if got, _ := s.ClaimVideoJobs(ctx, "o2", now.Add(time.Minute), now.Add(2*time.Minute), 10); len(got) != 3 {
		t.Fatalf("o2 did not take over lapsed leases: %d", len(got))
	}

	// Version check: a stale writer loses; a terminal row never changes.
	j, _ = s.GetVideoJob(ctx, "a")
	stale := j
	j.Status, j.CloseOutcome = storage.VideoStatusCompleted, "succeeded"
	if ok, err := s.UpdateVideoJob(ctx, j); err != nil || !ok {
		t.Fatalf("update: %v %v", ok, err)
	}
	stale.CloseOutcome = "cancelled"
	if ok, _ := s.UpdateVideoJob(ctx, stale); ok {
		t.Fatal("stale version overwrote the row")
	}
	j.Version++
	j.Status = storage.VideoStatusFailed
	if ok, _ := s.UpdateVideoJob(ctx, j); ok {
		t.Fatal("terminal row changed")
	}

	// Listing is newest first with an exclusive cursor.
	page, err := s.ListVideoJobs(ctx, "acct", "", 1)
	if err != nil || len(page) != 1 || page[0].JobID != "b" {
		t.Fatalf("page 1 = %+v %v", page, err)
	}
	if page, _ = s.ListVideoJobs(ctx, "acct", "b", 10); len(page) != 1 || page[0].JobID != "a" {
		t.Fatalf("page 2 = %+v", page)
	}
	if _, err := s.ListVideoJobs(ctx, "acct", "d", 10); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cursor from another account: %v", err)
	}

	// Prune removes only terminal rows older than the cutoff.
	if n, err := s.PruneVideoJobs(ctx, now.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune = %d %v", n, err)
	}
	if _, err := s.GetVideoJob(ctx, "b"); err != nil {
		t.Fatalf("open job pruned: %v", err)
	}
}

func TestVideoJobsStoreAccountingAndStats(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	a := testVideoJob("a", "acct", now)
	b := testVideoJob("b", "acct", now.Add(time.Second))
	b.UpstreamID = ""
	for _, j := range []storage.VideoJob{a, b} {
		if ok, err := s.InsertVideoJob(ctx, j, 2, 10); err != nil || !ok {
			t.Fatalf("insert %s: %v %v", j.JobID, ok, err)
		}
	}
	// The same upstream job cannot back two rows.
	dup := testVideoJob("c", "other", now)
	dup.UpstreamID = a.UpstreamID
	if _, err := s.InsertVideoJob(ctx, dup, 2, 10); err == nil {
		t.Fatal("duplicate upstream job accepted")
	}
	// Recording another job's upstream id is refused distinctly.
	bb, _ := s.GetVideoJob(ctx, "b")
	bb.UpstreamID = a.UpstreamID
	if _, err := s.UpdateVideoJob(ctx, bb); !errors.Is(err, storage.ErrVideoUpstreamTaken) {
		t.Fatalf("taken upstream id: %v", err)
	}
	// Jobs the upstream never accepted are not listed.
	if jobs, err := s.ListVideoJobs(ctx, "acct", "", 10); err != nil || len(jobs) != 1 || jobs[0].JobID != "a" {
		t.Fatalf("list = %+v %v", jobs, err)
	}
	// A decided refund no longer counts toward the caps.
	got, _ := s.GetVideoJob(ctx, "b")
	got.CloseOutcome, got.UpdatedAt = "cancelled", now.Add(2*time.Second)
	if ok, err := s.UpdateVideoJob(ctx, got); err != nil || !ok {
		t.Fatalf("decide: %v %v", ok, err)
	}
	if acct, _, _ := s.CountOpenVideoJobs(ctx, "acct"); acct != 1 {
		t.Fatalf("open count with a pending refund = %d, want 1", acct)
	}
	created, cancelled, err := s.CountRecentVideoJobs(ctx, "acct", now.Add(-time.Hour))
	if err != nil || created != 2 || cancelled != 1 {
		t.Fatalf("recent = %d %d %v", created, cancelled, err)
	}
	if created, _, _ := s.CountRecentVideoJobs(ctx, "acct", now.Add(time.Minute)); created != 0 {
		t.Fatalf("recent after the window = %d", created)
	}
	if due, err := s.VideoJobsDue(ctx, now.Add(-time.Minute)); err != nil || due {
		t.Fatalf("due before any poll time: %v %v", due, err)
	}
	if due, _ := s.VideoJobsDue(ctx, now.Add(time.Minute)); !due {
		t.Fatal("due jobs not reported")
	}
	st, err := s.VideoJobStats(ctx, now.Add(2*time.Hour))
	if err != nil || st.Open != 2 || st.PendingClose != 1 || st.OldestPendingClose <= 0 || st.Overdue != time.Hour {
		t.Fatalf("stats = %+v %v", st, err)
	}
	// Deleting content applies only to completed jobs.
	if err := s.MarkVideoContentDeleted(ctx, "a", now); err != nil {
		t.Fatal(err)
	}
	if j, _ := s.GetVideoJob(ctx, "a"); !j.ExpiresAt.IsZero() {
		t.Fatalf("open job's expiry changed: %v", j.ExpiresAt)
	}
	a, _ = s.GetVideoJob(ctx, "a")
	a.Status, a.ExpiresAt = storage.VideoStatusCompleted, now.Add(time.Hour)
	if ok, _ := s.UpdateVideoJob(ctx, a); !ok {
		t.Fatal("complete")
	}
	if err := s.MarkVideoContentDeleted(ctx, "a", now); err != nil {
		t.Fatal(err)
	}
	if j, _ := s.GetVideoJob(ctx, "a"); !j.ExpiresAt.Equal(now) {
		t.Fatalf("deleted content expiry = %v", j.ExpiresAt)
	}
}
