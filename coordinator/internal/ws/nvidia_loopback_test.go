package ws

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/artifactidentity"
	"github.com/augstar/macprovider-coordinator/internal/autotune"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/modelidentity"
	"github.com/augstar/macprovider-coordinator/internal/onboarding"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/tier2"
	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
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
		{ModelKey: "small", ModelID: "model-a", ArtifactID: "mlx-4bit", HashAlgorithm: modelidentity.SnapshotManifestV1, Hash: primaryHash, IsPrimary: true, RuntimeStatus: "recommendable", MinRAMGB: 16, AllowedRuntimeSources: "mlx_cache"},
		{ModelKey: "small", ModelID: "model-a", ArtifactID: "gguf-q4", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufHash, RuntimeStatus: "recommendable", MinRAMGB: 16, AllowedRuntimeSources: "llamacpp_loopback"},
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

func TestVerifiedNVIDIALoopback_GateOffEnforcementSweepReloadAndWarmModels(t *testing.T) {
	const (
		hashA = "3975387f249977e5e8bfb7ed0d352f8258ac3d630f961ce1dd952f428ee7216a"
		hashB = "4975387f249977e5e8bfb7ed0d352f8258ac3d630f961ce1dd952f428ee7216b"
	)
	ggufA := strings.Repeat("c", 64)
	ggufB := strings.Repeat("d", 64)
	catalogJSON := `{
		"version":"test-nv-warm-1",
		"policy_version":"pol-1",
		"generated_at":"2026-09-10T00:00:00Z",
		"source":"operator_curated_autotune_candidate_catalog",
		"rows":{
			"small":{
				"model_id":"model-a",
				"model_revision":"rev-a",
				"model_sha256":"` + hashA + `",
				"min_ram_gb":16,
				"min_bandwidth_tier":"C",
				"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},
				"runtime_status":"recommendable"
			},
			"large":{
				"model_id":"model-b",
				"model_revision":"rev-b",
				"model_sha256":"` + hashB + `",
				"min_ram_gb":32,
				"min_bandwidth_tier":"C",
				"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},
				"runtime_status":"recommendable"
			}
		}
	}`
	members := []artifactidentity.Member{
		{ModelKey: "small", ModelID: "model-a", ArtifactID: "gguf-a", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufA, RuntimeStatus: "recommendable", MinRAMGB: 16, AllowedRuntimeSources: "llamacpp_loopback"},
		{ModelKey: "large", ModelID: "model-b", ArtifactID: "gguf-b", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufB, RuntimeStatus: "recommendable", MinRAMGB: 32, AllowedRuntimeSources: "llamacpp_loopback"},
	}
	profiles := map[string]onboarding.VerifiedHardwareProfile{
		"nv-24g": {
			ProviderID:      "nv-24g",
			ChipNormalized:  "nvidia rtx 4090",
			UnifiedMemoryGB: 24,
			Verified:        true,
		},
		"nv-unverified": {
			ProviderID:      "nv-unverified",
			ChipNormalized:  "nvidia rtx 4090",
			UnifiedMemoryGB: 24,
			Verified:        false,
		},
	}

	srv, catalog, rowID := newNVIDIALoopbackGateTestServer(t, catalogJSON, members, profiles)
	// Disable strict autotune hello gate: verified NVIDIA and unverified
	// llamacpp_loopback enforcement must still run unconditionally when
	// verifiedHardwareProfiles + catalog are wired.
	cfgOff := srv.proofOfWeightsConfig()
	cfgOff.RequireAutotuneHelloGate = false
	srv.SetProofOfWeightsConfig(cfgOff)

	admitWithPipe := func(h Hello) (*pool.Provider, bool) {
		serverConn, peerConn := net.Pipe()
		go func() {
			_, _ = io.Copy(io.Discard, peerConn)
			_ = peerConn.Close()
		}()
		t.Cleanup(func() { _ = serverConn.Close() })
		return srv.prepareProviderAdmission(serverConn, providerAuth{validated: true, providerID: h.ProviderID}, h)
	}

	// 1. Unverified llamacpp_loopback stays strictly sandboxed even when RequireAutotuneHelloGate == false.
	unverEntry, ok := admitWithPipe(Hello{
		Type: "hello", Version: 1, ProviderID: "nv-unverified", Hostname: "h-unver",
		ModelID: "model-a", ModelHash: ggufA, ModelHashAlgorithm: modelidentity.GGUFFileV1,
		RuntimeSource: "llamacpp_loopback", RAMGB: 24, MaxContextTokens: 32768, MaxConcurrency: 2, BinaryVersion: "0.2.0",
		CatalogReleaseID: catalog.Version, CatalogPolicyVersion: catalog.PolicyVersion,
		CandidateCatalogSHA256: catalog.SHA256, CatalogSignerKeyID: "k1", CandidateRowIdentity: rowID,
	})
	if !ok || !unverEntry.AdmissionSandboxed || unverEntry.VerifiedNVIDIALoopback || unverEntry.RoutingEligible() {
		t.Fatalf("unverified llamacpp_loopback with gate=false must be sandboxed: ok=%v sandboxed=%v verifiedNV=%v routable=%v", ok, unverEntry.AdmissionSandboxed, unverEntry.VerifiedNVIDIALoopback, unverEntry.RoutingEligible())
	}

	// 2. Verified NVIDIA enters routable when gate=false, and trust sweep + ceiling reload enforce caps.
	verEntry, ok := admitWithPipe(Hello{
		Type: "hello", Version: 1, ProviderID: "nv-24g", Hostname: "h-24g",
		ModelID: "model-a", ModelHash: ggufA, ModelHashAlgorithm: modelidentity.GGUFFileV1,
		RuntimeSource: "llamacpp_loopback", RAMGB: 24, MaxContextTokens: 32768, MaxConcurrency: 2, BinaryVersion: "0.2.0",
		CatalogReleaseID: catalog.Version, CatalogPolicyVersion: catalog.PolicyVersion,
		CandidateCatalogSHA256: catalog.SHA256, CatalogSignerKeyID: "k1", CandidateRowIdentity: rowID,
	})
	if !ok || verEntry.AdmissionSandboxed || !verEntry.VerifiedNVIDIALoopback || !verEntry.RoutingEligible() {
		t.Fatalf("verified NVIDIA with gate=false must be routable: ok=%v sandboxed=%v verifiedNV=%v routable=%v", ok, verEntry.AdmissionSandboxed, verEntry.VerifiedNVIDIALoopback, verEntry.RoutingEligible())
	}
	if _, ok := srv.pool.Register(verEntry, nil); !ok {
		t.Fatal("register nv-24g failed")
	}
	srv.sessions.Store(sessionKey(verEntry.ProviderID, verEntry.AssignedID), &providerSession{
		providerID: verEntry.ProviderID,
		assignedID: verEntry.AssignedID,
	})

	// Sweep must still detect verified=false when RequireAutotuneHelloGate == false.
	profiles["nv-24g"] = onboarding.VerifiedHardwareProfile{ProviderID: "nv-24g", ChipNormalized: "nvidia rtx 4090", UnifiedMemoryGB: 24, Verified: false}
	srv.runAdmissionEvidenceRevalidationSweep()
	afterRevoke, _ := srv.pool.Resolve("nv-24g", verEntry.AssignedID)
	if !afterRevoke.AdmissionEvidenceStale || afterRevoke.RoutingEligible() {
		t.Fatalf("gate-off trust sweep must mark revoked NVIDIA profile stale: stale=%v routable=%v", afterRevoke.AdmissionEvidenceStale, afterRevoke.RoutingEligible())
	}
	// Reloading gate=false must NOT clear stale flag on VerifiedNVIDIALoopback.
	srv.SetProofOfWeightsConfig(cfgOff)
	afterReload, _ := srv.pool.Resolve("nv-24g", verEntry.AssignedID)
	if !afterReload.AdmissionEvidenceStale || afterReload.RoutingEligible() {
		t.Fatalf("SetProofOfWeightsConfig(false) cleared stale flag on VerifiedNVIDIALoopback: stale=%v routable=%v", afterReload.AdmissionEvidenceStale, afterReload.RoutingEligible())
	}
	profiles["nv-24g"] = onboarding.VerifiedHardwareProfile{ProviderID: "nv-24g", ChipNormalized: "nvidia rtx 4090", UnifiedMemoryGB: 24, Verified: true}
	srv.runAdmissionEvidenceRevalidationSweep()

	// 3. Heartbeat switching ModelID + GGUF artifact above 24 GB VRAM (model-b = 32 GB) excludes even when gate=false.
	drifted := afterReload
	drifted.ModelID = "model-b"
	drifted.ModelHash = ggufB
	drifted.ArtifactIdentity = &artifactidentity.Binding{
		Member:     members[1],
		Provenance: afterReload.ArtifactIdentity.Provenance,
	}
	drifted.AdmissionEvidenceStale = false
	srv.applyAdmissionCeilingRouteExclusion(&drifted, "heartbeat")
	if !drifted.AdmissionCeilingExcluded {
		t.Fatal("applyAdmissionCeilingRouteExclusion with gate=false must exclude VerifiedNVIDIALoopback exceeding VRAM")
	}
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), drifted); !stale || reason != "nvidia_model_exceeds_verified_vram" {
		t.Fatalf("verifiedNVIDIALoopbackStaleVerdict(model-b on 24GB) = (%v, %q), want (true, nvidia_model_exceeds_verified_vram)", stale, reason)
	}

	// 4. Secondary WarmModels member exceeding 24 GB VRAM is excluded across warmModelsForPool,
	//    applyWarmModelsLocked, and admissionCeilingRouteVerdict.
	warmEntry, ok := admitWithPipe(Hello{
		Type: "hello", Version: 1, ProviderID: "nv-24g", Hostname: "h-warm",
		ModelID: "model-a", ModelHash: ggufA, ModelHashAlgorithm: modelidentity.GGUFFileV1,
		RuntimeSource: "llamacpp_loopback", RAMGB: 24, MaxContextTokens: 32768, MaxConcurrency: 2, BinaryVersion: "0.2.0",
		CatalogReleaseID: catalog.Version, CatalogPolicyVersion: catalog.PolicyVersion,
		CandidateCatalogSHA256: catalog.SHA256, CatalogSignerKeyID: "k1", CandidateRowIdentity: rowID,
		WarmModels: []pool.WarmModel{
			{ModelID: "model-a", State: pool.WarmModelWarm, Primary: true, Pinned: true, SlotsTotal: 2, SlotsFree: 2},
			{ModelID: "model-b", State: pool.WarmModelWarm, SlotsTotal: 1, SlotsFree: 1, ModelHash: ggufB, ModelHashAlgorithm: modelidentity.GGUFFileV1},
		},
	})
	if !ok {
		t.Fatal("expected prepareProviderAdmission to return session entry")
	}
	if !warmEntry.AdmissionCeilingExcluded || warmEntry.RoutingEligible() {
		t.Fatalf("expected session with 32GB secondary WarmModel on 24GB GPU to be ceiling-excluded: excluded=%v routable=%v", warmEntry.AdmissionCeilingExcluded, warmEntry.RoutingEligible())
	}
	if len(warmEntry.WarmModels) < 2 || !warmEntry.WarmModels[1].CatalogMinRAMKnown || warmEntry.WarmModels[1].CatalogMinRAMGB != 32 {
		t.Fatalf("warmModelsForPool did not populate secondary CatalogMinRAMGB=32: %+v", warmEntry.WarmModels)
	}
	reg := pool.NewRegistry(nil, pool.WithModelIdentityVerifier(func(_, _, reported, _ string) pool.HashStatus {
		return pool.HashStatusVerified
	}))
	reg.Register(warmEntry, nil)
	secondaryView, ok := reg.ResolveEntry("nv-24g", warmEntry.AssignedID, "model-b")
	if !ok || !secondaryView.AdmissionCeilingExcluded || secondaryView.RoutingEligible() {
		t.Fatalf("expected secondary WarmModel EntryView to be ceiling-excluded & unroutable: ok=%v excluded=%v routable=%v", ok, secondaryView.AdmissionCeilingExcluded, secondaryView.RoutingEligible())
	}
}

