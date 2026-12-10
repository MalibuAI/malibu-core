package tee

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"math/big"
	"strings"
	"time"
)

// Strict Intel PCK certificate profile and PEM framing.
//
// The Go and JavaScript verifiers (src/tdx-dcap.mjs in MalibuAI/malibu)
// implement this one grammar with the same structure instead of relying on
// general-purpose X.509 libraries, so that they accept exactly the same
// certificates. The profile is the shape Intel uses for the SGX Root CA, the
// PCK Platform/Processor CAs, and PCK certificates:
//
//	Certificate   ::= SEQUENCE { tbs, sigAlg, BIT STRING (0 unused) ECDSA-Sig-Value }
//	sigAlg        ::= exactly SEQUENCE { OID ecdsa-with-SHA256 } (no parameters)
//	TBS           ::= SEQUENCE { [0] INTEGER 2, serial, sigAlg (same bytes),
//	                             issuer, validity, subject, spki, [3] extensions }
//	serial        ::= positive, minimally encoded INTEGER of at most 20 octets
//	Name          ::= SEQUENCE OF SET OF SEQUENCE { OID, PrintableString | UTF8String }
//	Time          ::= UTCTime YYMMDDHHMMSSZ | GeneralizedTime YYYYMMDDHHMMSSZ
//	spki          ::= exactly id-ecPublicKey / prime256v1 with an uncompressed point
//	Extension     ::= SEQUENCE { OID, [BOOLEAN TRUE], OCTET STRING }
//
// Only basicConstraints and keyUsage may be critical; extension OIDs must be
// unique; every element must be minimally DER-encoded and fully consumed.

const (
	tagBoolean     = 0x01
	tagInteger     = 0x02
	tagBitString   = 0x03
	tagOctetString = 0x04
	tagOID         = 0x06
	tagUTF8String  = 0x0c
	tagPrintable   = 0x13
	tagUTCTime     = 0x17
	tagGenTime     = 0x18
	tagSequence    = 0x30
	tagSet         = 0x31
	tagCtx0        = 0xa0
	tagCtx3        = 0xa3
	oidCommonName  = "2.5.4.3"
	oidBasicCons   = "2.5.29.19"
	oidKeyUsage    = "2.5.29.15"
	oidSGXExt      = "1.2.840.113741.1.13.1"
	maxSerialBytes = 20
)

var (
	derECDSAWithSHA256 = []byte{0x30, 0x0a, 0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x04, 0x03, 0x02}
	derP256SPKIPrefix  = []byte{0x30, 0x59, 0x30, 0x13, 0x06, 0x07, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x02, 0x01, 0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07, 0x03, 0x42, 0x00, 0x04}
	derVersion3        = []byte{0xa0, 0x03, 0x02, 0x01, 0x02}
)

type pckCert struct {
	raw          []byte
	tbs          []byte
	sig          []byte // raw r || s, 64 bytes
	issuer       []byte
	subject      []byte
	subjectCN    string
	pub          *ecdsa.PublicKey
	notBefore    time.Time
	notAfter     time.Time
	isCA         bool
	hasKeyUsage  bool
	keyCertSign  bool
	digitalSig   bool
	hasSGXExt    bool
	serialBigInt *big.Int
}

type derElem struct {
	tag   byte
	raw   []byte
	value []byte
}

func certErr(msg string) error { return dcapErr(DCAPErrChain, "%s", msg) }

// derNext reads one minimally encoded DER element from b.
func derNext(b []byte) (derElem, []byte, error) {
	if len(b) < 2 {
		return derElem{}, nil, certErr("DER truncated")
	}
	tag := b[0]
	if tag&0x1f == 0x1f {
		return derElem{}, nil, certErr("DER high tag numbers unsupported")
	}
	n := int(b[1])
	hdr := 2
	if n&0x80 != 0 {
		k := n & 0x7f
		if k == 0 || k > 3 || len(b) < 2+k {
			return derElem{}, nil, certErr("DER length unsupported")
		}
		if b[2] == 0 {
			return derElem{}, nil, certErr("DER length is not minimal")
		}
		n = 0
		for i := 0; i < k; i++ {
			n = n<<8 | int(b[2+i])
		}
		if n < 0x80 {
			return derElem{}, nil, certErr("DER length is not minimal")
		}
		hdr += k
	}
	if len(b)-hdr < n {
		return derElem{}, nil, certErr("DER element overruns buffer")
	}
	return derElem{tag: tag, raw: b[:hdr+n], value: b[hdr : hdr+n]}, b[hdr+n:], nil
}

func derExpect(b []byte, tag byte) (derElem, []byte, error) {
	e, rest, err := derNext(b)
	if err != nil {
		return e, rest, err
	}
	if e.tag != tag {
		return e, rest, certErr("unexpected DER tag")
	}
	return e, rest, nil
}

