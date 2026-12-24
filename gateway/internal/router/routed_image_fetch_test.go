package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

type stubImageResolver struct {
	ips []netip.Addr
	err error
}

func (s stubImageResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	return s.ips, s.err
}

func withRoutedImageTestSeams(t *testing.T, allowHTTP, anyPort bool, allowAddr func(netip.Addr) bool, ips []netip.Addr) {
	t.Helper()
	origHTTP := routedImageFetchAllowHTTP
	origPort := routedImageFetchAnyPort
	origAddr := routedImageFetchAddrAllowed
	origRes := routedImageResolver
	routedImageFetchAllowHTTP = allowHTTP
	routedImageFetchAnyPort = anyPort
	if allowAddr != nil {
		routedImageFetchAddrAllowed = allowAddr
	}
	if ips != nil {
		routedImageResolver = stubImageResolver{ips: ips}
	}
	t.Cleanup(func() {
		routedImageFetchAllowHTTP = origHTTP
		routedImageFetchAnyPort = origPort
		routedImageFetchAddrAllowed = origAddr
		routedImageResolver = origRes
	})
}

func minimalPNGBytes() []byte {
	// Valid 1x1 PNG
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

	withRoutedImageTestSeams(t, true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	cache := make(map[string]string)
	body := makeImageReqBody(srv.URL+"/a.png", srv.URL+"/a.jpg", srv.URL+"/a.webp", srv.URL+"/a.gif", srv.URL+"/a.png")
	out, err := inlineRoutedRemoteImages(context.Background(), body, cache)
	if err != nil {
		t.Fatalf("inlineRoutedRemoteImages failed: %v", err)
	}
	if hits.Load() != 4 {
		t.Fatalf("expected 4 unique fetches (deduped repeat), got %d", hits.Load())
	}
	for _, expected := range []string{"data:image/png;base64,", "data:image/jpeg;base64,", "data:image/webp;base64,", "data:image/gif;base64,"} {
		if !bytes.Contains(out, []byte(expected)) {
			t.Fatalf("expected output to contain %s", expected)
		}
	}
	// Second call with same cache (e.g. clamped rebuild) must not re-fetch.
	if _, err := inlineRoutedRemoteImages(context.Background(), body, cache); err != nil {
		t.Fatalf("cached inline failed: %v", err)
	}
	if hits.Load() != 4 {
		t.Fatalf("expected cache reuse with 0 extra fetches, got %d", hits.Load())
	}
}

func TestRoutedImageFetch_RejectsNonImageMimeAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "image/png") // lie in header; magic bytes are HTML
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
		default:
			_, _ = w.Write(minimalPNGBytes())
		}
	}))
	defer srv.Close()

	withRoutedImageTestSeams(t, true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	for _, path := range []string{"/html", "/svg", "/pdf"} {
		_, err := inlineRoutedRemoteImages(context.Background(), makeImageReqBody(srv.URL+path), nil)
		if !errors.Is(err, errRoutedUnsupportedMedia) {
			t.Fatalf("%s: expected errRoutedUnsupportedMedia, got %v", path, err)
		}
	}
	for _, path := range []string{"/empty", "/missing", "/huge"} {
		_, err := inlineRoutedRemoteImages(context.Background(), makeImageReqBody(srv.URL+path), nil)
		var reqErr *routedClientRequestError
		if !errors.As(err, &reqErr) {
			t.Fatalf("%s: expected routedClientRequestError, got %v", path, err)
		}
	}
}

func TestRoutedImageFetch_EnforcesTotalDecodedBudgetAcrossDuplicates(t *testing.T) {
	chunk := append(minimalPNGBytes(), bytes.Repeat([]byte{0x01}, (4<<20)-len(minimalPNGBytes()))...) // exactly 4 MiB
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(chunk)
	}))
	defer srv.Close()

	withRoutedImageTestSeams(t, true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})

	// 9 occurrences x 4 MiB = 36 MiB > 32 MiB ceiling
	urls := make([]string, 9)
	for i := range urls {
		urls[i] = srv.URL + "/big.png"
	}
	_, err := inlineRoutedRemoteImages(context.Background(), makeImageReqBody(urls...), nil)
	var reqErr *routedClientRequestError
	if !errors.As(err, &reqErr) || !strings.Contains(reqErr.message, "total image_url data payload") {
		t.Fatalf("expected total size limit error, got %v", err)
	}
}