func TestHandleV2Conn_VerifiedNVIDIALoopbackCompatibleCatalog(t *testing.T) {
	const primaryHash = "3975387f249977e5e8bfb7ed0d352f8258ac3d630f961ce1dd952f428ee7216a"
	ggufHash := strings.Repeat("c", 64)
	mkCatalog := func(version, extraRow string) *autotune.Catalog {
		extra := ""
		if extraRow != "" {
			extra = `,` + extraRow
		}
		raw := `{
			"version":"` + version + `",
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
			}` + extra + `}
		}`
		c, err := autotune.ParseCatalog([]byte(raw))
		if err != nil {
			t.Fatalf("ParseCatalog(%s): %v", version, err)
		}
		c.SignerKeyID = "k1"
		return c
	}

	v1 := mkCatalog("cat-v1", "")
	v2 := mkCatalog("cat-v2", `"extra":{"model_id":"model-extra","model_revision":"rev-e","model_sha256":"`+strings.Repeat("e", 64)+`","min_ram_gb":64,"min_bandwidth_tier":"C","bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},"runtime_status":"recommendable"}`)

	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	mkIndex := func(c *autotune.Catalog) *artifactidentity.Index {
		idx, err := artifactidentity.New(artifactidentity.Provenance{
			FeedSHA256:             strings.Repeat("a", 64),
			SignerKeyID:            "k1",
			ReleaseID:              c.Version,
			CandidateCatalogSHA256: c.SHA256,
			FeedGeneratedAt:        now.Add(-time.Hour),
		}, []artifactidentity.Member{
			{ModelKey: "small", ModelID: "model-a", ArtifactID: "gguf-q4", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufHash, RuntimeStatus: "recommendable", MinRAMGB: 16, AllowedRuntimeSources: "llamacpp_loopback"},
		})
		if err != nil {
			t.Fatalf("artifactidentity.New: %v", err)
		}
		return idx
	}

	cfg := config.Default()
	cfg.Auth.RequireProviderTokens = false
	cfg.Providers = nil
	cfg.ProofOfWeights.RequireAutotuneHelloGate = true
	cfg.Tier2 = config.Tier2Config{
		ObserveEnabled:                 true,
		RequireHashVerified:            true,
		RequireEncryptedLeg:            true,
		AttestationFormats:             []string{"mock"},
		AllowMockAttestation:           true,
		EncryptedLegRekeyAfterRequests: 1000,
		EncryptedLegRekeyAfterSeconds:  3600,
	}
	profiles := map[string]onboarding.VerifiedHardwareProfile{
		"nv-compat": {ProviderID: "nv-compat", ChipNormalized: "nvidia rtx 4090", UnifiedMemoryGB: 24, Verified: true},
	}

	registry := pool.NewRegistry(nil)
	srv := NewServer(
		cfg, registry, zerolog.Nop(),
		WithNow(func() time.Time { return now }),
		WithAutotuneCatalog(v1),
		WithAutotuneCatalogEnforcement(true, time.Time{}),
		WithArtifactIdentitySets(map[string]*artifactidentity.Index{v1.SHA256: mkIndex(v1), v2.SHA256: mkIndex(v2)}),
		WithVerifiedHardwareProfileChecker(&fakeVerifiedHWProfiles{profiles: profiles}),
	)
	// Rotate active catalog to v2 while retaining v1 as compatible previous.
	srv.SetAutotuneCatalog(v2, v1)
	srv.SetArtifactIdentitySets(map[string]*artifactidentity.Index{v1.SHA256: mkIndex(v1), v2.SHA256: mkIndex(v2)})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	conn, _, _, err := gobwas.Dial(context.Background(), "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws/provider")
	if err != nil {
		t.Fatalf("ws Dial: %v", err)
	}
	defer conn.Close()

	ecdhPriv, _ := ecdh.X25519().GenerateKey(nil)
	recPub, _, _ := ed25519.GenerateKey(nil)
	v1RowID, _ := v1.RowIdentity("small")
	initialRaw, _ := json.Marshal(map[string]any{
		"type":                        "auth_request",
		"version":                     2,
		"stage":                       "initial",
		"provider_id":                 "nv-compat",
		"hostname":                    "h-compat",
		"model_id":                    "model-a",
		"model_hash":                  ggufHash,
		"model_hash_algorithm":        modelidentity.GGUFFileV1,
		"runtime_source":              "llamacpp_loopback",
		"model_params_b":              8.0,
		"ram_gb":                      24,
		"max_context_tokens":          32768,
		"max_concurrency":             2,
		"throughput_tps_estimate":     85.0,
		"binary_version":              "0.2.0",
		"provider_ecdh_public_key":    base64.RawURLEncoding.EncodeToString(ecdhPriv.PublicKey().Bytes()),
		"provider_receipt_public_key": base64.StdEncoding.EncodeToString(recPub),
		"catalog_release_id":          v1.Version,
		"catalog_policy_version":      v1.PolicyVersion,
		"catalog_candidate_sha256":    v1.SHA256,
		"catalog_signer_key_id":       v1.SignerKeyID,
		"catalog_row_identity":        v1RowID,
		"tier2_capabilities": map[string]any{
			"encrypted_leg": true,
			"aead_suites":   []string{tier2.PillarBAEADA256GCM},
		},
	})
	if err := wsutil.WriteClientText(conn, initialRaw); err != nil {
		t.Fatalf("write initial: %v", err)
	}
	chalRaw, _, err := wsutil.ReadServerData(conn)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal AuthChallenge
	if err := json.Unmarshal(chalRaw, &chal); err != nil {
		t.Fatalf("unmarshal challenge: %v", err)
	}
	proofRaw, _ := json.Marshal(map[string]any{
		"type":            "auth_request",
		"version":         2,
		"stage":           "proof",
		"auth_attempt_id": chal.AuthAttemptID,
		"provider_id":     "nv-compat",
	})
	if err := wsutil.WriteClientText(conn, proofRaw); err != nil {
		t.Fatalf("write proof: %v", err)
	}
	respRaw, _, err := wsutil.ReadServerData(conn)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var resp AuthResponse
	if err := json.Unmarshal(respRaw, &resp); err != nil || resp.Status != "accepted" {
		t.Fatalf("expected v2 compatible previous admission accepted, got resp=%+v err=%v", resp, err)
	}
	admitted, ok := registry.Resolve("nv-compat", resp.AssignedID)
	if !ok || !admitted.VerifiedNVIDIALoopback || admitted.AdmissionSandboxed || admitted.AdmissionCeilingExcluded {
		t.Fatalf("unexpected v2 compatible admission entry: ok=%v entry=%+v", ok, admitted)
	}
	if admitted.CatalogAdmissionMode != "previous" || admitted.CandidateCatalogSHA256 != v1.SHA256 {
		t.Fatalf("expected previous catalog binding to %s, got mode=%q sha=%q", v1.SHA256, admitted.CatalogAdmissionMode, admitted.CandidateCatalogSHA256)
	}
}

