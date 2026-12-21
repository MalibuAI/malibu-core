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
// dstack guest agent. It prefers /v1/GetKey (dstack 0.6) and falls back to
// /GetKey and /prpc/Dstack.GetKey only on 404.
//
// The returned slice contains the raw key bytes (for algorithm="ed25519",
// exactly 32 non-zero bytes). Callers must never log the returned bytes.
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

	endpoints := []string{
		"http://dstack/v1/GetKey",
		"http://dstack/GetKey",
		"http://dstack/prpc/Dstack.GetKey",
	}
	var firstErr, lastErr error
	fail := func(err error) {
		lastErr = err
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, ep := range endpoints {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewReader(payload))
		if reqErr != nil {
			fail(reqErr)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := client.Do(req)
		if doErr != nil {
			fail(doErr)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxDstackKeyResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			fail(readErr)
			continue
		}
		if len(body) > maxDstackKeyResponseBytes {
			return nil, fmt.Errorf("dstack get_key response exceeds %d bytes", maxDstackKeyResponseBytes)
		}
		if resp.StatusCode == http.StatusNotFound {
			lastErr = fmt.Errorf("%s returned 404", ep)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			fail(fmt.Errorf("%s returned HTTP %d", ep, resp.StatusCode))
			continue
		}
		var out DstackKeyResponse
		if unmarshalErr := json.Unmarshal(body, &out); unmarshalErr != nil {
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
		if algorithm == "ed25519" && len(keyBytes) != DstackEd25519SeedBytes {
			return nil, fmt.Errorf("dstack get_key returned %d bytes for ed25519, want %d", len(keyBytes), DstackEd25519SeedBytes)
		}
		if isAllZero(keyBytes) {
			return nil, fmt.Errorf("dstack get_key returned all-zero key")
		}
		return keyBytes, nil
	}
	if firstErr != nil {
		return nil, fmt.Errorf("dstack get_key request failed: %w", firstErr)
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
