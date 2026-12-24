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
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	routedImageFetchMaxRedirects  = 3
	routedImageFetchPerURLTimeout = 10 * time.Second
	routedImageFetchTotalTimeout  = 15 * time.Second
	routedImageFetchMaxDialAddrs  = 4
)

var (
	errRoutedImageRedirectRefused = errors.New("remote image redirect refused")
	errRoutedImageDialRefused     = errors.New("remote image destination address refused")

	routedImageTransport = newRoutedImageTransport()

	// Test seams, set only by this package's tests.
	routedImageFetchAllowHTTP   = false
	routedImageFetchAnyPort     = false
	routedImageFetchAddrAllowed = func(a netip.Addr) bool { return !isForbiddenRoutedImageIP(a) }
	routedImageResolver         interface {
		LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	} = net.DefaultResolver
)

func newRoutedImageTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: routedImageFetchPerURLTimeout, KeepAlive: 15 * time.Second}
	tr := cloneTransportWithHeaderTimeout(routedImageFetchPerURLTimeout)
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialCheckedRoutedImage(ctx, dialer, network, addr)
	}
	return tr
}

func dialCheckedRoutedImage(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, routedImageFetchPerURLTimeout)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := routedImageResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errRoutedImageDialRefused
	}
	for _, ip := range ips {
		if !routedImageFetchAddrAllowed(ip) {
			return nil, errRoutedImageDialRefused
		}
	}
	if len(ips) > routedImageFetchMaxDialAddrs {
		ips = ips[:routedImageFetchMaxDialAddrs]
	}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func routedImageHTTPClient() *http.Client {
	return &http.Client{
		Transport:     routedImageTransport,
		CheckRedirect: checkRoutedImageRedirect,
	}
}

func validateRoutedImageFetchURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errRoutedUnsupportedMedia
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.User != nil || u.Hostname() == "" {
		return errRoutedUnsupportedMedia
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "http" && routedImageFetchAllowHTTP {
		// Allowed strictly in package unit tests using httptest.
	} else if scheme == "https" {
		if _, err := validateRoutedImageURL(trimmed, true, nil); err != nil {
			return errRoutedUnsupportedMedia
		}
	} else {
		return errRoutedUnsupportedMedia
	}
	if !routedImageFetchAnyPort {
		if p := u.Port(); p != "" && p != "443" {
			return errRoutedUnsupportedMedia
		}
	}
	return nil
}

func checkRoutedImageRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > routedImageFetchMaxRedirects {
		return errRoutedImageRedirectRefused
	}
	if req.URL == nil {
		return errRoutedImageRedirectRefused
	}
	if err := validateRoutedImageFetchURL(req.URL.String()); err != nil {
		return errRoutedImageRedirectRefused
	}
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	req.Header.Del("Referer")
	return nil
}

func detectAllowedImageMIME(data []byte) (string, bool) {
	mime := strings.ToLower(strings.TrimSpace(http.DetectContentType(data)))
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return mime, true
	default:
		return "", false
	}
}

func fetchAndInlineImageURL(ctx context.Context, client *http.Client, rawURL string) (string, int64, error) {
	if err := validateRoutedImageFetchURL(rawURL); err != nil {
		return "", 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, routedImageFetchPerURLTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, errRoutedUnsupportedMedia
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/webp, image/gif")
	req.Header.Set("User-Agent", "malibu-gateway-image-fetch/1.0")
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errRoutedImageDialRefused) || errors.Is(err, errRoutedImageRedirectRefused) {
			return "", 0, errRoutedUnsupportedMedia
		}
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "failed to fetch remote image URL"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "failed to fetch remote image URL"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, routedMaxDataImageDecodedBytes+1))
	if err != nil {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "failed to fetch remote image URL"}
	}
	if len(data) == 0 {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "remote image response was empty"}
	}
	if int64(len(data)) > routedMaxDataImageDecodedBytes {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "remote image exceeds size limit"}
	}
	mime, ok := detectAllowedImageMIME(data)
	if !ok {
		return "", 0, errRoutedUnsupportedMedia
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), int64(len(data)), nil
}

func isRemoteImageFetchCandidate(rawURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	return lower != "" && !strings.HasPrefix(lower, "data:")
}

func decodedDataImageURISize(rawURL string) int64 {
	trimmed := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return 0
	}
	_, payload, ok := strings.Cut(trimmed, ",")
	if !ok || len(payload) == 0 {
		return 0
	}
	n := int64(base64.StdEncoding.DecodedLen(len(payload)))
	if strings.HasSuffix(payload, "==") {
		n -= 2
	} else if strings.HasSuffix(payload, "=") {
		n--
	}
	if n < 0 {
		return 0
	}
	return n
}

func inlineRoutedRemoteImages(ctx context.Context, rawBody []byte, urlCache map[string]string) ([]byte, error) {
	if !bytes.Contains(bytes.ToLower(rawBody), []byte("image_url")) {
		return rawBody, nil
	}
	var root map[string]any
	if err := json.Unmarshal(rawBody, &root); err != nil {
		return nil, err
	}
	msgs, ok := root["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return rawBody, nil
	}

	var totalDecodedBytes int64
	hasRemote := false
	for _, m := range msgs {
		msgMap, ok := m.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := msgMap["content"].([]any)
		if !ok {
			continue
		}
		for _, p := range parts {
			partMap, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if partMap["type"] != "image_url" {
				continue
			}
			imgObj, ok := partMap["image_url"].(map[string]any)
			if !ok {
				continue
			}
			u, ok := imgObj["url"].(string)
			if !ok {
				continue
			}
			if isRemoteImageFetchCandidate(u) {
				hasRemote = true
			} else {
				totalDecodedBytes += decodedDataImageURISize(u)
			}
		}
	}
	if !hasRemote {
		return rawBody, nil
	}

	if urlCache == nil {
		urlCache = make(map[string]string)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, routedImageFetchTotalTimeout)
	defer cancel()
	client := routedImageHTTPClient()
	changed := false

	for _, m := range msgs {
		msgMap, ok := m.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := msgMap["content"].([]any)
		if !ok {
			continue
		}
		for _, p := range parts {
			partMap, ok := p.(map[string]any)
			if !ok || partMap["type"] != "image_url" {
				continue
			}
			imgObj, ok := partMap["image_url"].(map[string]any)
			if !ok {
				continue
			}
			rawURL, ok := imgObj["url"].(string)
			if !ok || !isRemoteImageFetchCandidate(rawURL) {
				continue
			}
			rawURL = strings.TrimSpace(rawURL)
			var dataURI string
			var decodedLen int64
			if cached, found := urlCache[rawURL]; found {
				dataURI = cached
				decodedLen = decodedDataImageURISize(cached)
			} else {
				var err error
				dataURI, decodedLen, err = fetchAndInlineImageURL(fetchCtx, client, rawURL)
				if err != nil {
					return nil, err
				}
				urlCache[rawURL] = dataURI
			}
			totalDecodedBytes += decodedLen
			if totalDecodedBytes > routedMaxTotalDataImageBytes {
				return nil, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
			}
			imgObj["url"] = dataURI
			changed = true
		}
	}
	if !changed {
		return rawBody, nil
	}
	return json.Marshal(root)
}
