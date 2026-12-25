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
	"sync"
	"time"
)

const (
	routedImageFetchMaxRedirects          = 3
	routedImageFetchPerURLTimeout         = 10 * time.Second
	routedImageFetchTotalTimeout          = 15 * time.Second
	routedImageFetchMaxDialAddrs          = 4
	routedMaxRemoteImagesPerRequest       = 16
	routedImageFetchConcurrency           = 16
	routedImageFetchPerAccountConcurrency = 2
	routedImageFetchSemWaitTimeout        = 2 * time.Second
	routedImageMaxRespHeaderBytes         = 64 << 10
	routedMaxInlinedUpstreamBodyBytes     = 48 << 20
)

type routedImageFetcher struct {
	allowHTTP   bool
	anyPort     bool
	addrAllowed func(netip.Addr) bool
	resolver    interface {
		LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	}
	transport  *http.Transport
	stateOnce  sync.Once
	fetchSem   chan struct{}
	acctMu     sync.Mutex
	acctActive map[string]int
}

func (f *routedImageFetcher) initState() {
	f.stateOnce.Do(func() {
		if f.fetchSem == nil {
			f.fetchSem = make(chan struct{}, routedImageFetchConcurrency)
		}
		if f.acctActive == nil {
			f.acctActive = make(map[string]int)
		}
	})
}

func newDefaultRoutedImageFetcher() *routedImageFetcher {
	f := &routedImageFetcher{
		allowHTTP:   false,
		anyPort:     false,
		addrAllowed: func(a netip.Addr) bool { return !isForbiddenRoutedImageIP(a) },
		resolver:    net.DefaultResolver,
		fetchSem:    make(chan struct{}, routedImageFetchConcurrency),
		acctActive:  make(map[string]int),
	}
	f.transport = f.newTransport()
	return f
}

var (
	errRoutedImageRedirectRefused        = errors.New("remote image redirect refused")
	errRoutedImageDialRefused            = errors.New("remote image destination address refused")
	errRoutedImageFetchTooManyConcurrent = errors.New("too many concurrent remote image fetches for account")
	errRoutedImageFetchBusy              = errors.New("remote image fetcher is temporarily busy")

	defaultRoutedImageFetcher = newDefaultRoutedImageFetcher()
)

func (f *routedImageFetcher) acquireAccountSlot(accountID string) (func(), bool) {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return func() {}, true
	}
	f.initState()
	f.acctMu.Lock()
	if f.acctActive[id] >= routedImageFetchPerAccountConcurrency {
		f.acctMu.Unlock()
		return nil, false
	}
	f.acctActive[id]++
	f.acctMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			f.acctMu.Lock()
			if cur := f.acctActive[id] - 1; cur <= 0 {
				delete(f.acctActive, id)
			} else {
				f.acctActive[id] = cur
			}
			f.acctMu.Unlock()
		})
	}, true
}

func (f *routedImageFetcher) dialCheckedAddr(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, routedImageFetchPerURLTimeout)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	resolver := f.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addrAllowed := f.addrAllowed
	if addrAllowed == nil {
		addrAllowed = func(a netip.Addr) bool { return !isForbiddenRoutedImageIP(a) }
	}
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errRoutedImageDialRefused
	}
	for _, ip := range ips {
		if !addrAllowed(ip) {
			return nil, errRoutedImageDialRefused
		}
	}
	if len(ips) > routedImageFetchMaxDialAddrs {
		ips = ips[:routedImageFetchMaxDialAddrs]
	}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.WithZone("").Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (f *routedImageFetcher) newTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: routedImageFetchPerURLTimeout, KeepAlive: 15 * time.Second}
	tr := cloneTransportWithHeaderTimeout(routedImageFetchPerURLTimeout)
	tr.Proxy = nil
	tr.DisableCompression = true
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 4
	tr.IdleConnTimeout = 15 * time.Second
	tr.TLSHandshakeTimeout = 5 * time.Second
	tr.MaxResponseHeaderBytes = routedImageMaxRespHeaderBytes
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return f.dialCheckedAddr(ctx, dialer, network, addr)
	}
	return tr
}

