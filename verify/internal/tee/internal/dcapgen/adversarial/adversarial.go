// Package adversarial generates DCAP vectors whose certificates are built by
// hand, so DER/X.509 and PEM edge cases can be expressed. Everything is signed
// under a throwaway test root (root.der, never trusted in production).
// Imported only by tests.
package adversarial

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"path/filepath"
	"strings"
)

const outDir = ""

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

func tlv(tag byte, content []byte) []byte {
	n := len(content)
	var l []byte
	switch {
	case n < 0x80:
		l = []byte{byte(n)}
	case n < 0x100:
		l = []byte{0x81, byte(n)}
	case n < 0x10000:
		l = []byte{0x82, byte(n >> 8), byte(n)}
	default:
		l = []byte{0x83, byte(n >> 16), byte(n >> 8), byte(n)}
	}
	return append(append([]byte{tag}, l...), content...)
}
func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
func seq(parts ...[]byte) []byte { return tlv(0x30, cat(parts...)) }
func set(parts ...[]byte) []byte { return tlv(0x31, cat(parts...)) }
func oid(o ...int) []byte        { return must(asn1.Marshal(asn1.ObjectIdentifier(o))) }
func octet(b []byte) []byte      { return tlv(0x04, b) }
func boolT() []byte              { return []byte{0x01, 0x01, 0xff} }
func integer(v byte) []byte      { return []byte{0x02, 0x01, v} }
func bitstr(b []byte) []byte     { return tlv(0x03, append([]byte{0}, b...)) }

var (
	oidCN      = []int{2, 5, 4, 3}
	oidO       = []int{2, 5, 4, 10}
	oidSGX     = []int{1, 2, 840, 113741, 1, 13, 1}
	oidBC      = []int{2, 5, 29, 19}
	oidKU      = []int{2, 5, 29, 15}
	oidSAN     = []int{2, 5, 29, 17}
	oidECDSA   = []int{1, 2, 840, 10045, 4, 3, 2}
	algECDSA   = seq(oid(oidECDSA...))
	algECDSANl = seq(oid(oidECDSA...), []byte{0x05, 0x00})
	v3         = tlv(0xa0, integer(2))
)

func name(cn string) []byte {
	return seq(set(seq(oid(oidCN...), tlv(0x0c, []byte(cn)))), set(seq(oid(oidO...), tlv(0x0c, []byte("Synthetic adversarial CA (not Intel)")))))
}

func ext(o []byte, critical bool, value []byte, extra ...[]byte) []byte {
	parts := [][]byte{o}
	if critical {
		parts = append(parts, boolT())
	}
	parts = append(parts, octet(value))
	parts = append(parts, extra...)
	return seq(parts...)
}

func bcCA(ca bool) []byte {
	if ca {
		return seq(boolT())
	}
	return seq()
}

var (
	kuCertSign = []byte{0x03, 0x02, 0x01, 0x06}
	kuDigSig   = []byte{0x03, 0x02, 0x07, 0x80}
	sgxValue   = seq(seq(oid(1, 2, 840, 113741, 1, 13, 1, 1), octet(make([]byte, 16))))
)

type spec struct {
	version   []byte // nil = omit
	serial    byte
	innerAlg  []byte
	outerAlg  []byte
	issuer    []byte
	validity  []byte
	subject   []byte
	spki      []byte
	extFields [][]byte // full [3] elements (and anything else after spki)
	afterSig  [][]byte
	signerKey *ecdsa.PrivateKey
	key       *ecdsa.PrivateKey
}

func utc(s string) []byte { return tlv(0x17, []byte(s)) }
func gen(s string) []byte { return tlv(0x18, []byte(s)) }

var defValidity = seq(utc("250101000000Z"), utc("450101000000Z"))

func spkiOf(pub *ecdsa.PublicKey) []byte { return must(x509.MarshalPKIXPublicKey(pub)) }

