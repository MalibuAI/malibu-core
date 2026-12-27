package tee

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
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
//  1. The PCK certificate chain embedded in the quote has exactly the Intel
//     shape (PCK leaf -> Intel SGX PCK Platform/Processor CA [-> the pinned
//     root, byte-identical]) and verifies to the pinned Intel SGX Root CA
//     within every certificate's validity window.
//  2. The Quoting Enclave (QE) report is signed by the PCK leaf key and comes
//     from Intel's TD Quoting Enclave (QE Identity "TD_QE": MRSIGNER,
//     ISVPRODID 2, attributes/miscselect under Intel's masks, ISVSVN floor),
//     so a PCE-certified third-party enclave cannot pose as the QE.
//  3. QE report_data[0:32] == SHA256(attestation_key || qe_auth_data) and
//     QE report_data[32:64] is zero, binding the attestation key to the QE.
//  4. The quote header || TD report body is signed by the attestation key.
//  5. TD policy, in this order: MRSIGNERSEAM is zero (Intel-signed TDX
//     module), the TD is not a debug TD (TDATTRIBUTES.DEBUG == 0), has no
//     reserved TUD bits (1-7), is not MIGRATABLE (bit 29), and SEAMATTRIBUTES
//     is zero. (The quote header's Intel QE vendor ID is checked while
//     parsing.)
//
// Certificates and PEM framing are parsed with the strict Intel profile in
// pckcert.go rather than crypto/x509, so this verifier and the JavaScript one
// accept exactly the same chains.
//
// Not verified here: TCB level / FMSPC status against Intel PCS TCB Info,
// QE Identity TCB levels beyond the embedded ISVSVN floor, and PCK CRL
// revocation. Those need fresh Intel PCS collateral and are reported as
// TCBStatus "not_evaluated".
//
// Behaviour is kept identical to src/tdx-dcap.mjs in MalibuAI/malibu; both
// test suites run testdata/dcap/vectors.json.

//go:embed intel_sgx_root_ca.pem
var intelSGXRootCAPEM []byte

// intelQEVendorID is the Intel Quoting Enclave vendor ID in the quote header.
var intelQEVendorID = []byte{0x93, 0x9a, 0x72, 0x33, 0xf7, 0x9c, 0x4c, 0xa9, 0x94, 0x0a, 0x0d, 0xb3, 0x95, 0x7f, 0x06, 0x07}

// IntelSGXRootCASHA256 is the SHA-256 fingerprint of the DER-encoded Intel SGX
// Root CA published at certificates.trustedservices.intel.com.
const IntelSGXRootCASHA256 = "44a0196b2b99f889b8e149e95b807a350e7424964399e885a7cbb8ccfab674d3"

// Intel TD Quoting Enclave identity (Intel PCS tdx/certification/v4/qe/identity, id "TD_QE").
const (
	tdQEMRSignerHex    = "dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5"
	tdQEISVProdID      = 2
	tdQEAttributesHex  = "11000000000000000000000000000000"
	tdQEAttributesMask = "fbffffffffffffff0000000000000000"
	tdQEMiscSelect     = 0x00000000
	tdQEMiscSelectMask = 0xffffffff
	tdQEMinISVSVN      = 4 // Intel PCS TD_QE identity, tcbEvaluationDataNumber 20 (2026-12-10)
	pckLeafCN          = "Intel SGX PCK Certificate"
	pckPlatformCACN    = "Intel SGX PCK Platform CA"
	pckProcessorCACN   = "Intel SGX PCK Processor CA"
	tdAttributesDebug  = 0x01 // TDATTRIBUTES bit 0 (byte 0)
	// TDATTRIBUTES bits 1-7 (byte 0) are reserved TD-under-debug bits; bit 29
	// (byte 3, 0x20) is MIGRATABLE. SEPT_VE_DISABLE (bit 28), PKS, KL and
	// PERFMON are allowed.
	tdAttributesTUDReserved = 0xfe
	tdAttributesMigratable  = 0x20
	tdxTDReportSizeTD10     = 584
	tdxMRSignerSeamOffset   = 64
	tdxSEAMAttrOffset       = 112
	tdxTDAttrOffset         = 120
	tdxXFAMOffset           = 128
	tdxMRTDOffset           = 136
	tdxMRConfigIDOffset     = 184
	tdxMROwnerOffset        = 232
	tdxMROwnerCfgOffset     = 280
	tdxRTMR0Offset          = 328
	tdxMeasurementSize      = 48
	ecdsaSigSize            = 64
	ecdsaPubKeySize         = 64
	certDataTypeQE          = 6
	certDataTypePCK         = 5
	sgxReportBodySize       = 384
	qeMiscSelectOffset      = 16
	qeAttributesOffset      = 48
	qeMRSignerOffset        = 128
	qeISVProdIDOffset       = 256
	qeISVSVNOffset          = 258
	sgxReportDataOffset     = 320
	maxQuoteBytes           = 64 << 10
	maxPCKChainBytes        = 32 << 10
)

