package ws

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider/verify/tdxdcap"
)

// TEEEvidence is a provider's confidential-compute claim in hello,
// auth_request initial (malibu-core#40). Kind "intel_tdx" carries a hex TDX
// quote whose report_data must be SHA256(ehbp_key_config) || confinement
// hash. GPU evidence (nvidia_cc) is recognised only to be refused: no GPU
// verifier is wired yet, so a GPU claim never admits.
type TEEEvidence struct {
	Kind              string          `json:"kind"`
	QuoteHex          string          `json:"quote"`
	ConfinementSHA256 string          `json:"confinement_sha256"`
	GPU               json.RawMessage `json:"gpu,omitempty"`
}

const (
	teeEvidenceKindIntelTDX = pool.TEEAttestationKindIntelTDX
	maxTEEEvidenceBytes     = 2*tdxdcap.MaxQuoteBytes + 1024
	teeAttestationFailed    = "tee_attestation_failed"
)

var errTEEAdmission = errors.New("tee admission refused")

// teeQuoteVerifier verifies a raw TDX quote. It is tdxdcap.VerifyQuote (the
// pinned Intel root) outside tests.
type teeQuoteVerifier func(raw []byte, now time.Time) (*tdxdcap.Result, error)

func parseTEEEvidence(raw map[string]json.RawMessage, out **TEEEvidence) (string, error) {
	v, ok := raw["tee_evidence"]
	if !ok || string(v) == "null" {
		return "", nil
	}
	if len(v) > maxTEEEvidenceBytes {
		return "tee_evidence", fmt.Errorf("tee_evidence exceeds %d bytes", maxTEEEvidenceBytes)
	}
	// Unknown keys are refused, so evidence (GPU or otherwise) can never be
	// sent under a name admission does not check and be silently dropped.
	var ev TEEEvidence
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil {
		return "tee_evidence", err
	}
	if dec.More() {
		return "tee_evidence", errors.New("trailing data after tee_evidence")
	}
	*out = &ev
	return "", nil
}

func teeAdmissionErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errTEEAdmission, fmt.Sprintf(format, args...))
}

// verifyTEEEvidence checks a provider's TEE claim before the session is
// registered. A nil claim returns (nil, nil). Any present claim either
// verifies fully or returns an error; the caller closes the connection.
func verifyTEEEvidence(cfg config.TEEAdmissionConfig, verify teeQuoteVerifier, ev *TEEEvidence, ehbpConfigB64, ehbpKeyID string, now time.Time) (*pool.TEEAttestation, error) {
	if ev == nil {
		return nil, nil
	}
	if !cfg.Enabled {
		return nil, teeAdmissionErr("tee admission is disabled on this coordinator")
	}
	if len(ev.GPU) > 0 && string(ev.GPU) != "null" {
		return nil, teeAdmissionErr("gpu confidential-computing evidence is not supported yet")
	}
	if ev.Kind != teeEvidenceKindIntelTDX {
		return nil, teeAdmissionErr("unsupported tee evidence kind")
	}
	if ehbpConfigB64 == "" || strings.TrimSpace(ehbpKeyID) == "" {
		return nil, teeAdmissionErr("tee evidence requires an ehbp_key_config and matching ehbp_key_id to bind")
	}
	keyID, keyConfig, err := pool.ParseAndValidateEHBPKey(ehbpConfigB64, ehbpKeyID)
	if err != nil || len(keyConfig) == 0 {
		return nil, teeAdmissionErr("invalid ehbp key")
	}
	confinement, err := hex.DecodeString(strings.TrimSpace(ev.ConfinementSHA256))
	if err != nil || len(confinement) != 32 || bytes.Equal(confinement, make([]byte, 32)) {
		return nil, teeAdmissionErr("confinement_sha256 must be 64 hex characters and not all zero")
	}
	quote, err := hex.DecodeString(strings.TrimSpace(ev.QuoteHex))
	if err != nil || len(quote) == 0 || len(quote) > tdxdcap.MaxQuoteBytes {
		return nil, teeAdmissionErr("quote must be hex of at most %d bytes", tdxdcap.MaxQuoteBytes)
	}
	if verify == nil {
		verify = tdxdcap.VerifyQuote
	}
	res, err := verify(quote, now)
	if err != nil || res == nil {
		code := tdxdcap.ErrorCode(err)
		if code == "" {
			code = "unknown"
		}
		return nil, teeAdmissionErr("dcap verification failed (%s)", code)
	}
	var confinementHash [32]byte
	copy(confinementHash[:], confinement)
	if err := ehbp.VerifyReportDataWithConfinement(keyConfig, confinementHash, res.ReportData); err != nil {
		return nil, teeAdmissionErr("quote report_data does not bind the ehbp key and confinement profile")
	}
	pin, ok := matchTEEMeasurementPin(cfg.AllowedMeasurements, res.Measurements, confinement)
	if !ok {
		return nil, teeAdmissionErr("td measurements and confinement profile are not on the allowlist")
	}
	return &pool.TEEAttestation{
		Kind:              teeEvidenceKindIntelTDX,
		KeyID:             keyID,
		KeyConfigSHA256:   sha256.Sum256(keyConfig),
		TCBStatus:         pool.TEETCBStatusNotEvaluated,
		ConfinementSHA256: hex.EncodeToString(confinement),
		MeasurementPin:    pin,
		MRTD:              strings.ToLower(res.Measurements.MRTD),
		QuoteVersion:      res.QuoteVersion,
		VerifiedAt:        now.UTC(),
	}, nil
}

