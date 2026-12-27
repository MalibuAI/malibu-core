package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider/verify/internal/tee"
)

func TestRunTEEReturnsValidInvalidAndUsageExitCodes(t *testing.T) {
	keys := []byte("ohttp-cli-test-keys")
	keySum := sha256.Sum256(keys)
	confSum := sha256.Sum256([]byte("cli-seccomp-v1"))
	var rd [tee.ReportDataSize]byte
	copy(rd[:32], keySum[:])
	copy(rd[32:], confSum[:])

	quoteRaw := make([]byte, 48+584)
	binary.LittleEndian.PutUint16(quoteRaw[0:2], 4)
	binary.LittleEndian.PutUint32(quoteRaw[4:8], 0x00000081)
	copy(quoteRaw[48+520:], rd[:])

	bundle := tee.AttestationBundle{
		KeyID:           "ehbp-cli",
		OHTTPKeysSHA256: hex.EncodeToString(keySum[:]),
		ReportDataHex:   hex.EncodeToString(rd[:]),
		ConfinementHash: hex.EncodeToString(confSum[:]),
		Boundary:        "tee",
		RAMOnlyKey:      true,
		Attested:        true,
		QuoteHex:        hex.EncodeToString(quoteRaw),
	}

	mux := http.NewServeMux()
	mux.HandleFunc(tee.KeysPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ohttp-keys")
		_, _ = w.Write(keys)
	})
	mux.HandleFunc(tee.AttestationPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(bundle)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var out, errBuf bytes.Buffer
	// The default requires an Intel DCAP-signed quote: an unsigned synthetic quote fails closed.
	if code := runTEEWithClient([]string{"--url", srv.URL, "--json"}, &out, &errBuf, srv.Client()); code != exitInvalid {
		t.Fatalf("unsigned quote with default --require-quote-signature exit = %d, want %d", code, exitInvalid)
	}
	out.Reset()
	errBuf.Reset()

	// Measurement pins must be 96 hex characters.
	if code := runTEEWithClient([]string{"--url", srv.URL, "--expected-rtmr3", "abcd"}, &out, &errBuf, srv.Client()); code != exitUsage {
		t.Fatalf("bad --expected-rtmr3 exit = %d, want %d", code, exitUsage)
	}
	out.Reset()
	errBuf.Reset()

	code := runTEEWithClient([]string{
		"--url", srv.URL,
		"--expected-confinement-hash", hex.EncodeToString(confSum[:]),
		"--require-quote-signature=false",
		"--json",
	}, &out, &errBuf, srv.Client())
	if code != exitPartial {
		t.Fatalf("exit = %d, want %d (PARTIAL); stdout=%s stderr=%s", code, exitPartial, out.String(), errBuf.String())
	}
	var parsed tee.Result
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal JSON output: %v", err)
	}
	if !parsed.Valid || parsed.Status != tee.StatusPartial || parsed.QuoteSignatureVerified || len(parsed.Limitations) == 0 {
		t.Fatalf("unexpected JSON result: %+v", parsed)
	}

	// Trailing positional arg must fail with exitUsage (64)
	out.Reset()
	errBuf.Reset()
	if code := runTEEWithClient([]string{"--url", srv.URL, "stray-arg"}, &out, &errBuf, srv.Client()); code != exitUsage {
		t.Fatalf("stray positional arg exit = %d, want %d", code, exitUsage)
	}

	// Malformed --expected-confinement-hash must fail with exitUsage (64)
	out.Reset()
	errBuf.Reset()
	if code := runTEEWithClient([]string{"--url", srv.URL, "--expected-confinement-hash", "not-hex"}, &out, &errBuf, srv.Client()); code != exitUsage {
		t.Fatalf("bad expected hash exit = %d, want %d", code, exitUsage)
	}

	// Mismatched expected confinement hash -> exitInvalid (1)
	out.Reset()
	errBuf.Reset()
	code = runTEEWithClient([]string{
		"--url", srv.URL,
		"--expected-confinement-hash", "0000000000000000000000000000000000000000000000000000000000000000",
		"--require-quote-signature=false",
	}, &out, &errBuf, srv.Client())
	if code != exitInvalid {
		t.Fatalf("exit = %d, want %d on confinement mismatch", code, exitInvalid)
	}
}

