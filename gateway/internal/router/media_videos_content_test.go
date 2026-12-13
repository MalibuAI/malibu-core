package router

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// assetServer is a second host that serves the file a /content redirect
// points at. It records what each request carried.
type assetServer struct {
	mu    sync.Mutex
	auth  []string
	rng   []string
	hits  int
	srv   *httptest.Server
	after func(w http.ResponseWriter, r *http.Request) bool
}

func newAssetServer(t *testing.T) *assetServer {
	t.Helper()
	a := &assetServer{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.auth = append(a.auth, r.Header.Get("Authorization"))
		a.rng = append(a.rng, r.Header.Get("Range"))
		a.hits++
		after := a.after
		a.mu.Unlock()
		if after != nil && after(w, r) {
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") == "bytes=0-2" {
			w.Header().Set("Content-Range", "bytes 0-2/7")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "MP4")
			return
		}
		_, _ = io.WriteString(w, "MP4DATA")
	}))
	t.Cleanup(a.srv.Close)
	return a
}

// allowLoopbackRedirects lets the test's http loopback asset host through
// the scheme and address checks, and restores them afterwards.
func allowLoopbackRedirects(t *testing.T) {
	t.Helper()
	schemes, allowed, anyPort := videoRedirectSchemes, videoRedirectAddrAllowed, videoRedirectAnyPort
	videoRedirectSchemes = map[string]bool{"https": true, "http": true}
	videoRedirectAddrAllowed = func(netip.Addr) bool { return true }
	videoRedirectAnyPort = true
	t.Cleanup(func() {
		videoRedirectSchemes, videoRedirectAddrAllowed, videoRedirectAnyPort = schemes, allowed, anyPort
	})
}

// completedVideo creates a job and drives it to completed.
func completedVideo(t *testing.T, vr *videoRig) string {
	t.Helper()
	v := vr.mustCreate(t)
	exp := vr.now().Add(24 * time.Hour).Unix()
	vr.up.set("vup_b", map[string]any{"status": "completed", "progress": 100, "expires_at": exp})
	vr.poll()
	if got := vr.get(t, v.ID); got.Status != "completed" {
		t.Fatalf("not completed: %+v", got)
	}
	return v.ID
}

