package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/MalibuAI/malibu-core/node/internal/jcs"
)

type catalogEnvelope struct {
	ReleaseID       string
	PolicyVersion   string
	CandidateSHA256 string
	SignerKeyID     string
	RowIdentity     string
}

func sha256FileHex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fetchCatalogEnvelope(ctx context.Context, coordinatorURL, modelID string) (catalogEnvelope, error) {
	base := strings.TrimRight(strings.TrimSpace(coordinatorURL), "/")
	if base == "" || strings.TrimSpace(modelID) == "" {
		return catalogEnvelope{}, fmt.Errorf("coordinator URL and model_id are required")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 10 * time.Second}
	relReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/v1/autotune-release", nil)
	if err != nil {
		return catalogEnvelope{}, err
	}
	relResp, err := client.Do(relReq)
	if err != nil {
		return catalogEnvelope{}, err
	}
	defer relResp.Body.Close()
	if relResp.StatusCode != http.StatusOK {
		return catalogEnvelope{}, fmt.Errorf("/v1/autotune-release status %d", relResp.StatusCode)
	}
	var releasePayload struct {
		ReleaseID     string `json:"release_id"`
		PolicyVersion string `json:"policy_version"`
		Feeds         map[string]struct {
			SHA256      string `json:"sha256"`
			SignerKeyID string `json:"signer_key_id"`
		} `json:"feeds"`
	}
	if err := json.NewDecoder(io.LimitReader(relResp.Body, 1<<20)).Decode(&releasePayload); err != nil {
		return catalogEnvelope{}, fmt.Errorf("decode /v1/autotune-release: %w", err)
	}
	candFeed := releasePayload.Feeds["autotune_candidates"]
	if releasePayload.ReleaseID == "" || releasePayload.PolicyVersion == "" || candFeed.SHA256 == "" || candFeed.SignerKeyID == "" {
		return catalogEnvelope{}, fmt.Errorf("incomplete /v1/autotune-release envelope")
	}

	candReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/v1/autotune-candidates", nil)
	if err != nil {
		return catalogEnvelope{}, err
	}
	candResp, err := client.Do(candReq)
	if err != nil {
		return catalogEnvelope{}, err
	}
	defer candResp.Body.Close()
	if candResp.StatusCode != http.StatusOK {
		return catalogEnvelope{}, fmt.Errorf("/v1/autotune-candidates status %d", candResp.StatusCode)
	}
	rawCandidates, err := io.ReadAll(io.LimitReader(candResp.Body, 8<<20))
	if err != nil {
		return catalogEnvelope{}, err
	}
	rowIdentity, err := computeCatalogRowIdentity(rawCandidates, releasePayload.PolicyVersion, modelID)
	if err != nil {
		return catalogEnvelope{}, err
	}
	return catalogEnvelope{
		ReleaseID:       releasePayload.ReleaseID,
		PolicyVersion:   releasePayload.PolicyVersion,
		CandidateSHA256: candFeed.SHA256,
		SignerKeyID:     candFeed.SignerKeyID,
		RowIdentity:     rowIdentity,
	}, nil
}

type catalogRow struct {
	ModelID          string `json:"model_id"`
	ModelRevision    string `json:"model_revision,omitempty"`
	ModelSHA256      string `json:"model_sha256,omitempty"`
	MinRAMGB         int    `json:"min_ram_gb"`
	MinBandwidthTier string `json:"min_bandwidth_tier"`
	BenchGate        struct {
		MinSustainedTPS float64 `json:"min_sustained_tps"`
		Max4KTTFTMS     int     `json:"max_4k_ttft_ms"`
	} `json:"bench_gate"`
	RuntimeStatus    string          `json:"runtime_status"`
	DraftCandidates  json.RawMessage `json:"draft_candidates,omitempty"`
	WorkloadProfiles json.RawMessage `json:"workload_profiles,omitempty"`
}

