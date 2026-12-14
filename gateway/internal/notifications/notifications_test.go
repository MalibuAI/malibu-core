package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

var testSecret = strings.Repeat("x", 32)

func TestUnsubscribeTokenRoundTripExpiryTamper(t *testing.T) {
	signer, err := NewTokenSigner(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	issued := time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)
	token, err := signer.Sign("acct_123", issued)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := signer.Verify(token, issued.Add(89*24*time.Hour)); err != nil || got != "acct_123" {
		t.Fatalf("verify got=%q err=%v", got, err)
	}
	if _, err := signer.Verify(token, issued.Add(91*24*time.Hour)); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expired token err=%v", err)
	}
	if _, err := signer.Verify(token, issued.Add(-time.Hour)); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("future token err=%v", err)
	}
	other, _ := NewTokenSigner(strings.Repeat("y", 32))
	if _, err := other.Verify(token, issued); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("wrong secret err=%v", err)
	}
	payload, sig, _ := strings.Cut(token, ".")
	forged := b64.EncodeToString([]byte("acct_999.1797206700")) + "." + sig
	tampered := []string{
		"", "abc", token + ".x", payload + ".", "." + sig, forged,
		payload + "." + strings.Repeat("A", len(sig)),
		strings.Repeat("a", 600),
	}
	for _, tok := range tampered {
		if _, err := signer.Verify(tok, issued); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("tampered %q accepted", tok)
		}
	}
	if _, err := NewTokenSigner("short"); err == nil {
		t.Fatal("short secret accepted")
	}
	if _, err := signer.Sign("a.b", issued); err == nil {
		t.Fatal("dotted account id signed")
	}
}

func TestRenderQuotaRefillTemplate(t *testing.T) {
	subject, html, text := RenderQuotaRefill("https://api.malibu.tech/v1/notifications/unsubscribe?token=a&b")
	if subject != "Your 1M free tokens are back" {
		t.Fatalf("subject = %q", subject)
	}
	for _, want := range []string{
		"https://malibu.tech/logo-mark-white.png", "#143A45", "#FAFBFF", "#F76B57", "#4BBBD0", "#F3F6F8",
		"Starter Plan", "Malibu Plans", QuotaRefillPreviewText,
		`href="https://api.malibu.tech/v1/notifications/unsubscribe?token=a&amp;b"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("html missing %q", want)
		}
	}
	if !strings.Contains(text, "Unsubscribe in one click: https://api.malibu.tech/v1/notifications/unsubscribe?token=a&b") {
		t.Error("text missing unsubscribe url")
	}
	for name, body := range map[string]string{"html": html, "text": text, "subject": subject} {
		if strings.ContainsAny(body, "—–") {
			t.Errorf("%s contains an em or en dash", name)
		}
		if strings.Contains(body, "{{") {
			t.Errorf("%s has an unrendered placeholder", name)
		}
	}
}

func testMessage() Message {
	return Message{
		To: "user@example.com", Subject: "s", HTML: "<p>h</p>", Text: "t",
		UnsubscribeURL: "https://api.malibu.tech/v1/notifications/unsubscribe?token=abc",
		IdempotencyKey: "quota_refill:acct_1:2026-12-14",
	}
}

func TestResendClientPayload(t *testing.T) {
	var gotBody map[string]any
	var gotHeader http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		_, _ = w.Write([]byte(`{"id":"msg_123"}`))
	}))
	defer srv.Close()
	c := ResendClient{APIURL: srv.URL, APIKey: "re_key", From: "Malibu <hello@mail.malibu.tech>", ReplyTo: "hello@malibu.tech", Client: srv.Client()}
	id, err := c.Send(context.Background(), testMessage())
	if err != nil || id != "msg_123" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if gotHeader.Get("Authorization") != "Bearer re_key" || gotHeader.Get("Idempotency-Key") != "quota_refill:acct_1:2026-12-14" ||
		gotHeader.Get("Content-Type") != "application/json" {
		t.Fatalf("headers = %v", gotHeader)
	}
	headers, _ := gotBody["headers"].(map[string]any)
	if headers["List-Unsubscribe"] != "<https://api.malibu.tech/v1/notifications/unsubscribe?token=abc>" ||
		headers["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
		t.Fatalf("list headers = %v", headers)
	}
	if gotBody["html"] != "<p>h</p>" || gotBody["text"] != "t" || gotBody["from"] != "Malibu <hello@mail.malibu.tech>" ||
		gotBody["reply_to"] != "hello@malibu.tech" {
		t.Fatalf("body = %v", gotBody)
	}
	if to, _ := gotBody["to"].([]any); len(to) != 1 || to[0] != "user@example.com" {
		t.Fatalf("to = %v", gotBody["to"])
	}
}

func TestResendClientErrorsAndDryRun(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"secret detail user@example.com"}`))
	}))
	defer srv.Close()
	c := ResendClient{APIURL: srv.URL, APIKey: "k", From: "a@example.com", Client: srv.Client()}
	_, err := c.Send(context.Background(), testMessage())
	if err == nil || strings.Contains(err.Error(), "user@example.com") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaks body or is nil: %v", err)
	}
	c.DryRun = true
	id, err := c.Send(context.Background(), testMessage())
	if err != nil || id != DryRunMessageID || calls != 1 {
		t.Fatalf("dry run id=%q err=%v calls=%d", id, err, calls)
	}
	bad := testMessage()
	bad.UnsubscribeURL = "https://x/\r\nBcc: y"
	if _, err := c.Send(context.Background(), bad); err == nil {
		t.Fatal("header-unsafe unsubscribe url accepted")
	}
}

