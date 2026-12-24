package router

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestByteBudget_AcquireReleaseAndAlwaysOneAdmitted(t *testing.T) {
	b := newByteBudget(100)
	if !b.tryAcquire("", 0, 500) {
		t.Fatal("an idle budget must admit one request of any size")
	}
	if b.tryAcquire("", 0, 1) {
		t.Fatal("a full budget admitted more")
	}
	b.release("", 500)
	if !b.tryAcquire("", 0, 60) || !b.tryAcquire("", 0, 40) || b.tryAcquire("", 0, 1) {
		t.Fatal("budget does not add up to its limit")
	}
	if got := b.refused.Load(); got != 2 {
		t.Fatalf("refused=%d want 2", got)
	}
	b.release("", 100)
	if got := b.used.Load(); got != 0 {
		t.Fatalf("used=%d after releasing everything", got)
	}
	var unlimited *byteBudget
	if !unlimited.tryAcquire("", 0, 1<<40) {
		t.Fatal("nil budget refused")
	}
}

func TestBudgetHold_ReaderChargesAndShrinks(t *testing.T) {
	b := newByteBudget(1 << 20)
	h := b.newHold("acct")
	body, err := io.ReadAll(h.reader(io.NopCloser(strings.NewReader(strings.Repeat("x", 3000)))))
	if err != nil || len(body) != 3000 {
		t.Fatalf("read %d bytes, err %v", len(body), err)
	}
	if got := b.used.Load(); got != 3000 {
		t.Fatalf("used=%d want 3000 (bytes read)", got)
	}
	h.shrinkTo(2500)
	if got := b.used.Load(); got != 2500 {
		t.Fatalf("used=%d after shrink want 2500", got)
	}
	h.release()
	h.release()
	if got := b.used.Load(); got != 0 {
		t.Fatalf("used=%d after release", got)
	}
}

func TestBudgetHold_ReaderStopsWhenBudgetFull(t *testing.T) {
	b := newByteBudget(1000)
	other := b.newHold("other")
	if !other.acquire(900) {
		t.Fatal("setup")
	}
	h := b.newHold("acct")
	_, err := io.ReadAll(h.reader(io.NopCloser(bytes.NewReader(make([]byte, 5000)))))
	if !errors.Is(err, errRequestBodyBudget) || !h.refused {
		t.Fatalf("err=%v refused=%v want the budget error", err, h.refused)
	}
	h.release()
	other.release()
	if got := b.used.Load(); got != 0 {
		t.Fatalf("used=%d want 0", got)
	}
}

func TestBudgetHold_ConcurrentHoldsNeverExceedLimit(t *testing.T) {
	b := newKeyedByteBudget(10_000)
	var wg sync.WaitGroup
	var mu sync.Mutex
	maxSeen := int64(0)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 200; k++ {
				h := b.newHold(fmt.Sprintf("acct%d", k%5))
				if h.acquire(700) {
					mu.Lock()
					if u := b.used.Load(); u > maxSeen {
						maxSeen = u
					}
					mu.Unlock()
				}
				h.release()
			}
		}()
	}
	wg.Wait()
	if maxSeen > 10_000 {
		t.Fatalf("budget exceeded: %d", maxSeen)
	}
	if b.used.Load() != 0 {
		t.Fatalf("leaked %d", b.used.Load())
	}
}

// A chat request whose body does not fit beside the bodies other requests
// hold is refused with a retryable 503 gateway_busy while it is read; once
// they finish it is admitted again.
func TestChatRequestBodyBudgetRefusesWithGatewayBusy(t *testing.T) {
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Limits.RequestBodyBytes = 64 << 10
		cfg.Limits.InflightRequestBodyBytes = 64 << 10
	}, WithHTTPClient(noopClient()))
	fullKey := createAccountAndKey(t, store, cfg, "acct_body_budget")
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(noopClient()))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	other := srv.requestBodyBudget.newHold("acct_other_tenant")
	if !other.acquire(60 << 10) {
		t.Fatal("setup")
	}
	body := `{"model":"x","messages":[{"role":"user","content":"` + strings.Repeat("a", 8<<10) + `"}]}`
	post := func() *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+fullKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := post()
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "1" {
		t.Fatalf("status=%d retry-after=%q body=%s", resp.StatusCode, resp.Header.Get("Retry-After"), raw)
	}
	assertErrorCode(t, string(raw), "gateway_busy")
	if srv.requestBodyBudget.refused.Load() != 1 {
		t.Fatalf("refused=%d want 1", srv.requestBodyBudget.refused.Load())
	}
	other.release()
	resp = post()
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable && strings.Contains(string(raw), "gateway_busy") {
		t.Fatalf("still refused after the other bodies were released: %s", raw)
	}
	if got := srv.requestBodyBudget.used.Load(); got != 0 {
		t.Fatalf("budget not returned after the request: used=%d", got)
	}
}

