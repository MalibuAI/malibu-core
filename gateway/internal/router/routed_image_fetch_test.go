package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

type stubImageResolver struct {
	ips    []netip.Addr
	byHost map[string][]netip.Addr
	err    error
}

func (s stubImageResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if s.byHost != nil {
		if ips, ok := s.byHost[host]; ok {
			return ips, nil
		}
	}
	return s.ips, s.err
}

func withRoutedImageFetcher(f *routedImageFetcher) Option {
	return func(s *Server) {
		if s.routerBackend != nil {
			s.routerBackend.imageFetcher = f
		}
	}
}

func boolPtr(v bool) *bool { return &v }

func newTestImageFetcher(allowHTTP, anyPort bool, allowAddr func(netip.Addr) bool, ips []netip.Addr) *routedImageFetcher {
	f := &routedImageFetcher{
		allowHTTP:   allowHTTP,
		anyPort:     anyPort,
		addrAllowed: allowAddr,
	}
	if f.addrAllowed == nil {
		f.addrAllowed = func(a netip.Addr) bool { return !isForbiddenRoutedImageIP(a) }
	}
	if ips != nil {
		f.resolver = stubImageResolver{ips: ips}
	} else {
		f.resolver = net.DefaultResolver
	}
	f.transport = f.newTransport()
	return f
}

func minimalPNGBytes() []byte {
	b, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=")
	return b
}

func minimalJPEGBytes() []byte {
	return []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
}

func minimalWEBPBytes() []byte {
	return []byte("RIFF\x18\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
}

func minimalGIFBytes() []byte {
	return []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
}

func makeImageReqBody(urls ...string) []byte {
	parts := []map[string]any{{"type": "text", "text": "describe"}}
	for _, u := range urls {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": u},
		})
	}
	b, _ := json.Marshal(map[string]any{
		"model":    "glm-5.3-flash",
		"messages": []map[string]any{{"role": "user", "content": parts}},
	})
	return b
}

func TestRoutedImageFetch_InlinesAllowedFormatsAndCaches(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("expected Accept-Encoding: identity, got %q", r.Header.Get("Accept-Encoding"))
		}
		hits.Add(1)
		switch r.URL.Path {
		case "/a.png":
			_, _ = w.Write(minimalPNGBytes())
		case "/a.jpg":
			_, _ = w.Write(minimalJPEGBytes())
		case "/a.webp":
			_, _ = w.Write(minimalWEBPBytes())
		case "/a.gif":
			_, _ = w.Write(minimalGIFBytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	body := makeImageReqBody(srv.URL+"/a.png", srv.URL+"/a.jpg", srv.URL+"/a.webp", srv.URL+"/a.gif", srv.URL+"/a.png")
	out, cache, err := f.inline(context.Background(), "acct-test", body)
	if err != nil {
		t.Fatalf("inline failed: %v", err)
	}
	if hits.Load() != 4 {
		t.Fatalf("expected 4 unique fetches (deduped repeat), got %d", hits.Load())
	}
	for _, expected := range []string{"data:image/png;base64,", "data:image/jpeg;base64,", "data:image/webp;base64,", "data:image/gif;base64,"} {
		if !bytes.Contains(out, []byte(expected)) {
			t.Fatalf("expected output to contain %s", expected)
		}
	}
	cachedOut, err := applyCachedRoutedRemoteImages(body, cache)
	if err != nil {
		t.Fatalf("applyCachedRoutedRemoteImages failed: %v", err)
	}
	if !bytes.Contains(cachedOut, []byte("data:image/png;base64,")) || hits.Load() != 4 {
		t.Fatalf("expected cache reuse with 0 extra fetches, got hits=%d", hits.Load())
	}
	if _, err := applyCachedRoutedRemoteImages(makeImageReqBody(srv.URL+"/uncached.png"), cache); !errors.Is(err, errRoutedUnsupportedMedia) {
		t.Fatalf("expected errRoutedUnsupportedMedia for uncached URL, got %v", err)
	}
}

func TestRoutedImageFetch_PreservesLargeIntegerLiterals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(minimalPNGBytes())
	}))
	defer srv.Close()
	f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	raw := `{"model":"glm-5.3-flash","seed":9007199254740993,"max_completion_tokens":9007199254740995,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + srv.URL + `/a.png","detail":"high"}}]}]}`
	out, _, err := f.inline(context.Background(), "acct-test", []byte(raw))
	if err != nil {
		t.Fatalf("inline failed: %v", err)
	}
	if !bytes.Contains(out, []byte("9007199254740993")) || !bytes.Contains(out, []byte("9007199254740995")) {
		t.Fatalf("expected exact int64 literals preserved, got %s", string(out))
	}
	if !bytes.Contains(out, []byte(`"detail":"high"`)) {
		t.Fatalf("expected detail preserved, got %s", string(out))
	}
}

