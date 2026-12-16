package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const waitlistTestSecret = "waitlist-test-unsubscribe-secret-0123456789"

// fakeResend records sends and answers like Resend with status. Like
// Resend, a reused idempotency key with a different body is a 409.
type fakeResend struct {
	mu     sync.Mutex
	status int
	sent   []map[string]any
	keys   map[string]string
}

func (f *fakeResend) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.sent = append(f.sent, body)
	status := f.status
	if key := r.Header.Get("Idempotency-Key"); key != "" && status == 0 {
		if f.keys == nil {
			f.keys = map[string]string{}
		}
		if prev, ok := f.keys[key]; ok && prev != string(raw) {
			status = http.StatusConflict
		}
		f.keys[key] = string(raw)
	}
	f.mu.Unlock()
	if status != 0 && status != http.StatusOK {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"name":"invalid_api_key"}`)
		return
	}
	_, _ = io.WriteString(w, `{"id":"msg_test"}`)
}

func (f *fakeResend) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func newWaitlistHarness(t *testing.T, mutate func(*config.Config)) (http.Handler, *sqlite.Store) {
	t.Helper()
	h, store, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Notifications.UnsubscribeHMACSecret = waitlistTestSecret
		c.Notifications.PublicAPIBaseURL = "https://api.malibu.tech"
		if mutate != nil {
			mutate(c)
		}
	})
	return h, store
}

// newTestMailer sends through a fake Resend server.
func newTestMailer(t *testing.T, store *sqlite.Store, maxPerDay int) (*notifications.WaitlistMailer, *fakeResend) {
	t.Helper()
	fake := &fakeResend{}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	t.Cleanup(srv.Close)
	signer, err := notifications.NewWaitlistTokenSigner(waitlistTestSecret)
	if err != nil {
		t.Fatal(err)
	}
	return &notifications.WaitlistMailer{
		Store: store, Signer: signer, PublicAPIBaseURL: "https://api.malibu.tech", MaxPerDay: maxPerDay,
		Sender:  notifications.ResendClient{APIURL: srv.URL, APIKey: "re_test", From: "Malibu <hello@mail.malibu.tech>"},
		Spacing: time.Millisecond, Now: fixedNow,
	}, fake
}

func postWaitlist(t *testing.T, h http.Handler, ip, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/waitlist", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = bracketIP(ip) + ":5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// bracketIP brackets an IPv6 literal for RemoteAddr.
func bracketIP(ip string) string {
	if strings.Contains(ip, ":") {
		return "[" + ip + "]"
	}
	return ip
}

func signupBody(email string) string {
	return `{"email":"` + email + `","campaign":"unlimited-pilot"}`
}

func waitlistRows(t *testing.T, store *sqlite.Store) []storage.WaitlistSignup {
	t.Helper()
	rows, err := store.ListWaitlistSignups(context.Background(), "unlimited-pilot", 100)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestWaitlistSignupStoresInOrderWithoutSendingInRequest(t *testing.T) {
	h, store := newWaitlistHarness(t, nil)
	rec := postWaitlist(t, h, "203.0.113.10", `{"email":"First.Person@Example-Mail.io","campaign":"unlimited-pilot","source":"x.com"}`)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postWaitlist(t, h, "203.0.113.11", signupBody("second@acme-dev.io")); rec.Code != http.StatusAccepted {
		t.Fatalf("second status=%d", rec.Code)
	}
	// The same person again, with a +tag: same answer, original place.
	dup := postWaitlist(t, h, "203.0.113.12", signupBody("first.person+again@example-mail.io"))
	if dup.Code != rec.Code || dup.Body.String() != rec.Body.String() {
		t.Fatalf("duplicate answer differs: %d %s", dup.Code, dup.Body.String())
	}
	rows := waitlistRows(t, store)
	if len(rows) != 2 || rows[0].Email != "first.person@example-mail.io" || rows[1].Email != "second@acme-dev.io" || rows[0].Source != "x.com" {
		t.Fatalf("rows=%+v", rows)
	}
	for _, r := range rows {
		if r.EmailStatus != storage.WaitlistEmailPending {
			t.Fatalf("request path changed email status: %+v", r)
		}
	}
}

func TestWaitlistMailerSendsOncePerSignup(t *testing.T) {
	h, store := newWaitlistHarness(t, nil)
	postWaitlist(t, h, "203.0.113.20", signupBody("one@example-mail.io"))
	postWaitlist(t, h, "203.0.113.21", signupBody("two@example-mail.io"))
	m, fake := newTestMailer(t, store, 100)
	sent, err := m.RunOnce(context.Background())
	if err != nil || sent != 2 || fake.count() != 2 {
		t.Fatalf("sent=%d err=%v sends=%d", sent, err, fake.count())
	}
	if sent, _ := m.RunOnce(context.Background()); sent != 0 || fake.count() != 2 {
		t.Fatalf("second run sent=%d sends=%d", sent, fake.count())
	}
	for _, r := range waitlistRows(t, store) {
		if r.EmailStatus != storage.WaitlistEmailSent {
			t.Fatalf("row %+v not sent", r)
		}
	}
	fake.mu.Lock()
	first := fake.sent[0]
	fake.mu.Unlock()
	to, _ := first["to"].([]any)
	headers, _ := first["headers"].(map[string]any)
	if len(to) != 1 || to[0] != "one@example-mail.io" || first["subject"] != notifications.WaitlistUnlimitedSubject ||
		!strings.Contains(headers["List-Unsubscribe"].(string), notifications.WaitlistUnsubscribePath+"?token=") {
		t.Fatalf("send=%v", first)
	}
}

func TestWaitlistMailerDailyBudgetStopAndPause(t *testing.T) {
	h, store := newWaitlistHarness(t, nil)
	for i := 0; i < 3; i++ {
		postWaitlist(t, h, fmt.Sprintf("198.51.%d.1", 10+i), signupBody(fmt.Sprintf("u%d@example-mail.io", i)))
	}
	// Budget of 1 per UTC day.
	m, fake := newTestMailer(t, store, 1)
	m.RunOnce(context.Background())
	m.RunOnce(context.Background())
	if fake.count() != 1 {
		t.Fatalf("budget 1: sends=%d", fake.count())
	}
	// Paused (kill switch / buyer hold): nothing.
	m.MaxPerDay = 100
	m.Paused = func() bool { return true }
	if sent, _ := m.RunOnce(context.Background()); sent != 0 || fake.count() != 1 {
		t.Fatalf("paused sent=%d", sent)
	}
	// Provider refuses (401): stop for the UTC day; rows go back to pending
	// with their attempt restored.
	m.Paused = nil
	fake.mu.Lock()
	fake.status = http.StatusUnauthorized
	fake.mu.Unlock()
	m.RunOnce(context.Background())
	if fake.count() != 2 {
		t.Fatalf("expected one refused attempt, sends=%d", fake.count())
	}
	if sent, _ := m.RunOnce(context.Background()); sent != 0 || fake.count() != 2 {
		t.Fatalf("mailer kept sending after provider stop: sends=%d", fake.count())
	}
	statuses := map[string]int{}
	for _, r := range waitlistRows(t, store) {
		statuses[r.EmailStatus]++
	}
	if statuses[storage.WaitlistEmailSent] != 1 || statuses[storage.WaitlistEmailPending] != 2 {
		t.Fatalf("statuses=%v", statuses)
	}
}

// Days of provider outage must not use up attempts: once the key works
// again every waiting row is sent.
func TestWaitlistMailerRecoversAfterProviderOutage(t *testing.T) {
	h, store := newWaitlistHarness(t, nil)
	for i := 0; i < 4; i++ {
		postWaitlist(t, h, fmt.Sprintf("198.51.%d.7", 20+i), signupBody(fmt.Sprintf("o%d@example-mail.io", i)))
	}
	m, fake := newTestMailer(t, store, 100)
	day := fixedNow()
	m.Now = func() time.Time { return day }
	fake.mu.Lock()
	fake.status = http.StatusUnauthorized
	fake.mu.Unlock()
	for d := 0; d < 4; d++ {
		day = fixedNow().Add(time.Duration(d) * 24 * time.Hour)
		m.RunOnce(context.Background())
	}
	fake.mu.Lock()
	fake.status = 0
	fake.mu.Unlock()
	day = fixedNow().Add(5 * 24 * time.Hour)
	if sent, err := m.RunOnce(context.Background()); sent != 4 || err != nil {
		t.Fatalf("after outage sent=%d err=%v", sent, err)
	}
}

// A retry after an unrecorded success sends the identical body under the
// same idempotency key, so the provider dedupes it instead of refusing.
func TestWaitlistMailerRetryIsIdempotent(t *testing.T) {
	h, store := newWaitlistHarness(t, nil)
	postWaitlist(t, h, "203.0.113.70", signupBody("retry@example-mail.io"))
	m, fake := newTestMailer(t, store, 100)
	t0 := fixedNow()
	m.Now = func() time.Time { return t0 }
	if sent, _ := m.RunOnce(context.Background()); sent != 1 {
		t.Fatalf("first send=%d", sent)
	}
	// The gateway stopped before recording the result.
	if err := store.SetWaitlistEmailStatus(context.Background(), waitlistRows(t, store)[0].ID, storage.WaitlistEmailSending, "", t0); err != nil {
		t.Fatal(err)
	}
	later := t0.Add(time.Hour)
	m.Now = func() time.Time { return later }
	if sent, _ := m.RunOnce(context.Background()); sent != 1 || fake.count() != 2 {
		t.Fatalf("stale retry sent=%d sends=%d", sent, fake.count())
	}
	if rows := waitlistRows(t, store); rows[0].EmailStatus != storage.WaitlistEmailSent {
		t.Fatalf("status=%q", rows[0].EmailStatus)
	}
}

func TestWaitlistMailerRetriesStaleClaim(t *testing.T) {
	h, store := newWaitlistHarness(t, nil)
	postWaitlist(t, h, "203.0.113.30", signupBody("stuck@example-mail.io"))
	// A run that died after claiming the row.
	now := fixedNow()
	jobs, err := store.ClaimWaitlistEmails(context.Background(), storage.WaitlistClaim{
		Now: now.Add(-time.Hour), Limit: 10, StaleBefore: now.Add(-2 * time.Hour), RetryBefore: now.Add(-2 * time.Hour), MaxAttempts: 3,
		MaxPerDay: 100, DayStart: now.Add(-24 * time.Hour),
	})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim jobs=%v err=%v", jobs, err)
	}
	m, fake := newTestMailer(t, store, 100)
	if sent, _ := m.RunOnce(context.Background()); sent != 1 || fake.count() != 1 {
		t.Fatalf("stale claim not retried: sent=%d", sent)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if rows := waitlistRows(t, store); rows[0].EmailStatus != storage.WaitlistEmailSent {
		t.Fatalf("status=%q", rows[0].EmailStatus)
	}
}

func TestWaitlistRejectsBadInputAndBots(t *testing.T) {
	h, store := newWaitlistHarness(t, nil)
	cases := []struct {
		name, body, code string
		status           int
	}{
		{"unknown campaign", `{"email":"a@example-mail.io","campaign":"other"}`, "invalid_campaign", 400},
		{"bad email", signupBody("not-an-email"), "invalid_email", 400},
		{"throwaway", signupBody("a@mailinator.com"), "email_not_accepted", 400},
		{"unknown field", `{"email":"a@example-mail.io","campaign":"unlimited-pilot","x":1}`, "invalid_request_body", 400},
	}
	for _, c := range cases {
		rec := postWaitlist(t, h, "198.51.100.1", c.body)
		if rec.Code != c.status || instantSignupErrCode(t, rec) != c.code {
			t.Fatalf("%s: status=%d body=%s", c.name, rec.Code, rec.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/waitlist", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain status=%d", rec.Code)
	}
	// The hidden field answers like a success and stores nothing...
	bot := postWaitlist(t, h, "198.51.100.2", `{"email":"bot@example-mail.io","campaign":"unlimited-pilot","company_url":"http://spam"}`)
	if bot.Code != http.StatusAccepted || len(waitlistRows(t, store)) != 0 {
		t.Fatalf("bot status=%d rows=%d", bot.Code, len(waitlistRows(t, store)))
	}
	// ...but whitespace from autofill is not a bot.
	if rec := postWaitlist(t, h, "198.51.100.3", `{"email":"human@example-mail.io","campaign":"unlimited-pilot","company_url":" "}`); rec.Code != http.StatusAccepted || len(waitlistRows(t, store)) != 1 {
		t.Fatalf("whitespace honeypot dropped a signup")
	}
}

func TestWaitlistDisabled(t *testing.T) {
	h, _ := newWaitlistHarness(t, func(c *config.Config) { c.Features.Waitlist.Enabled = false })
	rec := postWaitlist(t, h, "203.0.113.40", signupBody("a@example-mail.io"))
	if rec.Code != http.StatusServiceUnavailable || instantSignupErrCode(t, rec) != "waitlist_unavailable" {
		t.Fatalf("status=%d", rec.Code)
	}
}

func TestWaitlistPerIPAndPerSubnetLimits(t *testing.T) {
	h, _ := newWaitlistHarness(t, func(c *config.Config) {
		c.Features.Waitlist.PerIPPerHour = 2
		c.Features.Waitlist.PerSubnetPerHour = 3
	})
	for i := 0; i < 2; i++ {
		if rec := postWaitlist(t, h, "198.51.100.9", signupBody(fmt.Sprintf("ip%d@example-mail.io", i))); rec.Code != http.StatusAccepted {
			t.Fatalf("signup %d status=%d", i, rec.Code)
		}
	}
	rec := postWaitlist(t, h, "198.51.100.9", signupBody("late@example-mail.io"))
	if rec.Code != http.StatusTooManyRequests || instantSignupErrCode(t, rec) != "waitlist_rate_limited" {
		t.Fatalf("per-IP status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Different /64s inside one IPv6 /48 share the subnet cap.
	codes := []int{}
	for i := 0; i < 5; i++ {
		ip := fmt.Sprintf("2001:db8:1:%x::1", i+1)
		codes = append(codes, postWaitlist(t, h, ip, signupBody(fmt.Sprintf("v6-%d@example-mail.io", i))).Code)
	}
	if fmt.Sprint(codes) != "[202 202 202 429 429]" {
		t.Fatalf("IPv6 /48 codes=%v", codes)
	}
	if rec := postWaitlist(t, h, "2001:db8:2::1", signupBody("other@example-mail.io")); rec.Code != http.StatusAccepted {
		t.Fatalf("other /48 status=%d", rec.Code)
	}
}

func TestWaitlistFullDayAnswersTheSameForListedAndNew(t *testing.T) {
	h, _ := newWaitlistHarness(t, func(c *config.Config) { c.Features.Waitlist.GlobalPerDay = 1 })
	if rec := postWaitlist(t, h, "203.0.113.50", signupBody("listed@example-mail.io")); rec.Code != http.StatusAccepted {
		t.Fatalf("first status=%d", rec.Code)
	}
	listed := postWaitlist(t, h, "203.0.113.51", signupBody("listed@example-mail.io"))
	unlisted := postWaitlist(t, h, "203.0.113.52", signupBody("unlisted@example-mail.io"))
	if listed.Code != http.StatusServiceUnavailable || listed.Code != unlisted.Code || listed.Body.String() != unlisted.Body.String() {
		t.Fatalf("listed=%d %s unlisted=%d %s", listed.Code, listed.Body.String(), unlisted.Code, unlisted.Body.String())
	}
}

func TestWaitlistUnsubscribeIsFinal(t *testing.T) {
	h, store := newWaitlistHarness(t, func(c *config.Config) { c.KillSwitch.AllPublicAPI = false })
	postWaitlist(t, h, "203.0.113.60", signupBody("leaver@example-mail.io"))
	postWaitlist(t, h, "203.0.113.61", signupBody("stayer@example-mail.io"))
	m, fake := newTestMailer(t, store, 100)
	m.RunOnce(context.Background())
	fake.mu.Lock()
	text, _ := fake.sent[0]["text"].(string)
	fake.mu.Unlock()
	i := strings.Index(text, notifications.WaitlistUnsubscribePath)
	if i < 0 {
		t.Fatalf("no unsubscribe link in text body")
	}
	u, err := url.Parse(strings.Fields(text[i:])[0])
	if err != nil {
		t.Fatal(err)
	}

	// GET only shows the confirm button.
	get := httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), "Leave the pilot waitlist?") || !waitlistRows(t, store)[0].UnsubscribedAt.IsZero() {
		t.Fatalf("GET status=%d", get.Code)
	}
	post := httptest.NewRecorder()
	h.ServeHTTP(post, httptest.NewRequest(http.MethodPost, u.RequestURI(), strings.NewReader("List-Unsubscribe=One-Click")))
	if post.Code != http.StatusOK || strings.TrimSpace(post.Body.String()) != "unsubscribed" || waitlistRows(t, store)[0].UnsubscribedAt.IsZero() {
		t.Fatalf("POST status=%d body=%s", post.Code, post.Body.String())
	}

	// Admin positions count only people still on the list.
	req := httptest.NewRequest(http.MethodGet, "/admin/waitlist?campaign=unlimited-pilot", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp struct {
		Active  int                `json:"active"`
		Total   int                `json:"total"`
		Signups []waitlistAdminRow `json:"signups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Active != 1 || resp.Total != 2 || resp.Signups[0].Position != 0 || !resp.Signups[0].Unsubscribed || resp.Signups[1].Position != 1 {
		t.Fatalf("admin=%+v", resp)
	}

	// Anyone can submit the address again: the same 202, the opt-out
	// stands and no email is sent.
	sends := fake.count()
	again := postWaitlist(t, h, "203.0.113.62", signupBody("leaver@example-mail.io"))
	m.RunOnce(context.Background())
	if rows := waitlistRows(t, store); again.Code != http.StatusAccepted || len(rows) != 2 || rows[0].UnsubscribedAt.IsZero() || fake.count() != sends {
		t.Fatalf("resubmit status=%d rows=%+v sends=%d", again.Code, rows, fake.count())
	}

	// An account unsubscribe token does not verify here.
	accountSigner, _ := notifications.NewTokenSigner(waitlistTestSecret)
	tok, _ := accountSigner.Sign("1", fixedNow())
	cross := httptest.NewRecorder()
	h.ServeHTTP(cross, httptest.NewRequest(http.MethodPost, notifications.WaitlistUnsubscribePath+"?token="+url.QueryEscape(tok), nil))
	if cross.Code != http.StatusBadRequest {
		t.Fatalf("cross-domain token status=%d", cross.Code)
	}
}

