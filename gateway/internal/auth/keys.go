package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

type KeyManager struct {
	prefix string
	mode   string
	secret []byte
}

func NewKeyManager(prefix, mode, secret string) KeyManager {
	return KeyManager{prefix: prefix, mode: mode, secret: []byte(secret)}
}

// Prefix returns the configured buyer API-key prefix (e.g. "mp_").
func (m KeyManager) Prefix() string { return m.prefix }

// GatedKeyPrefix starts every gated key: the fixed key prefix followed by
// GatedKeyMarker. A key that starts with it is always gated; nothing at
// run time (no database row, policy, env value or switch) can lift that.
// The marker is 9 characters so the stored 12-character key prefix
// (keyPrefix) holds all of it, and a query over stored prefixes can tell
// whether any existing key already carries it.
const (
	GatedKeyMarker                = "gatedkey1"
	gatedKeyBase                  = "mp_"
	GatedKeyPrefix                = gatedKeyBase + GatedKeyMarker
	ResellerChildKeyMarker        = "subkey1"
	ResellerChildKeyPrefix        = gatedKeyBase + ResellerChildKeyMarker
	ResellerProvisioningKeyMarker = "prov1"
	ResellerProvisioningKeyPrefix = gatedKeyBase + ResellerProvisioningKeyMarker
)

// maxKeyDraws bounds the re-draws of an ordinary key whose random part would
// start with a reserved key marker.
const maxKeyDraws = 8

// IsGatedKey reports whether token is a gated key by its prefix alone.
func IsGatedKey(token string) bool {
	return strings.HasPrefix(token, GatedKeyPrefix)
}

// IsResellerChildKey reports whether token is a reseller child key by its prefix alone.
func IsResellerChildKey(token string) bool {
	return strings.HasPrefix(token, ResellerChildKeyPrefix)
}

// IsResellerProvisioningKey reports whether token is a reseller provisioning key by its prefix alone.
func IsResellerProvisioningKey(token string) bool {
	return strings.HasPrefix(token, ResellerProvisioningKeyPrefix)
}

func isReservedKeyPrefix(token string) bool {
	return IsGatedKey(token) || IsResellerChildKey(token) || IsResellerProvisioningKey(token)
}

// Generate mints an ordinary key. A draw that would start with any reserved
// marker is discarded and drawn again, so no ordinary key can carry it.
func (m KeyManager) Generate(accountID string) (fullKey string, summary storage.APIKey, err error) {
	for draw := 0; ; draw++ {
		if draw == maxKeyDraws {
			return "", storage.APIKey{}, fmt.Errorf("auth: could not draw an ordinary key")
		}
		random, rerr := randomBytes(32)
		if rerr != nil {
			return "", storage.APIKey{}, rerr
		}
		fullKey = m.prefix + base64.RawURLEncoding.EncodeToString(random)
		clear(random)
		if !isReservedKeyPrefix(fullKey) {
			break
		}
	}
	return m.summarize(accountID, fullKey, storage.KeyKindStandard)
}

// GenerateGated mints a gated key: GatedKeyPrefix followed by 32 random
// bytes. Only device sign-in for the gated client name calls it.
func (m KeyManager) GenerateGated(accountID string) (fullKey string, summary storage.APIKey, err error) {
	if m.prefix != gatedKeyBase {
		return "", storage.APIKey{}, fmt.Errorf("auth: gated keys need the %s key prefix", gatedKeyBase)
	}
	random, err := randomBytes(32)
	if err != nil {
		return "", storage.APIKey{}, err
	}
	fullKey = GatedKeyPrefix + base64.RawURLEncoding.EncodeToString(random)
	clear(random)
	return m.summarize(accountID, fullKey, storage.KeyKindStandard)
}

// GenerateResellerChild mints an immutable reseller child key (mp_subkey1...).
func (m KeyManager) GenerateResellerChild(accountID string) (fullKey string, summary storage.APIKey, err error) {
	if m.prefix != gatedKeyBase {
		return "", storage.APIKey{}, fmt.Errorf("auth: reseller child keys need the %s key prefix", gatedKeyBase)
	}
	random, err := randomBytes(32)
	if err != nil {
		return "", storage.APIKey{}, err
	}
	fullKey = ResellerChildKeyPrefix + base64.RawURLEncoding.EncodeToString(random)
	clear(random)
	return m.summarize(accountID, fullKey, storage.KeyKindResellerChild)
}

// GenerateResellerProvisioning mints an immutable reseller provisioning key (mp_prov1...).
func (m KeyManager) GenerateResellerProvisioning(accountID string) (fullKey string, summary storage.APIKey, err error) {
	if m.prefix != gatedKeyBase {
		return "", storage.APIKey{}, fmt.Errorf("auth: reseller provisioning keys need the %s key prefix", gatedKeyBase)
	}
	random, err := randomBytes(32)
	if err != nil {
		return "", storage.APIKey{}, err
	}
	fullKey = ResellerProvisioningKeyPrefix + base64.RawURLEncoding.EncodeToString(random)
	clear(random)
	return m.summarize(accountID, fullKey, storage.KeyKindResellerProvisioning)
}

func (m KeyManager) summarize(accountID, fullKey, kind string) (string, storage.APIKey, error) {
	hash := m.Hash(fullKey)
	keyID, err := RandomID("key")
	if err != nil {
		return "", storage.APIKey{}, err
	}
	summary := storage.APIKey{
		KeyID: keyID, AccountID: accountID, KeyHash: hash, KeyHashPrefix: keyPrefix(fullKey),
		Status: "active", KeyKind: kind, CreatedAt: time.Now().UTC(),
	}
	return fullKey, summary, nil
}

func (m KeyManager) Validate(ctx context.Context, store storage.KeyValidator, fullKey string) (storage.KeyValidation, error) {
	if !strings.HasPrefix(fullKey, m.prefix) {
		return storage.KeyValidation{}, storage.ErrNotFound
	}
	return store.ValidateAPIKeyHash(ctx, m.Hash(fullKey))
}

func (m KeyManager) Hash(fullKey string) []byte {
	if m.mode == "hmac_sha256" {
		mac := hmac.New(sha256.New, m.secret)
		_, _ = mac.Write([]byte(fullKey))
		return mac.Sum(nil)
	}
	sum := sha256.Sum256([]byte(fullKey))
	return sum[:]
}

func RandomID(prefix string) (string, error) {
	b, err := randomBytes(16)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b)), nil
}

func StateToken() (string, error) {
	b, err := randomBytes(32)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func StateHash(state string) []byte {
	sum := sha256.Sum256([]byte(state))
	return sum[:]
}

// randRead is crypto/rand.Read; tests replace it to prove the re-draw.
var randRead = rand.Read

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := randRead(b); err != nil {
		return nil, err
	}
	return b, nil
}

func keyPrefix(fullKey string) string {
	if len(fullKey) <= 12 {
		return fullKey
	}
	return fullKey[:12]
}