func TestRoutedImageFetch_RejectsNonImageMimeAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>nope</body></html>"))
		case "/svg":
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
		case "/pdf":
			_, _ = w.Write([]byte("%PDF-1.4\n..."))
		case "/empty":
			w.WriteHeader(http.StatusOK)
		case "/missing":
			http.NotFound(w, r)
		case "/huge":
			_, _ = w.Write(minimalPNGBytes())
			_, _ = w.Write(bytes.Repeat([]byte{0x00}, routedMaxDataImageDecodedBytes))
		case "/exact4m":
			_, _ = w.Write(minimalPNGBytes())
			_, _ = w.Write(bytes.Repeat([]byte{0x00}, routedMaxDataImageDecodedBytes-len(minimalPNGBytes())))
		default:
			_, _ = w.Write(minimalPNGBytes())
		}
	}))
	defer srv.Close()

	f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	for _, path := range []string{"/html", "/svg", "/pdf"} {
		_, _, err := f.inline(context.Background(), "acct-test", makeImageReqBody(srv.URL+path))
		if !errors.Is(err, errRoutedUnsupportedMedia) {
			t.Fatalf("%s: expected errRoutedUnsupportedMedia, got %v", path, err)
		}
	}
	for _, path := range []string{"/empty", "/missing", "/huge"} {
		_, _, err := f.inline(context.Background(), "acct-test", makeImageReqBody(srv.URL+path))
		var reqErr *routedClientRequestError
		if !errors.As(err, &reqErr) {
			t.Fatalf("%s: expected routedClientRequestError, got %v", path, err)
		}
	}
	if _, _, err := f.inline(context.Background(), "acct-test", makeImageReqBody(srv.URL+"/exact4m")); err != nil {
		t.Fatalf("exact 4 MiB image should succeed, got %v", err)
	}
}

func TestRoutedImageFetch_EnforcesBudgetsAndURLCap(t *testing.T) {
	var hits atomic.Int32
	chunk := append(minimalPNGBytes(), bytes.Repeat([]byte{0x01}, (4<<20)-len(minimalPNGBytes()))...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(chunk)
	}))
	defer srv.Close()

	f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	urls := make([]string, 9)
	for i := range urls {
		urls[i] = srv.URL + "/big.png"
	}
	_, _, err := f.inline(context.Background(), "acct-test", makeImageReqBody(urls...))
	var reqErr *routedClientRequestError
	if !errors.As(err, &reqErr) || !strings.Contains(reqErr.message, "total image_url data payload") {
		t.Fatalf("expected total size limit error, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 fetch before duplicate total overflow rejection, got %d", hits.Load())
	}

	hits.Store(0)
	fullDataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(chunk)
	mixed := makeImageReqBody(fullDataURI, fullDataURI, fullDataURI, fullDataURI, fullDataURI, fullDataURI, fullDataURI, fullDataURI, srv.URL+"/never.png")
	if _, _, err := f.inline(context.Background(), "acct-test", mixed); !errors.As(err, &reqErr) {
		t.Fatalf("expected total limit rejection on mixed body, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 fetches when remaining budget is already 0, got %d", hits.Load())
	}

	smallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(minimalPNGBytes())
	}))
	defer smallSrv.Close()
	many := make([]string, routedMaxRemoteImagesPerRequest+1)
	for i := range many {
		many[i] = smallSrv.URL + "/u/" + string(rune('a'+i)) + ".png"
	}
	_, _, err = f.inline(context.Background(), "acct-test", makeImageReqBody(many...))
	if !errors.As(err, &reqErr) || !strings.Contains(reqErr.message, "too many unique remote image URLs") {
		t.Fatalf("expected unique URL cap error, got %v", err)
	}
}

