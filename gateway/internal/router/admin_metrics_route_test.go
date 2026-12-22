package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminMetricsRequiresOperatorBearer(t *testing.T) {
	h, _, _, _ := newTestHarness(t, fakeOAuth{})
	for name, auth := range map[string]string{"none": "", "wrong": "Bearer not-the-operator-key", "basic": "Basic dXNlcjpwYXNz"} {
		req := httptest.NewRequest(http.MethodGet, "/admin/metrics", nil)
		req.RemoteAddr = "127.0.0.1:4000" // loopback alone must not be enough here
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "# TYPE") {
			t.Fatalf("%s: status %d body %q", name, rec.Code, rec.Body.String())
		}
	}
}

func TestAdminMetricsServesFullMetricsBehindAProxy(t *testing.T) {
	h, _, _, _ := newTestHarness(t, fakeOAuth{})
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics", nil)
	req.RemoteAddr = "198.51.100.7:4000"
	req.Header.Set("X-Forwarded-For", "203.0.113.9") // as an edge proxy would add
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content type %q", ct)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("operator metrics must not be cached")
	}
	// Behind a proxy, the operator bearer alone unlocks the operator-only
	// series.
	if !strings.Contains(rec.Body.String(), `gateway_inflight_requests{class="admin"} 1`) {
		t.Fatalf("/admin/metrics lacks the operator-only in-flight series:\n%s", rec.Body.String())
	}
	// The same internal series /metrics shows only to the operator.
	pub := httptest.NewRecorder()
	pubReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	pubReq.RemoteAddr = "198.51.100.7:4000"
	pubReq.Header.Set("Authorization", "Bearer operator-key")
	h.ServeHTTP(pub, pubReq)
	if withoutInflightLines(pub.Body.String()) != withoutInflightLines(rec.Body.String()) {
		t.Fatalf("/admin/metrics differs from operator /metrics:\n--- admin\n%s\n--- metrics\n%s", rec.Body.String(), pub.Body.String())
	}

	post := httptest.NewRequest(http.MethodPost, "/admin/metrics", nil)
	post.Header.Set("Authorization", "Bearer operator-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, post)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status %d", rec.Code)
	}
	anonPost := httptest.NewRequest(http.MethodPost, "/admin/metrics", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, anonPost)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST without the operator bearer: status %d, want 401", rec.Code)
	}
}

// withoutInflightLines drops in-flight gauge samples, which differ between
// two requests because each request counts itself under its own route class.
func withoutInflightLines(body string) string {
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "gateway_inflight_requests{") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