func exts(e ...[]byte) []byte { return tlv(0xa3, seq(e...)) }

func build(s spec) []byte {
	tbsParts := [][]byte{}
	if s.version != nil {
		tbsParts = append(tbsParts, s.version)
	}
	tbsParts = append(tbsParts, integer(s.serial), s.innerAlg, s.issuer, s.validity, s.subject, s.spki)
	tbsParts = append(tbsParts, s.extFields...)
	tbs := seq(tbsParts...)
	d := sha256.Sum256(tbs)
	sig := must(ecdsa.SignASN1(rand.Reader, s.signerKey, d[:]))
	parts := [][]byte{tbs, s.outerAlg, bitstr(sig)}
	parts = append(parts, s.afterSig...)
	return seq(parts...)
}

var (
	rootKey  = must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	interKey = must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	leafKey  = must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	rootName = name("Intel SGX Root CA")
	intName  = name("Intel SGX PCK Platform CA")
	leafName = name("Intel SGX PCK Certificate")
)

func rootSpec() spec {
	return spec{version: v3, serial: 1, innerAlg: algECDSA, outerAlg: algECDSA, issuer: rootName, validity: defValidity, subject: rootName,
		spki: spkiOf(&rootKey.PublicKey), extFields: [][]byte{exts(ext(oid(oidBC...), true, bcCA(true)), ext(oid(oidKU...), true, kuCertSign))},
		signerKey: rootKey, key: rootKey}
}
func interSpec() spec {
	return spec{version: v3, serial: 2, innerAlg: algECDSA, outerAlg: algECDSA, issuer: rootName, validity: defValidity, subject: intName,
		spki: spkiOf(&interKey.PublicKey), extFields: [][]byte{exts(ext(oid(oidBC...), true, bcCA(true)), ext(oid(oidKU...), true, kuCertSign))},
		signerKey: rootKey, key: interKey}
}
func leafExts(extra ...[]byte) []byte {
	return exts(append([][]byte{ext(oid(oidKU...), true, kuDigSig), ext(oid(oidSGX...), false, sgxValue)}, extra...)...)
}
func leafSpec() spec {
	return spec{version: v3, serial: 3, innerAlg: algECDSA, outerAlg: algECDSA, issuer: intName, validity: defValidity, subject: leafName,
		spki: spkiOf(&leafKey.PublicKey), extFields: [][]byte{leafExts()}, signerKey: interKey, key: leafKey}
}

var rootDER = build(rootSpec())

func pemOf(ders ...[]byte) []byte {
	var out []byte
	for _, d := range ders {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})...)
	}
	return out
}

// ---- quote ----

type qopts struct {
	version        int
	bodyType       uint16
	bodySize       int
	tdAttributes   [8]byte
	seamAttributes [8]byte
	mrSignerSeam   []byte
	qeVendor       []byte
	chain          []byte
	pckKey         *ecdsa.PrivateKey // nil = placeholder sig
	trailing       []byte
}

func rawSig(key *ecdsa.PrivateKey, msg []byte) []byte {
	if key == nil || key.Curve != elliptic.P256() {
		return make([]byte, 64)
	}
	d := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, key, d[:])
	if err != nil {
		panic(err)
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out
}

var tdQEMRSigner = must(hex.DecodeString("dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5"))

