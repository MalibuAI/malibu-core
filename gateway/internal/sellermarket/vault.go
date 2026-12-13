package sellermarket

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

const (
	// EnvVaultKEK is the base64- or hex-encoded 32-byte external Key Encryption Key.
	// It is loaded from the environment or an external KMS and NEVER persisted in the DB.
	EnvVaultKEK = "MALIBU_SELLER_VAULT_KEK"

	envelopeVersion = 1
)

var (
	ErrVaultKEKMissing = errors.New("seller vault KEK not configured")
	ErrVaultKEKInvalid = errors.New("seller vault KEK must decode to 32 bytes")
	ErrVaultDecrypt    = errors.New("seller vault decryption failed")
	ErrEmptyAPIKey     = errors.New("api_key is required")
)

// EnvelopeCiphertext holds a per-key AES-256-GCM encrypted secret and its
// KEK-wrapped 32-byte Data Encryption Key (DEK).
type EnvelopeCiphertext struct {
	Version    int    `json:"v"`
	WrappedDEK string `json:"wdek"`
	DEKNonce   string `json:"dnonce"`
	Ciphertext string `json:"ct"`
	DataNonce  string `json:"nonce"`
}

// Vault provides AES-256-GCM envelope encryption and keyed HMAC credential
// fingerprinting for seller API keys.
type Vault struct {
	kek            []byte
	fingerprintKey []byte
}

// NewVault creates a Vault from a 32-byte external KEK.
// A separate fingerprint subkey is derived via HMAC domain separation so the
// raw KEK is never reused across encryption and fingerprinting.
func NewVault(kek []byte) (*Vault, error) {
	if len(kek) != 32 {
		return nil, ErrVaultKEKInvalid
	}
	kekCopy := make([]byte, 32)
	copy(kekCopy, kek)

	mac := hmac.New(sha256.New, kekCopy)
	_, _ = mac.Write([]byte("malibu.sellermarket.key_fingerprint.v1"))
	fpKey := mac.Sum(nil)

	return &Vault{
		kek:            kekCopy,
		fingerprintKey: fpKey,
	}, nil
}

// NewVaultFromEnv loads the 32-byte KEK from MALIBU_SELLER_VAULT_KEK
// (accepting standard base64, raw base64, or 64-char hex).
func NewVaultFromEnv() (*Vault, error) {
	return NewVaultFromEnvName(EnvVaultKEK)
}

// NewVaultFromEnvName loads the 32-byte KEK from the named environment variable
// (defaulting to MALIBU_SELLER_VAULT_KEK when envName is empty).
func NewVaultFromEnvName(envName string) (*Vault, error) {
	name := strings.TrimSpace(envName)
	if name == "" {
		name = EnvVaultKEK
	}
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil, ErrVaultKEKMissing
	}
	kek, err := decodeKEK(raw)
	if err != nil {
		return nil, err
	}
	return NewVault(kek)
}

// NewTestVault generates an in-memory 32-byte KEK exclusively for unit tests.
// Production callers MUST use NewVaultFromEnvName / NewVault so a missing KEK fails closed.
func NewTestVault(t testing.TB) *Vault {
	t.Helper()
	kek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, kek); err != nil {
		t.Fatalf("generate test KEK: %v", err)
	}
	v, err := NewVault(kek)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	return v
}

func decodeKEK(raw string) ([]byte, error) {
	if len(raw) == 64 {
		if b, err := hex.DecodeString(raw); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(raw); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, ErrVaultKEKInvalid
}

// OfferAAD builds the canonical authenticated additional data binding an encrypted
// seller key strictly to its owning account, offer ID, provider, and normalized base URL.
func OfferAAD(sellerAccountID, offerID, providerID, baseURL string) string {
	return fmt.Sprintf("v1|%s|%s|%s|%s",
		strings.TrimSpace(sellerAccountID),
		strings.TrimSpace(offerID),
		strings.TrimSpace(providerID),
		strings.TrimRight(strings.TrimSpace(baseURL), "/"),
	)
}

// Encrypt seals plaintextKey under a fresh random 32-byte DEK (AES-256-GCM) and
// wraps that DEK with the external KEK (AES-256-GCM), binding aad (via OfferAAD)
// to both the wrapped DEK and encrypted payload.
func (v *Vault) Encrypt(plaintextKey string, aad string) (string, error) {
	if v == nil || len(v.kek) != 32 {
		return "", ErrVaultKEKMissing
	}
	key := strings.TrimSpace(plaintextKey)
	if key == "" {
		return "", ErrEmptyAPIKey
	}

	dek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return "", fmt.Errorf("generate DEK: %w", err)
	}
	defer zeroBytes(dek)

	dataBlock, err := aes.NewCipher(dek)
	if err != nil {
		return "", err
	}
	dataGCM, err := cipher.NewGCM(dataBlock)
	if err != nil {
		return "", err
	}
	dataNonce := make([]byte, dataGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, dataNonce); err != nil {
		return "", fmt.Errorf("generate data nonce: %w", err)
	}
	ct := dataGCM.Seal(nil, dataNonce, []byte(key), []byte(aad))

	kekBlock, err := aes.NewCipher(v.kek)
	if err != nil {
		return "", err
	}
	kekGCM, err := cipher.NewGCM(kekBlock)
	if err != nil {
		return "", err
	}
	dekNonce := make([]byte, kekGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, dekNonce); err != nil {
		return "", fmt.Errorf("generate DEK nonce: %w", err)
	}
	wrappedDEK := kekGCM.Seal(nil, dekNonce, dek, []byte("malibu.sellermarket.dek.v1|"+aad))

	env := EnvelopeCiphertext{
		Version:    envelopeVersion,
		WrappedDEK: base64.StdEncoding.EncodeToString(wrappedDEK),
		DEKNonce:   base64.StdEncoding.EncodeToString(dekNonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ct),
		DataNonce:  base64.StdEncoding.EncodeToString(dataNonce),
	}
	blob, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return string(blob), nil
}

