// Package tee verifies Malibu Intel TDX hardware attestation bundles bound to
// EHBP RFC 9458 HPKE keys and Confined ZDR profile digests (SPEC-054, #20).
//
// Scope: this stdlib-only verifier parses Intel TDX v4/v5 quotes, verifies the
// Intel DCAP ECDSA-P256 quote signature, QE report, and PCK certificate chain
// against a pinned Intel SGX Root CA (see dcap.go), checks constant-time
// `report_data` binding (`SHA256(ohttp-keys) || confinement_hash`), and can pin
// expected MRTD / RTMR0-3 measurements. `Result.QuoteSignatureVerified` is true
// only when the full DCAP chain verified. TCB level, QE Identity, and PCK CRL
// collateral from Intel PCS are not evaluated (`tcb_status: not_evaluated`).
//
// Zero external dependencies (Go standard library only).
package tee

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// ReportDataSize is the Intel TDX 64-byte report_data commitment length.
	ReportDataSize = 64
	// KeysPath is the RFC 9458 / EHBP key discovery endpoint.
	KeysPath = "/.well-known/hpke-keys"
	// AttestationPath is the Malibu TEE attestation bundle endpoint.
	AttestationPath = "/v1/ehbp/attestation"

	tdxQuoteHeaderSize       = 48
	tdxTeeTypeTDX            = 0x00000081
	tdxBodyReportDataOffset  = 520
	tdxQuoteV5BodyDescriptor = 6
	tdxV5BodyTypeTD10        = 2
	tdxV5BodySizeTD10        = 584
	tdxV5BodyTypeTD15        = 3
	tdxV5BodySizeTD15        = 648
	maxResponseBytes         = 1 << 20
)

// AttestationBundle mirrors ehbp.TDXAttestationBundle returned by GET /v1/ehbp/attestation.
type AttestationBundle struct {
	KeyID                string `json:"key_id"`
	OHTTPKeysSHA256      string `json:"ohttp_keys_sha256"`
	ReportDataHex        string `json:"report_data_hex"`
	ConfinementHash      string `json:"confinement_hash,omitempty"`
	ModelWeightRootHash  string `json:"model_weight_root_hash,omitempty"`
	BinaryZDRProofSHA256 string `json:"binary_zdr_proof_sha256,omitempty"`
	Boundary             string `json:"boundary"`
	RAMOnlyKey           bool   `json:"ram_only_key"`
	Attested             bool   `json:"attested"`
	QuoteHex             string `json:"quote,omitempty"`
	EventLog             string `json:"event_log,omitempty"`
}

// VerifyOptions controls fail-closed policy checks during TEE attestation verification.
type VerifyOptions struct {
	ExpectedConfinementHash string
	ExpectedWeightRootHash  string
	ExpectedBinaryProofHash string
	// ExpectedMRTD / ExpectedRTMR pin 96-hex (48-byte) TD measurements. Pins
	// are only satisfied by measurements from a DCAP-verified quote.
	ExpectedMRTD          string
	ExpectedRTMR          [4]string
	RequireAttested       bool
	RequireRAMOnlyKey     bool
	RequireQuoteSignature bool
	AllowInsecureHTTP     bool
	// Now overrides the certificate validity time (zero means time.Now()).
	Now time.Time
}

// TCBStatusNotEvaluated reports that Intel PCS TCB/QE Identity/CRL collateral was not checked.
const TCBStatusNotEvaluated = "not_evaluated"

// CheckResult records an individual cryptographic or policy check outcome.
type CheckResult struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// Result is the structured verification output for `macprovider-verify tee`.
type Result struct {
	Valid                  bool             `json:"valid"`
	Status                 string           `json:"status"`
	QuoteSignatureVerified bool             `json:"quote_signature_verified"`
	KeyID                  string           `json:"key_id,omitempty"`
	OHTTPKeysSHA256        string           `json:"ohttp_keys_sha256,omitempty"`
	ReportDataHex          string           `json:"report_data_hex,omitempty"`
	ConfinementHash        string           `json:"confinement_hash,omitempty"`
	ModelWeightRootHash    string           `json:"model_weight_root_hash,omitempty"`
	BinaryZDRProofSHA256   string           `json:"binary_zdr_proof_sha256,omitempty"`
	Boundary               string           `json:"boundary,omitempty"`
	RAMOnlyKey             bool             `json:"ram_only_key"`
	Attested               bool             `json:"attested"`
	QuoteVersion           int              `json:"quote_version,omitempty"`
	TDXMeasurements        *TDXMeasurements `json:"tdx_measurements,omitempty"`
	PCKRootSHA256          string           `json:"pck_root_sha256,omitempty"`
	TCBStatus              string           `json:"tcb_status,omitempty"`
	Checks                 []CheckResult    `json:"checks"`
	Reasons                []string         `json:"reasons,omitempty"`
}

