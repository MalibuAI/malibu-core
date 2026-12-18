package buyer

import (
	"fmt"
	"math"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/artifactidentity"
)

// BuildArtifactIdentityIndex derives the SPEC-010 v1.7 R007 expected-identity
// set from feeds LoadAutotuneFeeds already authenticated and release-bound:
// every `verified` artifact of a `listed`/`recommendable` candidate row,
// keyed by its globally unique (hash_algorithm, hash) pair, with the feed's
// provenance (exact feed digest, authenticated signer, release id, and the
// candidate-catalog digest it is bound to). A rate-card-bound (four-feed)
// release yields nil: every consumer then keeps the v1.6 primary-only path.
// ArtifactIdentitySets is the identity set of every retained release, keyed by
// the release's candidate-catalog body digest (SPEC-010-R004 v1.8): a session
// resolves artifact-derived identity only in the set of its OWN admitted
// release, so a scheduled catalog re-stamp — which retains the previous
// release as compatible — changes nothing for live sessions.
type ArtifactIdentitySets map[string]*artifactidentity.Index

// BuildArtifactIdentitySets builds the current release's set and one set per
// retained previous release that carries an artifact feed; a release without
// one contributes no set (primary-row path only). A current-release build
// error is fatal; a previous release's is logged by the caller and skipped,
// so a bad retained feed never blocks the current release.
func BuildArtifactIdentitySets(current AutotuneFeeds, previous []AutotuneFeeds) (ArtifactIdentitySets, []error) {
	sets := ArtifactIdentitySets{}
	var errs []error
	index, err := BuildArtifactIdentityIndex(current)
	if err != nil {
		return nil, []error{err}
	}
	if index != nil {
		sets[index.Provenance().CandidateCatalogSHA256] = index
	}
	for _, feeds := range previous {
		prev, err := BuildArtifactIdentityIndex(feeds)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prev == nil {
			continue
		}
		sha := prev.Provenance().CandidateCatalogSHA256
		if _, dup := sets[sha]; !dup {
			sets[sha] = prev
		}
	}
	return sets, errs
}

func BuildArtifactIdentityIndex(feeds AutotuneFeeds) (*artifactidentity.Index, error) {
	if !feeds.catalogArtifactsEnabled() {
		return nil, nil
	}
	var feed catalogArtifactsFeed
	if err := decodeStrictJSON(feeds.CatalogArtifactsJSON, &feed); err != nil {
		return nil, fmt.Errorf("artifact identity index: %w", err)
	}
	var catalog candidateCatalogFeed
	if err := decodeStrictJSON(feeds.AutotuneCandidatesJSON, &catalog); err != nil {
		return nil, fmt.Errorf("artifact identity index: candidate catalog: %w", err)
	}
	if feed.CandidateCatalogSHA256 != feeds.AutotuneCandidatesVerification.SHA256 {
		return nil, fmt.Errorf("artifact identity index: feed is bound to candidate catalog %q, served catalog is %q", feed.CandidateCatalogSHA256, feeds.AutotuneCandidatesVerification.SHA256)
	}
	var members, blocked []artifactidentity.Member
	for _, key := range sortedKeys(feed.Models) {
		row, ok := catalog.Rows[key]
		if !ok {
			continue
		}
		// SPEC-042-R015 / SPEC-032-R004 (#1816 freeze audit R1 S-H4): every
		// artifact of a blocked row, verified or not, is kept as a deny
		// pair so a pool entry can never readmit or keep it.
		// A content-rule breach (an uncensored/abliterated/heretic artifact
		// under a base model_id, or the reverse) is denied like an artifact
		// of a blocked row, whatever the row's or the artifact's status.
		model := feed.Models[key]
		contentDenied := map[string]bool{}
		for _, artifactID := range sortedKeys(model.Artifacts) {
			entry := model.Artifacts[artifactID]
			if validateUncensoredWeightSeparation(key, artifactID, entry) != nil {
				contentDenied[artifactID] = true
				if row.RuntimeStatus != "blocked" {
					blocked = append(blocked, artifactidentity.Member{ModelKey: key, ArtifactID: artifactID, HashAlgorithm: entry.HashAlgorithm, Hash: entry.Hash})
				}
			}
		}
		if row.RuntimeStatus == "blocked" {
			for _, artifactID := range sortedKeys(model.Artifacts) {
				entry := model.Artifacts[artifactID]
				blocked = append(blocked, artifactidentity.Member{ModelKey: key, ArtifactID: artifactID, HashAlgorithm: entry.HashAlgorithm, Hash: entry.Hash})
			}
			continue
		}
		// SPEC-010-R007(b): an artifact of a `candidate` or `blocked` row is
		// never an expected identity, whatever its own status says.
		if row.RuntimeStatus != "listed" && row.RuntimeStatus != "recommendable" {
			continue
		}
		for _, artifactID := range sortedKeys(model.Artifacts) {
			entry := model.Artifacts[artifactID]
			if entry.VerificationStatus != "verified" || contentDenied[artifactID] {
				continue
			}
			// validateCatalogArtifactEntry already enforces min_ram_gb in
			// (0, artifactMinRAMGBMax] on every feed load. Keep index
			// construction fail-closed per-member (MinRAMGB=0) rather than
			// failing the entire feed so a single malformed non-NVIDIA entry
			// cannot take down admission for unrelated providers while NVIDIA
			// loopback admission/revalidation still fail closed on MinRAMGB<=0.
			minRAMGB := 0
			memSource := entry.MinRAMGB
			if entry.MinMemoryGB != nil {
				memSource = entry.MinMemoryGB
			}
			if memSource != nil && !math.IsNaN(*memSource) && !math.IsInf(*memSource, 0) && *memSource > 0 && *memSource <= artifactMinRAMGBMax {
				minRAMGB = int(math.Ceil(*memSource))
			}
			maxCtx := 0
			if entry.MaxContextTokens != nil && *entry.MaxContextTokens > 0 {
				maxCtx = *entry.MaxContextTokens
			}
			members = append(members, artifactidentity.Member{
				ModelKey:             key,
				ModelID:              strings.ToLower(strings.TrimSpace(row.ModelID)),
				ArtifactID:           artifactID,
				HashAlgorithm:        entry.HashAlgorithm,
				Hash:                 entry.Hash,
				IsPrimary:            artifactID == model.PrimaryArtifactID,
				RuntimeStatus:        row.RuntimeStatus,
				MinRAMGB:             minRAMGB,
				MaxContextTokens:     maxCtx,
				MinComputeCapability: entry.MinComputeCapability.value,
				KVCacheDType:         entry.KVCacheDType.value,
				// SPEC-047-R001 v0.1.5 offer-time admissibility and R003(ii).
				AllowedRuntimeSources: artifactidentity.JoinRuntimeSources(entry.AllowedRuntimeSources),
			})
		}
	}
	return artifactidentity.NewWithBlocked(artifactidentity.Provenance{
		FeedSHA256:             feeds.CatalogArtifactsVerification.SHA256,
		SignerKeyID:            feeds.CatalogArtifactsVerification.KeyID,
		ReleaseID:              feed.ReleaseID,
		CandidateCatalogSHA256: feed.CandidateCatalogSHA256,
		FeedGeneratedAt:        feeds.CatalogArtifactsVerification.GeneratedAt,
	}, members, blocked)
}
