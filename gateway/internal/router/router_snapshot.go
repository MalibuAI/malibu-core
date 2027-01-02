package router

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
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	routerSnapshotSchemaV1    = "macprovider.router-snapshot.v1"
	maxRouterSnapshotBytes    = 2 << 20
	maxRouterSnapshotSigBytes = 16 << 10
)

// RouterRouteSnapshot is the signed, versioned control-plane snapshot for
// zero-downtime hot-reload of routed models, weights/order, and breaker policy
// (issue #60).
type RouterRouteSnapshot struct {
	SchemaVersion           string                            `json:"schema_version"`
	Version                 int64                             `json:"version"`
	GeneratedAt             string                            `json:"generated_at"`
	ExpiresAt               string                            `json:"expires_at,omitempty"`
	BreakerFailureThreshold int                               `json:"breaker_failure_threshold,omitempty"`
	BreakerCooldownSeconds  int                               `json:"breaker_cooldown_s,omitempty"`
	Models                  []config.RouterBackendModelConfig `json:"models"`
}

type routerSnapshotSidecar struct {
	KeyID           string `json:"key_id"`
	SignatureBase64 string `json:"signature_base64"`
}

// RouterSnapshotStatus reports the active router-backend snapshot and
// dynamic-discovery state on admin status and /healthz.
type RouterSnapshotStatus struct {
	Enabled         bool   `json:"enabled"`
	SnapshotVersion int64  `json:"snapshot_version"`
	SnapshotSHA256  string `json:"snapshot_sha256,omitempty"`
	ModelsCount     int    `json:"models_count"`
	DiscoveredCount int    `json:"discovered_count"`
	// HiddenDuplicates counts discovered relay models hidden as alias
	// spellings of configured models (discovery.hide_catalog_duplicates);
	// the ids themselves are logged, not published here.
	HiddenDuplicates int    `json:"hidden_duplicates,omitempty"`
	ReloadedAt       string `json:"reloaded_at,omitempty"`
	LastError        string `json:"last_error,omitempty"`
}