// ParseTDXQuoteReportData extracts the 64-byte report_data and quote version
// from a hex-encoded Intel TDX v4 or v5 quote, validating tee_type == 0x00000081
// and (for v5) body_type (TD 1.0 = 2 or TD 1.5 = 3) and body_size.
func ParseTDXQuoteReportData(quoteHex string) ([ReportDataSize]byte, int, error) {
	var out [ReportDataSize]byte
	raw, err := hex.DecodeString(strings.TrimSpace(quoteHex))
	if err != nil {
		return out, 0, errors.New("tdx quote is not valid hex")
	}
	if len(raw) < tdxQuoteHeaderSize {
		return out, 0, errors.New("tdx quote shorter than 48-byte header")
	}
	version := int(binary.LittleEndian.Uint16(raw[0:2]))
	teeType := binary.LittleEndian.Uint32(raw[4:8])
	if teeType != tdxTeeTypeTDX {
		return out, version, fmt.Errorf("unexpected quote tee_type 0x%08x (want TDX 0x%08x)", teeType, tdxTeeTypeTDX)
	}
	var off int
	switch version {
	case 4:
		off = tdxQuoteHeaderSize + tdxBodyReportDataOffset
		if len(raw) < tdxQuoteHeaderSize+tdxV5BodySizeTD10 {
			return out, version, errors.New("tdx v4 quote truncated before end of TD 1.0 body")
		}
	case 5:
		if len(raw) < tdxQuoteHeaderSize+tdxQuoteV5BodyDescriptor {
			return out, version, errors.New("tdx v5 quote truncated before body descriptor")
		}
		bodyType := binary.LittleEndian.Uint16(raw[tdxQuoteHeaderSize : tdxQuoteHeaderSize+2])
		bodySize := binary.LittleEndian.Uint32(raw[tdxQuoteHeaderSize+2 : tdxQuoteHeaderSize+6])
		switch bodyType {
		case tdxV5BodyTypeTD10:
			if bodySize != tdxV5BodySizeTD10 {
				return out, version, fmt.Errorf("tdx v5 TD1.0 body_size = %d, want %d", bodySize, tdxV5BodySizeTD10)
			}
		case tdxV5BodyTypeTD15:
			if bodySize != tdxV5BodySizeTD15 {
				return out, version, fmt.Errorf("tdx v5 TD1.5 body_size = %d, want %d", bodySize, tdxV5BodySizeTD15)
			}
		default:
			return out, version, fmt.Errorf("unsupported tdx v5 body_type %d (want TD1.0=2 or TD1.5=3)", bodyType)
		}
		if len(raw) < tdxQuoteHeaderSize+tdxQuoteV5BodyDescriptor+int(bodySize) {
			return out, version, errors.New("tdx v5 quote truncated before end of TD body")
		}
		off = tdxQuoteHeaderSize + tdxQuoteV5BodyDescriptor + tdxBodyReportDataOffset
	default:
		return out, version, fmt.Errorf("unsupported tdx quote version %d", version)
	}
	copy(out[:], raw[off:off+ReportDataSize])
	return out, version, nil
}

