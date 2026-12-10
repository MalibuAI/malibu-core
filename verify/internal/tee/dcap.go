package tee

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Intel DCAP ECDSA-P256 quote verification for TDX v4/v5 quotes.
//
// Verified offline, using only the quote and a pinned Intel SGX Root CA:
//  1. The PCK certificate chain embedded in the quote (PCK leaf -> PCK
//     Platform/Processor CA -> Intel SGX Root CA) chains to the pinned root and
//     is within its validity window.
//  2. The Quoting Enclave (QE) report is signed by the PCK leaf key.
//  3. QE report_data[0:32] == SHA256(attestation_key || qe_auth_data) and
//     QE report_data[32:64] is zero, binding the attestation key to the QE.
//  4. The quote header || TD report body is signed by the attestation key.
//
// Not verified here: TCB level / FMSPC status against Intel PCS TCB Info, QE
// Identity, and PCK CRL revocation. Those need fresh collateral fetched from
// Intel PCS and are reported as TCBStatus "not_evaluated".

//go:embed intel_sgx_root_ca.pem
var intelSGXRootCAPEM []byte

// IntelSGXRootCASHA256 is the SHA-256 fingerprint of the DER-encoded Intel SGX
// Root CA published at certificates.trustedservices.intel.com.
const IntelSGXRootCASHA256 = "44a0196b2b99f889b8e149e95b807a350e7424964399e885a7cbb8ccfab674d3"

const (
	tdxTDReportSizeTD10     = 584
	tdxMRTDOffset           = 136
	tdxRTMR0Offset          = 328
	tdxMeasurementSize      = 48
	ecdsaSigSize            = 64
	ecdsaPubKeySize         = 64
	certDataTypeQEReport    = 6
	certDataTypePCKChain    = 5
	sgxReportBodySize       = 384
	sgxReportDataOffset     = 320
	maxQuoteBytes           = 64 << 10
	maxCertificationPayload = 32 << 10
)

// TDXMeasurements are the TD measurement registers extracted from a TDX quote.
type TDXMeasurements struct {
	MRTD  string `json:"mrtd"`
	RTMR0 string `json:"rtmr0"`
	RTMR1 string `json:"rtmr1"`
	RTMR2 string `json:"rtmr2"`
	RTMR3 string `json:"rtmr3"`
}

// RTMR returns RTMR[i] as lowercase hex.
func (m TDXMeasurements) RTMR(i int) string {
	switch i {
	case 0:
		return m.RTMR0
	case 1:
		return m.RTMR1
	case 2:
		return m.RTMR2
	case 3:
		return m.RTMR3
	}
	return ""
}

// DCAPResult is the outcome of verifying a TDX quote's DCAP signature chain.
type DCAPResult struct {
	QuoteVersion    int
	ReportData      [ReportDataSize]byte
	Measurements    TDXMeasurements
	PCKLeafSubject  string
	RootFingerprint string
}

type parsedQuote struct {
	version      int
	signedData   []byte
	tdBody       []byte
	quoteSig     []byte
	attestKey    []byte
	qeReport     []byte
	qeReportSig  []byte
	qeAuthData   []byte
	pckChainPEM  []byte
	reportData   [ReportDataSize]byte
	measurements TDXMeasurements
}

type byteReader struct {
	buf []byte
	off int
}

func (r *byteReader) take(n int, what string) ([]byte, error) {
	if n < 0 || r.off+n > len(r.buf) || r.off+n < r.off {
		return nil, fmt.Errorf("tdx quote truncated reading %s", what)
	}
	out := r.buf[r.off : r.off+n]
	r.off += n
	return out, nil
}

func (r *byteReader) u16(what string) (int, error) {
	b, err := r.take(2, what)
	if err != nil {
		return 0, err
	}
	return int(binary.LittleEndian.Uint16(b)), nil
}

func (r *byteReader) u32(what string) (int, error) {
	b, err := r.take(4, what)
	if err != nil {
		return 0, err
	}
	v := binary.LittleEndian.Uint32(b)
	if v > maxQuoteBytes {
		return 0, fmt.Errorf("tdx quote %s length %d exceeds limit", what, v)
	}
	return int(v), nil
}

