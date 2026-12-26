package router

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// failingBody sends a few bytes, then fails like a real upload does.
func failingBody(err error) io.Reader {
	return io.MultiReader(strings.NewReader(`{"ref":"abc",`), &stepReader{final: err})
}

type boundedBodyFailure struct {
	name   string
	body   func(limit int) io.Reader
	status int
	code   string
}

func boundedBodyFailures(cutCode string) []boundedBodyFailure {
	return []boundedBodyFailure{
		{"too large", func(limit int) io.Reader { return strings.NewReader(strings.Repeat("x", limit+1)) }, http.StatusRequestEntityTooLarge, "request_too_large"},
		{"timeout", func(int) io.Reader { return failingBody(fmt.Errorf("read tcp: %w", os.ErrDeadlineExceeded)) }, http.StatusRequestTimeout, "request_body_timeout"},
		{"cut", func(int) io.Reader { return failingBody(io.ErrUnexpectedEOF) }, http.StatusBadRequest, cutCode},
	}
}

func assertBoundedBodyRefusal(t *testing.T, status int, header http.Header, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status=%d want %d body=%s", status, wantStatus, body)
	}
	timeout := wantStatus == http.StatusRequestTimeout
	assertOpenAIErrorEnvelope(t, body, wantCode, timeout)
	if got := header.Get("X-Should-Retry") == "true" && header.Get("Retry-After") == "1"; got != timeout {
		t.Fatalf("retry headers=%v want %v: %v", got, timeout, header)
	}
}

// newBoundedBodyHarness returns a gateway whose coordinator counts the calls
// it gets, and the key of an account with a GitHub sign-in.
func newBoundedBodyHarness(t *testing.T) (h http.Handler, key, dbPath string, upstream *atomic.Int32) {
	t.Helper()
	upstream = &atomic.Int32{}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		upstream.Add(1)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, store, dbPath, cfg := newRetryHarness(t, client, func(cfg *config.Config) {
		cfg.Coordinator.OperatorURL = "http://coordinator.test"
	})
	key = createAccountAndKey(t, store, cfg, "acct_body")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID: "acct_body", Provider: "github", ProviderUserID: "4242", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	return h, key, dbPath, upstream
}

// Only a body over the route's limit is 413. A timed-out upload is a
// retryable 408 and a cut one a 400, and none of them reaches the coordinator.
func TestBoundedBodyRoutesNameTheReadFailure(t *testing.T) {
	h, key, _, upstream := newBoundedBodyHarness(t)
	for _, route := range []struct {
		path  string
		limit int
	}{
		{"/v1/plans/subscribe", plansProxyMaxBody},
		{"/v1/balance/deposit-intent", affiliateProxyMaxBody},
		{"/v1/balance/account", prepaidAccountMaxBody},
		{"/v1/affiliate/click", 4 << 10},
		{"/v1/payout/withdraw", affiliateProxyMaxBody},
		{"/v1/creator/events", creatorProxyMaxBodyBytes},
		{"/v1/promos/validate", promoValidateMaxBody},
		{"/v1/stake/lock", stakeProxyMaxBody},
		{"/v1/flop/claim", flopProxyMaxBody},
		{"/v1/flop/claim/challenge", flopProxyMaxBody},
	} {
		for _, tc := range boundedBodyFailures("invalid_request_body") {
			t.Run(route.path+" "+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, route.path, tc.body(route.limit))
				req.Header.Set("Authorization", "Bearer "+key)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				assertBoundedBodyRefusal(t, rec.Code, rec.Header(), rec.Body.Bytes(), tc.status, tc.code)
			})
		}
	}
	if n := upstream.Load(); n != 0 {
		t.Fatalf("refused bodies reached the coordinator %d times", n)
	}
}

