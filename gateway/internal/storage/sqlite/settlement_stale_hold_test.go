package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	staleHoldWindow = "2026-05-29"
	staleHoldGrace  = 24 * time.Hour
)

// staleHoldFixture reserves an active settlement hold that expired one
// minute after it was created.
func staleHoldFixture(t *testing.T, store *Store, accountID, requestID string, created time.Time, funding string) storage.ActiveReservation {
	t.Helper()
	ctx := context.Background()
	if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: accountID, RequestID: requestID, WindowDate: staleHoldWindow,
		RequestedTokens: 10, DailyQuota: 1000, CreatedAt: created, ExpiresAt: created.Add(time.Minute),
		FundingSource: funding,
	}); err != nil {
		t.Fatalf("ReserveQuota %s: %v", requestID, err)
	}
	if err := store.MarkReservationSettlementHold(ctx, accountID, requestID); err != nil {
		t.Fatalf("MarkReservationSettlementHold %s: %v", requestID, err)
	}
	return storage.ActiveReservation{AccountID: accountID, RequestID: requestID, CreatedAt: created}
}

func staleHoldAttempt(t *testing.T, store *Store, reservation storage.ActiveReservation) {
	t.Helper()
	if err := store.MarkSettlementReconcileAttempt(context.Background(), reservation); err != nil {
		t.Fatalf("MarkSettlementReconcileAttempt %s: %v", reservation.RequestID, err)
	}
}

func staleHoldReview(t *testing.T, store *Store, reservation storage.ActiveReservation, reason string, at time.Time) {
	t.Helper()
	staleHoldAttempt(t, store, reservation)
	if err := store.MarkSettlementHoldOperatorReview(context.Background(), reservation, reason, at); err != nil {
		t.Fatalf("MarkSettlementHoldOperatorReview %s: %v", reservation.RequestID, err)
	}
}

func staleHoldStatus(t *testing.T, store *Store, accountID, requestID string) string {
	t.Helper()
	var status string
	if err := store.db.QueryRow(`SELECT status FROM quota_reservations WHERE account_id = ? AND request_id = ?`, accountID, requestID).Scan(&status); err != nil {
		t.Fatalf("status %s: %v", requestID, err)
	}
	return status
}

func staleHoldCandidateIDs(t *testing.T, store *Store, now time.Time) []string {
	t.Helper()
	candidates, err := store.ListStaleSettlementHoldCandidates(context.Background(), now, staleHoldGrace, storage.StaleSettlementHoldCursor{}, 100)
	if err != nil {
		t.Fatalf("ListStaleSettlementHoldCandidates: %v", err)
	}
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.RequestID)
	}
	sort.Strings(ids)
	return ids
}