func buildQuote(o qopts) []byte {
	if o.version == 0 {
		o.version = 4
	}
	if o.bodySize == 0 {
		o.bodySize = 584
	}
	header := make([]byte, 48)
	binary.LittleEndian.PutUint16(header[0:2], uint16(o.version))
	binary.LittleEndian.PutUint16(header[2:4], 2)
	binary.LittleEndian.PutUint32(header[4:8], 0x81)
	vendor := o.qeVendor
	if vendor == nil {
		vendor = must(hex.DecodeString("939a7233f79c4ca9940a0db3957f0607"))
	}
	copy(header[12:28], vendor)
	body := make([]byte, o.bodySize)
	copy(body[64:112], o.mrSignerSeam)
	copy(body[112:120], o.seamAttributes[:])
	copy(body[120:128], o.tdAttributes[:])
	for i := 136; i < 520; i++ {
		body[i] = byte(i)
	}
	copy(body[520:], []byte("adversarial report_data"))
	signed := append([]byte{}, header...)
	if o.version == 5 {
		signed = binary.LittleEndian.AppendUint16(signed, o.bodyType)
		signed = binary.LittleEndian.AppendUint32(signed, uint32(o.bodySize))
	}
	signed = append(signed, body...)

	attKey := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	attPub := must(attKey.PublicKey.Bytes())[1:]
	authData := []byte("adversarial-qe-auth-data")
	qe := make([]byte, 384)
	copy(qe[48:64], must(hex.DecodeString("1500000000000000e700000000000000")))
	copy(qe[128:160], tdQEMRSigner)
	binary.LittleEndian.PutUint16(qe[256:258], 2)
	binary.LittleEndian.PutUint16(qe[258:260], 4)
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
	sig = binary.LittleEndian.AppendUint16(sig, 6)
	sig = binary.LittleEndian.AppendUint32(sig, uint32(len(cert)))
	sig = append(sig, cert...)

	out := append([]byte{}, signed...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(sig)))
	out = append(out, sig...)
	return append(out, o.trailing...)
}

func write(name string, q []byte) {
	writeHex(filepath.Join(outDir, name+".dat.hex"), q)
}

// chain builds a quote from leaf/inter specs (root embedded unless noRoot).
func chainQuote(name string, l, i spec, pckKey *ecdsa.PrivateKey) {
	write(name, buildQuote(qopts{chain: pemOf(build(l), build(i), rootDER), pckKey: pckKey}))
}

func compressed(pub *ecdsa.PublicKey) []byte {
	b := must(pub.Bytes())
	x := b[1:33]
	prefix := byte(0x02)
	if b[64]&1 == 1 {
		prefix = 0x03
	}
	return append([]byte{prefix}, x...)
}

// Generate returns every fixture by file name, freshly signed: keys and
// signatures are random on each run, the outcome each one tests is not.
func Generate() map[string][]byte {
	files = map[string][]byte{}
	generate()
	return files
}

