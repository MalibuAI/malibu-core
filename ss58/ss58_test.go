package ss58

import (
	"crypto/sha512"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/gtank/merlin"
	"github.com/gtank/ristretto255"
)

func TestEncodeDecodeSS58RoundTrip(t *testing.T) {
	// Well-known Substrate //Alice dev pubkey & SS58 (prefix 42).
	const aliceAddr = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
	const aliceHex = "d43593c715fdd31c61141abd04a99fd6822c8558854ccde39a5684e7a56da27d"

	prefix, pub, err := DecodeSS58(aliceAddr)
	if err != nil {
		t.Fatalf("DecodeSS58(alice): %v", err)
	}
	if prefix != 42 {
		t.Fatalf("alice prefix=%d want 42", prefix)
	}
	if gotHex := CanonicalPubkeyHex(pub); gotHex != aliceHex {
		t.Fatalf("alice pubkey hex=%q want %q", gotHex, aliceHex)
	}
	reencoded, err := EncodeSS58(42, pub)
	if err != nil {
		t.Fatalf("EncodeSS58(alice): %v", err)
	}
	if reencoded != aliceAddr {
		t.Fatalf("reencoded=%q want %q", reencoded, aliceAddr)
	}

	for _, p := range []uint16{0, 2, 42, 63, 64, 137, 2500, 16383} {
		var testPub [32]byte
		for i := range testPub {
			testPub[i] = byte(p) + byte(i*7)
		}
		addr, err := EncodeSS58(p, testPub)
		if err != nil {
			t.Fatalf("EncodeSS58(%d): %v", p, err)
		}
		gotP, gotPub, err := DecodeSS58(addr)
		if err != nil {
			t.Fatalf("DecodeSS58(%d): %v", p, err)
		}
		if gotP != p || gotPub != testPub {
			t.Fatalf("prefix %d roundtrip mismatch: got (%d, %x)", p, gotP, gotPub)
		}
	}
}

func TestDecodeSS58Errors(t *testing.T) {
	if _, _, err := DecodeSS58(""); err == nil {
		t.Fatal("expected error for empty address")
	}
	if _, _, err := DecodeSS58("0OIl"); err == nil {
		t.Fatal("expected error for non-base58 chars")
	}
	if _, _, err := DecodeSS58("5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQZ"); err == nil {
		t.Fatal("expected checksum error")
	}
	if _, err := EncodeSS58(16384, [32]byte{}); err == nil {
		t.Fatal("expected out-of-range prefix error")
	}
}

func TestTruncateSS58(t *testing.T) {
	const aliceAddr = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
	if got := TruncateSS58(" " + aliceAddr + " "); got != "5Grwva...GKutQY" {
		t.Fatalf("TruncateSS58=%q want %q", got, "5Grwva...GKutQY")
	}
	if got := TruncateSS58("short123"); got != "short123" {
		t.Fatalf("TruncateSS58(short)=%q", got)
	}
}

// signSR25519Test signs msg using the Schnorrkel SigningContext("substrate")
// protocol so test vectors exercise the full Ristretto255 + Merlin verification path.
func signSR25519Test(t *testing.T, seed string, msg []byte) ([32]byte, []byte) {
	t.Helper()
	hSk := sha512.Sum512([]byte("sk:" + seed))
	hR := sha512.Sum512(append([]byte("nonce:"+seed), msg...))

	var sk, r ristretto255.Scalar
	sk.FromUniformBytes(hSk[:])
	r.FromUniformBytes(hR[:])

	var pkElem, rElem ristretto255.Element
	pkElem.ScalarBaseMult(&sk)
	rElem.ScalarBaseMult(&r)

	var pkBytes, rBytes [32]byte
	pkElem.Encode(pkBytes[:0])
	rElem.Encode(rBytes[:0])

	tr := merlin.NewTranscript("SigningContext")
	tr.AppendMessage([]byte(""), []byte("substrate"))
	tr.AppendMessage([]byte("sign-bytes"), msg)
	tr.AppendMessage([]byte("proto-name"), []byte("Schnorr-sig"))
	tr.AppendMessage([]byte("sign:pk"), pkBytes[:])
	tr.AppendMessage([]byte("sign:R"), rBytes[:])
	challengeBytes := tr.ExtractBytes([]byte("sign:c"), 64)

	var k, ks, s ristretto255.Scalar
	k.FromUniformBytes(challengeBytes)
	ks.Multiply(&k, &sk)
	s.Add(&r, &ks)

	sig := make([]byte, 64)
	copy(sig[:32], rBytes[:])
	s.Encode(sig[32:32])
	sig[63] |= 0x80
	return pkBytes, sig
}

func TestVerifySR25519SignAndVerifyVectors(t *testing.T) {
	msg := []byte("flop_miner_claim_v1\nminer=5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY\nnonce=abc123")
	pub, sig := signSR25519Test(t, "test-miner-1", msg)

	if err := VerifySR25519(pub, msg, sig); err != nil {
		t.Fatalf("VerifySR25519 exact msg failed: %v", err)
	}

	// Polkadot-js raw sign wraps payload in <Bytes>...</Bytes>.
	wrapped := append(append([]byte("<Bytes>"), msg...), []byte("</Bytes>")...)
	pubW, sigW := signSR25519Test(t, "test-miner-2", wrapped)
	if err := VerifySR25519(pubW, msg, sigW); err != nil {
		t.Fatalf("VerifySR25519 polkadot-js <Bytes> wrapped failed: %v", err)
	}

	// Tampered message must fail.
	if err := VerifySR25519(pub, append(msg, '!'), sig); err == nil {
		t.Fatal("expected error for tampered message")
	}

	// Missing marker bit must fail.
	noMarker := append([]byte(nil), sig...)
	noMarker[63] &= 0x7f
	if err := VerifySR25519(pub, msg, noMarker); err == nil {
		t.Fatal("expected error when Schnorrkel marker bit is cleared")
	}

	// Wrong length must fail.
	if err := VerifySR25519(pub, msg, sig[:63]); err == nil {
		t.Fatal("expected error for 63-byte signature")
	}

	// Non-canonical scalar s >= L must fail.
	nonCanon := append([]byte(nil), sig...)
	for i := 32; i < 64; i++ {
		nonCanon[i] = 0xff
	}
	if err := VerifySR25519(pub, msg, nonCanon); err == nil {
		t.Fatal("expected error for non-canonical scalar")
	}

	// Identity public key must fail even with s=0, R=0 (trivial forgery guard).
	var zeroPub [32]byte
	var zeroSig [64]byte
	zeroSig[63] = 0x80
	if err := VerifySR25519(zeroPub, msg, zeroSig[:]); err == nil {
		t.Fatal("expected error for identity public key")
	}

	// Non-canonical R point encoding must fail.
	badR := append([]byte(nil), sig...)
	badRHex, _ := hex.DecodeString(strings.Repeat("ff", 32))
	copy(badR[:32], badRHex)
	if err := VerifySR25519(pub, msg, badR); err == nil {
		t.Fatal("expected error for invalid R point")
	}
}