func TestVerifiedNVIDIALoopback_ArtifactMinRAMAndHashGating(t *testing.T) {
	const mlxHashBig = "3975387f249977e5e8bfb7ed0d352f8258ac3d630f961ce1dd952f428ee7216a"
	const mlxHashSmall = "4975387f249977e5e8bfb7ed0d352f8258ac3d630f961ce1dd952f428ee7216b"
	ggufFits24 := strings.Repeat("1", 64)
	ggufTooBig32 := strings.Repeat("2", 64)
	ggufZeroRAM := strings.Repeat("3", 64)

	// "small" has Apple MLX min_ram_gb=32, while its NVIDIA GGUF artifact requires only 20 GB.
	// "compact-mlx" has Apple MLX min_ram_gb=16, while its NVIDIA GGUF artifact requires 32 GB
	// and another artifact has MinRAMGB=0 (must fail closed).
	catalogJSON := `{
		"version":"test-nv-vram-1",
		"policy_version":"pol-1",
		"generated_at":"2026-09-10T00:00:00Z",
		"source":"operator_curated_autotune_candidate_catalog",
		"rows":{
			"small":{
				"model_id":"model-mlx32-gguf20",
				"model_revision":"rev-a",
				"model_sha256":"` + mlxHashBig + `",
				"min_ram_gb":32,
				"min_bandwidth_tier":"C",
				"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},
				"runtime_status":"recommendable"
			},
			"compact-mlx":{
				"model_id":"model-mlx16-gguf32",
				"model_revision":"rev-b",
				"model_sha256":"` + mlxHashSmall + `",
				"min_ram_gb":16,
				"min_bandwidth_tier":"C",
				"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},
				"runtime_status":"recommendable"
			}
		}
	}`
	members := []artifactidentity.Member{
		{ModelKey: "small", ModelID: "model-mlx32-gguf20", ArtifactID: "mlx-4bit", HashAlgorithm: modelidentity.SnapshotManifestV1, Hash: mlxHashBig, IsPrimary: true, RuntimeStatus: "recommendable", MinRAMGB: 32, AllowedRuntimeSources: "mlx_cache"},
		{ModelKey: "small", ModelID: "model-mlx32-gguf20", ArtifactID: "gguf-20gb", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufFits24, RuntimeStatus: "recommendable", MinRAMGB: 20, AllowedRuntimeSources: "llamacpp_loopback"},
		{ModelKey: "compact-mlx", ModelID: "model-mlx16-gguf32", ArtifactID: "mlx-4bit", HashAlgorithm: modelidentity.SnapshotManifestV1, Hash: mlxHashSmall, IsPrimary: true, RuntimeStatus: "recommendable", MinRAMGB: 16, AllowedRuntimeSources: "mlx_cache"},
		{ModelKey: "compact-mlx", ModelID: "model-mlx16-gguf32", ArtifactID: "gguf-32gb", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufTooBig32, RuntimeStatus: "recommendable", MinRAMGB: 32, AllowedRuntimeSources: "llamacpp_loopback"},
		{ModelKey: "compact-mlx", ModelID: "model-mlx16-gguf32", ArtifactID: "gguf-zero", HashAlgorithm: modelidentity.GGUFFileV1, Hash: ggufZeroRAM, RuntimeStatus: "recommendable", MinRAMGB: 0, AllowedRuntimeSources: "llamacpp_loopback"},
	}
	profiles := map[string]onboarding.VerifiedHardwareProfile{
		"nv-24g": {
			ProviderID:      "nv-24g",
			ChipNormalized:  "nvidia rtx 4090",
			UnifiedMemoryGB: 24,
			Verified:        true,
		},
	}

	srv, catalog, smallRowID := newNVIDIALoopbackGateTestServer(t, catalogJSON, members, profiles)
	compactRowID, _ := catalog.RowIdentity("compact-mlx")

	admit := func(h Hello) (*pool.Provider, bool) {
		serverConn, peerConn := net.Pipe()
		go func() {
			_, _ = io.Copy(io.Discard, peerConn)
			_ = peerConn.Close()
		}()
		t.Cleanup(func() { _ = serverConn.Close() })
		return srv.prepareProviderAdmission(serverConn, providerAuth{validated: true, providerID: h.ProviderID}, h)
	}

	mkHello := func(modelID, hash, rowID string) Hello {
		return Hello{
			Type:                   "hello",
			Version:                1,
			ProviderID:             "nv-24g",
			Hostname:               "host-nv-24g",
			ModelID:                modelID,
			ModelHash:              hash,
			ModelHashAlgorithm:     modelidentity.GGUFFileV1,
			RuntimeSource:          "llamacpp_loopback",
			RAMGB:                  24,
			MaxContextTokens:       32768,
			MaxConcurrency:         2,
			BinaryVersion:          "0.2.0",
			CatalogReleaseID:       catalog.Version,
			CatalogPolicyVersion:   catalog.PolicyVersion,
			CandidateCatalogSHA256: catalog.SHA256,
			CatalogSignerKeyID:     "k1",
			CandidateRowIdentity:   rowID,
		}
	}

	// 1. NVIDIA artifact MinRAMGB (20 GB) < Apple MLX MinRAMGB (32 GB) on a 24 GB GPU:
	// must admit cleanly and revalidate cleanly without being rejected by the 32 GB MLX row.
	admitted, ok := admit(mkHello("model-mlx32-gguf20", ggufFits24, smallRowID))
	if !ok {
		t.Fatal("expected prepareProviderAdmission to succeed when GGUF MinRAMGB (20) <= GPU VRAM (24) < MLX MinRAMGB (32)")
	}
	if admitted.AdmissionSandboxed || !admitted.VerifiedNVIDIALoopback || admitted.AdmissionCeilingExcluded || !admitted.RoutingEligible() {
		t.Fatalf("expected routable non-sandboxed verified NVIDIA session: sandboxed=%v verifiedNV=%v ceilingExcluded=%v routable=%v",
			admitted.AdmissionSandboxed, admitted.VerifiedNVIDIALoopback, admitted.AdmissionCeilingExcluded, admitted.RoutingEligible())
	}
	if minRAM, valid := admitted.VerifiedNVIDIALoopbackArtifactMinRAMGB(); !valid || minRAM != 20 {
		t.Fatalf("VerifiedNVIDIALoopbackArtifactMinRAMGB() = (%d, %v), want (20, true)", minRAM, valid)
	}
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), *admitted); stale || reason != "nvidia_profile_verified" {
		t.Fatalf("revalidation for GGUF 20GB on 24GB GPU = (%v, %q), want (false, nvidia_profile_verified)", stale, reason)
	}

	// 2. NVIDIA artifact MinRAMGB (32 GB) > GPU VRAM (24 GB) even though Apple MLX row is 16 GB:
	// must admit strictly sandboxed and non-routable (never verified NVIDIA loopback).
	oversized, ok := admit(mkHello("model-mlx16-gguf32", ggufTooBig32, compactRowID))
	if !ok {
		t.Fatal("expected prepareProviderAdmission to return a sandboxed session for oversized llamacpp_loopback")
	}
	if !oversized.AdmissionSandboxed || oversized.VerifiedNVIDIALoopback || oversized.RoutingEligible() {
		t.Fatalf("GGUF 32GB on 24GB GPU must stay sandboxed even when MLX row is 16GB: sandboxed=%v verifiedNV=%v routable=%v",
			oversized.AdmissionSandboxed, oversized.VerifiedNVIDIALoopback, oversized.RoutingEligible())
	}

	// 3. Zero/missing artifact MinRAMGB (0 GB) must fail closed at admission and revalidation.
	zeroRAM, ok := admit(mkHello("model-mlx16-gguf32", ggufZeroRAM, compactRowID))
	if !ok {
		t.Fatal("expected prepareProviderAdmission to return a sandboxed session for MinRAMGB=0 llamacpp_loopback")
	}
	if !zeroRAM.AdmissionSandboxed || zeroRAM.VerifiedNVIDIALoopback || zeroRAM.RoutingEligible() {
		t.Fatalf("GGUF with MinRAMGB=0 must stay sandboxed fail-closed: sandboxed=%v verifiedNV=%v routable=%v",
			zeroRAM.AdmissionSandboxed, zeroRAM.VerifiedNVIDIALoopback, zeroRAM.RoutingEligible())
	}
	zeroProvider := *admitted
	zeroProvider.ArtifactIdentity = &artifactidentity.Binding{
		Member:     members[4], // MinRAMGB == 0
		Provenance: admitted.ArtifactIdentity.Provenance,
	}
	zeroProvider.ModelID = "model-mlx16-gguf32"
	zeroProvider.ModelHash = ggufZeroRAM
	if zeroProvider.VerifiedNVIDIALoopbackIdentityValid() {
		t.Fatal("VerifiedNVIDIALoopbackIdentityValid() must fail closed when artifact MinRAMGB == 0")
	}
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), zeroProvider); !stale {
		t.Fatalf("revalidation with MinRAMGB=0 must fail closed, got stale=%v reason=%q", stale, reason)
	}

	// 4. Revoked / demoted / mismatched artifact hash on revalidation must fail closed.
	mismatched := *admitted
	mismatched.ModelID = "model-mlx16-gguf32" // hash still ggufFits24 (belongs to model-mlx32-gguf20)
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), mismatched); !stale || reason != "nvidia_artifact_unverified" {
		t.Fatalf("revalidation with model/hash mismatch = (%v, %q), want (true, nvidia_artifact_unverified)", stale, reason)
	}

	// Replace the artifact index with a feed where gguf-20gb is demoted to "listed" (non-recommendable).
	demotedMembers := append([]artifactidentity.Member(nil), members...)
	demotedMembers[1].RuntimeStatus = "listed"
	demotedIdx, err := artifactidentity.New(admitted.ArtifactIdentity.Provenance, demotedMembers)
	if err != nil {
		t.Fatalf("artifactidentity.New(demoted): %v", err)
	}
	srv.SetArtifactIdentitySets(map[string]*artifactidentity.Index{catalog.SHA256: demotedIdx})
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), *admitted); !stale || reason != "nvidia_artifact_unverified" {
		t.Fatalf("revalidation after artifact demoted to listed = (%v, %q), want (true, nvidia_artifact_unverified)", stale, reason)
	}

	// Replace the artifact index with a feed where gguf-20gb is revoked (removed from index).
	revokedIdx, err := artifactidentity.New(admitted.ArtifactIdentity.Provenance, []artifactidentity.Member{members[0]})
	if err != nil {
		t.Fatalf("artifactidentity.New(revoked): %v", err)
	}
	srv.SetArtifactIdentitySets(map[string]*artifactidentity.Index{catalog.SHA256: revokedIdx})
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), *admitted); !stale || reason != "nvidia_artifact_unverified" {
		t.Fatalf("revalidation after artifact revoked = (%v, %q), want (true, nvidia_artifact_unverified)", stale, reason)
	}

	// 5. Non-primary warm models on VerifiedNVIDIALoopback:
	//    - secondary GGUF artifact MinRAMGB (20) <= GPU VRAM (24) < MLX row (32): allowed
	//    - secondary warm model missing GGUF hash/algorithm: fails closed identically in warmModelsForPool & admissionCeilingRouteVerdict
	//    - secondary GGUF artifact MinRAMGB (32) > GPU VRAM (24): fails closed
	restoredIdx, err := artifactidentity.New(admitted.ArtifactIdentity.Provenance, members)
	if err != nil {
		t.Fatalf("artifactidentity.New(restored): %v", err)
	}
	srv.SetArtifactIdentitySets(map[string]*artifactidentity.Index{catalog.SHA256: restoredIdx})

	warmFits := mkHello("model-mlx32-gguf20", ggufFits24, smallRowID)
	warmFits.WarmModels = []pool.WarmModel{
		{ModelID: "model-mlx32-gguf20", State: pool.WarmModelWarm, Primary: true, Pinned: true, SlotsTotal: 2, SlotsFree: 2},
		{ModelID: "model-mlx32-gguf20", State: pool.WarmModelWarm, SlotsTotal: 1, SlotsFree: 1, ModelHash: ggufFits24, ModelHashAlgorithm: modelidentity.GGUFFileV1},
	}
	warmFitsEntry, ok := admit(warmFits)
	if !ok || warmFitsEntry.AdmissionCeilingExcluded || !warmFitsEntry.RoutingEligible() {
		t.Fatalf("expected non-primary GGUF 20GB warm model on 24GB GPU to pass ceiling: ok=%v excluded=%v routable=%v",
			ok, warmFitsEntry.AdmissionCeilingExcluded, warmFitsEntry.RoutingEligible())
	}
	if len(warmFitsEntry.WarmModels) < 2 || !warmFitsEntry.WarmModels[1].CatalogMinRAMKnown || warmFitsEntry.WarmModels[1].CatalogMinRAMGB != 20 {
		t.Fatalf("warmModelsForPool secondary GGUF MinRAMGB = (%v, %d), want (true, 20)",
			warmFitsEntry.WarmModels[1].CatalogMinRAMKnown, warmFitsEntry.WarmModels[1].CatalogMinRAMGB)
	}

	warmNoHash := mkHello("model-mlx32-gguf20", ggufFits24, smallRowID)
	warmNoHash.WarmModels = []pool.WarmModel{
		{ModelID: "model-mlx32-gguf20", State: pool.WarmModelWarm, Primary: true, Pinned: true, SlotsTotal: 2, SlotsFree: 2},
		{ModelID: "model-mlx16-gguf32", State: pool.WarmModelWarm, SlotsTotal: 1, SlotsFree: 1}, // missing hash/alg
	}
	warmNoHashEntry, ok := admit(warmNoHash)
	if !ok || !warmNoHashEntry.AdmissionCeilingExcluded || warmNoHashEntry.RoutingEligible() {
		t.Fatalf("non-primary warm model without GGUF identity must fail closed: ok=%v excluded=%v routable=%v",
			ok, warmNoHashEntry.AdmissionCeilingExcluded, warmNoHashEntry.RoutingEligible())
	}
	if len(warmNoHashEntry.WarmModels) < 2 || warmNoHashEntry.WarmModels[1].CatalogMinRAMKnown {
		t.Fatalf("warmModelsForPool must leave CatalogMinRAMKnown=false for unhashed secondary warm model: %+v", warmNoHashEntry.WarmModels[1])
	}

	// 6. Renamed ArtifactID on the same hash fails closed as identity mismatch.
	renamedMembers := append([]artifactidentity.Member(nil), members...)
	renamedMembers[1].ArtifactID = "gguf-20gb-renamed"
	renamedIdx, err := artifactidentity.New(admitted.ArtifactIdentity.Provenance, renamedMembers)
	if err != nil {
		t.Fatalf("artifactidentity.New(renamed): %v", err)
	}
	srv.SetArtifactIdentitySets(map[string]*artifactidentity.Index{catalog.SHA256: renamedIdx})
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), *admitted); !stale || reason != "nvidia_artifact_identity_mismatch" {
		t.Fatalf("revalidation after ArtifactID renamed = (%v, %q), want (true, nvidia_artifact_identity_mismatch)", stale, reason)
	}

	// 7. Retiring the candidate catalog bound to the session while the artifact
	//    index still holds the old SHA must fail closed on revalidation.
	srv.SetArtifactIdentitySets(map[string]*artifactidentity.Index{catalog.SHA256: restoredIdx})
	srv.SetAutotuneCatalog(nil)
	if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), *admitted); !stale || reason != "autotune_catalog_unavailable" {
		t.Fatalf("revalidation after candidate catalog removed = (%v, %q), want (true, autotune_catalog_unavailable)", stale, reason)
	}
}