func (f *routedImageFetcher) httpClient() *http.Client {
	tr := f.transport
	if tr == nil {
		tr = f.newTransport()
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: f.checkRedirect,
	}
}

func (f *routedImageFetcher) validateURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errRoutedUnsupportedMedia
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.User != nil || u.Hostname() == "" {
		return errRoutedUnsupportedMedia
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "http" && f.allowHTTP {
		// Allowed strictly by test-constructed routedImageFetcher instances.
	} else if scheme == "https" {
		if _, err := validateRoutedImageURL(trimmed, true, nil); err != nil {
			return errRoutedUnsupportedMedia
		}
	} else {
		return errRoutedUnsupportedMedia
	}
	if !f.anyPort {
		if p := u.Port(); p != "" && p != "443" {
			return errRoutedUnsupportedMedia
		}
	}
	return nil
}

func (f *routedImageFetcher) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > routedImageFetchMaxRedirects {
		return errRoutedImageRedirectRefused
	}
	if req.URL == nil {
		return errRoutedImageRedirectRefused
	}
	if err := f.validateURL(req.URL.String()); err != nil {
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

func (f *routedImageFetcher) fetchAndInline(parentCtx context.Context, client *http.Client, rawURL string, maxBytes int64) (string, int64, error) {
	if err := f.validateURL(rawURL); err != nil {
		return "", 0, err
	}
	if maxBytes <= 0 {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
	}
	if maxBytes > routedMaxDataImageDecodedBytes {
		maxBytes = routedMaxDataImageDecodedBytes
	}
	f.initState()
	waitTimer := time.NewTimer(routedImageFetchSemWaitTimeout)
	defer waitTimer.Stop()
	select {
	case f.fetchSem <- struct{}{}:
		defer func() { <-f.fetchSem }()
	case <-parentCtx.Done():
		return "", 0, parentCtx.Err()
	case <-waitTimer.C:
		return "", 0, errRoutedImageFetchBusy
	}

	reqCtx, cancel := context.WithTimeout(parentCtx, routedImageFetchPerURLTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, errRoutedUnsupportedMedia
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/webp, image/gif")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "malibu-gateway-image-fetch/1.0")
	resp, err := client.Do(req)
	if err != nil {
		if parentCtx.Err() != nil {
			return "", 0, parentCtx.Err()
		}
		if errors.Is(err, errRoutedImageRedirectRefused) {
			return "", 0, errRoutedUnsupportedMedia
		}
		// Return the same generic error for DNS dial refusals and transport
		// errors so attackers cannot probe private-IP DNS resolution.
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "failed to fetch remote image URL"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "failed to fetch remote image URL"}
	}
	if resp.ContentLength > maxBytes {
		if resp.ContentLength > routedMaxDataImageDecodedBytes || maxBytes == routedMaxDataImageDecodedBytes {
			return "", 0, &routedClientRequestError{code: "invalid_request", message: "remote image exceeds size limit"}
		}
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		if parentCtx.Err() != nil {
			return "", 0, parentCtx.Err()
		}
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "failed to fetch remote image URL"}
	}
	if len(data) == 0 {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "remote image response was empty"}
	}
	if int64(len(data)) > maxBytes {
		if int64(len(data)) > routedMaxDataImageDecodedBytes || maxBytes == routedMaxDataImageDecodedBytes {
			return "", 0, &routedClientRequestError{code: "invalid_request", message: "remote image exceeds size limit"}
		}
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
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

// decodedStdBase64Len validates standard base64 (matching base64.StdEncoding.DecodeString,
// which ignores \r and \n) and returns its exact decoded byte length without allocating.
func decodedStdBase64Len(s string) (int64, bool) {
	var validLen int64
	pad := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' || c == '\n' {
			continue
		}
		if pad > 0 {
			if c != '=' || pad >= 2 {
				return 0, false
			}
			pad++
			validLen++
			continue
		}
		if c == '=' {
			pad = 1
			validLen++
			continue
		}
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' {
			validLen++
			continue
		}
		return 0, false
	}
	if validLen == 0 || validLen%4 != 0 || pad > 2 {
		return 0, false
	}
	decoded := (validLen/4)*3 - int64(pad)
	if decoded <= 0 {
		return 0, false
	}
	return decoded, true
}

