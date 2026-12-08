package cli

import (
	"context"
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
	var requireAttested bool
	var requireRAMOnly bool
	var asJSON bool
	var quiet bool
	var timeout time.Duration

	fs.StringVar(&targetURL, "url", "", "base URL of the Malibu TEE gateway/enclave (e.g. https://api.malibu.tech)")
	fs.StringVar(&expectedConf, "expected-confinement-hash", "", "optional 64-hex SHA-256 confinement profile digest to pin")
	fs.BoolVar(&requireAttested, "require-attested", true, "require a valid hardware TDX quote committing to report_data")
	fs.BoolVar(&requireRAMOnly, "require-ram-only", true, "require ram_only_key=true")
	fs.BoolVar(&asJSON, "json", false, "output structured JSON")
	fs.BoolVar(&quiet, "quiet", false, "suppress stdout output (exit code only)")
	fs.DurationVar(&timeout, "timeout", 10*time.Second, "HTTP fetch timeout")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitValid
		}
		return exitUsage
	}
	if strings.TrimSpace(targetURL) == "" {
		fmt.Fprintln(stderr, "usage error: --url is required (e.g. macprovider-verify tee --url https://api.malibu.tech)")
		return exitUsage
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	res, err := tee.FetchAndVerify(ctx, httpClient, targetURL, tee.VerifyOptions{
		ExpectedConfinementHash: expectedConf,
		RequireAttested:         requireAttested,
		RequireRAMOnlyKey:       requireRAMOnly,
	})
	if err != nil {
		if !quiet {
			if asJSON {
				_ = json.NewEncoder(stdout).Encode(map[string]any{
					"valid":  false,
					"status": "INCONCLUSIVE",
					"error":  err.Error(),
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
			fmt.Fprintf(stdout, "%s  boundary=%s key_id=%s ram_only=%v attested=%v\n",
				res.Status, res.Boundary, res.KeyID, res.RAMOnlyKey, res.Attested)
			if res.OHTTPKeysSHA256 != "" {
				fmt.Fprintf(stdout, "  ohttp_keys_sha256: %s\n", res.OHTTPKeysSHA256)
			}
			if res.ConfinementHash != "" {
				fmt.Fprintf(stdout, "  confinement_hash:  %s\n", res.ConfinementHash)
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
