package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider/verify/internal/tee"
)

// RunTEE executes the `macprovider-verify tee` subcommand, verifying live Intel TDX
// hardware attestation and EHBP HPKE key + confinement binding for a Malibu enclave.
func RunTEE(args []string, stdout, stderr io.Writer) int {
	return runTEEWithClient(args, stdout, stderr, nil)
}

func runTEEWithClient(args []string, stdout, stderr io.Writer, httpClient *http.Client) int {
	fs := flag.NewFlagSet("tee", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var targetURL string
	var expectedConf string
	var expectedWeight string
	var expectedProof string
	var expectedMRTD string
	var expectedRTMR [4]string
	var requireAttested bool
	var requireQuoteSig bool
	var requireRAMOnly bool
	var allowInsecureHTTP bool
	var asJSON bool
	var quiet bool
	var timeout time.Duration

	fs.StringVar(&targetURL, "url", "", "base URL of the Malibu TEE gateway/enclave (e.g. https://api.malibu.tech)")
	fs.StringVar(&expectedConf, "expected-confinement-hash", "", "optional 64-hex SHA-256 confinement profile digest to pin")
	fs.StringVar(&expectedWeight, "expected-weight-hash", "", "optional 64-hex dm-verity model weight root hash to pin (#18)")
	fs.StringVar(&expectedProof, "expected-binary-proof", "", "optional 64-hex Tier 3 binary ZDR proof digest to pin (#15)")
	fs.StringVar(&expectedMRTD, "expected-mrtd", "", "optional 96-hex Intel TDX MRTD to pin (requires a DCAP-verified quote)")
	for i := range expectedRTMR {
		fs.StringVar(&expectedRTMR[i], fmt.Sprintf("expected-rtmr%d", i), "", fmt.Sprintf("optional 96-hex Intel TDX RTMR%d to pin (requires a DCAP-verified quote)", i))
	}
	fs.BoolVar(&requireQuoteSig, "require-quote-signature", true, "require Intel DCAP verification (quote signature, Intel TD QE identity, PCK chain to the pinned Intel SGX Root CA, non-debug TD); applies whenever a quote is checked, including with --require-attested=false")
	fs.BoolVar(&requireAttested, "require-attested", true, "require a valid hardware TDX quote committing to report_data")
	fs.BoolVar(&requireRAMOnly, "require-ram-only", true, "require ram_only_key=true")
	fs.BoolVar(&allowInsecureHTTP, "allow-insecure-http", false, "allow cleartext http:// for non-loopback hosts (not recommended)")
	fs.BoolVar(&asJSON, "json", false, "output structured JSON")
	fs.BoolVar(&quiet, "quiet", false, "suppress stdout output (exit code only)")
	fs.DurationVar(&timeout, "timeout", 10*time.Second, "HTTP fetch timeout")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitValid
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "usage error: unexpected positional arguments: %v\n", fs.Args())
		return exitUsage
	}
	if strings.TrimSpace(targetURL) == "" {
		fmt.Fprintln(stderr, "usage error: --url is required (e.g. macprovider-verify tee --url https://api.malibu.tech)")
		return exitUsage
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "usage error: --timeout must be positive")
		return exitUsage
	}
	for _, pin := range []struct {
		flagName string
		val      string
	}{
		{"--expected-confinement-hash", expectedConf},
		{"--expected-weight-hash", expectedWeight},
		{"--expected-binary-proof", expectedProof},
	} {
		if trimmed := strings.TrimSpace(pin.val); trimmed != "" {
			if b, err := hex.DecodeString(trimmed); err != nil || len(b) != 32 {
				fmt.Fprintf(stderr, "usage error: %s must be 64 hex characters\n", pin.flagName)
				return exitUsage
			}
		}
	}

	measurementPins := map[string]string{"--expected-mrtd": expectedMRTD}
	for i, v := range expectedRTMR {
		measurementPins[fmt.Sprintf("--expected-rtmr%d", i)] = v
	}
	for flagName, v := range measurementPins {
		if strings.TrimSpace(v) != "" && !tee.ValidateMeasurementPin(v) {
			fmt.Fprintf(stderr, "usage error: %s must be 96 hex characters\n", flagName)
			return exitUsage
		}
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	res, err := tee.FetchAndVerify(ctx, httpClient, targetURL, tee.VerifyOptions{
		ExpectedConfinementHash: expectedConf,
		ExpectedWeightRootHash:  expectedWeight,
		ExpectedBinaryProofHash: expectedProof,
		ExpectedMRTD:            expectedMRTD,
		ExpectedRTMR:            expectedRTMR,
		RequireAttested:         requireAttested,
		AllowUnsignedQuote:      !requireQuoteSig,
		RequireRAMOnlyKey:       requireRAMOnly,
		AllowInsecureHTTP:       allowInsecureHTTP,
	})
	if err != nil {
		if !quiet {
			if asJSON {
				enc := json.NewEncoder(stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(map[string]any{
					"valid":                    false,
					"status":                   "INCONCLUSIVE",
					"quote_signature_verified": false,
					"error":                    err.Error(),
				})
			} else {
				fmt.Fprintf(stderr, "INCONCLUSIVE: %v\n", err)
			}
		}
		return exitInconclusive
	}

	if !quiet {
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
		} else {
			fmt.Fprintf(stdout, "%s  boundary=%s key_id=%s ram_only=%v attested=%v dcap_sig_verified=%v\n",
				res.Status, res.Boundary, res.KeyID, res.RAMOnlyKey, res.Attested, res.QuoteSignatureVerified)
			if res.OHTTPKeysSHA256 != "" {
				fmt.Fprintf(stdout, "  ohttp_keys_sha256: %s\n", res.OHTTPKeysSHA256)
			}
			if res.ConfinementHash != "" {
				fmt.Fprintf(stdout, "  confinement_hash:  %s\n", res.ConfinementHash)
			}
			if m := res.TDXMeasurements; m != nil {
				fmt.Fprintf(stdout, "  mrtd:  %s\n  rtmr0: %s\n  rtmr1: %s\n  rtmr2: %s\n  rtmr3: %s\n  td_attributes: %s\n", m.MRTD, m.RTMR0, m.RTMR1, m.RTMR2, m.RTMR3, m.TDAttributes)
			}
			if res.QuoteSignatureVerified {
				fmt.Fprintf(stdout, "  note: Intel DCAP quote signature, QE report, and PCK chain verified to pinned Intel SGX Root CA; TCB status not evaluated\n")
			} else {
				fmt.Fprintf(stdout, "  note: Intel DCAP quote signature NOT verified (structural report_data binding only)\n")
			}
			for _, reason := range res.Reasons {
				fmt.Fprintf(stdout, "  FAIL: %s\n", reason)
			}
		}
	}

	if res.Valid {
		return exitValid
	}
	return exitInvalid
}
