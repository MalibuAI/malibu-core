package router

import (
	"context"
	"encoding/json"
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

// fakeResend records sends and answers like Resend.
type fakeResend struct {
	mu   sync.Mutex
	sent []map[string]any
}

func (f *fakeResend) handler(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.sent = append(f.sent, body)
	f.mu.Unlock()
	_, _ = io.WriteString(w, `{"id":"msg_test"}`)
}

func (f *fakeResend) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func newWaitlistHarness(t *testing.T, mailOn bool) (http.Handler, *sqlite.Store, *fakeResend) {
	t.Helper()
	fake := &fakeResend{}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	t.Cleanup(srv.Close)
	h, store, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Notifications.UnsubscribeHMACSecret = waitlistTestSecret
		c.Notifications.PublicAPIBaseURL = "https://api.malibu.tech"
		if mailOn {
			c.Notifications.Enabled = true
			c.Notifications.APIKey = "re_test"
			c.Notifications.APIURL = srv.URL
		}
	})
	return h, store, fake
}

func postWaitlist(t *testing.T, h http.Handler, ip, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/waitlist", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func waitlistRows(t *testing.T, store *sqlite.Store) []storage.WaitlistSignup {
	t.Helper()
	rows, err := store.ListWaitlistSignups(context.Background(), "unlimited-pilot", 100)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// waitForEmailStatus waits for the background send to record its outcome.
func waitForEmailStatus(t *testing.T, store *sqlite.Store, index int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows := waitlistRows(t, store)
		if len(rows) > index && rows[index].EmailStatus != storage.WaitlistEmailPending {
			return rows[index].EmailStatus
		}
		if time.Now().After(deadline) {
			t.Fatalf("email status still pending")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWaitlistSignupStoresInOrderAndSendsOneEmail(t *testing.T) {
	h, store, fake := newWaitlistHarness(t, true)

	rec := postWaitlist(t, h, "203.0.113.10", `{"email":"First.Person@Example-Mail.io","campaign":"unlimited-pilot","source":"x.com"}`)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if status := waitForEmailStatus(t, store, 0); status != storage.WaitlistEmailSent {
		t.Fatalf("email status=%q", status)
	}
	if rec := postWaitlist(t, h, "203.0.113.11", `{"email":"second@acme-dev.io","campaign":"unlimited-pilot"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("second status=%d", rec.Code)
	}
	waitForEmailStatus(t, store, 1)

	// The same person again, with a +tag: same answer, original place, no new mail.
	dup := postWaitlist(t, h, "203.0.113.12", `{"email":"first.person+again@example-mail.io","campaign":"unlimited-pilot"}`)
	if dup.Code != rec.Code || dup.Body.String() != rec.Body.String() {
		t.Fatalf("duplicate answer differs: %d %s", dup.Code, dup.Body.String())
	}
	rows := waitlistRows(t, store)
	if len(rows) != 2 || rows[0].Email != "first.person@example-mail.io" || rows[1].Email != "second@acme-dev.io" {
		t.Fatalf("rows=%+v", rows)
	}
	if rows[0].Source != "x.com" {
		t.Fatalf("source=%q", rows[0].Source)
	}
	if n := fake.count(); n != 2 {
		t.Fatalf("emails sent=%d want 2", n)
	}
	fake.mu.Lock()
	first := fake.sent[0]
	fake.mu.Unlock()
	to, _ := first["to"].([]any)
	if len(to) != 1 || to[0] != "first.person@example-mail.io" || first["subject"] != notifications.WaitlistUnlimitedSubject {
		t.Fatalf("send=%v", first)
	}
	headers, _ := first["headers"].(map[string]any)
	if !strings.Contains(headers["List-Unsubscribe"].(string), notifications.WaitlistUnsubscribePath+"?token=") {
		t.Fatalf("List-Unsubscribe=%v", headers["List-Unsubscribe"])
	}
}

func TestWaitlistRejectsBadInputAndBots(t *testing.T) {
	h, store, fake := newWaitlistHarness(t, true)
	cases := []struct {
		name, body, code string
		status           int
	}{
		{"unknown campaign", `{"email":"a@example-mail.io","campaign":"other"}`, "invalid_campaign", 400},
		{"bad email", `{"email":"not-an-email","campaign":"unlimited-pilot"}`, "invalid_email", 400},
		{"throwaway", `{"email":"a@mailinator.com","campaign":"unlimited-pilot"}`, "email_not_accepted", 400},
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

	// The hidden field answers like a success and stores nothing.
	bot := postWaitlist(t, h, "198.51.100.2", `{"email":"bot@example-mail.io","campaign":"unlimited-pilot","company_url":"http://spam"}`)
	if bot.Code != http.StatusAccepted {
		t.Fatalf("bot status=%d", bot.Code)
	}
	if rows := waitlistRows(t, store); len(rows) != 0 || fake.count() != 0 {
		t.Fatalf("rows=%d sends=%d", len(rows), fake.count())
	}
}

func TestWaitlistPerIPLimit(t *testing.T) {
	h, _, _ := newWaitlistHarness(t, false)
	for i := 0; i < waitlistPerIPPerHour; i++ {
		body := `{"email":"user` + string(rune('a'+i)) + `@example-mail.io","campaign":"unlimited-pilot"}`
		if rec := postWaitlist(t, h, "198.51.100.9", body); rec.Code != http.StatusAccepted {
			t.Fatalf("signup %d status=%d", i, rec.Code)
		}
	}
	rec := postWaitlist(t, h, "198.51.100.9", `{"email":"late@example-mail.io","campaign":"unlimited-pilot"}`)
	if rec.Code != http.StatusTooManyRequests || instantSignupErrCode(t, rec) != "waitlist_rate_limited" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postWaitlist(t, h, "198.51.101.9", `{"email":"other@example-mail.io","campaign":"unlimited-pilot"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("other network status=%d", rec.Code)
	}
}

func TestWaitlistWithoutMailSenderSkipsEmail(t *testing.T) {
	h, store, fake := newWaitlistHarness(t, false)
	if rec := postWaitlist(t, h, "203.0.113.20", `{"email":"a@example-mail.io","campaign":"unlimited-pilot"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d", rec.Code)
	}
	if status := waitForEmailStatus(t, store, 0); status != storage.WaitlistEmailSkipped || fake.count() != 0 {
		t.Fatalf("status=%q sends=%d", status, fake.count())
	}
}

func TestWaitlistUnsubscribe(t *testing.T) {
	h, store, fake := newWaitlistHarness(t, true)
	postWaitlist(t, h, "203.0.113.30", `{"email":"leaver@example-mail.io","campaign":"unlimited-pilot"}`)
	waitForEmailStatus(t, store, 0)
	fake.mu.Lock()
	text, _ := fake.sent[0]["text"].(string)
	fake.mu.Unlock()
	i := strings.Index(text, notifications.WaitlistUnsubscribePath)
	if i < 0 {
		t.Fatalf("no unsubscribe link in text body")
	}
	link := strings.Fields(text[i:])[0]
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}

	// GET only shows the confirm button.
	get := httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), "Leave the pilot waitlist?") {
		t.Fatalf("GET status=%d", get.Code)
	}
	if rows := waitlistRows(t, store); !rows[0].UnsubscribedAt.IsZero() {
		t.Fatalf("GET unsubscribed")
	}
	post := httptest.NewRecorder()
	h.ServeHTTP(post, httptest.NewRequest(http.MethodPost, u.RequestURI(), strings.NewReader("List-Unsubscribe=One-Click")))
	if post.Code != http.StatusOK || strings.TrimSpace(post.Body.String()) != "unsubscribed" {
		t.Fatalf("POST status=%d body=%s", post.Code, post.Body.String())
	}
	if rows := waitlistRows(t, store); rows[0].UnsubscribedAt.IsZero() {
		t.Fatalf("not unsubscribed")
	}

	// An account unsubscribe token for the same subject does not verify here.
	accountSigner, _ := notifications.NewTokenSigner(waitlistTestSecret)
	tok, _ := accountSigner.Sign("1", time.Now())
	cross := httptest.NewRecorder()
	h.ServeHTTP(cross, httptest.NewRequest(http.MethodPost, notifications.WaitlistUnsubscribePath+"?token="+url.QueryEscape(tok), nil))
	if cross.Code != http.StatusBadRequest {
		t.Fatalf("cross-domain token status=%d", cross.Code)
	}
}

func TestAdminWaitlistListsInOrder(t *testing.T) {
	h, store, _ := newWaitlistHarness(t, false)
	for _, e := range []string{"one@example-mail.io", "two@example-mail.io", "three@example-mail.io"} {
		postWaitlist(t, h, "203.0.113.40", `{"email":"`+e+`","campaign":"unlimited-pilot"}`)
	}
	waitForEmailStatus(t, store, 2)

	anon := httptest.NewRecorder()
	h.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/admin/waitlist?campaign=unlimited-pilot", nil))
	if anon.Code == http.StatusOK {
		t.Fatalf("admin list without operator key returned 200")
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/waitlist?campaign=unlimited-pilot", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Count   int                `json:"count"`
		Signups []waitlistAdminRow `json:"signups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Count != 3 || resp.Signups[0].Position != 1 || resp.Signups[0].Email != "one@example-mail.io" || resp.Signups[2].Email != "three@example-mail.io" {
		t.Fatalf("resp=%+v", resp)
	}
}

func TestWaitlistCORSPreflightFromSite(t *testing.T) {
	h, _, _ := newWaitlistHarness(t, false)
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
