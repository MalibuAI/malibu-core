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
	var requireAttested bool
	var requireRAMOnly bool
	var allowInsecureHTTP bool
	var asJSON bool
	var quiet bool
	var timeout time.Duration

	fs.StringVar(&targetURL, "url", "", "base URL of the Malibu TEE gateway/enclave (e.g. https://api.malibu.tech)")
	fs.StringVar(&expectedConf, "expected-confinement-hash", "", "optional 64-hex SHA-256 confinement profile digest to pin")
	fs.StringVar(&expectedWeight, "expected-weight-hash", "", "optional 64-hex dm-verity model weight root hash to pin (#18)")
	fs.StringVar(&expectedProof, "expected-binary-proof", "", "optional 64-hex Tier 3 binary ZDR proof digest to pin (#15)")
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

	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	res, err := tee.FetchAndVerify(ctx, httpClient, targetURL, tee.VerifyOptions{
		ExpectedConfinementHash: expectedConf,
		ExpectedWeightRootHash:  expectedWeight,
		ExpectedBinaryProofHash: expectedProof,
		RequireAttested:         requireAttested,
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
			fmt.Fprintf(stdout, "  note: structural TDX report_data binding verified; Intel DCAP PCK signature verification is not performed locally\n")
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
