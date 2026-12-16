package auth_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/artifactidentity"
	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/modelidentity"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	_ "modernc.org/sqlite"
)

type goldenOnboardingTraceStep struct {
	Action string         `json:"action"`
	Before map[string]any `json:"before"`
	After  map[string]any `json:"after"`
}

func snapshotProviderOnboardingDB(t *testing.T, db *sql.DB, reg *pool.Registry, providerID, lastKnownTier string) (map[string]any, string) {
	t.Helper()
	tokenState := "none"
	var activeCount, revokedCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_tokens WHERE provider_id = ? AND revoked_at IS NULL`, providerID).Scan(&activeCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_tokens WHERE provider_id = ? AND revoked_at IS NOT NULL`, providerID).Scan(&revokedCount)
	switch {
	case activeCount > 0:
		tokenState = "active"
	case revokedCount > 0:
		tokenState = "revoked"
	}

	poolState := "offline"
	trustTier := lastKnownTier
	loopbackAdmission := "none"
	artifactMinRAMValid := false
	evidenceStale := false
	sandboxCredentialBypassed := false
	teeAttestation := "none"
	for _, snap := range reg.EntrySnapshot() {
		if snap.ProviderID == providerID {
			switch snap.State {
			case pool.StateReady:
				poolState = "ready"
			case pool.StateDraining:
				poolState = "draining"
			default:
				poolState = "offline"
			}
			switch snap.Tier {
			case pool.TierProvisional:
				trustTier = "provisional"
			case pool.TierTrusted:
				trustTier = "trusted"
			case pool.TierRejected:
				trustTier = "rejected"
			}
			if snap.ConfidentialComputeAttested() && poolState != "offline" {
				teeAttestation = "tdx_attested"
			}
			if snap.RuntimeSource == "llamacpp_loopback" && poolState != "offline" {
				if snap.VerifiedNVIDIALoopback && !snap.AdmissionSandboxed {
					loopbackAdmission = "verified_nvidia"
					artifactMinRAMValid = snap.VerifiedNVIDIALoopbackIdentityValid()
					evidenceStale = snap.AdmissionEvidenceStale
				} else {
					loopbackAdmission = "sandboxed"
					sandboxCredentialBypassed = snap.AdmissionSandboxCredentialBypassed
				}
			}
			break
		}
	}
	return map[string]any{
		"token_state":                 tokenState,
		"pool_state":                  poolState,
		"trust_tier":                  trustTier,
		"loopback_admission":          loopbackAdmission,
		"artifact_min_ram_valid":      artifactMinRAMValid,
		"evidence_stale":              evidenceStale,
		"sandbox_credential_bypassed": sandboxCredentialBypassed,
		"tee_attestation":             teeAttestation,
	}, trustTier
}

func verifyOnboardingGoldenTrace(t *testing.T, trace []goldenOnboardingTraceStep) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	traceFile := filepath.Join(t.TempDir(), "trace.jsonl")
	f, err := os.Create(traceFile)
	if err != nil {
		t.Fatalf("create trace file: %v", err)
	}
	enc := json.NewEncoder(f)
	for _, step := range trace {
		if err := enc.Encode(step); err != nil {
			_ = f.Close()
			t.Fatalf("encode step: %v", err)
		}
	}
	_ = f.Close()

	cmd := exec.Command("python3", filepath.Join(repoRoot, "scripts", "golden", "verify_specs.py"), "--verify-trace", filepath.Join(repoRoot, "golden", "specs", "provider-onboarding.spec.json"), traceFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("DB trace failed formal spec verification: %v\n%s", err, string(out))
	}
}