// A dedupe capture that does not fit the in-flight capture budget stops
// like an oversize one: delivered, not replayable, budget returned.
func TestStatusWriterCaptureBudgetOverflowsLikeOversize(t *testing.T) {
	saved := dedupeCaptureBudget
	dedupeCaptureBudget = newByteBudget(100)
	t.Cleanup(func() { dedupeCaptureBudget = saved })
	hog := dedupeCaptureBudget.newHold("")
	hog.acquire(90)

	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec}
	sw.armDedupeCapture(1 << 20)
	if _, err := sw.Write([]byte(strings.Repeat("y", 50))); err != nil {
		t.Fatal(err)
	}
	if rec.Body.Len() != 50 {
		t.Fatalf("buyer got %d bytes want 50", rec.Body.Len())
	}
	if sw.dedupePublishable() || !sw.dedupeDeliveredButUncacheable() {
		t.Fatal("capture past the budget must be delivered-but-uncacheable, as an oversize response is")
	}
	sw.releaseDedupeCaptureBudget()
	hog.release()
	if got := dedupeCaptureBudget.used.Load(); got != 0 {
		t.Fatalf("capture budget leaked %d", got)
	}

	sw2 := &statusWriter{ResponseWriter: httptest.NewRecorder()}
	sw2.armDedupeCapture(1 << 20)
	_, _ = sw2.Write([]byte("ok"))
	if !sw2.dedupePublishable() || dedupeCaptureBudget.used.Load() != 2 {
		t.Fatalf("publishable=%v used=%d", sw2.dedupePublishable(), dedupeCaptureBudget.used.Load())
	}
	sw2.releaseDedupeCaptureBudget()
	if dedupeCaptureBudget.used.Load() != 0 {
		t.Fatal("release did not return the capture")
	}
}

func TestProcessMetricsRender(t *testing.T) {
	text := renderProcessMetrics()
	for _, name := range []string{"go_memstats_alloc_bytes", "go_memstats_heap_inuse_bytes", "go_memstats_sys_bytes", "go_goroutines", "go_gc_cycles_total", "go_gc_pause_seconds_total"} {
		if !strings.Contains(text, "\n"+name+" ") {
			t.Fatalf("%s missing from:\n%s", name, text)
		}
	}
	if rss, ok := parseStatmRSS([]byte("1000 250 30 4 0 80 0\n"), 4096); !ok || rss != 250*4096 {
		t.Fatalf("statm rss=%d ok=%v", rss, ok)
	}
	if _, ok := parseStatmRSS([]byte("garbage"), 4096); ok {
		t.Fatal("bad statm parsed")
	}
}

func TestGatewayBusyMapsToAnthropicOverloaded(t *testing.T) {
	if got := anthropicErrorTypeFromOpenAI("server_error", "gateway_busy"); got != "overloaded_error" {
		t.Fatalf("anthropic type=%q want overloaded_error", got)
	}
}

// A declared Content-Length reserves nothing: a client that declares a
// large body and sends none of it holds no budget.
func TestBudgetHold_DeclaredLengthWithoutBytesHoldsNothing(t *testing.T) {
	b := newKeyedByteBudget(1000)
	pr, pw := io.Pipe()
	defer pw.Close()
	h := b.newHold("acct")
	_ = h.reader(pr) // the handler would now block reading; no byte arrives
	if got := b.used.Load(); got != 0 {
		t.Fatalf("used=%d before any byte arrived", got)
	}
	h.release()
}

