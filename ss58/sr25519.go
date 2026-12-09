package ss58

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/gtank/merlin"
	"github.com/gtank/ristretto255"
)

var (
	// ErrInvalidSignature indicates an invalid sr25519 signature or malformed key/signature encoding.
	ErrInvalidSignature = errors.New("invalid sr25519 signature")
)

// VerifySR25519 verifies a Substrate/Schnorrkel sr25519 signature offline against
// a 32-byte public key. It enforces len(sig)==64, the Schnorrkel marker bit
// (sig[63]&0x80)!=0, canonical Ristretto255 point decoding for PK and R, and
// canonical scalar decoding s < L, verifying under Merlin SigningContext("substrate")
// for either exact msg or polkadot-js "<Bytes>"+msg+"</Bytes>".
func VerifySR25519(pubkey [32]byte, msg, sig []byte) error {
	if len(sig) != 64 {
		return fmt.Errorf("%w: length %d != 64", ErrInvalidSignature, len(sig))
	}
	if sig[63]&0x80 == 0 {
		return fmt.Errorf("%w: missing schnorrkel marker bit", ErrInvalidSignature)
	}

	var pkElem ristretto255.Element
	if err := pkElem.Decode(pubkey[:]); err != nil {
		return fmt.Errorf("%w: invalid public key: %v", ErrInvalidSignature, err)
	}
	if pkElem.Equal(ristretto255.NewElement().Zero()) == 1 {
		return fmt.Errorf("%w: identity public key", ErrInvalidSignature)
	}

	var rElem ristretto255.Element
	if err := rElem.Decode(sig[:32]); err != nil {
		return fmt.Errorf("%w: invalid R point: %v", ErrInvalidSignature, err)
	}

	var sBytes [32]byte
	copy(sBytes[:], sig[32:64])
	sBytes[31] &= 0x7f
	var sScalar ristretto255.Scalar
	if err := sScalar.Decode(sBytes[:]); err != nil {
		return fmt.Errorf("%w: invalid scalar s: %v", ErrInvalidSignature, err)
	}

	if verifySR25519Transcript(pubkey, &pkElem, &rElem, sig[:32], &sScalar, msg) {
		return nil
	}
	if !bytes.HasPrefix(msg, []byte("<Bytes>")) {
		wrapped := make([]byte, 0, len("<Bytes>")+len(msg)+len("</Bytes>"))
		wrapped = append(wrapped, "<Bytes>"...)
		wrapped = append(wrapped, msg...)
		wrapped = append(wrapped, "</Bytes>"...)
		if verifySR25519Transcript(pubkey, &pkElem, &rElem, sig[:32], &sScalar, wrapped) {
			return nil
		}
	}
	return ErrInvalidSignature
}

func verifySR25519Transcript(
	pubkey [32]byte,
	pkElem *ristretto255.Element,
	rElem *ristretto255.Element,
	rCompressed []byte,
	sScalar *ristretto255.Scalar,
	msg []byte,
) bool {
	t := merlin.NewTranscript("SigningContext")
	t.AppendMessage([]byte(""), []byte("substrate"))
	t.AppendMessage([]byte("sign-bytes"), msg)
	t.AppendMessage([]byte("proto-name"), []byte("Schnorr-sig"))
	t.AppendMessage([]byte("sign:pk"), pubkey[:])
	t.AppendMessage([]byte("sign:R"), rCompressed)
	challengeBytes := t.ExtractBytes([]byte("sign:c"), 64)

	var kScalar ristretto255.Scalar
	kScalar.FromUniformBytes(challengeBytes)

	// Verify [s]G == R + [k]PK, i.e., [s]G - [k]PK == R.
	var sG, kPK, lhs ristretto255.Element
	sG.ScalarBaseMult(sScalar)
	kPK.ScalarMult(&kScalar, pkElem)
	lhs.Subtract(&sG, &kPK)
	return lhs.Equal(rElem) == 1
}
