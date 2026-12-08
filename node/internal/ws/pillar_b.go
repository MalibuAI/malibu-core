package ws

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

const pillarBAEADA256GCM = "A256GCM"

var (
	pillarBTranscriptPrefix = []byte("macprovider/spec008/pillar-b/transcript/v1")
	pillarBAADPrefix        = []byte("macprovider/spec008/pillar-b/aad/v1\x00")
)

type pillarBKeyMaterial struct {
	AEADSuite    string
	KeyID        string
	C2PKey       []byte
	P2CKey       []byte
	C2PNonceBase []byte
	P2CNonceBase []byte
}

type aeadFrameAAD struct {
	Type       string `json:"type"`
	Direction  string `json:"direction"`
	RequestID  string `json:"request_id"`
	Stream     bool   `json:"stream"`
	ProviderID string `json:"provider_id"`
	AssignedID string `json:"assigned_id"`
	Seq        uint64 `json:"seq"`
}

func newX25519Keypair() (*ecdh.PrivateKey, []byte, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return priv, append([]byte(nil), priv.PublicKey().Bytes()...), nil
}

func parseX25519PublicKey(raw string) (*ecdh.PublicKey, []byte, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid X25519 public key encoding: %w", err)
	}
	if len(decoded) != 32 {
		return nil, nil, fmt.Errorf("X25519 public key must be 32 bytes")
	}
	pub, err := ecdh.X25519().NewPublicKey(decoded)
	if err != nil {
		return nil, nil, err
	}
	return pub, decoded, nil
}

func derivePillarBKeys(priv *ecdh.PrivateKey, peer *ecdh.PublicKey, providerID, assignedID, selectedAEAD string) (pillarBKeyMaterial, error) {
	shared, err := priv.ECDH(peer)
	if err != nil {
		return pillarBKeyMaterial{}, err
	}
	return derivePillarBKeysFromSharedSecret(shared, providerID, assignedID, priv.PublicKey().Bytes(), peer.Bytes(), selectedAEAD)
}

func derivePillarBKeysFromSharedSecret(shared []byte, providerID, assignedID string, providerPublic, coordinatorPublic []byte, selectedAEAD string) (pillarBKeyMaterial, error) {
	if selectedAEAD != pillarBAEADA256GCM {
		return pillarBKeyMaterial{}, fmt.Errorf("unsupported AEAD suite %q", selectedAEAD)
	}
	if len(shared) != 32 || len(providerPublic) != 32 || len(coordinatorPublic) != 32 {
		return pillarBKeyMaterial{}, fmt.Errorf("pillar B key derivation requires 32-byte shared/public keys")
	}
	transcriptHash := sha256.New()
	transcriptHash.Write(pillarBTranscriptPrefix)
	writeTranscriptField(transcriptHash, "provider_id", []byte(providerID))
	writeTranscriptField(transcriptHash, "assigned_id", []byte(assignedID))
	writeTranscriptField(transcriptHash, "provider_public", providerPublic)
	writeTranscriptField(transcriptHash, "coordinator_public", coordinatorPublic)
	writeTranscriptField(transcriptHash, "selected_aead", []byte(selectedAEAD))
	transcript := transcriptHash.Sum(nil)

	prk := hkdfExtract(transcript, shared)
	keyHash := sha256.Sum256(transcript)
	return pillarBKeyMaterial{
		AEADSuite:    selectedAEAD,
		KeyID:        base64.RawURLEncoding.EncodeToString(keyHash[:16]),
		C2PKey:       hkdfExpand(prk, []byte("macprovider/spec008/c2p/aead/v1"), 32),
		P2CKey:       hkdfExpand(prk, []byte("macprovider/spec008/p2c/aead/v1"), 32),
		C2PNonceBase: hkdfExpand(prk, []byte("macprovider/spec008/c2p/nonce/v1"), 4),
		P2CNonceBase: hkdfExpand(prk, []byte("macprovider/spec008/p2c/nonce/v1"), 4),
	}, nil
}