func teeMeasurementEqual(want, got string) bool {
	w, err1 := hex.DecodeString(strings.TrimSpace(want))
	g, err2 := hex.DecodeString(strings.TrimSpace(got))
	return err1 == nil && err2 == nil && len(w) == 48 && len(g) == 48 && subtle.ConstantTimeCompare(w, g) == 1
}

// matchTEEMeasurementPin returns the name of the first allowlist entry whose
// MRTD and RTMR0-3 all equal the quote's and whose confinement hash equals
// the report_data-bound one.
func matchTEEMeasurementPin(pins []config.TEEMeasurementPin, m tdxdcap.Measurements, confinement []byte) (string, bool) {
	for i, pin := range pins {
		wantConfinement, err := hex.DecodeString(strings.TrimSpace(pin.ConfinementSHA256))
		if err == nil && len(wantConfinement) == 32 && subtle.ConstantTimeCompare(wantConfinement, confinement) == 1 &&
			teeMeasurementEqual(pin.MRTD, m.MRTD) &&
			teeMeasurementEqual(pin.RTMR0, m.RTMR0) &&
			teeMeasurementEqual(pin.RTMR1, m.RTMR1) &&
			teeMeasurementEqual(pin.RTMR2, m.RTMR2) &&
			teeMeasurementEqual(pin.RTMR3, m.RTMR3) {
			name := strings.TrimSpace(pin.Name)
			if name == "" {
				name = fmt.Sprintf("allowed_measurements[%d]", i)
			}
			return name, true
		}
	}
	return "", false
}

// admitTEEEvidence verifies a handshake's TEE claim with the server's config
// and clock. The verified attestation is recorded after registration with
// recordTEEAttestation.
func (s *Server) admitTEEEvidence(providerID string, ev *TEEEvidence, ehbpConfigB64, ehbpKeyID string) (*pool.TEEAttestation, error) {
	att, err := verifyTEEEvidence(s.cfg.TEEAdmission, s.teeVerifier, ev, ehbpConfigB64, ehbpKeyID, s.now())
	if err != nil {
		s.log.Warn().Err(err).Str("provider_id", providerID).Msg("tee admission refused")
	}
	return att, err
}

// teeAttestationEligible reports whether a session being registered may carry
// a confidential-compute attestation: only a session whose connection
// presented a validated bearer token (bearerValidated), that was not admitted
// tokenless, self-minted or as a bearerless duplicate, and that is outside
// every admission sandbox (golden provider-onboarding
// TEEAttestationRequiresOnlineActiveToken). A TEE claim on any other session
// is refused, never downgraded.
func teeAttestationEligible(entry *pool.Provider, bearerValidated bool) bool {
	if !bearerValidated || !teeAttestationAdmissible(entry) || entry.AdmissionSandboxCredentialBypassed {
		return false
	}
	return entry.AuthState == "" || entry.AuthState == pool.AuthBearerValidated
}

// teeClaimAuthenticated reports whether the connection's validated bearer
// token belongs to the provider_id making the TEE claim.
func teeClaimAuthenticated(auth providerAuth, providerID string) bool {
	return auth.validated && auth.providerID != "" && auth.providerID == providerID
}

// teeAttestationAdmissible is the part of eligibility known as soon as
// admission is prepared, before any reservation or token mint: the session is
// not sandboxed and is not a verified NVIDIA loopback runtime (golden
// provider-onboarding: loopback_admission == 'none').
func teeAttestationAdmissible(entry *pool.Provider) bool {
	return entry != nil && !entry.AdmissionSandboxed && !entry.VerifiedNVIDIALoopback
}

// recordTEEAttestation stores verified evidence on the registered session. It
// returns false when evidence was verified but could not be recorded; the
// caller then closes the session (fail closed). No evidence returns true.
func (s *Server) recordTEEAttestation(providerID, assignedID string, att *pool.TEEAttestation) bool {
	if att == nil {
		return true
	}
	if s == nil || s.pool == nil || !s.pool.SetTEEAttestation(providerID, assignedID, *att) {
		if s != nil {
			s.log.Warn().Str("provider_id", providerID).Msg("tee attestation not recorded: session key changed; closing")
		}
		return false
	}
	s.log.Info().Str("provider_id", providerID).Str("measurement_pin", att.MeasurementPin).Str("tcb_status", att.TCBStatus).Msg("tee attestation verified")
	return true
}