func TestListStaleSettlementHoldCandidatesSelectsOnlyPastGraceNotFoundReview(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	const account = "acct_stale_list"
	createAccount(t, store, account)
	created := fixedTime()
	now := created.Add(time.Minute + staleHoldGrace + time.Hour)

	// Eligible: operator review for coordinator_finality_not_found, expired
	// more than the grace ago.
	staleHoldReview(t, store, staleHoldFixture(t, store, account, "req_eligible", created, ""), StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	// Same review, but its expiry is within the grace.
	freshCreated := now.Add(-time.Hour)
	staleHoldReview(t, store, staleHoldFixture(t, store, account, "req_fresh", freshCreated, ""), StaleSettlementHoldReviewReason, freshCreated.Add(2*time.Minute))
	// Other review reasons are left for the operator.
	staleHoldReview(t, store, staleHoldFixture(t, store, account, "req_missing_candidate", created, ""), "missing_fallback_candidate", created.Add(2*time.Hour))
	staleHoldReview(t, store, staleHoldFixture(t, store, account, "req_missing_binding", created, ""), "missing_internal_request_binding", created.Add(2*time.Hour))
	// An old coordinator not-found that never reached operator review.
	notFound := staleHoldFixture(t, store, account, "req_not_found_only", created, "")
	staleHoldAttempt(t, store, notFound)
	if _, err := store.RecordSettlementFinalityNotFound(ctx, notFound, created.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSettlementReconcileResult(ctx, notFound, "coordinator_404_held", created.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A plain held retry.
	held := staleHoldFixture(t, store, account, "req_held_retry", created, "")
	staleHoldAttempt(t, store, held)
	if err := store.RecordSettlementReconcileResult(ctx, held, "held", created.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// No reconcile attempt row at all.
	staleHoldFixture(t, store, account, "req_never_attempted", created, "")
	// Allowance-funded hold in the same review.
	staleHoldReview(t, store, staleHoldFixture(t, store, account, "req_allowance", created, storage.FundingSourceAllowance), StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	// An ordinary (unheld) active reservation is the plain reaper's.
	if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: account, RequestID: "req_unheld", WindowDate: staleHoldWindow,
		RequestedTokens: 10, DailyQuota: 1000, CreatedAt: created, ExpiresAt: created.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.ListStaleSettlementHoldCandidates(ctx, now, time.Hour, storage.StaleSettlementHoldCursor{}, 100); err == nil {
		t.Fatal("grace below the minimum was accepted")
	}
	if got := staleHoldCandidateIDs(t, store, now); strings.Join(got, ",") != "req_eligible" {
		t.Fatalf("candidates=%v want [req_eligible]", got)
	}
	// Listing changes nothing.
	if status := staleHoldStatus(t, store, account, "req_eligible"); status != "active" {
		t.Fatalf("listing moved the hold: %s", status)
	}
}

func TestListStaleSettlementHoldCandidatesSkipsWalletBoundHold(t *testing.T) {
	store := newTestStore(t)
	const account = "acct_stale_wallet"
	createAccount(t, store, account)
	created := fixedTime()
	staleHoldReview(t, store, staleHoldFixture(t, store, account, "req_wallet", created, ""), StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	now := created.Add(48 * time.Hour)
	if got := staleHoldCandidateIDs(t, store, now); len(got) != 1 {
		t.Fatalf("setup: candidates=%v want the unbound hold", got)
	}
	// Bind the quota row to a wallet-session reservation; the wallet
	// session row itself is not needed for this predicate.
	if _, err := store.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO wallet_session_reservations(session_id, request_id, account_id, reserved_tokens, status, expires_at, created_at)
		VALUES('s_stale', 'req_wallet', ?, 10, 'active', ?, ?)`, account, encodeTime(created.Add(time.Minute)), encodeTime(created)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		t.Fatal(err)
	}
	if got := staleHoldCandidateIDs(t, store, now); len(got) != 0 {
		t.Fatalf("wallet-bound hold listed: %v", got)
	}
}

func TestMarkStaleSettlementHoldOnMigratedSchema(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	// The migrated quota_reservations CHECK admits stale_held.
	var ddl string
	if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'quota_reservations'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ddl, "'stale_held'") {
		t.Fatalf("quota_reservations status CHECK lacks stale_held: %s", ddl)
	}
	const account = "acct_stale_mark"
	createAccount(t, store, account)
	created := fixedTime()
	reservation := staleHoldFixture(t, store, account, "req_mark", created, "")
	staleHoldReview(t, store, reservation, StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	now := created.Add(48 * time.Hour)
	_, reservedBefore, err := store.DailyUsage(ctx, account, staleHoldWindow)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStaleSettlementHold(ctx, reservation, now, time.Hour); err == nil {
		t.Fatal("grace below the minimum was accepted")
	}
	if err := store.MarkStaleSettlementHold(ctx, reservation, now, staleHoldGrace); err != nil {
		t.Fatalf("MarkStaleSettlementHold: %v", err)
	}
	var status, lastResult string
	var settledTokens int64
	if err := store.db.QueryRow(`SELECT qr.status, qr.settled_tokens, sra.last_result FROM quota_reservations qr
		JOIN settlement_reconcile_attempts sra ON sra.account_id = qr.account_id AND sra.request_id = qr.request_id
		WHERE qr.request_id = 'req_mark'`).Scan(&status, &settledTokens, &lastResult); err != nil {
		t.Fatal(err)
	}
	if status != "stale_held" || settledTokens != 0 || !strings.HasPrefix(lastResult, "stale_held_aged_out@") {
		t.Fatalf("aged-out row status=%s settled_tokens=%d last_result=%q", status, settledTokens, lastResult)
	}
	var usageEvents int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE request_id = 'req_mark'`).Scan(&usageEvents); err != nil || usageEvents != 0 {
		t.Fatalf("age-out wrote %d usage events (err=%v), want none", usageEvents, err)
	}
	// The hold's own window no longer counts it.
	_, reservedAfter, err := store.DailyUsage(ctx, account, staleHoldWindow)
	if err != nil || reservedBefore-reservedAfter != 10 {
		t.Fatalf("reserved before=%d after=%d err=%v, want a drop of 10", reservedBefore, reservedAfter, err)
	}
	// Terminal: a second mark and a settle both fail.
	if err := store.MarkStaleSettlementHold(ctx, reservation, now, staleHoldGrace); !errors.Is(err, storage.ErrReservationNotFound) {
		t.Fatalf("second mark err=%v", err)
	}
	if err := store.SettleReservation(ctx, storage.ReservationSettlement{
		ExpectedReservationCreatedAt: created, AccountID: account, RequestID: "req_mark",
		PromptTokens: 1, CompletionTokens: 1, MaxTotalTokens: 10, TokenSource: "provider_reported", Outcome: "ok", SettledAt: now,
	}); !errors.Is(err, storage.ErrReservationTerminal) {
		t.Fatalf("settle after age-out err=%v", err)
	}
}

func TestMarkStaleSettlementHoldRechecksPredicate(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	const account = "acct_stale_recheck"
	createAccount(t, store, account)
	created := fixedTime()
	now := created.Add(48 * time.Hour)
	// Listed, then the review is cleared before the mark: the mark loses.
	reservation := staleHoldFixture(t, store, account, "req_cleared", created, "")
	staleHoldReview(t, store, reservation, StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	if _, err := store.db.Exec(`UPDATE settlement_reconcile_attempts SET operator_review = 0 WHERE request_id = 'req_cleared'`); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStaleSettlementHold(ctx, reservation, now, staleHoldGrace); !errors.Is(err, storage.ErrReservationNotFound) {
		t.Fatalf("mark after review cleared err=%v", err)
	}
	// Another review reason never marks.
	other := staleHoldFixture(t, store, account, "req_other_reason", created, "")
	staleHoldReview(t, store, other, "missing_fallback_candidate", created.Add(2*time.Hour))
	if err := store.MarkStaleSettlementHold(ctx, other, now, staleHoldGrace); !errors.Is(err, storage.ErrReservationNotFound) {
		t.Fatalf("mark with another reason err=%v", err)
	}
	for _, id := range []string{"req_cleared", "req_other_reason"} {
		if status := staleHoldStatus(t, store, account, id); status != "active" {
			t.Fatalf("%s status=%s want active", id, status)
		}
	}
}

func TestMarkStaleSettlementHoldConcurrentSettleExactlyOneWins(t *testing.T) {
	for i := 0; i < 8; i++ {
		ctx := context.Background()
		store := newTestStore(t)
		const account = "acct_stale_race"
		createAccount(t, store, account)
		created := fixedTime()
		reservation := staleHoldFixture(t, store, account, "req_race", created, "")
		staleHoldReview(t, store, reservation, StaleSettlementHoldReviewReason, created.Add(time.Hour))
		now := created.Add(48 * time.Hour)

		var wg sync.WaitGroup
		var settleErr, markErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			settleErr = store.SettleReservation(ctx, storage.ReservationSettlement{
				ExpectedReservationCreatedAt: created, AccountID: account, RequestID: "req_race",
				PromptTokens: 2, CompletionTokens: 3, MaxTotalTokens: 10,
				TokenSource: "provider_reported", Outcome: "spec022_verified", SettledAt: now,
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			markErr = store.MarkStaleSettlementHold(ctx, reservation, now, staleHoldGrace)
		}()
		close(start)
		wg.Wait()
		status := staleHoldStatus(t, store, account, "req_race")
		switch {
		case settleErr == nil && errors.Is(markErr, storage.ErrReservationNotFound) && status == "settled":
		case errors.Is(settleErr, storage.ErrReservationTerminal) && markErr == nil && status == "stale_held":
		default:
			t.Fatalf("iteration %d: settleErr=%v markErr=%v status=%s, want exactly one winner", i, settleErr, markErr, status)
		}
	}
}

func TestStaleSettlementHoldAgeOutHonorsOwnerInstance(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	blue := openInstanceStore(t, path, "blue")
	green := openInstanceStore(t, path, "green")
	legacy := openInstanceStore(t, path, "")
	const account = "acct_stale_owner"
	createAccount(t, blue, account)
	created := fixedTime()
	reservations := map[string]storage.ActiveReservation{}
	for _, tc := range []struct {
		store *Store
		id    string
	}{{blue, "req_blue"}, {green, "req_green"}, {legacy, "req_legacy"}} {
		reservations[tc.id] = staleHoldFixture(t, tc.store, account, tc.id, created, "")
		staleHoldReview(t, tc.store, reservations[tc.id], StaleSettlementHoldReviewReason, created.Add(time.Hour))
	}
	now := created.Add(48 * time.Hour)
	if got := staleHoldCandidateIDs(t, blue, now); strings.Join(got, ",") != "req_blue,req_legacy" {
		t.Fatalf("blue candidates=%v want own and legacy rows", got)
	}
	if got := staleHoldCandidateIDs(t, legacy, now); strings.Join(got, ",") != "req_legacy" {
		t.Fatalf("legacy candidates=%v want only legacy rows", got)
	}
	// The CAS enforces ownership too.
	if err := blue.MarkStaleSettlementHold(ctx, reservations["req_green"], now, staleHoldGrace); !errors.Is(err, storage.ErrReservationNotFound) {
		t.Fatalf("blue marked green's row: err=%v", err)
	}
	if err := green.MarkStaleSettlementHold(ctx, reservations["req_green"], now, staleHoldGrace); err != nil {
		t.Fatalf("green mark: %v", err)
	}
	if err := legacy.MarkStaleSettlementHold(ctx, reservations["req_blue"], now, staleHoldGrace); !errors.Is(err, storage.ErrReservationNotFound) {
		t.Fatalf("legacy marked blue's row: err=%v", err)
	}
}

// Relay-blind holds are never listed, and the CAS re-checks it: a hold that
// becomes relay-blind after listing is not aged out.
func TestStaleSettlementHoldAgeOutSkipsRelayBlindHold(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	const account = "acct_stale_relay_blind"
	createAccount(t, store, account)
	created := fixedTime()
	now := created.Add(48 * time.Hour)
	// Reserved with relay-blind metadata.
	if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: account, RequestID: "req_rb_meta", WindowDate: staleHoldWindow,
		RequestedTokens: 10, DailyQuota: 1000, CreatedAt: created, ExpiresAt: created.Add(time.Minute),
		RelayBlind: &storage.RelayBlindMetadata{
			RequestedPrivacyMode: "relay_blind_required", EffectivePrivacyOutcome: "relay_blind_satisfied",
			EnvelopeDigest: strings.Repeat("a", 64), KeyRecordDigest: strings.Repeat("b", 64), KID: "kid",
			ProviderBindingDigest: strings.Repeat("c", 64), InputTokenUpperBound: 5, MaxOutputTokens: 5,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkReservationSettlementHold(ctx, account, "req_rb_meta"); err != nil {
		t.Fatal(err)
	}
	staleHoldReview(t, store, storage.ActiveReservation{AccountID: account, RequestID: "req_rb_meta", CreatedAt: created}, StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	plain := staleHoldFixture(t, store, account, "req_plain", created, "")
	staleHoldReview(t, store, plain, StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	if got := staleHoldCandidateIDs(t, store, now); strings.Join(got, ",") != "req_plain" {
		t.Fatalf("candidates=%v want only the plain hold", got)
	}
	// Listed, then bound to a relay-blind internal request before the CAS.
	if _, err := store.db.Exec(`UPDATE quota_reservations SET relay_blind_internal_request_id = 'rb_internal' WHERE request_id = 'req_plain'`); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStaleSettlementHold(ctx, plain, now, staleHoldGrace); !errors.Is(err, storage.ErrReservationNotFound) {
		t.Fatalf("MarkStaleSettlementHold err=%v want ErrReservationNotFound", err)
	}
	if got := staleHoldStatus(t, store, account, "req_plain"); got != "active" {
		t.Fatalf("status=%s want active", got)
	}
}

func TestListStaleSettlementHoldCandidatesResumesAfterCursor(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	const account = "acct_stale_cursor"
	createAccount(t, store, account)
	created := fixedTime()
	now := created.Add(48 * time.Hour)
	// req_b and req_c share an expiry; req_a expires earlier.
	for i, id := range []string{"req_a", "req_c", "req_b"} {
		at := created
		if i > 0 {
			at = created.Add(time.Second)
		}
		staleHoldReview(t, store, staleHoldFixture(t, store, account, id, at, ""), StaleSettlementHoldReviewReason, created.Add(2*time.Hour))
	}
	list := func(after storage.StaleSettlementHoldCursor) []storage.ActiveReservation {
		t.Helper()
		got, err := store.ListStaleSettlementHoldCandidates(ctx, now, staleHoldGrace, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	ids := func(rs []storage.ActiveReservation) string {
		out := make([]string, 0, len(rs))
		for _, r := range rs {
			out = append(out, r.RequestID)
		}
		return strings.Join(out, ",")
	}
	first := list(storage.StaleSettlementHoldCursor{})
	if ids(first) != "req_a,req_b" {
		t.Fatalf("first page=%s", ids(first))
	}
	last := first[len(first)-1]
	second := list(storage.StaleSettlementHoldCursor{ExpiresAt: last.ExpiresAt, AccountID: last.AccountID, RequestID: last.RequestID})
	if ids(second) != "req_c" {
		t.Fatalf("second page=%s", ids(second))
	}
}