// DCAP error codes, shared with the JS verifier and testdata/dcap/vectors.json.
const (
	DCAPErrParse          = "parse"
	DCAPErrNoPCKChain     = "no_pck_chain"
	DCAPErrChain          = "chain"
	DCAPErrQESignature    = "qe_signature"
	DCAPErrQEIdentity     = "qe_identity"
	DCAPErrQEBinding      = "qe_binding"
	DCAPErrAttestationKey = "attestation_key"
	DCAPErrQuoteSignature = "quote_signature"
	DCAPErrTDPolicy       = "td_policy"
)

// DCAPError is a DCAP verification failure with a stable Code.
type DCAPError struct {
	Code string
	Msg  string
}

func (e *DCAPError) Error() string { return e.Code + ": " + e.Msg }

func dcapErr(code, format string, args ...any) error {
	return &DCAPError{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// DCAPErrorCode returns the stable code of a DCAP error ("" if err is not one).
func DCAPErrorCode(err error) string {
	var de *DCAPError
	if errors.As(err, &de) {
		return de.Code
	}
	return ""
}

// TDXMeasurements are the TD measurement registers and policy fields extracted
// from a DCAP-verified TDX quote (all lowercase hex).
type TDXMeasurements struct {
	MRTD          string `json:"mrtd"`
	RTMR0         string `json:"rtmr0"`
	RTMR1         string `json:"rtmr1"`
	RTMR2         string `json:"rtmr2"`
	RTMR3         string `json:"rtmr3"`
	MRConfigID    string `json:"mrconfigid"`
	MROwner       string `json:"mrowner"`
	MROwnerConfig string `json:"mrownerconfig"`
	TDAttributes  string `json:"td_attributes"`
	XFAM          string `json:"xfam"`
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
	RootFingerprint string
}

type parsedQuote struct {
	version     int
	signedData  []byte
	tdBody      []byte
	quoteSig    []byte
	attestKey   []byte
	qeReport    []byte
	qeReportSig []byte
	qeAuthData  []byte
	pckChainPEM []byte
}

type byteReader struct {
	buf []byte
	off int
}

func (r *byteReader) take(n int, what string) ([]byte, error) {
	if n < 0 || r.off+n > len(r.buf) || r.off+n < r.off {
		return nil, dcapErr(DCAPErrParse, "tdx quote truncated reading %s", what)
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
		return 0, dcapErr(DCAPErrParse, "tdx quote %s length %d exceeds limit", what, v)
	}
	return int(v), nil
}

// parseTDXQuoteBody is the single owner of the TDX quote header and TD report
// body layout. It returns the quote version, the TD report body, and the
// offset where the signed region (header || [v5 descriptor] || body) ends.
func parseTDXQuoteBody(raw []byte) (version int, body []byte, end int, err error) {
	if len(raw) < tdxQuoteHeaderSize {
		return 0, nil, 0, dcapErr(DCAPErrParse, "tdx quote shorter than 48-byte header")
	}
	version = int(binary.LittleEndian.Uint16(raw[0:2]))
	if teeType := binary.LittleEndian.Uint32(raw[4:8]); teeType != tdxTeeTypeTDX {
		return version, nil, 0, dcapErr(DCAPErrParse, "unexpected quote tee_type 0x%08x (want TDX 0x%08x)", teeType, tdxTeeTypeTDX)
	}
	r := &byteReader{buf: raw, off: tdxQuoteHeaderSize}
	switch version {
	case 4:
		body, err = r.take(tdxTDReportSizeTD10, "TD report body")
	case 5:
		var bodyType, bodySize int
		if bodyType, err = r.u16("v5 body_type"); err != nil {
			return version, nil, 0, err
		}
		if bodySize, err = r.u32("v5 body_size"); err != nil {
			return version, nil, 0, err
		}
		switch {
		case bodyType == tdxV5BodyTypeTD10 && bodySize == tdxV5BodySizeTD10,
			bodyType == tdxV5BodyTypeTD15 && bodySize == tdxV5BodySizeTD15:
		default:
			return version, nil, 0, dcapErr(DCAPErrParse, "unsupported tdx v5 body_type %d / body_size %d (want TD1.0=2/%d or TD1.5=3/%d)", bodyType, bodySize, tdxV5BodySizeTD10, tdxV5BodySizeTD15)
		}
		body, err = r.take(bodySize, "TD report body")
		if err != nil {
			return version, nil, 0, err
		}
	default:
		return version, nil, 0, dcapErr(DCAPErrParse, "unsupported tdx quote version %d", version)
	}
	if err != nil {
		return version, nil, 0, err
	}
	return version, body, r.off, nil
}

func parseTDXQuote(raw []byte) (*parsedQuote, error) {
	if len(raw) > maxQuoteBytes {
		return nil, dcapErr(DCAPErrParse, "tdx quote exceeds size limit")
	}
	version, body, end, err := parseTDXQuoteBody(raw)
	if err != nil {
		return nil, err
	}
	if attKeyType := binary.LittleEndian.Uint16(raw[2:4]); attKeyType != 2 {
		return nil, dcapErr(DCAPErrParse, "unsupported attestation key type %d (want ECDSA-256-with-P-256 = 2)", attKeyType)
	}
	if !bytes.Equal(raw[12:28], intelQEVendorID) {
		return nil, dcapErr(DCAPErrQEIdentity, "quote QE vendor ID is not Intel's")
	}
	q := &parsedQuote{version: version, tdBody: body, signedData: raw[:end]}
	r := &byteReader{buf: raw, off: end}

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
			return nil, dcapErr(DCAPErrParse, "tdx quote has %d non-padding trailing bytes after signature data", len(raw)-r.off)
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
	if certType != certDataTypeQE {
		return nil, dcapErr(DCAPErrNoPCKChain, "quote certification data type %d does not embed a QE report and PCK certificate chain (type 6); PCCS collateral is not supported", certType)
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
		return nil, dcapErr(DCAPErrParse, "tdx quote signature data has trailing bytes")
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
	if innerType != certDataTypePCK {
		return nil, dcapErr(DCAPErrNoPCKChain, "QE certification data type %d is not an embedded PCK certificate chain (type 5); PCCS collateral is not supported", innerType)
	}
	innerSize, err := c.u32("PCK certification data size")
	if err != nil {
		return nil, err
	}
	if innerSize > maxPCKChainBytes {
		return nil, dcapErr(DCAPErrParse, "PCK certificate chain exceeds size limit")
	}
	if q.pckChainPEM, err = c.take(innerSize, "PCK certificate chain"); err != nil {
		return nil, err
	}
	if c.off != len(certData) {
		return nil, dcapErr(DCAPErrParse, "QE certification data has trailing bytes")
	}
	return q, nil
}

func (q *parsedQuote) reportData() [ReportDataSize]byte {
	var rd [ReportDataSize]byte
	copy(rd[:], q.tdBody[tdxBodyReportDataOffset:tdxBodyReportDataOffset+ReportDataSize])
	return rd
}

func (q *parsedQuote) measurements() TDXMeasurements {
	h := func(off, n int) string { return hex.EncodeToString(q.tdBody[off : off+n]) }
	return TDXMeasurements{
		MRTD:          h(tdxMRTDOffset, tdxMeasurementSize),
		RTMR0:         h(tdxRTMR0Offset, tdxMeasurementSize),
		RTMR1:         h(tdxRTMR0Offset+tdxMeasurementSize, tdxMeasurementSize),
		RTMR2:         h(tdxRTMR0Offset+2*tdxMeasurementSize, tdxMeasurementSize),
		RTMR3:         h(tdxRTMR0Offset+3*tdxMeasurementSize, tdxMeasurementSize),
		MRConfigID:    h(tdxMRConfigIDOffset, tdxMeasurementSize),
		MROwner:       h(tdxMROwnerOffset, tdxMeasurementSize),
		MROwnerConfig: h(tdxMROwnerCfgOffset, tdxMeasurementSize),
		TDAttributes:  h(tdxTDAttrOffset, 8),
		XFAM:          h(tdxXFAMOffset, 8),
	}
}

func p256KeyFromRaw(raw []byte) (*ecdsa.PublicKey, error) {
	// Uncompressed SEC1 point (0x04 || X || Y); the parser rejects off-curve points.
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{0x04}, raw...))
	if err != nil {
		return nil, dcapErr(DCAPErrAttestationKey, "attestation key is not a valid P-256 point")
	}
	return pub, nil
}

func verifyRawECDSA(pub *ecdsa.PublicKey, msg, sig []byte) bool {
	if len(sig) != ecdsaSigSize || pub.Curve != elliptic.P256() {
		return false
	}
	digest := sha256.Sum256(msg)
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	return ecdsa.Verify(pub, digest[:], r, s)
}

func pinnedIntelRoot() (*pckCert, error) {
	block, _ := pem.Decode(intelSGXRootCAPEM)
	if block == nil {
		return nil, errors.New("embedded Intel SGX Root CA is not PEM")
	}
	sum := sha256.Sum256(block.Bytes)
	if hex.EncodeToString(sum[:]) != IntelSGXRootCASHA256 {
		return nil, errors.New("embedded Intel SGX Root CA fingerprint mismatch")
	}
	return parsePCKCert(block.Bytes)
}

// verifyPCKChain enforces the exact Intel PCK chain shape against root using
// the strict certificate profile in pckcert.go.
func verifyPCKChain(chainPEM []byte, root *pckCert, now time.Time) (*pckCert, error) {
	ders, err := parsePEMChain(chainPEM)
	if err != nil {
		return nil, err
	}
	if len(ders) != 2 && len(ders) != 3 {
		return nil, dcapErr(DCAPErrChain, "PCK certificate chain must be leaf, PCK CA, and optionally the root (got %d certificates)", len(ders))
	}
	if len(ders) == 3 && !bytes.Equal(ders[2], root.raw) {
		return nil, dcapErr(DCAPErrChain, "embedded root certificate does not match the pinned Intel SGX Root CA")
	}
	leaf, err := parsePCKCert(ders[0])
	if err != nil {
		return nil, err
	}
	ca, err := parsePCKCert(ders[1])
	if err != nil {
		return nil, err
	}
	if !ca.isCA || !ca.hasKeyUsage || !ca.keyCertSign || (ca.subjectCN != pckPlatformCACN && ca.subjectCN != pckProcessorCACN) {
		return nil, dcapErr(DCAPErrChain, "PCK chain intermediate is not an Intel SGX PCK Platform/Processor CA")
	}
	if leaf.isCA || leaf.subjectCN != pckLeafCN || !leaf.hasSGXExt || (leaf.hasKeyUsage && !leaf.digitalSig) {
		return nil, dcapErr(DCAPErrChain, "PCK chain leaf is not an Intel SGX PCK certificate")
	}
	for _, v := range []struct {
		c     *pckCert
		label string
	}{{leaf, "PCK leaf"}, {ca, "PCK CA"}, {root, "Intel SGX Root CA"}} {
		if err := v.c.checkValidity(now, v.label); err != nil {
			return nil, err
		}
	}
	if !ca.signedBy(root) {
		return nil, dcapErr(DCAPErrChain, "PCK CA certificate is not signed by the pinned Intel SGX Root CA")
	}
	if !leaf.signedBy(ca) {
		return nil, dcapErr(DCAPErrChain, "PCK leaf certificate is not signed by the PCK CA")
	}
	return leaf, nil
}

// checkQEIdentity enforces Intel's TD_QE identity on the PCK-signed QE report.
func checkQEIdentity(qe []byte) error {
	mrSigner, _ := hex.DecodeString(tdQEMRSignerHex)
	if subtle.ConstantTimeCompare(qe[qeMRSignerOffset:qeMRSignerOffset+32], mrSigner) != 1 {
		return dcapErr(DCAPErrQEIdentity, "QE report MRSIGNER is not Intel's TD Quoting Enclave signer")
	}
	if binary.LittleEndian.Uint16(qe[qeISVProdIDOffset:]) != tdQEISVProdID {
		return dcapErr(DCAPErrQEIdentity, "QE report ISVPRODID is not the TD Quoting Enclave (2)")
	}
	want, _ := hex.DecodeString(tdQEAttributesHex)
	mask, _ := hex.DecodeString(tdQEAttributesMask)
	for i := range want {
		if qe[qeAttributesOffset+i]&mask[i] != want[i] {
			return dcapErr(DCAPErrQEIdentity, "QE report attributes do not match the TD Quoting Enclave identity")
		}
	}
	if binary.LittleEndian.Uint32(qe[qeMiscSelectOffset:])&tdQEMiscSelectMask != tdQEMiscSelect {
		return dcapErr(DCAPErrQEIdentity, "QE report MISCSELECT does not match the TD Quoting Enclave identity")
	}
	if binary.LittleEndian.Uint16(qe[qeISVSVNOffset:]) < tdQEMinISVSVN {
		return dcapErr(DCAPErrQEIdentity, "QE report ISVSVN is below the minimum TD Quoting Enclave version (%d)", tdQEMinISVSVN)
	}
	return nil
}

// checkTDPolicy rejects debug TDs, non-zero SEAM attributes, and TDX modules
// not signed by Intel (MRSIGNERSEAM must be zero for Intel-signed modules).
func checkTDPolicy(body []byte) error {
	for _, b := range body[tdxMRSignerSeamOffset : tdxMRSignerSeamOffset+tdxMeasurementSize] {
		if b != 0 {
			return dcapErr(DCAPErrTDPolicy, "TD report MRSIGNERSEAM is non-zero (TDX module not signed by Intel)")
		}
	}
	if body[tdxTDAttrOffset]&tdAttributesDebug != 0 {
		return dcapErr(DCAPErrTDPolicy, "TD is a debug TD (TDATTRIBUTES.DEBUG=1); its memory is readable by the host")
	}
	if body[tdxTDAttrOffset]&tdAttributesTUDReserved != 0 {
		return dcapErr(DCAPErrTDPolicy, "TD report TDATTRIBUTES has reserved TUD bits set")
	}
	if body[tdxTDAttrOffset+3]&tdAttributesMigratable != 0 {
		return dcapErr(DCAPErrTDPolicy, "TD is migratable (TDATTRIBUTES.MIGRATABLE=1); a migration TD could export its state")
	}
	for _, b := range body[tdxSEAMAttrOffset : tdxSEAMAttrOffset+8] {
		if b != 0 {
			return dcapErr(DCAPErrTDPolicy, "TD report SEAMATTRIBUTES is non-zero")
		}
	}
	return nil
}

// VerifyDCAPQuote verifies an Intel TDX v4/v5 quote against Intel DCAP and the
// pinned Intel SGX Root CA at time now, and returns the signed report_data and
// TD measurements.
func VerifyDCAPQuote(raw []byte, now time.Time) (*DCAPResult, error) {
	root, err := pinnedIntelRoot()
	if err != nil {
		return nil, err
	}
	return verifyDCAPQuoteWithRoot(raw, root, now)
}

// bundleDCAPVerify is the DCAP verifier Verify uses. It is always
// VerifyDCAPQuote (pinned Intel root) outside this package's tests, which
// swap in a test root to exercise bundle verdicts with signed quotes.
var bundleDCAPVerify = VerifyDCAPQuote

func verifyDCAPQuoteWithRoot(raw []byte, root *pckCert, now time.Time) (*DCAPResult, error) {
	raw = append([]byte(nil), raw...) // verify and report from one private copy
	q, err := parseTDXQuote(raw)
	if err != nil {
		return nil, err
	}
	leaf, err := verifyPCKChain(q.pckChainPEM, root, now)
	if err != nil {
		return nil, err
	}
	if !verifyRawECDSA(leaf.pub, q.qeReport, q.qeReportSig) {
		return nil, dcapErr(DCAPErrQESignature, "QE report signature does not verify under PCK leaf key")
	}
	if err := checkQEIdentity(q.qeReport); err != nil {
		return nil, err
	}
	binding := sha256.Sum256(append(append([]byte{}, q.attestKey...), q.qeAuthData...))
	qeRD := q.qeReport[sgxReportDataOffset : sgxReportDataOffset+ReportDataSize]
	var zero [32]byte
	if subtle.ConstantTimeCompare(binding[:], qeRD[:32]) != 1 || subtle.ConstantTimeCompare(zero[:], qeRD[32:]) != 1 {
		return nil, dcapErr(DCAPErrQEBinding, "QE report_data does not bind the quote attestation key")
	}
	attKey, err := p256KeyFromRaw(q.attestKey)
	if err != nil {
		return nil, err
	}
	if !verifyRawECDSA(attKey, q.signedData, q.quoteSig) {
		return nil, dcapErr(DCAPErrQuoteSignature, "TDX quote ECDSA-P256 signature does not verify under attestation key")
	}
	if err := checkTDPolicy(q.tdBody); err != nil {
		return nil, err
	}
	sum := root.fingerprint()
	return &DCAPResult{
		QuoteVersion:    q.version,
		ReportData:      q.reportData(),
		Measurements:    q.measurements(),
		RootFingerprint: hex.EncodeToString(sum[:]),
	}, nil
}

const tdxMeasurementHexLen = 2 * tdxMeasurementSize

func verifyQuote(res *Result, quoteHex string, reportData []byte, opts VerifyOptions, pass, fail func(name, detail string)) {
	raw, err := hex.DecodeString(trimASCII(quoteHex))
	if err != nil {
		fail("tdx_quote_parse", "tdx quote is not valid hex")
		return
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	dcap, dcapErr := bundleDCAPVerify(raw, now)
	var quotedRD [ReportDataSize]byte
	if dcapErr == nil {
		res.QuoteVersion = dcap.QuoteVersion
		quotedRD = dcap.ReportData
		pass("tdx_quote_dcap_signature", fmt.Sprintf("TDX v%d quote: ECDSA-P256 signature, Intel TD QE identity, PCK chain to pinned Intel SGX Root CA, TD policy (non-debug, non-migratable, no reserved TD-under-debug attribute bits, Intel-signed TDX module) (TCB status not evaluated)", dcap.QuoteVersion))
	} else {
		if !opts.AllowUnsignedQuote {
			fail("tdx_quote_dcap_signature", "Intel DCAP verification failed: "+dcapErr.Error())
		} else {
			res.Checks = append(res.Checks, CheckResult{Name: "tdx_quote_dcap_signature", Passed: false, Advisory: true, Detail: "not required (advisory); Intel DCAP verification failed: " + dcapErr.Error()})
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
	if dcapErr == nil && keyBindingPassed(res) {
		// Only a DCAP-verified quote bound to the served key vouches for it: a
		// genuine quote (or a whole genuine bundle) replayed next to another
		// key must not report as verified, expose measurements, or satisfy
		// measurement pins.
		res.QuoteSignatureVerified = true
		m := dcap.Measurements
		res.TDXMeasurements = &m
		res.PCKRootSHA256 = dcap.RootFingerprint
		res.TCBStatus = TCBStatusNotEvaluated
	}
	detail := fmt.Sprintf("TDX v%d report_data binding matches", res.QuoteVersion)
	switch {
	case res.QuoteSignatureVerified:
	case dcapErr == nil:
		detail += " (DCAP-verified quote, but not bound to the served key; it vouches for nothing)"
	default:
		detail += " (structural only; Intel DCAP signature not verified)"
	}
	pass("tdx_quote_report_data_binding", detail)
}

// ValidateMeasurementPin reports whether v is a well-formed 96-hex TD measurement pin.
func ValidateMeasurementPin(v string) bool {
	b, err := hex.DecodeString(trimASCII(v))
	return err == nil && len(b) == tdxMeasurementSize
}

// measurementPins lists the pinnable TD fields in a fixed order.
func measurementPins(opts VerifyOptions) []struct{ name, want string } {
	pins := []struct{ name, want string }{{"expected_mrtd", opts.ExpectedMRTD}}
	for i, v := range opts.ExpectedRTMR {
		pins = append(pins, struct{ name, want string }{fmt.Sprintf("expected_rtmr%d", i), v})
	}
	return append(pins,
		struct{ name, want string }{"expected_mrconfigid", opts.ExpectedMRConfigID},
		struct{ name, want string }{"expected_mrowner", opts.ExpectedMROwner},
		struct{ name, want string }{"expected_mrownerconfig", opts.ExpectedMROwnerConfig},
	)
}

func (m TDXMeasurements) field(pin string) string {
	switch pin {
	case "expected_mrtd":
		return m.MRTD
	case "expected_rtmr0":
		return m.RTMR0
	case "expected_rtmr1":
		return m.RTMR1
	case "expected_rtmr2":
		return m.RTMR2
	case "expected_rtmr3":
		return m.RTMR3
	case "expected_mrconfigid":
		return m.MRConfigID
	case "expected_mrowner":
		return m.MROwner
	case "expected_mrownerconfig":
		return m.MROwnerConfig
	}
	return ""
}

// codeIdentityPins are the pins that together identify the TD image and app.
var codeIdentityPins = []string{"expected_mrtd", "expected_rtmr0", "expected_rtmr1", "expected_rtmr2", "expected_rtmr3"}

// checkMeasurementPins returns the pins that matched the DCAP-verified quote.
func checkMeasurementPins(res *Result, opts VerifyOptions, pass, fail func(name, detail string)) map[string]bool {
	matched := map[string]bool{}
	failedSingle := map[string]bool{}
	for _, p := range measurementPins(opts) {
		if trimASCII(p.want) == "" {
			continue
		}
		if !ValidateMeasurementPin(p.want) {
			failedSingle[p.name] = true
			fail(p.name, fmt.Sprintf("%s pin must be %d hex characters", p.name, tdxMeasurementHexLen))
			continue
		}
		if !res.QuoteSignatureVerified || res.TDXMeasurements == nil {
			failedSingle[p.name] = true
			fail(p.name, "measurement pins require a DCAP-verified TDX quote bound to the served key")
			continue
		}
		wantBytes, _ := hex.DecodeString(trimASCII(p.want))
		gotBytes, gErr := hex.DecodeString(res.TDXMeasurements.field(p.name))
		if gErr != nil || len(gotBytes) != tdxMeasurementSize || subtle.ConstantTimeCompare(wantBytes, gotBytes) != 1 {
			failedSingle[p.name] = true
			fail(p.name, fmt.Sprintf("%s does not match DCAP-verified quote measurement", strings.TrimPrefix(p.name, "expected_")))
			continue
		}
		matched[p.name] = true
		pass(p.name, asciiLower(trimASCII(p.want)))
	}
	expectedImagesOK := checkExpectedImages(res, opts.ExpectedImages, matched, failedSingle, pass, fail)
	if !expectedImagesOK {
		for _, name := range imageIdentityPins {
			delete(matched, name)
		}
	}
	res.CodeIdentityPinned = res.QuoteSignatureVerified
	for _, name := range codeIdentityPins {
		res.CodeIdentityPinned = res.CodeIdentityPinned && matched[name]
	}
	return matched
}

// checkExpectedImages enforces full 4-register tuple matching against
// opts.ExpectedImages. Any empty slice or malformed entry fails closed.
// Explicit single-register pin failures are never overridden.
func checkExpectedImages(res *Result, images []ImagePin, matched, failedSingle map[string]bool, pass, fail func(name, detail string)) bool {
	if images == nil {
		return true
	}
	if len(images) == 0 {
		fail("expected_images", "expected_images must contain at least one image tuple")
		return false
	}
	type decodedImage struct {
		mrtd, rtmr0, rtmr1, rtmr2 []byte
	}
	decoded := make([]decodedImage, len(images))
	allValid := true
	for i, img := range images {
		fields := []struct {
			name string
			val  string
			dst  *[]byte
		}{
			{"mrtd", img.MRTD, &decoded[i].mrtd},
			{"rtmr0", img.RTMR0, &decoded[i].rtmr0},
			{"rtmr1", img.RTMR1, &decoded[i].rtmr1},
			{"rtmr2", img.RTMR2, &decoded[i].rtmr2},
		}
		for _, f := range fields {
			b, err := hex.DecodeString(trimASCII(f.val))
			if err != nil || len(b) != tdxMeasurementSize {
				fail("expected_images", fmt.Sprintf("expected_images[%d].%s pin must be %d hex characters", i, f.name, tdxMeasurementHexLen))
				allValid = false
				continue
			}
			*f.dst = b
		}
	}
	if !allValid {
		return false
	}
	if !res.QuoteSignatureVerified || res.TDXMeasurements == nil {
		fail("expected_images", "measurement pins require a DCAP-verified TDX quote bound to the served key")
		return false
	}
	gotMRTD, err0 := hex.DecodeString(res.TDXMeasurements.MRTD)
	gotRTMR0, err1 := hex.DecodeString(res.TDXMeasurements.RTMR0)
	gotRTMR1, err2 := hex.DecodeString(res.TDXMeasurements.RTMR1)
	gotRTMR2, err3 := hex.DecodeString(res.TDXMeasurements.RTMR2)
	if err0 != nil || err1 != nil || err2 != nil || err3 != nil ||
		len(gotMRTD) != tdxMeasurementSize || len(gotRTMR0) != tdxMeasurementSize ||
		len(gotRTMR1) != tdxMeasurementSize || len(gotRTMR2) != tdxMeasurementSize {
		fail("expected_images", "quote image measurements (MRTD, RTMR0-2) do not match any entry in expected_images")
		return false
	}
	matchedIdx := -1
	for i, d := range decoded {
		eq := subtle.ConstantTimeCompare(d.mrtd, gotMRTD) &
			subtle.ConstantTimeCompare(d.rtmr0, gotRTMR0) &
			subtle.ConstantTimeCompare(d.rtmr1, gotRTMR1) &
			subtle.ConstantTimeCompare(d.rtmr2, gotRTMR2)
		if eq == 1 && matchedIdx < 0 {
			matchedIdx = i
		}
	}
	if matchedIdx < 0 {
		fail("expected_images", "quote image measurements (MRTD, RTMR0-2) do not match any entry in expected_images")
		return false
	}
	for _, name := range imageIdentityPins {
		if !failedSingle[name] {
			matched[name] = true
		}
	}
	pass("expected_images", fmt.Sprintf("matched expected_images[%d] (MRTD, RTMR0-2)", matchedIdx))
	return true
}

// keyBindingChecks run before the quote is checked; all must pass, and
// report_data_keys_binding must be present, for a quote to vouch for the key.
var keyBindingChecks = map[string]bool{
	"ohttp_keys_present":              true,
	"ohttp_keys_sha256":               true,
	"report_data_format":              true,
	"report_data_keys_binding":        true,
	"confinement_hash_format":         true,
	"report_data_confinement_binding": true,
}

func keyBindingPassed(res *Result) bool {
	bound := false
	for _, c := range res.Checks {
		if !keyBindingChecks[c.Name] {
			continue
		}
		if !c.Passed {
			return false
		}
		if c.Name == "report_data_keys_binding" {
			bound = true
		}
	}
	return bound
}
