package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ParseEd25519PrivateKey parses an Ed25519 signing key encoded as PKCS#8 PEM
// ("PRIVATE KEY"), 64-byte/32-byte hex (with optional 0x prefix), or base64.
func ParseEd25519PrivateKey(raw string) (ed25519.PrivateKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty Ed25519 private key")
	}
	if strings.Contains(trimmed, "-----BEGIN ") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM block for Ed25519 private key")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS#8 Ed25519 private key: %w", err)
		}
		key, ok := parsed.(ed25519.PrivateKey)
		if !ok || len(key) != ed25519.PrivateKeySize {
			return nil, errors.New("PEM key is not an Ed25519 private key")
		}
		return append(ed25519.PrivateKey(nil), key...), nil
	}

	hexCandidate := strings.TrimPrefix(trimmed, "0x")
	if decoded, err := hex.DecodeString(hexCandidate); err == nil {
		return keyFromDecodedBytes(decoded)
	}

	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if decoded, err := enc.DecodeString(trimmed); err == nil {
			return keyFromDecodedBytes(decoded)
		}
	}
	return nil, errors.New("unsupported Ed25519 private key encoding (want PKCS#8 PEM, hex, or base64)")
}

func keyFromDecodedBytes(decoded []byte) (ed25519.PrivateKey, error) {
	switch len(decoded) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(decoded), nil
	case ed25519.PrivateKeySize:
		derived := ed25519.NewKeyFromSeed(decoded[:ed25519.SeedSize])
		key := append(ed25519.PrivateKey(nil), decoded...)
		if subtle := string(derived.Public().(ed25519.PublicKey)); subtle != string(key[ed25519.SeedSize:]) {
			return nil, errors.New("Ed25519 private key seed/public mismatch")
		}
		return key, nil
	default:
		return nil, fmt.Errorf("unexpected Ed25519 key length %d bytes (want %d or %d)", len(decoded), ed25519.SeedSize, ed25519.PrivateKeySize)
	}
}

// MarshalEd25519PrivateKeyPEM encodes an Ed25519 private key as PKCS#8 PEM.
func MarshalEd25519PrivateKeyPEM(key ed25519.PrivateKey) ([]byte, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid Ed25519 private key size %d", len(key))
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal PKCS#8 Ed25519 private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// LoadOrGenerateEd25519Key resolves an Ed25519 private key from inlineValue
// first, then filePath (creating an atomic 0600 PKCS#8 PEM file when missing),
// or generates an ephemeral in-memory key if both inputs are empty.
func LoadOrGenerateEd25519Key(inlineValue, filePath string) (ed25519.PrivateKey, bool, error) {
	if strings.TrimSpace(inlineValue) != "" {
		key, err := ParseEd25519PrivateKey(inlineValue)
		return key, false, err
	}
	path := strings.TrimSpace(filePath)
	if path != "" {
		raw, err := os.ReadFile(path)
		if err == nil {
			key, err := ParseEd25519PrivateKey(string(raw))
			if err != nil {
				return nil, false, fmt.Errorf("load %s: %w", path, err)
			}
			return key, false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("read %s: %w", path, err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, false, fmt.Errorf("create directory for %s: %w", path, err)
		}
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, false, fmt.Errorf("generate Ed25519 key: %w", err)
		}
		pemBytes, err := MarshalEd25519PrivateKeyPEM(key)
		if err != nil {
			return nil, false, err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil, false, fmt.Errorf("read %s after race: %w", path, readErr)
			}
			key, parseErr := ParseEd25519PrivateKey(string(raw))
			return key, false, parseErr
		}
		if err != nil {
			return nil, false, fmt.Errorf("create %s: %w", path, err)
		}
		_, writeErr := f.Write(pemBytes)
		closeErr := f.Close()
		if writeErr != nil {
			_ = os.Remove(path)
			return nil, false, fmt.Errorf("write %s: %w", path, writeErr)
		}
		if closeErr != nil {
			_ = os.Remove(path)
			return nil, false, fmt.Errorf("close %s: %w", path, closeErr)
		}
		return key, true, nil
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, false, fmt.Errorf("generate ephemeral Ed25519 key: %w", err)
	}
	return key, true, nil
}
