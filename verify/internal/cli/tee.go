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
	var expectedMRConfigID, expectedMROwner, expectedMROwnerConfig string
	var expectedAppID, expectedKeyProviderID string
	var requireAppIdentity bool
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
	fs.StringVar(&expectedMRConfigID, "expected-mrconfigid", "", "optional 96-hex Intel TDX MRCONFIGID to pin (requires a DCAP-verified quote)")
	fs.StringVar(&expectedMROwner, "expected-mrowner", "", "optional 96-hex Intel TDX MROWNER to pin (requires a DCAP-verified quote)")
	fs.StringVar(&expectedMROwnerConfig, "expected-mrownerconfig", "", "optional 96-hex Intel TDX MROWNERCONFIG to pin (requires a DCAP-verified quote)")
	fs.StringVar(&expectedAppID, "expected-app-id", "", "optional 40-hex (lowercase) dstack app-id to pin, read from the replayed RTMR3 event log (requires a DCAP-verified quote)")
	fs.StringVar(&expectedKeyProviderID, "expected-key-provider-id", "", "optional lowercase-hex KMS key-provider id to pin, read from the replayed RTMR3 event log (requires a DCAP-verified quote)")
	fs.BoolVar(&requireAppIdentity, "require-app-identity", false, "require Malibu app identity: replay the event log and pin MRTD, RTMR0-2 (any image tuple listed in sdk/reference/malibu-tee-reference.json), app-id and key-provider id. Explicit pin flags are enforced strictly alongside the reference values. Does not pin the release (RTMR3 / compose_hash)")
	fs.BoolVar(&requireQuoteSig, "require-quote-signature", true, "when a quote is checked (attested bundle, --require-attested, or a quote present), require Intel DCAP verification: quote signature, Intel TD QE identity, PCK chain to the pinned Intel SGX Root CA, TD policy (non-debug, non-migratable, no reserved TD-under-debug attribute bits, Intel-signed TDX module). false records DCAP failures (including TD policy failures) as advisory and the result is at best PARTIAL")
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
		if trimmed := tee.TrimASCII(pin.val); trimmed != "" {
			if b, err := hex.DecodeString(trimmed); err != nil || len(b) != 32 {
				fmt.Fprintf(stderr, "usage error: %s must be 64 hex characters\n", pin.flagName)
				return exitUsage
			}
		}
	}

	measurementPins := []struct{ flagName, val string }{{"--expected-mrtd", expectedMRTD}}
	for i, v := range expectedRTMR {
		measurementPins = append(measurementPins, struct{ flagName, val string }{fmt.Sprintf("--expected-rtmr%d", i), v})
	}
	measurementPins = append(measurementPins,
		struct{ flagName, val string }{"--expected-mrconfigid", expectedMRConfigID},
		struct{ flagName, val string }{"--expected-mrowner", expectedMROwner},
		struct{ flagName, val string }{"--expected-mrownerconfig", expectedMROwnerConfig},
	)
	for _, pin := range measurementPins {
		if tee.TrimASCII(pin.val) != "" && !tee.ValidateMeasurementPin(pin.val) {
			fmt.Fprintf(stderr, "usage error: %s must be 96 hex characters\n", pin.flagName)
			return exitUsage
		}
	}

	if expectedAppID != "" && !isLowerHexLen(expectedAppID, 40) {
		fmt.Fprintln(stderr, "usage error: --expected-app-id must be 40 lowercase hex characters")
		return exitUsage
	}
	if expectedKeyProviderID != "" && !isLowerHexLen(expectedKeyProviderID, -1) {
		fmt.Fprintln(stderr, "usage error: --expected-key-provider-id must be lowercase hex of even length")
		return exitUsage
	}
	var callerPins []string
	var expectedImages []tee.ImagePin
	if requireAppIdentity {
		preset := tee.MalibuAppIdentityOptions()
		expectedImages = preset.ExpectedImages
		callerPins = computeAppIdentityCallerPins(preset, expectedMRTD, expectedRTMR, expectedAppID, expectedKeyProviderID)
		fill := func(dst *string, v string) {
			if tee.TrimASCII(*dst) == "" {
				*dst = v
			}
		}
		fill(&expectedAppID, preset.ExpectedAppID)
		fill(&expectedKeyProviderID, preset.ExpectedKeyProviderID)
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
		ExpectedImages:          expectedImages,
		ExpectedMRConfigID:      expectedMRConfigID,
		ExpectedMROwner:         expectedMROwner,
		ExpectedMROwnerConfig:   expectedMROwnerConfig,
		ExpectedAppID:           expectedAppID,
		ExpectedKeyProviderID:   expectedKeyProviderID,
		RequireAppIdentity:      requireAppIdentity,
		RequireAttested:         requireAttested,
		AllowUnsignedQuote:      !requireQuoteSig,
		RequireRAMOnlyKey:       requireRAMOnly,
		AllowInsecureHTTP:       allowInsecureHTTP,
		Now:                     teeNow(),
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

	res.AppIdentityCallerPins = callerPins

	if !quiet {
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
		} else {
			// Bundle-supplied strings are quoted so control characters cannot rewrite the line.
			fmt.Fprintf(stdout, "%s  boundary=%q key_id=%q ram_only=%v attested=%v dcap_sig_verified=%v\n",
				res.Status, res.Boundary, res.KeyID, res.RAMOnlyKey, res.Attested, res.QuoteSignatureVerified)
			if res.OHTTPKeysSHA256 != "" {
				fmt.Fprintf(stdout, "  ohttp_keys_sha256: %s\n", res.OHTTPKeysSHA256)
			}
			if res.ConfinementHash != "" {
				fmt.Fprintf(stdout, "  confinement_hash:  %q\n", res.ConfinementHash)
			}
			if m := res.TDXMeasurements; m != nil {
				fmt.Fprintf(stdout, "  mrtd:  %s\n  rtmr0: %s\n  rtmr1: %s\n  rtmr2: %s\n  rtmr3: %s\n  td_attributes: %s\n", m.MRTD, m.RTMR0, m.RTMR1, m.RTMR2, m.RTMR3, m.TDAttributes)
			}
			if res.AppIdentityPinned {
				fmt.Fprintf(stdout, "  app_identity: pinned (MRTD, RTMR0-2, app-id and key-provider id match the replayed event log)\n")
			}
			if res.AppID != "" {
				fmt.Fprintf(stdout, "  app_id:          %s\n", res.AppID)
			}
			if res.KeyProviderID != "" {
				fmt.Fprintf(stdout, "  key_provider_id: %s\n", res.KeyProviderID)
			}
			if len(res.AppIdentityCallerPins) > 0 {
				fmt.Fprintf(stdout, "  NOTE: caller-supplied app-identity flags differ from Malibu's reference (%s); image flags are enforced strictly alongside the reference tuples\n", strings.Join(res.AppIdentityCallerPins, ", "))
			}
			if res.QuoteSignatureVerified {
				fmt.Fprintf(stdout, "  note: Intel DCAP quote, TD Quoting Enclave identity, PCK chain to pinned Intel SGX Root CA, and %s verified\n", tdPolicyText)
			} else if !(len(res.Checks) == 1 && res.Checks[0].Name == "bundle_format") {
				fmt.Fprintf(stdout, "  note: no Intel DCAP-verified quote is bound to this key\n")
			}
			for _, l := range res.Limitations {
				fmt.Fprintf(stdout, "  LIMITATION: %s\n", limitationText(l, res.AppIdentityPinned))
			}
			for _, reason := range res.Reasons {
				fmt.Fprintf(stdout, "  FAIL: %s\n", reason)
			}
		}
	}

	switch res.Status {
	case tee.StatusValid:
		return exitValid
	case tee.StatusPartial:
		return exitPartial
	}
	return exitInvalid
}

