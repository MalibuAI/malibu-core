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
)

const (
	// EnvVaultKEK is the base64- or hex-encoded 32-byte external Key Encryption Key
	// (or comma-separated kid:key entries with the first entry as primary for rotation).
	// It is read only from the process environment (on TEE, an encrypted
	// secret the compose file passes through) and NEVER persisted in the DB.
	EnvVaultKEK = "MALIBU_SELLER_VAULT_KEK"

	// EnvVaultFingerprintKEK is the 32-byte HMAC fingerprint key; required at boot so fingerprints survive KEK rotations.
	EnvVaultFingerprintKEK = "MALIBU_SELLER_VAULT_FINGERPRINT_KEK"

	envelopeVersion = 1
	defaultKeyID    = "k1"
)

var (
	ErrVaultKEKMissing         = errors.New("seller vault KEK not configured")
	ErrVaultKEKInvalid         = errors.New("seller vault KEK must decode to 32 bytes")
	ErrVaultFingerprintMissing = errors.New("MALIBU_SELLER_VAULT_FINGERPRINT_KEK is required")
	ErrVaultDecrypt            = errors.New("seller vault decryption failed")
	ErrEmptyAPIKey             = errors.New("api_key is required")
)

// EnvelopeCiphertext holds a per-key AES-256-GCM encrypted secret and its
// KEK-wrapped 32-byte Data Encryption Key (DEK).
type EnvelopeCiphertext struct {
	Version    int    `json:"v"`
	KeyID      string `json:"kid,omitempty"`
	WrappedDEK string `json:"wdek"`
	DEKNonce   string `json:"dnonce"`
	Ciphertext string `json:"ct"`
	DataNonce  string `json:"nonce"`
}

// Vault provides AES-256-GCM envelope encryption (with kid keyring rotation) and
// keyed HMAC credential fingerprinting for seller API keys.
type Vault struct {
	primaryKID     string
	keys           map[string][]byte
	fingerprintKey []byte
}

// NewVault creates a single-key Vault from a 32-byte external KEK (kid "k1").
func NewVault(kek []byte) (*Vault, error) {
	return NewVaultKeyring(defaultKeyID, map[string][]byte{defaultKeyID: kek})
}

// NewVaultKeyring creates a Vault with a single key or explicit multi-key keyring
// when paired with NewVaultKeyringWithFingerprint; multi-key rotation without a
// dedicated fingerprint key fails closed so KeyFingerprint never shifts silently.
func NewVaultKeyring(primaryKID string, keys map[string][]byte) (*Vault, error) {
	return newVaultKeyringWithFP(primaryKID, keys, nil)
}

// NewVaultKeyringWithFingerprint creates a rotated Vault with an explicit, stable
// 32-byte fingerprint secret independent of the active primary encryption KEK.
func NewVaultKeyringWithFingerprint(primaryKID string, keys map[string][]byte, fingerprintKEK []byte) (*Vault, error) {
	if len(fingerprintKEK) != 32 {
		return nil, ErrVaultKEKInvalid
	}
	return newVaultKeyringWithFP(primaryKID, keys, fingerprintKEK)
}

func newVaultKeyringWithFP(primaryKID string, keys map[string][]byte, fpSourceKEK []byte) (*Vault, error) {
	primaryKID = strings.TrimSpace(primaryKID)
	if primaryKID == "" {
		return nil, ErrVaultKEKInvalid
	}
	primaryRaw, ok := keys[primaryKID]
	if !ok || len(primaryRaw) != 32 {
		return nil, ErrVaultKEKInvalid
	}
	copied := make(map[string][]byte, len(keys))
	for kid, raw := range keys {
		cleanKID := strings.TrimSpace(kid)
		if cleanKID == "" || len(raw) != 32 {
			return nil, ErrVaultKEKInvalid
		}
		buf := make([]byte, 32)
		copy(buf, raw)
		copied[cleanKID] = buf
	}
	var fpBase []byte
	if len(fpSourceKEK) > 0 {
		if len(fpSourceKEK) != 32 {
			return nil, ErrVaultKEKInvalid
		}
		fpBase = fpSourceKEK
	} else if len(copied) > 1 {
		return nil, ErrVaultFingerprintMissing
	} else {
		fpBase = copied[primaryKID]
	}
	mac := hmac.New(sha256.New, fpBase)
	_, _ = mac.Write([]byte("malibu.sellermarket.key_fingerprint.v1"))
	fpKey := mac.Sum(nil)

	return &Vault{
		primaryKID:     primaryKID,
		keys:           copied,
		fingerprintKey: fpKey,
	}, nil
}

// NewVaultFromEnv loads the KEK keyring from MALIBU_SELLER_VAULT_KEK
// and the required MALIBU_SELLER_VAULT_FINGERPRINT_KEK (plus optional MALIBU_SELLER_VAULT_KEK_PREVIOUS).
func NewVaultFromEnv() (*Vault, error) {
	return NewVaultFromEnvName(EnvVaultKEK)
}

