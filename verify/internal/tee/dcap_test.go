package tee

import (
	"sync"

	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/augstar/macprovider/verify/internal/tee/internal/dcapgen/adversarial"
	"github.com/augstar/macprovider/verify/internal/tee/internal/dcapgen/synthetic"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var dcapTestNow = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

// generatedFixtures holds the synthetic/ and adversarial/ vectors, generated
// once per test binary from internal/dcapgen rather than committed: keys and
// signatures are fresh on every run, the outcome vectors.json pins for each is
// not.
var generatedFixtures = sync.OnceValue(func() map[string][]byte {
	m := map[string][]byte{}
	for k, v := range synthetic.Generate() {
		m["synthetic/"+k] = v
	}
	for k, v := range adversarial.Generate() {
		m["adversarial/"+k] = v
	}
	return m
})

// readFixture returns the fixture <name>: a generated vector, or a file under
// testdata/dcap. Committed binary fixtures are stored as "<file>.hex"
// (lowercase hex, wrapped) so that they stay reviewable text.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	if strings.HasPrefix(name, "synthetic/") || strings.HasPrefix(name, "adversarial/") {
		b, ok := generatedFixtures()[name]
		if !ok {
			t.Fatalf("%s: no such generated fixture", name)
		}
		return b
	}
	data, err := os.ReadFile("testdata/dcap/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(name, ".hex") {
		return data
	}
	b, err := hex.DecodeString(strings.Join(strings.Fields(string(data)), ""))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return b
}

// loadQuote returns a test vector trimmed to its signed length (the upstream
// v4 vector carries an unsigned "extra bytes" test marker).
func loadQuote(t *testing.T, name string) []byte {
	t.Helper()
	raw := readFixture(t, name)
	signed := tdxQuoteHeaderSize + tdxTDReportSizeTD10
	if binary.LittleEndian.Uint16(raw[0:2]) == 5 {
		signed = tdxQuoteHeaderSize + tdxQuoteV5BodyDescriptor + int(binary.LittleEndian.Uint32(raw[50:54]))
	}
	sigLen := int(binary.LittleEndian.Uint32(raw[signed : signed+4]))
	return raw[:signed+4+sigLen]
}

func TestVerifyDCAPQuoteRealVectors(t *testing.T) {
	for _, tc := range []struct {
		file    string
		version int
	}{{"tdx_v4_quote.dat.hex", 4}, {"tdx_v5_quote.dat.hex", 5}} {
		raw := loadQuote(t, tc.file)
		res, err := VerifyDCAPQuote(raw, dcapTestNow)
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if res.QuoteVersion != tc.version || res.RootFingerprint != IntelSGXRootCASHA256 {
			t.Fatalf("%s: unexpected result %+v", tc.file, res)
		}
		for i, m := range []string{res.Measurements.MRTD, res.Measurements.RTMR0, res.Measurements.RTMR1, res.Measurements.RTMR2, res.Measurements.RTMR3} {
			if len(m) != tdxMeasurementHexLen {
				t.Fatalf("%s: measurement %d has length %d", tc.file, i, len(m))
			}
		}
	}
}

