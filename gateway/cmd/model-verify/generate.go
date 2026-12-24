package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	distDir                   = "catalog/dist"
	verifiedModelsFile        = "verified-models.json"
	routerMetadataFile        = "router-snapshot-metadata.json"
	verifiedModelsSchema      = "malibu.verified-models.v1"
	routerMetadataSchema      = "malibu.router-snapshot-metadata.v1"
	routerSnapshotSchemaV1    = "macprovider.router-snapshot.v1"
	maxRouteTopologyBytes     = 1 << 20
	generatedArtifactsComment = "Generated from catalog/models/**/*.toml by gateway/cmd/model-verify -write. Do not edit."
)

type verifiedModel struct {
	ID              string       `json:"id"`
	PublicID        string       `json:"public_id"`
	DisplayName     string       `json:"display_name"`
	OwnedBy         string       `json:"owned_by"`
	Created         int64        `json:"created"`
	Aliases         []string     `json:"aliases"`
	Status          string       `json:"status"`
	TrustTier       string       `json:"trust_tier"`
	Uncensored      bool         `json:"uncensored"`
	ContextWindow   int          `json:"context_window"`
	MaxOutputTokens int64        `json:"max_output_tokens"`
	Capabilities    Capabilities `json:"capabilities"`
	// Serving is supplier-declared, not probe-verified (see [serving]).
	Serving      *servingDoc  `json:"serving,omitempty"`
	Verification verification `json:"verification"`
}

type servingDoc struct {
	Quantization    string   `json:"quantization"`
	Quantizations   []string `json:"quantizations,omitempty"`
	PrecisionSource string   `json:"precision_source"`
}

// verification tells consumers whether the capability claims have passed a
// live probe run. "unverified" entries are declared, not yet probe-proven.
type verification struct {
	Status        string `json:"status"`
	VerifiedAt    string `json:"verified_at,omitempty"`
	ProbeEvidence string `json:"probe_evidence,omitempty"`
}

type verifiedModelsDoc struct {
	SchemaVersion string          `json:"schema_version"`
	Comment       string          `json:"comment"`
	Models        []verifiedModel `json:"models"`
}

type routerMetadataDoc struct {
	SchemaVersion       string           `json:"schema_version"`
	TargetSchemaVersion string           `json:"target_schema_version"`
	Comment             string           `json:"comment"`
	Models              []map[string]any `json:"models"`
}

func marshalArtifact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// BuildVerifiedModels renders the public verified-models.json artifact.
func BuildVerifiedModels(reg *Registry) ([]byte, error) {
	doc := verifiedModelsDoc{SchemaVersion: verifiedModelsSchema, Comment: generatedArtifactsComment}
	for _, m := range reg.Models {
		caps := m.Capabilities
		caps.SupportedReasoningEfforts = append([]string{}, caps.SupportedReasoningEfforts...)
		if caps.ReasoningEffortMap == nil {
			caps.ReasoningEffortMap = map[string]string{}
		}
		vm := verifiedModel{
			ID:              m.ID,
			PublicID:        m.PublicID,
			DisplayName:     m.DisplayName,
			OwnedBy:         m.OwnedBy,
			Created:         m.Created,
			Aliases:         append([]string{}, m.Aliases...),
			Status:          m.Status,
			TrustTier:       m.TrustTier,
			Uncensored:      m.Uncensored,
			ContextWindow:   m.ContextWindow,
			MaxOutputTokens: m.MaxOutputTokens,
			Capabilities:    caps,
			Verification:    verification{Status: "unverified"},
		}
		vm.Serving = servingDocFor(m)
		if m.Verification != nil {
			vm.Verification = verification{Status: "verified", VerifiedAt: m.Verification.VerifiedAt, ProbeEvidence: m.Verification.ProbeEvidence}
		}
		doc.Models = append(doc.Models, vm)
	}
	return marshalArtifact(doc)
}

// routeMetadataJSON renders one model's route metadata using the exact gateway
// JSON field names, minus upstream topology (upstream_id is host-side).
func routeMetadataJSON(m Model) (map[string]any, error) {
	raw, err := json.Marshal(toRouteConfig(m))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	delete(out, "upstream_id")
	return out, nil
}

