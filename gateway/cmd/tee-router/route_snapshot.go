package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	teeRouteSnapshotSchemaV1 = "macprovider.tee-router-snapshot.v1"
	maxTEESnapshotBytes      = 1 << 20
	maxTEESnapshotSigBytes   = 16 << 10
)

type teeRouteSnapshotDoc struct {
	SchemaVersion  string            `json:"schema_version"`
	Version        int64             `json:"version"`
	GeneratedAt    string            `json:"generated_at"`
	ExpiresAt      string            `json:"expires_at,omitempty"`
	UpstreamURL    string            `json:"upstream_url,omitempty"`
	ModelUpstreams map[string]string `json:"model_upstreams,omitempty"`
	AllowedModels  []string          `json:"allowed_models,omitempty"`
}

type teeRouteSnapshotSidecar struct {
	KeyID           string `json:"key_id"`
	SignatureBase64 string `json:"signature_base64"`
}

type teeRouteState struct {
	upstreamBase   *url.URL
	modelUpstreams map[string]*url.URL
	allowedModels  map[string]struct{}
	version        int64
	sha256         string
	reloadedAt     time.Time
}

func parseTEEKeyringJSON(raw string) (map[string]ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil, fmt.Errorf("parse route-snapshot-public-keys JSON: %w", err)
	}
	out := make(map[string]ed25519.PublicKey, len(m))
	for k, v := range m {
		if k == "" || strings.TrimSpace(k) != k {
			return nil, fmt.Errorf("invalid snapshot key_id %q", k)
		}
		dec, err := base64.StdEncoding.Strict().DecodeString(v)
		if err != nil || len(dec) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(dec) != v {
			return nil, fmt.Errorf("invalid base64 ed25519 public key for %q", k)
		}
		out[k] = ed25519.PublicKey(dec)
	}
	return out, nil
}

func parseValidatedTEEUpstreamURL(raw string, allowInsecure bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream url %q", raw)
	}
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(trimmed, "?#") {
		return nil, fmt.Errorf("upstream url %q must not contain userinfo, query, or fragment", raw)
	}
	if u.Scheme == "http" && !allowInsecure && !isLoopbackHost(u.Host) {
		return nil, fmt.Errorf("non-loopback http upstream %q requires --allow-insecure-upstream", raw)
	}
	return u, nil
}

