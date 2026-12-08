package ws

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/artifactidentity"
	"github.com/augstar/macprovider-coordinator/internal/autotune"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/modelidentity"
	"github.com/augstar/macprovider-coordinator/internal/onboarding"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/rs/zerolog"
)

type fakeVerifiedHWProfiles struct {
	profiles map[string]onboarding.VerifiedHardwareProfile
}

func (f *fakeVerifiedHWProfiles) LookupVerifiedHardwareProfile(_ context.Context, providerID string) (onboarding.VerifiedHardwareProfile, bool, error) {
	p, ok := f.profiles[providerID]
	return p, ok, nil
}

func newNVIDIALoopbackGateTestServer(t *testing.T, catalogJSON string, members []artifactidentity.Member, profiles map[string]onboarding.VerifiedHardwareProfile) (*Server, *autotune.Catalog, string) {
	t.Helper()
	catalog, err := autotune.ParseCatalog([]byte(catalogJSON))
	if err != nil {
		t.Fatalf("ParseCatalog: %v", err)
	}
	catalog.SignerKeyID = "k1"
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	index, err := artifactidentity.New(artifactidentity.Provenance{
		FeedSHA256:             strings.Repeat("a", 64),
		SignerKeyID:            "k1",
		ReleaseID:              catalog.Version,
		CandidateCatalogSHA256: catalog.SHA256,
		FeedGeneratedAt:        now.Add(-time.Hour),
	}, members)
	if err != nil {
		t.Fatalf("artifactidentity.New: %v", err)
	}
	cfg := config.Default()
	cfg.ProofOfWeights.RequireAutotuneHelloGate = true
	cfg.Tier2.ObserveEnabled = true
	cfg.Tier2.RequireHashVerified = true
	registry := pool.NewRegistry(nil)
	s := NewServer(
		cfg,
		registry,
		zerolog.Nop(),
		WithAutotuneCatalog(catalog),
		WithAutotuneCatalogEnforcement(true, time.Time{}),
		WithArtifactIdentitySets(map[string]*artifactidentity.Index{catalog.SHA256: index}),
		WithVerifiedHardwareProfileChecker(&fakeVerifiedHWProfiles{profiles: profiles}),
	)
	s.now = func() time.Time { return now }
	rowID, _ := catalog.RowIdentity("small")
	return s, catalog, rowID
}