// Below half the budget no share applies; above it, an account already
// holding its quarter gets no more while other accounts still fit.
func TestKeyedByteBudget_PerAccountShare(t *testing.T) {
	b := newKeyedByteBudget(1000) // 250 per account, shares from 500 held
	if !b.tryAcquire("a", 0, 200) || !b.tryAcquire("a", 0, 200) {
		t.Fatal("share applied below half the budget")
	}
	if b.tryAcquire("a", 0, 150) {
		t.Fatal("account a past its share admitted above half the budget")
	}
	if !b.tryAcquire("b", 0, 250) {
		t.Fatal("another account refused beside a")
	}
	if !b.tryAcquire("c", 0, 350) || b.tryAcquire("d", 0, 1) {
		t.Fatal("total limit not enforced")
	}
	held := map[string]int64{"a": 400, "b": 250, "c": 350}
	for k, n := range held {
		b.release(k, n)
	}
	if b.used.Load() != 0 || len(b.byKey) != 0 {
		t.Fatalf("used=%d keys=%d after releasing all", b.used.Load(), len(b.byKey))
	}
	if bodyBudgetKey("demo:1.2.3.4", true) != bodyBudgetKey("demo:5.6.7.8", true) {
		t.Fatal("demo identities must share one key")
	}
}

// One tenant reading bodies concurrently cannot take more than its share,
// so another tenant's request still fits.
func TestChatRequestBodyBudgetPerAccountShareLeavesRoom(t *testing.T) {
	b := newKeyedByteBudget(64 << 10) // 16 KiB per account
	hogs := []*budgetHold{}
	for i := 0; i < 6; i++ {
		h := b.newHold("acct_hog")
		_, _ = io.ReadAll(h.reader(io.NopCloser(bytes.NewReader(make([]byte, 12<<10)))))
		hogs = append(hogs, h)
	}
	// It may pass its 16 KiB share only while the total is under half.
	if got := b.used.Load(); got > 32<<10+12<<10 {
		t.Fatalf("one account holds %d bytes, more than its share allows", got)
	}
	other := b.newHold("acct_victim")
	if _, err := io.ReadAll(other.reader(io.NopCloser(bytes.NewReader(make([]byte, 12<<10))))); err != nil {
		t.Fatalf("another tenant refused while one account held its share: %v", err)
	}
	other.release()
	for _, h := range hogs {
		h.release()
	}
	if b.used.Load() != 0 {
		t.Fatalf("leaked %d", b.used.Load())
	}
}

// A gzip body is charged at its decoded size: a small compressed upload
// that decodes past the room left is refused, not held at 1/1000 its size.
func TestChatGzipBodyChargedAtDecodedSize(t *testing.T) {
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Limits.RequestBodyBytes = 64 << 10
		cfg.Limits.InflightRequestBodyBytes = 64 << 10
	}, WithHTTPClient(noopClient()))
	fullKey := createAccountAndKey(t, store, cfg, "acct_gzip_budget")
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(noopClient()))
	other := srv.requestBodyBudget.newHold("acct_other_tenant")
	if !other.acquire(40 << 10) {
		t.Fatal("setup")
	}
	payload := `{"model":"x","messages":[{"role":"user","content":"` + strings.Repeat("a", 30<<10) + `"}]}`
	compressed := gzipBytes(t, []byte(payload))
	if len(compressed) > 2<<10 {
		t.Fatalf("setup: compressed %d bytes", len(compressed))
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(compressed))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s; want 503 gateway_busy (decoded 30 KiB, 24 KiB left)", rr.Code, rr.Body.String())
	}
	assertErrorCode(t, rr.Body.String(), "gateway_busy")
	other.release()
	if got := srv.requestBodyBudget.used.Load(); got != 0 {
		t.Fatalf("budget leaked %d", got)
	}
}