func validateTEERouteSnapshot(
	raw, sigRaw []byte,
	keyring map[string]ed25519.PublicKey,
	fallbackBase *url.URL,
	hasUpstreamKey bool,
	allowInsecure bool,
	now time.Time,
) (*teeRouteState, error) {
	if len(keyring) == 0 {
		return nil, errors.New("tee-router snapshot keyring is empty")
	}
	if len(raw) == 0 || len(raw) > maxTEESnapshotBytes || !utf8.Valid(raw) {
		return nil, fmt.Errorf("tee-router snapshot must be non-empty UTF-8 <= %d bytes", maxTEESnapshotBytes)
	}
	if len(sigRaw) == 0 || len(sigRaw) > maxTEESnapshotSigBytes || !utf8.Valid(sigRaw) {
		return nil, fmt.Errorf("tee-router snapshot sig must be non-empty UTF-8 <= %d bytes", maxTEESnapshotSigBytes)
	}
	var sidecar teeRouteSnapshotSidecar
	decSig := json.NewDecoder(bytes.NewReader(sigRaw))
	decSig.DisallowUnknownFields()
	if err := decSig.Decode(&sidecar); err != nil {
		return nil, fmt.Errorf("decode snapshot sig: %w", err)
	}
	if err := decSig.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("snapshot sig must contain a single JSON object")
	}
	pub, ok := keyring[strings.TrimSpace(sidecar.KeyID)]
	if !ok {
		return nil, fmt.Errorf("unknown snapshot key_id %q", sidecar.KeyID)
	}
	sigBytes, err := base64.StdEncoding.Strict().DecodeString(sidecar.SignatureBase64)
	if err != nil || len(sigBytes) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(sigBytes) != sidecar.SignatureBase64 {
		return nil, errors.New("invalid snapshot signature_base64")
	}
	if !ed25519.Verify(pub, raw, sigBytes) {
		return nil, errors.New("snapshot signature verification failed")
	}

	var doc teeRouteSnapshotDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("snapshot must contain a single JSON object")
	}
	if doc.SchemaVersion != teeRouteSnapshotSchemaV1 {
		return nil, fmt.Errorf("snapshot schema_version %q != %q", doc.SchemaVersion, teeRouteSnapshotSchemaV1)
	}
	if doc.Version <= 0 {
		return nil, errors.New("snapshot version must be > 0")
	}
	genAt, err := time.Parse(time.RFC3339, strings.TrimSpace(doc.GeneratedAt))
	if err != nil {
		return nil, fmt.Errorf("snapshot generated_at must be RFC3339: %w", err)
	}
	if expRaw := strings.TrimSpace(doc.ExpiresAt); expRaw != "" {
		expAt, err := time.Parse(time.RFC3339, expRaw)
		if err != nil {
			return nil, fmt.Errorf("snapshot expires_at must be RFC3339: %w", err)
		}
		if !expAt.UTC().After(genAt.UTC()) {
			return nil, fmt.Errorf("snapshot expires_at %s must be after generated_at %s", expAt.UTC().Format(time.RFC3339), genAt.UTC().Format(time.RFC3339))
		}
		if now.UTC().After(expAt.UTC()) {
			return nil, fmt.Errorf("snapshot expired at %s", expAt.UTC().Format(time.RFC3339))
		}
	}

	baseURL := fallbackBase
	if strings.TrimSpace(doc.UpstreamURL) != "" {
		parsed, err := parseValidatedTEEUpstreamURL(doc.UpstreamURL, allowInsecure)
		if err != nil {
			return nil, err
		}
		if hasUpstreamKey && fallbackBase != nil && !strings.EqualFold(parsed.Host, fallbackBase.Host) {
			return nil, fmt.Errorf("snapshot upstream_url host %q differs from configured upstream host %q while upstream-api-key is set", parsed.Host, fallbackBase.Host)
		}
		baseURL = parsed
	}
	modelUpstreams := make(map[string]*url.URL, len(doc.ModelUpstreams))
	for model, rawURL := range doc.ModelUpstreams {
		key := strings.ToLower(strings.TrimSpace(model))
		if key == "" {
			return nil, errors.New("snapshot model_upstreams contains empty model key")
		}
		parsed, err := parseValidatedTEEUpstreamURL(rawURL, allowInsecure)
		if err != nil {
			return nil, fmt.Errorf("model_upstreams[%q]: %w", model, err)
		}
		if hasUpstreamKey && fallbackBase != nil && !strings.EqualFold(parsed.Host, fallbackBase.Host) {
			return nil, fmt.Errorf("model_upstreams[%q] host %q differs from configured upstream host %q while upstream-api-key is set", model, parsed.Host, fallbackBase.Host)
		}
		modelUpstreams[key] = parsed
	}
	var allowed map[string]struct{}
	if len(doc.AllowedModels) > 0 {
		allowed = make(map[string]struct{}, len(doc.AllowedModels))
		for _, m := range doc.AllowedModels {
			k := strings.ToLower(strings.TrimSpace(m))
			if k == "" {
				return nil, errors.New("snapshot allowed_models contains empty entry")
			}
			allowed[k] = struct{}{}
		}
	}
	sum := sha256.Sum256(raw)
	return &teeRouteState{
		upstreamBase:   baseURL,
		modelUpstreams: modelUpstreams,
		allowedModels:  allowed,
		version:        doc.Version,
		sha256:         hex.EncodeToString(sum[:]),
		reloadedAt:     now.UTC(),
	}, nil
}

func (tr *teeRouter) currentRouteState() *teeRouteState {
	if st := tr.routeState.Load(); st != nil {
		return st
	}
	return &teeRouteState{upstreamBase: tr.upstreamBase}
}

func (tr *teeRouter) reloadRouteSnapshotBytes(raw, sigRaw []byte, now time.Time) error {
	next, err := validateTEERouteSnapshot(raw, sigRaw, tr.snapshotKeyring, tr.upstreamBase, tr.upstreamKey != "", tr.allowInsecure, now)
	if err != nil {
		return err
	}
	tr.snapshotReloadMu.Lock()
	defer tr.snapshotReloadMu.Unlock()
	if cur := tr.routeState.Load(); cur != nil && cur.version > 0 {
		if next.version < cur.version {
			return fmt.Errorf("tee-router snapshot version rollback rejected: %d < %d", next.version, cur.version)
		}
		if next.version == cur.version {
			if next.sha256 != cur.sha256 {
				return fmt.Errorf("tee-router snapshot version %d digest mismatch (equivocation rejected)", next.version)
			}
			return nil
		}
	}
	tr.routeState.Store(next)
	return nil
}

func (tr *teeRouter) reloadRouteSnapshotFromDisk(now time.Time) error {
	if tr.snapshotPath == "" {
		return errors.New("route-snapshot path not configured")
	}
	sigPath := tr.snapshotSigPath
	if sigPath == "" {
		sigPath = tr.snapshotPath + ".sig"
	}
	raw, err := readBoundedTEEFile(tr.snapshotPath, maxTEESnapshotBytes)
	if err != nil {
		return fmt.Errorf("read route snapshot: %w", err)
	}
	sigRaw, err := readBoundedTEEFile(sigPath, maxTEESnapshotSigBytes)
	if err != nil {
		return fmt.Errorf("read route snapshot sig: %w", err)
	}
	return tr.reloadRouteSnapshotBytes(raw, sigRaw, now)
}

func readBoundedTEEFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return data, nil
}