func generate() {
	writeHex(filepath.Join(outDir, "root.der.hex"), rootDER)
	L, I := leafSpec, interSpec

	// Baselines.
	chainQuote("00_baseline_good", L(), I(), leafKey)
	write("01_v5_td10_good", buildQuote(qopts{version: 5, bodyType: 2, bodySize: 584, chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey}))
	write("02_v5_td15_good", buildQuote(qopts{version: 5, bodyType: 3, bodySize: 648, chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey}))
	q := qopts{version: 5, bodyType: 3, bodySize: 648, chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey}
	q.tdAttributes[0] = 1
	write("03_v5_td15_debug", buildQuote(q))
	q.tdAttributes[0] = 0
	q.seamAttributes[7] = 0x80
	write("04_v5_td15_seam_high_bit", buildQuote(q))
	q = qopts{version: 5, bodyType: 3, bodySize: 584, chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey}
	write("05_v5_td15_wrong_size", buildQuote(q))
	q = qopts{chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey, mrSignerSeam: bytes.Repeat([]byte{0xaa}, 48)}
	write("06_mrsignerseam_nonzero", buildQuote(q))
	q = qopts{chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey, qeVendor: make([]byte, 16)}
	write("07_qe_vendor_zero", buildQuote(q))
	q = qopts{chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey, trailing: make([]byte, 100)}
	write("08_zero_padding", buildQuote(q))
	q.trailing = []byte{0, 0, 1}
	write("09_trailing_nonzero", buildQuote(q))
	// TD attributes: high bits set (non-debug), e.g. PERFMON bit 63, SEPT_VE_DISABLE off
	q = qopts{chain: pemOf(build(L()), build(I()), rootDER), pckKey: leafKey}
	q.tdAttributes = [8]byte{0xfe, 0, 0, 0, 0, 0, 0, 0x80}
	write("10_td_attr_tud_reserved_bits", buildQuote(q))
	q.tdAttributes = [8]byte{0, 0, 0, 0x10, 0, 0, 0, 0x80} // SEPT_VE_DISABLE + PERFMON
	write("10a_td_attr_sept_ve_disable_perfmon", buildQuote(q))
	q.tdAttributes = [8]byte{0, 0, 0, 0x30, 0, 0, 0, 0} // SEPT_VE_DISABLE + MIGRATABLE
	write("10b_td_attr_migratable", buildQuote(q))

	// Intermediate key not P-256.
	{
		k384 := must(ecdsa.GenerateKey(elliptic.P384(), rand.Reader))
		i := I()
		i.spki, i.key = spkiOf(&k384.PublicKey), k384
		l := L()
		l.signerKey = k384
		chainQuote("20_inter_p384", l, i, leafKey)
	}
	// Intermediate keyUsage without keyCertSign.
	{
		i := I()
		i.extFields = [][]byte{exts(ext(oid(oidBC...), true, bcCA(true)), ext(oid(oidKU...), true, kuDigSig))}
		chainQuote("21_inter_ku_no_certsign", L(), i, leafKey)
	}
	// Leaf unknown critical extension with trailing element inside Extension SEQUENCE.
	{
		l := L()
		l.extFields = [][]byte{leafExts(ext(oid(1, 3, 6, 1, 4, 1, 99999, 1), true, []byte{0x05, 0x00}, []byte{0x05, 0x00}))}
		chainQuote("22_leaf_crit_ext_trailing_elem", l, I(), leafKey)
	}
	// Leaf BC ext with two OCTET STRINGs: first says CA, last says not CA.
	{
		l := L()
		l.extFields = [][]byte{leafExts(seq(oid(oidBC...), octet(bcCA(true)), octet(bcCA(false))))}
		chainQuote("23_leaf_bc_two_values_first_ca", l, I(), leafKey)
	}
	// Intermediate BC: first not CA, last CA.
	{
		i := I()
		i.extFields = [][]byte{exts(seq(oid(oidBC...), boolT(), octet(bcCA(false)), octet(bcCA(true))), ext(oid(oidKU...), true, kuCertSign))}
		chainQuote("24_inter_bc_two_values_last_ca", L(), i, leafKey)
	}
	// Leaf critical SAN with only otherName.
	{
		san := seq(tlv(0xa0, cat(oid(1, 3, 6, 1, 4, 1, 99999, 2), tlv(0xa0, tlv(0x0c, []byte("x"))))))
		l := L()
		l.extFields = [][]byte{leafExts(ext(oid(oidSAN...), true, san))}
		chainQuote("25_leaf_crit_san_othername_only", l, I(), leafKey)
	}
	// Leaf critical inhibitAnyPolicy and policyConstraints.
	{
		l := L()
		l.extFields = [][]byte{leafExts(ext(oid(2, 5, 29, 54), true, integer(0)))}
		chainQuote("26_leaf_crit_inhibit_any_policy", l, I(), leafKey)
		l = L()
		l.extFields = [][]byte{leafExts(ext(oid(2, 5, 29, 36), true, seq(tlv(0x80, []byte{0}))))}
		chainQuote("27_leaf_crit_policy_constraints", l, I(), leafKey)
	}
	// Version 1 certs (no [0] version) with extensions.
	{
		l := L()
		l.version = nil
		chainQuote("28_leaf_v1_with_exts", l, I(), leafKey)
		i := I()
		i.version = nil
		chainQuote("29_inter_v1_with_exts", L(), i, leafKey)
		l = L()
		l.version = tlv(0xa0, integer(7))
		chainQuote("30_leaf_version_8", l, I(), leafKey)
		l = L()
		l.version = tlv(0xa0, integer(1))
		chainQuote("31_leaf_v2_with_exts", l, I(), leafKey)
	}
	// ECDSA-SHA256 AlgorithmIdentifier with NULL params; inner/outer mismatch.
	{
		l := L()
		l.innerAlg, l.outerAlg = algECDSANl, algECDSANl
		chainQuote("32_leaf_sigalg_null_params", l, I(), leafKey)
		l = L()
		l.outerAlg = algECDSANl
		chainQuote("33_leaf_sigalg_outer_null_only", l, I(), leafKey)
	}
	// CN string-type tricks.
	{
		bmp := []byte{}
		for _, r := range "Intel SGX PCK Certificate" {
			bmp = append(bmp, 0, byte(r))
		}
		mk := func(cnEl []byte) []byte {
			return seq(set(seq(oid(oidCN...), cnEl)), set(seq(oid(oidO...), tlv(0x0c, []byte("Synthetic adversarial CA (not Intel)")))))
		}
		l := L()
		l.subject = mk(tlv(0x1e, bmp))
		chainQuote("34_leaf_cn_bmpstring", l, I(), leafKey)
		l = L()
		l.subject = mk(tlv(0x04, []byte("Intel SGX PCK Certificate")))
		chainQuote("35_leaf_cn_octetstring", l, I(), leafKey)
		l = L()
		l.subject = mk(tlv(0x13, []byte("Intel SGX PCK Certificate")))
		chainQuote("36_leaf_cn_printable", l, I(), leafKey)
		// Non-minimal CN attribute OID (2.5.4.3 with 0x80 pad on last arc) plus a decoy real CN first.
		badCN := []byte{0x06, 0x03, 0x55, 0x04, 0x80 | 0, 0x03}
		badCN = []byte{0x06, 0x04, 0x55, 0x04, 0x80, 0x03}
		l = L()
		l.subject = seq(set(seq(badCN, tlv(0x0c, []byte("Intel SGX PCK Certificate")))))
		chainQuote("37_leaf_cn_oid_nonminimal", l, I(), leafKey)
		// Non-minimal SGX extension OID.
		sgxNM := []byte{0x06, 0x0a, 0x2a, 0x86, 0x48, 0x86, 0xf8, 0x4d, 0x01, 0x0d, 0x80, 0x01}
		l = L()
		l.extFields = [][]byte{exts(ext(oid(oidKU...), true, kuDigSig), seq(sgxNM, octet(sgxValue)))}
		chainQuote("38_leaf_sgx_oid_nonminimal", l, I(), leafKey)
		// Multi-valued RDN / two CNs: decoy first, real last vs reversed.
		l = L()
		l.subject = seq(set(seq(oid(oidCN...), tlv(0x0c, []byte("Evil Leaf")))), set(seq(oid(oidCN...), tlv(0x0c, []byte("Intel SGX PCK Certificate")))))
		chainQuote("39_leaf_two_cns_real_last", l, I(), leafKey)
		l = L()
		l.subject = seq(set(seq(oid(oidCN...), tlv(0x0c, []byte("Intel SGX PCK Certificate")))), set(seq(oid(oidCN...), tlv(0x0c, []byte("Evil Leaf")))))
		chainQuote("40_leaf_two_cns_real_first", l, I(), leafKey)
	}
	// SPKI point encodings.
	{
		l := L()
		l.spki = seq(seq(oid(1, 2, 840, 10045, 2, 1), oid(1, 2, 840, 10045, 3, 1, 7)), bitstr(compressed(&leafKey.PublicKey)))
		chainQuote("41_leaf_spki_compressed", l, I(), leafKey)
		l = L()
		bad := must(leafKey.PublicKey.Bytes())
		bad = append([]byte{}, bad...)
		bad[64] ^= 1
		l.spki = seq(seq(oid(1, 2, 840, 10045, 2, 1), oid(1, 2, 840, 10045, 3, 1, 7)), bitstr(bad))
		chainQuote("42_leaf_spki_off_curve", l, I(), leafKey)
		i := I()
		i.spki = seq(seq(oid(1, 2, 840, 10045, 2, 1), oid(1, 2, 840, 10045, 3, 1, 7)), bitstr(compressed(&interKey.PublicKey)))
		chainQuote("43_inter_spki_compressed", L(), i, leafKey)
	}
	// Time encodings.
	{
		l := L()
		l.validity = seq(utc("250101000000Z"), gen("20450101000000.5Z"))
		chainQuote("44_leaf_gentime_fraction", l, I(), leafKey)
		l = L()
		l.validity = seq(utc("251301000000Z"), utc("450101000000Z"))
		chainQuote("45_leaf_utctime_month13", l, I(), leafKey)
		l = L()
		l.validity = seq(utc("2501010000Z"), utc("450101000000Z"))
		chainQuote("46_leaf_utctime_no_seconds", l, I(), leafKey)
		l = L()
		l.validity = seq(utc("250101000000+0000"), utc("450101000000Z"))
		chainQuote("47_leaf_utctime_offset", l, I(), leafKey)
		l = L()
		l.validity = seq(utc("250101000000Z"), utc("261209235960Z")) // second 60 normalises in JS
		chainQuote("48_leaf_utctime_sec60_expired", l, I(), leafKey)
	}
	// Structural junk.
	{
		l := L()
		l.afterSig = [][]byte{[]byte{0x05, 0x00}}
		chainQuote("49_leaf_junk_after_signature", l, I(), leafKey)
		l = L()
		l.extFields = [][]byte{leafExts(), exts(ext(oid(1, 3, 6, 1, 4, 1, 99999, 3), true, []byte{0x05, 0x00}))}
		chainQuote("50_leaf_second_ext_block_unknown_critical", l, I(), leafKey)
		l = L()
		l.extFields = [][]byte{leafExts(), tlv(0x85, []byte{1, 2, 3})}
		chainQuote("51_leaf_junk_field_after_exts", l, I(), leafKey)
		i := I()
		i.extFields = [][]byte{exts(ext(oid(oidKU...), true, kuCertSign)), exts(ext(oid(oidBC...), true, bcCA(true)))}
		chainQuote("52_inter_bc_in_second_ext_block", L(), i, leafKey)
		l = L()
		l.extFields = [][]byte{tlv(0x81, []byte{0, 1}), leafExts()}
		chainQuote("53_leaf_issuer_unique_id_v3", l, I(), leafKey)
		l = L()
		l.extFields = [][]byte{leafExts(ext(oid(oidKU...), true, kuDigSig))}
		chainQuote("54_leaf_duplicate_ext", l, I(), leafKey)
		// Critical BOOLEAN encoded as 0x01 (non-DER TRUE) on unknown ext
		l = L()
		l.extFields = [][]byte{leafExts(seq(oid(1, 3, 6, 1, 4, 1, 99999, 4), []byte{0x01, 0x01, 0x01}, octet([]byte{0x05, 0x00})))}
		chainQuote("55_leaf_crit_bool_0x01", l, I(), leafKey)
		// Explicit critical FALSE (DER forbids DEFAULT encoding) on unknown ext
		l = L()
		l.extFields = [][]byte{leafExts(seq(oid(1, 3, 6, 1, 4, 1, 99999, 5), []byte{0x01, 0x01, 0x00}, octet([]byte{0x05, 0x00})))}
		chainQuote("56_leaf_explicit_noncritical", l, I(), leafKey)
		// Serial number negative / zero-length
		l = L()
		l.serial = 0xff
		chainQuote("57_leaf_negative_serial", l, I(), leafKey)
		// Leaf with keyUsage certSign only and BC absent (not CA)
		l = L()
		l.extFields = [][]byte{exts(ext(oid(oidKU...), true, kuCertSign), ext(oid(oidSGX...), false, sgxValue))}
		chainQuote("58_leaf_ku_certsign_only", l, I(), leafKey)
		// Leaf SGX extension critical
		l = L()
		l.extFields = [][]byte{exts(ext(oid(oidKU...), true, kuDigSig), ext(oid(oidSGX...), true, sgxValue))}
		chainQuote("59_leaf_sgx_ext_critical", l, I(), leafKey)
		// Long-form DER length non-minimal in leaf (0x81 0x05 for short)
		// Intermediate with leaf sig over SHA-256 but inter key is leaf key (self-issued leaf)
		l = L()
		l.issuer, l.signerKey = leafName, leafKey
		write("60_chain_leaf_leaf", buildQuote(qopts{chain: pemOf(build(l), build(I()), rootDER), pckKey: leafKey}))
		// Processor CA name
		i = I()
		i.subject = name("Intel SGX PCK Processor CA")
		l = L()
		l.issuer = i.subject
		chainQuote("61_processor_ca_good", l, i, leafKey)
		// Leaf issued directly by root, chain [leaf, root]
		l = L()
		l.issuer, l.signerKey = rootName, rootKey
		write("62_chain_leaf_root", buildQuote(qopts{chain: pemOf(build(l), rootDER), pckKey: leafKey}))
		// Chain of 4
		write("63_chain_four", buildQuote(qopts{chain: pemOf(build(L()), build(I()), rootDER, rootDER), pckKey: leafKey}))
		// No embedded root
		write("64_chain_no_root", buildQuote(qopts{chain: pemOf(build(L()), build(I())), pckKey: leafKey}))
	}

	// PEM tricks on an otherwise good chain.
	{
		// Vector 84 edits the base64 character before the padding, so the
		// leaf's DER length must not be a multiple of 3 (signature lengths vary).
		leafDER, interDER := build(L()), build(I())
		for len(leafDER)%3 == 0 {
			leafDER = build(L())
		}
		good := pemOf(leafDER, interDER, rootDER)
		pw := func(name string, chain []byte) { write(name, buildQuote(qopts{chain: chain, pckKey: leafKey})) }
		pw("70_pem_good_control", good)
		// No base64 padding.
		var nopad []byte
		for _, d := range [][]byte{leafDER, interDER, rootDER} {
			b := strings.TrimRight(base64.StdEncoding.EncodeToString(d), "=")
			nopad = append(nopad, []byte("-----BEGIN CERTIFICATE-----\n"+b+"\n-----END CERTIFICATE-----\n")...)
		}
		pw("71_pem_no_padding", nopad)
		// Malformed first block followed by valid blocks.
		pw("72_pem_malformed_first_block", append([]byte("-----BEGIN CERTIFICATE-----junk\n"), good...))
		// Vertical tab / form feed inside base64.
		vt := bytes.Replace(good, []byte("\n"), []byte("\n\x0b"), 3)
		pw("73_pem_vertical_tab", vt)
		// 0xA0 (latin1 NBSP) inside base64 body.
		pw("74_pem_nbsp", bytes.Replace(good, []byte("\n"), []byte("\n\xa0"), 2))
		// Junk on END line.
		pw("75_pem_end_line_junk", bytes.Replace(good, []byte("-----END CERTIFICATE-----"), []byte("-----END CERTIFICATE-----junk"), 1))
		// Trailing whitespace on BEGIN line.
		pw("76_pem_begin_trailing_space", bytes.Replace(good, []byte("-----BEGIN CERTIFICATE-----\n"), []byte("-----BEGIN CERTIFICATE-----  \n"), -1))
		// Base64 on BEGIN line.
		pw("77_pem_base64_on_begin_line", bytes.Replace(good, []byte("-----BEGIN CERTIFICATE-----\n"), []byte("-----BEGIN CERTIFICATE-----"), 1))
		// Mismatched END type.
		pw("78_pem_end_type_mismatch", bytes.Replace(good, []byte("-----END CERTIFICATE-----"), []byte("-----END X509 CRL-----"), 1))
		// Header-ish line in body.
		pw("79_pem_header", bytes.Replace(good, []byte("-----BEGIN CERTIFICATE-----\n"), []byte("-----BEGIN CERTIFICATE-----\nFoo: bar\n\n"), 1))
		// NUL inside, not trailing.
		pw("80_pem_inner_nul", bytes.Replace(good, []byte("-----END CERTIFICATE-----\n-----BEGIN"), []byte("-----END CERTIFICATE-----\n\x00-----BEGIN"), 1))
		// Trailing NULs only.
		pw("81_pem_trailing_nuls", append(append([]byte{}, good...), 0, 0, 0))
		// Leading whitespace incl. \f
		pw("82_pem_leading_formfeed", append([]byte("\x0c"), good...))
		// Raw DER instead of PEM.
		pw("83_raw_der_chain", cat(leafDER, interDER, rootDER))
		// Non-canonical trailing base64 bits on last char of leaf (flip low bits on char before '=')
		{
			b := base64.StdEncoding.EncodeToString(leafDER)
			idx := strings.IndexByte(b, '=')
			alpha := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
			c := strings.IndexByte(alpha, b[idx-1])
			b = b[:idx-1] + string(alpha[c|1]) + b[idx:]
			chain := append([]byte("-----BEGIN CERTIFICATE-----\n"+b+"\n-----END CERTIFICATE-----\n"), pemOf(interDER, rootDER)...)
			pw("84_pem_noncanonical_b64_bits", chain)
		}
		// CRLF line endings.
		pw("85_pem_crlf", bytes.ReplaceAll(good, []byte("\n"), []byte("\r\n")))
		// Missing final newline after last END.
		pw("86_pem_no_final_newline", bytes.TrimRight(good, "\n"))
		// Lowercase BEGIN.
		pw("87_pem_two_blocks_same_line", bytes.Replace(good, []byte("-----END CERTIFICATE-----\n-----BEGIN"), []byte("-----END CERTIFICATE----------BEGIN"), 1))
	}

	// JS TypeError paths (non-DCAPError throws).
	{
		l := L()
		l.subject = seq(set(seq(oid(oidCN...))))
		chainQuote("90_leaf_cn_atv_missing_value", l, I(), leafKey)
		l = L()
		l.spki = seq()
		chainQuote("91_leaf_spki_empty_seq", l, I(), leafKey)
		l = L()
		l.validity = seq()
		chainQuote("92_leaf_validity_empty", l, I(), leafKey)
		l = L()
		l.extFields = [][]byte{tlv(0xa3, []byte{})}
		chainQuote("93_leaf_ext_wrapper_empty", l, I(), leafKey)
	}
	// Go/JS parity: names compare as raw bytes (a UTF-8 BOM is not stripped),
	// and GeneralizedTime uses the proleptic Gregorian calendar (year 0 is a leap year).
	{
		l := L()
		l.subject = name("\ufeffIntel SGX PCK Certificate")
		chainQuote("94_leaf_cn_utf8_bom", l, I(), leafKey)
		bomCA := name("\ufeffIntel SGX PCK Platform CA")
		i := I()
		i.subject = bomCA
		l = L()
		l.issuer = bomCA
		chainQuote("95_inter_cn_utf8_bom", l, i, leafKey)
		l = L()
		l.validity = seq(gen("00000229000000Z"), utc("450101000000Z"))
		chainQuote("96_leaf_gentime_year0_feb29", l, I(), leafKey)
	}
}