// derChildren splits a constructed element's value into its children.
func derChildren(v []byte) ([]derElem, error) {
	var out []derElem
	for len(v) > 0 {
		e, rest, err := derNext(v)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		v = rest
	}
	return out, nil
}

// derOID decodes a minimally encoded OBJECT IDENTIFIER value to dotted form.
func derOID(e derElem) (string, error) {
	v := e.value
	if e.tag != tagOID || len(v) == 0 || v[len(v)-1]&0x80 != 0 {
		return "", certErr("malformed OID")
	}
	var parts []uint64
	var cur uint64
	start := true
	for _, c := range v {
		if start && c == 0x80 {
			return "", certErr("OID is not minimally encoded")
		}
		if cur > 1<<56 {
			return "", certErr("OID component too large")
		}
		cur = cur<<7 | uint64(c&0x7f)
		start = false
		if c&0x80 == 0 {
			parts = append(parts, cur)
			cur = 0
			start = true
		}
	}
	first := parts[0]
	var a, b uint64
	switch {
	case first < 40:
		a, b = 0, first
	case first < 80:
		a, b = 1, first-40
	default:
		a, b = 2, first-80
	}
	var sb strings.Builder
	sb.WriteString(uitoa(a) + "." + uitoa(b))
	for _, p := range parts[1:] {
		sb.WriteString("." + uitoa(p))
	}
	return sb.String(), nil
}

func uitoa(v uint64) string { return new(big.Int).SetUint64(v).String() }

// derPositiveInt returns the magnitude of a positive, minimally encoded INTEGER.
func derPositiveInt(e derElem, maxLen int) ([]byte, error) {
	v := e.value
	if e.tag != tagInteger || len(v) == 0 {
		return nil, certErr("malformed INTEGER")
	}
	if v[0]&0x80 != 0 {
		return nil, certErr("negative INTEGER")
	}
	if len(v) > 1 && v[0] == 0 && v[1]&0x80 == 0 {
		return nil, certErr("INTEGER is not minimally encoded")
	}
	if v[0] == 0 {
		v = v[1:]
	}
	if len(v) == 0 || len(v) > maxLen || (len(v) == 1 && v[0] == 0) {
		return nil, certErr("INTEGER out of range")
	}
	return v, nil
}

func digits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

func derTime(e derElem) (time.Time, error) {
	s := string(e.value)
	var year int
	switch {
	case e.tag == tagUTCTime && len(s) == 13 && s[12] == 'Z' && digits(s[:12]):
		year = atoi(s[0:2])
		if year >= 50 {
			year += 1900
		} else {
			year += 2000
		}
		s = s[2:]
	case e.tag == tagGenTime && len(s) == 15 && s[14] == 'Z' && digits(s[:14]):
		year = atoi(s[0:4])
		s = s[4:]
	default:
		return time.Time{}, certErr("unsupported certificate time encoding")
	}
	mon, day, hh, mm, ss := atoi(s[0:2]), atoi(s[2:4]), atoi(s[4:6]), atoi(s[6:8]), atoi(s[8:10])
	if mon < 1 || mon > 12 || day < 1 || day > 31 || hh > 23 || mm > 59 || ss > 59 {
		return time.Time{}, certErr("certificate time out of range")
	}
	t := time.Date(year, time.Month(mon), day, hh, mm, ss, 0, time.UTC)
	if t.Day() != day {
		return time.Time{}, certErr("certificate time out of range")
	}
	return t, nil
}

// derName validates a Name and returns its single CN (empty if none).
func derName(e derElem) (string, error) {
	if e.tag != tagSequence {
		return "", certErr("malformed Name")
	}
	rdns, err := derChildren(e.value)
	if err != nil {
		return "", err
	}
	cn, cnCount := "", 0
	for _, rdn := range rdns {
		if rdn.tag != tagSet {
			return "", certErr("malformed Name")
		}
		atvs, err := derChildren(rdn.value)
		if err != nil {
			return "", err
		}
		if len(atvs) == 0 {
			return "", certErr("malformed Name")
		}
		for _, atv := range atvs {
			if atv.tag != tagSequence {
				return "", certErr("malformed Name")
			}
			kv, err := derChildren(atv.value)
			if err != nil {
				return "", err
			}
			if len(kv) != 2 || (kv[1].tag != tagPrintable && kv[1].tag != tagUTF8String) {
				return "", certErr("unsupported Name attribute")
			}
			oid, err := derOID(kv[0])
			if err != nil {
				return "", err
			}
			if oid == oidCommonName {
				cn = string(kv[1].value)
				cnCount++
			}
		}
	}
	if cnCount > 1 {
		return "", certErr("Name has more than one common name")
	}
	return cn, nil
}