// Image generations keep their own 400 code for a cut body.
func TestImageGenerationNamesTheReadFailure(t *testing.T) {
	rig := newImageTestRig(t)
	for _, tc := range boundedBodyFailures("invalid_request") {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", tc.body(imageGenerationsMaxBody))
			req.ContentLength = -1 // refused while reading, not by the declared length
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+rig.key)
			rec := httptest.NewRecorder()
			rig.h.ServeHTTP(rec, req)
			assertBoundedBodyRefusal(t, rec.Code, rec.Header(), rec.Body.Bytes(), tc.status, tc.code)
			if rec.Header().Get("Connection") != "close" {
				t.Fatalf("Connection=%q want close", rec.Header().Get("Connection"))
			}
		})
	}
	if len(rig.admits) != 0 || rig.upHits.Load() != 0 {
		t.Fatalf("a refused body opened a job: admits=%d upstream=%d", len(rig.admits), rig.upHits.Load())
	}
}

// The same over a real connection, on the route that creates an account: a
// stalled or cut upload creates none, while an absent or whole body still does.
func TestPrepaidAccountNeedsAWholeBody(t *testing.T) {
	h, _, dbPath, _ := newBoundedBodyHarness(t)
	addr := serveInferenceBodyTest(t, h, 300*time.Millisecond)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	accounts := func() (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM accounts WHERE account_id LIKE 'prepaid_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	send := func(t *testing.T, declared int, body string, closeWrite bool) (*http.Response, []byte) {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(conn, "POST /v1/balance/account HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n%s", addr, declared, body); err != nil {
			t.Fatal(err)
		}
		if closeWrite {
			if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		return resp, raw
	}

	const part = `{"ref":"abc"`
	resp, raw := send(t, 100, part, false)
	assertBoundedBodyRefusal(t, resp.StatusCode, resp.Header, raw, http.StatusRequestTimeout, "request_body_timeout")
	resp, raw = send(t, 100, part, true)
	assertBoundedBodyRefusal(t, resp.StatusCode, resp.Header, raw, http.StatusBadRequest, "invalid_request_body")
	if n := accounts(); n != 0 {
		t.Fatalf("incomplete uploads created %d accounts", n)
	}
	for i, body := range []string{"", part + "}", "not json"} {
		resp, raw = send(t, len(body), body, false)
		if resp.StatusCode != http.StatusCreated || !strings.Contains(string(raw), `"api_key"`) {
			t.Fatalf("body %q: status=%d body=%s", body, resp.StatusCode, raw)
		}
		if n := accounts(); n != i+1 {
			t.Fatalf("body %q: %d accounts, want %d", body, n, i+1)
		}
	}
}

func TestPrepaidAccountAbsentBody(t *testing.T) {
	h, _, dbPath, _ := newBoundedBodyHarness(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	accounts := func() (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM accounts WHERE account_id LIKE 'prepaid_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, tc := range []struct {
		name string
		body io.ReadCloser
	}{
		{"nil", nil},
		{"http.NoBody", http.NoBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := accounts()
			req := httptest.NewRequest(http.MethodPost, "/v1/balance/account", nil)
			req.Body = tc.body
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"api_key"`) {
				t.Fatalf("body=%s: status=%d resp=%s", tc.name, rec.Code, rec.Body.String())
			}
			if n := accounts(); n != before+1 {
				t.Fatalf("body=%s: %d accounts, want %d", tc.name, n, before+1)
			}
		})
	}
}

func TestImageGenerationOversizeDrainDoesNotChargeBudget(t *testing.T) {
	rawBody := strings.NewReader(strings.Repeat("x", imageGenerationsMaxBody*2))
	budget := newByteBudget(imageGenerationsMaxBody + 1)
	hold := budget.newHold("acct_img")
	defer hold.release()

	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", hold.reader(io.NopCloser(rawBody)))
	req.ContentLength = -1
	rec := httptest.NewRecorder()

	var s Server
	_, reqErr := s.parseImageGeneration(rec, req, rawBody, "acct_img", hold)
	if reqErr == nil || reqErr.status != http.StatusRequestEntityTooLarge || reqErr.code != "request_too_large" {
		t.Fatalf("reqErr=%+v, want 413 request_too_large", reqErr)
	}
	if hold.refused {
		t.Fatal("oversize drain charged imageBodyBudget and set hold.refused")
	}
	if rest, err := io.ReadAll(rawBody); err != nil || len(rest) != 0 {
		t.Fatalf("rawBody not drained: len=%d err=%v", len(rest), err)
	}
}