func TestVideoContentFollowsRedirectWithoutKey(t *testing.T) {
	allowLoopbackRedirects(t)
	vr := newVideoRig(t)
	asset := newAssetServer(t)
	vr.up.contentRedirect = asset.srv.URL + "/media/clip.mp4"
	id := completedVideo(t, vr)

	rec := vr.do(http.MethodGet, "/v1/videos/"+id+"/content", vr.key, "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "MP4DATA" || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("content: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = vr.do(http.MethodGet, "/v1/videos/"+id+"/content", vr.key, "", nil, "Range", "bytes=0-2")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "MP4" || rec.Header().Get("Content-Range") != "bytes 0-2/7" {
		t.Fatalf("range: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	asset.mu.Lock()
	defer asset.mu.Unlock()
	if asset.hits != 2 || asset.rng[1] != "bytes=0-2" {
		t.Fatalf("asset hits %d ranges %q", asset.hits, asset.rng)
	}
	for _, a := range asset.auth {
		if a != "" {
			t.Fatalf("upstream key sent to the asset host: %q", a)
		}
	}
}

func TestVideoContentRedirectGuards(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, vr *videoRig, asset *assetServer)
	}{
		{"http hop refused by default", func(t *testing.T, vr *videoRig, asset *assetServer) {
			vr.up.contentRedirect = asset.srv.URL + "/clip.mp4"
		}},
		{"private address refused even over an allowed scheme", func(t *testing.T, vr *videoRig, asset *assetServer) {
			schemes, anyPort := videoRedirectSchemes, videoRedirectAnyPort
			videoRedirectSchemes = map[string]bool{"https": true, "http": true}
			videoRedirectAnyPort = true
			t.Cleanup(func() { videoRedirectSchemes, videoRedirectAnyPort = schemes, anyPort })
			vr.up.contentRedirect = asset.srv.URL + "/clip.mp4"
		}},
		{"userinfo refused", func(t *testing.T, vr *videoRig, asset *assetServer) {
			allowLoopbackRedirects(t)
			vr.up.contentRedirect = strings.Replace(asset.srv.URL, "http://", "http://user:pw@", 1) + "/clip.mp4"
		}},
		{"redirect loop capped", func(t *testing.T, vr *videoRig, asset *assetServer) {
			allowLoopbackRedirects(t)
			vr.up.contentRedirect = asset.srv.URL + "/loop"
			asset.after = func(w http.ResponseWriter, r *http.Request) bool {
				http.Redirect(w, r, "/loop", http.StatusFound)
				return true
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vr := newVideoRig(t)
			asset := newAssetServer(t)
			tc.setup(t, vr, asset)
			id := completedVideo(t, vr)
			rec := vr.do(http.MethodGet, "/v1/videos/"+id+"/content", vr.key, "", nil)
			if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "video_upstream_error") || strings.Contains(rec.Body.String(), "MP4") {
				t.Fatalf("got %d %s", rec.Code, rec.Body.String())
			}
			asset.mu.Lock()
			hits := asset.hits
			asset.mu.Unlock()
			if tc.name == "redirect loop capped" {
				if hits != videoContentMaxRedirects {
					t.Fatalf("asset hits %d, want %d", hits, videoContentMaxRedirects)
				}
			} else if hits != 0 {
				t.Fatalf("refused hop still reached the asset host (%d hits)", hits)
			}
		})
	}
}

func TestVideoContentDialChecksOnlyOtherHosts(t *testing.T) {
	resolver := videoContentResolver
	t.Cleanup(func() { videoContentResolver = resolver })
	videoContentResolver = fakeResolver{"assets.example": {netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("10.0.0.7")}}
	dialer := &net.Dialer{Timeout: time.Second}
	// Any answer that is not public refuses the whole host before dialing.
	if _, err := dialCheckedVideoContent(context.Background(), dialer, "tcp", "assets.example:443"); err != errVideoDialRefused {
		t.Fatalf("mixed public/private answer: err = %v", err)
	}
	if _, err := dialCheckedVideoContent(context.Background(), dialer, "tcp", "127.0.0.1:1"); err != errVideoDialRefused {
		t.Fatalf("loopback: err = %v", err)
	}
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.30.250.3": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fe80::1": false, "fd00:ec2::254": false, "::ffff:127.0.0.1": false,
	} {
		if got := videoRedirectAddrAllowed(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s allowed = %v, want %v", addr, got, want)
		}
	}
}

// A connection opened to one job's configured upstream is never reused,
// unchecked, by another job redirected to that host: only a request whose
// own configured upstream is that host:port takes the direct pool.
func TestVideoContentTrustIsPerRequestNotPerConnection(t *testing.T) {
	var direct, checked int
	rt := &videoContentRoundTripper{
		direct:  &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) { direct++; return nil, errVideoDialRefused }},
		checked: &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) { checked++; return nil, errVideoDialRefused }},
	}
	send := func(trusted, target string) {
		req, _ := http.NewRequestWithContext(withVideoTrustedHost(context.Background(), trusted), http.MethodGet, target, nil)
		_, _ = rt.RoundTrip(req)
	}
	send("http://upstream-a.example:8080/v1/videos/x/content", "http://upstream-a.example:8080/v1/videos/x/content")
	send("http://upstream-b.example/v1/videos/y/content", "http://upstream-a.example:8080/asset.mp4")
	send("http://upstream-a.example:8080/v1/videos/x/content", "http://upstream-a.example:9090/asset.mp4")
	send("", "http://upstream-a.example:8080/asset.mp4")
	if direct != 1 || checked != 3 {
		t.Fatalf("direct=%d checked=%d, want 1 and 3", direct, checked)
	}
}

