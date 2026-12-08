// Package tee verifies Malibu Intel TDX hardware attestation bundles bound to
// EHBP RFC 9458 HPKE keys and Confined ZDR profile digests (SPEC-054, #20).
//
// Zero external dependencies (Go standard library only).
package tee

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	// ReportDataSize is the Intel TDX 64-byte report_data commitment length.
	ReportDataSize = 64
	// KeysPath is the RFC 9458 / EHBP key discovery endpoint.
	KeysPath = "/.well-known/hpke-keys"
	// AttestationPath is the Malibu TEE attestation bundle endpoint.
	AttestationPath = "/v1/ehbp/attestation"

	tdxQuoteHeaderSize       = 48
	tdxBodyReportDataOffset  = 520
	tdxQuoteV5BodyDescriptor = 6
	maxResponseBytes         = 1 << 20
)

// AttestationBundle mirrors ehbp.TDXAttestationBundle returned by GET /v1/ehbp/attestation.
type AttestationBundle struct {
	KeyID           string `json:"key_id"`
	OHTTPKeysSHA256 string `json:"ohttp_keys_sha256"`
	ReportDataHex   string `json:"report_data_hex"`
	ConfinementHash string `json:"confinement_hash,omitempty"`
	Boundary        string `json:"boundary"`
	RAMOnlyKey      bool   `json:"ram_only_key"`
	Attested        bool   `json:"attested"`
	QuoteHex        string `json:"quote,omitempty"`
	EventLog        string `json:"event_log,omitempty"`
}

// VerifyOptions controls fail-closed policy checks during TEE attestation verification.
type VerifyOptions struct {
	ExpectedConfinementHash string
	RequireAttested         bool
	RequireRAMOnlyKey       bool
}

// CheckResult records an individual cryptographic or policy check outcome.
type CheckResult struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// Result is the structured verification output for `macprovider-verify tee`.
type Result struct {
	Valid           bool          `json:"valid"`
	Status          string        `json:"status"`
	KeyID           string        `json:"key_id,omitempty"`
	OHTTPKeysSHA256 string        `json:"ohttp_keys_sha256,omitempty"`
	ReportDataHex   string        `json:"report_data_hex,omitempty"`
	ConfinementHash string        `json:"confinement_hash,omitempty"`
	Boundary        string        `json:"boundary,omitempty"`
	RAMOnlyKey      bool          `json:"ram_only_key"`
	Attested        bool          `json:"attested"`
	QuoteVersion    int           `json:"quote_version,omitempty"`
	Checks          []CheckResult `json:"checks"`
	Reasons         []string      `json:"reasons,omitempty"`
}

// ParseTDXQuoteReportData extracts the 64-byte report_data and quote version
// from a hex-encoded Intel TDX v4 or v5 quote.
func ParseTDXQuoteReportData(quoteHex string) ([ReportDataSize]byte, int, error) {
	var out [ReportDataSize]byte
	raw, err := hex.DecodeString(strings.TrimSpace(quoteHex))
	if err != nil {
		return out, 0, errors.New("tdx quote is not valid hex")
	}
	if len(raw) < 2 {
		return out, 0, errors.New("tdx quote too short")
	}
	version := int(raw[0]) | int(raw[1])<<8
	var off int
	switch version {
	case 4:
		off = tdxQuoteHeaderSize + tdxBodyReportDataOffset
	case 5:
		off = tdxQuoteHeaderSize + tdxQuoteV5BodyDescriptor + tdxBodyReportDataOffset
	default:
		return out, version, fmt.Errorf("unsupported tdx quote version %d", version)
	}
	if len(raw) < off+ReportDataSize {
		return out, version, errors.New("tdx quote truncated before report_data")
	}
	copy(out[:], raw[off:off+ReportDataSize])
	return out, version, nil
}

// Verify checks that ohttpKeys and bundle are cryptographically bound in constant time
// and satisfy all requested Confined ZDR and TDX attestation policies.
func Verify(ohttpKeys []byte, bundle AttestationBundle, opts VerifyOptions) Result {
	res := Result{
		KeyID:           bundle.KeyID,
		ConfinementHash: strings.ToLower(strings.TrimSpace(bundle.ConfinementHash)),
		Boundary:        bundle.Boundary,
		RAMOnlyKey:      bundle.RAMOnlyKey,
		Attested:        bundle.Attested,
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

			// 5. TDX hardware quote report_data binding
			if bundle.Attested || opts.RequireAttested || strings.TrimSpace(bundle.QuoteHex) != "" {
				if !bundle.Attested || strings.TrimSpace(bundle.QuoteHex) == "" {
					fail("tdx_quote_present", "TDX hardware attestation quote is missing or unattested")
				} else {
					quotedRD, qVer, qErr := ParseTDXQuoteReportData(bundle.QuoteHex)
					res.QuoteVersion = qVer
					if qErr != nil {
						fail("tdx_quote_parse", qErr.Error())
					} else if subtle.ConstantTimeCompare(quotedRD[:], rdBytes) != 1 {
						fail("tdx_quote_report_data_binding", "TDX quote embedded report_data does not match report_data_hex")
					} else {
						pass("tdx_quote_report_data_binding", fmt.Sprintf("TDX v%d quote report_data matches", qVer))
					}
				}
			}
		}
	}

	// 6. RAM-only HPKE key policy
	if opts.RequireRAMOnlyKey {
		if !bundle.RAMOnlyKey {
			fail("ram_only_key", "enclave does not report ram_only_key=true")
		} else {
			pass("ram_only_key", "ephemeral RAM-only HPKE key active")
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

// FetchAndVerify retrieves /.well-known/hpke-keys and /v1/ehbp/attestation from
// baseURL and verifies their cryptographic binding.
func FetchAndVerify(ctx context.Context, client *http.Client, baseURL string, opts VerifyOptions) (Result, error) {
	if client == nil {
		client = http.DefaultClient
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return Result{}, errors.New("base URL is required")
	}

	keysBytes, err := fetchBytes(ctx, client, base+KeysPath)
	if err != nil {
		return Result{}, fmt.Errorf("fetch %s: %w", KeysPath, err)
	}
	attBytes, err := fetchBytes(ctx, client, base+AttestationPath)
	if err != nil {
		return Result{}, fmt.Errorf("fetch %s: %w", AttestationPath, err)
	}
	var bundle AttestationBundle
	if err := json.Unmarshal(attBytes, &bundle); err != nil {
		return Result{}, fmt.Errorf("decode %s: %w", AttestationPath, err)
	}
	return Verify(keysBytes, bundle, opts), nil
}

func fetchBytes(ctx context.Context, client *http.Client, targetURL string) ([]byte, error) {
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBytes {
		return nil, errors.New("response exceeds 1 MiB limit")
	}
	return data, nil
}
