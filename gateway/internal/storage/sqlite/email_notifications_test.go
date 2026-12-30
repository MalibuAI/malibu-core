package sqlite

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	refillDay       = "2026-12-14"
	refillYesterday = "2026-12-13"
	refillLookback  = "2026-11-13"
)

var refillNow = time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)

type refillAccount struct {
	id, provider, email, status, quotaClass string
}

func seedRefillAccount(t *testing.T, s *Store, a refillAccount) {
	t.Helper()
	ctx := context.Background()
	if a.status == "" {
		a.status = "active"
	}
	if a.quotaClass == "" {
		a.quotaClass = "default"
	}
	if a.provider == "" {
		a.provider = "github"
	}
	if err := s.CreateAccount(ctx, storage.Account{AccountID: a.id, Status: a.status, QuotaClass: a.quotaClass, ConcurrencyClass: "default", CreatedAt: refillNow}); err != nil {
		t.Fatalf("CreateAccount %s: %v", a.id, err)
	}
	if err := s.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: a.id, Provider: a.provider, ProviderUserID: "uid-" + a.id, Email: a.email, CreatedAt: refillNow}); err != nil {
		t.Fatalf("AddAccountIdentity %s: %v", a.id, err)
	}
}

var usageSeq int

func seedUsage(t *testing.T, s *Store, accountID, windowDate string, tokens int64) string {
	t.Helper()
	usageSeq++
	reqID := fmt.Sprintf("req-%d", usageSeq)
	if _, err := s.db.Exec(`
		INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
		VALUES(?, ?, ?, ?, 0, ?, 'provider_reported', 'success', ?)`,
		reqID, accountID, windowDate, tokens, tokens, encodeTime(refillNow)); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	return reqID
}

func seedAllowanceReservation(t *testing.T, s *Store, accountID, requestID, windowDate string) {
	t.Helper()
	if _, err := s.db.Exec(`
		INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, settled_tokens, status, expires_at, created_at, funding_source)
		VALUES(?, ?, ?, 10, 10, 'settled', ?, ?, 'allowance')`,
		accountID, requestID, windowDate, encodeTime(refillNow), encodeTime(refillNow)); err != nil {
		t.Fatalf("insert reservation: %v", err)
	}
}

func refillQuery() storage.QuotaRefillQuery {
	return storage.QuotaRefillQuery{
		DayUTC: refillDay, YesterdayUTC: refillYesterday, PaidLookbackUTC: refillLookback,
		MinTokensUsedYesterday: 500_000, MaxConsecutiveUnengaged: 3,
	}
}

func candidateIDs(t *testing.T, s *Store) []string {
	t.Helper()
	got, err := s.QuotaRefillCandidates(context.Background(), refillQuery())
	if err != nil {
		t.Fatalf("QuotaRefillCandidates: %v", err)
	}
	ids := []string{}
	for _, c := range got {
		ids = append(ids, c.AccountID)
	}
	return ids
}

