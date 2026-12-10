package tee

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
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
//  5. TD policy: the TD is not a debug TD (TDATTRIBUTES.DEBUG == 0) and
//     SEAMATTRIBUTES is zero.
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

// IntelSGXRootCASHA256 is the SHA-256 fingerprint of the DER-encoded Intel SGX
// Root CA published at certificates.trustedservices.intel.com.
const IntelSGXRootCASHA256 = "44a0196b2b99f889b8e149e95b807a350e7424964399e885a7cbb8ccfab674d3"

// Intel TD Quoting Enclave identity (Intel PCS tdx/certification/v4/qe/identity, id "TD_QE").
const (
	tdQEMRSignerHex     = "dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5"
	tdQEISVProdID       = 2
	tdQEAttributesHex   = "11000000000000000000000000000000"
	tdQEAttributesMask  = "fbffffffffffffff0000000000000000"
	tdQEMiscSelect      = 0x00000000
	tdQEMiscSelectMask  = 0xffffffff
	tdQEMinISVSVN       = 4
	pckLeafCN           = "Intel SGX PCK Certificate"
	pckPlatformCACN     = "Intel SGX PCK Platform CA"
	pckProcessorCACN    = "Intel SGX PCK Processor CA"
	tdAttributesDebug   = 0x01
	tdxTDReportSizeTD10 = 584
	tdxSEAMAttrOffset   = 112
	tdxTDAttrOffset     = 120
	tdxXFAMOffset       = 128
	tdxMRTDOffset       = 136
	tdxMRConfigIDOffset = 184
	tdxMROwnerOffset    = 232
	tdxMROwnerCfgOffset = 280
	tdxRTMR0Offset      = 328
	tdxMeasurementSize  = 48
	ecdsaSigSize        = 64
	ecdsaPubKeySize     = 64
	certDataTypeQE      = 6
	certDataTypePCK     = 5
	sgxReportBodySize   = 384
	qeMiscSelectOffset  = 16
	qeAttributesOffset  = 48
	qeMRSignerOffset    = 128
	qeISVProdIDOffset   = 256
	qeISVSVNOffset      = 258
	sgxReportDataOffset = 320
	maxQuoteBytes       = 64 << 10
	maxPCKChainBytes    = 32 << 10
)

var sgxPCKExtensionOID = asn1.ObjectIdentifier{1, 2, 840, 113741, 1, 13, 1}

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
		bodyType, err := r.u16("v5 body_type")
		if err != nil {
			return version, nil, 0, err
		}
		bodySize, err := r.u32("v5 body_size")
		if err != nil {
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

// parsePEMChain decodes a PEM certificate chain strictly: only whitespace may
// surround or separate CERTIFICATE blocks, and blocks carry no headers.
func parsePEMChain(chainPEM []byte) ([]*x509.Certificate, error) {
	rest := bytes.TrimRight(chainPEM, "\x00")
	var certs []*x509.Certificate
	for {
		rest = bytes.TrimLeft(rest, " \t\r\n")
		if len(rest) == 0 {
			break
		}
		if !bytes.HasPrefix(rest, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, dcapErr(DCAPErrChain, "PCK certificate chain contains non-certificate PEM data")
		}
		block, next := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return nil, dcapErr(DCAPErrChain, "PCK certificate chain contains malformed PEM data")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, dcapErr(DCAPErrChain, "parse PCK certificate: %v", err)
		}
		certs = append(certs, cert)
		rest = next
	}
	return certs, nil
}

func checkValidity(c *x509.Certificate, now time.Time, label string) error {
	if now.Before(c.NotBefore) || now.After(c.NotAfter) {
		return dcapErr(DCAPErrChain, "%s certificate is outside its validity window", label)
	}
	return nil
}

func hasExtension(c *x509.Certificate, oid asn1.ObjectIdentifier) bool {
	for _, e := range c.Extensions {
		if e.Id.Equal(oid) {
			return true
		}
	}
	return false
}

