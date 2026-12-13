package pool

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"sort"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-ehbp"
)

// ParseAndValidateEHBPKey decodes and validates a base64-encoded RFC 9458 EHBP
// public key configuration and confirms any claimed key fingerprint matches it.
func ParseAndValidateEHBPKey(configB64, claimedKeyID string) (string, []byte, error) {
	configB64 = strings.TrimSpace(configB64)
	if configB64 == "" {
		return "", nil, nil
	}
	if len(configB64) > 4096 {
		return "", nil, fmt.Errorf("ehbp_key_config exceeds maximum encoded length")
	}
	raw, err := base64.StdEncoding.DecodeString(configB64)
	if err != nil {
		return "", nil, fmt.Errorf("invalid base64 ehbp_key_config: %w", err)
	}
	parsedID, err := ehbp.UnmarshalPublicConfig(raw)
	if err != nil {
		return "", nil, fmt.Errorf("invalid ehbp_key_config: %w", err)
	}
	canonical, err := parsedID.MarshalConfig()
	if err != nil || !bytes.Equal(raw, canonical) {
		return "", nil, fmt.Errorf("ehbp_key_config must be canonical single-config RFC 9458 bytes")
	}
	fingerprint := ehbp.ConfigFingerprint(canonical)
	claimedKeyID = strings.TrimSpace(claimedKeyID)
	if claimedKeyID != "" && !strings.EqualFold(claimedKeyID, fingerprint) {
		return "", nil, fmt.Errorf("ehbp_key_id mismatch: got %q want %q", claimedKeyID, fingerprint)
	}
	return fingerprint, bytes.Clone(canonical), nil
}