func limitationText(l string, appIdentityPinned bool) string {
	switch l {
	case tee.LimitationNoDCAPQuote:
		return "no Intel DCAP-verified TDX quote (hardware attestation not established)"
	case tee.LimitationCodeNotPinned:
		if appIdentityPinned {
			return "exact code identity not pinned: app identity is pinned, but which Malibu release (compose_hash) runs is decided by the app's KMS; add --expected-rtmr3 for exact code identity"
		}
		return "code identity not pinned: pass --expected-mrtd and --expected-rtmr0..3 to prove which image and app run in the TD, or --require-app-identity to pin the Malibu image and app"
	case tee.LimitationTCBNotEvaluated:
		return "TCB level and PCK revocation not evaluated against Intel PCS collateral"
	}
	return l
}

const tdPolicyText = "TD policy (non-debug, non-migratable, no reserved TD-under-debug attribute bits, Intel-signed TDX module)"

// teeNow is the verification time (zero means time.Now()); tests override it
// to check committed real quotes after their certificates expire.
var teeNow = func() time.Time { return time.Time{} }

// computeAppIdentityCallerPins records caller-supplied flags that differ from
// Malibu's reference. Image flags are matched against whole reference tuples
// (so a cross-tuple combination is flagged even if each value appears in a
// different tuple), while strict-AND verification itself always runs in tee.
func computeAppIdentityCallerPins(preset tee.VerifyOptions, expectedMRTD string, expectedRTMR [4]string, expectedAppID, expectedKeyProviderID string) []string {
	var callerPins []string
	imgFlags := []struct{ flagName, val string }{
		{"--expected-mrtd", strings.ToLower(tee.TrimASCII(expectedMRTD))},
		{"--expected-rtmr0", strings.ToLower(tee.TrimASCII(expectedRTMR[0]))},
		{"--expected-rtmr1", strings.ToLower(tee.TrimASCII(expectedRTMR[1]))},
		{"--expected-rtmr2", strings.ToLower(tee.TrimASCII(expectedRTMR[2]))},
	}
	refField := func(img tee.ImagePin, field string) string {
		switch field {
		case "--expected-mrtd":
			return img.MRTD
		case "--expected-rtmr0":
			return img.RTMR0
		case "--expected-rtmr1":
			return img.RTMR1
		case "--expected-rtmr2":
			return img.RTMR2
		}
		return ""
	}
	var suppliedImgFlags []struct{ flagName, val string }
	for _, p := range imgFlags {
		if p.val != "" {
			suppliedImgFlags = append(suppliedImgFlags, p)
		}
	}
	if len(suppliedImgFlags) > 0 {
		tupleMatchesAll := false
		for _, img := range preset.ExpectedImages {
			ok := true
			for _, p := range suppliedImgFlags {
				if p.val != refField(img, p.flagName) {
					ok = false
					break
				}
			}
			if ok {
				tupleMatchesAll = true
				break
			}
		}
		if !tupleMatchesAll {
			for _, p := range suppliedImgFlags {
				inAny := false
				for _, img := range preset.ExpectedImages {
					if p.val == refField(img, p.flagName) {
						inAny = true
						break
					}
				}
				if !inAny {
					callerPins = append(callerPins, p.flagName)
				}
			}
			if len(callerPins) == 0 {
				for _, p := range suppliedImgFlags {
					callerPins = append(callerPins, p.flagName)
				}
			}
		}
	}
	for _, p := range []struct{ flagName, val, ref string }{
		{"--expected-app-id", expectedAppID, preset.ExpectedAppID},
		{"--expected-key-provider-id", expectedKeyProviderID, preset.ExpectedKeyProviderID},
	} {
		if v := strings.ToLower(tee.TrimASCII(p.val)); v != "" && v != p.ref {
			callerPins = append(callerPins, p.flagName)
		}
	}
	return callerPins
}

// isLowerHexLen: lowercase hex of exactly n characters, or (n < 0) non-empty
// lowercase hex of even length.
func isLowerHexLen(s string, n int) bool {
	if (n < 0 && (s == "" || len(s)%2 != 0)) || (n >= 0 && len(s) != n) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}