// BuildRouterMetadata renders the secret-free, URL-free metadata payload that
// router snapshots inherit for routed and TEE models.
func BuildRouterMetadata(reg *Registry) ([]byte, error) {
	doc := routerMetadataDoc{
		SchemaVersion:       routerMetadataSchema,
		TargetSchemaVersion: routerSnapshotSchemaV1,
		Comment:             generatedArtifactsComment,
		Models:              []map[string]any{},
	}
	for _, m := range reg.Models {
		if !m.Routed() {
			continue
		}
		entry, err := routeMetadataJSON(m)
		if err != nil {
			return nil, err
		}
		doc.Models = append(doc.Models, entry)
	}
	return marshalArtifact(doc)
}

// Artifacts returns relative path -> generated bytes for catalog/dist.
func Artifacts(reg *Registry) (map[string][]byte, error) {
	vm, err := BuildVerifiedModels(reg)
	if err != nil {
		return nil, err
	}
	rm, err := BuildRouterMetadata(reg)
	if err != nil {
		return nil, err
	}
	gw, err := BuildPublicIDsGo(reg, "config")
	if err != nil {
		return nil, err
	}
	co, err := BuildPublicIDsGo(reg, "billing")
	if err != nil {
		return nil, err
	}
	lock, err := BuildPublicIDLock(reg)
	if err != nil {
		return nil, err
	}
	pm, err := BuildPublicIDMap(reg)
	if err != nil {
		return nil, err
	}
	sp, err := BuildServingPrecisionGo(reg)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		distDir + "/" + verifiedModelsFile: vm,
		distDir + "/" + routerMetadataFile: rm,
		distDir + "/" + publicIDMapFile:    pm,
		gatewayPublicIDsFile:               gw,
		coordinatorPublicIDsFile:           co,
		gatewayServingPrecisionFile:        sp,
		publicIDLockFile:                   lock,
	}, nil
}

const maxArtifactBytes = 8 << 20

// checkArtifactPath refuses symlinks and non-regular files at artifact paths.
func checkArtifactPath(p string) (exists bool, err error) {
	st, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return true, errors.New("must be a regular file (symlinks are not allowed)")
	}
	return true, nil
}

// WriteArtifacts regenerates catalog/dist from the registry.
func WriteArtifacts(root string, arts map[string][]byte) error {
	for _, rel := range sortedKeys(arts) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		dir := filepath.Dir(p)
		if st, err := os.Lstat(dir); err == nil && !st.IsDir() {
			return fmt.Errorf("%s: parent must be a directory", rel)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if _, err := checkArtifactPath(p); err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		tmp, err := os.CreateTemp(dir, ".model-verify-*")
		if err != nil {
			return err
		}
		_, werr := tmp.Write(arts[rel])
		if cerr := tmp.Close(); werr == nil {
			werr = cerr
		}
		if werr == nil {
			werr = os.Chmod(tmp.Name(), 0o644)
		}
		if werr == nil {
			werr = os.Rename(tmp.Name(), p)
		}
		if werr != nil {
			_ = os.Remove(tmp.Name())
			return werr
		}
	}
	return nil
}

// CheckArtifacts reports generated artifacts that drifted from the registry
// and any file in catalog/dist that the generator does not own.
func CheckArtifacts(root string, arts map[string][]byte) []error {
	var errs []error
	for _, rel := range sortedKeys(arts) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		exists, err := checkArtifactPath(p)
		if err == nil && !exists {
			err = os.ErrNotExist
		}
		var got []byte
		if err == nil {
			got, err = readBoundedFile(p, maxArtifactBytes)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w (run: make model-registry-generate)", rel, err))
			continue
		}
		if !bytes.Equal(got, arts[rel]) {
			errs = append(errs, fmt.Errorf("%s is out of date with %s (run: make model-registry-generate)", rel, registryDir))
		}
	}
	if st, lerr := os.Lstat(filepath.Join(root, filepath.FromSlash(distDir))); lerr == nil && !st.IsDir() {
		return append(errs, fmt.Errorf("%s must be a real directory (symlinks are not allowed)", distDir))
	}
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(distDir)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("%s: %w", distDir, err))
	}
	for _, e := range entries {
		rel := distDir + "/" + e.Name()
		if _, owned := arts[rel]; !owned && e.Name() != ".DS_Store" {
			errs = append(errs, fmt.Errorf("%s is not generated by model-verify; remove it", rel))
		}
	}
	return errs
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// routeTopology is the host-side routing input for snapshot assembly. It owns
// only upstream topology; every model fact comes from the registry, so model
// metadata keys are rejected as unknown fields.
type routeTopology struct {
	BreakerFailureThreshold int                   `json:"breaker_failure_threshold,omitempty"`
	BreakerCooldownSeconds  int                   `json:"breaker_cooldown_s,omitempty"`
	Routes                  map[string]routeEntry `json:"routes"`
}