type recordingSender struct {
	mu   sync.Mutex
	msgs []Message
	fail map[string]bool
}

func (r *recordingSender) Send(_ context.Context, m Message) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail[m.To] {
		return "", errors.New("boom")
	}
	r.msgs = append(r.msgs, m)
	return "msg-" + m.To, nil
}

func seedEligible(t *testing.T, s *sqlite.Store, id, email string, tokens int64) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	if err := s.CreateAccount(ctx, storage.Account{AccountID: id, Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: id, Provider: "github", ProviderUserID: "gh-" + id, Email: email, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: id, RequestID: "r-" + id, WindowDate: "2026-12-13", RequestedTokens: tokens, DailyQuota: 10_000_000,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}); err != nil {
		t.Fatalf("ReserveQuota: %v", err)
	}
	if err := s.SettleReservation(ctx, storage.ReservationSettlement{
		ExpectedReservationCreatedAt: now,
		AccountID:                    id, RequestID: "r-" + id, PromptTokens: tokens, TotalTokens: tokens, MaxTotalTokens: tokens,
		TokenSource: "provider_reported", Outcome: "success", SettledAt: now,
	}); err != nil {
		t.Fatalf("SettleReservation: %v", err)
	}
}

func newSchedulerHarness(t *testing.T, paid PaidChecker) (*Scheduler, *sqlite.Store, *recordingSender) {
	t.Helper()
	store, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.DefaultNotificationsConfig()
	cfg.Enabled = true
	cfg.APIKey = "k"
	cfg.UnsubscribeHMACSecret = testSecret
	signer, _ := NewTokenSigner(testSecret)
	sender := &recordingSender{fail: map[string]bool{}}
	if paid == nil {
		paid = func(context.Context, string) (bool, error) { return false, nil }
	}
	sched, err := NewScheduler(cfg, store, sender, signer, paid, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)
	sched.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	return sched, store, sender
}

