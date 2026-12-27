// Package tee verifies Malibu Intel TDX hardware attestation bundles bound to
// EHBP RFC 9458 HPKE keys and Confined ZDR profile digests (SPEC-054, #20).
//
// Scope: this stdlib-only verifier parses Intel TDX v4/v5 quotes, verifies the
// Intel DCAP ECDSA-P256 quote signature, Intel TD Quoting Enclave identity,
// PCK certificate chain against a pinned Intel SGX Root CA, and TD policy (see
// dcap.go and pckcert.go; SPEC-054-R006), checks constant-time `report_data`
// binding (`SHA256(ohttp-keys) || confinement_hash`), and can pin TD
// measurements. On request it replays the event log and pins the Malibu app
// identity (eventlog.go, sdk/reference/APP-IDENTITY.md). `Result.QuoteSignatureVerified` is true only when the full DCAP
// chain verified. TCB level, QE Identity TCB levels, and PCK CRL collateral
// from Intel PCS are not evaluated (`tcb_status: not_evaluated`), so a passing
// result is reported as PARTIAL until that and code-identity pins are in place.
//
// Zero external dependencies (Go standard library only).
package tee

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"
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
	maxKeysBytes             = 64 << 10 // same caps as the web relay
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

// ImagePin is a complete 4-register Intel TDX firmware/OS image tuple
// (MRTD, RTMR0-2). All four fields must be 96-hex strings and match the same
// DCAP-verified quote simultaneously.
type ImagePin struct {
	MRTD  string `json:"mrtd"`
	RTMR0 string `json:"rtmr0"`
	RTMR1 string `json:"rtmr1"`
	RTMR2 string `json:"rtmr2"`
}

// VerifyOptions controls fail-closed policy checks during TEE attestation verification.
type VerifyOptions struct {
	ExpectedConfinementHash string
	ExpectedWeightRootHash  string
	ExpectedBinaryProofHash string
	// ExpectedMRTD / ExpectedRTMR pin 96-hex (48-byte) TD measurements. Pins
	// are only satisfied by measurements from a DCAP-verified quote.
	ExpectedMRTD string
	ExpectedRTMR [4]string
	// ExpectedImages pins a set of complete 4-register image tuples
	// (MRTD, RTMR0-2). Nil means unset; a non-nil empty slice or any malformed
	// entry fails closed. A quote satisfies ExpectedImages only when a single
	// entry matches all four registers simultaneously. When combined with
	// ExpectedMRTD or ExpectedRTMR[0:3], both must pass (strict AND).
	ExpectedImages []ImagePin
	// ExpectedMRConfigID / ExpectedMROwner / ExpectedMROwnerConfig pin the
	// 48-byte TD configuration fields the same way.
	ExpectedMRConfigID    string
	ExpectedMROwner       string
	ExpectedMROwnerConfig string
	// ExpectedAppID (40 lowercase hex) and ExpectedKeyProviderID (lowercase
	// hex) pin the dstack app-id and KMS key-provider id read from the
	// replayed RTMR3 event log (sdk/reference/APP-IDENTITY.md). Together with
	// ExpectedMRTD and ExpectedRTMR[0:3] they give Result.AppIdentityPinned,
	// which stays valid across Malibu releases. Empty means unset; the event
	// log is replayed only when one of these or RequireAppIdentity is set.
	ExpectedAppID         string
	ExpectedKeyProviderID string
	// RequireAppIdentity fails closed unless Result.AppIdentityPinned (see
	// MalibuAppIdentityOptions).
	RequireAppIdentity bool
	RequireAttested    bool
	RequireRAMOnlyKey  bool
	// AllowUnsignedQuote downgrades a failed Intel DCAP check to an advisory
	// result. The zero value requires a DCAP-verified quote whenever a quote
	// is checked.
	AllowUnsignedQuote bool
	AllowInsecureHTTP  bool
	// Now overrides the certificate validity time (zero means time.Now()).
	Now time.Time
}

// TCBStatusNotEvaluated reports that Intel PCS TCB/QE Identity/CRL collateral was not checked.
const TCBStatusNotEvaluated = "not_evaluated"

// Result statuses. PARTIAL means every required check passed but the result
// does not establish everything a buyer relies on; Limitations says what.
const (
	StatusValid   = "VALID"
	StatusPartial = "PARTIAL"
	StatusInvalid = "INVALID"
)