type routeEntry struct {
	UpstreamID             string                               `json:"upstream_id,omitempty"`
	BaseURL                string                               `json:"base_url,omitempty"`
	HeaderTimeoutSeconds   int                                  `json:"header_timeout_s,omitempty"`
	Upstreams              []config.RouterBackendUpstreamConfig `json:"upstreams,omitempty"`
	AllowSpillover         bool                                 `json:"allow_spillover,omitempty"`
	AllowRemoteImageURLs   bool                                 `json:"allow_remote_image_urls,omitempty"`
	ImageTokenBound        int                                  `json:"image_token_bound,omitempty"`
	EHBPEnabled            bool                                 `json:"ehbp_enabled,omitempty"`
	EHBPUpstreamURL        string                               `json:"ehbp_upstream_url,omitempty"`
	DisableAnthropicNative bool                                 `json:"disable_anthropic_native,omitempty"`
	// EHBPEnclaveCache opts an EHBP route into the TEE router's enclave KV
	// cache. It is a property of the attested upstream, not of the model.
	EHBPEnclaveCache bool `json:"ehbp_enclave_cache,omitempty"`
	// ZDR marks the route's own base_url leg as zero-data-retention. Routes
	// with upstreams[] set zdr on each upstream instead.
	ZDR bool `json:"zdr,omitempty"`
}

type routerSnapshotDoc struct {
	SchemaVersion           string                            `json:"schema_version"`
	Version                 int64                             `json:"version"`
	GeneratedAt             string                            `json:"generated_at"`
	ExpiresAt               string                            `json:"expires_at,omitempty"`
	BreakerFailureThreshold int                               `json:"breaker_failure_threshold,omitempty"`
	BreakerCooldownSeconds  int                               `json:"breaker_cooldown_s,omitempty"`
	Models                  []config.RouterBackendModelConfig `json:"models"`
}

type snapshotOptions struct {
	Version     int64
	GeneratedAt string
	ExpiresAt   string
}

func checkTopologyURL(raw, field string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must be an http(s) URL without userinfo, query, or fragment", field)
	}
	return nil
}