// Decrypt unwraps the per-key DEK with the KEK and decrypts the seller API key.
func (v *Vault) Decrypt(envelopeJSON string, aad string) (string, error) {
	if v == nil || len(v.kek) != 32 {
		return "", ErrVaultKEKMissing
	}
	var env EnvelopeCiphertext
	if err := json.Unmarshal([]byte(envelopeJSON), &env); err != nil {
		return "", ErrVaultDecrypt
	}
	if env.Version != envelopeVersion {
		return "", ErrVaultDecrypt
	}
	wrappedDEK, err := base64.StdEncoding.DecodeString(env.WrappedDEK)
	if err != nil {
		return "", ErrVaultDecrypt
	}
	dekNonce, err := base64.StdEncoding.DecodeString(env.DEKNonce)
	if err != nil {
		return "", ErrVaultDecrypt
	}
	ct, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return "", ErrVaultDecrypt
	}
	dataNonce, err := base64.StdEncoding.DecodeString(env.DataNonce)
	if err != nil {
		return "", ErrVaultDecrypt
	}

	kekBlock, err := aes.NewCipher(v.kek)
	if err != nil {
		return "", ErrVaultDecrypt
	}
	kekGCM, err := cipher.NewGCM(kekBlock)
	if err != nil {
		return "", ErrVaultDecrypt
	}
	if len(dekNonce) != kekGCM.NonceSize() {
		return "", ErrVaultDecrypt
	}
	dek, err := kekGCM.Open(nil, dekNonce, wrappedDEK, []byte("malibu.sellermarket.dek.v1|"+aad))
	if err != nil {
		return "", ErrVaultDecrypt
	}
	defer zeroBytes(dek)

	dataBlock, err := aes.NewCipher(dek)
	if err != nil {
		return "", ErrVaultDecrypt
	}
	dataGCM, err := cipher.NewGCM(dataBlock)
	if err != nil {
		return "", ErrVaultDecrypt
	}
	if len(dataNonce) != dataGCM.NonceSize() {
		return "", ErrVaultDecrypt
	}
	pt, err := dataGCM.Open(nil, dataNonce, ct, []byte(aad))
	if err != nil {
		return "", ErrVaultDecrypt
	}
	return string(pt), nil
}

// KeyFingerprint returns a deterministic keyed HMAC-SHA256 hex digest of the
// trimmed API key for global uniqueness enforcement on (key_fingerprint, base_url, model).
func (v *Vault) KeyFingerprint(plaintextKey string) string {
	if v == nil || len(v.fingerprintKey) == 0 {
		panic("sellermarket: KeyFingerprint called on uninitialized Vault")
	}
	mac := hmac.New(sha256.New, v.fingerprintKey)
	_, _ = mac.Write([]byte(strings.TrimSpace(plaintextKey)))
	return hex.EncodeToString(mac.Sum(nil))
}

// KeyLast4 returns only the trailing 4 characters of an API key (safe for UI/API).
// Keys of 4 characters or fewer return empty string so short inputs are never exposed verbatim.
func KeyLast4(plaintextKey string) string {
	k := strings.TrimSpace(plaintextKey)
	if len(k) <= 4 {
		return ""
	}
	return k[len(k)-4:]
}

// RedactKey scrubs any occurrence of plaintextKey (or its non-trivial prefix)
// from a string before logging or returning an error.
func RedactKey(msg string, plaintextKey string) string {
	k := strings.TrimSpace(plaintextKey)
	if k == "" || msg == "" {
		return msg
	}
	out := strings.ReplaceAll(msg, k, "[REDACTED_KEY]")
	if len(k) >= 12 {
		out = strings.ReplaceAll(out, k[:12], "[REDACTED_KEY]")
	}
	return out
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