// verifyPCKChain enforces the exact Intel PCK chain shape against root.
func verifyPCKChain(chainPEM []byte, root *x509.Certificate, now time.Time) (*x509.Certificate, error) {
	certs, err := parsePEMChain(chainPEM)
	if err != nil {
		return nil, err
	}
	if len(certs) != 2 && len(certs) != 3 {
		return nil, dcapErr(DCAPErrChain, "PCK certificate chain must be leaf, PCK CA, and optionally the root (got %d certificates)", len(certs))
	}
	if len(certs) == 3 && !bytes.Equal(certs[2].Raw, root.Raw) {
		return nil, dcapErr(DCAPErrChain, "embedded root certificate does not match the pinned Intel SGX Root CA")
	}
	leaf, ca := certs[0], certs[1]
	for _, c := range []*x509.Certificate{leaf, ca} {
		if len(c.UnhandledCriticalExtensions) != 0 {
			return nil, dcapErr(DCAPErrChain, "PCK chain certificate has an unknown critical extension")
		}
		if c.SignatureAlgorithm != x509.ECDSAWithSHA256 {
			return nil, dcapErr(DCAPErrChain, "PCK chain certificate is not signed with ECDSA-SHA256")
		}
	}
	if !ca.BasicConstraintsValid || !ca.IsCA || (ca.Subject.CommonName != pckPlatformCACN && ca.Subject.CommonName != pckProcessorCACN) {
		return nil, dcapErr(DCAPErrChain, "PCK chain intermediate is not an Intel SGX PCK Platform/Processor CA")
	}
	if leaf.IsCA || leaf.Subject.CommonName != pckLeafCN || !hasExtension(leaf, sgxPCKExtensionOID) {
		return nil, dcapErr(DCAPErrChain, "PCK chain leaf is not an Intel SGX PCK certificate")
	}
	if pub, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		return nil, dcapErr(DCAPErrChain, "PCK leaf public key is not ECDSA P-256")
	}
	if !bytes.Equal(ca.RawIssuer, root.RawSubject) || !bytes.Equal(leaf.RawIssuer, ca.RawSubject) {
		return nil, dcapErr(DCAPErrChain, "PCK certificate chain issuer/subject names do not link")
	}
	for _, v := range []struct {
		c     *x509.Certificate
		label string
	}{{leaf, "PCK leaf"}, {ca, "PCK CA"}, {root, "Intel SGX Root CA"}} {
		if err := checkValidity(v.c, now, v.label); err != nil {
			return nil, err
		}
	}
	if err := ca.CheckSignatureFrom(root); err != nil {
		return nil, dcapErr(DCAPErrChain, "PCK CA certificate is not signed by the pinned Intel SGX Root CA")
	}
	if err := leaf.CheckSignatureFrom(ca); err != nil {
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

// checkTDPolicy rejects debug TDs and non-zero SEAM attributes.
func checkTDPolicy(body []byte) error {
	if body[tdxTDAttrOffset]&tdAttributesDebug != 0 {
		return dcapErr(DCAPErrTDPolicy, "TD is a debug TD (TDATTRIBUTES.DEBUG=1); its memory is readable by the host")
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

func verifyDCAPQuoteWithRoot(raw []byte, root *x509.Certificate, now time.Time) (*DCAPResult, error) {
	raw = append([]byte(nil), raw...) // verify and report from one private copy
	q, err := parseTDXQuote(raw)
	if err != nil {
		return nil, err
	}
	leaf, err := verifyPCKChain(q.pckChainPEM, root, now)
	if err != nil {
		return nil, err
	}
	if !verifyRawECDSA(leaf.PublicKey.(*ecdsa.PublicKey), q.qeReport, q.qeReportSig) {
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
	sum := sha256.Sum256(root.Raw)
	return &DCAPResult{
		QuoteVersion:    q.version,
		ReportData:      q.reportData(),
		Measurements:    q.measurements(),
		RootFingerprint: hex.EncodeToString(sum[:]),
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
		pass("tdx_quote_dcap_signature", fmt.Sprintf("TDX v%d quote: ECDSA-P256 signature, Intel TD QE identity, PCK chain to pinned Intel SGX Root CA, non-debug TD (TCB status not evaluated)", dcap.QuoteVersion))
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