func parseTDXQuote(raw []byte) (*parsedQuote, error) {
	if len(raw) > maxQuoteBytes {
		return nil, errors.New("tdx quote exceeds size limit")
	}
	if len(raw) < tdxQuoteHeaderSize {
		return nil, errors.New("tdx quote shorter than 48-byte header")
	}
	q := &parsedQuote{version: int(binary.LittleEndian.Uint16(raw[0:2]))}
	if attKeyType := binary.LittleEndian.Uint16(raw[2:4]); attKeyType != 2 {
		return nil, fmt.Errorf("unsupported attestation key type %d (want ECDSA-256-with-P-256 = 2)", attKeyType)
	}
	if teeType := binary.LittleEndian.Uint32(raw[4:8]); teeType != tdxTeeTypeTDX {
		return nil, fmt.Errorf("unexpected quote tee_type 0x%08x (want TDX 0x%08x)", teeType, tdxTeeTypeTDX)
	}
	r := &byteReader{buf: raw, off: tdxQuoteHeaderSize}
	switch q.version {
	case 4:
		body, err := r.take(tdxTDReportSizeTD10, "TD report body")
		if err != nil {
			return nil, err
		}
		q.tdBody = body
	case 5:
		bodyType, err := r.u16("v5 body_type")
		if err != nil {
			return nil, err
		}
		bodySize, err := r.u32("v5 body_size")
		if err != nil {
			return nil, err
		}
		switch {
		case bodyType == tdxV5BodyTypeTD10 && bodySize == tdxV5BodySizeTD10,
			bodyType == tdxV5BodyTypeTD15 && bodySize == tdxV5BodySizeTD15:
		default:
			return nil, fmt.Errorf("unsupported tdx v5 body_type %d / body_size %d", bodyType, bodySize)
		}
		body, err := r.take(bodySize, "TD report body")
		if err != nil {
			return nil, err
		}
		q.tdBody = body
	default:
		return nil, fmt.Errorf("unsupported tdx quote version %d", q.version)
	}
	q.signedData = raw[:r.off]

	sigDataLen, err := r.u32("signature data length")
	if err != nil {
		return nil, err
	}
	sigData, err := r.take(sigDataLen, "signature data")
	if err != nil {
		return nil, err
	}
	// Quote buffers may be zero-padded; any other trailing data is unsigned and
	// rejected so a verifier never reports bytes the signature does not cover.
	for _, b := range raw[r.off:] {
		if b != 0 {
			return nil, fmt.Errorf("tdx quote has %d non-padding trailing bytes after signature data", len(raw)-r.off)
		}
	}

	s := &byteReader{buf: sigData}
	if q.quoteSig, err = s.take(ecdsaSigSize, "quote signature"); err != nil {
		return nil, err
	}
	if q.attestKey, err = s.take(ecdsaPubKeySize, "attestation key"); err != nil {
		return nil, err
	}
	certType, err := s.u16("certification data type")
	if err != nil {
		return nil, err
	}
	if certType != certDataTypeQEReport {
		return nil, fmt.Errorf("unsupported certification data type %d (want QE report = 6)", certType)
	}
	certSize, err := s.u32("certification data size")
	if err != nil {
		return nil, err
	}
	certData, err := s.take(certSize, "certification data")
	if err != nil {
		return nil, err
	}
	if s.off != len(sigData) {
		return nil, errors.New("tdx quote signature data has trailing bytes")
	}

	c := &byteReader{buf: certData}
	if q.qeReport, err = c.take(sgxReportBodySize, "QE report"); err != nil {
		return nil, err
	}
	if q.qeReportSig, err = c.take(ecdsaSigSize, "QE report signature"); err != nil {
		return nil, err
	}
	authLen, err := c.u16("QE auth data length")
	if err != nil {
		return nil, err
	}
	if q.qeAuthData, err = c.take(authLen, "QE auth data"); err != nil {
		return nil, err
	}
	innerType, err := c.u16("PCK certification data type")
	if err != nil {
		return nil, err
	}
	if innerType != certDataTypePCKChain {
		return nil, fmt.Errorf("unsupported PCK certification data type %d (want PCK cert chain = 5)", innerType)
	}
	innerSize, err := c.u32("PCK certification data size")
	if err != nil {
		return nil, err
	}
	if innerSize > maxCertificationPayload {
		return nil, errors.New("PCK certificate chain exceeds size limit")
	}
	if q.pckChainPEM, err = c.take(innerSize, "PCK certificate chain"); err != nil {
		return nil, err
	}
	if c.off != len(certData) {
		return nil, errors.New("QE certification data has trailing bytes")
	}

	copy(q.reportData[:], q.tdBody[tdxBodyReportDataOffset:tdxBodyReportDataOffset+ReportDataSize])
	reg := func(off int) string { return hex.EncodeToString(q.tdBody[off : off+tdxMeasurementSize]) }
	q.measurements = TDXMeasurements{
		MRTD:  reg(tdxMRTDOffset),
		RTMR0: reg(tdxRTMR0Offset),
		RTMR1: reg(tdxRTMR0Offset + tdxMeasurementSize),
		RTMR2: reg(tdxRTMR0Offset + 2*tdxMeasurementSize),
		RTMR3: reg(tdxRTMR0Offset + 3*tdxMeasurementSize),
	}
	return q, nil
}

