package ws

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider/verify/tdxdcap"
	"github.com/rs/zerolog"
)

var teeTestNow = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

// teeTestConfinement is the confinement hash teeTestConfig allowlists.
var teeTestConfinement = [32]byte{1, 2, 3}

func teeHex(b byte) string { return strings.Repeat(hex.EncodeToString([]byte{b}), 48) }

func teeTestMeasurements() tdxdcap.Measurements {
	return tdxdcap.Measurements{MRTD: teeHex(0x11), RTMR0: teeHex(0x20), RTMR1: teeHex(0x21), RTMR2: teeHex(0x22), RTMR3: teeHex(0x23)}
}

func teeTestConfig() config.TEEAdmissionConfig {
	m := teeTestMeasurements()
	return config.TEEAdmissionConfig{Enabled: true, AllowedMeasurements: []config.TEEMeasurementPin{{
		Name: "malibu-tee-v1", MRTD: strings.ToUpper(m.MRTD), RTMR0: m.RTMR0, RTMR1: m.RTMR1, RTMR2: m.RTMR2, RTMR3: m.RTMR3,
		ConfinementSHA256: hex.EncodeToString(teeTestConfinement[:]),
	}}}
}

type teeTestKey struct {
	b64   string
	keyID string
	raw   []byte
}

func newTEETestKey(t *testing.T) teeTestKey {
	t.Helper()
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	raw, err := id.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	return teeTestKey{b64: base64.StdEncoding.EncodeToString(raw), keyID: ehbp.ConfigFingerprint(raw), raw: raw}
}

// stubVerifier returns a DCAP result whose report_data binds key and confinement.
func stubVerifier(key teeTestKey, confinement [32]byte, m tdxdcap.Measurements) teeQuoteVerifier {
	return func(raw []byte, now time.Time) (*tdxdcap.Result, error) {
		res := &tdxdcap.Result{QuoteVersion: 4, Measurements: m}
		sum := ehbp.ConfigSHA256(key.raw)
		copy(res.ReportData[:32], sum[:])
		copy(res.ReportData[32:], confinement[:])
		return res, nil
	}
}

func teeTestEvidence(confinement [32]byte) *TEEEvidence {
	return &TEEEvidence{Kind: "intel_tdx", QuoteHex: "0400", ConfinementSHA256: hex.EncodeToString(confinement[:])}
}

func TestVerifyTEEEvidenceAdmitsBoundAllowlistedQuote(t *testing.T) {
	key := newTEETestKey(t)
	conf := teeTestConfinement
	att, err := verifyTEEEvidence(teeTestConfig(), stubVerifier(key, conf, teeTestMeasurements()), teeTestEvidence(conf), key.b64, key.keyID, teeTestNow)
	if err != nil {
		t.Fatalf("verifyTEEEvidence: %v", err)
	}
	if att.Kind != pool.TEEAttestationKindIntelTDX || att.KeyID != key.keyID || att.KeyConfigSHA256 != sha256.Sum256(key.raw) ||
		att.TCBStatus != pool.TEETCBStatusNotEvaluated || att.MeasurementPin != "malibu-tee-v1" || att.MRTD != teeHex(0x11) || !att.VerifiedAt.Equal(teeTestNow) {
		t.Fatalf("attestation = %#v", att)
	}
}

func TestVerifyTEEEvidenceNoClaimIsNoop(t *testing.T) {
	att, err := verifyTEEEvidence(config.TEEAdmissionConfig{}, nil, nil, "", "", teeTestNow)
	if att != nil || err != nil {
		t.Fatalf("nil claim = (%v, %v), want (nil, nil)", att, err)
	}
}

