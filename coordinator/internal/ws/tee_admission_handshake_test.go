package ws_test

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"github.com/rs/zerolog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/config"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider/verify/tdxdcap"
	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// teeHandshakeFixture is an EHBP key, a stub DCAP verifier whose report_data
// binds that key and a confinement hash, and a coordinator config whose
// allowlist pins the stub's measurements and that confinement.
type teeHandshakeFixture struct {
	keyB64   string
	keyID    string
	evidence map[string]any
	verifier func([]byte, time.Time) (*tdxdcap.Result, error)
	calls    *int
	cfg      func(*config.Config)
}

func newTEEHandshakeFixture(t *testing.T) teeHandshakeFixture {
	t.Helper()
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	raw, err := id.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	confinement := [32]byte{7, 7, 7}
	meas := tdxdcap.Measurements{
		MRTD: strings.Repeat("11", 48), RTMR0: strings.Repeat("20", 48), RTMR1: strings.Repeat("21", 48),
		RTMR2: strings.Repeat("22", 48), RTMR3: strings.Repeat("23", 48),
	}
	calls := 0
	return teeHandshakeFixture{
		keyB64: base64.StdEncoding.EncodeToString(raw),
		keyID:  ehbp.ConfigFingerprint(raw),
		evidence: map[string]any{
			"kind": "intel_tdx", "quote": "0400", "confinement_sha256": hex.EncodeToString(confinement[:]),
		},
		verifier: func([]byte, time.Time) (*tdxdcap.Result, error) {
			calls++
			res := &tdxdcap.Result{QuoteVersion: 4, Measurements: meas}
			sum := ehbp.ConfigSHA256(raw)
			copy(res.ReportData[:32], sum[:])
			copy(res.ReportData[32:], confinement[:])
			return res, nil
		},
		calls: &calls,
		cfg: func(c *config.Config) {
			c.TEEAdmission = config.TEEAdmissionConfig{Enabled: true, AllowedMeasurements: []config.TEEMeasurementPin{{
				Name: "tee-v1", MRTD: meas.MRTD, RTMR0: meas.RTMR0, RTMR1: meas.RTMR1, RTMR2: meas.RTMR2, RTMR3: meas.RTMR3,
				ConfinementSHA256: hex.EncodeToString(confinement[:]),
			}}}
		},
	}
}

// teeIssuedToken opens a real auth store (also the harness token issuer, so a
// validated bearer gets AuthBearerValidated) and issues a token for providerID.
func teeIssuedToken(t *testing.T, providerID string) (*auth.Store, string) {
	t.Helper()
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	_, bearer, err := store.IssueToken(context.Background(), providerID, "tee host")
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	return store, bearer
}

func (f teeHandshakeFixture) addTo(msg map[string]any) map[string]any {
	msg["ehbp_key_config"] = f.keyB64
	msg["ehbp_key_id"] = f.keyID
	msg["tee_evidence"] = f.evidence
	return msg
}

func (f teeHandshakeFixture) harness(t *testing.T, tokens providerws.TokenValidator, extra ...func(*config.Config)) providerHarness {
	t.Helper()
	opts := append([]func(*config.Config){f.cfg}, extra...)
	return newProviderHarnessWithServerOptionsAndLogger(t, tokens, []providerws.Option{providerws.WithTEEQuoteVerifierForTest(f.verifier)}, zerolog.Nop(), opts...)
}

func TestProviderHelloTEEEvidenceRecordsAttestation(t *testing.T) {
	f := newTEEHandshakeFixture(t)
	store, bearer := teeIssuedToken(t, "m4-anon")
	h := f.harness(t, store)
	defer h.HTTP.Close()
	dialer := bearerDialer(bearer)
	conn, _, _, err := dialer.Dial(context.Background(), wsURL(h.HTTP.URL))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := wsutil.WriteClientText(conn, mustJSON(f.addTo(validHello("m4-anon")))); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if got := readFrameType(t, conn); got != "hello_ack" {
		t.Fatalf("first frame = %q, want hello_ack", got)
	}
	eventually(t, func() bool {
		p, ok := h.Registry.Resolve("m4-anon", "")
		return ok && p.ConfidentialComputeAttested() && p.TEEAttestation.MeasurementPin == "tee-v1"
	})
	if *f.calls != 1 {
		t.Fatalf("verifier calls = %d", *f.calls)
	}
}

func TestProviderAuthV2TEEEvidenceRecordsAttestation(t *testing.T) {
	f := newTEEHandshakeFixture(t)
	store, bearer := teeIssuedToken(t, "m4-anon")
	h := f.harness(t, store, func(c *config.Config) {
		c.Providers[0].EndpointURL = ""
	})
	defer h.HTTP.Close()
	dialer := bearerDialer(bearer)
	conn, _, _, err := dialer.Dial(context.Background(), wsURL(h.HTTP.URL))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := wsutil.WriteClientText(conn, mustJSON(f.addTo(validAuthInitialWithFreshKey(t, "m4-anon")))); err != nil {
		t.Fatalf("write auth initial: %v", err)
	}
	challenge := readAuthChallenge(t, conn)
	writeAuthProof(t, conn, challenge, "m4-anon", nil)
	if got := readFrameType(t, conn); got != "auth_response" {
		t.Fatalf("frame after proof = %q, want auth_response", got)
	}
	eventually(t, func() bool {
		p, ok := h.Registry.Resolve("m4-anon", challenge.AssignedID)
		return ok && p.ConfidentialComputeAttested()
	})
}