// SetEHBPKey validates and records a provider session's active EHBP HPKE key configuration.
func (r *Registry) SetEHBPKey(providerID, assignedID, configB64, claimedKeyID string) (bool, error) {
	keyID, raw, err := ParseAndValidateEHBPKey(configB64, claimedKeyID)
	if err != nil {
		return false, err
	}
	if len(raw) == 0 {
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.providers[providerID]
	if p == nil || p.AssignedID != assignedID {
		return false, nil
	}
	if p.TEEAttestation != nil && !ehbpConfigDigestMatches(p.TEEAttestation, keyID, raw) {
		// The quote binds the previous key only; a rotated key is unattested
		// until the provider reconnects with evidence for it.
		p.TEEAttestation = nil
	}
	p.EHBPKeyID = keyID
	p.EHBPKeyConfig = raw
	return true, nil
}

// ResolveEHBPProvider returns the best eligible provider advertising an EHBP key
// configuration. When requestedKeyID is non-empty and eligible EHBP providers
// exist for the model with a different key, keyMismatch is returned true so the
// HTTP handler can answer 422 urn:ietf:params:ehbp:error:key-config.
func (r *Registry) ResolveEHBPProvider(modelID, requestedKeyID string) (provider Provider, found bool, keyMismatch bool) {
	return r.ResolveEHBPProviderExcluding(modelID, requestedKeyID, nil)
}

// ResolveEHBPProviderExcluding is ResolveEHBPProvider filtered to exclude
// buyer-owned providers (SPEC-002-R008 ownership fence).
func (r *Registry) ResolveEHBPProviderExcluding(modelID, requestedKeyID string, excludeProviderIDs map[string]bool) (provider Provider, found bool, keyMismatch bool) {
	modelID = strings.TrimSpace(modelID)
	requestedKeyID = strings.TrimSpace(requestedKeyID)
	candidates := r.EntrySnapshot()

	var matching []Provider
	var modelEHBPCount int
	for _, p := range candidates {
		if excludeProviderIDs[p.ProviderID] {
			continue
		}
		if !p.RoutingEligible() || !p.IsWSTunneled() || p.ModelAdmissionPoolID != "" || len(p.EHBPKeyConfig) == 0 || p.EHBPKeyID == "" {
			continue
		}
		if modelID != "" && !providerServesModelEntry(p, modelID) {
			continue
		}
		modelEHBPCount++
		if requestedKeyID != "" && !strings.EqualFold(p.EHBPKeyID, requestedKeyID) {
			continue
		}
		matching = append(matching, p)
	}
	if len(matching) == 0 {
		return Provider{}, false, requestedKeyID != "" && modelEHBPCount > 0
	}
	sort.SliceStable(matching, func(i, j int) bool {
		if matching[i].IsWSTunneled() != matching[j].IsWSTunneled() {
			return matching[i].IsWSTunneled()
		}
		if matching[i].SlotsFree != matching[j].SlotsFree {
			return matching[i].SlotsFree > matching[j].SlotsFree
		}
		if matching[i].ThroughputTPSEstimate != matching[j].ThroughputTPSEstimate {
			return matching[i].ThroughputTPSEstimate > matching[j].ThroughputTPSEstimate
		}
		return matching[i].AssignedID < matching[j].AssignedID
	})
	return matching[0], true, false
}

// ResolveListingEHBPProvider finds any in-service / listing-eligible provider's
// public EHBP key configuration for key discovery (allowing temporarily saturated
// providers to advertise their public key while idle ones are preferred).
func (r *Registry) ResolveListingEHBPProvider(modelID string) (Provider, bool) {
	return r.ResolveListingEHBPProviderExcluding(modelID, nil, "")
}

// ResolveListingEHBPProviderExcluding finds a listing-eligible WS-tunneled EHBP
// provider while honoring buyer ownership exclusions and an optional excluded key ID.
func (r *Registry) ResolveListingEHBPProviderExcluding(modelID string, excludeProviderIDs map[string]bool, excludeKeyID string) (Provider, bool) {
	excludeKeyID = strings.TrimSpace(excludeKeyID)
	effectiveExclude := excludeProviderIDs
	if excludeKeyID != "" {
		effectiveExclude = make(map[string]bool, len(excludeProviderIDs)+4)
		for k, v := range excludeProviderIDs {
			effectiveExclude[k] = v
		}
		for _, p := range r.EntrySnapshot() {
			if strings.EqualFold(strings.TrimSpace(p.EHBPKeyID), excludeKeyID) {
				effectiveExclude[p.ProviderID] = true
			}
		}
	}
	if p, ok, _ := r.ResolveEHBPProviderExcluding(modelID, "", effectiveExclude); ok {
		return p, true
	}
	modelID = strings.TrimSpace(modelID)
	candidates := r.EntrySnapshot()
	var fallback []Provider
	for _, p := range candidates {
		if effectiveExclude[p.ProviderID] {
			continue
		}
		// Same transport eligibility as dispatch: a non-tunneled provider's key could never be routed.
		if !p.ListingEligible() || !p.IsWSTunneled() || p.ModelAdmissionPoolID != "" || len(p.EHBPKeyConfig) == 0 || p.EHBPKeyID == "" {
			continue
		}
		if modelID != "" && !providerServesModelEntry(p, modelID) {
			continue
		}
		fallback = append(fallback, p)
	}
	if len(fallback) == 0 {
		return Provider{}, false
	}
	sort.SliceStable(fallback, func(i, j int) bool {
		if fallback[i].SlotsFree != fallback[j].SlotsFree {
			return fallback[i].SlotsFree > fallback[j].SlotsFree
		}
		return fallback[i].AssignedID < fallback[j].AssignedID
	})
	return fallback[0], true
}

func providerServesModelEntry(p Provider, modelID string) bool {
	// TEE models are served only by the gateway's TEE route: a -tee id on
	// either side never matches.
	if billing.IsTEEModelID(modelID) {
		return false
	}
	matches := func(advertised string) bool {
		advertised = strings.TrimSpace(advertised)
		return !billing.IsTEEModelID(advertised) && strings.EqualFold(advertised, modelID)
	}
	if p.ServedModelID != "" {
		return matches(p.ServedModelID)
	}
	if matches(p.ModelID) {
		return true
	}
	for _, supported := range p.SupportedModels {
		if matches(supported) {
			return true
		}
	}
	return false
}
