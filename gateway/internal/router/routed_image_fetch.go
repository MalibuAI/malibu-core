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
	routedImageFetchMaxRedirects    = 3
	routedImageFetchPerURLTimeout   = 10 * time.Second
	routedImageFetchTotalTimeout    = 15 * time.Second
	routedImageFetchMaxDialAddrs    = 4
	routedMaxRemoteImagesPerRequest = 16
	routedImageFetchConcurrency     = 16
	routedImageMaxRespHeaderBytes   = 64 << 10
)

var (
	errRoutedImageRedirectRefused = errors.New("remote image redirect refused")
	errRoutedImageDialRefused     = errors.New("remote image destination address refused")

	routedImageTransport = newRoutedImageTransport()
	routedImageFetchSem  = make(chan struct{}, routedImageFetchConcurrency)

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
	tr.DisableCompression = true
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 4
	tr.IdleConnTimeout = 15 * time.Second
	tr.TLSHandshakeTimeout = 5 * time.Second
	tr.MaxResponseHeaderBytes = routedImageMaxRespHeaderBytes
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialCheckedPublicAddr(ctx, dialer, routedImageFetchPerURLTimeout, routedImageFetchMaxDialAddrs, routedImageResolver, routedImageFetchAddrAllowed, errRoutedImageDialRefused, network, addr)
	}
	return tr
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

func fetchAndInlineImageURL(parentCtx context.Context, client *http.Client, rawURL string, maxBytes int64) (string, int64, error) {
	if err := validateRoutedImageFetchURL(rawURL); err != nil {
		return "", 0, err
	}
	if maxBytes <= 0 {
		return "", 0, &routedClientRequestError{code: "invalid_request", message: "total image_url data payload exceeds request size limit"}
	}
	if maxBytes > routedMaxDataImageDecodedBytes {
		maxBytes = routedMaxDataImageDecodedBytes
	}
	select {
	case routedImageFetchSem <- struct{}{}:
		defer func() { <-routedImageFetchSem }()
	case <-parentCtx.Done():
		return "", 0, parentCtx.Err()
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

func decodedDataImageURISize(rawURL string) (int64, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return 0, true
	}
	_, payload, ok := strings.Cut(trimmed, ",")
	if !ok || len(payload) == 0 {
		return 0, false
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(decoded) == 0 {
		return 0, false
	}
	return int64(len(decoded)), true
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
			} else {
				sz, valid := decodedDataImageURISize(u)
				if !valid {
					return nil, errRoutedUnsupportedMedia
				}
				totalDecodedBytes += sz
			}
		}
	}
	if !hasRemote {
		return rawBody, nil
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

// inlineRoutedRemoteImages fetches, verifies, and base64-inlines all remote
// image URLs in rawBody once per request, returning the updated body and a
// read-only cache for secondary/hedged/seller rebuilds.
func inlineRoutedRemoteImages(ctx context.Context, rawBody []byte) ([]byte, map[string]string, error) {
	urlCache := make(map[string]string)
	sizeCache := make(map[string]int64)
	fetchCtx, cancel := context.WithTimeout(ctx, routedImageFetchTotalTimeout)
	defer cancel()
	client := routedImageHTTPClient()

	out, err := transformRoutedRemoteImages(rawBody, func(rawURL string, remaining int64) (string, int64, error) {
		if cached, found := urlCache[rawURL]; found {
			return cached, sizeCache[rawURL], nil
		}
		if len(urlCache) >= routedMaxRemoteImagesPerRequest {
			return "", 0, &routedClientRequestError{code: "invalid_request", message: "too many unique remote image URLs in request"}
		}
		dataURI, decodedLen, err := fetchAndInlineImageURL(fetchCtx, client, rawURL, remaining)
		if err != nil {
			if ctx.Err() != nil {
				return "", 0, ctx.Err()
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
	if len(urlCache) == 0 {
		return out, nil, nil
	}
	return out, urlCache, nil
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