// Both limits look only at what other requests hold. A request alone on the
// gateway fits even past the total (a lone body within the per-request
// limit is never refused for good), and a single request is never stopped
// by its account's share: two large uploads from different accounts fit
// while the total has room (image edits of 23 and 30 MiB beside 10 MiB).
func TestByteBudget_LimitsCountOnlyOtherRequests(t *testing.T) {
	lone := newKeyedByteBudget(48 << 20)
	h := lone.newHold("acct")
	if _, err := io.ReadAll(h.reader(io.NopCloser(bytes.NewReader(make([]byte, 60<<20))))); err != nil {
		t.Fatalf("a lone request past the total was refused: %v", err)
	}
	h.release()

	img := newKeyedByteBudget(64 << 20) // 16 MiB share, from 32 MiB held
	a := img.newHold("acct_a")
	if _, err := io.ReadAll(a.reader(io.NopCloser(bytes.NewReader(make([]byte, 10<<20))))); err != nil {
		t.Fatal(err)
	}
	b := img.newHold("acct_b")
	if _, err := io.ReadAll(b.reader(io.NopCloser(bytes.NewReader(make([]byte, 30<<20))))); err != nil {
		t.Fatalf("a single 30 MiB upload was stopped by its share beside 10 MiB: %v", err)
	}
	// A second request of acct_b, which already holds 30 MiB of its 16 MiB
	// share above half the budget, gets nothing more.
	b2 := img.newHold("acct_b")
	if _, err := io.ReadAll(b2.reader(io.NopCloser(bytes.NewReader(make([]byte, 1<<20))))); !errors.Is(err, errRequestBodyBudget) {
		t.Fatalf("second request past the share: err=%v want the budget error", err)
	}
	// Another account still fits in the room left.
	c := img.newHold("acct_c")
	if _, err := io.ReadAll(c.reader(io.NopCloser(bytes.NewReader(make([]byte, 20<<20))))); err != nil {
		t.Fatalf("another account refused with room left: %v", err)
	}
	for _, x := range []*budgetHold{a, b, b2, c} {
		x.release()
	}
	if img.used.Load() != 0 || len(img.byKey) != 0 {
		t.Fatalf("used=%d keys=%d", img.used.Load(), len(img.byKey))
	}
}

// Gzip decoding is charged chunk by chunk: a small compressed body whose
// decoded size does not fit stops decoding at the budget instead of
// allocating the whole decoded body first.
func TestDecodeGzipRequestBodyChargedStopsAtBudget(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 4<<20)
	compressed := gzipBytes(t, payload)
	b := newKeyedByteBudget(1 << 20)
	other := b.newHold("other")
	other.acquire(512 << 10)
	h := b.newHold("acct")
	_, err := decodeGzipRequestBodyCharged(compressed, 8<<20, h.acquire)
	if !errors.Is(err, errRequestBodyBudget) {
		t.Fatalf("err=%v want the budget error", err)
	}
	if h.held > 1<<20 {
		t.Fatalf("decode held %d bytes past the 1 MiB budget", h.held)
	}
	h.release()
	other.release()
	got, err := decodeGzipRequestBodyCharged(compressed, 8<<20, nil)
	if err != nil || len(got) != len(payload) {
		t.Fatalf("uncharged decode: %d bytes, err %v", len(got), err)
	}
}

// The chat gzip path in order: the compressed body is read through the hold,
// decoding charges each decoded chunk on top of it (the compressed bytes are
// still in memory), and the hold then shrinks to the decoded size. The peak
// is exactly compressed + decoded, the hold never drifts or goes negative,
// and releasing it returns the budget to zero.
func TestBudgetHold_GzipPeakIsCompressedPlusDecoded(t *testing.T) {
	b := newKeyedByteBudget(64 << 20)
	h := b.newHold("acct")
	payload := bytes.Repeat([]byte("abcdefgh"), 64<<10) // 512 KiB
	compressed := gzipBytes(t, payload)
	body, err := io.ReadAll(h.reader(io.NopCloser(bytes.NewReader(compressed))))
	if err != nil {
		t.Fatal(err)
	}
	if h.held != int64(len(compressed)) || b.used.Load() != h.held {
		t.Fatalf("after read held=%d used=%d want %d", h.held, b.used.Load(), len(compressed))
	}
	var peak int64
	charge := func(n int64) bool {
		ok := h.acquire(n)
		if h.held < 0 || b.used.Load() != h.held {
			t.Fatalf("drift: held=%d used=%d", h.held, b.used.Load())
		}
		if h.held > peak {
			peak = h.held
		}
		return ok
	}
	decoded, err := decodeGzipRequestBodyCharged(body, 1<<20, charge)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, payload) {
		t.Fatal("decoded mismatch")
	}
	if want := int64(len(compressed) + len(decoded)); peak != want {
		t.Fatalf("peak=%d want compressed+decoded=%d", peak, want)
	}
	h.shrinkTo(int64(len(decoded)))
	if h.held != int64(len(decoded)) || b.used.Load() != h.held {
		t.Fatalf("after shrink held=%d used=%d want %d", h.held, b.used.Load(), len(decoded))
	}
	h.release()
	h.release()
	if h.held != 0 || b.used.Load() != 0 {
		t.Fatalf("after release held=%d used=%d", h.held, b.used.Load())
	}
}