// derBitString returns the bits of a BIT STRING with no unused-bit garbage.
func derBitString(e derElem) (unused int, data []byte, err error) {
	if e.tag != tagBitString || len(e.value) == 0 || e.value[0] > 7 {
		return 0, nil, certErr("malformed BIT STRING")
	}
	unused, data = int(e.value[0]), e.value[1:]
	if unused > 0 && (len(data) == 0 || data[len(data)-1]&(1<<unused-1) != 0) {
		return 0, nil, certErr("malformed BIT STRING")
	}
	return unused, data, nil
}

func parsePCKCert(der []byte) (*pckCert, error) {
	cert, rest, err := derExpect(der, tagSequence)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, certErr("certificate has trailing data")
	}
	top, err := derChildren(cert.value)
	if err != nil {
		return nil, err
	}
	if len(top) != 3 || top[0].tag != tagSequence || !bytes.Equal(top[1].raw, derECDSAWithSHA256) {
		return nil, certErr("certificate is not an ECDSA-SHA256 X.509 certificate")
	}
	unused, sigDER, err := derBitString(top[2])
	if err != nil || unused != 0 {
		return nil, certErr("malformed certificate signature")
	}
	c := &pckCert{raw: der, tbs: top[0].raw}
	if c.sig, err = ecdsaSigToRaw(sigDER); err != nil {
		return nil, err
	}

	f, err := derChildren(top[0].value)
	if err != nil {
		return nil, err
	}
	if len(f) != 8 || !bytes.Equal(f[0].raw, derVersion3) {
		return nil, certErr("certificate is not a v3 certificate in the Intel profile")
	}
	serial, err := derPositiveInt(f[1], maxSerialBytes)
	if err != nil {
		return nil, err
	}
	c.serialBigInt = new(big.Int).SetBytes(serial)
	if !bytes.Equal(f[2].raw, derECDSAWithSHA256) {
		return nil, certErr("certificate signature algorithm mismatch")
	}
	if _, err := derName(f[3]); err != nil {
		return nil, err
	}
	c.issuer = f[3].raw
	if f[4].tag != tagSequence {
		return nil, certErr("malformed validity")
	}
	validity, err := derChildren(f[4].value)
	if err != nil {
		return nil, err
	}
	if len(validity) != 2 {
		return nil, certErr("malformed validity")
	}
	if c.notBefore, err = derTime(validity[0]); err != nil {
		return nil, err
	}
	if c.notAfter, err = derTime(validity[1]); err != nil {
		return nil, err
	}
	if c.subjectCN, err = derName(f[5]); err != nil {
		return nil, err
	}
	c.subject = f[5].raw
	if len(f[6].raw) != len(derP256SPKIPrefix)+64 || !bytes.HasPrefix(f[6].raw, derP256SPKIPrefix) {
		return nil, certErr("certificate public key is not an uncompressed ECDSA P-256 key")
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), f[6].raw[len(derP256SPKIPrefix)-1:])
	if err != nil {
		return nil, certErr("certificate public key is not a valid P-256 point")
	}
	c.pub = pub
	if f[7].tag != tagCtx3 {
		return nil, certErr("certificate extensions missing")
	}
	if err := c.parseExtensions(f[7].value); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *pckCert) parseExtensions(wrapper []byte) error {
	seq, rest, err := derExpect(wrapper, tagSequence)
	if err != nil || len(rest) != 0 {
		return certErr("malformed extensions")
	}
	exts, err := derChildren(seq.value)
	if err != nil {
		return err
	}
	if len(exts) == 0 {
		return certErr("malformed extensions")
	}
	seen := map[string]bool{}
	for _, ext := range exts {
		if ext.tag != tagSequence {
			return certErr("malformed extension")
		}
		parts, err := derChildren(ext.value)
		if err != nil {
			return err
		}
		critical := false
		var value derElem
		switch {
		case len(parts) == 2 && parts[1].tag == tagOctetString:
			value = parts[1]
		case len(parts) == 3 && parts[1].tag == tagBoolean && bytes.Equal(parts[1].value, []byte{0xff}) && parts[2].tag == tagOctetString:
			critical, value = true, parts[2]
		default:
			return certErr("malformed extension")
		}
		oid, err := derOID(parts[0])
		if err != nil {
			return err
		}
		if seen[oid] {
			return certErr("certificate has a duplicate extension")
		}
		seen[oid] = true
		if critical && oid != oidBasicCons && oid != oidKeyUsage {
			return certErr("PCK chain certificate has an unknown critical extension")
		}
		switch oid {
		case oidBasicCons:
			bc, rest, err := derExpect(value.value, tagSequence)
			if err != nil || len(rest) != 0 {
				return certErr("malformed basicConstraints")
			}
			items, err := derChildren(bc.value)
			if err != nil {
				return err
			}
			i := 0
			if i < len(items) && items[i].tag == tagBoolean {
				if !bytes.Equal(items[i].value, []byte{0xff}) {
					return certErr("malformed basicConstraints")
				}
				c.isCA = true
				i++
			}
			if i < len(items) {
				if _, err := derPositiveIntOrZero(items[i]); err != nil {
					return err
				}
				i++
			}
			if i != len(items) {
				return certErr("malformed basicConstraints")
			}
		case oidKeyUsage:
			ku, rest, err := derNext(value.value)
			if err != nil || len(rest) != 0 {
				return certErr("malformed keyUsage")
			}
			_, bits, err := derBitString(ku)
			if err != nil || len(bits) == 0 {
				return certErr("malformed keyUsage")
			}
			c.hasKeyUsage = true
			c.digitalSig = bits[0]&0x80 != 0
			c.keyCertSign = bits[0]&0x04 != 0
		case oidSGXExt:
			c.hasSGXExt = true
		}
	}
	return nil
}