func TestQuotaRefillCandidatesEligibilityRules(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Eligible: GitHub, verified email, 500k exactly (split over two
	// requests) yesterday.
	seedRefillAccount(t, s, refillAccount{id: "acct_ok", email: "ok@example.com"})
	seedUsage(t, s, "acct_ok", refillYesterday, 300_000)
	seedUsage(t, s, "acct_ok", refillYesterday, 200_000)

	// Below threshold yesterday (lots of usage on other days).
	seedRefillAccount(t, s, refillAccount{id: "acct_low", email: "low@example.com"})
	seedUsage(t, s, "acct_low", refillYesterday, 499_999)
	seedUsage(t, s, "acct_low", "2026-12-12", 900_000)
	seedUsage(t, s, "acct_low", refillDay, 900_000)

	// instant_email identity, even with an email and usage.
	seedRefillAccount(t, s, refillAccount{id: "acct_inst_abc", provider: "instant_email", email: "inst@example.com"})
	seedUsage(t, s, "acct_inst_abc", refillYesterday, 900_000)
	// A GitHub identity on an instant-signup id prefix is still excluded.
	seedRefillAccount(t, s, refillAccount{id: "acct_inst_gh", email: "instgh@example.com"})
	seedUsage(t, s, "acct_inst_gh", refillYesterday, 900_000)

	// GitHub noreply alias, any case.
	seedRefillAccount(t, s, refillAccount{id: "acct_noreply", email: "123+me@Users.NoReply.GitHub.com"})
	seedUsage(t, s, "acct_noreply", refillYesterday, 900_000)

	// No email on file.
	seedRefillAccount(t, s, refillAccount{id: "acct_noemail", email: ""})
	seedUsage(t, s, "acct_noemail", refillYesterday, 900_000)

	// Blocked account.
	seedRefillAccount(t, s, refillAccount{id: "acct_blocked", email: "blocked@example.com", status: "blocked"})
	seedUsage(t, s, "acct_blocked", refillYesterday, 900_000)

	// Prepaid-only quota class.
	seedRefillAccount(t, s, refillAccount{id: "acct_prepaidclass", email: "pc@example.com", quotaClass: "prepaid"})
	seedUsage(t, s, "acct_prepaidclass", refillYesterday, 900_000)

	// Paid: prepaid marker / instant_funded marker / a dated allowance.
	for _, marker := range []string{"prepaid", "instant_funded", refillYesterday} {
		id := "acct_paid_" + marker
		seedRefillAccount(t, s, refillAccount{id: id, email: id + "@example.com"})
		seedUsage(t, s, id, refillYesterday, 900_000)
		if err := s.NoteAllowanceDay(ctx, id, marker, true, refillNow); err != nil {
			t.Fatal(err)
		}
	}

	// Paid: an allowance-funded request within the lookback.
	seedRefillAccount(t, s, refillAccount{id: "acct_allowance", email: "allow@example.com"})
	seedUsage(t, s, "acct_allowance", refillYesterday, 900_000)
	seedAllowanceReservation(t, s, "acct_allowance", "paid-req", "2026-12-01")

	// Allowance-funded usage does not count as free usage.
	seedRefillAccount(t, s, refillAccount{id: "acct_allowance_only", email: "ao@example.com"})
	paidReq := seedUsage(t, s, "acct_allowance_only", refillYesterday, 900_000)
	seedAllowanceReservation(t, s, "acct_allowance_only", paidReq, refillYesterday)

	// Unsubscribed.
	seedRefillAccount(t, s, refillAccount{id: "acct_unsub", email: "unsub@example.com"})
	seedUsage(t, s, "acct_unsub", refillYesterday, 900_000)
	if err := s.SetQuotaRefillEnabled(ctx, "acct_unsub", false, refillNow); err != nil {
		t.Fatal(err)
	}

	// Count of 3, but the account used the API on or after its last send
	// day (yesterday, a realistic previous send): the count resets and it is
	// eligible. With the usage rule this always holds, so the unengaged cap
	// only binds if that rule is relaxed (documented on the query).
	seedRefillAccount(t, s, refillAccount{id: "acct_reengaged", email: "re@example.com"})
	seedUsage(t, s, "acct_reengaged", refillYesterday, 900_000)
	if _, err := s.db.Exec(`INSERT INTO email_notification_prefs(account_id, consecutive_unengaged, updated_at) VALUES('acct_reengaged', 3, ?)`, encodeTime(refillNow)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO email_notification_log(account_id, template, day_utc, status, created_at) VALUES('acct_reengaged', 'quota_refill', ?, 'sent', ?)`, refillYesterday, encodeTime(refillNow)); err != nil {
		t.Fatal(err)
	}

	got := candidateIDs(t, s)
	want := []string{"acct_ok", "acct_reengaged"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	all, _ := s.QuotaRefillCandidates(ctx, refillQuery())
	if all[0].Email != "ok@example.com" || all[0].TokensUsedYesterday != 500_000 {
		t.Fatalf("candidate = %+v", all[0])
	}

	// A claimed day drops the account from the list.
	if ok, err := s.ClaimEmailNotification(ctx, "acct_ok", storage.EmailTemplateQuotaRefill, refillDay, refillNow); err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if got := candidateIDs(t, s); !reflect.DeepEqual(got, []string{"acct_reengaged"}) {
		t.Fatalf("after claim candidates = %v", got)
	}
}

func TestQuotaRefillCandidatesRejectsIncompleteQuery(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.QuotaRefillCandidates(context.Background(), storage.QuotaRefillQuery{DayUTC: refillDay}); err == nil {
		t.Fatal("incomplete query accepted")
	}
}

func TestEmailNotificationClaimIsDailyUnique(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	ok, err := s.ClaimEmailNotification(ctx, "acct_a", storage.EmailTemplateQuotaRefill, refillDay, refillNow)
	if err != nil || !ok {
		t.Fatalf("first claim ok=%v err=%v", ok, err)
	}
	for i := 0; i < 3; i++ {
		ok, err := s.ClaimEmailNotification(ctx, "acct_a", storage.EmailTemplateQuotaRefill, refillDay, refillNow.Add(time.Hour))
		if err != nil || ok {
			t.Fatalf("repeat claim ok=%v err=%v", ok, err)
		}
	}
	// The raw UNIQUE constraint also holds for a direct insert.
	if _, err := s.db.Exec(`INSERT INTO email_notification_log(account_id, template, day_utc, status, created_at) VALUES('acct_a', 'quota_refill', ?, 'sent', '')`, refillDay); err == nil {
		t.Fatal("duplicate log row inserted")
	}
	// Another day or template is a separate lock.
	if ok, _ := s.ClaimEmailNotification(ctx, "acct_a", storage.EmailTemplateQuotaRefill, "2026-12-15", refillNow); !ok {
		t.Fatal("next day not claimable")
	}
	if ok, _ := s.ClaimEmailNotification(ctx, "acct_a", "other", refillDay, refillNow); !ok {
		t.Fatal("other template not claimable")
	}
}

func TestFinishEmailNotificationTracksUnengagedSends(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedRefillAccount(t, s, refillAccount{id: "acct_u", email: "u@example.com"})
	days := []string{"2026-12-10", "2026-12-11", "2026-12-12"}
	for i, day := range days {
		if ok, err := s.ClaimEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, day, refillNow); err != nil || !ok {
			t.Fatalf("claim %s ok=%v err=%v", day, ok, err)
		}
		if err := s.FinishEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, day, storage.EmailStatusSent, "msg-"+day, refillNow); err != nil {
			t.Fatal(err)
		}
		prefs, err := s.GetEmailNotificationPrefs(ctx, "acct_u")
		if err != nil {
			t.Fatal(err)
		}
		if prefs.ConsecutiveUnengaged != i+1 {
			t.Fatalf("after %s unengaged=%d want %d", day, prefs.ConsecutiveUnengaged, i+1)
		}
	}
	// Usage on or after the last send day resets the count on the next send.
	seedUsage(t, s, "acct_u", "2026-12-12", 10)
	if ok, _ := s.ClaimEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, "2026-12-13", refillNow); !ok {
		t.Fatal("claim failed")
	}
	if err := s.FinishEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, "2026-12-13", storage.EmailStatusSent, "m", refillNow); err != nil {
		t.Fatal(err)
	}
	if prefs, _ := s.GetEmailNotificationPrefs(ctx, "acct_u"); prefs.ConsecutiveUnengaged != 1 {
		t.Fatalf("after re-engagement unengaged=%d want 1", prefs.ConsecutiveUnengaged)
	}
	// Skipped and failed outcomes leave the count alone.
	if ok, _ := s.ClaimEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, "2026-12-14", refillNow); !ok {
		t.Fatal("claim failed")
	}
	if err := s.FinishEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, "2026-12-14", storage.EmailStatusSkipped, "", refillNow); err != nil {
		t.Fatal(err)
	}
	if prefs, _ := s.GetEmailNotificationPrefs(ctx, "acct_u"); prefs.ConsecutiveUnengaged != 1 {
		t.Fatalf("after skip unengaged=%d", prefs.ConsecutiveUnengaged)
	}
	var status, id string
	if err := s.db.QueryRow(`SELECT status, provider_message_id FROM email_notification_log WHERE account_id='acct_u' AND day_utc='2026-12-13'`).Scan(&status, &id); err != nil || status != "sent" || id != "m" {
		t.Fatalf("log row status=%q id=%q err=%v", status, id, err)
	}
	if err := s.FinishEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, "2030-01-01", storage.EmailStatusSent, "", refillNow); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("finish without claim err=%v", err)
	}
	if err := s.FinishEmailNotification(ctx, "acct_u", storage.EmailTemplateQuotaRefill, "2026-12-14", "bogus", "", refillNow); err == nil {
		t.Fatal("bogus status accepted")
	}
}

func TestSetQuotaRefillEnabledIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	prefs, err := s.GetEmailNotificationPrefs(ctx, "acct_new")
	if err != nil || !prefs.QuotaRefillEnabled {
		t.Fatalf("default prefs=%+v err=%v", prefs, err)
	}
	if err := s.SetQuotaRefillEnabled(ctx, "acct_new", false, refillNow); err != nil {
		t.Fatal(err)
	}
	if err := s.SetQuotaRefillEnabled(ctx, "acct_new", false, refillNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	prefs, _ = s.GetEmailNotificationPrefs(ctx, "acct_new")
	if prefs.QuotaRefillEnabled || !prefs.UnsubscribedAt.Equal(refillNow) {
		t.Fatalf("after unsubscribe prefs=%+v", prefs)
	}
	if err := s.SetQuotaRefillEnabled(ctx, "acct_new", true, refillNow); err != nil {
		t.Fatal(err)
	}
	prefs, _ = s.GetEmailNotificationPrefs(ctx, "acct_new")
	if !prefs.QuotaRefillEnabled || !prefs.UnsubscribedAt.IsZero() {
		t.Fatalf("after resubscribe prefs=%+v", prefs)
	}
}

func TestUpdateIdentityEmailIfEmpty(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedRefillAccount(t, s, refillAccount{id: "acct_e", email: ""})
	seedRefillAccount(t, s, refillAccount{id: "acct_f", email: "keep@example.com"})
	seedRefillAccount(t, s, refillAccount{id: "acct_n", email: "9+me@Users.NoReply.GitHub.com"})
	if changed, err := s.UpdateIdentityEmailIfEmpty(ctx, "github", "uid-acct_n", "real@example.com"); err != nil || !changed {
		t.Fatalf("noreply replace changed=%v err=%v", changed, err)
	}
	if changed, err := s.UpdateIdentityEmailIfEmpty(ctx, "github", "uid-acct_e", "new@example.com"); err != nil || !changed {
		t.Fatalf("fill changed=%v err=%v", changed, err)
	}
	if changed, _ := s.UpdateIdentityEmailIfEmpty(ctx, "github", "uid-acct_f", "other@example.com"); changed {
		t.Fatal("existing email overwritten")
	}
	if changed, _ := s.UpdateIdentityEmailIfEmpty(ctx, "github", "uid-acct_e", ""); changed {
		t.Fatal("empty email written")
	}
	for id, want := range map[string]string{"acct_e": "new@example.com", "acct_f": "keep@example.com", "acct_n": "real@example.com"} {
		identity, err := s.LookupAccountIdentityByProvider(ctx, id, "github")
		if err != nil || identity.Email != want {
			t.Fatalf("%s email=%q err=%v", id, identity.Email, err)
		}
	}
}

func TestPruneEmailNotificationLog(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	for _, day := range []string{"2026-01-01", "2026-12-14"} {
		if ok, _ := s.ClaimEmailNotification(ctx, "acct_p", storage.EmailTemplateQuotaRefill, day, refillNow); !ok {
			t.Fatal("claim failed")
		}
	}
	if n, err := s.PruneEmailNotificationLog(ctx, "2026-08-01"); err != nil || n != 1 {
		t.Fatalf("pruned=%d err=%v", n, err)
	}
}

func TestQuotaRefillStillEligible(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedRefillAccount(t, s, refillAccount{id: "acct_live", email: "l@example.com"})
	seedRefillAccount(t, s, refillAccount{id: "acct_blk", email: "b@example.com", status: "blocked"})
	seedRefillAccount(t, s, refillAccount{id: "acct_off", email: "o@example.com"})
	if err := s.SetQuotaRefillEnabled(ctx, "acct_off", false, refillNow); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"acct_live": true, "acct_blk": false, "acct_off": false, "acct_missing": false} {
		got, err := s.QuotaRefillStillEligible(ctx, id)
		if err != nil || got != want {
			t.Errorf("%s eligible=%v err=%v want %v", id, got, err, want)
		}
	}
}

func TestEmailNotificationCountsAndAttempts(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	claim := func(id, day, status string) {
		t.Helper()
		if ok, err := s.ClaimEmailNotification(ctx, id, storage.EmailTemplateQuotaRefill, day, refillNow); err != nil || !ok {
			t.Fatalf("claim %s %s: ok=%v err=%v", id, day, ok, err)
		}
		if status != "" {
			if err := s.FinishEmailNotification(ctx, id, storage.EmailTemplateQuotaRefill, day, status, "", refillNow); err != nil {
				t.Fatalf("finish %s: %v", id, err)
			}
		}
	}
	claim("acct_a", "2026-12-14", storage.EmailStatusSent)
	claim("acct_b", "2026-12-14", storage.EmailStatusFailed)
	claim("acct_c", "2026-12-14", storage.EmailStatusSkipped)
	claim("acct_d", "2026-12-14", "") // in flight: reads as failed
	claim("acct_a", "2026-12-10", storage.EmailStatusSent)
	claim("acct_a", "2026-12-01", storage.EmailStatusSent) // before the window

	if n, err := s.CountEmailNotificationAttempts(ctx, storage.EmailTemplateQuotaRefill, "2026-12-14"); err != nil || n != 3 {
		t.Fatalf("attempts=%d err=%v", n, err)
	}
	if n, err := s.CountEmailNotificationAttempts(ctx, "other", "2026-12-14"); err != nil || n != 0 {
		t.Fatalf("other template attempts=%d err=%v", n, err)
	}
	got, err := s.EmailNotificationCounts(ctx, "2026-12-07")
	if err != nil {
		t.Fatal(err)
	}
	want := []storage.EmailNotificationCount{
		{DayUTC: "2026-12-14", Template: storage.EmailTemplateQuotaRefill, Status: "failed", Count: 2},
		{DayUTC: "2026-12-14", Template: storage.EmailTemplateQuotaRefill, Status: "sent", Count: 1},
		{DayUTC: "2026-12-14", Template: storage.EmailTemplateQuotaRefill, Status: "skipped", Count: 1},
		{DayUTC: "2026-12-10", Template: storage.EmailTemplateQuotaRefill, Status: "sent", Count: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("counts = %+v", got)
	}
}

func TestEmailNotificationAttemptsCreatedOnDay(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	sendTime := time.Date(2026, 12, 22, 0, 0, 0, 123_000_000, time.UTC)

	// Trial created on 2026-12-21, claimed/sent on 2026-12-22T00:00:00.123Z.
	if ok, err := s.ClaimEmailNotification(ctx, "acct_cross", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", sendTime); err != nil || !ok {
		t.Fatalf("claim cross: ok=%v err=%v", ok, err)
	}
	if err := s.FinishEmailNotification(ctx, "acct_cross", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", storage.EmailStatusSent, "msg_1", sendTime); err != nil {
		t.Fatal(err)
	}
	// Skipped row on the same send day must not count.
	if ok, err := s.ClaimEmailNotification(ctx, "acct_skip", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", sendTime); err != nil || !ok {
		t.Fatalf("claim skip: ok=%v err=%v", ok, err)
	}
	if err := s.FinishEmailNotification(ctx, "acct_skip", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", storage.EmailStatusSkipped, "", sendTime); err != nil {
		t.Fatal(err)
	}
	// Different template on the same send day must not count.
	if ok, err := s.ClaimEmailNotification(ctx, "acct_other", storage.EmailTemplateQuotaRefill, "2026-12-22", sendTime); err != nil || !ok {
		t.Fatalf("claim other: ok=%v err=%v", ok, err)
	}
	// Previous send day must not count.
	prevSend := time.Date(2026, 12, 21, 23, 59, 59, 0, time.UTC)
	if ok, err := s.ClaimEmailNotification(ctx, "acct_prev", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", prevSend); err != nil || !ok {
		t.Fatalf("claim prev: ok=%v err=%v", ok, err)
	}

	if n, err := s.CountEmailNotificationAttemptsCreatedOnDay(ctx, storage.EmailTemplateUnlimitedTrialNudge, "2026-12-22"); err != nil || n != 1 {
		t.Fatalf("2026-12-22 attempts = %d err=%v, want 1", n, err)
	}
	if n, err := s.CountEmailNotificationAttemptsCreatedOnDay(ctx, storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21"); err != nil || n != 1 {
		t.Fatalf("2026-12-21 attempts = %d err=%v, want 1", n, err)
	}
}

func TestReleaseEmailNotificationClaim(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	// In-flight/failed row with empty provider_message_id can be released and re-claimed.
	if ok, err := s.ClaimEmailNotification(ctx, "acct_retry", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", now); err != nil || !ok {
		t.Fatalf("claim retry: ok=%v err=%v", ok, err)
	}
	if err := s.ReleaseEmailNotificationClaim(ctx, "acct_retry", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21"); err != nil {
		t.Fatalf("release retry: %v", err)
	}
	if ok, err := s.ClaimEmailNotification(ctx, "acct_retry", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", now); err != nil || !ok {
		t.Fatalf("re-claim after release: ok=%v err=%v, want true", ok, err)
	}

	// Sent row must NEVER be deleted by ReleaseEmailNotificationClaim.
	if err := s.FinishEmailNotification(ctx, "acct_retry", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", storage.EmailStatusSent, "msg_1", now); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseEmailNotificationClaim(ctx, "acct_retry", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21"); err != nil {
		t.Fatalf("release sent: %v", err)
	}
	if ok, err := s.ClaimEmailNotification(ctx, "acct_retry", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-21", now); err != nil || ok {
		t.Fatalf("re-claim after sent release: ok=%v err=%v, want false", ok, err)
	}
}

func TestClaimEmailNotificationOnceSince(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	now := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	claim := func(acct, template, day, since string) bool {
		t.Helper()
		ok, err := s.ClaimEmailNotificationOnceSince(ctx, acct, template, day, since, now)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	tip := storage.EmailTemplateUnlimitedLongWait
	if !claim("acct_1", tip, "2026-12-29", "2026-11-29") {
		t.Fatal("first claim refused")
	}
	if claim("acct_1", tip, "2026-12-29", "2026-11-29") || claim("acct_1", tip, "2027-01-28", "2026-12-29") {
		t.Fatal("claimed again inside the period")
	}
	if !claim("acct_2", tip, "2026-12-29", "2026-11-29") || !claim("acct_1", storage.EmailTemplateUnlimitedTrialNudge, "2026-12-29", "2026-11-29") {
		t.Fatal("another account or template refused")
	}
	if !claim("acct_1", tip, "2027-01-29", "2026-12-30") {
		t.Fatal("claim after the period refused")
	}
	// A released claim does not count.
	if err := s.ReleaseEmailNotificationClaim(ctx, "acct_2", tip, "2026-12-29"); err != nil {
		t.Fatal(err)
	}
	if !claim("acct_2", tip, "2026-12-30", "2026-11-30") {
		t.Fatal("claim after a release refused")
	}
}

func TestMarkGitHubIdentityEmailVerifiedScope(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedRefillAccount(t, s, refillAccount{id: "acct_gh", email: "dev@example.com"})
	seedRefillAccount(t, s, refillAccount{id: "acct_gg", provider: "google", email: "dev@example.com"})
	seedRefillAccount(t, s, refillAccount{id: "acct_empty", email: ""})
	for _, tc := range []struct {
		uid    string
		emails []string
		want   bool
	}{
		{"uid-acct_gh", nil, false},
		{"uid-acct_gh", []string{"other@example.com"}, false},
		{"uid-acct_gg", []string{"dev@example.com"}, false},
		{"uid-acct_empty", []string{"", " "}, false},
		{"uid-acct_gh", []string{"other@example.com", "dev@example.com"}, true},
		{"uid-acct_gh", []string{"dev@example.com"}, false},
	} {
		if changed, err := s.MarkGitHubIdentityEmailVerified(ctx, tc.uid, tc.emails); err != nil || changed != tc.want {
			t.Fatalf("%s %q changed=%v err=%v want %v", tc.uid, tc.emails, changed, err, tc.want)
		}
	}
}