func TestSchedulerRunDaySendsOncePerDay(t *testing.T) {
	paid := func(_ context.Context, id string) (bool, error) {
		return id == "acct_paid", nil
	}
	sched, store, sender := newSchedulerHarness(t, paid)
	seedEligible(t, store, "acct_a", "a@example.com", 600_000)
	seedEligible(t, store, "acct_b", "b@example.com", 700_000)
	seedEligible(t, store, "acct_low", "low@example.com", 100_000)
	seedEligible(t, store, "acct_paid", "paid@example.com", 900_000)
	seedEligible(t, store, "acct_fail", "fail@example.com", 900_000)
	sender.fail["fail@example.com"] = true

	now := time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)
	res, err := sched.RunDay(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 4 || res.Sent != 2 || res.SkippedPaid != 1 || res.Failed != 1 {
		t.Fatalf("result = %+v", res)
	}
	if len(sender.msgs) != 2 {
		t.Fatalf("sent %d messages", len(sender.msgs))
	}
	m := sender.msgs[0]
	if m.To != "a@example.com" || m.Subject != QuotaRefillSubject || m.IdempotencyKey != "quota_refill:acct_a:2026-12-14" {
		t.Fatalf("message = %+v", m)
	}
	u, err := url.Parse(m.UnsubscribeURL)
	if err != nil || u.Scheme != "https" || u.Host != "api.malibu.tech" || u.Path != UnsubscribePath {
		t.Fatalf("unsubscribe url = %q", m.UnsubscribeURL)
	}
	if id, err := sched.signer.Verify(u.Query().Get("token"), now); err != nil || id != "acct_a" {
		t.Fatalf("token account=%q err=%v", id, err)
	}
	if !strings.Contains(m.HTML, "token=") || !strings.Contains(m.Text, m.UnsubscribeURL) {
		t.Fatal("bodies missing unsubscribe link")
	}

	// A second run the same day (restart, retry, other color) sends nothing:
	// sent and failed accounts are claimed; the paid one is checked again.
	res, err = sched.RunDay(context.Background(), now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 0 || len(sender.msgs) != 2 {
		t.Fatalf("second run result=%+v msgs=%d", res, len(sender.msgs))
	}
}

func TestSchedulerFundingErrorSkipsAccountThenRetries(t *testing.T) {
	down := true
	calls := 0
	paid := func(_ context.Context, id string) (bool, error) {
		calls++
		if down && id == "acct_b" {
			return false, errors.New("coordinator down")
		}
		return false, nil
	}
	sched, store, sender := newSchedulerHarness(t, paid)
	var sleeps []time.Duration
	sched.SetClock(nil, func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil })
	seedEligible(t, store, "acct_a", "a@example.com", 600_000)
	seedEligible(t, store, "acct_b", "b@example.com", 600_000)
	seedEligible(t, store, "acct_c", "c@example.com", 600_000)
	now := time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)
	res, err := sched.RunDay(context.Background(), now)
	if err != nil || res.FundingErrors != 1 || res.Sent != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	fundingPaces := 0
	for _, d := range sleeps {
		if d == fundingCheckInterval {
			fundingPaces++
		}
	}
	if calls != 3 || fundingPaces != 2 {
		t.Fatalf("funding calls=%d paces=%d", calls, fundingPaces)
	}
	down = false
	res, err = sched.RunDay(context.Background(), now.Add(10*time.Minute))
	if err != nil || res.Sent != 1 || res.FundingErrors != 0 || len(sender.msgs) != 3 {
		t.Fatalf("retry res=%+v err=%v msgs=%d", res, err, len(sender.msgs))
	}
}

func TestSchedulerFundingStreakStopsRun(t *testing.T) {
	paid := func(context.Context, string) (bool, error) { return false, errors.New("down") }
	sched, store, sender := newSchedulerHarness(t, paid)
	for i := 0; i < maxConsecutiveFundingErrors+2; i++ {
		seedEligible(t, store, fmt.Sprintf("acct_%02d", i), fmt.Sprintf("u%d@example.com", i), 600_000)
	}
	res, err := sched.RunDay(context.Background(), time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC))
	if err == nil || res.FundingErrors != maxConsecutiveFundingErrors || len(sender.msgs) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	// tick backs off after an incomplete run.
	sched.now = func() time.Time { return time.Date(2026, 12, 14, 0, 6, 0, 0, time.UTC) }
	sched.tick(context.Background())
	if sched.lastRunDay != "" || !sched.nextAttempt.Equal(time.Date(2026, 12, 14, 0, 16, 0, 0, time.UTC)) {
		t.Fatalf("lastRunDay=%q nextAttempt=%v", sched.lastRunDay, sched.nextAttempt)
	}
}

func TestSchedulerPagesPastOnePage(t *testing.T) {
	sched, store, sender := newSchedulerHarness(t, nil)
	n := candidatePageSize + 3
	for i := 0; i < n; i++ {
		seedEligible(t, store, fmt.Sprintf("acct_%04d", i), fmt.Sprintf("u%d@example.com", i), 600_000)
	}
	res, err := sched.RunDay(context.Background(), time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC))
	if err != nil || res.Candidates != n || res.Sent != n || len(sender.msgs) != n {
		t.Fatalf("res=%+v err=%v msgs=%d", res, err, len(sender.msgs))
	}
}