func TestCheckAutotuneHelloGate_VerifiedNVIDIALoopback(t *testing.T) {
	const primaryHash = "3975387f249977e5e8bfb7ed0d352f8258ac3d630f961ce1dd952f428ee7216a"
	ggufHash := strings.Repeat("c", 64)
	catalogJSON := `{
		"version":"test-nv-1",
		"policy_version":"pol-1",
		"generated_at":"2026-09-10T00:00:00Z",
		"source":"operator_curated_autotune_candidate_catalog",
		"rows":{"small":{
			"model_id":"model-a",
			"model_revision":"rev-a",
			"model_sha256":"` + primaryHash + `",
			"min_ram_gb":16,
			"min_bandwidth_tier":"C",
			"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},
			"runtime_status":"recommendable"
		}}
	}`
	members := []artifactidentity.Member{
		{ModelKey: "small", ModelID: "model-a", ArtifactID: "mlx-4bit", HashAlgorithm: modelidentity.SnapshotManifestV1, Hash: primaryHash, IsPrimary: true, RuntimeStatus: "recommendable", AllowedRuntimeSources: "mlx_cache"},
		{ModelKey: "small", ModelID: "model-a", ArtifactID: "gguf-q4", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufHash, RuntimeStatus: "recommendable", AllowedRuntimeSources: "llamacpp_loopback"},
	}

	profiles := map[string]onboarding.VerifiedHardwareProfile{
		"nv-verified": {
			ProviderID:      "nv-verified",
			ChipNormalized:  "nvidia rtx 4090",
			UnifiedMemoryGB: 24,
			Verified:        true,
		},
		"nv-small-vram": {
			ProviderID:      "nv-small-vram",
			ChipNormalized:  "nvidia rtx 3060",
			UnifiedMemoryGB: 8,
			Verified:        true,
		},
		"nv-unverified": {
			ProviderID:      "nv-unverified",
			ChipNormalized:  "nvidia rtx 4090",
			UnifiedMemoryGB: 24,
			Verified:        false,
		},
		"apple-verified": {
			ProviderID:      "apple-verified",
			ChipNormalized:  "apple m4 max",
			UnifiedMemoryGB: 64,
			Verified:        true,
		},
	}

	srv, catalog, rowID := newNVIDIALoopbackGateTestServer(t, catalogJSON, members, profiles)
	baseHello := func(pid string) Hello {
		return Hello{
			Type:                   "hello",
			Version:                1,
			ProviderID:             pid,
			Hostname:               "host-" + pid,
			ModelID:                "model-a",
			ModelHash:              ggufHash,
			ModelHashAlgorithm:     modelidentity.GGUFFileV1,
			RuntimeSource:          "llamacpp_loopback",
			RAMGB:                  24,
			MaxContextTokens:       32768,
			MaxConcurrency:         4,
			BinaryVersion:          "0.2.0",
			CatalogReleaseID:       catalog.Version,
			CatalogPolicyVersion:   catalog.PolicyVersion,
			CandidateCatalogSHA256: catalog.SHA256,
			CatalogSignerKeyID:     "k1",
			CandidateRowIdentity:   rowID,
		}
	}

	admitWithPipe := func(h Hello) (*pool.Provider, bool) {
		serverConn, peerConn := net.Pipe()
		go func() {
			_, _ = io.Copy(io.Discard, peerConn)
			_ = peerConn.Close()
		}()
		t.Cleanup(func() { _ = serverConn.Close() })
		return srv.prepareProviderAdmission(serverConn, providerAuth{validated: true, providerID: h.ProviderID}, h)
	}

	// 1. Positive: verified NVIDIA llamacpp_loopback with valid GGUF identity bypasses sandbox.
	entry, ok := admitWithPipe(baseHello("nv-verified"))
	if !ok {
		t.Fatal("expected prepareProviderAdmission to succeed for verified NVIDIA")
	}
	if entry.AdmissionSandboxed || !entry.VerifiedNVIDIALoopback || entry.AdmissionCeilingExcluded {
		t.Fatalf("expected non-sandboxed verified NVIDIA loopback, got sandboxed=%v verifiedNV=%v ceilingExcluded=%v", entry.AdmissionSandboxed, entry.VerifiedNVIDIALoopback, entry.AdmissionCeilingExcluded)
	}
	if !entry.RoutingEligible() || !entry.ServingCapable() {
		t.Fatalf("expected verified NVIDIA entry RoutingEligible & ServingCapable, got routing=%v serving=%v", entry.RoutingEligible(), entry.ServingCapable())
	}

	// Register entry + session cleanly and verify trust sweep marks it stale if DB flips verified=false!
	if _, ok := srv.pool.Register(entry, nil); !ok {
		t.Fatal("register failed")
	}
	srv.sessions.Store(sessionKey(entry.ProviderID, entry.AssignedID), &providerSession{
		providerID: entry.ProviderID,
		assignedID: entry.AssignedID,
	})
	profiles["nv-verified"] = onboarding.VerifiedHardwareProfile{
		ProviderID:      "nv-verified",
		ChipNormalized:  "nvidia rtx 4090",
		UnifiedMemoryGB: 24,
		Verified:        false,
	}
	srv.runAdmissionEvidenceRevalidationSweep()
	afterRevoke, ok := srv.pool.Resolve("nv-verified", entry.AssignedID)
	if !ok || !afterRevoke.AdmissionEvidenceStale || afterRevoke.RoutingEligible() {
		t.Fatalf("expected stale exclusion after verified=false revoke, got ok=%v stale=%v routable=%v", ok, afterRevoke.AdmissionEvidenceStale, afterRevoke.RoutingEligible())
	}

	// Restore verified=true -> clears stale flag cleanly; verify heartbeat hash drift still fails RoutingEligible!
	profiles["nv-verified"] = onboarding.VerifiedHardwareProfile{
		ProviderID:      "nv-verified",
		ChipNormalized:  "nvidia rtx 4090",
		UnifiedMemoryGB: 24,
		Verified:        true,
	}
	srv.runAdmissionEvidenceRevalidationSweep()
	afterRestore, _ := srv.pool.Resolve("nv-verified", entry.AssignedID)
	if afterRestore.AdmissionEvidenceStale || !afterRestore.RoutingEligible() {
		t.Fatalf("expected restored routing eligibility, got stale=%v routable=%v", afterRestore.AdmissionEvidenceStale, afterRestore.RoutingEligible())
	}
	afterDrift := afterRestore
	afterDrift.ModelHash = strings.Repeat("9", 64)
	afterDrift.HashStatus = pool.HashStatusMismatch
	if afterDrift.RoutingEligible() || afterDrift.ServingCapable() {
		t.Fatal("expected drifted model hash on VerifiedNVIDIALoopback to fail RoutingEligible & ServingCapable")
	}

	// 2. Negative cases: EVERY invalid/unverified configuration stays strictly sandboxed and non-routable.
	negatives := []struct {
		name   string
		mutate func(*Hello)
	}{
		{"unverified_pg_profile", func(h *Hello) { h.ProviderID = "nv-unverified" }},
		{"missing_pg_profile", func(h *Hello) { h.ProviderID = "nv-missing" }},
		{"apple_silicon_profile", func(h *Hello) { h.ProviderID = "apple-verified" }},
		{"insufficient_vram", func(h *Hello) { h.ProviderID = "nv-small-vram" }},
		{"wrong_runtime_ollama", func(h *Hello) { h.RuntimeSource = "ollama_loopback" }},
		{"wrong_gguf_hash", func(h *Hello) { h.ModelHash = strings.Repeat("d", 64) }},
		{"non_gguf_algorithm", func(h *Hello) {
			h.ModelHash = primaryHash
			h.ModelHashAlgorithm = modelidentity.SnapshotManifestV1
		}},
	}
	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			h := baseHello("nv-verified")
			tc.mutate(&h)
			negEntry, ok := admitWithPipe(h)
			if !ok {
				// Hard-rejected invalid model hash (e.g. non-cataloged mismatch) also satisfies negative gate.
				return
			}
			if !negEntry.AdmissionSandboxed || negEntry.VerifiedNVIDIALoopback || negEntry.RoutingEligible() {
				t.Fatalf("%s must stay sandboxed & non-routable: sandboxed=%v verifiedNV=%v routable=%v", tc.name, negEntry.AdmissionSandboxed, negEntry.VerifiedNVIDIALoopback, negEntry.RoutingEligible())
			}
		})
	}
}