func TestRoutedImageFetch_SSRFAndRedirectHardening(t *testing.T) {
	// Default seams: deny http://, deny non-443, deny private/loopback/metadata IPs.
	for _, bad := range []string{
		"http://example.com/a.png",
		"https://127.0.0.1/a.png",
		"https://[::1]/a.png",
		"https://10.0.0.1/a.png",
		"https://169.254.169.254/a.png",
		"https://example.com:8443/a.png",
		"https://user:pass@example.com/a.png",
	} {
		_, err := inlineRoutedRemoteImages(context.Background(), makeImageReqBody(bad), nil)
		if !errors.Is(err, errRoutedUnsupportedMedia) {
			t.Fatalf("%s: expected errRoutedUnsupportedMedia, got %v", bad, err)
		}
	}

	// DNS returning private IP must fail closed with errRoutedUnsupportedMedia (no IP leak).
	withRoutedImageTestSeams(t, false, false, nil, []netip.Addr{netip.MustParseAddr("10.0.0.5")})
	_, err := inlineRoutedRemoteImages(context.Background(), makeImageReqBody("https://rebind.example.com/a.png"), nil)
	if !errors.Is(err, errRoutedUnsupportedMedia) {
		t.Fatalf("DNS rebind: expected errRoutedUnsupportedMedia, got %v", err)
	}

	// Redirect chain > 3 hops must fail closed.
	var redirSrv *httptest.Server
	redirSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirSrv.URL+"/loop", http.StatusFound)
	}))
	defer redirSrv.Close()
	withRoutedImageTestSeams(t, true, true, func(netip.Addr) bool { return true }, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
	_, err = inlineRoutedRemoteImages(context.Background(), makeImageReqBody(redirSrv.URL+"/loop"), nil)
	if !errors.Is(err, errRoutedUnsupportedMedia) {
		t.Fatalf("redirect loop: expected errRoutedUnsupportedMedia, got %v", err)
	}

	// Redirect from public HTTPS URL to private host must fail closed.
	req := httptest.NewRequest(http.MethodGet, "https://127.0.0.1/secret", nil)
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("Cookie", "sid=123")
	req.Header.Set("Referer", "https://origin.example/p")
	withRoutedImageTestSeams(t, false, false, nil, nil)
	if err := checkRoutedImageRedirect(req, []*http.Request{httptest.NewRequest(http.MethodGet, "https://cdn.example/a.png", nil)}); !errors.Is(err, errRoutedImageRedirectRefused) {
		t.Fatalf("private redirect: expected errRoutedImageRedirectRefused, got %v", err)
	}
}

func TestRoutedImageFetch_DiscoverySetsInlineRemoteImageURLs(t *testing.T) {
	src := config.RouterBackendDiscoverySourceConfig{OwnedBy: "malibu", BaseURL: "http://127.0.0.1:9999/v1"}
	vTrue := true
	vFalse := false
	discVis, _ := convertDiscoveredModelWithPresence(upstreamDiscoveredModel{
		ID:           "glm-5.3-flash",
		Capabilities: &upstreamDiscoveredCaps{Vision: &vTrue},
	}, src, config.RouterBackendDiscoveryConfig{})
	if !discVis.Vision || !discVis.InlineRemoteImageURLs || discVis.AllowRemoteImageURLs {
		t.Fatalf("expected Vision=true InlineRemoteImageURLs=true AllowRemoteImageURLs=false, got %+v", discVis)
	}
	discText, _ := convertDiscoveredModelWithPresence(upstreamDiscoveredModel{
		ID:           "text-only",
		Capabilities: &upstreamDiscoveredCaps{Vision: &vFalse},
	}, src, config.RouterBackendDiscoveryConfig{})
	if discText.Vision || discText.InlineRemoteImageURLs {
		t.Fatalf("expected Vision=false InlineRemoteImageURLs=false, got %+v", discText)
	}
}