func TestSchedulerDryRunTakesNoLock(t *testing.T) {
	sched, store, sender := newSchedulerHarness(t, nil)
	seedEligible(t, store, "acct_a", "a@example.com", 600_000)
	sched.cfg.DryRun = true
	now := time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)
	res, err := sched.RunDay(context.Background(), now)
	if err != nil || res.DryRun != 1 || res.Sent != 0 || len(sender.msgs) != 0 {
		t.Fatalf("dry res=%+v err=%v msgs=%d", res, err, len(sender.msgs))
	}
	sched.cfg.DryRun = false
	res, err = sched.RunDay(context.Background(), now.Add(time.Minute))
	if err != nil || res.Sent != 1 {
		t.Fatalf("live after dry res=%+v err=%v", res, err)
	}
}

type unsubscribeAfterList struct {
	*sqlite.Store
	accountID string
}

func (u unsubscribeAfterList) QuotaRefillCandidates(ctx context.Context, q storage.QuotaRefillQuery) ([]storage.QuotaRefillCandidate, error) {
	out, err := u.Store.QuotaRefillCandidates(ctx, q)
	if err == nil {
		err = u.Store.SetQuotaRefillEnabled(ctx, u.accountID, false, time.Now())
	}
	return out, err
}

func TestSchedulerRechecksAfterClaim(t *testing.T) {
	sched, store, sender := newSchedulerHarness(t, nil)
	seedEligible(t, store, "acct_a", "a@example.com", 600_000)
	seedEligible(t, store, "acct_b", "b@example.com", 600_000)
	sched.SetCandidateStore(unsubscribeAfterList{Store: store, accountID: "acct_a"})
	res, err := sched.RunDay(context.Background(), time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC))
	if err != nil || res.NoLongerEligible != 1 || res.Sent != 1 || len(sender.msgs) != 1 || sender.msgs[0].To != "b@example.com" {
		t.Fatalf("res=%+v err=%v msgs=%d", res, err, len(sender.msgs))
	}
}

func TestResendClientRetriesThrottle(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg_ok"}`))
	}))
	defer srv.Close()
	c := ResendClient{APIURL: srv.URL, APIKey: "k", From: "a@example.com", Client: srv.Client()}
	id, err := c.Send(context.Background(), testMessage())
	if err != nil || id != "msg_ok" || calls != 2 {
		t.Fatalf("id=%q err=%v calls=%d", id, err, calls)
	}
	// A 4xx other than 429 is not retried.
	calls = 0
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer bad.Close()
	c.APIURL, c.Client = bad.URL, bad.Client()
	if _, err := c.Send(context.Background(), testMessage()); err == nil || calls != 1 {
		t.Fatalf("400 err=%v calls=%d", err, calls)
	}
	if d := retryAfterDelay("999"); d != resendMaxBackoff {
		t.Fatalf("retry-after cap = %v", d)
	}
}

func TestSchedulerTickWindowAndPause(t *testing.T) {
	sched, store, sender := newSchedulerHarness(t, nil)
	seedEligible(t, store, "acct_a", "a@example.com", 600_000)
	paused := true
	sched.paused = func() bool { return paused }

	at := func(h, m int) { sched.now = func() time.Time { return time.Date(2026, 12, 14, h, m, 0, 0, time.UTC) } }
	at(0, 4)
	sched.tick(context.Background())
	if len(sender.msgs) != 0 || sched.lastRunDay != "" {
		t.Fatal("ran before send time")
	}
	at(0, 6)
	sched.tick(context.Background())
	if len(sender.msgs) != 0 || sched.lastRunDay != "" {
		t.Fatal("ran while paused")
	}
	paused = false
	sched.tick(context.Background())
	if len(sender.msgs) != 1 || sched.lastRunDay != "2026-12-14" {
		t.Fatalf("msgs=%d lastRunDay=%q", len(sender.msgs), sched.lastRunDay)
	}

	// Past the window a fresh scheduler skips the day.
	late, store2, sender2 := newSchedulerHarness(t, nil)
	seedEligible(t, store2, "acct_b", "b@example.com", 600_000)
	late.now = func() time.Time { return time.Date(2026, 12, 14, 7, 0, 0, 0, time.UTC) }
	late.tick(context.Background())
	if len(sender2.msgs) != 0 || late.lastRunDay != "2026-12-14" {
		t.Fatalf("late run msgs=%d lastRunDay=%q", len(sender2.msgs), late.lastRunDay)
	}
}