func sealPillarBFrame(key, nonceBase []byte, keyID string, seq uint64, aad aeadFrameAAD, plaintext []byte) (AEADEnvelopeBody, error) {
	if aad.Seq != seq {
		return AEADEnvelopeBody{}, fmt.Errorf("AAD seq does not match frame seq")
	}
	nonce, err := pillarBNonce(nonceBase, seq)
	if err != nil {
		return AEADEnvelopeBody{}, err
	}
	aadRaw, err := marshalAEADAAD(aad)
	if err != nil {
		return AEADEnvelopeBody{}, err
	}
	gcm, err := newA256GCM(key)
	if err != nil {
		return AEADEnvelopeBody{}, err
	}
	sealed := gcm.Seal(nil, nonce, plaintext, aadRaw)
	tagStart := len(sealed) - gcm.Overhead()
	return AEADEnvelopeBody{
		Alg:        pillarBAEADA256GCM,
		Seq:        seq,
		Nonce:      base64.RawURLEncoding.EncodeToString(nonce),
		AAD:        base64.RawURLEncoding.EncodeToString(aadRaw),
		Ciphertext: base64.RawURLEncoding.EncodeToString(sealed[:tagStart]),
		Tag:        base64.RawURLEncoding.EncodeToString(sealed[tagStart:]),
		KID:        keyID,
	}, nil
}

func openPillarBFrame(key, nonceBase []byte, keyID string, expectedSeq uint64, expectedAAD aeadFrameAAD, enc AEADEnvelopeBody) ([]byte, error) {
	if enc.Alg != pillarBAEADA256GCM {
		return nil, fmt.Errorf("pillar B unsupported AEAD algorithm %q", enc.Alg)
	}
	if enc.KID != keyID {
		return nil, fmt.Errorf("pillar B key id mismatch")
	}
	if enc.Seq != expectedSeq {
		return nil, fmt.Errorf("pillar B sequence mismatch: got %d want %d", enc.Seq, expectedSeq)
	}
	expectedNonce, err := pillarBNonce(nonceBase, expectedSeq)
	if err != nil {
		return nil, err
	}
	nonce, err := base64.RawURLEncoding.DecodeString(enc.Nonce)
	if err != nil {
		return nil, fmt.Errorf("invalid pillar B nonce: %w", err)
	}
	if !bytes.Equal(nonce, expectedNonce) {
		return nil, fmt.Errorf("pillar B nonce mismatch")
	}
	expectedAAD.Seq = expectedSeq
	expectedAADRaw, err := marshalAEADAAD(expectedAAD)
	if err != nil {
		return nil, err
	}
	decodedAAD, aadRaw, err := decodeAEADAAD(enc.AAD)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(aadRaw, expectedAADRaw) {
		if bytes.HasPrefix(aadRaw, pillarBAADPrefix) || decodedAAD != expectedAAD {
			return nil, fmt.Errorf("pillar B AAD mismatch")
		}
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(enc.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("invalid pillar B ciphertext: %w", err)
	}
	tag, err := base64.RawURLEncoding.DecodeString(enc.Tag)
	if err != nil {
		return nil, fmt.Errorf("invalid pillar B tag: %w", err)
	}
	gcm, err := newA256GCM(key)
	if err != nil {
		return nil, err
	}
	sealed := append(ciphertext, tag...)
	return gcm.Open(nil, nonce, sealed, aadRaw)
}

func marshalAEADAAD(aad aeadFrameAAD) ([]byte, error) {
	buf := bytes.NewBuffer(make([]byte, 0, len(pillarBAADPrefix)+len(aad.Type)+len(aad.Direction)+len(aad.RequestID)+len(aad.ProviderID)+len(aad.AssignedID)+29))
	buf.Write(pillarBAADPrefix)
	for _, s := range []string{aad.Type, aad.Direction, aad.RequestID} {
		if err := writeAADString(buf, s); err != nil {
			return nil, err
		}
	}
	if aad.Stream {
		buf.WriteByte(1)
	} else {
		buf.WriteByte(0)
	}
	for _, s := range []string{aad.ProviderID, aad.AssignedID} {
		if err := writeAADString(buf, s); err != nil {
			return nil, err
		}
	}
	var seq [8]byte
	binary.BigEndian.PutUint64(seq[:], aad.Seq)
	buf.Write(seq[:])
	return buf.Bytes(), nil
}

func decodeAEADAAD(encoded string) (aeadFrameAAD, []byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return aeadFrameAAD{}, nil, fmt.Errorf("invalid pillar B AAD: %w", err)
	}
	if bytes.HasPrefix(raw, pillarBAADPrefix) {
		aad, err := parseBinaryAEADAAD(raw)
		if err != nil {
			return aeadFrameAAD{}, nil, err
		}
		return aad, raw, nil
	}
	var aad aeadFrameAAD
	if err := json.Unmarshal(raw, &aad); err != nil {
		return aeadFrameAAD{}, nil, fmt.Errorf("invalid pillar B AAD JSON: %w", err)
	}
	return aad, raw, nil
}