func p256KeyFromRaw(raw []byte) (*ecdsa.PublicKey, error) {
	if len(raw) != ecdsaPubKeySize {
		return nil, errors.New("attestation key must be 64 bytes")
	}
	// Uncompressed SEC1 point (0x04 || X || Y); the parser rejects off-curve points.
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{0x04}, raw...))
	if err != nil {
		return nil, errors.New("attestation key is not a valid P-256 point")
	}
	return pub, nil
}

func verifyRawECDSA(pub *ecdsa.PublicKey, msg, sig []byte) bool {
	if len(sig) != ecdsaSigSize {
		return false
	}
	digest := sha256.Sum256(msg)
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	return ecdsa.Verify(pub, digest[:], r, s)
}

func pinnedIntelRoot() (*x509.Certificate, error) {
	block, _ := pem.Decode(intelSGXRootCAPEM)
	if block == nil {
		return nil, errors.New("embedded Intel SGX Root CA is not PEM")
	}
	sum := sha256.Sum256(block.Bytes)
	if hex.EncodeToString(sum[:]) != IntelSGXRootCASHA256 {
		return nil, errors.New("embedded Intel SGX Root CA fingerprint mismatch")
	}
	return x509.ParseCertificate(block.Bytes)
}

func verifyPCKChain(chainPEM []byte, now time.Time) (*x509.Certificate, error) {
	root, err := pinnedIntelRoot()
	if err != nil {
		return nil, err
	}
	var certs []*x509.Certificate
	rest := bytes.TrimRight(chainPEM, "\x00")
	for len(bytes.TrimSpace(rest)) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("PCK certificate chain contains non-certificate PEM data")
		}
		cert, perr := x509.ParseCertificate(block.Bytes)
		if perr != nil {
			return nil, fmt.Errorf("parse PCK certificate: %w", perr)
		}
		certs = append(certs, cert)
	}
	if len(certs) < 2 {
		return nil, errors.New("PCK certificate chain must contain leaf and intermediate certificates")
	}
	leaf := certs[0]
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		if bytes.Equal(c.Raw, root.Raw) {
			continue
		}
		intermediates.AddCert(c)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return nil, fmt.Errorf("PCK certificate chain does not verify to pinned Intel SGX Root CA: %w", err)
	}
	if _, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok {
		return nil, errors.New("PCK leaf public key is not ECDSA")
	}
	return leaf, nil
}

// VerifyDCAPQuote verifies an Intel TDX v4/v5 quote's ECDSA-P256 signature, QE
// report, and PCK certificate chain against the pinned Intel SGX Root CA at
// time now, and returns the signed report_data and TD measurements.
func VerifyDCAPQuote(raw []byte, now time.Time) (*DCAPResult, error) {
	q, err := parseTDXQuote(raw)
	if err != nil {
		return nil, err
	}
	leaf, err := verifyPCKChain(q.pckChainPEM, now)
	if err != nil {
		return nil, err
	}
	pckKey := leaf.PublicKey.(*ecdsa.PublicKey)
	if !verifyRawECDSA(pckKey, q.qeReport, q.qeReportSig) {
		return nil, errors.New("QE report signature does not verify under PCK leaf key")
	}
	binding := sha256.Sum256(append(append([]byte{}, q.attestKey...), q.qeAuthData...))
	qeRD := q.qeReport[sgxReportDataOffset : sgxReportDataOffset+ReportDataSize]
	var zero [32]byte
	if subtle.ConstantTimeCompare(binding[:], qeRD[:32]) != 1 || subtle.ConstantTimeCompare(zero[:], qeRD[32:]) != 1 {
		return nil, errors.New("QE report_data does not bind the quote attestation key")
	}
	attKey, err := p256KeyFromRaw(q.attestKey)
	if err != nil {
		return nil, err
	}
	if !verifyRawECDSA(attKey, q.signedData, q.quoteSig) {
		return nil, errors.New("TDX quote ECDSA-P256 signature does not verify under attestation key")
	}
	return &DCAPResult{
		QuoteVersion:    q.version,
		ReportData:      q.reportData,
		Measurements:    q.measurements,
		PCKLeafSubject:  leaf.Subject.CommonName,
		RootFingerprint: IntelSGXRootCASHA256,
	}, nil
}

