package ehbp

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	// maxDstackKeyResponseBytes caps the JSON body read from the dstack agent.
	maxDstackKeyResponseBytes = 64 << 10
	// DstackEd25519SeedBytes is the length of a derived Ed25519 seed.
	DstackEd25519SeedBytes = 32
	// DstackKeyAPIVersion identifies the pinned KDF/API family used by GetKey.
	DstackKeyAPIVersion = "v0"
)

// DstackKeyResponse holds the response from dstack GetKey.
type DstackKeyResponse struct {
	Key            string   `json:"key"`
	PublicKey      string   `json:"public_key,omitempty"`
	SignatureChain []string `json:"signature_chain,omitempty"`
}

// DstackSocketKeyProvider derives deterministic app-bound keys from a local
// dstack Unix socket (same transport pattern as DstackSocketQuoteProvider).
type DstackSocketKeyProvider struct {
	SocketPath string
	Timeout    time.Duration
}

// GetKey requests a deterministic key for path/purpose/algorithm from the
// dstack guest agent using a single pinned API/KDF family (v0: /GetKey,
// /v0/GetKey, /prpc/Dstack.GetKey). It never mixes /v1/GetKey (different KDF)
// with v0 endpoints, and falls back to alternate v0 paths ONLY on HTTP 404.
//
// The returned slice contains the raw key bytes (for algorithm="ed25519",
// exactly 32 non-zero bytes). Callers must zero and never log the bytes.
func (p *DstackSocketKeyProvider) GetKey(ctx context.Context, path, purpose, algorithm string) ([]byte, error) {
	if p == nil || strings.TrimSpace(p.SocketPath) == "" {
		return nil, Errorf(InvalidInput, "dstack socket path is required")
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, Errorf(InvalidInput, "dstack key path is required")
	}
	algorithm = strings.TrimSpace(algorithm)
	if algorithm == "" {
		algorithm = "ed25519"
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dialCtx, "unix", p.SocketPath)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		// Never follow redirects off the Unix socket.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	reqBody := map[string]string{
		"path":      path,
		"algorithm": algorithm,
	}
	if strings.TrimSpace(purpose) != "" {
		reqBody["purpose"] = strings.TrimSpace(purpose)
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	// Pinned to v0 API/KDF family across all replicas (never mix v1 and v0).
	endpoints := []string{
		"http://dstack/GetKey",
		"http://dstack/v0/GetKey",
		"http://dstack/prpc/Dstack.GetKey",
	}
	var lastErr error
	for _, ep := range endpoints {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewReader(payload))
		if reqErr != nil {
			return nil, fmt.Errorf("dstack get_key build request: %w", reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := client.Do(req)
		if doErr != nil {
			return nil, fmt.Errorf("dstack get_key request failed on %s: %w", ep, doErr)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxDstackKeyResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			clear(body)
			return nil, fmt.Errorf("dstack get_key read failed on %s: %w", ep, readErr)
		}
		if len(body) > maxDstackKeyResponseBytes {
			clear(body)
			return nil, fmt.Errorf("dstack get_key response exceeds %d bytes", maxDstackKeyResponseBytes)
		}
		if resp.StatusCode == http.StatusNotFound {
			clear(body)
			lastErr = fmt.Errorf("%s returned 404", ep)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			clear(body)
			return nil, fmt.Errorf("dstack get_key %s returned HTTP %d", ep, resp.StatusCode)
		}
		var out DstackKeyResponse
		unmarshalErr := json.Unmarshal(body, &out)
		clear(body)
		if unmarshalErr != nil {
			return nil, fmt.Errorf("decode dstack get_key response: %w", unmarshalErr)
		}
		rawHex := strings.TrimPrefix(strings.TrimSpace(out.Key), "0x")
		if rawHex == "" {
			return nil, fmt.Errorf("dstack get_key response missing key field")
		}
		keyBytes, decErr := hex.DecodeString(rawHex)
		if decErr != nil {
			return nil, fmt.Errorf("decode dstack get_key hex: %w", decErr)
		}
		if strings.EqualFold(algorithm, "ed25519") && len(keyBytes) != DstackEd25519SeedBytes {
			clear(keyBytes)
			return nil, fmt.Errorf("dstack get_key returned %d bytes for ed25519, want %d", len(keyBytes), DstackEd25519SeedBytes)
		}
		if isAllZero(keyBytes) {
			clear(keyBytes)
			return nil, fmt.Errorf("dstack get_key returned all-zero key")
		}
		return keyBytes, nil
	}
	return nil, fmt.Errorf("dstack get_key request failed: %w", lastErr)
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}