// derPositiveIntOrZero validates a minimally encoded non-negative INTEGER (e.g. pathLen).
func derPositiveIntOrZero(e derElem) (int, error) {
	if e.tag == tagInteger && len(e.value) == 1 && e.value[0] == 0 {
		return 0, nil
	}
	v, err := derPositiveInt(e, 4)
	if err != nil {
		return 0, err
	}
	return int(new(big.Int).SetBytes(v).Int64()), nil
}

// ecdsaSigToRaw converts a DER ECDSA-Sig-Value to raw r || s.
func ecdsaSigToRaw(der []byte) ([]byte, error) {
	seq, rest, err := derExpect(der, tagSequence)
	if err != nil || len(rest) != 0 {
		return nil, certErr("malformed ECDSA signature")
	}
	ints, err := derChildren(seq.value)
	if err != nil || len(ints) != 2 {
		return nil, certErr("malformed ECDSA signature")
	}
	out := make([]byte, 64)
	for i, e := range ints {
		v, err := derPositiveInt(e, 32)
		if err != nil {
			return nil, certErr("malformed ECDSA signature")
		}
		copy(out[i*32+32-len(v):], v)
	}
	return out, nil
}

func (c *pckCert) signedBy(issuer *pckCert) bool {
	return bytes.Equal(c.issuer, issuer.subject) && verifyRawECDSA(issuer.pub, c.tbs, c.sig)
}

func (c *pckCert) checkValidity(now time.Time, label string) error {
	if now.Before(c.notBefore) || now.After(c.notAfter) {
		return dcapErr(DCAPErrChain, "%s certificate is outside its validity window", label)
	}
	return nil
}

func (c *pckCert) fingerprint() [32]byte { return sha256.Sum256(c.raw) }

const (
	pemBegin = "-----BEGIN CERTIFICATE-----"
	pemEnd   = "-----END CERTIFICATE-----"
)

// parsePEMChain decodes PEM CERTIFICATE blocks strictly: lines end in LF or
// CRLF, blank lines may separate blocks, BEGIN/END lines are exact, body lines
// hold only base64 characters, and the base64 is canonical and padded. Trailing
// NUL bytes (quote buffer padding) are ignored.
func parsePEMChain(chainPEM []byte) ([][]byte, error) {
	text := strings.TrimRight(string(chainPEM), "\x00")
	lines := strings.Split(text, "\n")
	var certs [][]byte
	var body strings.Builder
	inBlock := false
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case !inBlock && line == "":
		case !inBlock && line == pemBegin:
			inBlock = true
			body.Reset()
		case inBlock && line == pemEnd:
			der, err := strictBase64(body.String())
			if err != nil {
				return nil, err
			}
			certs = append(certs, der)
			inBlock = false
		case inBlock && line != "" && isBase64Line(line):
			body.WriteString(line)
		default:
			return nil, dcapErr(DCAPErrChain, "PCK certificate chain contains malformed or non-certificate PEM data")
		}
	}
	if inBlock {
		return nil, dcapErr(DCAPErrChain, "PCK certificate chain has an unterminated PEM block")
	}
	return certs, nil
}

func isBase64Line(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return false
		}
	}
	return true
}

func strictBase64(s string) ([]byte, error) {
	der, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(der) == 0 || base64.StdEncoding.EncodeToString(der) != s {
		return nil, dcapErr(DCAPErrChain, "PCK certificate chain contains non-canonical base64")
	}
	return der, nil
}