// BuildRouterSnapshot merges registry metadata with host-side route topology
// into an unsigned macprovider.router-snapshot.v1 body. Credentials are never
// accepted; the gateway hydrates them from host config after signature checks.
func BuildRouterSnapshot(reg *Registry, topologyRaw []byte, opts snapshotOptions) ([]byte, []string, error) {
	if len(topologyRaw) > maxRouteTopologyBytes {
		return nil, nil, fmt.Errorf("route topology exceeds %d bytes", maxRouteTopologyBytes)
	}
	var topo routeTopology
	dec := json.NewDecoder(bytes.NewReader(topologyRaw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&topo); err != nil {
		return nil, nil, fmt.Errorf("route topology decode (only upstream topology keys are allowed): %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("route topology must contain a single JSON object")
	}
	if opts.Version <= 0 {
		return nil, nil, errors.New("snapshot version must be > 0")
	}
	genAt, err := time.Parse(time.RFC3339, opts.GeneratedAt)
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot generated_at must be RFC 3339: %w", err)
	}
	if opts.ExpiresAt != "" {
		expAt, err := time.Parse(time.RFC3339, opts.ExpiresAt)
		if err != nil || !expAt.After(genAt) {
			return nil, nil, errors.New("snapshot expires_at must be RFC 3339 and after generated_at")
		}
	}
	if topo.BreakerFailureThreshold < 0 || topo.BreakerCooldownSeconds < 0 {
		return nil, nil, errors.New("breaker settings must be >= 0")
	}
	if len(topo.Routes) == 0 {
		return nil, nil, errors.New("route topology has no routes")
	}

	byID := map[string]Model{}
	for _, m := range reg.Models {
		byID[m.ID] = m
	}
	var models []config.RouterBackendModelConfig
	for _, id := range sortedKeys(topo.Routes) {
		r := topo.Routes[id]
		m, ok := byID[id]
		if !ok {
			return nil, nil, fmt.Errorf("route %q is not a canonical registry id", id)
		}
		if !m.Routed() {
			return nil, nil, fmt.Errorf("route %q has trust_tier %q; only routed and tee models are router-backed", id, m.TrustTier)
		}
		if strings.TrimSpace(r.UpstreamID) == "" && len(r.Upstreams) == 0 {
			return nil, nil, fmt.Errorf("route %q needs upstream_id or upstreams", id)
		}
		if r.BaseURL != "" {
			if err := checkTopologyURL(r.BaseURL, "routes["+id+"].base_url"); err != nil {
				return nil, nil, err
			}
		}
		if r.EHBPUpstreamURL != "" {
			if err := checkTopologyURL(r.EHBPUpstreamURL, "routes["+id+"].ehbp_upstream_url"); err != nil {
				return nil, nil, err
			}
		}
		if r.ZDR && (len(r.Upstreams) > 0 || strings.TrimSpace(r.BaseURL) == "") {
			return nil, nil, fmt.Errorf("routes[%s].zdr applies only to a route's own base_url; set zdr on each upstream instead", id)
		}
		if r.EHBPEnclaveCache && (!r.EHBPEnabled || strings.TrimSpace(r.EHBPUpstreamURL) == "") {
			return nil, nil, fmt.Errorf("routes[%s].ehbp_enclave_cache requires ehbp_enabled and ehbp_upstream_url", id)
		}
		for j, u := range r.Upstreams {
			if strings.TrimSpace(u.APIKey) != "" {
				return nil, nil, fmt.Errorf("routes[%s].upstreams[%d] must not embed api_key", id, j)
			}
			if err := checkTopologyURL(u.BaseURL, fmt.Sprintf("routes[%s].upstreams[%d].base_url", id, j)); err != nil {
				return nil, nil, err
			}
		}
		c := toRouteConfig(m)
		c.UpstreamID = r.UpstreamID
		c.BaseURL = r.BaseURL
		c.HeaderTimeoutSeconds = r.HeaderTimeoutSeconds
		c.Upstreams = append([]config.RouterBackendUpstreamConfig(nil), r.Upstreams...)
		c.AllowSpillover = r.AllowSpillover
		c.AllowRemoteImageURLs = r.AllowRemoteImageURLs
		c.ImageTokenBound = r.ImageTokenBound
		c.EHBPEnabled = r.EHBPEnabled
		c.EHBPUpstreamURL = r.EHBPUpstreamURL
		c.DisableAnthropicNative = r.DisableAnthropicNative
		c.EHBPEnclaveCache = r.EHBPEnclaveCache
		c.ZDR = r.ZDR
		models = append(models, c)
	}

	// Validate metadata invariants with the canonical gateway validator. URL and
	// credential host pairing is re-validated by the gateway after hydration.
	stripped := make([]config.RouterBackendModelConfig, len(models))
	for i, c := range models {
		s := c
		s.BaseURL, s.Upstreams, s.EHBPUpstreamURL = "", nil, ""
		// zdr is paired with base_url (checked above); the gateway re-checks
		// the pairing after hydration, so it cannot be validated stripped.
		s.ZDR = false
		if s.UpstreamID == "" {
			s.UpstreamID = s.ID
		}
		stripped[i] = s
	}
	if err := config.ValidateRouterBackendModels(config.RouterBackendConfig{}, stripped); err != nil {
		return nil, nil, fmt.Errorf("snapshot models invalid: %w", err)
	}

	var unrouted []string
	for _, m := range reg.Models {
		if m.Routed() && m.Status == statusActive {
			if _, ok := topo.Routes[m.ID]; !ok {
				unrouted = append(unrouted, m.ID)
			}
		}
	}
	out, err := marshalArtifact(routerSnapshotDoc{
		SchemaVersion:           routerSnapshotSchemaV1,
		Version:                 opts.Version,
		GeneratedAt:             genAt.UTC().Format(time.RFC3339),
		ExpiresAt:               expiresUTC(opts.ExpiresAt),
		BreakerFailureThreshold: topo.BreakerFailureThreshold,
		BreakerCooldownSeconds:  topo.BreakerCooldownSeconds,
		Models:                  models,
	})
	return out, unrouted, err
}

func expiresUTC(raw string) string {
	if raw == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return raw
	}
	return t.UTC().Format(time.RFC3339)
}