// TestGoldenDBTrace_ProviderOnboarding records real SQLite provider_tokens +
// real pool.Registry state transitions and verifies them against
// golden/specs/provider-onboarding.spec.json.
func TestGoldenDBTrace_ProviderOnboarding(t *testing.T) {
	t.Run("StandardLifecycle", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "auth.sqlite")
		store, err := auth.OpenStore(dbPath)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		defer store.Close()

		readDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer readDB.Close()

		reg := pool.NewRegistry(nil)
		ctx := context.Background()
		providerID := "prov-golden-trace-1"
		assignedID := "sess-golden-1"
		lastTier := "none"

		var trace []goldenOnboardingTraceStep

		// 1. MintProviderToken
		before, lastTier := snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		rec, rawToken, err := store.IssueToken(ctx, providerID, "golden-mac")
		if err != nil {
			t.Fatalf("IssueToken: %v", err)
		}
		if _, ok, err := store.ValidateToken(ctx, rawToken); err != nil || !ok {
			t.Fatalf("ValidateToken after issue: ok=%v err=%v", ok, err)
		}
		after, lastTier := snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "MintProviderToken", Before: before, After: after})

		// 2. AdmitProviderWS via real pool.Registry.Register
		before = after
		if _, ok := reg.Register(&pool.Provider{
			ProviderID: providerID,
			AssignedID: assignedID,
			State:      pool.StateReady,
			Tier:       pool.TierProvisional,
		}, nil); !ok {
			t.Fatalf("pool.Registry.Register returned false")
		}
		after, lastTier = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "AdmitProviderWS", Before: before, After: after})

		// 3. PromoteProvider via real pool.Registry.SetTier
		before = after
		if _, ok := reg.SetTier(providerID, pool.TierTrusted); !ok {
			t.Fatalf("pool.Registry.SetTier returned false")
		}
		after, lastTier = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "PromoteProvider", Before: before, After: after})

		// 4. RevokeAndKickProvider via real SQLite RevokeToken + pool.Registry.RemoveIfSession
		before = after
		if _, err := store.RevokeToken(ctx, rec.TokenPrefix); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}
		if _, ok, err := store.ValidateToken(ctx, rawToken); err != nil || ok {
			t.Fatalf("ValidateToken after revoke: ok=%v err=%v, want false", ok, err)
		}
		if !reg.RemoveIfSession(providerID, assignedID) {
			t.Fatalf("pool.Registry.RemoveIfSession returned false")
		}
		after, _ = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "RevokeAndKickProvider", Before: before, After: after})

		verifyOnboardingGoldenTrace(t, trace)
	})

	t.Run("VerifiedNVIDIALoopback_StaleRestore_AndSandboxed", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "auth-nv.sqlite")
		store, err := auth.OpenStore(dbPath)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		defer store.Close()

		readDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer readDB.Close()

		reg := pool.NewRegistry(nil)
		ctx := context.Background()
		providerID := "prov-golden-nv-1"
		assignedVerified := "sess-nv-1"
		assignedSandbox := "sess-nv-sandbox"
		lastTier := "none"
		ggufHash := strings.Repeat("c", 64)

		var trace []goldenOnboardingTraceStep

		// 1. MintProviderToken
		before, lastTier := snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		rec, _, err := store.IssueToken(ctx, providerID, "golden-nvidia")
		if err != nil {
			t.Fatalf("IssueToken: %v", err)
		}
		after, lastTier := snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "MintProviderToken", Before: before, After: after})

		// 2. AdmitVerifiedNVIDIALoopbackWS
		before = after
		if _, ok := reg.Register(&pool.Provider{
			ProviderID:             providerID,
			AssignedID:             assignedVerified,
			ModelID:                "model-a",
			RuntimeSource:          "llamacpp_loopback",
			State:                  pool.StateReady,
			Tier:                   pool.TierProvisional,
			AuthState:              pool.AuthBearerValidated,
			ModelHash:              ggufHash,
			ModelHashAlgorithm:     modelidentity.GGUFFileV1,
			HashStatus:             pool.HashStatusVerified,
			VerifiedNVIDIALoopback: true,
			MaxAdmittedMinRAMGB:    24,
			ArtifactIdentity: &artifactidentity.Binding{
				Member: artifactidentity.Member{
					ModelID:               "model-a",
					HashAlgorithm:         modelidentity.GGUFFileV1,
					Hash:                  ggufHash,
					RuntimeStatus:         "recommendable",
					MinRAMGB:              16,
					AllowedRuntimeSources: "llamacpp_loopback",
				},
			},
		}, nil); !ok {
			t.Fatalf("Register(verified_nvidia) returned false")
		}
		after, lastTier = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "AdmitVerifiedNVIDIALoopbackWS", Before: before, After: after})

		// 3. MarkVerifiedNVIDIALoopbackStale (reversible trust-sweep transition)
		before = after
		if !reg.SetAdmissionEvidenceStale(providerID, assignedVerified, true) {
			t.Fatalf("SetAdmissionEvidenceStale(true) returned false")
		}
		if cur, ok := reg.Resolve(providerID, assignedVerified); !ok || cur.RoutingEligible() {
			t.Fatalf("stale verified NVIDIA session must not be RoutingEligible")
		}
		after, lastTier = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "MarkVerifiedNVIDIALoopbackStale", Before: before, After: after})

		// 4. RestoreVerifiedNVIDIALoopback
		before = after
		if !reg.SetAdmissionEvidenceStale(providerID, assignedVerified, false) {
			t.Fatalf("SetAdmissionEvidenceStale(false) returned false")
		}
		after, lastTier = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "RestoreVerifiedNVIDIALoopback", Before: before, After: after})

		// 5. DisconnectProvider
		before = after
		if !reg.RemoveIfSession(providerID, assignedVerified) {
			t.Fatalf("RemoveIfSession(verified) returned false")
		}
		after, lastTier = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "DisconnectProvider", Before: before, After: after})

		// 6. AdmitUnverifiedLoopbackSandboxed
		before = after
		if _, ok := reg.Register(&pool.Provider{
			ProviderID:         providerID,
			AssignedID:         assignedSandbox,
			ModelID:            "model-a",
			RuntimeSource:      "llamacpp_loopback",
			State:              pool.StateReady,
			Tier:               pool.TierProvisional,
			AuthState:          pool.AuthBearerValidated,
			AdmissionSandboxed: true,
		}, nil); !ok {
			t.Fatalf("Register(sandboxed) returned false")
		}
		after, lastTier = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "AdmitUnverifiedLoopbackSandboxed", Before: before, After: after})

		// 7. RevokeAndKickProvider
		before = after
		if _, err := store.RevokeToken(ctx, rec.TokenPrefix); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}
		if !reg.RemoveIfSession(providerID, assignedSandbox) {
			t.Fatalf("RemoveIfSession(sandboxed) returned false")
		}
		after, _ = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "RevokeAndKickProvider", Before: before, After: after})

		verifyOnboardingGoldenTrace(t, trace)
	})

	t.Run("UnverifiedLoopback_SandboxCredentialBypass", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "auth-bypass.sqlite")
		store, err := auth.OpenStore(dbPath)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		defer store.Close()

		readDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer readDB.Close()

		reg := pool.NewRegistry(nil)
		providerID := "prov-golden-bypass-1"
		assignedID := "sess-bypass-1"
		lastTier := "none"

		var trace []goldenOnboardingTraceStep

		before, lastTier := snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		if _, ok := reg.Register(&pool.Provider{
			ProviderID:                         providerID,
			AssignedID:                         assignedID,
			ModelID:                            "model-a",
			RuntimeSource:                      "llamacpp_loopback",
			State:                              pool.StateReady,
			Tier:                               pool.TierProvisional,
			AdmissionSandboxed:                 true,
			AdmissionSandboxCredentialBypassed: true,
		}, nil); !ok {
			t.Fatalf("Register(sandbox bypass) returned false")
		}
		after, lastTier := snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "AdmitUnverifiedLoopbackSandboxBypassed", Before: before, After: after})

		before = after
		if !reg.RemoveIfSession(providerID, assignedID) {
			t.Fatalf("RemoveIfSession returned false")
		}
		after, _ = snapshotProviderOnboardingDB(t, readDB, reg, providerID, lastTier)
		trace = append(trace, goldenOnboardingTraceStep{Action: "DisconnectProvider", Before: before, After: after})

		verifyOnboardingGoldenTrace(t, trace)
	})
}