// Limitations reported on a PARTIAL result.
const (
	LimitationNoDCAPQuote     = "quote_not_dcap_verified"
	LimitationCodeNotPinned   = "code_identity_not_pinned"
	LimitationTCBNotEvaluated = "tcb_not_evaluated"
)

// CheckResult records an individual cryptographic or policy check outcome.
type CheckResult struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	// Advisory marks a failed check that policy did not require; it never
	// makes the result INVALID.
	Advisory bool   `json:"advisory,omitempty"`
	Detail   string `json:"detail,omitempty"`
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
	// CodeIdentityPinned is true when MRTD and RTMR0-3 were all pinned and
	// matched a DCAP-verified quote.
	CodeIdentityPinned bool `json:"code_identity_pinned"`
	// AppIdentityPinned is true when MRTD, RTMR0-2, the app-id and the KMS
	// key-provider id were all pinned and matched the DCAP-verified quote and
	// its replayed event log. It does not pin which release (compose_hash)
	// runs and never sets CodeIdentityPinned.
	AppIdentityPinned bool `json:"app_identity_pinned"`
	// AppID / KeyProviderID come from the replayed event log; empty unless
	// app identity was requested and the event log verified.
	AppID         string `json:"app_id,omitempty"`
	KeyProviderID string `json:"key_provider_id,omitempty"`
	// AppIdentityCallerPins lists the app-identity pin flags (for example
	// "--expected-app-id") whose caller-supplied value differs from the Malibu
	// reference value. Set only by the CLI under --require-app-identity.
	// Image flags (--expected-mrtd, --expected-rtmr0..2) are enforced strictly
	// alongside the reference tuples; --expected-app-id and
	// --expected-key-provider-id override the reference defaults.
	AppIdentityCallerPins []string      `json:"app_identity_caller_pins,omitempty"`
	Limitations           []string      `json:"limitations,omitempty"`
	Checks                []CheckResult `json:"checks"`
	Reasons               []string      `json:"reasons,omitempty"`
}

// ParseTDXQuoteReportData extracts the 64-byte report_data and quote version
// from a hex-encoded Intel TDX v4 or v5 quote, validating tee_type == 0x00000081
// and (for v5) body_type (TD 1.0 = 2 or TD 1.5 = 3) and body_size.
func ParseTDXQuoteReportData(quoteHex string) ([ReportDataSize]byte, int, error) {
	var out [ReportDataSize]byte
	raw, err := hex.DecodeString(trimASCII(quoteHex))
	if err != nil {
		return out, 0, errors.New("tdx quote is not valid hex")
	}
	version, body, _, err := parseTDXQuoteBody(raw)
	if err != nil {
		return out, version, err
	}
	copy(out[:], body[tdxBodyReportDataOffset:tdxBodyReportDataOffset+ReportDataSize])
	return out, version, nil
}