func TestRoutedImageFetch_SSRFRedirectAndCanceledContext(t *testing.T) {
	t.Run("literal_blocks", func(t *testing.T) {
		for _, bad := range []string{
			"http://example.com/a.png",
			"https://127.0.0.1/a.png",
			"https://2130706433/a.png",
			"https://0x7f000001/a.png",
			"https://0177.0.0.1/a.png",
			"https://[::1]/a.png",
			"https://[::1%25lo]/a.png",
			"https://[fe80::1%25eth0]/a.png",
			"https://10.0.0.1/a.png",
			"https://169.254.169.254/a.png",
			"https://example.com:8443/a.png",
			"https://user:pass@example.com/a.png",
			"https://localhost/a.png",
			"https://foo.internal/a.png",
			"https://foo.local/a.png",
			"https://metadata.google.internal/a.png",
		} {
			_, _, err := inlineRoutedRemoteImages(context.Background(), "acct-test", makeImageReqBody(bad))
			if !errors.Is(err, errRoutedUnsupportedMedia) {
				t.Fatalf("%s: expected errRoutedUnsupportedMedia, got %v", bad, err)
			}
		}
	})

	t.Run("ipv6_extended_blocks", func(t *testing.T) {
		for _, ip := range []string{"2001::1", "::ffff:0:127.0.0.1", "::ffff:10.0.0.1", "fec0::1", "100::1", "2001:2::1", "192.0.2.1", "198.51.100.1", "203.0.113.1", "2001:db8::1", "3fff::1"} {
			if !isForbiddenRoutedImageIP(netip.MustParseAddr(ip)) {
				t.Fatalf("expected %s to be forbidden", ip)
			}
		}
	})

	t.Run("dns_private_ip_generic_error", func(t *testing.T) {
		f := newTestImageFetcher(false, false, nil, []netip.Addr{netip.MustParseAddr("10.0.0.5")})
		_, _, err := f.inline(context.Background(), "acct-test", makeImageReqBody("https://rebind.example.com/a.png"))
		var reqErr *routedClientRequestError
		if !errors.As(err, &reqErr) || reqErr.message != "failed to fetch remote image URL" {
			t.Fatalf("DNS rebind should return generic invalid_request (no oracle), got %v", err)
		}
	})

	t.Run("redirect_loop", func(t *testing.T) {
		var redirSrv *httptest.Server
		redirSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirSrv.URL+"/loop", http.StatusFound)
		}))
		defer redirSrv.Close()
		f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
		_, _, err := f.inline(context.Background(), "acct-test", makeImageReqBody(redirSrv.URL+"/loop"))
		if !errors.Is(err, errRoutedUnsupportedMedia) {
			t.Fatalf("redirect loop: expected errRoutedUnsupportedMedia, got %v", err)
		}
	})

	t.Run("redirect_private_host", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://127.0.0.1/secret", nil)
		req.Header.Set("Authorization", "Bearer top-secret")
		req.Header.Set("Cookie", "sid=123")
		req.Header.Set("Referer", "https://origin.example/p")
		if err := defaultRoutedImageFetcher.checkRedirect(req, []*http.Request{httptest.NewRequest(http.MethodGet, "https://cdn.example/a.png", nil)}); !errors.Is(err, errRoutedImageRedirectRefused) {
			t.Fatalf("private redirect: expected errRoutedImageRedirectRefused, got %v", err)
		}
	})

	t.Run("redirect_dns_private_ip_generic_error", func(t *testing.T) {
		var redirHits atomic.Int32
		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirHits.Add(1)
			http.Redirect(w, r, "https://rebind-target.example.com/secret.png", http.StatusFound)
		}))
		defer originSrv.Close()
		f := &routedImageFetcher{
			allowHTTP: true,
			anyPort:   true,
			addrAllowed: func(a netip.Addr) bool {
				return a == netip.MustParseAddr("127.0.0.1") || !isForbiddenRoutedImageIP(a)
			},
			resolver: stubImageResolver{
				byHost: map[string][]netip.Addr{
					"127.0.0.1":                 {netip.MustParseAddr("127.0.0.1")},
					"rebind-target.example.com": {netip.MustParseAddr("10.0.0.5")},
				},
			},
		}
		f.transport = f.newTransport()
		_, _, err := f.inline(context.Background(), "acct-test", makeImageReqBody(originSrv.URL+"/start"))
		var reqErr *routedClientRequestError
		if !errors.As(err, &reqErr) || reqErr.code != "invalid_request" || reqErr.message != "failed to fetch remote image URL" {
			t.Fatalf("redirect to DNS-private IP should return generic invalid_request, got %v", err)
		}
		if redirHits.Load() != 1 {
			t.Fatalf("expected 1 redirect hop before DNS refusal, got %d", redirHits.Load())
		}
	})

	t.Run("canceled_context", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(minimalPNGBytes())
		}))
		defer srv.Close()
		f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := f.inline(ctx, "acct-test", makeImageReqBody(srv.URL+"/a.png"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestRoutedImageFetch_ConfigValidationAndDiscovery(t *testing.T) {
	if err := config.ValidateRouterBackendModels(config.RouterBackendConfig{}, []config.RouterBackendModelConfig{{
		ID: "m1", UpstreamID: "m1", Vision: true, AllowRemoteImageURLs: true, InlineRemoteImageURLs: boolPtr(true),
	}}); err == nil {
		t.Fatal("expected error when both allow_remote_image_urls and inline_remote_image_urls are true")
	}
	if err := config.ValidateRouterBackendModels(config.RouterBackendConfig{}, []config.RouterBackendModelConfig{{
		ID: "m1", UpstreamID: "m1", Vision: false, InlineRemoteImageURLs: boolPtr(true),
	}}); err == nil {
		t.Fatal("expected error when inline_remote_image_urls is true without vision")
	}

	src := config.RouterBackendDiscoverySourceConfig{OwnedBy: "malibu", BaseURL: "http://127.0.0.1:9999/v1"}
	vTrue, vFalse := true, false
	discVis, _ := convertDiscoveredModelWithPresence(upstreamDiscoveredModel{
		ID:           "glm-5.3-flash",
		Capabilities: &upstreamDiscoveredCaps{Vision: &vTrue},
	}, src, config.RouterBackendDiscoveryConfig{})
	if !discVis.EffectiveInlineRemoteImageURLs() || discVis.AllowRemoteImageURLs {
		t.Fatalf("expected EffectiveInlineRemoteImageURLs=true AllowRemoteImageURLs=false, got %+v", discVis)
	}
	discText, _ := convertDiscoveredModelWithPresence(upstreamDiscoveredModel{
		ID:           "text-only",
		Capabilities: &upstreamDiscoveredCaps{Vision: &vFalse},
	}, src, config.RouterBackendDiscoveryConfig{})
	if discText.EffectiveInlineRemoteImageURLs() {
		t.Fatalf("expected EffectiveInlineRemoteImageURLs=false, got %+v", discText)
	}

	staticOptOut := config.RouterBackendModelConfig{ID: "m1", Vision: true, InlineRemoteImageURLs: boolPtr(false)}
	applyDiscoveredEnrichment(&staticOptOut, discVis, discoveredFieldPresence{Vision: true}, nil, true)
	if staticOptOut.EffectiveInlineRemoteImageURLs() {
		t.Fatal("expected explicit static inline_remote_image_urls=false to stay false on refresh")
	}
	staticText := config.RouterBackendModelConfig{ID: "m2", Vision: false}
	applyDiscoveredEnrichment(&staticText, discVis, discoveredFieldPresence{Vision: true}, nil, true)
	if !staticText.Vision || !staticText.EffectiveInlineRemoteImageURLs() {
		t.Fatalf("expected discovered vision to enable inline_remote_image_urls, got %+v", staticText)
	}
	applyDiscoveredEnrichment(&staticText, discText, discoveredFieldPresence{Vision: true}, nil, true)
	if staticText.Vision || staticText.InlineRemoteImageURLs != nil {
		t.Fatalf("expected vision=false refresh to clear InlineRemoteImageURLs, got %+v", staticText)
	}
	applyDiscoveredEnrichment(&staticOptOut, discText, discoveredFieldPresence{Vision: true}, nil, true)
	if staticOptOut.InlineRemoteImageURLs == nil || *staticOptOut.InlineRemoteImageURLs {
		t.Fatalf("expected explicit static false to survive vision=false refresh, got %+v", staticOptOut.InlineRemoteImageURLs)
	}
	applyDiscoveredEnrichment(&staticOptOut, discVis, discoveredFieldPresence{Vision: true}, nil, true)
	if staticOptOut.EffectiveInlineRemoteImageURLs() {
		t.Fatalf("expected explicit static false to remain disabled after vision flips back to true, got %+v", staticOptOut.InlineRemoteImageURLs)
	}
}

func TestRoutedImageFetch_EndToEndFailoverAndClampedInline(t *testing.T) {
	const imgURL = "https://cdn.example.invalid/cat.png"
	var imgHits atomic.Int32

	imgSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imgHits.Add(1)
		_, _ = w.Write(minimalPNGBytes())
	}))
	defer imgSrv.Close()
	imgAddr := imgSrv.Listener.Addr().String()
	testTr := imgSrv.Client().Transport.(*http.Transport).Clone()
	testTr.TLSClientConfig.ServerName = "example.com"
	baseDial := (&net.Dialer{}).DialContext
	testTr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return baseDial(ctx, network, imgAddr)
	}
	f := &routedImageFetcher{transport: testTr}

	var mu sync.Mutex
	var seenBodies []string
	var seenModels []string
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenBodies = append(seenBodies, string(b))
		seenModels = append(seenModels, "primary")
		mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"down"}}`))
	}))
	defer primarySrv.Close()

	secondarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenBodies = append(seenBodies, string(b))
		seenModels = append(seenModels, "secondary")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-2","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"inlined-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`))
	}))
	defer secondarySrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 5000,
				MaxOutputTokens: 32,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, primarySrv.URL)(c)
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:                    "vision-inline",
			UpstreamID:            "up-primary",
			MaxOutputTokens:       4096,
			ContextWindow:         131072,
			Vision:                true,
			InlineRemoteImageURLs: boolPtr(true),
			Upstreams: []config.RouterBackendUpstreamConfig{
				{UpstreamID: "up-primary", BaseURL: primarySrv.URL, APIKey: "k1"},
				{UpstreamID: "up-secondary", BaseURL: secondarySrv.URL, APIKey: "k2"},
			},
		}}
	}, withRoutedImageFetcher(f))
	key := createAccountAndKey(t, store, cfg, "acct-inline-e2e")
	payload := `{"model":"vision-inline","max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"` + imgURL + `"}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "inlined-ok") {
		t.Fatalf("expected 200 inlined-ok after failover, got %d %s", rec.Code, rec.Body.String())
	}
	if imgHits.Load() != 1 {
		t.Fatalf("expected exactly 1 image fetch across clamp + failover, got %d", imgHits.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenBodies) != 2 {
		t.Fatalf("expected 2 upstream attempts (primary + secondary), got %d", len(seenBodies))
	}
	for i, body := range seenBodies {
		if !strings.Contains(body, "data:image/png;base64,") {
			t.Fatalf("%s upstream did not receive inlined data URI: %s", seenModels[i], body)
		}
		if strings.Contains(body, imgURL) {
			t.Fatalf("%s upstream leaked raw remote URL: %s", seenModels[i], body)
		}
	}
}

func TestRoutedImageFetch_FailureClosesHoldAndReleasesSlot(t *testing.T) {
	const imgURL = "https://cdn.example.invalid/fail.png"
	imgSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer imgSrv.Close()
	imgAddr := imgSrv.Listener.Addr().String()
	testTr := imgSrv.Client().Transport.(*http.Transport).Clone()
	testTr.TLSClientConfig.ServerName = "example.com"
	baseDial := (&net.Dialer{}).DialContext
	testTr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return baseDial(ctx, network, imgAddr)
	}
	f := &routedImageFetcher{transport: testTr}

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-ok","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"slot-free"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
	}))
	defer upstreamSrv.Close()

	var closeMu sync.Mutex
	var closes []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 5000,
				MaxOutputTokens: 32,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closeMu.Lock()
			closes = append(closes, req)
			closeMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
		c.RouterBackend.MaxConcurrency = 1
		c.RouterBackend.PerModelConcurrency = 1
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:                    "vision-cleanup",
			UpstreamID:            "up-1",
			MaxOutputTokens:       4096,
			ContextWindow:         131072,
			Vision:                true,
			InlineRemoteImageURLs: boolPtr(true),
			Upstreams:             []config.RouterBackendUpstreamConfig{{UpstreamID: "up-1", BaseURL: upstreamSrv.URL, APIKey: "k1"}},
		}}
	}, withRoutedImageFetcher(f))
	key := createAccountAndKey(t, store, cfg, "acct-cleanup")

	// Request 1 fails during post-admit image fetch: must return 400 and close hold at 0.
	badPayload := `{"model":"vision-cleanup","max_tokens":32,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + imgURL + `"}}]}]}`
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(badPayload))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("Authorization", "Bearer "+key)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on failed image fetch, got %d %s", rec1.Code, rec1.Body.String())
	}

	closeMu.Lock()
	if len(closes) != 1 || closes[0].PromptTokens != 0 || closes[0].CompletionTokens != 0 || closes[0].UseBound || closes[0].SettleReason != "remote_image_fetch_failed" {
		t.Fatalf("expected zero close with remote_image_fetch_failed, got %+v", closes)
	}
	closeMu.Unlock()

	// Request 2 must immediately acquire the sole concurrency slot and succeed.
	okPayload := `{"model":"vision-cleanup","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(okPayload))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+key)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "slot-free") {
		t.Fatalf("expected 200 slot-free (proving slot released), got %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestRoutedImageFetch_PerAccountCapAndOtherAccountSucceeds(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			started <- struct{}{}
			<-release
		}
		_, _ = w.Write(minimalPNGBytes())
	}))
	defer srv.Close()
	defer close(release)
	f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, errs[idx] = f.inline(context.Background(), "acct-a", makeImageReqBody(srv.URL+"/slow"))
		}(i)
	}
	<-started
	<-started

	if _, _, err := f.inline(context.Background(), "acct-a", makeImageReqBody(srv.URL+"/fast")); !errors.Is(err, errRoutedImageFetchTooManyConcurrent) {
		t.Fatalf("expected errRoutedImageFetchTooManyConcurrent for acct-a 3rd fetch, got %v", err)
	}
	if _, _, err := f.inline(context.Background(), "acct-b", makeImageReqBody(srv.URL+"/fast")); err != nil {
		t.Fatalf("expected acct-b fetch to succeed while acct-a is capped, got %v", err)
	}

	select {
	case release <- struct{}{}:
	case <-time.After(time.Second):
	}
	select {
	case release <- struct{}{}:
	case <-time.After(time.Second):
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("slow fetch %d failed: %v", i, err)
		}
	}
	f.acctMu.Lock()
	left := f.acctActive["acct-a"]
	f.acctMu.Unlock()
	if left != 0 {
		t.Fatalf("expected acct-a slot count 0 after completion, got %d", left)
	}
}

func TestRoutedImageFetch_TEEAndPrivacyDisableInlining(t *testing.T) {
	const imgURL = "https://cdn.example.invalid/private.png"
	var imgHits atomic.Int32
	imgSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imgHits.Add(1)
		_, _ = w.Write(minimalPNGBytes())
	}))
	defer imgSrv.Close()
	f := &routedImageFetcher{transport: imgSrv.Client().Transport.(*http.Transport).Clone()}

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"ok","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:                    "vision-tee",
			UpstreamID:            "up-1",
			MaxOutputTokens:       4096,
			ContextWindow:         131072,
			Vision:                true,
			InlineRemoteImageURLs: boolPtr(true),
			EHBPEnabled:           true,
			Upstreams:             []config.RouterBackendUpstreamConfig{{UpstreamID: "up-1", BaseURL: upstreamSrv.URL, APIKey: "k1"}},
		}}
	}, withRoutedImageFetcher(f))
	key := createAccountAndKey(t, store, cfg, "acct-tee-inline")
	payload := `{"model":"vision-tee","max_tokens":32,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + imgURL + `"}}]}]}`

	for _, tc := range []struct {
		name  string
		hdr   string
		value string
	}{
		{"tee_header", "X-Malibu-Trust", "tee"},
		{"privacy_sort", "X-Malibu-Sort", "privacy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set(tc.hdr, tc.value)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400 rejecting remote URL, got %d %s", tc.name, rec.Code, rec.Body.String())
			}
			if imgHits.Load() != 0 {
				t.Fatalf("%s: expected 0 outbound fetches, got %d", tc.name, imgHits.Load())
			}
		})
	}
}