func TestVerifyDCAPQuoteRejectsTampering(t *testing.T) {
	base := loadQuote(t, "tdx_v4_quote.dat.hex")
	signedEnd := tdxQuoteHeaderSize + tdxTDReportSizeTD10
	sigStart := signedEnd + 4
	certStart := sigStart + ecdsaSigSize + ecdsaPubKeySize + 6
	type tc struct {
		code   string
		mutate func([]byte) []byte
	}
	cases := map[string]tc{
		"report_data":       {DCAPErrQuoteSignature, func(b []byte) []byte { b[tdxQuoteHeaderSize+tdxBodyReportDataOffset] ^= 1; return b }},
		"mrtd":              {DCAPErrQuoteSignature, func(b []byte) []byte { b[tdxQuoteHeaderSize+tdxMRTDOffset] ^= 1; return b }},
		"header_qe_vendor":  {DCAPErrQEIdentity, func(b []byte) []byte { b[12] ^= 1; return b }},
		"quote_signature":   {DCAPErrQuoteSignature, func(b []byte) []byte { b[sigStart] ^= 1; return b }},
		"attestation_key":   {DCAPErrQEBinding, func(b []byte) []byte { b[sigStart+ecdsaSigSize+5] ^= 1; return b }},
		"qe_report":         {DCAPErrQESignature, func(b []byte) []byte { b[certStart+10] ^= 1; return b }},
		"qe_report_sig":     {DCAPErrQESignature, func(b []byte) []byte { b[certStart+sgxReportBodySize+3] ^= 1; return b }},
		"non_zero_trailing": {DCAPErrParse, func(b []byte) []byte { return append(b, 0x01) }},
		"truncated":         {DCAPErrParse, func(b []byte) []byte { return b[:len(b)-10] }},
		"wrong_tee_type":    {DCAPErrParse, func(b []byte) []byte { b[4] = 0x00; return b }},
		"pck_chain_pem": {DCAPErrChain, func(b []byte) []byte {
			i := bytes.Index(b, []byte("-----BEGIN CERTIFICATE-----"))
			b[i+40] ^= 1
			return b
		}},
	}
	for name, c := range cases {
		q := c.mutate(append([]byte(nil), base...))
		_, err := VerifyDCAPQuote(q, dcapTestNow)
		if got := DCAPErrorCode(err); got != c.code {
			t.Errorf("%s: error code %q (%v), want %q", name, got, err, c.code)
		}
	}
}
func TestVerifyDCAPQuoteRejectsExpiredChainAndForeignRoot(t *testing.T) {
	raw := loadQuote(t, "tdx_v4_quote.dat.hex")
	if _, err := VerifyDCAPQuote(raw, time.Date(2050, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("expired PCK chain verified")
	}
	// Trust comes only from the pinned root: a chain missing the intermediate
	// CA cannot reach it, whatever root copy the quote embeds.
	q := parseOrFail(t, raw)
	root, err := pinnedIntelRoot()
	if err != nil {
		t.Fatal(err)
	}
	pems := bytes.SplitAfter(q.pckChainPEM, []byte("-----END CERTIFICATE-----\n"))
	leafAndRoot := append(append([]byte(nil), pems[0]...), pems[2]...)
	if _, err := verifyPCKChain(leafAndRoot, root, dcapTestNow); err == nil {
		t.Fatal("chain without intermediate CA verified")
	}
	if _, err := verifyPCKChain(pems[0], root, dcapTestNow); err == nil {
		t.Fatal("leaf-only chain verified")
	}
	if _, err := verifyPCKChain(q.pckChainPEM, root, dcapTestNow); err != nil {
		t.Fatalf("intact chain rejected: %v", err)
	}
}

func parseOrFail(t *testing.T, raw []byte) *parsedQuote {
	t.Helper()
	q, err := parseTDXQuote(raw)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestPinnedIntelRootFingerprint(t *testing.T) {
	root, err := pinnedIntelRoot()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(root.raw)
	if hex.EncodeToString(sum[:]) != IntelSGXRootCASHA256 || root.subjectCN != "Intel SGX Root CA" || !root.isCA {
		t.Fatalf("unexpected pinned root %q", root.subjectCN)
	}
}

func checkByName(res Result, name string) (CheckResult, bool) {
	for _, c := range res.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return CheckResult{}, false
}

func TestVerifyReportsDCAPAndMeasurementPins(t *testing.T) {
	withSyntheticRoot(t)
	keys, bundle, raw := syntheticBundle(t, "good.dat.hex")
	m := syntheticMeasurements(t, raw)

	res := Verify(keys, bundle, VerifyOptions{
		RequireAttested: true,
		ExpectedMRTD:    m.MRTD,
		ExpectedRTMR:    [4]string{m.RTMR0, "", m.RTMR2, strings.ToUpper(m.RTMR3)},
		Now:             dcapTestNow,
	})
	if !res.QuoteSignatureVerified || res.TDXMeasurements == nil || res.TCBStatus != TCBStatusNotEvaluated {
		t.Fatalf("expected DCAP-verified result, got %+v", res)
	}
	for _, name := range []string{"tdx_quote_dcap_signature", "tdx_quote_report_data_binding", "expected_mrtd", "expected_rtmr0", "expected_rtmr2", "expected_rtmr3"} {
		if c, ok := checkByName(res, name); !ok || !c.Passed {
			t.Fatalf("check %s = %+v (present=%v)", name, c, ok)
		}
	}
	if res.Status != StatusPartial {
		t.Fatalf("status %s, want PARTIAL: %+v", res.Status, res.Checks)
	}

	// Wrong pin fails.
	wrong := strings.Repeat("00", tdxMeasurementSize)
	res = Verify(keys, bundle, VerifyOptions{ExpectedRTMR: [4]string{"", wrong}, Now: dcapTestNow})
	if c, _ := checkByName(res, "expected_rtmr1"); c.Passed {
		t.Fatal("wrong RTMR1 pin passed")
	}
	// Malformed pin fails.
	res = Verify(keys, bundle, VerifyOptions{ExpectedMRTD: "abcd", Now: dcapTestNow})
	if c, _ := checkByName(res, "expected_mrtd"); c.Passed {
		t.Fatal("malformed MRTD pin passed")
	}
}

func TestVerifyRequireQuoteSignatureRejectsUnsignedQuote(t *testing.T) {
	keys := []byte{0x00, 0x2d, 0x01}
	sum := sha256.Sum256(keys)
	var rd [ReportDataSize]byte
	copy(rd[:32], sum[:])
	bundle := AttestationBundle{
		OHTTPKeysSHA256: hex.EncodeToString(sum[:]),
		ReportDataHex:   hex.EncodeToString(rd[:]),
		Boundary:        "tee",
		RAMOnlyKey:      true,
		Attested:        true,
		QuoteHex:        makeSyntheticTDXQuoteHex(4, tdxTeeTypeTDX, 0, tdxV5BodySizeTD10, rd),
	}
	res := Verify(keys, bundle, VerifyOptions{RequireAttested: true, RequireRAMOnlyKey: true})
	if res.Valid || res.QuoteSignatureVerified {
		t.Fatalf("unsigned synthetic quote must fail when signature is required: %+v", res)
	}
	// Measurement pins never pass without a DCAP-verified quote.
	res = Verify(keys, bundle, VerifyOptions{RequireAttested: true, ExpectedMRTD: strings.Repeat("00", tdxMeasurementSize)})
	if c, _ := checkByName(res, "expected_mrtd"); c.Passed || res.Valid {
		t.Fatalf("MRTD pin passed on unverified quote: %+v", res)
	}
	// With AllowUnsignedQuote the structural binding still verifies, and the
	// failed DCAP check is recorded as advisory.
	res = Verify(keys, bundle, VerifyOptions{RequireAttested: true, RequireRAMOnlyKey: true, AllowUnsignedQuote: true})
	if c, _ := checkByName(res, "tdx_quote_dcap_signature"); c.Passed || !c.Advisory {
		t.Fatalf("DCAP check should be advisory: %+v", c)
	}
	if !res.Valid || res.QuoteSignatureVerified {
		t.Fatalf("structural-only verification changed: %+v", res)
	}
}

type dcapVector struct {
	File         string `json:"file"`
	Root         string `json:"root"`
	TrimToSigned bool   `json:"trim_to_signed"`
	Flip         *int   `json:"flip"`
	Valid        bool   `json:"valid"`
	Version      int    `json:"version"`
	Error        string `json:"error"`
}

// TestDCAPSharedVectors runs testdata/dcap/vectors.json, which the JS verifier
// in MalibuAI/malibu also runs, so both verifiers enforce one policy.
func TestDCAPSharedVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/dcap/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Now     time.Time          `json:"now"`
		Roots   map[string]*string `json:"roots"`
		Vectors []dcapVector       `json:"vectors"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	intelRoot, err := pinnedIntelRoot()
	if err != nil {
		t.Fatal(err)
	}
	roots := map[string]*pckCert{"intel": intelRoot}
	for name, path := range manifest.Roots {
		if path == nil {
			continue
		}
		if roots[name], err = parsePCKCert(readFixture(t, *path)); err != nil {
			t.Fatalf("root %s: %v", name, err)
		}
	}
	for _, v := range manifest.Vectors {
		name := v.File + "@" + v.Root
		var raw []byte
		if v.TrimToSigned {
			raw = loadQuote(t, v.File)
		} else {
			raw = readFixture(t, v.File)
		}
		root := roots[v.Root]
		if root == nil {
			t.Fatalf("%s: unknown root", name)
		}
		if v.Flip != nil {
			raw = append([]byte(nil), raw...)
			raw[*v.Flip] ^= 0x01
			name += fmt.Sprintf("^%d", *v.Flip)
		}
		res, err := verifyDCAPQuoteWithRoot(raw, root, manifest.Now)
		if v.Valid {
			if err != nil {
				t.Errorf("%s: want valid, got %v", name, err)
			} else if res.QuoteVersion != v.Version {
				t.Errorf("%s: version %d, want %d", name, res.QuoteVersion, v.Version)
			}
			continue
		}
		if got := DCAPErrorCode(err); got != v.Error {
			t.Errorf("%s: error code %q (%v), want %q", name, got, err, v.Error)
		}
	}
}

func TestVerifyDCAPQuoteReportsTDPolicyFields(t *testing.T) {
	res, err := VerifyDCAPQuote(loadQuote(t, "tdx_v5_quote.dat.hex"), dcapTestNow)
	if err != nil {
		t.Fatal(err)
	}
	m := res.Measurements
	if m.TDAttributes != "0000001000000000" || len(m.XFAM) != 16 || len(m.MRConfigID) != tdxMeasurementHexLen || len(m.MROwner) != tdxMeasurementHexLen {
		t.Fatalf("unexpected TD policy fields %+v", m)
	}
	if m.MRTD != "7348651a34b2d2d3462822e3a750ec6110125f36757c78480bbfc69cc0d21fb001a1ced3ee19747dda8f750c3bc8f876" {
		t.Fatalf("unexpected MRTD %s", m.MRTD)
	}
}

func TestCodeIdentityPinnedRequiresMRTDAndAllRTMRs(t *testing.T) {
	withSyntheticRoot(t)
	keys, bundle, raw := syntheticBundle(t, "good.dat.hex")
	m := syntheticMeasurements(t, raw)
	all := VerifyOptions{ExpectedMRTD: m.MRTD, ExpectedRTMR: [4]string{m.RTMR0, m.RTMR1, m.RTMR2, m.RTMR3}, ExpectedMRConfigID: m.MRConfigID, Now: dcapTestNow}
	if res := Verify(keys, bundle, all); !res.CodeIdentityPinned {
		t.Fatalf("all code pins matched but CodeIdentityPinned=false: %+v", res.Checks)
	}
	partial := all
	partial.ExpectedRTMR[3] = ""
	if res := Verify(keys, bundle, partial); res.CodeIdentityPinned {
		t.Fatal("CodeIdentityPinned without an RTMR3 pin")
	}
	wrong := all
	wrong.ExpectedMROwner = strings.Repeat("11", tdxMeasurementSize)
	if c, _ := checkByName(Verify(keys, bundle, wrong), "expected_mrowner"); c.Passed {
		t.Fatal("wrong MROWNER pin passed")
	}
}

// TestDCAPFixtureSums keeps testdata/dcap/SHA256SUMS in step with the vectors;
// MalibuAI/malibu copies both and checks the same sums.
func TestDCAPFixtureSums(t *testing.T) {
	data, err := os.ReadFile("testdata/dcap/SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			t.Fatalf("bad SHA256SUMS line %q", line)
		}
		listed[f[1]] = f[0]
	}
	seen := 0
	err = filepath.WalkDir("testdata/dcap", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(path, "testdata/dcap/")
		if !strings.HasSuffix(rel, ".hex") && rel != "vectors.json" {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		if listed[rel] != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: not listed in SHA256SUMS or hash changed; regenerate SHA256SUMS and copy fixtures to MalibuAI/malibu", rel)
		}
		seen++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != len(listed) {
		t.Errorf("SHA256SUMS lists %d files, found %d", len(listed), seen)
	}
}

// withSyntheticRoot routes Verify's DCAP step through the synthetic test root.
func withSyntheticRoot(t *testing.T) {
	t.Helper()
	root, err := parsePCKCert(readFixture(t, "synthetic/test_root.der.hex"))
	if err != nil {
		t.Fatal(err)
	}
	prev := bundleDCAPVerify
	bundleDCAPVerify = func(raw []byte, now time.Time) (*DCAPResult, error) { return verifyDCAPQuoteWithRoot(raw, root, now) }
	t.Cleanup(func() { bundleDCAPVerify = prev })
}

// syntheticBundle binds synthetic/<file> (report_data = SHA256(keys) || 0^32)
// to its HPKE key bytes.
func syntheticBundle(t *testing.T, file string) ([]byte, AttestationBundle, []byte) {
	t.Helper()
	raw := readFixture(t, "synthetic/"+file)
	keys := []byte("malibu dcap synthetic ohttp-keys")
	sum := sha256.Sum256(keys)
	rd := append(sum[:], make([]byte, 32)...)
	return keys, AttestationBundle{
		OHTTPKeysSHA256: hex.EncodeToString(sum[:]),
		ReportDataHex:   hex.EncodeToString(rd),
		Boundary:        "tee",
		RAMOnlyKey:      true,
		Attested:        true,
		QuoteHex:        hex.EncodeToString(raw),
	}, raw
}

func TestVerifyBundleVerdictsWithSignedQuote(t *testing.T) {
	withSyntheticRoot(t)
	keys, bundle, raw := syntheticBundle(t, "good.dat.hex")
	opts := VerifyOptions{RequireAttested: true, RequireRAMOnlyKey: true, Now: dcapTestNow}

	res := Verify(keys, bundle, opts)
	if res.Status != StatusPartial || !res.Valid || !res.QuoteSignatureVerified || res.CodeIdentityPinned {
		t.Fatalf("unpinned: status=%s valid=%v dcap=%v pinned=%v checks=%+v", res.Status, res.Valid, res.QuoteSignatureVerified, res.CodeIdentityPinned, res.Checks)
	}
	if want := []string{LimitationCodeNotPinned, LimitationTCBNotEvaluated}; !slices.Equal(res.Limitations, want) {
		t.Fatalf("unpinned limitations = %v, want %v", res.Limitations, want)
	}
	if res.TCBStatus != TCBStatusNotEvaluated {
		t.Fatalf("tcb_status = %q", res.TCBStatus)
	}

	m := res.TDXMeasurements
	pinned := opts
	pinned.ExpectedMRTD, pinned.ExpectedRTMR = m.MRTD, [4]string{m.RTMR0, m.RTMR1, m.RTMR2, m.RTMR3}
	res = Verify(keys, bundle, pinned)
	if res.Status != StatusPartial || !res.CodeIdentityPinned || !slices.Equal(res.Limitations, []string{LimitationTCBNotEvaluated}) {
		t.Fatalf("pinned: status=%s pinned=%v limitations=%v", res.Status, res.CodeIdentityPinned, res.Limitations)
	}

	pinned.ExpectedRTMR[2] = strings.Repeat("00", tdxMeasurementSize)
	if res = Verify(keys, bundle, pinned); res.Status != StatusInvalid || res.CodeIdentityPinned {
		t.Fatalf("wrong RTMR2 pin: status=%s pinned=%v", res.Status, res.CodeIdentityPinned)
	}

	tampered := append([]byte(nil), raw...)
	tampered[tdxQuoteHeaderSize+tdxMRTDOffset] ^= 1
	bad := bundle
	bad.QuoteHex = hex.EncodeToString(tampered)
	if res = Verify(keys, bad, opts); res.Status != StatusInvalid || res.QuoteSignatureVerified {
		t.Fatalf("tampered: status=%s dcap=%v", res.Status, res.QuoteSignatureVerified)
	}
	assertOnlyDCAPFailure(t, "tampered", res, DCAPErrQuoteSignature)

	_, debug, _ := syntheticBundle(t, "td_debug.dat.hex")
	if res = Verify(keys, debug, opts); res.Status != StatusInvalid {
		t.Fatalf("debug TD: status=%s", res.Status)
	}
	assertOnlyDCAPFailure(t, "debug TD", res, DCAPErrTDPolicy)
}

// assertOnlyDCAPFailure checks that the only failed check is the DCAP check,
// failing with the given code, so the case fails for the reason it names.
func assertOnlyDCAPFailure(t *testing.T, name string, res Result, code string) {
	t.Helper()
	var failed []CheckResult
	for _, c := range res.Checks {
		if !c.Passed {
			failed = append(failed, c)
		}
	}
	if len(failed) != 1 || failed[0].Name != "tdx_quote_dcap_signature" || !strings.Contains(failed[0].Detail, code+":") {
		t.Fatalf("%s: failed checks %+v, want only tdx_quote_dcap_signature with %s", name, failed, code)
	}
}

func TestTrimASCIIOnlyTrimsASCIIWhitespace(t *testing.T) {
	if got := trimASCII(" \t\r\nab\n"); got != "ab" {
		t.Fatalf("got %q", got)
	}
	for _, s := range []string{"\u0085ab", "\ufeffab", "ab\u00a0"} {
		if trimASCII(s) != s {
			t.Fatalf("trimmed non-ASCII whitespace in %q", s)
		}
	}
}

func TestParseAttestationBundleIsStrict(t *testing.T) {
	ok := []string{
		`{"boundary":"tee","quote":"00","extra":1,"nested":{"boundary":1}}`,
		`{"key_id":null,"attested":null}`,
		" \n{\"boundary\":\"tee\"}\n",
		// Nesting up to 10000 levels including the top-level object (encoding/json's limit).
		`{"x":` + strings.Repeat("[", 9999) + strings.Repeat("]", 9999) + `}`,
	}
	for _, j := range ok {
		if _, err := ParseAttestationBundle([]byte(j)); err != nil {
			t.Fatalf("rejected %s: %v", j, err)
		}
	}
	bad := []string{
		`{"boundary":"tee","Boundary":"none"}`, `{"ATTESTED":true}`, `{"Quote":"00"}`, `{"ohttp_key\u017f_sha256":""}`,
		`{"ram_only_key":true,"ram_only_key":null}`, `{"boundary":"tee","bound\u0061ry":"tee"}`,
		`{"key_id":123}`, `{"event_log":{"a":1}}`, `{"attested":"true"}`, `{"confinement_hash":[]}`,
		"\ufeff{}", `[]`, `null`, `"x"`, `{} {}`, `{"a":1`, ``, `{"":1,"":2}`,
		`{"\ud800":1,"\udbff":2}`, "{\"\xe2\x82\":1}", "{\"key_id\":\"\xff\"}",
		`{"x":` + strings.Repeat("[", 10000) + strings.Repeat("]", 10000) + `}`,
	}
	for _, j := range bad {
		if _, err := ParseAttestationBundle([]byte(j)); err == nil {
			t.Fatalf("accepted %q", j)
		}
	}
	if r := bundleFormatResult(errors.New("x")); r.Status != StatusInvalid || r.Valid || r.Checks[0].Name != "bundle_format" {
		t.Fatalf("bundle format result: %+v", r)
	}
}

// A genuine DCAP-verified quote replayed next to a different key must not
// report as verified, expose measurements, or satisfy pins.
func TestVerifyReplayedQuoteDoesNotVouchForForeignKey(t *testing.T) {
	raw := loadQuote(t, "tdx_v5_quote.dat.hex")
	genuine, err := VerifyDCAPQuote(raw, dcapTestNow)
	if err != nil {
		t.Fatal(err)
	}
	keys := []byte("attacker hpke keys")
	sum := sha256.Sum256(keys)
	rd := append(sum[:], make([]byte, 32)...)
	m := genuine.Measurements
	res := Verify(keys, AttestationBundle{
		OHTTPKeysSHA256: hex.EncodeToString(sum[:]), ReportDataHex: hex.EncodeToString(rd),
		Boundary: "tee", Attested: true, RAMOnlyKey: true, QuoteHex: hex.EncodeToString(raw),
	}, VerifyOptions{
		RequireAttested: true, RequireRAMOnlyKey: true, Now: dcapTestNow,
		ExpectedMRTD: m.MRTD, ExpectedRTMR: [4]string{m.RTMR0, m.RTMR1, m.RTMR2, m.RTMR3},
	})
	if res.Status != StatusInvalid || res.QuoteSignatureVerified || res.CodeIdentityPinned || res.TDXMeasurements != nil || res.PCKRootSHA256 != "" || res.TCBStatus != "" {
		t.Fatalf("replayed quote vouched for a foreign key: %+v", res)
	}
	for _, name := range []string{"tdx_quote_report_data_binding", "expected_mrtd", "expected_rtmr0", "expected_rtmr3"} {
		if c, ok := checkByName(res, name); !ok || c.Passed {
			t.Fatalf("%s: %+v", name, c)
		}
	}

	// The whole genuine bundle copied unchanged (its report_data_hex matches the
	// quote) and served next to other keys, with or without their real hash.
	for _, keysSHA := range []string{"", hex.EncodeToString(sum[:])} {
		copied := AttestationBundle{
			OHTTPKeysSHA256: keysSHA, ReportDataHex: hex.EncodeToString(genuine.ReportData[:]),
			Boundary: "tee", Attested: true, RAMOnlyKey: true, QuoteHex: hex.EncodeToString(raw),
		}
		if keysSHA == "" {
			copied.OHTTPKeysSHA256 = hex.EncodeToString(genuine.ReportData[:32])
		}
		res := Verify(keys, copied, VerifyOptions{
			RequireAttested: true, RequireRAMOnlyKey: true, Now: dcapTestNow,
			ExpectedMRTD: m.MRTD, ExpectedRTMR: [4]string{m.RTMR0, m.RTMR1, m.RTMR2, m.RTMR3},
		})
		if res.Status != StatusInvalid || res.QuoteSignatureVerified || res.CodeIdentityPinned || res.TDXMeasurements != nil || res.PCKRootSHA256 != "" || res.TCBStatus != "" {
			t.Fatalf("copied bundle vouched for a foreign key: %+v", res)
		}
		for _, name := range []string{"report_data_keys_binding", "expected_mrtd", "expected_rtmr0", "expected_rtmr3"} {
			if c, ok := checkByName(res, name); !ok || c.Passed {
				t.Fatalf("copied bundle %s: %+v", name, c)
			}
		}
		if c, _ := checkByName(res, "tdx_quote_report_data_binding"); !strings.Contains(c.Detail, "not bound to the served key") {
			t.Fatalf("copied bundle binding detail: %q", c.Detail)
		}
	}
}

func TestFetchBytesHeaderRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdr  http.Header
		ok   bool
	}{
		{"plain", http.Header{"Content-Type": {"application/json"}}, true},
		{"case and params", http.Header{"Content-Type": {" Application/JSON ; charset"}}, true},
		{"identity encoding", http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"identity"}}, true},
		{"two values", http.Header{"Content-Type": {"application/json", "application/json"}}, false},
		{"two values, params first", http.Header{"Content-Type": {"application/json; a=b", "application/json"}}, false},
		{"comma in one value", http.Header{"Content-Type": {"application/json; a=\"x,y\""}}, false},
		{"non-ascii fold", http.Header{"Content-Type": {"appl\u0130cation/json"}}, false},
		{"deflate", http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"deflate"}}, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for k, v := range tc.hdr {
				w.Header()[k] = v
			}
			_, _ = w.Write([]byte("{}"))
		}))
		_, err := fetchBytes(context.Background(), srv.Client(), srv.URL, "application/json", maxResponseBytes)
		srv.Close()
		if (err == nil) != tc.ok {
			t.Fatalf("%s: err=%v", tc.name, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/ohttp-keys")
		_, _ = w.Write(make([]byte, maxKeysBytes+1))
	}))
	defer srv.Close()
	if _, err := fetchBytes(context.Background(), srv.Client(), srv.URL, "application/ohttp-keys", maxKeysBytes); err == nil {
		t.Fatal("keys over 64 KiB accepted")
	}
}

func TestBundleFieldsLowercaseASCIIOnly(t *testing.T) {
	res := Verify([]byte("k"), AttestationBundle{Boundary: "TEE\u03a3", ConfinementHash: "\u0130A"}, VerifyOptions{})
	if res.Boundary != "tee\u03a3" || res.ConfinementHash != "\u0130a" {
		t.Fatalf("boundary=%q confinement=%q", res.Boundary, res.ConfinementHash)
	}
}

func TestFetchAndVerifyMalformedBundleIsInvalid(t *testing.T) {
	for _, body := range []string{`{"boundary":"tee","boundary":"tee"}`, `{"Boundary":"tee"}`, `{"key_id":1}`, `not json`, "{\"key_id\":\"\xff\"}"} {
		mux := http.NewServeMux()
		mux.HandleFunc(KeysPath, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/ohttp-keys")
			_, _ = w.Write([]byte("k"))
		})
		mux.HandleFunc(AttestationPath, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "Application/JSON; charset")
			_, _ = w.Write([]byte(body))
		})
		srv := httptest.NewServer(mux)
		res, err := FetchAndVerify(context.Background(), srv.Client(), srv.URL, VerifyOptions{})
		srv.Close()
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if res.Status != StatusInvalid || len(res.Checks) != 1 || res.Checks[0].Name != "bundle_format" {
			t.Fatalf("%q: %+v", body, res)
		}
	}
}

func syntheticMeasurements(t *testing.T, raw []byte) TDXMeasurements {
	t.Helper()
	root, err := parsePCKCert(readFixture(t, "synthetic/test_root.der.hex"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := verifyDCAPQuoteWithRoot(raw, root, dcapTestNow)
	if err != nil {
		t.Fatal(err)
	}
	return d.Measurements
}