// Verify checks that ohttpKeys and bundle are cryptographically bound in constant time
// and satisfy all requested Confined ZDR and TDX attestation policies.
func Verify(ohttpKeys []byte, bundle AttestationBundle, opts VerifyOptions) Result {
	res := Result{
		QuoteSignatureVerified: false,
		KeyID:                  bundle.KeyID,
		ConfinementHash:        asciiLower(trimASCII(bundle.ConfinementHash)),
		ModelWeightRootHash:    asciiLower(trimASCII(bundle.ModelWeightRootHash)),
		BinaryZDRProofSHA256:   asciiLower(trimASCII(bundle.BinaryZDRProofSHA256)),
		Boundary:               asciiLower(trimASCII(bundle.Boundary)),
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
		claimed, err := hex.DecodeString(trimASCII(bundle.OHTTPKeysSHA256))
		if err != nil || len(claimed) != 32 || subtle.ConstantTimeCompare(sum[:], claimed) != 1 {
			fail("ohttp_keys_sha256", "bundle ohttp_keys_sha256 does not match SHA256(/.well-known/hpke-keys)")
		} else {
			pass("ohttp_keys_sha256", computedHex)
		}

		// 2. report_data_hex parses to 64 bytes and commits to SHA256(ohttp-keys) in [0:32]
		rdBytes, rdErr := hex.DecodeString(trimASCII(bundle.ReportDataHex))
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
			confStr := trimASCII(bundle.ConfinementHash)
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
			if wantConf := trimASCII(opts.ExpectedConfinementHash); wantConf != "" {
				wantBytes, wantErr := hex.DecodeString(wantConf)
				if wantErr != nil || len(wantBytes) != 32 {
					fail("expected_confinement_hash", "expected confinement hash must be 64 hex characters")
				} else if subtle.ConstantTimeCompare(wantBytes, rdBytes[32:]) != 1 {
					fail("expected_confinement_hash", "report_data[32:64] does not match expected confinement hash")
				} else {
					pass("expected_confinement_hash", asciiLower(wantConf))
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
			if bundle.Attested || opts.RequireAttested || trimASCII(bundle.QuoteHex) != "" {
				if !bundle.Attested || trimASCII(bundle.QuoteHex) == "" {
					fail("tdx_quote_present", "TDX hardware attestation quote is missing or unattested")
				} else {
					verifyQuote(&res, bundle.QuoteHex, rdBytes, opts, pass, fail)
				}
			}
		}
	}

	// 6b. Optional pinned TD measurements (only from a DCAP-verified quote)
	matchedPins := checkMeasurementPins(&res, opts, pass, fail)

	// 6c. Optional app identity: image pins + replayed RTMR3 app-id and key-provider
	checkAppIdentity(&res, bundle, opts, matchedPins, pass, fail)

	// 7. RAM-only HPKE key policy
	if opts.RequireRAMOnlyKey {
		if !bundle.RAMOnlyKey {
			fail("ram_only_key", "enclave does not report ram_only_key=true")
		} else {
			pass("ram_only_key", "ephemeral RAM-only HPKE key active")
		}
	}

	// 8. Optional pinned dm-verity model weight root hash (#18)
	if wantWeight := trimASCII(opts.ExpectedWeightRootHash); wantWeight != "" {
		wantBytes, wErr := hex.DecodeString(wantWeight)
		gotBytes, gErr := hex.DecodeString(res.ModelWeightRootHash)
		if wErr != nil || len(wantBytes) != 32 {
			fail("expected_weight_root_hash", "expected weight root hash must be 64 hex characters")
		} else if gErr != nil || len(gotBytes) != 32 || subtle.ConstantTimeCompare(wantBytes, gotBytes) != 1 {
			fail("expected_weight_root_hash", "bundle model_weight_root_hash does not match expected dm-verity root hash")
		} else {
			pass("expected_weight_root_hash", asciiLower(wantWeight))
		}
	}

	// 9. Optional pinned Tier 3 binary ZDR proof digest (#15)
	if wantProof := trimASCII(opts.ExpectedBinaryProofHash); wantProof != "" {
		wantBytes, wErr := hex.DecodeString(wantProof)
		gotBytes, gErr := hex.DecodeString(res.BinaryZDRProofSHA256)
		if wErr != nil || len(wantBytes) != 32 {
			fail("expected_binary_zdr_proof", "expected binary ZDR proof hash must be 64 hex characters")
		} else if gErr != nil || len(gotBytes) != 32 || subtle.ConstantTimeCompare(wantBytes, gotBytes) != 1 {
			fail("expected_binary_zdr_proof", "bundle binary_zdr_proof_sha256 does not match expected binary ZDR proof digest")
		} else {
			pass("expected_binary_zdr_proof", asciiLower(wantProof))
		}
	}

	if len(res.Reasons) != 0 {
		res.Valid = false
		res.Status = StatusInvalid
		return res
	}
	res.Valid = true
	if !res.QuoteSignatureVerified {
		res.Limitations = append(res.Limitations, LimitationNoDCAPQuote)
	} else {
		if !res.CodeIdentityPinned {
			res.Limitations = append(res.Limitations, LimitationCodeNotPinned)
		}
		if res.TCBStatus == TCBStatusNotEvaluated {
			res.Limitations = append(res.Limitations, LimitationTCBNotEvaluated)
		}
	}
	res.Status = StatusValid
	if len(res.Limitations) > 0 {
		res.Status = StatusPartial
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
	keysBytes, err := fetchBytes(ctx, &safeClient, base+KeysPath, "application/ohttp-keys", maxKeysBytes)
	if err != nil {
		return Result{}, fmt.Errorf("fetch %s: %w", KeysPath, err)
	}
	attBytes, err := fetchBytes(ctx, &safeClient, base+AttestationPath, "application/json", maxResponseBytes)
	if err != nil {
		return Result{}, fmt.Errorf("fetch %s: %w", AttestationPath, err)
	}
	bundle, err := ParseAttestationBundle(attBytes)
	if err != nil {
		return bundleFormatResult(err), nil
	}
	return Verify(keysBytes, bundle, opts), nil
}

// fetchBytes applies the same rules as the web relay (api/tee-attestation.js
// in MalibuAI/malibu), so both verify the same bytes or both refuse.
func fetchBytes(ctx context.Context, client *http.Client, targetURL, expectedMediaType string, maxBytes int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	// Ask for the body as served: no transparent decompression on either side.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	if ce := resp.Header.Values("Content-Encoding"); len(ce) > 0 && !(len(ce) == 1 && asciiLower(trimASCII(ce[0])) == "identity") {
		return nil, fmt.Errorf("unexpected Content-Encoding %q", strings.Join(ce, ", "))
	}
	if expectedMediaType != "" {
		// The media type before any parameters, ASCII-trimmed and compared
		// ASCII case-insensitively. Exactly one value, ASCII only, and no
		// comma: fetch() joins repeated headers with ", " and reads bytes as
		// latin1, so the web relay can only apply these rules to the joined
		// text.
		values := resp.Header.Values("Content-Type")
		ct := strings.Join(values, ", ")
		mediaType, _, _ := strings.Cut(ct, ";")
		if len(values) != 1 || !isASCII(ct) || strings.Contains(ct, ",") || asciiLower(trimASCII(mediaType)) != expectedMediaType {
			return nil, fmt.Errorf("unexpected Content-Type %q (want %s)", ct, expectedMediaType)
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("response exceeds %d byte limit", maxBytes)
	}
	return data, nil
}

// TrimASCII trims ASCII whitespace only; see trimASCII.
func TrimASCII(s string) string { return trimASCII(s) }

// trimASCII trims only ASCII whitespace (space, tab, CR, LF), so this
// verifier and the JavaScript one (which uses the same set) read bundle
// fields identically; strings.TrimSpace and String.prototype.trim disagree
// on U+0085 and U+FEFF.
func trimASCII(s string) string {
	return strings.Trim(s, " \t\r\n")
}

// ParseAttestationBundle strictly decodes a /v1/ehbp/attestation body. It
// rejects anything the web verifier would read differently: a body that is
// not a single JSON object (including a leading byte-order mark), duplicate
// top-level keys, keys that differ from a bundle field only in letter case
// (encoding/json matches keys case-insensitively, JSON.parse does not), and
// bundle fields of the wrong JSON type (null is allowed and means absent).
// Unknown keys are ignored.
func ParseAttestationBundle(raw []byte) (AttestationBundle, error) {
	var bundle AttestationBundle
	if !utf8.Valid(raw) {
		// encoding/json and TextDecoder replace invalid bytes differently.
		return bundle, errors.New("attestation bundle is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return bundle, errors.New("attestation bundle is not a JSON object")
	}
	t := reflect.TypeOf(bundle)
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return bundle, fmt.Errorf("attestation bundle is not valid JSON: %w", err)
		}
		key, _ := tok.(string)
		if seen[key] {
			return bundle, fmt.Errorf("attestation bundle has duplicate key %q", key)
		}
		seen[key] = true
		for i := 0; i < t.NumField(); i++ {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			if name != key && strings.EqualFold(name, key) {
				return bundle, fmt.Errorf("attestation bundle key %q differs from field %q only in case", key, name)
			}
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return bundle, fmt.Errorf("attestation bundle is not valid JSON: %w", err)
		}
	}
	if _, err := dec.Token(); err != nil {
		return bundle, fmt.Errorf("attestation bundle is not valid JSON: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return bundle, errors.New("attestation bundle has data after the JSON object")
	}
	if err := json.Unmarshal(raw, &bundle); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return bundle, fmt.Errorf("attestation bundle field %q has the wrong JSON type (%s)", typeErr.Field, typeErr.Value)
		}
		return bundle, fmt.Errorf("attestation bundle is not valid JSON: %w", err)
	}
	return bundle, nil
}

// bundleFormatResult is the INVALID result for a bundle ParseAttestationBundle rejects.
func bundleFormatResult(err error) Result {
	return Result{
		Status:  StatusInvalid,
		Checks:  []CheckResult{{Name: "bundle_format", Passed: false, Detail: err.Error()}},
		Reasons: []string{err.Error()},
	}
}

// asciiLower lowercases ASCII letters only, as the JavaScript verifier does,
// so non-ASCII text is reported identically by both.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