func computeCatalogRowIdentity(rawCandidates []byte, fallbackPolicyVersion, modelID string) (string, error) {
	var doc struct {
		PolicyVersion string                `json:"policy_version"`
		Rows          map[string]catalogRow `json:"rows"`
	}
	if err := json.Unmarshal(rawCandidates, &doc); err != nil {
		return "", fmt.Errorf("decode /v1/autotune-candidates: %w", err)
	}
	policyVersion := strings.TrimSpace(doc.PolicyVersion)
	if policyVersion == "" {
		policyVersion = strings.TrimSpace(fallbackPolicyVersion)
	}
	if policyVersion == "" {
		policyVersion = "legacy-spec-023"
	}

	normalized := strings.ToLower(strings.TrimSpace(modelID))
	key := ""
	var row catalogRow
	if r, ok := doc.Rows[normalized]; ok {
		key, row = normalized, r
	} else {
		var keys []string
		for k, r := range doc.Rows {
			if strings.ToLower(strings.TrimSpace(r.ModelID)) == normalized {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			for k, r := range doc.Rows {
				if normalizeCatalogAlias(k) == normalizeCatalogAlias(normalized) || normalizeCatalogAlias(r.ModelID) == normalizeCatalogAlias(normalized) {
					keys = append(keys, k)
				}
			}
		}
		if len(keys) == 0 {
			return "", fmt.Errorf("model %q not found in /v1/autotune-candidates", modelID)
		}
		sort.Slice(keys, func(i, j int) bool {
			li, lj := doc.Rows[keys[i]], doc.Rows[keys[j]]
			if li.MinRAMGB != lj.MinRAMGB {
				return li.MinRAMGB > lj.MinRAMGB
			}
			return keys[i] < keys[j]
		})
		key = keys[0]
		row = doc.Rows[key]
	}

	fields := []string{
		policyVersion,
		key,
		row.ModelID,
		row.ModelRevision,
		row.ModelSHA256,
		fmt.Sprintf("%d", row.MinRAMGB),
		row.MinBandwidthTier,
		fmt.Sprintf("%.6f", row.BenchGate.MinSustainedTPS),
		fmt.Sprintf("%d", row.BenchGate.Max4KTTFTMS),
		row.RuntimeStatus,
	}
	policyDigest, err := catalogRowPolicyDigest(row)
	if err != nil {
		return "", err
	}
	if policyDigest != "" {
		fields = append(fields, "policy:"+policyDigest)
	}
	var framed strings.Builder
	for i, field := range fields {
		if i > 0 {
			framed.WriteByte('|')
		}
		fmt.Fprintf(&framed, "%d:%s", len([]byte(field)), field)
	}
	sum := sha256.Sum256([]byte(framed.String()))
	return hex.EncodeToString(sum[:]), nil
}

func normalizeCatalogAlias(id string) string {
	s := strings.ToLower(strings.TrimSpace(id))
	s = strings.TrimSuffix(s, "-free")
	for _, suffix := range []string{"-4bit", "-8bit", "-mxfp4-q8"} {
		s = strings.TrimSuffix(s, suffix)
	}
	return s
}

type rowWorkloadRecommended struct {
	KVBits                   int     `json:"kv_bits"`
	MaxContextOverride       int     `json:"max_context_override"`
	MaxConcurrencyOverride   int     `json:"max_concurrency_override"`
	DraftModel               *string `json:"draft_model"`
	DraftModelArtifactSHA256 *string `json:"draft_model_artifact_sha256"`
	NumDraftTokens           *int    `json:"num_draft_tokens"`
}

type rowWorkloadGatePolicy struct {
	MinSamples           int      `json:"min_samples"`
	MaxP95TTFTMS         int      `json:"max_p95_ttft_ms"`
	MaxStopTokenLeakRate float64  `json:"max_stop_token_leak_rate"`
	MinMedianTPS         *float64 `json:"min_median_tps"`
}

type rowWorkloadMetrics struct {
	MedianTPS                *float64 `json:"median_tps"`
	P95TTFTMS                *float64 `json:"p95_ttft_ms"`
	StopTokenLeakRate        *float64 `json:"stop_token_leak_rate"`
	SpecDecodeAcceptanceRate *float64 `json:"spec_decode_acceptance_rate"`
	SampleCount              int      `json:"sample_count"`
}

type rowWorkloadProfile struct {
	Status          *string                 `json:"status"`
	NoWinnerReason  *string                 `json:"no_winner_reason"`
	Recommended     *rowWorkloadRecommended `json:"recommended"`
	GatePolicy      rowWorkloadGatePolicy   `json:"gate_policy"`
	ProfileMetrics  rowWorkloadMetrics      `json:"profile_metrics"`
	Source          string                  `json:"source"`
	CandidateSource *string                 `json:"candidate_source"`
}

func nullableFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func catalogRowPolicyDigest(row catalogRow) (string, error) {
	policy := make(map[string]any, 2)
	if len(row.DraftCandidates) > 0 && string(row.DraftCandidates) != "null" {
		var candidates []struct {
			DraftModel               string `json:"draft_model"`
			DraftModelArtifactSHA256 string `json:"draft_model_artifact_sha256"`
		}
		if err := json.Unmarshal(row.DraftCandidates, &candidates); err != nil {
			return "", fmt.Errorf("decode draft_candidates: %w", err)
		}
		items := make([]any, 0, len(candidates))
		for _, c := range candidates {
			items = append(items, map[string]any{
				"draft_model":                 c.DraftModel,
				"draft_model_artifact_sha256": c.DraftModelArtifactSHA256,
			})
		}
		policy["draft_candidates"] = items
	}
	if len(row.WorkloadProfiles) > 0 && string(row.WorkloadProfiles) != "null" {
		var profiles map[string]map[string]rowWorkloadProfile
		if err := json.Unmarshal(row.WorkloadProfiles, &profiles); err != nil {
			return "", fmt.Errorf("decode workload_profiles: %w", err)
		}
		if profiles != nil {
			workloads := make(map[string]any, len(profiles))
			for w, tiers := range profiles {
				canonicalTiers := make(map[string]any, len(tiers))
				for tier, profile := range tiers {
					value := map[string]any{
						"gate_policy": map[string]any{
							"min_samples":              profile.GatePolicy.MinSamples,
							"max_p95_ttft_ms":          profile.GatePolicy.MaxP95TTFTMS,
							"max_stop_token_leak_rate": profile.GatePolicy.MaxStopTokenLeakRate,
							"min_median_tps":           nullableFloat(profile.GatePolicy.MinMedianTPS),
						},
						"profile_metrics": map[string]any{
							"median_tps":                  nullableFloat(profile.ProfileMetrics.MedianTPS),
							"p95_ttft_ms":                 nullableFloat(profile.ProfileMetrics.P95TTFTMS),
							"stop_token_leak_rate":        nullableFloat(profile.ProfileMetrics.StopTokenLeakRate),
							"spec_decode_acceptance_rate": nullableFloat(profile.ProfileMetrics.SpecDecodeAcceptanceRate),
							"sample_count":                profile.ProfileMetrics.SampleCount,
						},
						"source": profile.Source,
					}
					if profile.Status != nil {
						value["status"] = *profile.Status
					}
					if profile.NoWinnerReason != nil {
						value["no_winner_reason"] = *profile.NoWinnerReason
					}
					if profile.CandidateSource != nil {
						value["candidate_source"] = *profile.CandidateSource
					}
					if profile.Recommended != nil {
						rec := map[string]any{
							"kv_bits":                  profile.Recommended.KVBits,
							"max_context_override":     profile.Recommended.MaxContextOverride,
							"max_concurrency_override": profile.Recommended.MaxConcurrencyOverride,
						}
						if profile.Recommended.DraftModel != nil {
							rec["draft_model"] = *profile.Recommended.DraftModel
						}
						if profile.Recommended.DraftModelArtifactSHA256 != nil {
							rec["draft_model_artifact_sha256"] = *profile.Recommended.DraftModelArtifactSHA256
						}
						if profile.Recommended.NumDraftTokens != nil {
							rec["num_draft_tokens"] = *profile.Recommended.NumDraftTokens
						}
						value["recommended"] = rec
					}
					canonicalTiers[tier] = value
				}
				workloads[w] = canonicalTiers
			}
			policy["workload_profiles"] = workloads
		}
	}
	if len(policy) == 0 {
		return "", nil
	}
	digest, _, err := jcs.CanonicalSHA256Hex(policy)
	return digest, err
}
