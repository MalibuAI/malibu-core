// Package synthetic generates fully signed TDX v4 quotes under a throwaway
// test CA so that verifier policy (QE identity, TD attributes, chain shape) is
// tested end to end. The test CA is NOT trusted in production: verifiers use
// it only through test-only entry points. Imported only by tests.
package synthetic

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"path/filepath"
	"time"
)

const outDir = ""

var (
	notBefore  = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	notAfter   = time.Date(2045, 1, 1, 0, 0, 0, 0, time.UTC)
	sgxExtOID  = asn1.ObjectIdentifier{1, 2, 840, 113741, 1, 13, 1}
	tdQEMRSign = must(hex.DecodeString("dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5"))
)

// files collects the generated fixtures by file name (raw bytes; the
// exported copy is hex). Generate is not safe for concurrent use.
var files map[string][]byte

func writeHex(path string, b []byte) {
	files[filepath.Base(path)] = append([]byte(nil), b...)
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

type certOpts struct {
	cn       string
	isCA     bool
	sgxExt   bool
	curve    elliptic.Curve
	critical bool // add an unknown critical extension
}

func mkCert(o certOpts, parent *x509.Certificate, parentKey *ecdsa.PrivateKey, serial int64) (*x509.Certificate, *ecdsa.PrivateKey) {
	if o.curve == nil {
		o.curve = elliptic.P256()
	}
	key := must(ecdsa.GenerateKey(o.curve, rand.Reader))
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: o.cn, Organization: []string{"Synthetic Test CA (not Intel)"}},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		IsCA:                  o.isCA,
		SignatureAlgorithm:    x509.ECDSAWithSHA256,
	}
	if o.isCA {
		tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	} else {
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	}
	if o.sgxExt {
		tmpl.ExtraExtensions = append(tmpl.ExtraExtensions, pkixExt(sgxExtOID, false))
	}
	if o.critical {
		tmpl.ExtraExtensions = append(tmpl.ExtraExtensions, pkixExt(asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 99999, 1}, true))
	}
	signer, signerKey := parent, parentKey
	if parent == nil {
		signer, signerKey = tmpl, key
	}
	der := must(x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey))
	return must(x509.ParseCertificate(der)), key
}

func pkixExt(oid asn1.ObjectIdentifier, critical bool) pkix.Extension {
	return pkix.Extension{Id: oid, Critical: critical, Value: must(asn1.Marshal([]byte{0x01}))}
}

func rawSig(key *ecdsa.PrivateKey, msg []byte) []byte {
	if key.Curve != elliptic.P256() {
		// Non-P-256 PCK keys must be rejected by chain checks before any QE
		// signature is examined; emit a placeholder of the wire size.
		return make([]byte, 64)
	}
	d := sha256.Sum256(msg)
	r, s := must2(ecdsa.Sign(rand.Reader, key, d[:]))
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out
}

func must2(a, b *big.Int, err error) (*big.Int, *big.Int) {
	if err != nil {
		panic(err)
	}
	return a, b
}

func pemOf(certs ...*x509.Certificate) []byte {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return out
}

type quoteOpts struct {
	tdAttributes   [8]byte
	seamAttributes [8]byte
	qeMRSigner     []byte
	qeProdID       uint16
	qeISVSVN       uint16
	qeAttributes   []byte
	certType       uint16
	chain          []byte
	pckKey         *ecdsa.PrivateKey
	attKeyOffCurve bool
}

func buildQuote(o quoteOpts) []byte {
	header := make([]byte, 48)
	binary.LittleEndian.PutUint16(header[0:2], 4)
	binary.LittleEndian.PutUint16(header[2:4], 2)
	binary.LittleEndian.PutUint32(header[4:8], 0x81)
	copy(header[12:28], must(hex.DecodeString("939a7233f79c4ca9940a0db3957f0607")))
	body := make([]byte, 584)
	copy(body[112:120], o.seamAttributes[:])
	copy(body[120:128], o.tdAttributes[:])
	for i := 136; i < 520; i++ {
		body[i] = byte(i)
	}
	// report_data = SHA256(SyntheticOHTTPKeys) || 32 zero bytes, so bundle-level
	// tests can bind these quotes to known HPKE key bytes.
	keysSum := sha256.Sum256([]byte("malibu dcap synthetic ohttp-keys"))
	copy(body[520:], keysSum[:])
	signed := append(append([]byte{}, header...), body...)

	attKey := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	attPub := elliptic.Marshal(elliptic.P256(), attKey.PublicKey.X, attKey.PublicKey.Y)[1:] //nolint:staticcheck
	if o.attKeyOffCurve {
		attPub = append([]byte(nil), attPub...)
		attPub[63] ^= 0x01 // (x, y+1) is not on P-256; the QE binding still covers it
	}
	authData := []byte("synthetic-qe-auth-data-0123456789")

	qe := make([]byte, 384)
	attrs := o.qeAttributes
	if attrs == nil {
		attrs = must(hex.DecodeString("1500000000000000e700000000000000"))
	}
	copy(qe[48:64], attrs)
	mr := o.qeMRSigner
	if mr == nil {
		mr = tdQEMRSign
	}
	copy(qe[128:160], mr)
	binary.LittleEndian.PutUint16(qe[256:258], o.qeProdID)
	binary.LittleEndian.PutUint16(qe[258:260], o.qeISVSVN)
	bind := sha256.Sum256(append(append([]byte{}, attPub...), authData...))
	copy(qe[320:352], bind[:])
	qeSig := rawSig(o.pckKey, qe)

	var cert []byte
	cert = append(cert, qe...)
	cert = append(cert, qeSig...)
	cert = binary.LittleEndian.AppendUint16(cert, uint16(len(authData)))
	cert = append(cert, authData...)
	cert = binary.LittleEndian.AppendUint16(cert, 5)
	cert = binary.LittleEndian.AppendUint32(cert, uint32(len(o.chain)))
	cert = append(cert, o.chain...)

	var sig []byte
	sig = append(sig, rawSig(attKey, signed)...)
	sig = append(sig, attPub...)
	sig = binary.LittleEndian.AppendUint16(sig, o.certType)
	sig = binary.LittleEndian.AppendUint32(sig, uint32(len(cert)))
	sig = append(sig, cert...)

	out := append([]byte{}, signed...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(sig)))
	return append(out, sig...)
}