func TestVerifiedNVIDIALoopback_VLLMSGLangAndSplitGGUFAdmission(t *testing.T) {
	const mlxHash = "3975387f249977e5e8bfb7ed0d352f8258ac3d630f961ce1dd952f428ee7216a"
	fp8Hash := strings.Repeat("5", 64)
	splitHash := strings.Repeat("6", 64)

	catalogJSON := `{
		"version":"test-nv-v2-1",
		"policy_version":"pol-1",
		"generated_at":"2026-09-10T00:00:00Z",
		"source":"operator_curated_autotune_candidate_catalog",
		"rows":{"big":{
			"model_id":"meta-llama/llama-3.3-70b-instruct",
			"model_revision":"rev-a",
			"model_sha256":"` + mlxHash + `",
			"min_ram_gb":96,
			"min_bandwidth_tier":"C",
			"bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},
			"runtime_status":"recommendable"
		}}
	}`
	members := []artifactidentity.Member{
		{ModelKey: "big", ModelID: "meta-llama/llama-3.3-70b-instruct", ArtifactID: "fp8-vllm", HashAlgorithm: modelidentity.SafetensorsManifestV1, Hash: fp8Hash, RuntimeStatus: "recommendable", MinRAMGB: 72, AllowedRuntimeSources: "sglang_loopback,vllm_loopback"},
		{ModelKey: "big", ModelID: "meta-llama/llama-3.3-70b-instruct", ArtifactID: "gguf-split", HashAlgorithm: modelidentity.GGUFSplitManifestV1, Hash: splitHash, RuntimeStatus: "recommendable", MinRAMGB: 48, AllowedRuntimeSources: "llamacpp_loopback"},
	}
	profiles := map[string]onboarding.VerifiedHardwareProfile{
		"nv-h100": {
			ProviderID:      "nv-h100",
			ChipNormalized:  "nvidia h100 80gb",
			UnifiedMemoryGB: 80,
			Verified:        true,
		},
	}
	srv, catalog, _ := newNVIDIALoopbackGateTestServer(t, catalogJSON, members, profiles)
	rowID, _ := catalog.RowIdentity("big")

	admit := func(rt, alg, hash string) (*pool.Provider, bool) {
		serverConn, peerConn := net.Pipe()
		go func() {
			_, _ = io.Copy(io.Discard, peerConn)
			_ = peerConn.Close()
		}()
		t.Cleanup(func() { _ = serverConn.Close() })
		return srv.prepareProviderAdmission(serverConn, providerAuth{validated: true, providerID: "nv-h100"}, Hello{
			Type:                   "hello",
			Version:                1,
			ProviderID:             "nv-h100",
			Hostname:               "host-h100",
			ModelID:                "meta-llama/llama-3.3-70b-instruct",
			ModelHash:              hash,
			ModelHashAlgorithm:     alg,
			RuntimeSource:          rt,
			RAMGB:                  80,
			MaxContextTokens:       131072,
			MaxConcurrency:         16,
			BinaryVersion:          "0.2.0",
			CatalogReleaseID:       catalog.Version,
			CatalogPolicyVersion:   catalog.PolicyVersion,
			CandidateCatalogSHA256: catalog.SHA256,
			CatalogSignerKeyID:     "k1",
			CandidateRowIdentity:   rowID,
		})
	}

	for _, tc := range []struct {
		name, rt, alg, hash string
		wantAdmitted        bool
	}{
		{"vllm safetensors fits 80GB (MLX row 96GB)", "vllm_loopback", modelidentity.SafetensorsManifestV1, fp8Hash, true},
		{"sglang safetensors fits 80GB", "sglang_loopback", modelidentity.SafetensorsManifestV1, fp8Hash, true},
		{"llamacpp split gguf fits 80GB", "llamacpp_loopback", modelidentity.GGUFSplitManifestV1, splitHash, true},
		{"vllm with split gguf rejected", "vllm_loopback", modelidentity.GGUFSplitManifestV1, splitHash, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := admit(tc.rt, tc.alg, tc.hash)
			if !ok {
				t.Fatalf("prepareProviderAdmission returned ok=false")
			}
			if tc.wantAdmitted {
				if entry.AdmissionSandboxed || !entry.VerifiedNVIDIALoopback || entry.AdmissionCeilingExcluded || !entry.RoutingEligible() {
					t.Fatalf("expected routable verified NVIDIA session, got sandboxed=%v verifiedNV=%v excluded=%v routable=%v",
						entry.AdmissionSandboxed, entry.VerifiedNVIDIALoopback, entry.AdmissionCeilingExcluded, entry.RoutingEligible())
				}
				if stale, reason := srv.verifiedNVIDIALoopbackStaleVerdict(context.Background(), *entry); stale || reason != "nvidia_profile_verified" {
					t.Fatalf("revalidation = (%v, %q), want (false, nvidia_profile_verified)", stale, reason)
				}
			} else if !entry.AdmissionSandboxed || entry.VerifiedNVIDIALoopback || entry.RoutingEligible() {
				t.Fatalf("mismatched runtime/alg must stay sandboxed, got sandboxed=%v verifiedNV=%v routable=%v",
					entry.AdmissionSandboxed, entry.VerifiedNVIDIALoopback, entry.RoutingEligible())
			}
		})
	}
}