// NewVaultFromEnvName loads KEK(s) from the named environment variable
// (accepting a single raw key as "k1" or comma-separated "kid:key" pairs, first = primary),
// optional `<envName>_PREVIOUS` entries (fails closed on duplicate kid), and
// requires `MALIBU_SELLER_VAULT_FINGERPRINT_KEK` so fingerprints never change across rotations.
func NewVaultFromEnvName(envName string) (*Vault, error) {
	name := strings.TrimSpace(envName)
	if name == "" {
		name = EnvVaultKEK
	}
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil, ErrVaultKEKMissing
	}
	primaryKID, keys, err := parseKEKEntries(raw)
	if err != nil {
		return nil, err
	}
	if prevRaw := strings.TrimSpace(os.Getenv(name + "_PREVIOUS")); prevRaw != "" {
		_, prevKeys, err := parseKEKEntries(prevRaw)
		if err != nil {
			return nil, err
		}
		for k, v := range prevKeys {
			if _, exists := keys[k]; exists {
				return nil, fmt.Errorf("%w: duplicate key id %q across primary and _PREVIOUS (prefix new primary as e.g. k2:<key>)", ErrVaultKEKInvalid, k)
			}
			keys[k] = v
		}
	}
	fpRaw := strings.TrimSpace(os.Getenv(EnvVaultFingerprintKEK))
	if fpRaw == "" {
		return nil, ErrVaultFingerprintMissing
	}
	fpSource, err := decodeKEK(fpRaw)
	if err != nil {
		return nil, err
	}
	return newVaultKeyringWithFP(primaryKID, keys, fpSource)
}

func parseKEKEntries(raw string) (string, map[string][]byte, error) {
	parts := strings.Split(raw, ",")
	keys := make(map[string][]byte, len(parts))
	var primaryKID string
	for idx, entry := range parts {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return "", nil, ErrVaultKEKInvalid
		}
		kid := defaultKeyID
		keyStr := entry
		if idx > 0 && !strings.Contains(entry, ":") {
			kid = fmt.Sprintf("k%d", idx+1)
		}
		if colon := strings.IndexByte(entry, ':'); colon > 0 {
			kid = strings.TrimSpace(entry[:colon])
			keyStr = strings.TrimSpace(entry[colon+1:])
		}
		if kid == "" {
			return "", nil, ErrVaultKEKInvalid
		}
		kek, err := decodeKEK(keyStr)
		if err != nil {
			return "", nil, err
		}
		if _, dup := keys[kid]; dup {
			return "", nil, ErrVaultKEKInvalid
		}
		keys[kid] = kek
		if idx == 0 {
			primaryKID = kid
		}
	}
	if primaryKID == "" {
		return "", nil, ErrVaultKEKMissing
	}
	return primaryKID, keys, nil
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

// OfferAAD builds the unambiguous length-prefixed authenticated additional data
// binding an encrypted seller key strictly to its owning account, offer ID, provider, and normalized base URL.
func OfferAAD(sellerAccountID, offerID, providerID, baseURL string) string {
	a := strings.TrimSpace(sellerAccountID)
	o := strings.TrimSpace(offerID)
	p := strings.TrimSpace(providerID)
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return fmt.Sprintf("v1|%d:%s|%d:%s|%d:%s|%d:%s",
		len(a), a, len(o), o, len(p), p, len(u), u,
	)
}

// Encrypt seals plaintextKey under a fresh random 32-byte DEK (AES-256-GCM) and
// wraps that DEK with the vault's primary KEK (AES-256-GCM), binding aad (via OfferAAD)
// to both the wrapped DEK and encrypted payload.
func (v *Vault) Encrypt(plaintextKey string, aad string) (string, error) {
	if v == nil || len(v.keys[v.primaryKID]) != 32 {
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

	kekBlock, err := aes.NewCipher(v.keys[v.primaryKID])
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
		KeyID:      v.primaryKID,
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

// Decrypt unwraps the per-key DEK with the KEK matching env.KeyID and decrypts the seller API key.
func (v *Vault) Decrypt(envelopeJSON string, aad string) (string, error) {
	if v == nil || len(v.keys) == 0 {
		return "", ErrVaultKEKMissing
	}
	var env EnvelopeCiphertext
	if err := json.Unmarshal([]byte(envelopeJSON), &env); err != nil {
		return "", ErrVaultDecrypt
	}
	if env.Version != envelopeVersion {
		return "", ErrVaultDecrypt
	}
	kid := strings.TrimSpace(env.KeyID)
	if kid == "" {
		kid = defaultKeyID
	}
	kek := v.keys[kid]
	if len(kek) != 32 && env.KeyID == "" {
		kek = v.keys[v.primaryKID]
	}
	if len(kek) != 32 {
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

	kekBlock, err := aes.NewCipher(kek)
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