func decodedDataImageURISize(rawURL string) (int64, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return 0, true
	}
	_, payload, ok := strings.Cut(trimmed, ",")
	if !ok || len(payload) == 0 {
		return 0, false
	}
	return decodedStdBase64Len(payload)
}

func transformRoutedRemoteImages(
	rawBody []byte,
	fn func(rawURL string, remaining int64) (dataURI string, decodedLen int64, err error),
) ([]byte, error) {
	if !bytes.Contains(rawBody, []byte(`"image_url"`)) {
		return rawBody, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &root); err != nil {
		return nil, err
	}
	msgsRaw, ok := root["messages"]
	if !ok || len(bytes.TrimSpace(msgsRaw)) == 0 {
		return rawBody, nil
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(msgsRaw, &msgs); err != nil || len(msgs) == 0 {
		return rawBody, nil
	}

	var totalDecodedBytes int64
	hasRemote := false
	var dataURIs []string
	parsedParts := make([][]map[string]json.RawMessage, len(msgs))
	for mi, m := range msgs {
		contentRaw, hasContent := m["content"]
		if !hasContent {
			continue
		}
		trimmed := bytes.TrimSpace(contentRaw)
		if len(trimmed) == 0 || trimmed[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			continue
		}
		parsedParts[mi] = parts
		for _, p := range parts {
			var pType string
			if typeRaw, ok := p["type"]; !ok || json.Unmarshal(typeRaw, &pType) != nil || pType != "image_url" {
				continue
			}
			imgRaw, ok := p["image_url"]
			if !ok {
				continue
			}
			var imgObj map[string]json.RawMessage
			if err := json.Unmarshal(imgRaw, &imgObj); err != nil {
				continue
			}
			var u string
			if urlRaw, ok := imgObj["url"]; !ok || json.Unmarshal(urlRaw, &u) != nil {
				continue
			}
			if isRemoteImageFetchCandidate(u) {
				hasRemote = true
			} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(u)), "data:") {
				dataURIs = append(dataURIs, u)
			}
		}
	}
	if !hasRemote {
		return rawBody, nil
	}
	for _, u := range dataURIs {
		sz, valid := decodedDataImageURISize(u)
		if !valid {
			return nil, errRoutedUnsupportedMedia
		}
		totalDecodedBytes += sz
	}

	changed := false
	for mi, parts := range parsedParts {
		if parts == nil {
			continue
		}
		msgChanged := false
		for _, p := range parts {
			var pType string
			if typeRaw, ok := p["type"]; !ok || json.Unmarshal(typeRaw, &pType) != nil || pType != "image_url" {
				continue
			}
			imgRaw, ok := p["image_url"]
			if !ok {
				continue
			}
			var imgObj map[string]json.RawMessage
			if err := json.Unmarshal(imgRaw, &imgObj); err != nil {
				continue
			}
			var rawURL string
			if urlRaw, ok := imgObj["url"]; !ok || json.Unmarshal(urlRaw, &rawURL) != nil || !isRemoteImageFetchCandidate(rawURL) {
				continue
			}
			rawURL = strings.TrimSpace(rawURL)
			remaining := routedMaxTotalDataImageBytes - totalDecodedBytes
			if remaining <= 0 {
				return nil, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
			}
			dataURI, decodedLen, err := fn(rawURL, remaining)
			if err != nil {
				return nil, err
			}
			if totalDecodedBytes+decodedLen > routedMaxTotalDataImageBytes {
				return nil, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
			}
			totalDecodedBytes += decodedLen
			encodedURL, err := json.Marshal(dataURI)
			if err != nil {
				return nil, err
			}
			imgObj["url"] = encodedURL
			updatedImg, err := json.Marshal(imgObj)
			if err != nil {
				return nil, err
			}
			p["image_url"] = updatedImg
			msgChanged = true
			changed = true
		}
		if msgChanged {
			updatedContent, err := json.Marshal(parts)
			if err != nil {
				return nil, err
			}
			msgs[mi]["content"] = updatedContent
		}
	}
	if !changed {
		return rawBody, nil
	}
	updatedMsgs, err := json.Marshal(msgs)
	if err != nil {
		return nil, err
	}
	root["messages"] = updatedMsgs
	return json.Marshal(root)
}

