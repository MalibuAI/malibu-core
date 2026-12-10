package dbimport

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestCheckIP(t *testing.T) {
	cases := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true},
		{"127.5.5.5", true},
		{"10.1.2.3", true},
		{"172.16.0.1", true},
		{"172.31.255.255", true},
		{"192.168.1.1", true},
		{"169.254.169.254", true},
		{"169.254.1.1", true},
		{"100.64.0.1", true},
		{"100.127.255.254", true},
		{"100.100.100.200", true},
		{"0.0.0.0", true},
		{"224.0.0.1", true},
		{"255.255.255.255", true},
		{"::1", true},
		{"::", true},
		{"fd00:ec2::254", true},
		{"fc00::1", true},
		{"fe80::1", true},
		{"ff02::1", true},
		{"::ffff:127.0.0.1", true},
		{"::ffff:10.0.0.1", true},
		{"64:ff9b::a00:1", true},
		{"2002:a00:1::1", true},
		{"::a00:1", true},             // IPv4-compatible 10.0.0.1
		{"::808:808", true},           // IPv4-compatible, any embedded address
		{"2001:0:4136:e378::1", true}, // Teredo
		{"192.88.99.1", true},
		{"100::1", true},
		{"64:ff9b::808:808", true}, // NAT64 of a public address: still refused
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"100.63.255.255", false},
		{"100.128.0.0", false},
		{"172.32.0.1", false},
		{"2606:4700:4700::1111", false},
		{"::ffff:8.8.8.8", false},
	}
	for _, tc := range cases {
		err := CheckIP(netip.MustParseAddr(tc.ip))
		if (err != nil) != tc.blocked {
			t.Errorf("%s: blocked=%v, want %v", tc.ip, err != nil, tc.blocked)
		}
	}
	if CheckIP(netip.Addr{}) == nil {
		t.Error("invalid address allowed")
	}
}

type staticResolver map[string][]netip.Addr

func (r staticResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if ips, ok := r[host]; ok {
		return ips, nil
	}
	return nil, errors.New("no such host")
}

func TestDialerRefusesBlockedResolutions(t *testing.T) {
	d := newDownloader(0, 0)
	d.resolver = staticResolver{
		"loop.test":     {netip.MustParseAddr("127.0.0.1")},
		"private.test":  {netip.MustParseAddr("10.0.0.5")},
		"meta.test":     {netip.MustParseAddr("169.254.169.254")},
		"v6loop.test":   {netip.MustParseAddr("::1")},
		"mixed.test":    {netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.1")},
		"rebinder.test": {netip.MustParseAddr("192.168.0.10")},
	}
	for _, addr := range []string{"loop.test:443", "private.test:443", "meta.test:443", "v6loop.test:443", "mixed.test:443", "rebinder.test:443", "127.0.0.1:443", "[::1]:443", "169.254.169.254:80"} {
		conn, err := d.dialContext(context.Background(), "tcp", addr)
		if err == nil {
			conn.Close()
			t.Fatalf("%s: dial allowed", addr)
		}
		if !errors.Is(err, ErrBlockedAddress) {
			t.Fatalf("%s: got %v, want ErrBlockedAddress", addr, err)
		}
	}
}

// The production dialer (default policy) refuses the httptest loopback
// server outright, for the first request and so for any redirect.
func TestDownloadDefaultPolicyRefusesLoopbackServer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()
	d := newDownloader(0, 5*time.Second)
	d.rootCAs = poolFor(srv)
	_, _, err := d.open(context.Background(), srv.URL+"/obj?X-Signature=secret")
	if err == nil || !strings.Contains(err.Error(), ErrBlockedAddress.Error()) {
		t.Fatalf("got %v, want blocked", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaks the query string: %v", err)
	}
}

func poolFor(srv *httptest.Server) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return pool
}

// testDownloader reaches httptest on loopback: the policy seam is
// unexported and only tests set it.
func testDownloader(srv *httptest.Server, maxBytes int64, timeout time.Duration) *downloader {
	d := newDownloader(maxBytes, timeout)
	d.ipPolicy = func(ip netip.Addr) error {
		if ip.Unmap().IsLoopback() {
			return nil
		}
		return CheckIP(ip)
	}
	d.rootCAs = poolFor(srv)
	return d
}

func readAll(t *testing.T, d *downloader, url string) ([]byte, error) {
	t.Helper()
	body, cancel, err := d.open(context.Background(), url)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer body.Close()
	return io.ReadAll(body)
}

func TestDownloadRefusesHTTP(t *testing.T) {
	d := newDownloader(0, time.Second)
	if _, _, err := d.open(context.Background(), "http://example.com/x"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("got %v", err)
	}
	if _, _, err := d.open(context.Background(), "https://user:pw@example.com/x"); err == nil {
		t.Fatal("userinfo accepted")
	}
}

func TestDownloadRedirects(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-http":
			http.Redirect(w, r, "http://"+r.Host+"/data", http.StatusFound)
		case "/hop1":
			http.Redirect(w, r, "/hop2", http.StatusFound)
		case "/hop2":
			http.Redirect(w, r, "/hop3", http.StatusFound)
		case "/hop3":
			http.Redirect(w, r, "/data", http.StatusFound)
		case "/hop0":
			http.Redirect(w, r, "/hop1", http.StatusFound)
		case "/data":
			_, _ = w.Write([]byte("ok"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	d := testDownloader(srv, 0, 5*time.Second)
	if _, err := readAll(t, d, srv.URL+"/to-http?sig=secret"); err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Fatalf("redirect to http: got %v", err)
	} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "/data") {
		t.Fatalf("error leaks the URL: %v", err)
	}
	if got, err := readAll(t, d, srv.URL+"/hop1"); err != nil || string(got) != "ok" {
		t.Fatalf("3 redirects: got %q %v", got, err)
	}
	if _, err := readAll(t, d, srv.URL+"/hop0"); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("4 redirects: got %v", err)
	}
	if _, err := readAll(t, d, srv.URL+"/missing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("404: got %v", err)
	}
}

func TestDownloadSizeCap(t *testing.T) {
	payload := strings.Repeat("a", 100)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			// No Content-Length: the cap must hold while streaming.
			w.(http.Flusher).Flush()
		}
		_, _ = io.WriteString(w, payload)
	}))
	defer srv.Close()
	if _, err := readAll(t, testDownloader(srv, 99, 5*time.Second), srv.URL+"/len"); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("content-length over cap: got %v", err)
	}
	if _, err := readAll(t, testDownloader(srv, 99, 5*time.Second), srv.URL+"/chunked"); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("streamed over cap: got %v", err)
	}
	if got, err := readAll(t, testDownloader(srv, 100, 5*time.Second), srv.URL+"/chunked"); err != nil || len(got) != 100 {
		t.Fatalf("exactly at cap: got %d %v", len(got), err)
	}
}

func TestDownloadTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("abc"))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	_, err := readAll(t, testDownloader(srv, 0, 300*time.Millisecond), srv.URL+"/slow")
	if err == nil {
		t.Fatal("stalled download succeeded")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("timeout not enforced: %v", time.Since(start))
	}
}

func TestRedactURL(t *testing.T) {
	got := RedactURL("https://bucket.example.com/path/obj.enc?X-Signature=abc&X-Credential=def")
	if got != "https://bucket.example.com/<redacted>" {
		t.Fatalf("got %q", got)
	}
}