const tdxMeasurementHexLen = 2 * tdxMeasurementSize

func verifyQuote(res *Result, quoteHex string, reportData []byte, opts VerifyOptions, pass, fail func(name, detail string)) {
	raw, err := hex.DecodeString(strings.TrimSpace(quoteHex))
	if err != nil {
		fail("tdx_quote_parse", "tdx quote is not valid hex")
		return
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	dcap, dcapErr := VerifyDCAPQuote(raw, now)
	var quotedRD [ReportDataSize]byte
	if dcapErr == nil {
		res.QuoteVersion = dcap.QuoteVersion
		res.QuoteSignatureVerified = true
		m := dcap.Measurements
		res.TDXMeasurements = &m
		res.PCKRootSHA256 = dcap.RootFingerprint
		res.TCBStatus = TCBStatusNotEvaluated
		quotedRD = dcap.ReportData
		pass("tdx_quote_dcap_signature", fmt.Sprintf("TDX v%d ECDSA-P256 quote, QE report, and PCK chain verified to pinned Intel SGX Root CA (TCB status not evaluated)", dcap.QuoteVersion))
	} else {
		if opts.RequireQuoteSignature {
			fail("tdx_quote_dcap_signature", "Intel DCAP verification failed: "+dcapErr.Error())
		} else {
			res.Checks = append(res.Checks, CheckResult{Name: "tdx_quote_dcap_signature", Passed: false, Detail: "not required; Intel DCAP verification failed: " + dcapErr.Error()})
		}
		rd, ver, perr := ParseTDXQuoteReportData(quoteHex)
		res.QuoteVersion = ver
		if perr != nil {
			fail("tdx_quote_parse", perr.Error())
			return
		}
		quotedRD = rd
	}
	if subtle.ConstantTimeCompare(quotedRD[:], reportData) != 1 {
		fail("tdx_quote_report_data_binding", "TDX quote embedded report_data does not match report_data_hex")
		return
	}
	detail := fmt.Sprintf("TDX v%d report_data binding matches", res.QuoteVersion)
	if !res.QuoteSignatureVerified {
		detail += " (structural only; Intel DCAP signature not verified)"
	}
	pass("tdx_quote_report_data_binding", detail)
}

// ValidateMeasurementPin reports whether v is a well-formed 96-hex TD measurement pin.
func ValidateMeasurementPin(v string) bool {
	b, err := hex.DecodeString(strings.TrimSpace(v))
	return err == nil && len(b) == tdxMeasurementSize
}

func checkMeasurementPins(res *Result, opts VerifyOptions, pass, fail func(name, detail string)) {
	type pin struct{ name, want, got string }
	var pins []pin
	if strings.TrimSpace(opts.ExpectedMRTD) != "" {
		pins = append(pins, pin{"expected_mrtd", opts.ExpectedMRTD, ""})
	}
	for i, want := range opts.ExpectedRTMR {
		if strings.TrimSpace(want) != "" {
			pins = append(pins, pin{fmt.Sprintf("expected_rtmr%d", i), want, ""})
		}
	}
	for _, p := range pins {
		if !ValidateMeasurementPin(p.want) {
			fail(p.name, fmt.Sprintf("%s pin must be %d hex characters", p.name, tdxMeasurementHexLen))
			continue
		}
		if !res.QuoteSignatureVerified || res.TDXMeasurements == nil {
			fail(p.name, "measurement pins require a DCAP-verified TDX quote")
			continue
		}
		got := res.TDXMeasurements.MRTD
		if p.name != "expected_mrtd" {
			got = res.TDXMeasurements.RTMR(int(p.name[len(p.name)-1] - '0'))
		}
		wantBytes, _ := hex.DecodeString(strings.TrimSpace(p.want))
		gotBytes, _ := hex.DecodeString(got)
		if subtle.ConstantTimeCompare(wantBytes, gotBytes) != 1 {
			fail(p.name, fmt.Sprintf("%s does not match DCAP-verified quote measurement", strings.TrimPrefix(p.name, "expected_")))
		} else {
			pass(p.name, strings.ToLower(strings.TrimSpace(p.want)))
		}
	}
}