// inline fetches, verifies, and base64-inlines all remote image URLs in
// rawBody once per request, returning the updated body and a read-only cache
// for secondary/hedged/seller rebuilds.
func (f *routedImageFetcher) inline(ctx context.Context, accountID string, rawBody []byte) ([]byte, map[string]string, error) {
	urlCache := make(map[string]string)
	sizeCache := make(map[string]int64)
	fetchCtx, cancel := context.WithTimeout(ctx, routedImageFetchTotalTimeout)
	defer cancel()
	client := f.httpClient()
	var releaseAcct func()
	defer func() {
		if releaseAcct != nil {
			releaseAcct()
		}
	}()

	out, err := transformRoutedRemoteImages(rawBody, func(rawURL string, remaining int64) (string, int64, error) {
		if cached, found := urlCache[rawURL]; found {
			return cached, sizeCache[rawURL], nil
		}
		if len(urlCache) >= routedMaxRemoteImagesPerRequest {
			return "", 0, &routedClientRequestError{code: "invalid_request", message: "too many unique remote image URLs in request"}
		}
		if releaseAcct == nil {
			rel, ok := f.acquireAccountSlot(accountID)
			if !ok {
				return "", 0, errRoutedImageFetchTooManyConcurrent
			}
			releaseAcct = rel
		}
		dataURI, decodedLen, err := f.fetchAndInline(fetchCtx, client, rawURL, remaining)
		if err != nil {
			if ctx.Err() != nil {
				return "", 0, ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return "", 0, &routedClientRequestError{code: "invalid_request", message: "remote image fetch timed out"}
			}
			return "", 0, err
		}
		if decodedLen > remaining {
			return "", 0, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
		}
		urlCache[rawURL] = dataURI
		sizeCache[rawURL] = decodedLen
		return dataURI, decodedLen, nil
	})
	if err != nil {
		return nil, nil, err
	}
	if int64(len(out)) > routedMaxInlinedUpstreamBodyBytes {
		return nil, nil, &routedClientRequestError{code: "invalid_request", message: "inlined request body exceeds maximum size"}
	}
	if len(urlCache) == 0 {
		return out, nil, nil
	}
	return out, urlCache, nil
}

// inlineRoutedRemoteImages uses the immutable production fetcher.
func inlineRoutedRemoteImages(ctx context.Context, accountID string, rawBody []byte) ([]byte, map[string]string, error) {
	return defaultRoutedImageFetcher.inline(ctx, accountID, rawBody)
}

// assertNoRawRemoteImageURLs fails closed if any non-data image_url remains
// in rawBody before dispatch on models where AllowRemoteImageURLs is false.
func assertNoRawRemoteImageURLs(rawBody []byte) error {
	if !bytes.Contains(rawBody, []byte(`"image_url"`)) {
		return nil
	}
	_, err := transformRoutedRemoteImages(rawBody, func(_ string, _ int64) (string, int64, error) {
		return "", 0, errRoutedUnsupportedMedia
	})
	return err
}

// applyCachedRoutedRemoteImages applies a previously populated read-only cache
// without performing any network I/O, failing closed if any remote URL is absent.
func applyCachedRoutedRemoteImages(rawBody []byte, urlCache map[string]string) ([]byte, error) {
	return transformRoutedRemoteImages(rawBody, func(rawURL string, _ int64) (string, int64, error) {
		cached, found := urlCache[rawURL]
		if !found {
			return "", 0, errRoutedUnsupportedMedia
		}
		sz, valid := decodedDataImageURISize(cached)
		if !valid {
			return "", 0, errRoutedUnsupportedMedia
		}
		return cached, sz, nil
	})
}