func TestVerifyTEEEvidenceFailsClosed(t *testing.T) {
	key := newTEETestKey(t)
	other := newTEETestKey(t)
	conf := teeTestConfinement
	good := stubVerifier(key, conf, teeTestMeasurements())
	wrongPins := teeTestMeasurements()
	wrongPins.RTMR3 = teeHex(0x99)
	cases := []struct {
		name   string
		cfg    config.TEEAdmissionConfig
		verify teeQuoteVerifier
		ev     *TEEEvidence
		keyB64 string
		keyID  string
	}{
		{"gate disabled", config.TEEAdmissionConfig{}, good, teeTestEvidence(conf), key.b64, key.keyID},
		{"gpu evidence", teeTestConfig(), good, func() *TEEEvidence {
			e := teeTestEvidence(conf)
			e.GPU = json.RawMessage(`{"kind":"nvidia_cc"}`)
			return e
		}(), key.b64, key.keyID},
		{"nvidia kind", teeTestConfig(), good, func() *TEEEvidence { e := teeTestEvidence(conf); e.Kind = "nvidia_cc"; return e }(), key.b64, key.keyID},
		{"missing ehbp key", teeTestConfig(), good, teeTestEvidence(conf), "", ""},
		{"bad key id", teeTestConfig(), good, teeTestEvidence(conf), key.b64, other.keyID},
		{"bad confinement hex", teeTestConfig(), good, func() *TEEEvidence { e := teeTestEvidence(conf); e.ConfinementSHA256 = "zz"; return e }(), key.b64, key.keyID},
		{"empty quote", teeTestConfig(), good, func() *TEEEvidence { e := teeTestEvidence(conf); e.QuoteHex = ""; return e }(), key.b64, key.keyID},
		{"oversized quote", teeTestConfig(), good, func() *TEEEvidence {
			e := teeTestEvidence(conf)
			e.QuoteHex = strings.Repeat("00", tdxdcap.MaxQuoteBytes+1)
			return e
		}(), key.b64, key.keyID},
		{"dcap failure", teeTestConfig(), func([]byte, time.Time) (*tdxdcap.Result, error) {
			return nil, &tdxdcap.Error{Code: "quote_signature", Msg: "bad"}
		}, teeTestEvidence(conf), key.b64, key.keyID},
		{"report_data binds another key", teeTestConfig(), stubVerifier(other, conf, teeTestMeasurements()), teeTestEvidence(conf), key.b64, key.keyID},
		{"report_data binds another confinement", teeTestConfig(), stubVerifier(key, [32]byte{8}, teeTestMeasurements()), teeTestEvidence(conf), key.b64, key.keyID},
		{"measurements not allowlisted", teeTestConfig(), stubVerifier(key, conf, wrongPins), teeTestEvidence(conf), key.b64, key.keyID},
		{"confinement not allowlisted", teeTestConfig(), stubVerifier(key, [32]byte{8}, teeTestMeasurements()), teeTestEvidence([32]byte{8}), key.b64, key.keyID},
		{"zero confinement", teeTestConfig(), stubVerifier(key, [32]byte{}, teeTestMeasurements()), teeTestEvidence([32]byte{}), key.b64, key.keyID},
		{"missing key id", teeTestConfig(), good, teeTestEvidence(conf), key.b64, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			att, err := verifyTEEEvidence(tc.cfg, tc.verify, tc.ev, tc.keyB64, tc.keyID, teeTestNow)
			if att != nil || !errors.Is(err, errTEEAdmission) {
				t.Fatalf("got (%v, %v), want refusal", att, err)
			}
		})
	}
}

// A genuine Intel-signed quote passes DCAP but binds someone else's key, so
// the production verifier must still refuse it.
func TestVerifyTEEEvidenceRealIntelQuoteUnboundKeyRefused(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "verify", "internal", "tee", "testdata", "dcap", "tdx_v5_quote.dat.hex"))
	if err != nil {
		t.Fatalf("read vector: %v", err)
	}
	quoteHex := strings.Join(strings.Fields(string(raw)), "")
	quote, err := hex.DecodeString(quoteHex)
	if err != nil {
		t.Fatalf("vector hex: %v", err)
	}
	res, err := tdxdcap.VerifyQuote(quote, teeTestNow)
	if err != nil {
		t.Fatalf("real vector must pass DCAP: %v", err)
	}
	cfg := config.TEEAdmissionConfig{Enabled: true, AllowedMeasurements: []config.TEEMeasurementPin{{
		Name: "intel-vector", ConfinementSHA256: hex.EncodeToString(res.ReportData[32:]),
		MRTD: res.Measurements.MRTD, RTMR0: res.Measurements.RTMR0, RTMR1: res.Measurements.RTMR1, RTMR2: res.Measurements.RTMR2, RTMR3: res.Measurements.RTMR3,
	}}}
	key := newTEETestKey(t)
	ev := &TEEEvidence{Kind: "intel_tdx", QuoteHex: quoteHex, ConfinementSHA256: hex.EncodeToString(res.ReportData[32:])}
	att, err := verifyTEEEvidence(cfg, nil, ev, key.b64, key.keyID, teeTestNow)
	if att != nil || err == nil || !strings.Contains(err.Error(), "report_data") {
		t.Fatalf("got (%v, %v), want report_data binding refusal", att, err)
	}
}