func TestWaitlistUnsubscribeWorksUnderPublicKillSwitch(t *testing.T) {
	h, _ := newWaitlistHarness(t, func(c *config.Config) { c.KillSwitch.AllPublicAPI = true })
	signer, _ := notifications.NewWaitlistTokenSigner(waitlistTestSecret)
	tok, _ := signer.Sign("1", fixedNow())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, notifications.WaitlistUnsubscribePath+"?token="+url.QueryEscape(tok), nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Leave the pilot waitlist?") {
		t.Fatalf("status=%d body=%.200s", rec.Code, rec.Body.String())
	}
}

func TestAdminWaitlistRequiresOperatorKey(t *testing.T) {
	h, _ := newWaitlistHarness(t, nil)
	anon := httptest.NewRecorder()
	h.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/admin/waitlist?campaign=unlimited-pilot", nil))
	if anon.Code == http.StatusOK {
		t.Fatalf("admin list without operator key returned 200")
	}
}

func TestWaitlistCORSPreflightFromSite(t *testing.T) {
	h, _ := newWaitlistHarness(t, nil)
	req := httptest.NewRequest(http.MethodOptions, "/v1/waitlist", nil)
	req.Header.Set("Origin", "https://malibu.tech")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://malibu.tech" {
		t.Fatalf("preflight headers=%v", rec.Header())
	}
}

func TestWaitlistSourceKeepsOnlyShortLabels(t *testing.T) {
	for in, want := range map[string]string{
		"x.com": "x.com", "Twitter": "twitter", "direct": "direct",
		"https://x.com/i/status/1?ref=a": "", "a b": "", strings.Repeat("a", 65): "",
	} {
		if got := waitlistSource(in); got != want {
			t.Fatalf("waitlistSource(%q)=%q want %q", in, got, want)
		}
	}
}