// Generate returns every fixture by file name, freshly signed: keys and
// signatures are random on each run, the outcome each one tests is not.
func Generate() map[string][]byte {
	files = map[string][]byte{}
	generate()
	return files
}

func generate() {
	root, rootKey := mkCert(certOpts{cn: "Intel SGX Root CA", isCA: true}, nil, nil, 1)
	inter, interKey := mkCert(certOpts{cn: "Intel SGX PCK Platform CA", isCA: true}, root, rootKey, 2)
	leaf, leafKey := mkCert(certOpts{cn: "Intel SGX PCK Certificate", sgxExt: true}, inter, interKey, 3)

	interNoCA, interNoCAKey := mkCert(certOpts{cn: "Intel SGX PCK Platform CA"}, root, rootKey, 4)
	leafUnderNoCA, leafUnderNoCAKey := mkCert(certOpts{cn: "Intel SGX PCK Certificate", sgxExt: true}, interNoCA, interNoCAKey, 5)
	interWrongCN, interWrongCNKey := mkCert(certOpts{cn: "Intel SGX TCB Signing", isCA: true}, root, rootKey, 6)
	leafUnderWrongCN, leafUnderWrongCNKey := mkCert(certOpts{cn: "Intel SGX PCK Certificate", sgxExt: true}, interWrongCN, interWrongCNKey, 7)
	leafNoExt, leafNoExtKey := mkCert(certOpts{cn: "Intel SGX PCK Certificate"}, inter, interKey, 8)
	leafCA, leafCAKey := mkCert(certOpts{cn: "Intel SGX PCK Certificate", sgxExt: true, isCA: true}, inter, interKey, 9)
	leafP384, leafP384Key := mkCert(certOpts{cn: "Intel SGX PCK Certificate", sgxExt: true, curve: elliptic.P384()}, inter, interKey, 10)
	leafCrit, leafCritKey := mkCert(certOpts{cn: "Intel SGX PCK Certificate", sgxExt: true, critical: true}, inter, interKey, 11)
	otherRoot, _ := mkCert(certOpts{cn: "Intel SGX Root CA", isCA: true}, nil, nil, 12)

	base := func() quoteOpts {
		return quoteOpts{qeProdID: 2, qeISVSVN: 4, certType: 6, chain: pemOf(leaf, inter, root), pckKey: leafKey}
	}
	write := func(name string, o quoteOpts) {
		writeHex(filepath.Join(outDir, name+".hex"), buildQuote(o))
	}

	write("good.dat", base())
	o := base()
	o.chain = pemOf(leaf, inter)
	write("good_no_embedded_root.dat", o)
	o = base()
	o.tdAttributes[0] = 0x01
	write("td_debug.dat", o)
	o = base()
	o.seamAttributes[0] = 0x01
	write("seam_attributes.dat", o)
	o = base()
	o.qeMRSigner = make([]byte, 32)
	write("qe_wrong_mrsigner.dat", o)
	o = base()
	o.qeProdID = 1
	write("qe_wrong_prodid.dat", o)
	o = base()
	o.qeISVSVN = 3
	write("qe_low_isvsvn.dat", o)
	o = base()
	o.qeAttributes = must(hex.DecodeString("1700000000000000e700000000000000")) // QE DEBUG bit set
	write("qe_debug.dat", o)
	o = base()
	o.attKeyOffCurve = true
	write("attestation_key_off_curve.dat", o)
	o = base()
	o.certType = 3
	write("no_pck_chain.dat", o)
	o = base()
	o.chain, o.pckKey = pemOf(leafUnderNoCA, interNoCA, root), leafUnderNoCAKey
	write("intermediate_not_ca.dat", o)
	o = base()
	o.chain, o.pckKey = pemOf(leafUnderWrongCN, interWrongCN, root), leafUnderWrongCNKey
	write("intermediate_wrong_cn.dat", o)
	o = base()
	o.chain, o.pckKey = pemOf(leafNoExt, inter, root), leafNoExtKey
	write("leaf_missing_sgx_extension.dat", o)
	o = base()
	o.chain, o.pckKey = pemOf(leafCA, inter, root), leafCAKey
	write("leaf_is_ca.dat", o)
	o = base()
	o.chain, o.pckKey = pemOf(leafP384, inter, root), leafP384Key
	write("leaf_p384.dat", o)
	o = base()
	o.chain, o.pckKey = pemOf(leafCrit, inter, root), leafCritKey
	write("leaf_unknown_critical_extension.dat", o)
	o = base()
	o.chain = pemOf(leaf, inter, otherRoot)
	write("embedded_root_mismatch.dat", o)
	o = base()
	o.chain = append(append(pemOf(leaf), []byte("junk between certificates\n")...), pemOf(inter, root)...)
	write("pem_junk.dat", o)

	writeHex(filepath.Join(outDir, "test_root.der.hex"), root.Raw)
}