func TestVideoContentRedirectDropsKeyAndReferer(t *testing.T) {
	base, _ := url.Parse("https://up.example/v1/videos/x/content")
	for _, tc := range []struct {
		target  string
		keepKey bool
	}{
		{"https://up.example/again", true},
		{"https://UP.example:443/again", true},
		{"https://cdn.up.example/a.mp4", false},
	} {
		u, _ := url.Parse(tc.target)
		req := &http.Request{URL: u, Header: http.Header{"Authorization": {"Bearer k"}, "Referer": {base.String()}, "Range": {"bytes=0-2"}}}
		if err := checkVideoContentRedirect(req, []*http.Request{{URL: base}}); err != nil {
			t.Fatalf("%s: %v", tc.target, err)
		}
		if (req.Header.Get("Authorization") != "") != tc.keepKey || req.Header.Get("Referer") != "" || req.Header.Get("Range") != "bytes=0-2" {
			t.Fatalf("%s: headers %v", tc.target, req.Header)
		}
	}
}

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	if ips, ok := f[host]; ok {
		return ips, nil
	}
	return []netip.Addr{netip.MustParseAddr(host)}, nil
}

func TestVideoContentRedirectPortAndSchemeRules(t *testing.T) {
	base, _ := url.Parse("https://up.example/v1/videos/x/content")
	for target, ok := range map[string]bool{
		"https://cdn.example/a.mp4":      true,
		"https://cdn.example:443/a.mp4":  true,
		"https://cdn.example:8443/a.mp4": false,
		"https://up.example:8443/a.mp4":  false,
		"http://cdn.example/a.mp4":       false,
		"https://u:p@cdn.example/a.mp4":  false,
	} {
		u, _ := url.Parse(target)
		err := checkVideoContentRedirect(&http.Request{URL: u, Header: http.Header{}}, []*http.Request{{URL: base}})
		if (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok=%v", target, err, ok)
		}
	}
}

func TestVideoContentTTLStandsInForMissingExpiry(t *testing.T) {
	for _, ttl := range []int{0, 28800} {
		vr := newVideoRig(t, func(c *config.Config) { c.RouterBackend.VideoModels[0].ContentTTLSeconds = ttl })
		v := vr.mustCreate(t)
		vr.up.set("vup_b", map[string]any{"status": "completed", "progress": 100})
		vr.poll()
		got := vr.get(t, v.ID)
		if got.Status != "completed" || len(vr.closes) != 1 || vr.closes[0].Outcome != "succeeded" {
			t.Fatalf("ttl %d: %+v closes %+v", ttl, got, vr.closes)
		}
		if ttl == 0 {
			if got.ExpiresAt != nil {
				t.Fatalf("no ttl: expires_at = %v", *got.ExpiresAt)
			}
			continue
		}
		if got.ExpiresAt == nil || *got.ExpiresAt != vr.now().Add(8*time.Hour).Unix() {
			t.Fatalf("ttl: expires_at = %v", got.ExpiresAt)
		}
		vr.advance(8*time.Hour + time.Second)
		if rec := vr.do(http.MethodGet, "/v1/videos/"+v.ID+"/content", vr.key, "", nil); rec.Code != http.StatusGone {
			t.Fatalf("after ttl: %d", rec.Code)
		}
	}
}

func TestVideoContentTTLAnchorsOnUpstreamCompletion(t *testing.T) {
	vr := newVideoRig(t, func(c *config.Config) { c.RouterBackend.VideoModels[0].ContentTTLSeconds = 28800 })
	v := vr.mustCreate(t)
	done := vr.now().Add(-30 * time.Minute)
	vr.up.set("vup_b", map[string]any{"status": "completed", "progress": 100, "completed_at": done.Unix()})
	vr.poll()
	got := vr.get(t, v.ID)
	if got.ExpiresAt == nil || *got.ExpiresAt != done.Add(8*time.Hour).Unix() {
		t.Fatalf("expires_at = %v, want completed_at + ttl", got.ExpiresAt)
	}
	// A completed_at in the future falls back to the observation time.
	vr2 := newVideoRig(t, func(c *config.Config) { c.RouterBackend.VideoModels[0].ContentTTLSeconds = 28800 })
	v2 := vr2.mustCreate(t)
	vr2.up.set("vup_b", map[string]any{"status": "completed", "progress": 100, "completed_at": vr2.now().Add(time.Hour).Unix()})
	vr2.poll()
	if got := vr2.get(t, v2.ID); got.ExpiresAt == nil || *got.ExpiresAt != vr2.now().Add(8*time.Hour).Unix() {
		t.Fatalf("future completed_at: expires_at = %v", got.ExpiresAt)
	}
}