// Verify checks that ohttpKeys and bundle are cryptographically bound in constant time
// and satisfy all requested Confined ZDR and TDX attestation policies.
func Verify(ohttpKeys []byte, bundle AttestationBundle, opts VerifyOptions) Result {
	res := Result{
		QuoteSignatureVerified: false,
		KeyID:                  bundle.KeyID,
		ConfinementHash:        strings.ToLower(strings.TrimSpace(bundle.ConfinementHash)),
		ModelWeightRootHash:    strings.ToLower(strings.TrimSpace(bundle.ModelWeightRootHash)),
		BinaryZDRProofSHA256:   strings.ToLower(strings.TrimSpace(bundle.BinaryZDRProofSHA256)),
		Boundary:               strings.ToLower(strings.TrimSpace(bundle.Boundary)),
		RAMOnlyKey:             bundle.RAMOnlyKey,
		Attested:               bundle.Attested,
	}

	fail := func(name, reason string) {
		res.Checks = append(res.Checks, CheckResult{Name: name, Passed: false, Detail: reason})
		res.Reasons = append(res.Reasons, reason)
	}
	pass := func(name, detail string) {
		res.Checks = append(res.Checks, CheckResult{Name: name, Passed: true, Detail: detail})
	}

	// 1. OHTTP keys non-empty & SHA-256 matches bundle.ohttp_keys_sha256
	if len(ohttpKeys) == 0 {
		fail("ohttp_keys_present", "ohttp-keys payload is empty")
	} else {
		sum := sha256.Sum256(ohttpKeys)
		computedHex := hex.EncodeToString(sum[:])
		res.OHTTPKeysSHA256 = computedHex
		claimed, err := hex.DecodeString(strings.TrimSpace(bundle.OHTTPKeysSHA256))
		if err != nil || len(claimed) != 32 || subtle.ConstantTimeCompare(sum[:], claimed) != 1 {
			fail("ohttp_keys_sha256", "bundle ohttp_keys_sha256 does not match SHA256(/.well-known/hpke-keys)")
		} else {
			pass("ohttp_keys_sha256", computedHex)
		}

		// 2. report_data_hex parses to 64 bytes and commits to SHA256(ohttp-keys) in [0:32]
		rdBytes, rdErr := hex.DecodeString(strings.TrimSpace(bundle.ReportDataHex))
		if rdErr != nil || len(rdBytes) != ReportDataSize {
			fail("report_data_format", "report_data_hex must be 128 hex characters (64 bytes)")
		} else {
			res.ReportDataHex = hex.EncodeToString(rdBytes)
			if subtle.ConstantTimeCompare(sum[:], rdBytes[:32]) != 1 {
				fail("report_data_keys_binding", "report_data[0:32] does not match SHA256(ohttp-keys)")
			} else {
				pass("report_data_keys_binding", "report_data[0:32] matches SHA256(ohttp-keys)")
			}

			// 3. report_data[32:64] commits to confinement_hash (or zeros if unset)
			var expectedConf [32]byte
			confStr := strings.TrimSpace(bundle.ConfinementHash)
			if confStr != "" {
				decConf, decErr := hex.DecodeString(confStr)
				if decErr != nil || len(decConf) != 32 {
					fail("confinement_hash_format", "bundle confinement_hash must be 64 hex characters")
				} else {
					copy(expectedConf[:], decConf)
					if subtle.ConstantTimeCompare(expectedConf[:], rdBytes[32:]) != 1 {
						fail("report_data_confinement_binding", "report_data[32:64] does not match bundle confinement_hash")
					} else {
						pass("report_data_confinement_binding", hex.EncodeToString(expectedConf[:]))
					}
				}
			} else {
				if subtle.ConstantTimeCompare(expectedConf[:], rdBytes[32:]) != 1 {
					fail("report_data_confinement_binding", "report_data[32:64] is non-zero but bundle confinement_hash is empty")
				} else {
					pass("report_data_confinement_binding", "zeroed (no confinement profile hash declared)")
				}
			}

			// 4. Optional pinned expected confinement hash check
			if wantConf := strings.TrimSpace(opts.ExpectedConfinementHash); wantConf != "" {
				wantBytes, wantErr := hex.DecodeString(wantConf)
				if wantErr != nil || len(wantBytes) != 32 {
					fail("expected_confinement_hash", "expected confinement hash must be 64 hex characters")
				} else if subtle.ConstantTimeCompare(wantBytes, rdBytes[32:]) != 1 {
					fail("expected_confinement_hash", "report_data[32:64] does not match expected confinement hash")
				} else {
					pass("expected_confinement_hash", strings.ToLower(wantConf))
				}
			}

			// 5. Boundary enforcement when hardware attestation is required
			if opts.RequireAttested {
				if res.Boundary != "tee" && res.Boundary != "enclave" {
					fail("enclave_boundary", fmt.Sprintf("boundary %q is not a hardware enclave (want 'tee' or 'enclave')", res.Boundary))
				} else {
					pass("enclave_boundary", res.Boundary)
				}
			}

			// 6. TDX quote: Intel DCAP signature chain, then report_data binding
			if bundle.Attested || opts.RequireAttested || opts.RequireQuoteSignature || strings.TrimSpace(bundle.QuoteHex) != "" {
				if !bundle.Attested || strings.TrimSpace(bundle.QuoteHex) == "" {
					fail("tdx_quote_present", "TDX hardware attestation quote is missing or unattested")
				} else {
					verifyQuote(&res, bundle.QuoteHex, rdBytes, opts, pass, fail)
				}
			}
		}
	}

	// 6b. Optional pinned TD measurements (only from a DCAP-verified quote)
	checkMeasurementPins(&res, opts, pass, fail)

	// 7. RAM-only HPKE key policy
	if opts.RequireRAMOnlyKey {
		if !bundle.RAMOnlyKey {
			fail("ram_only_key", "enclave does not report ram_only_key=true")
		} else {
			pass("ram_only_key", "ephemeral RAM-only HPKE key active")
		}
	}

	// 8. Optional pinned dm-verity model weight root hash (#18)
	if wantWeight := strings.TrimSpace(opts.ExpectedWeightRootHash); wantWeight != "" {
		wantBytes, wErr := hex.DecodeString(wantWeight)
		gotBytes, gErr := hex.DecodeString(res.ModelWeightRootHash)
		if wErr != nil || len(wantBytes) != 32 {
			fail("expected_weight_root_hash", "expected weight root hash must be 64 hex characters")
		} else if gErr != nil || len(gotBytes) != 32 || subtle.ConstantTimeCompare(wantBytes, gotBytes) != 1 {
			fail("expected_weight_root_hash", "bundle model_weight_root_hash does not match expected dm-verity root hash")
		} else {
			pass("expected_weight_root_hash", strings.ToLower(wantWeight))
		}
	}

	// 9. Optional pinned Tier 3 binary ZDR proof digest (#15)
	if wantProof := strings.TrimSpace(opts.ExpectedBinaryProofHash); wantProof != "" {
		wantBytes, wErr := hex.DecodeString(wantProof)
		gotBytes, gErr := hex.DecodeString(res.BinaryZDRProofSHA256)
		if wErr != nil || len(wantBytes) != 32 {
			fail("expected_binary_zdr_proof", "expected binary ZDR proof hash must be 64 hex characters")
		} else if gErr != nil || len(gotBytes) != 32 || subtle.ConstantTimeCompare(wantBytes, gotBytes) != 1 {
			fail("expected_binary_zdr_proof", "bundle binary_zdr_proof_sha256 does not match expected binary ZDR proof digest")
		} else {
			pass("expected_binary_zdr_proof", strings.ToLower(wantProof))
		}
	}

	if len(res.Reasons) == 0 {
		res.Valid = true
		res.Status = "VALID"
	} else {
		res.Valid = false
		res.Status = "INVALID"
	}
	return res
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// FetchAndVerify retrieves /.well-known/hpke-keys and /v1/ehbp/attestation from
// baseURL (requiring HTTPS for non-loopback hosts unless AllowInsecureHTTP is
// set, blocking redirects, and checking Content-Type) and verifies their binding.
func FetchAndVerify(ctx context.Context, client *http.Client, baseURL string, opts VerifyOptions) (Result, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Host == "" {
		return Result{}, fmt.Errorf("invalid base URL %q", baseURL)
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !opts.AllowInsecureHTTP && !isLoopbackHost(parsed.Hostname()) {
			return Result{}, fmt.Errorf("refusing cleartext http:// for non-loopback host %q (pass --allow-insecure-http to override)", parsed.Hostname())
		}
	default:
		return Result{}, fmt.Errorf("unsupported URL scheme %q (want https)", parsed.Scheme)
	}

	var safeClient http.Client
	if client != nil {
		safeClient = *client
	}
	safeClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return errors.New("HTTP redirects are disallowed during TEE attestation verification")
	}

	base := strings.TrimRight(parsed.String(), "/")
	keysBytes, err := fetchBytes(ctx, &safeClient, base+KeysPath, "application/ohttp-keys")
	if err != nil {
		return Result{}, fmt.Errorf("fetch %s: %w", KeysPath, err)
	}
	attBytes, err := fetchBytes(ctx, &safeClient, base+AttestationPath, "application/json")
	if err != nil {
		return Result{}, fmt.Errorf("fetch %s: %w", AttestationPath, err)
	}
	var bundle AttestationBundle
	if err := json.Unmarshal(attBytes, &bundle); err != nil {
		return Result{}, fmt.Errorf("decode %s: %w", AttestationPath, err)
	}
	return Verify(keysBytes, bundle, opts), nil
}

func fetchBytes(ctx context.Context, client *http.Client, targetURL, expectedMediaType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	if expectedMediaType != "" {
		ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
		mediaType, _, parseErr := mime.ParseMediaType(ct)
		if parseErr != nil || !strings.EqualFold(mediaType, expectedMediaType) {
			return nil, fmt.Errorf("unexpected Content-Type %q (want %s)", ct, expectedMediaType)
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBytes {
		return nil, errors.New("response exceeds 1 MiB limit")
	}
	return data, nil
}