func parseBinaryAEADAAD(raw []byte) (aeadFrameAAD, error) {
	reader := bytes.NewReader(raw[len(pillarBAADPrefix):])
	readString := func(name string) (string, error) {
		var length uint32
		if err := binary.Read(reader, binary.BigEndian, &length); err != nil {
			return "", fmt.Errorf("invalid pillar B AAD %s length: %w", name, err)
		}
		if uint64(length) > uint64(reader.Len()) {
			return "", fmt.Errorf("invalid pillar B AAD %s length", name)
		}
		value := make([]byte, length)
		if _, err := io.ReadFull(reader, value); err != nil {
			return "", fmt.Errorf("invalid pillar B AAD %s: %w", name, err)
		}
		return string(value), nil
	}
	var aad aeadFrameAAD
	var err error
	if aad.Type, err = readString("type"); err != nil {
		return aeadFrameAAD{}, err
	}
	if aad.Direction, err = readString("direction"); err != nil {
		return aeadFrameAAD{}, err
	}
	if aad.RequestID, err = readString("request_id"); err != nil {
		return aeadFrameAAD{}, err
	}
	streamFlag, err := reader.ReadByte()
	if err != nil {
		return aeadFrameAAD{}, fmt.Errorf("invalid pillar B AAD stream: %w", err)
	}
	switch streamFlag {
	case 0:
		aad.Stream = false
	case 1:
		aad.Stream = true
	default:
		return aeadFrameAAD{}, fmt.Errorf("invalid pillar B AAD stream flag")
	}
	if aad.ProviderID, err = readString("provider_id"); err != nil {
		return aeadFrameAAD{}, err
	}
	if aad.AssignedID, err = readString("assigned_id"); err != nil {
		return aeadFrameAAD{}, err
	}
	if reader.Len() < 8 {
		return aeadFrameAAD{}, fmt.Errorf("invalid pillar B AAD seq")
	}
	var seq [8]byte
	if _, err := io.ReadFull(reader, seq[:]); err != nil {
		return aeadFrameAAD{}, fmt.Errorf("invalid pillar B AAD seq: %w", err)
	}
	aad.Seq = binary.BigEndian.Uint64(seq[:])
	if reader.Len() != 0 {
		return aeadFrameAAD{}, fmt.Errorf("invalid pillar B AAD trailing data")
	}
	return aad, nil
}

func writeAADString(w io.Writer, value string) error {
	if len(value) > int(^uint32(0)) {
		return fmt.Errorf("pillar B AAD field too large")
	}
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(value)))
	if _, err := w.Write(length[:]); err != nil {
		return err
	}
	_, err := io.WriteString(w, value)
	return err
}

func newA256GCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("A256GCM key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func pillarBNonce(nonceBase []byte, seq uint64) ([]byte, error) {
	if len(nonceBase) != 4 {
		return nil, fmt.Errorf("pillar B nonce base must be 4 bytes")
	}
	nonce := make([]byte, 12)
	copy(nonce[:4], nonceBase)
	binary.BigEndian.PutUint64(nonce[4:], seq)
	return nonce, nil
}

func writeTranscriptField(w io.Writer, label string, value []byte) {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(label)))
	_, _ = w.Write(lenBuf[:])
	_, _ = w.Write([]byte(label))
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(value)))
	_, _ = w.Write(lenBuf[:])
	_, _ = w.Write(value)
}

func hkdfExtract(salt, ikm []byte) []byte {
	h := hmac.New(sha256.New, salt)
	h.Write(ikm)
	return h.Sum(nil)
}

func hkdfExpand(prk, info []byte, length int) []byte {
	hashLen := sha256.Size
	if length <= 0 || length > 255*hashLen {
		panic("invalid HKDF output length")
	}
	var out []byte
	var previous []byte
	counter := byte(1)
	for len(out) < length {
		h := hmac.New(sha256.New, prk)
		h.Write(previous)
		h.Write(info)
		h.Write([]byte{counter})
		previous = h.Sum(nil)
		out = append(out, previous...)
		counter++
	}
	return out[:length]
}
