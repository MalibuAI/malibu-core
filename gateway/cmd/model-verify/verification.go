package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var claimsSHA256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// claimsDoc is every registry claim a live probe run vouches for. Changing
// any of these values invalidates an existing [verification] block.
type claimsDoc struct {
	ID              string       `json:"id"`
	Aliases         []string     `json:"aliases"`
	ContextWindow   int          `json:"context_window"`
	MaxOutputTokens int64        `json:"max_output_tokens"`
	TrustTier       string       `json:"trust_tier"`
	Status          string       `json:"status"`
	Uncensored      bool         `json:"uncensored"`
	Capabilities    Capabilities `json:"capabilities"`
	MaxPromptTokens int          `json:"max_prompt_tokens"`
}

// ClaimsSHA256 is the hex SHA-256 of the canonical JSON of a model's claims.
func ClaimsSHA256(m Model) string {
	caps := m.Capabilities
	caps.SupportedReasoningEfforts = append([]string{}, caps.SupportedReasoningEfforts...)
	if caps.ReasoningEffortMap == nil {
		caps.ReasoningEffortMap = map[string]string{}
	}
	raw, err := json.Marshal(claimsDoc{
		ID:              m.ID,
		Aliases:         append([]string{}, m.Aliases...),
		ContextWindow:   m.ContextWindow,
		MaxOutputTokens: m.MaxOutputTokens,
		TrustTier:       m.TrustTier,
		Status:          m.Status,
		Uncensored:      m.Uncensored,
		Capabilities:    caps,
		MaxPromptTokens: m.MaxPromptTokens(),
	})
	if err != nil {
		panic(err) // only plain values; cannot fail
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// stripVerificationBlock removes an existing [verification] table so a fresh
// one can be appended. The block must be the last table in the file.
func stripVerificationBlock(content string) (string, error) {
	lines := strings.Split(content, "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "[verification]" {
			start = i
			break
		}
	}
	if start < 0 {
		return strings.TrimRight(content, "\n") + "\n", nil
	}
	for _, l := range lines[start+1:] {
		if strings.HasPrefix(strings.TrimSpace(l), "[") {
			return "", errors.New("[verification] must be the last table in the file")
		}
	}
	return strings.TrimRight(strings.Join(lines[:start], "\n"), "\n") + "\n", nil
}

// StampVerification writes [verification] blocks for models that passed in a
// probe report whose claims hash still matches the registry. It returns the
// ids it stamped and the ids it refused.
func StampVerification(root string, reg *Registry, reportRaw []byte, runURL string) (stamped, refused []string, err error) {
	if !evidenceURLRe.MatchString(runURL) {
		return nil, nil, errors.New("-stamp-run-url must be a MalibuAI/malibu-core GitHub Actions run URL")
	}
	var rep probeReport
	if err := json.Unmarshal(reportRaw, &rep); err != nil {
		return nil, nil, fmt.Errorf("probe report decode: %w", err)
	}
	if rep.SchemaVersion != probeReportSchema {
		return nil, nil, fmt.Errorf("probe report schema %q != %q", rep.SchemaVersion, probeReportSchema)
	}
	finished, err := time.Parse(time.RFC3339, rep.FinishedAt)
	if err != nil {
		return nil, nil, fmt.Errorf("probe report finished_at: %w", err)
	}
	byID := map[string]Model{}
	for _, m := range reg.Models {
		byID[m.ID] = m
	}
	for _, r := range rep.Models {
		m, ok := byID[r.ID]
		if !ok || r.Result != resultPass {
			continue
		}
		// TEE models are probed only for the EHBP-only gate, not their
		// capability claims, so a pass is not verification evidence.
		if m.TrustTier == trustTierTEE || r.ClaimsSHA256 != ClaimsSHA256(m) {
			refused = append(refused, r.ID)
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(registryDir), filepath.FromSlash(m.RelPath))
		raw, err := readBounded(p)
		if err != nil {
			return stamped, refused, err
		}
		body, err := stripVerificationBlock(string(raw))
		if err != nil {
			return stamped, refused, fmt.Errorf("%s: %w", m.RelPath, err)
		}
		body += fmt.Sprintf("\n[verification]\nverified_at = %q\nprobe_evidence = %q\nclaims_sha256 = %q\n",
			finished.UTC().Format(time.RFC3339), runURL, r.ClaimsSHA256)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return stamped, refused, err
		}
		stamped = append(stamped, r.ID)
	}
	return stamped, refused, nil
}