// A verified claim on a session without a validated bearer token is refused
// before registration, never admitted unattested (golden
// TEEAttestationRequiresOnlineActiveToken).
func TestProviderTEEEvidenceRefusedOnTokenlessSession(t *testing.T) {
	f := newTEEHandshakeFixture(t)
	h := f.harness(t, nil)
	defer h.HTTP.Close()
	code, reason := sendHelloExpectClose(t, h.HTTP.URL, f.addTo(validHello("m4-anon")))
	if code != providerws.CloseInvalidHello || reason != "tee_attestation_failed" {
		t.Fatalf("close = (%d, %q)", code, reason)
	}
	if _, ok := h.Registry.Resolve("m4-anon", ""); ok {
		t.Fatal("tokenless TEE claimant registered")
	}
	if *f.calls != 0 {
		t.Fatalf("verifier calls = %d, want no quote work for an unauthenticated claim", *f.calls)
	}
}

// With a real token issuer, a refused tokenless TEE claim must not mint (and
// strand) a self-serve token: the provider can still onboard afterwards.
func TestProviderTEEEvidenceRefusedBeforeTokenMint(t *testing.T) {
	store, err := auth.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	f := newTEEHandshakeFixture(t)
	h := f.harness(t, store, func(c *config.Config) { c.Auth.RequireProviderTokens = false })
	defer h.HTTP.Close()
	code, reason := sendHelloExpectClose(t, h.HTTP.URL, f.addTo(validHello("tee-fresh")))
	if code != providerws.CloseInvalidHello || reason != "tee_attestation_failed" {
		t.Fatalf("v1 close = (%d, %q)", code, reason)
	}
	conn, _, _, err := gobwas.Dial(context.Background(), wsURL(h.HTTP.URL))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if err := wsutil.WriteClientText(conn, mustJSON(f.addTo(validAuthInitialWithFreshKey(t, "tee-fresh")))); err != nil {
		t.Fatalf("write auth initial: %v", err)
	}
	frame, err := gobwas.ReadFrame(conn)
	_ = conn.Close()
	if err != nil || frame.Header.OpCode != gobwas.OpClose {
		t.Fatalf("v2: frame=%v err=%v, want close", frame.Header.OpCode, err)
	}
	if code, reason := gobwas.ParseCloseFrameData(frame.Payload); code != providerws.CloseInvalidHello || reason != "tee_attestation_failed" {
		t.Fatalf("v2 close = (%d, %q)", code, reason)
	}
	if has, err := store.HasActiveTokenForProvider(context.Background(), "tee-fresh"); err != nil || has {
		t.Fatalf("token minted for a refused TEE claim: has=%v err=%v", has, err)
	}
	if *f.calls != 0 {
		t.Fatalf("verifier calls = %d", *f.calls)
	}
	// The same provider_id still onboards tokenless without evidence.
	conn, _, _, err = gobwas.Dial(context.Background(), wsURL(h.HTTP.URL))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := wsutil.WriteClientText(conn, mustJSON(validHello("tee-fresh"))); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if got := readFrameType(t, conn); got != "hello_ack" {
		t.Fatalf("plain onboarding after refusal = %q, want hello_ack", got)
	}
}

func TestProviderAuthV2TEEEvidenceFailsClosed(t *testing.T) {
	f := newTEEHandshakeFixture(t)
	f.evidence["confinement_sha256"] = strings.Repeat("99", 32)
	store, bearer := teeIssuedToken(t, "m4-anon")
	h := f.harness(t, store, func(c *config.Config) {
		c.Providers[0].EndpointURL = ""
	})
	defer h.HTTP.Close()
	dialer := bearerDialer(bearer)
	conn, br, _, err := dialer.Dial(context.Background(), wsURL(h.HTTP.URL))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if br != nil {
		t.Fatal("unexpected buffered handshake bytes")
	}
	if err := wsutil.WriteClientText(conn, mustJSON(f.addTo(validAuthInitialWithFreshKey(t, "m4-anon")))); err != nil {
		t.Fatalf("write auth initial: %v", err)
	}
	frame, err := gobwas.ReadFrame(conn)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if frame.Header.OpCode != gobwas.OpClose {
		t.Fatalf("op = %v, want close before any challenge", frame.Header.OpCode)
	}
	if code, reason := gobwas.ParseCloseFrameData(frame.Payload); code != providerws.CloseInvalidHello || reason != "tee_attestation_failed" {
		t.Fatalf("close = (%d, %q)", code, reason)
	}
	if _, ok := h.Registry.Resolve("m4-anon", ""); ok {
		t.Fatal("refused TEE claimant registered")
	}
}