// ValidateRouterSnapshot verifies the Ed25519 signature, schema, expiry, and
// model/upstream invariants of a signed route snapshot without mutating live
// routing state (dry-run safe).
func ValidateRouterSnapshot(
	raw, sigRaw []byte,
	keyring map[string]ed25519.PublicKey,
	parentCfg config.RouterBackendConfig,
	now time.Time,
) (*RouterRouteSnapshot, string, error) {
	if len(keyring) == 0 {
		return nil, "", errors.New("router snapshot keyring is empty")
	}
	if len(raw) == 0 || len(raw) > maxRouterSnapshotBytes || !utf8.Valid(raw) {
		return nil, "", fmt.Errorf("router snapshot must be non-empty UTF-8 of at most %d bytes", maxRouterSnapshotBytes)
	}
	if len(sigRaw) == 0 || len(sigRaw) > maxRouterSnapshotSigBytes || !utf8.Valid(sigRaw) {
		return nil, "", fmt.Errorf("router snapshot signature must be non-empty UTF-8 of at most %d bytes", maxRouterSnapshotSigBytes)
	}

	var sidecar routerSnapshotSidecar
	decSig := json.NewDecoder(bytes.NewReader(sigRaw))
	decSig.DisallowUnknownFields()
	if err := decSig.Decode(&sidecar); err != nil {
		return nil, "", fmt.Errorf("router snapshot signature decode: %w", err)
	}
	if err := decSig.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, "", errors.New("router snapshot signature must contain a single JSON object")
	}
	sidecar.KeyID = strings.TrimSpace(sidecar.KeyID)
	pub, ok := keyring[sidecar.KeyID]
	if !ok {
		return nil, "", fmt.Errorf("router snapshot uses unknown key_id %q", sidecar.KeyID)
	}
	sigBytes, err := base64.StdEncoding.Strict().DecodeString(sidecar.SignatureBase64)
	if err != nil || len(sigBytes) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(sigBytes) != sidecar.SignatureBase64 {
		return nil, "", errors.New("router snapshot signature_base64 must be canonical padded base64 Ed25519 signature")
	}
	if !ed25519.Verify(pub, raw, sigBytes) {
		return nil, "", errors.New("router snapshot signature verification failed")
	}

	var snap RouterRouteSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return nil, "", fmt.Errorf("router snapshot schema: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, "", errors.New("router snapshot must contain a single JSON object")
	}
	if snap.SchemaVersion != routerSnapshotSchemaV1 {
		return nil, "", fmt.Errorf("router snapshot schema_version %q != %q", snap.SchemaVersion, routerSnapshotSchemaV1)
	}
	if snap.Version <= 0 {
		return nil, "", errors.New("router snapshot version must be > 0")
	}
	genAt, err := time.Parse(time.RFC3339, strings.TrimSpace(snap.GeneratedAt))
	if err != nil {
		return nil, "", fmt.Errorf("router snapshot generated_at must be RFC3339: %w", err)
	}
	if expRaw := strings.TrimSpace(snap.ExpiresAt); expRaw != "" {
		expAt, err := time.Parse(time.RFC3339, expRaw)
		if err != nil {
			return nil, "", fmt.Errorf("router snapshot expires_at must be RFC3339: %w", err)
		}
		if !expAt.UTC().After(genAt.UTC()) {
			return nil, "", fmt.Errorf("router snapshot expires_at %s must be after generated_at %s", expAt.UTC().Format(time.RFC3339), genAt.UTC().Format(time.RFC3339))
		}
		if now.UTC().After(expAt.UTC()) {
			return nil, "", fmt.Errorf("router snapshot expired at %s", expAt.UTC().Format(time.RFC3339))
		}
	}
	if snap.BreakerFailureThreshold < 0 {
		return nil, "", errors.New("router snapshot breaker_failure_threshold must be >= 0")
	}
	if snap.BreakerCooldownSeconds < 0 {
		return nil, "", errors.New("router snapshot breaker_cooldown_s must be >= 0")
	}
	if len(snap.Models) == 0 {
		return nil, "", errors.New("router snapshot models must be non-empty")
	}
	// Signed snapshots must never carry inline secret credentials; credentials stay
	// in gateway.yaml / env: secrets on the host and are hydrated below.
	for i, m := range snap.Models {
		if strings.TrimSpace(m.APIKey) != "" || strings.TrimSpace(m.EHBPInboundToken) != "" {
			return nil, "", fmt.Errorf("router snapshot models[%d] must not embed inline secrets", i)
		}
		for j, u := range m.Upstreams {
			if strings.TrimSpace(u.APIKey) != "" {
				return nil, "", fmt.Errorf("router snapshot models[%d].upstreams[%d] must not embed inline api_key", i, j)
			}
		}
	}
	snap.Models = hydrateSnapshotModelCredentials(parentCfg.Models, snap.Models)
	if err := config.ValidateRouterBackendModels(parentCfg, snap.Models); err != nil {
		return nil, "", fmt.Errorf("router snapshot models invalid: %w", err)
	}
	digest := sha256.Sum256(raw)
	return &snap, hex.EncodeToString(digest[:]), nil
}