func TestTEEAttestationRecordedAndClearedOnKeyRotation(t *testing.T) {
	key := newTEETestKey(t)
	rotated := newTEETestKey(t)
	reg := pool.NewRegistry(nil)
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	p := pool.Provider{
		ProviderID: "provider-tee-1", AssignedID: "session-tee-1", Hostname: "host.local",
		ModelID: "model-a", ModelParamsB: 7, RAMGB: 16, MaxContextTokens: 4096, MaxConcurrency: 1,
		SlotsFree: 1, SlotsTotal: 1, Tier: pool.TierPinned, State: pool.StateReady,
		InferencePath: pool.InferencePathWSTunneled, AuthState: pool.AuthBearerValidated,
	}
	reg.RegisterAt(&p, serverConn, teeTestNow)
	s := &Server{pool: reg, log: zerolog.Nop(), now: func() time.Time { return teeTestNow }}

	att := &pool.TEEAttestation{Kind: pool.TEEAttestationKindIntelTDX, KeyID: key.keyID, KeyConfigSHA256: sha256.Sum256(key.raw)}
	if reg.SetTEEAttestation(p.ProviderID, p.AssignedID, *att) {
		t.Fatal("attestation recorded before the session advertised its EHBP key")
	}
	s.acceptEHBPKey(p.ProviderID, p.AssignedID, key.b64, key.keyID)
	// Same truncated key id, different config bytes: never recorded.
	collide := *att
	collide.KeyConfigSHA256 = sha256.Sum256(rotated.raw)
	if reg.SetTEEAttestation(p.ProviderID, p.AssignedID, collide) || s.recordTEEAttestation(p.ProviderID, p.AssignedID, &collide) {
		t.Fatal("attestation recorded for a config whose digest differs")
	}
	if got, _ := reg.Resolve(p.ProviderID, p.AssignedID); got.PrivacyAssuranceTier("") != "relay_blind_unattested" {
		t.Fatalf("unattested tier = %q", got.PrivacyAssuranceTier(""))
	}
	if !s.recordTEEAttestation(p.ProviderID, p.AssignedID, att) {
		t.Fatal("recordTEEAttestation refused a bound attestation")
	}
	got, ok := reg.Resolve(p.ProviderID, p.AssignedID)
	if !ok || !got.ConfidentialComputeAttested() || got.PrivacyAssuranceTier("code_bound_attested") != "confidential_compute_attested" {
		t.Fatalf("provider not attested after record: %#v", got.TEEAttestation)
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "measurement_pin") || strings.Contains(string(raw), "tee_attestation") {
		t.Fatalf("attestation serialized with provider: %s", raw)
	}
	if reg.SetTEEAttestation(p.ProviderID, "other-session", *att) {
		t.Fatal("attestation recorded for another session")
	}
	s.acceptEHBPKey(p.ProviderID, p.AssignedID, rotated.b64, rotated.keyID)
	got, _ = reg.Resolve(p.ProviderID, p.AssignedID)
	if got.TEEAttestation != nil || got.ConfidentialComputeAttested() {
		t.Fatalf("rotated key kept attestation: %#v", got.TEEAttestation)
	}
}

