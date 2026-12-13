package pool

import (
	"crypto/sha256"
	"net"
	"testing"
	"time"
)

func TestSandboxingClearsTEEAttestation(t *testing.T) {
	for name, sandbox := range map[string]func(r *Registry, p *Provider){
		"SetAdmissionSandboxed": func(r *Registry, p *Provider) { r.SetAdmissionSandboxed(p.ProviderID, p.AssignedID, true) },
		"SetAdmissionGateFlags": func(r *Registry, p *Provider) {
			r.SetAdmissionGateFlags(p.ProviderID, p.AssignedID, AdmissionGateFlags{AdmissionSandboxed: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			reg := NewRegistry(nil)
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			cfg := []byte("cfg")
			p := Provider{ProviderID: "p1", AssignedID: "s1", ModelID: "m", AuthState: AuthBearerValidated, State: StateReady, Tier: TierPinned, MaxConcurrency: 1, SlotsTotal: 1, SlotsFree: 1}
			reg.RegisterAt(&p, a, time.Now())
			reg.mu.Lock()
			reg.providers["p1"].EHBPKeyID = "k1"
			reg.providers["p1"].EHBPKeyConfig = cfg
			reg.mu.Unlock()
			if !reg.SetTEEAttestation("p1", "s1", TEEAttestation{KeyID: "k1", KeyConfigSHA256: sha256.Sum256(cfg)}) {
				t.Fatal("record refused")
			}
			sandbox(reg, &p)
			got, ok := reg.Resolve("p1", "s1")
			if !ok || got.TEEAttestation != nil || got.ConfidentialComputeAttested() {
				t.Fatalf("sandboxed session kept attestation: %#v", got.TEEAttestation)
			}
		})
	}
}

func TestSetTEEAttestationRefusesIneligibleSession(t *testing.T) {
	for name, mutate := range map[string]func(p *Provider){
		"sandboxed":         func(p *Provider) { p.AdmissionSandboxed = true },
		"verified loopback": func(p *Provider) { p.VerifiedNVIDIALoopback = true },
		"credential bypass": func(p *Provider) { p.AdmissionSandboxCredentialBypassed = true },
		"self minted":       func(p *Provider) { p.AuthState = AuthSelfMinted },
		"no auth state":     func(p *Provider) { p.AuthState = "" },
	} {
		t.Run(name, func(t *testing.T) {
			reg := NewRegistry(nil)
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			cfg := []byte("cfg")
			p := Provider{ProviderID: "p1", AssignedID: "s1", ModelID: "m", AuthState: AuthBearerValidated, State: StateReady, Tier: TierPinned, MaxConcurrency: 1, SlotsTotal: 1, SlotsFree: 1}
			reg.RegisterAt(&p, a, time.Now())
			reg.mu.Lock()
			e := reg.providers["p1"]
			e.EHBPKeyID, e.EHBPKeyConfig = "k1", cfg
			mutate(e)
			reg.mu.Unlock()
			if reg.SetTEEAttestation("p1", "s1", TEEAttestation{KeyID: "k1", KeyConfigSHA256: sha256.Sum256(cfg)}) {
				t.Fatal("attestation recorded on an ineligible session")
			}
		})
	}
}