// hydrateSnapshotModelCredentials copies host-side APIKey, EHBPInboundToken,
// and per-upstream APIKey from gateway.yaml models into cloned snapshot models
// (matching by model ID / normalized key and upstream BaseURL) so signed
// snapshots stay secret-free while preserving multi-host and EHBP credentials.
func hydrateSnapshotModelCredentials(hostModels, snapModels []config.RouterBackendModelConfig) []config.RouterBackendModelConfig {
	byID := make(map[string]config.RouterBackendModelConfig, len(hostModels))
	byNorm := make(map[string]config.RouterBackendModelConfig, len(hostModels))
	for _, hm := range hostModels {
		id := strings.ToLower(strings.TrimSpace(hm.ID))
		if id != "" {
			byID[id] = hm
		}
		if norm := config.NormalizeModelKey(hm.ID); norm != "" {
			byNorm[norm] = hm
		}
	}
	out := make([]config.RouterBackendModelConfig, len(snapModels))
	for i, sm := range snapModels {
		cloned := sm
		cloned.Aliases = append([]string(nil), sm.Aliases...)
		if len(sm.Upstreams) > 0 {
			cloned.Upstreams = append([]config.RouterBackendUpstreamConfig(nil), sm.Upstreams...)
		}
		hm, ok := byID[strings.ToLower(strings.TrimSpace(sm.ID))]
		if !ok {
			hm, ok = byNorm[config.NormalizeModelKey(sm.ID)]
		}
		if ok {
			// The host can switch the Anthropic-native passthrough off for a
			// route without re-signing a snapshot; it can never switch it on.
			cloned.DisableAnthropicNative = sm.DisableAnthropicNative || hm.DisableAnthropicNative
			if strings.TrimSpace(hm.APIKey) != "" && (strings.TrimSpace(sm.BaseURL) == "" || strings.EqualFold(strings.TrimSpace(sm.BaseURL), strings.TrimSpace(hm.BaseURL))) {
				cloned.APIKey = hm.APIKey
			}
			if strings.TrimSpace(hm.EHBPInboundToken) != "" && strings.EqualFold(strings.TrimSpace(sm.EHBPUpstreamURL), strings.TrimSpace(hm.EHBPUpstreamURL)) {
				cloned.EHBPInboundToken = hm.EHBPInboundToken
			}
			if len(cloned.Upstreams) > 0 && len(hm.Upstreams) > 0 {
				upKeys := make(map[string]string, len(hm.Upstreams))
				for _, hu := range hm.Upstreams {
					if strings.TrimSpace(hu.APIKey) != "" {
						upKeys[strings.ToLower(strings.TrimRight(strings.TrimSpace(hu.BaseURL), "/"))] = hu.APIKey
					}
				}
				for j := range cloned.Upstreams {
					key := strings.ToLower(strings.TrimRight(strings.TrimSpace(cloned.Upstreams[j].BaseURL), "/"))
					if apiKey, found := upKeys[key]; found {
						cloned.Upstreams[j].APIKey = apiKey
					}
				}
			}
		}
		out[i] = cloned
	}
	return out
}