func TestParseHelloTEEEvidence(t *testing.T) {
	base := map[string]any{
		"type": "hello", "version": 1, "tier": 1, "provider_id": "p", "hostname": "h", "model_id": "m",
		"model_params_b": 7, "ram_gb": 16, "max_context_tokens": 4096, "max_concurrency": 1,
		"throughput_tps_estimate": 10, "binary_version": "0.0.0-fixture",
	}
	payload, _ := json.Marshal(base)
	h, _, err := ParseHello(payload)
	if err != nil || h.TEEEvidence != nil {
		t.Fatalf("no evidence: (%v, %v)", h.TEEEvidence, err)
	}
	base["tee_evidence"] = map[string]any{"kind": "intel_tdx", "quote": "04", "confinement_sha256": strings.Repeat("ab", 32)}
	payload, _ = json.Marshal(base)
	h, _, err = ParseHello(payload)
	if err != nil || h.TEEEvidence == nil || h.TEEEvidence.Kind != "intel_tdx" {
		t.Fatalf("evidence: (%#v, %v)", h.TEEEvidence, err)
	}
	for _, bad := range []map[string]any{
		{"kind": "intel_tdx", "quote": "04", "confinement_sha256": strings.Repeat("ab", 32), "nvidia": map[string]any{}},
		{"kind": "intel_tdx", "quote": "04", "confinement_sha256": strings.Repeat("ab", 32), "GPUEvidence": "x"},
	} {
		base["tee_evidence"] = bad
		payload, _ = json.Marshal(base)
		if _, field, err := ParseHello(payload); err == nil || field != "tee_evidence" {
			t.Fatalf("unknown evidence key accepted: %v field=%q err=%v", bad, field, err)
		}
	}
	base["tee_evidence"] = "not-an-object"
	payload, _ = json.Marshal(base)
	if _, field, err := ParseHello(payload); err == nil || field != "tee_evidence" {
		t.Fatalf("malformed evidence: field=%q err=%v", field, err)
	}
}

func TestTEEAttestationEligible(t *testing.T) {
	for name, p := range map[string]*pool.Provider{
		"bearer validated": {AuthState: pool.AuthBearerValidated},
	} {
		if !teeAttestationEligible(p, true) {
			t.Fatalf("%s: refused", name)
		}
	}
	if teeAttestationEligible(&pool.Provider{AuthState: pool.AuthBearerValidated}, false) {
		t.Fatal("eligible without a validated bearer")
	}
	for name, p := range map[string]*pool.Provider{
		"nil":                nil,
		"self minted":        {AuthState: pool.AuthSelfMinted},
		"no issuer":          {},
		"sandboxed":          {AuthState: pool.AuthBearerValidated, AdmissionSandboxed: true},
		"credential bypass":  {AuthState: pool.AuthBearerValidated, AdmissionSandboxCredentialBypassed: true},
		"bearerless replace": {AuthState: pool.AuthBearerlessDuplicate},
		"verified loopback":  {AuthState: pool.AuthBearerValidated, VerifiedNVIDIALoopback: true},
	} {
		if teeAttestationEligible(p, true) {
			t.Fatalf("%s: eligible", name)
		}
	}
}

func TestTEEClaimAuthenticated(t *testing.T) {
	if !teeClaimAuthenticated(providerAuth{validated: true, providerID: "p"}, "p") {
		t.Fatal("matching token refused")
	}
	for name, a := range map[string]providerAuth{
		"unvalidated":    {providerID: "p"},
		"other provider": {validated: true, providerID: "q"},
		"no provider id": {validated: true},
	} {
		if teeClaimAuthenticated(a, "p") {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// The largest accepted tee_evidence must fit in the handshake read limit with
// room for the rest of the hello (keys, identity, attestation fields).
func TestTEEEvidenceFitsHandshakeLimit(t *testing.T) {
	const headroom = 64 << 10
	if int64(maxTEEEvidenceBytes)+headroom > maxHandshakeMessageBytes {
		t.Fatalf("tee_evidence max %d + %d headroom exceeds handshake limit %d", maxTEEEvidenceBytes, headroom, maxHandshakeMessageBytes)
	}
}