func TestRoutedImageFetch_DeadlineExceededAndBase64Len(t *testing.T) {
	for _, sample := range []string{"", "a", "abc", "ab=c", "ab!=", "da!a"} {
		if _, ok := decodedStdBase64Len(sample); ok {
			t.Fatalf("expected invalid base64 %q to fail", sample)
		}
	}
	pngB64 := base64.StdEncoding.EncodeToString(minimalPNGBytes())
	withNewlines := pngB64[:10] + "\r\n" + pngB64[10:]
	got, ok := decodedStdBase64Len(withNewlines)
	want, _ := base64.StdEncoding.DecodeString(withNewlines)
	if !ok || got != int64(len(want)) {
		t.Fatalf("decodedStdBase64Len mismatch: got (%d,%v) want %d", got, ok, len(want))
	}

	for _, bad := range []string{"ftp://example.com/a.png", "http://example.com/a.png"} {
		if _, _, err := inlineRoutedRemoteImages(context.Background(), "acct-test", makeImageReqBody(bad)); !errors.Is(err, errRoutedUnsupportedMedia) {
			t.Fatalf("expected errRoutedUnsupportedMedia for %s, got %v", bad, err)
		}
	}

	if err := assertNoRawRemoteImageURLs([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)); err != nil {
		t.Fatalf("plain text body should pass assertNoRawRemoteImageURLs: %v", err)
	}
	if err := assertNoRawRemoteImageURLs(makeImageReqBody("data:image/png;base64," + pngB64)); err != nil {
		t.Fatalf("data URI body should pass assertNoRawRemoteImageURLs: %v", err)
	}
	if err := assertNoRawRemoteImageURLs(makeImageReqBody("https://example.com/a.png")); !errors.Is(err, errRoutedUnsupportedMedia) {
		t.Fatalf("remote URL body should fail assertNoRawRemoteImageURLs, got %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	f := newTestImageFetcher(true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
	f.transport.ResponseHeaderTimeout = 100 * time.Millisecond
	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := f.fetchAndInline(shortCtx, f.httpClient(), srv.URL+"/hang", 4<<20)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded from fetchAndInline, got %v", err)
	}
}