func (m *routerBackendManager) snapshotPaths() (string, string) {
	if m == nil {
		return "", ""
	}
	snapPath := strings.TrimSpace(m.cfg.SnapshotPath)
	if snapPath == "" {
		return "", ""
	}
	sigPath := strings.TrimSpace(m.cfg.SnapshotSigPath)
	if sigPath == "" {
		sigPath = snapPath + ".sig"
	}
	return snapPath, sigPath
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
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

type discoveredFieldPresence struct {
	ContextWindow  bool
	MaxOutput      bool
	Vision         bool
	Tools          bool
	Reasoning      bool
	ResponseFormat bool
	CustomTools    bool
}

func mergeBaseAndDiscoveredModelsWithEnrich(base, discovered []config.RouterBackendModelConfig, enrichStaticModels bool) ([]config.RouterBackendModelConfig, int) {
	return mergeBaseAndDiscoveredModelsWithPresence(base, discovered, nil, enrichStaticModels)
}

func mergeBaseAndDiscoveredModelsWithPresence(
	base, discovered []config.RouterBackendModelConfig,
	presenceByLowerID map[string]discoveredFieldPresence,
	enrichStaticModels bool,
) ([]config.RouterBackendModelConfig, int) {
	return mergeBaseAndDiscoveredModelsFiltered(base, discovered, presenceByLowerID, enrichStaticModels, nil)
}

// mergeBaseAndDiscoveredModelsFiltered is the merge with an optional skip
// rule for discovered entries that would otherwise be added as new models
// (router_discovery_bounds.go). It never skips or alters base models.
func mergeBaseAndDiscoveredModelsFiltered(
	base, discovered []config.RouterBackendModelConfig,
	presenceByLowerID map[string]discoveredFieldPresence,
	enrichStaticModels bool,
	skipAdded func(config.RouterBackendModelConfig) bool,
) ([]config.RouterBackendModelConfig, int) {
	return mergeBaseAndDiscoveredModelsFilteredWithNormalize(base, discovered, presenceByLowerID, enrichStaticModels, skipAdded, config.NormalizeModelKey)
}

func mergeBaseAndDiscoveredModelsFilteredWithNormalize(
	base, discovered []config.RouterBackendModelConfig,
	presenceByLowerID map[string]discoveredFieldPresence,
	enrichStaticModels bool,
	skipAdded func(config.RouterBackendModelConfig) bool,
	normalizeFn func(string) string,
) ([]config.RouterBackendModelConfig, int) {
	if normalizeFn == nil {
		normalizeFn = config.NormalizeModelKey
	}
	merged := make([]config.RouterBackendModelConfig, 0, len(base)+len(discovered))
	discByLower := make(map[string]config.RouterBackendModelConfig, len(discovered)*2)
	discByNorm := make(map[string]config.RouterBackendModelConfig, len(discovered)*2)
	for _, d := range discovered {
		for _, candidate := range append([]string{d.ID, d.UpstreamID}, d.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			lower := strings.ToLower(trimmed)
			if _, exists := discByLower[lower]; !exists {
				discByLower[lower] = d
			}
			if norm := normalizeFn(trimmed); norm != "" {
				if _, exists := discByNorm[norm]; !exists {
					discByNorm[norm] = d
				}
			}
		}
	}
	matchDiscovered := func(m config.RouterBackendModelConfig) (config.RouterBackendModelConfig, discoveredFieldPresence, bool) {
		candidates := append([]string{m.UpstreamID, m.ID}, m.Aliases...)
		for _, raw := range candidates {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			if d, ok := discByLower[strings.ToLower(trimmed)]; ok {
				return d, presenceForDiscovered(d, presenceByLowerID), true
			}
		}
		for _, raw := range candidates {
			if norm := normalizeFn(raw); norm != "" {
				if d, ok := discByNorm[norm]; ok {
					return d, presenceForDiscovered(d, presenceByLowerID), true
				}
			}
		}
		return config.RouterBackendModelConfig{}, discoveredFieldPresence{}, false
	}
	seenNorm := make(map[string]struct{}, len(base)+len(discovered))
	seenLower := make(map[string]struct{}, len(base)+len(discovered))
	for _, m := range base {
		if disc, pres, ok := matchDiscovered(m); ok {
			applyDiscoveredEnrichment(&m, disc, pres, m.DiscoveryEnrich, m.EffectiveDiscoveryEnrich(enrichStaticModels))
		}
		merged = append(merged, m)
		seenLower[strings.ToLower(strings.TrimSpace(m.ID))] = struct{}{}
		seenNorm[normalizeFn(m.ID)] = struct{}{}
		for _, a := range m.Aliases {
			al := strings.ToLower(strings.TrimSpace(a))
			if al != "" {
				seenLower[al] = struct{}{}
			}
			if an := normalizeFn(a); an != "" {
				seenNorm[an] = struct{}{}
			}
		}
	}
	added := 0
	for _, d := range discovered {
		dl := strings.ToLower(strings.TrimSpace(d.ID))
		dn := normalizeFn(d.ID)
		if dl == "" || dn == "" {
			continue
		}
		if _, exists := seenLower[dl]; exists {
			continue
		}
		if _, exists := seenNorm[dn]; exists {
			continue
		}
		if skipAdded != nil && skipAdded(d) {
			continue
		}
		seenLower[dl] = struct{}{}
		seenNorm[dn] = struct{}{}
		merged = append(merged, d)
		added++
	}
	return merged, added
}

func presenceForDiscovered(d config.RouterBackendModelConfig, presenceByLowerID map[string]discoveredFieldPresence) discoveredFieldPresence {
	if presenceByLowerID != nil {
		if p, ok := presenceByLowerID[strings.ToLower(strings.TrimSpace(d.ID))]; ok {
			return p
		}
	}
	return discoveredFieldPresence{
		ContextWindow:  d.ContextWindow > 0,
		MaxOutput:      d.MaxOutputTokens > 0,
		Vision:         d.Vision,
		Tools:          d.Tools,
		Reasoning:      d.Reasoning,
		ResponseFormat: d.ResponseFormat,
		CustomTools:    d.CustomTools != nil,
	}
}

func applyDiscoveredEnrichment(
	dst *config.RouterBackendModelConfig,
	disc config.RouterBackendModelConfig,
	pres discoveredFieldPresence,
	explicitEnrich *bool,
	refresh bool,
) {
	// Explicit discovery_enrich:false completely opts the static route out of
	// discovery mutations (limits, capabilities, and metadata remain untouched).
	if explicitEnrich != nil && !*explicitEnrich {
		return
	}
	omittedLimits := dst.ContextWindow <= 0 || dst.MaxOutputTokens <= 0
	if dst.ContextWindow <= 0 && pres.ContextWindow && disc.ContextWindow > 0 {
		dst.ContextWindow = disc.ContextWindow
	}
	if dst.MaxOutputTokens <= 0 && pres.MaxOutput && disc.MaxOutputTokens > 0 {
		dst.MaxOutputTokens = disc.MaxOutputTokens
	}
	if dst.CreatedAt <= 0 && disc.CreatedAt > 0 {
		dst.CreatedAt = disc.CreatedAt
	}
	if len(dst.SupportedReasoningEfforts) == 0 && len(disc.SupportedReasoningEfforts) > 0 {
		dst.SupportedReasoningEfforts = append([]string(nil), disc.SupportedReasoningEfforts...)
		dst.ReasoningEffortMap = filterEffortMapTargets(dst.ReasoningEffortMap, dst.SupportedReasoningEfforts)
	}
	if dst.CustomTools == nil && pres.CustomTools && disc.CustomTools != nil {
		v := *disc.CustomTools
		dst.CustomTools = &v
	}
	if omittedLimits {
		if !dst.Tools && pres.Tools && disc.Tools {
			dst.Tools = true
		}
		if !dst.Reasoning && pres.Reasoning && disc.Reasoning {
			dst.Reasoning = true
		}
		if !dst.ResponseFormat && pres.ResponseFormat && disc.ResponseFormat {
			dst.ResponseFormat = true
		}
		if !dst.Vision && pres.Vision && disc.Vision {
			dst.Vision = true
			if dst.InlineRemoteImageURLs == nil && !dst.AllowRemoteImageURLs && disc.InlineRemoteImageURLs != nil {
				v := *disc.InlineRemoteImageURLs
				dst.InlineRemoteImageURLs = &v
			}
		}
	}
	if !refresh {
		return
	}
	if pres.ContextWindow && disc.ContextWindow > 0 {
		dst.ContextWindow = disc.ContextWindow
	}
	if pres.MaxOutput && disc.MaxOutputTokens > 0 {
		dst.MaxOutputTokens = disc.MaxOutputTokens
	}
	if pres.Tools {
		dst.Tools = disc.Tools
	}
	if pres.Reasoning {
		dst.Reasoning = disc.Reasoning
	}
	if pres.ResponseFormat {
		dst.ResponseFormat = disc.ResponseFormat
	}
	if pres.Vision {
		wasVision := dst.Vision
		dst.Vision = disc.Vision
		if !disc.Vision {
			if dst.InlineRemoteImageURLs == nil || *dst.InlineRemoteImageURLs {
				dst.InlineRemoteImageURLs = nil
			}
		} else if !wasVision && dst.InlineRemoteImageURLs == nil && !dst.AllowRemoteImageURLs && disc.InlineRemoteImageURLs != nil {
			v := *disc.InlineRemoteImageURLs
			dst.InlineRemoteImageURLs = &v
		}
	}
	if disc.CreatedAt > 0 {
		dst.CreatedAt = disc.CreatedAt
	}
	if len(disc.SupportedReasoningEfforts) > 0 {
		dst.SupportedReasoningEfforts = append([]string(nil), disc.SupportedReasoningEfforts...)
		dst.ReasoningEffortMap = filterEffortMapTargets(dst.ReasoningEffortMap, dst.SupportedReasoningEfforts)
	}
	if pres.CustomTools && disc.CustomTools != nil {
		v := *disc.CustomTools
		dst.CustomTools = &v
	}
}

func filterEffortMapTargets(src map[string]string, supported []string) map[string]string {
	if len(src) == 0 {
		return src
	}
	allowed := make(map[string]struct{}, len(supported))
	for _, eff := range supported {
		norm := strings.ToLower(strings.TrimSpace(eff))
		if norm != "" {
			allowed[norm] = struct{}{}
		}
	}
	filtered := make(map[string]string, len(src))
	for k, target := range src {
		normTarget := strings.ToLower(strings.TrimSpace(target))
		if _, ok := allowed[normTarget]; ok {
			filtered[k] = target
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func (m *routerBackendManager) reloadSnapshotBytes(raw, sigRaw []byte, now time.Time, dryRun bool) (RouterSnapshotStatus, error) {
	if m == nil {
		return RouterSnapshotStatus{}, errors.New("router backend is disabled")
	}
	keyring, err := m.cfg.DecodeSnapshotPublicKeyring()
	if err != nil {
		return m.status(), err
	}
	snap, digestHex, err := ValidateRouterSnapshot(raw, sigRaw, keyring, m.cfg, now)
	if err != nil {
		m.reloadMu.Lock()
		if !dryRun {
			m.lastReloadErr = err.Error()
		}
		m.reloadMu.Unlock()
		return m.status(), err
	}

	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	cur := m.state.Load()
	if cur != nil && cur.snapshotVersion > 0 {
		if snap.Version < cur.snapshotVersion {
			rollbackErr := fmt.Errorf("router snapshot version rollback rejected: %d < active %d", snap.Version, cur.snapshotVersion)
			return m.statusLocked(), rollbackErr
		}
		if snap.Version == cur.snapshotVersion {
			if digestHex != cur.snapshotSHA256 {
				equivErr := fmt.Errorf("router snapshot version %d digest mismatch (equivocation rejected)", snap.Version)
				if !dryRun {
					m.lastReloadErr = equivErr.Error()
				}
				return m.statusLocked(), equivErr
			}
			// Identical snapshot already active; short-circuit no-op poll.
			if !dryRun {
				m.lastReloadErr = ""
			}
			return m.statusLocked(), nil
		}
	}
	pol := m.currentPolicy()
	normFn := func(id string) string { return normalizeDynamicRelayModel(id, pol) }
	nonShadowedDyn, ferr := filterNonShadowedDynamicRoutes(snap.Models, m.dynamicRelayRoutes, pol)
	if ferr != nil {
		if !dryRun {
			m.lastReloadErr = ferr.Error()
		}
		return m.statusLocked(), ferr
	}
	hydratedDyn, herr := hydrateDynamicRelayRouteModels(m.cfg, snap.Models, nonShadowedDyn)
	if herr != nil {
		if !dryRun {
			m.lastReloadErr = herr.Error()
		}
		return m.statusLocked(), herr
	}
	if verr := validateCombinedModelsWithPolicy(m.cfg, snap.Models, hydratedDyn, pol); verr != nil {
		if !dryRun {
			m.lastReloadErr = verr.Error()
		}
		return m.statusLocked(), verr
	}
	nonShadowedVid, vferr := filterNonShadowedDynamicVideoRoutes(snap.Models, m.cfg.VideoModels, m.dynamicVideoRoutes, pol)
	if vferr != nil {
		if !dryRun {
			m.lastReloadErr = vferr.Error()
		}
		return m.statusLocked(), vferr
	}
	hydratedVid, vherr := hydrateDynamicVideoRelayRouteModels(m.cfg, snap.Models, nonShadowedVid)
	if vherr != nil {
		if !dryRun {
			m.lastReloadErr = vherr.Error()
		}
		return m.statusLocked(), vherr
	}
	if vverr := validateCombinedVideoModelsWithPolicy(m.cfg, snap.Models, hydratedDyn, hydratedVid, pol); vverr != nil {
		if !dryRun {
			m.lastReloadErr = vverr.Error()
		}
		return m.statusLocked(), vverr
	}
	if dryRun {
		effBase := effectiveBaseModels(snap.Models, hydratedDyn)
		effDisc := filterDiscoveredModelsExcludingVideo(m.discoveredModels, hydratedVid, normFn)
		merged, added, hidden := mergeBaseAndDiscoveredModelsBoundedWithNormalize(m.cfg, effBase, effDisc, m.discoveredPresence, normFn)
		if len(hidden) > 0 {
			slog.Info("router snapshot dry-run: would hide relay models that duplicate a configured model", "count", len(hidden), "ids", hidden)
		}
		return RouterSnapshotStatus{
			Enabled:          true,
			SnapshotVersion:  snap.Version,
			SnapshotSHA256:   digestHex,
			ModelsCount:      len(merged),
			DiscoveredCount:  added,
			HiddenDuplicates: len(hidden),
			ReloadedAt:       now.UTC().Format(time.RFC3339),
		}, nil
	}

	thresh := max(m.cfg.BreakerFailureThreshold, 1)
	if snap.BreakerFailureThreshold > 0 {
		thresh = snap.BreakerFailureThreshold
	}
	cooldown := time.Duration(max(m.cfg.BreakerCooldownSeconds, 1)) * time.Second
	if snap.BreakerCooldownSeconds > 0 {
		cooldown = time.Duration(snap.BreakerCooldownSeconds) * time.Second
	}
	var prevSlots map[string]*routedModelSlots
	if cur != nil {
		prevSlots = cur.modelSlots
	}
	m.baseModels = append([]config.RouterBackendModelConfig(nil), snap.Models...)
	// Keep unfiltered m.dynamicRelayRoutes intact so later snapshot removals
	// automatically restore previously shadowed dynamic routes.
	m.dynamicRelayModels = hydratedDyn
	m.dynamicVideoModels = hydratedVid
	mergedVideos := mergeStaticAndDynamicVideoModels(m.cfg.VideoModels, m.dynamicVideoModels)
	m.recordRetainedVideoMetadataLocked(mergedVideos, now)
	m.mergedVideoModels.Store(&mergedVideos)
	effBase := effectiveBaseModels(m.baseModels, m.dynamicRelayModels)
	effDisc := filterDiscoveredModelsExcludingVideo(m.discoveredModels, m.dynamicVideoModels, normFn)
	merged, added, hidden := mergeBaseAndDiscoveredModelsBoundedWithNormalize(m.cfg, effBase, effDisc, m.discoveredPresence, normFn)
	m.logHiddenDiscoveryDuplicates(hidden)
	next := buildRouterBackendStateWithNormalize(
		merged,
		max(m.cfg.PerModelConcurrency, 1),
		prevSlots,
		thresh,
		cooldown,
		snap.Version,
		digestHex,
		added,
		now.UTC(),
		normFn,
	)
	m.storeStateLocked(next)
	m.lastReloadErr = ""
	return m.statusLocked(), nil
}

func (m *routerBackendManager) reloadSnapshotFromDisk(now time.Time, dryRun bool) (RouterSnapshotStatus, error) {
	if m == nil {
		return RouterSnapshotStatus{}, errors.New("router backend is disabled")
	}
	snapPath, sigPath := m.snapshotPaths()
	if snapPath == "" {
		return m.status(), errors.New("router_backend.snapshot_path is not configured")
	}
	raw, err := readBoundedFile(snapPath, maxRouterSnapshotBytes)
	if err != nil {
		m.reloadMu.Lock()
		if !dryRun {
			m.lastReloadErr = err.Error()
		}
		m.reloadMu.Unlock()
		return m.status(), fmt.Errorf("read router snapshot: %w", err)
	}
	sigRaw, err := readBoundedFile(sigPath, maxRouterSnapshotSigBytes)
	if err != nil {
		m.reloadMu.Lock()
		if !dryRun {
			m.lastReloadErr = err.Error()
		}
		m.reloadMu.Unlock()
		return m.status(), fmt.Errorf("read router snapshot sig: %w", err)
	}
	return m.reloadSnapshotBytes(raw, sigRaw, now, dryRun)
}

func (m *routerBackendManager) status() RouterSnapshotStatus {
	if m == nil {
		return RouterSnapshotStatus{Enabled: false}
	}
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	return m.statusLocked()
}

func (m *routerBackendManager) statusLocked() RouterSnapshotStatus {
	st := m.state.Load()
	out := RouterSnapshotStatus{
		Enabled:   true,
		LastError: m.lastReloadErr,
	}
	if st != nil {
		out.SnapshotVersion = st.snapshotVersion
		out.SnapshotSHA256 = st.snapshotSHA256
		out.ModelsCount = len(st.ordered)
		out.DiscoveredCount = st.discoveredCount
		out.HiddenDuplicates = m.lastHiddenCount
		if !st.reloadedAt.IsZero() {
			out.ReloadedAt = st.reloadedAt.UTC().Format(time.RFC3339)
		}
	}
	return out
}

func (s *Server) invalidateDerivedRateCardCache() {
	if s == nil {
		return
	}
	s.rateCardDerivedMu.Lock()
	s.rateCardDerived = nil
	s.rateCardDerivedMu.Unlock()
}

// ReloadRouterBackendSnapshot reloads (or dry-run validates) the configured
// signed route snapshot and atomically swaps the live router state.
func (s *Server) ReloadRouterBackendSnapshot(dryRun bool) (RouterSnapshotStatus, error) {
	if s == nil || s.routerBackend == nil {
		return RouterSnapshotStatus{}, errors.New("router backend is disabled")
	}
	status, err := s.routerBackend.reloadSnapshotFromDisk(s.now().UTC(), dryRun)
	if err == nil && !dryRun {
		s.invalidateDerivedRateCardCache()
	}
	return status, err
}

// RouterBackendStatus returns the current router-backend snapshot and discovery
// status for operator health and admin endpoints.
func (s *Server) RouterBackendStatus() RouterSnapshotStatus {
	if s == nil || s.routerBackend == nil {
		return RouterSnapshotStatus{Enabled: false}
	}
	return s.routerBackend.status()
}

func (s *Server) handleRouterBackendStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.routerBackendStatusWithLoad())
}

// routerBackendLoadStatus is the operator status: the snapshot summary plus
// what is in use right now, so saturation is visible.
type routerBackendLoadStatus struct {
	RouterSnapshotStatus
	GlobalSlots RouterSlotUsage            `json:"global_slots"`
	ModelSlots  map[string]RouterSlotUsage `json:"model_slots,omitempty"`
	InFlight    map[string]int64           `json:"in_flight"`
}

func (s *Server) routerBackendStatusWithLoad() routerBackendLoadStatus {
	out := routerBackendLoadStatus{RouterSnapshotStatus: s.RouterBackendStatus(), InFlight: s.inflight.snapshot()}
	if s.routerBackend != nil {
		out.GlobalSlots, out.ModelSlots = s.routerBackend.slotUsage()
	}
	return out
}

func (s *Server) handleRouterBackendReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	dryRunRaw := strings.TrimSpace(r.URL.Query().Get("dry_run"))
	dryRun := dryRunRaw == "1" || strings.EqualFold(dryRunRaw, "true")
	status, err := s.ReloadRouterBackendSnapshot(dryRun)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"dry_run": dryRun,
		"router":  status,
	})
}
