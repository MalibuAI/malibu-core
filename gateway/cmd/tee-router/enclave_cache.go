package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"strings"
)

// Enclave-scoped ephemeral KV caching (malibu-core#40, SPEC-054-R009).
//
// enclaveCacheOff (the default) keeps strict-ZDR behaviour: every buyer cache
// field is stripped and local runtimes get cache_prompt=false.
//
// enclaveCacheVLLMSalt lets a loopback vLLM-compatible engine inside the CVM
// reuse KV prefix blocks, isolated per buyer scope: tee-router strips every
// buyer cache field (including any buyer cache_salt) and sets cache_salt to
// HMAC-SHA256(boot secret, version, EHBP key fingerprint, scope, model). The
// boot secret is random, lives only in RAM and is never logged or exported,
// so salts (and the engine's salted prefix blocks) cannot be reproduced after
// a restart, and rotating the EHBP key starts a new cache epoch. A request
// without a valid scope header gets a fresh random salt (no reuse). A
// non-loopback upstream never gets a salt: the KV cache would live outside
// the enclave, so strict stripping applies.
const (
	enclaveCacheOff      = "off"
	enclaveCacheVLLMSalt = "vllm-salt"

	headerCacheScope     = "X-Malibu-Cache-Scope"
	maxCacheScopeLen     = 128
	enclaveCacheSaltInfo = "malibu-enclave-cache-v1"
)

func parseEnclaveCacheMode(raw string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(raw)); mode {
	case "", enclaveCacheOff:
		return enclaveCacheOff, nil
	case enclaveCacheVLLMSalt:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid enclave-cache %q: must be off or vllm-salt", raw)
	}
}

func newEnclaveCacheSecret() ([32]byte, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return secret, err
	}
	return secret, nil
}

// validCacheScope accepts the gateway's opaque scope token: 1-128 characters
// of [A-Za-z0-9_-].
func validCacheScope(scope string) bool {
	if scope == "" || len(scope) > maxCacheScopeLen {
		return false
	}
	for i := 0; i < len(scope); i++ {
		c := scope[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func writeLenPrefixed(mac interface{ Write([]byte) (int, error) }, s string) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(s)))
	_, _ = mac.Write(n[:])
	_, _ = mac.Write([]byte(s))
}

// enclaveCacheSalt returns the cache_salt for one request, or "" when salting
// does not apply (mode off, or the active upstream is not a loopback engine
// inside the enclave).
func (tr *teeRouter) enclaveCacheSalt(r *http.Request, keyFingerprint, model string, loopbackUpstream bool) (string, error) {
	if tr.enclaveCache != enclaveCacheVLLMSalt || !loopbackUpstream {
		return "", nil
	}
	scope := strings.TrimSpace(r.Header.Get(headerCacheScope))
	if len(r.Header.Values(headerCacheScope)) != 1 || !validCacheScope(scope) || keyFingerprint == "" {
		var fresh [32]byte
		if _, err := rand.Read(fresh[:]); err != nil {
			return "", err
		}
		return base64.RawURLEncoding.EncodeToString(fresh[:]), nil
	}
	mac := hmac.New(sha256.New, tr.enclaveCacheSecret[:])
	writeLenPrefixed(mac, enclaveCacheSaltInfo)
	writeLenPrefixed(mac, keyFingerprint)
	writeLenPrefixed(mac, scope)
	writeLenPrefixed(mac, strings.ToLower(strings.TrimSpace(model)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}