func TestRunTEEMalformedBundleIsInvalid(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(tee.KeysPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ohttp-keys")
		_, _ = w.Write([]byte("k"))
	})
	mux.HandleFunc(tee.AttestationPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"boundary":"tee","boundary":"tee"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var out, errBuf bytes.Buffer
	if code := runTEEWithClient([]string{"--url", srv.URL}, &out, &errBuf, srv.Client()); code != exitInvalid {
		t.Fatalf("exit = %d, want %d; stdout=%s stderr=%s", code, exitInvalid, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "duplicate key") || strings.Contains(out.String(), "note:") {
		t.Fatalf("text output: %s", out.String())
	}
	out.Reset()
	if code := runTEEWithClient([]string{"--url", srv.URL, "--json"}, &out, &errBuf, srv.Client()); code != exitInvalid {
		t.Fatalf("--json exit = %d, want %d", code, exitInvalid)
	}
	var res tee.Result
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Status != tee.StatusInvalid || len(res.Checks) != 1 || res.Checks[0].Name != "bundle_format" {
		t.Fatalf("--json: %v %s", err, out.String())
	}
}

func TestRunTEEAppIdentityFlags(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "test-vectors", "tee-app-identity-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		NowMS        int64           `json:"now_ms"`
		OHTTPKeysHex string          `json:"ohttp_keys_hex"`
		Bundle       json.RawMessage `json:"bundle"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	keys, err := hex.DecodeString(corpus.OHTTPKeysHex)
	if err != nil {
		t.Fatal(err)
	}
	prev := teeNow
	teeNow = func() time.Time { return time.UnixMilli(corpus.NowMS).UTC() }
	t.Cleanup(func() { teeNow = prev })

	mux := http.NewServeMux()
	mux.HandleFunc(tee.KeysPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ohttp-keys")
		_, _ = w.Write(keys)
	})
	mux.HandleFunc(tee.AttestationPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(corpus.Bundle)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	run := func(args ...string) (int, string) {
		var out, errBuf bytes.Buffer
		code := runTEEWithClient(append([]string{"--url", srv.URL}, args...), &out, &errBuf, srv.Client())
		return code, out.String() + errBuf.String()
	}

	// The preset pins the Malibu image, app-id and key-provider: PARTIAL (TCB, exact code identity) but app identity pinned.
	code, out := run("--require-app-identity", "--json")
	if code != exitPartial {
		t.Fatalf("--require-app-identity exit = %d, want %d: %s", code, exitPartial, out)
	}
	var res tee.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if !res.AppIdentityPinned || res.CodeIdentityPinned || res.AppID != tee.MalibuAppID || res.KeyProviderID != tee.MalibuKeyProviderID {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(out, `"app_identity_pinned": true`) || !strings.Contains(out, `"app_id": "`+tee.MalibuAppID+`"`) {
		t.Fatalf("JSON field names: %s", out)
	}

	code, out = run("--require-app-identity")
	if code != exitPartial || !strings.Contains(out, "app_identity: pinned") || !strings.Contains(out, "app_id:          "+tee.MalibuAppID) ||
		!strings.Contains(out, "exact code identity not pinned: app identity is pinned") {
		t.Fatalf("text output (exit %d): %s", code, out)
	}

	// Without app-identity flags the event log is not replayed and nothing is reported.
	code, out = run("--json")
	if code != exitPartial || strings.Contains(out, `"app_identity_pinned": true`) || strings.Contains(out, "event_log_replay") || strings.Contains(out, `"app_id"`) {
		t.Fatalf("default run (exit %d): %s", code, out)
	}

	// Explicit app-id / key-provider flags override the preset; image flags are enforced strictly alongside the reference tuples.
	if code, out = run("--require-app-identity", "--expected-app-id", strings.Repeat("ab", 20)); code != exitInvalid || !strings.Contains(out, "app-id does not match") {
		t.Fatalf("wrong --expected-app-id exit = %d: %s", code, out)
	}
	if code, out = run("--require-app-identity", "--expected-mrtd", strings.Repeat("00", 48)); code != exitInvalid {
		t.Fatalf("wrong --expected-mrtd exit = %d: %s", code, out)
	}
	// Caller-supplied app-identity pins that differ from the Malibu reference are called out.
	if code, out = run("--require-app-identity"); strings.Contains(out, "NOTE:") || strings.Contains(out, "caller-supplied") {
		t.Fatalf("preset run mentions caller-supplied pins (exit %d): %s", code, out)
	}
	if code, out = run("--require-app-identity", "--json"); strings.Contains(out, "app_identity_caller_pins") {
		t.Fatalf("preset --json lists caller pins (exit %d): %s", code, out)
	}
	if code, out = run("--require-app-identity", "--expected-app-id", tee.MalibuAppID, "--expected-mrtd", strings.ToUpper(tee.MalibuImageMRTD)); code != exitPartial || strings.Contains(out, "NOTE:") {
		t.Fatalf("reference-equal explicit pins (exit %d): %s", code, out)
	}
	// Pinning to a different reference image's RTMR0 (tdx.medium) rejects the tdx.small bundle (strict AND).
	if code, out = run("--require-app-identity", "--expected-rtmr0", tee.MalibuImageRTMR0Medium); code != exitInvalid || strings.Contains(out, "NOTE:") {
		t.Fatalf("tdx.medium --expected-rtmr0 on tdx.small bundle (exit %d): %s", code, out)
	}
	// Pinning explicitly to tdx.small's RTMR0 passes on the tdx.small bundle.
	if code, out = run("--require-app-identity", "--expected-rtmr0", tee.MalibuImageRTMR0); code != exitPartial || strings.Contains(out, "NOTE:") {
		t.Fatalf("tdx.small --expected-rtmr0 on tdx.small bundle (exit %d): %s", code, out)
	}
	code, out = run("--require-app-identity", "--expected-app-id", strings.Repeat("ab", 20), "--expected-rtmr1", strings.Repeat("00", 48))
	if code != exitInvalid || !strings.Contains(out, "NOTE: caller-supplied app-identity flags differ from Malibu's reference (--expected-rtmr1, --expected-app-id); image flags are enforced strictly alongside the reference tuples") {
		t.Fatalf("caller-supplied pins text (exit %d): %s", code, out)
	}
	code, out = run("--require-app-identity", "--expected-key-provider-id", "abcd", "--json")
	var callerRes tee.Result
	if err := json.Unmarshal([]byte(out), &callerRes); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if code != exitInvalid || len(callerRes.AppIdentityCallerPins) != 1 || callerRes.AppIdentityCallerPins[0] != "--expected-key-provider-id" ||
		!strings.Contains(out, `"app_identity_caller_pins": [`) {
		t.Fatalf("caller-supplied pins JSON (exit %d): %s", code, out)
	}
	// Without --require-app-identity there is no Malibu default to differ from.
	if _, out = run("--expected-app-id", strings.Repeat("ab", 20)); strings.Contains(out, "NOTE:") {
		t.Fatalf("NOTE without --require-app-identity: %s", out)
	}

	// App-id and key-provider without image pins: verified events, but app identity is not pinned.
	if code, out = run("--expected-app-id", tee.MalibuAppID, "--expected-key-provider-id", tee.MalibuKeyProviderID, "--json"); code != exitPartial || strings.Contains(out, `"app_identity_pinned": true`) {
		t.Fatalf("unpinned image exit = %d: %s", code, out)
	}

	// Malformed pins are usage errors.
	for _, args := range [][]string{
		{"--expected-app-id", strings.ToUpper(tee.MalibuAppID)},
		{"--expected-app-id", "abcd"},
		{"--expected-key-provider-id", "abc"},
		{"--expected-key-provider-id", "ABCD"},
	} {
		if code, out := run(args...); code != exitUsage {
			t.Fatalf("%v exit = %d, want %d: %s", args, code, exitUsage, out)
		}
	}
}

func TestComputeAppIdentityCallerPinsWholeTuple(t *testing.T) {
	imgA := tee.ImagePin{MRTD: strings.Repeat("11", 48), RTMR0: strings.Repeat("22", 48), RTMR1: tee.MalibuImageRTMR1, RTMR2: tee.MalibuImageRTMR2}
	imgB := tee.ImagePin{MRTD: strings.Repeat("33", 48), RTMR0: strings.Repeat("44", 48), RTMR1: tee.MalibuImageRTMR1, RTMR2: tee.MalibuImageRTMR2}
	preset := tee.VerifyOptions{
		ExpectedImages:        []tee.ImagePin{imgA, imgB},
		ExpectedAppID:         tee.MalibuAppID,
		ExpectedKeyProviderID: tee.MalibuKeyProviderID,
	}
	cases := []struct {
		name  string
		mrtd  string
		rtmr0 string
		want  []string
	}{
		{"matches_single_tuple_a", imgA.MRTD, imgA.RTMR0, nil},
		{"matches_single_tuple_b", imgB.MRTD, imgB.RTMR0, nil},
		{"hybrid_across_tuples_flags_all_supplied", imgA.MRTD, imgB.RTMR0, []string{"--expected-mrtd", "--expected-rtmr0"}},
		{"unknown_field_flags_only_unknown", strings.Repeat("99", 48), imgA.RTMR0, []string{"--expected-mrtd"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := computeAppIdentityCallerPins(preset, tc.mrtd, [4]string{tc.rtmr0}, "", "")
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}
