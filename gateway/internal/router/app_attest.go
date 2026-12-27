package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-relayblind/appattest"
)

// SPEC-006-R046: guest chat for the Malibu iPhone app. A signed-out app
// proves with Apple App Attest that it is a genuine copy of the app asking
// the Secure Enclave of genuine Apple hardware, and gets a gated guest key
// with a small free daily quota on one sealed TEE model, paid by Malibu
// (features.app_attest_guest, off by default).

const (
	appAttestChallengeTTL = 5 * time.Minute
	// appAttestChallengeBytes: 16 random bytes, an 8-byte big-endian Unix
	// expiry, and 8 bytes of HMAC over the first 24.
	appAttestChallengeBytes = 32
	appAttestBodyMaxBytes   = 32 << 10
	appAttestClientPrefix   = "malibu-appattest-v1|"
	appAttestPurposeGuest   = "guest"
	appAttestPurposeLink    = "link"
	// appGuestConcurrencyClass marks a guest account (no identity, free lane
	// only).
	appGuestConcurrencyClass = "app_guest"
	// appAttestSubnetFactor: the per-/24 and per-/48 limits are this many
	// times the per-address limits.
	appAttestSubnetFactor = 5
	appAttestOverrideKey  = "app_attest_override"
	appAttestOverrideTTL  = 15 * time.Second
	// appAttestOverrideStale: how long a failed override read may keep
	// the last override before the block answers as off.
	appAttestOverrideStale = 2 * time.Minute
	appAttestSummaryDays   = 8
)

var appAttestB64 = base64.RawURLEncoding

// appAttestState is the server's in-memory App Attest state: rate limits,
// the cached operator override, the free lane's in-flight counts, and the
// pinned root (tests replace it with a fixture root).
type appAttestState struct {
	limits *requestRateLimiter
	root   *x509.Certificate

	mu         sync.Mutex
	override   appAttestOverride
	overrideAt time.Time
	inFlight   int
	perDevice  map[string]int
}

func newAppAttestState() *appAttestState {
	return &appAttestState{limits: newRequestRateLimiter(), perDevice: make(map[string]int)}
}

// appAttestOverride is the operator's runtime override (runtime_config row
// app_attest_override). It can only switch the whole block off or lower a
// shared limit; values are clamped to the deployed config when applied.
type appAttestOverride struct {
	Disabled               bool `json:"disabled"`
	PerDeviceDailyMessages *int `json:"per_device_daily_messages,omitempty"`
	GlobalDailyMessages    *int `json:"global_daily_messages,omitempty"`
	NewDeviceSharePercent  *int `json:"new_device_share_percent,omitempty"`
	GlobalDailyNewDevices  *int `json:"global_daily_new_devices,omitempty"`
	NewDevicesPerIPPerDay  *int `json:"new_devices_per_ip_per_day,omitempty"`
	FreeMaxOutputTokens    *int `json:"free_max_output_tokens,omitempty"`
	FreeMaxInFlight        *int `json:"free_max_in_flight,omitempty"`
}

func (o appAttestOverride) apply(c config.AppAttestGuestConfig) config.AppAttestGuestConfig {
	if o.Disabled {
		c.Enabled = false
	}
	lower := func(dst *int, v *int) {
		if v != nil && *v >= 0 && *v < *dst {
			*dst = *v
		}
	}
	lower(&c.PerDeviceDailyMessages, o.PerDeviceDailyMessages)
	lower(&c.GlobalDailyMessages, o.GlobalDailyMessages)
	lower(&c.NewDeviceSharePercent, o.NewDeviceSharePercent)
	lower(&c.GlobalDailyNewDevices, o.GlobalDailyNewDevices)
	lower(&c.NewDevicesPerIPPerDay, o.NewDevicesPerIPPerDay)
	// An output cap of 0 would burn every free message on a tee-router
	// refusal after the write; the lowest accepted cap is 1.
	if o.FreeMaxOutputTokens != nil && *o.FreeMaxOutputTokens >= 1 {
		lower(&c.FreeMaxOutputTokens, o.FreeMaxOutputTokens)
	}
	lower(&c.FreeMaxInFlight, o.FreeMaxInFlight)
	return c
}

// appAttestRuntimeStore reads and writes the override row.
type appAttestRuntimeStore interface {
	AppAttestOverride(ctx context.Context) (string, error)
	SetAppAttestOverride(ctx context.Context, value string, now time.Time) error
}

func (s *Server) appAttestStore() (storage.AppAttestStore, bool) {
	st, ok := s.store.(storage.AppAttestStore)
	return st, ok
}

// appAttestConfig is the deployed block with the operator override applied.
// No override row is cached like an empty override. A failed read keeps the
// last override for appAttestOverrideStale; past that the block answers as
// off (fail closed), so a colour whose reads keep failing cannot miss an
// operator's "disabled".
func (s *Server) appAttestConfig(ctx context.Context) config.AppAttestGuestConfig {
	base := s.cfg.Features.AppAttestGuest
	if !base.Enabled {
		return base
	}
	st := s.appAttest
	now := s.now()
	st.mu.Lock()
	fresh := !st.overrideAt.IsZero() && now.Sub(st.overrideAt) < appAttestOverrideTTL
	ov, at := st.override, st.overrideAt
	st.mu.Unlock()
	if fresh {
		return ov.apply(base)
	}
	rs, ok := s.store.(appAttestRuntimeStore)
	if !ok {
		return ov.apply(base)
	}
	raw, err := rs.AppAttestOverride(ctx)
	if errors.Is(err, storage.ErrNotFound) {
		raw, err = "", nil
	}
	var next appAttestOverride
	if err == nil && (raw == "" || json.Unmarshal([]byte(raw), &next) == nil) {
		st.mu.Lock()
		st.override, st.overrideAt = next, now
		st.mu.Unlock()
		return next.apply(base)
	}
	if err != nil {
		slog.Warn("app attest override read failed", "error", err)
	} else {
		slog.Warn("app attest override row is not valid JSON")
	}
	if at.IsZero() || now.Sub(at) >= appAttestOverrideStale {
		base.Enabled = false
		return base
	}
	return ov.apply(base)
}

// appAttestDeviceAllowed reports whether a device's App ID is still on the
// deployed list and its environment still allowed, so removing an App ID or
// turning allow_development off ends the free lane for keys made before.
func appAttestDeviceAllowed(cfg config.AppAttestGuestConfig, dev storage.AppAttestDevice) bool {
	if dev.Development && !cfg.AllowDevelopment {
		return false
	}
	for _, id := range cfg.AppIDList() {
		if id == dev.AppID {
			return true
		}
	}
	return false
}

func (s *Server) appAttestSubkey(label string) []byte {
	mac := hmac.New(sha256.New, []byte(s.cfg.Auth.KeyHashSecret))
	mac.Write([]byte(label))
	return mac.Sum(nil)
}

// appAttestIPKey is the per-address new-device subject: an HMAC of the
// IPv4 address or IPv6 /64, never the address itself.
func (s *Server) appAttestIPKey(ip string) string {
	mac := hmac.New(sha256.New, s.appAttestSubkey("malibu-appattest-ip-v1"))
	mac.Write([]byte(signupIPKey(ip)))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func (s *Server) newAppAttestChallenge(now time.Time) ([]byte, time.Time, error) {
	out := make([]byte, appAttestChallengeBytes)
	if _, err := rand.Read(out[:16]); err != nil {
		return nil, time.Time{}, err
	}
	expires := now.Add(appAttestChallengeTTL).Truncate(time.Second)
	binary.BigEndian.PutUint64(out[16:24], uint64(expires.Unix()))
	mac := hmac.New(sha256.New, s.appAttestSubkey("malibu-appattest-challenge-v1"))
	mac.Write(out[:24])
	copy(out[24:], mac.Sum(nil)[:8])
	return out, expires, nil
}

// checkAppAttestChallenge verifies a challenge's HMAC and expiry; it does not
// mark it used.
func (s *Server) checkAppAttestChallenge(raw []byte, now time.Time) (time.Time, bool) {
	if len(raw) != appAttestChallengeBytes {
		return time.Time{}, false
	}
	mac := hmac.New(sha256.New, s.appAttestSubkey("malibu-appattest-challenge-v1"))
	mac.Write(raw[:24])
	if !hmac.Equal(mac.Sum(nil)[:8], raw[24:]) {
		return time.Time{}, false
	}
	secs := binary.BigEndian.Uint64(raw[16:24])
	if secs > uint64(now.Add(2*appAttestChallengeTTL).Unix()) {
		return time.Time{}, false
	}
	expires := time.Unix(int64(secs), 0).UTC()
	if !expires.After(now) {
		return time.Time{}, false
	}
	return expires, true
}

func appAttestClientDataHash(purpose string, challenge []byte) []byte {
	h := sha256.New()
	h.Write([]byte(appAttestClientPrefix + purpose + "|"))
	h.Write(challenge)
	return h.Sum(nil)
}

func (s *Server) appAttestRoot() (*x509.Certificate, error) {
	if s.appAttest.root != nil {
		return s.appAttest.root, nil
	}
	return appattest.AppleRoot()
}

// appAttestGate answers 503 appattest_disabled while the block is off and
// refuses other methods. It returns the effective config.
func (s *Server) appAttestGate(w http.ResponseWriter, r *http.Request, method string) (config.AppAttestGuestConfig, storage.AppAttestStore, bool) {
	setNoStoreHeaders(w.Header())
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return config.AppAttestGuestConfig{}, nil, false
	}
	cfg := s.appAttestConfig(r.Context())
	st, ok := s.appAttestStore()
	if !cfg.Enabled || !ok || s.cfg.Auth.KeyHashSecret == "" {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "appattest_disabled", "Guest chat is not available")
		return cfg, nil, false
	}
	return cfg, st, true
}

// appAttestRateLimited applies the per-address, per-subnet and gateway-wide
// per-minute limits of one route family ("ch" or "mint").
func (s *Server) appAttestRateLimited(w http.ResponseWriter, ip, family string, perIP, global int) bool {
	now := s.now()
	for _, c := range []struct {
		key   string
		limit int
	}{
		{family + "|ip|" + signupIPKey(ip), perIP},
		{family + "|net|" + signupSubnetKey(ip), perIP * appAttestSubnetFactor},
		{family + "|all", global},
	} {
		if d := s.appAttest.limits.allowPerMinute(c.key, c.limit, now); !d.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(max(d.RetryAfterSeconds, 1)))
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "appattest_rate_limited", "Too many guest chat requests; retry later")
			return true
		}
	}
	return false
}

// POST /v1/auth/appattest/challenge. Unauthenticated; writes nothing.
func (s *Server) handleAppAttestChallenge(w http.ResponseWriter, r *http.Request) {
	cfg, _, ok := s.appAttestGate(w, r, http.MethodPost)
	if !ok {
		return
	}
	if s.appAttestRateLimited(w, s.clientIP(r), "ch", cfg.ChallengePerIPPerMinute, cfg.ChallengeGlobalPerMinute) {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, appAttestBodyMaxBytes))
	challenge, expires, err := s.newAppAttestChallenge(s.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "appattest_failed", "Could not start guest chat")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge":  appAttestB64.EncodeToString(challenge),
		"expires_at": expires.UTC().Format(time.RFC3339),
	})
}

type appAttestProofRequest struct {
	KeyID       string `json:"key_id"`
	Challenge   string `json:"challenge"`
	Attestation string `json:"attestation"`
	Assertion   string `json:"assertion"`
}

// appAttestProof is a decoded, checked proof: a new device (attestation) or
// a known one with its next assertion counter.
type appAttestProof struct {
	device  storage.AppAttestDevice
	isNew   bool
	counter uint32
}

func writeAppAttestInvalid(w http.ResponseWriter) {
	writeError(w, http.StatusUnauthorized, "authentication_error", "appattest_invalid", "The app could not be verified")
}

func readAppAttestJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, appAttestBodyMaxBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			drainIfMaxBytesExceeded(w, r, err, appAttestBodyMaxBytes+1)
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a JSON object")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a JSON object")
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a single JSON object")
		return false
	}
	return true
}

// checkAppAttestProof runs the R054 checks in order: the challenge (HMAC and
// expiry, then marked used, so it is spent whether or not the rest passes),
// then the attestation or assertion, writing nothing else. It answers the
// refusal itself and returns false on any failure.
func (s *Server) checkAppAttestProof(w http.ResponseWriter, r *http.Request, cfg config.AppAttestGuestConfig, st storage.AppAttestStore, req appAttestProofRequest, purpose string) (appAttestProof, bool) {
	keyID, errK := appAttestB64.DecodeString(req.KeyID)
	challenge, errC := appAttestB64.DecodeString(req.Challenge)
	hasAtt, hasAssert := req.Attestation != "", req.Assertion != ""
	if errK != nil || errC != nil || len(keyID) != appattest.KeyIDBytes || hasAtt == hasAssert {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "key_id, challenge and exactly one of attestation or assertion are required")
		return appAttestProof{}, false
	}
	now := s.now().UTC()
	expires, ok := s.checkAppAttestChallenge(challenge, now)
	if ok {
		sum := sha256.Sum256(challenge)
		consumed, err := st.ConsumeAppAttestChallenge(r.Context(), sum[:], expires, now)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "appattest_failed", "Could not verify the app")
			return appAttestProof{}, false
		}
		ok = consumed
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "appattest_challenge_invalid", "The challenge is invalid, expired or used")
		return appAttestProof{}, false
	}
	cdh := appAttestClientDataHash(purpose, challenge)
	keyIDText := appAttestB64.EncodeToString(keyID)
	allowed := cfg.AppIDList()
	if hasAtt {
		object, err := appAttestB64.DecodeString(req.Attestation)
		if err != nil || len(object) == 0 || len(object) > appattest.MaxAttestationBytes {
			writeAppAttestInvalid(w)
			return appAttestProof{}, false
		}
		if _, err := st.LookupAppAttestDevice(r.Context(), keyIDText); err == nil {
			// Attestation only registers a new key id: a second one could
			// reset the counter, the block or the link.
			writeAppAttestInvalid(w)
			return appAttestProof{}, false
		} else if !errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, "server_error", "appattest_failed", "Could not verify the app")
			return appAttestProof{}, false
		}
		root, err := s.appAttestRoot()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "appattest_failed", "Could not verify the app")
			return appAttestProof{}, false
		}
		for _, appID := range allowed {
			key, err := appattest.VerifyIOSAttestation(appattest.AttestationInput{
				Attestation: object, KeyID: keyID, ClientDataHash: cdh, AppID: appID, Now: now, Root: root,
			}, cfg.AllowDevelopment)
			if err == nil {
				return appAttestProof{device: storage.AppAttestDevice{
					KeyID: keyIDText, PublicKey: key.PublicKey, AppID: appID, Development: key.Development,
				}, isNew: true}, true
			}
		}
		writeAppAttestInvalid(w)
		return appAttestProof{}, false
	}
	object, err := appAttestB64.DecodeString(req.Assertion)
	if err != nil || len(object) == 0 || len(object) > appattest.MaxAssertionBytes {
		writeAppAttestInvalid(w)
		return appAttestProof{}, false
	}
	dev, err := st.LookupAppAttestDevice(r.Context(), keyIDText)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "appattest_unknown_key", "This app key is not registered; make a new one")
		return appAttestProof{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "appattest_failed", "Could not verify the app")
		return appAttestProof{}, false
	}
	if dev.Blocked {
		writeError(w, http.StatusForbidden, "permission_error", "appattest_device_blocked", "Guest chat is not available on this device")
		return appAttestProof{}, false
	}
	listed := false
	for _, appID := range allowed {
		listed = listed || appID == dev.AppID
	}
	if !listed || (dev.Development && !cfg.AllowDevelopment) {
		writeAppAttestInvalid(w)
		return appAttestProof{}, false
	}
	counter, err := appattest.VerifyAssertion(appattest.AssertionInput{
		Assertion: object, PublicKey: dev.PublicKey, ClientDataHash: cdh, AppID: dev.AppID,
	})
	if err != nil || counter <= dev.Counter {
		writeAppAttestInvalid(w)
		return appAttestProof{}, false
	}
	return appAttestProof{device: dev, counter: counter}, true
}

func (s *Server) appAttestLimits(cfg config.AppAttestGuestConfig) storage.AppAttestLimits {
	return storage.AppAttestLimits{
		NewDevicesGlobal: cfg.GlobalDailyNewDevices,
		NewDevicesPerIP:  cfg.NewDevicesPerIPPerDay,
		MintsPerDevice:   cfg.MintsPerDevicePerDay,
	}
}

// writeAppAttestStoreError maps the mint and link store errors.
func writeAppAttestStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrAppAttestReplay):
		writeAppAttestInvalid(w)
	case errors.Is(err, storage.ErrAppAttestBlocked):
		writeError(w, http.StatusForbidden, "permission_error", "appattest_device_blocked", "Guest chat is not available on this device")
	case errors.Is(err, storage.ErrAppAttestLimit):
		w.Header().Set("Retry-After", "3600")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "appattest_rate_limited", "Too many guest chat requests; retry later")
	default:
		writeError(w, http.StatusInternalServerError, "server_error", "appattest_failed", "Could not start guest chat")
	}
}

// appFreeQuotaBody is the R059 quota object.
func (s *Server) appFreeQuotaBody(ctx context.Context, cfg config.AppAttestGuestConfig, st storage.AppAttestStore, deviceKeyID string, now time.Time) (map[string]any, error) {
	day := now.UTC().Format("2006-01-02")
	usage, err := st.AppFreeUsageFor(ctx, day, deviceKeyID)
	if err != nil {
		return nil, err
	}
	limit := cfg.PerDeviceDailyMessages
	remaining := max(limit-usage.DeviceUsed, 0)
	return map[string]any{
		"limit":            limit,
		"used":             min(usage.DeviceUsed, limit),
		"remaining":        remaining,
		"resets_at":        nextUTCMidnight(now).Format(time.RFC3339),
		"global_exhausted": usage.GlobalUsed >= cfg.GlobalDailyMessages,
	}, nil
}

func nextUTCMidnight(now time.Time) time.Time {
	y, m, d := now.UTC().Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
}

// POST /v1/auth/appattest/guest. Unauthenticated: the proof is the App
// Attest attestation (first mint) or assertion (later mints).
func (s *Server) handleAppAttestGuest(w http.ResponseWriter, r *http.Request) {
	cfg, st, ok := s.appAttestGate(w, r, http.MethodPost)
	if !ok {
		return
	}
	ip := s.clientIP(r)
	if s.appAttestRateLimited(w, ip, "mint", cfg.MintPerIPPerMinute, cfg.MintGlobalPerMinute) {
		return
	}
	var req appAttestProofRequest
	if !readAppAttestJSON(w, r, &req) {
		return
	}
	proof, ok := s.checkAppAttestProof(w, r, cfg, st, req, appAttestPurposeGuest)
	if !ok {
		return
	}
	fullKey, key, err := s.keyMgr.GenerateGated("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue API key")
		return
	}
	now := s.now().UTC()
	res, err := st.MintAppAttestGuest(r.Context(), storage.AppAttestMint{
		Device:  proof.device,
		New:     proof.isNew,
		Counter: proof.counter,
		IPKey:   s.appAttestIPKey(ip),
		Day:     now.Format("2006-01-02"),
		Limits:  s.appAttestLimits(cfg),
		Account: storage.Account{AccountID: mustID("acct"), QuotaClass: "prepaid", ConcurrencyClass: appGuestConcurrencyClass},
		Key:     key,
		Now:     now,
	})
	if err != nil {
		writeAppAttestStoreError(w, err)
		return
	}
	s.deviceAudit(r, storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), AccountID: res.GuestAccountID, Actor: res.GuestAccountID,
		Type:    "api_key_minted_via_app_attest",
		Payload: deviceAuditPayload(map[string]string{"key_id": key.KeyID, "key_prefix": key.KeyHashPrefix, "revoked_key_id": res.RevokedKeyID}),
	})
	quota, err := s.appFreeQuotaBody(r.Context(), cfg, st, proof.device.KeyID, now)
	if err != nil {
		quota = map[string]any{"limit": cfg.PerDeviceDailyMessages}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"api_key":    fullKey,
		"key_id":     key.KeyID,
		"key_prefix": key.KeyHashPrefix,
		"expires_at": now.Add(time.Duration(cfg.GuestKeyTTLMinutes) * time.Minute).Format(time.RFC3339),
		"quota":      quota,
	})
}

// POST /v1/auth/appattest/link, with the signed-in account key (gated, not
// a guest key) and a "link" proof.
func (s *Server) handleAppAttestLink(w http.ResponseWriter, r *http.Request) {
	cfg, st, ok := s.appAttestGate(w, r, http.MethodPost)
	if !ok {
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	if validation.ConcurrencyClass == appGuestConcurrencyClass {
		writeError(w, http.StatusForbidden, "permission_error", "app_guest_no_account", "Guest keys have no account")
		return
	}
	// The calling key itself must carry the gated marker; a gated header
	// alone (gatedRequest) is not enough.
	if !gatedRequest(r.Context()) || !auth.IsGatedKey(bearerTokenOf(r)) {
		writeError(w, http.StatusForbidden, "permission_error", "app_attest_link_gated_only", "Only keys made by the Malibu iPhone app can be linked")
		return
	}
	ip := s.clientIP(r)
	if s.appAttestRateLimited(w, ip, "mint", cfg.MintPerIPPerMinute, cfg.MintGlobalPerMinute) {
		return
	}
	var req appAttestProofRequest
	if !readAppAttestJSON(w, r, &req) {
		return
	}
	proof, ok := s.checkAppAttestProof(w, r, cfg, st, req, appAttestPurposeLink)
	if !ok {
		return
	}
	now := s.now().UTC()
	revoked, err := st.LinkAppAttestDevice(r.Context(), storage.AppAttestLink{
		Device:       proof.device,
		New:          proof.isNew,
		Counter:      proof.counter,
		AccountID:    validation.AccountID,
		AccountKeyID: validation.KeyID,
		IPKey:        s.appAttestIPKey(ip),
		Day:          now.Format("2006-01-02"),
		Limits:       s.appAttestLimits(cfg),
		Now:          now,
	})
	if err != nil {
		writeAppAttestStoreError(w, err)
		return
	}
	s.deviceAudit(r, storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), AccountID: validation.AccountID, Actor: validation.AccountID,
		Type:    "app_attest_device_linked",
		Payload: deviceAuditPayload(map[string]string{"key_id": validation.KeyID, "revoked_guest_key_id": revoked}),
	})
	quota, err := s.appFreeQuotaBody(r.Context(), cfg, st, proof.device.KeyID, now)
	if err != nil {
		quota = map[string]any{"limit": cfg.PerDeviceDailyMessages}
	}
	writeJSON(w, http.StatusOK, map[string]any{"linked": true, "quota": quota})
}

// GET /v1/app/free-quota, with a guest key or the account key of a current
// link.
func (s *Server) handleAppFreeQuota(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	cfg := s.appAttestConfig(r.Context())
	st, hasStore := s.appAttestStore()
	if !cfg.Enabled || !hasStore {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "app_free_unavailable", "Free messages are not available")
		return
	}
	dev, err := s.appFreeDeviceFor(r.Context(), cfg, st, validation)
	if errors.Is(err, errAppGuestKeyExpired) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "app_guest_key_expired", "This guest key has expired; the app will get a new one")
		return
	}
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found_error", "app_free_not_linked", "This key has no free messages")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "app_free_failed", "Could not read free messages")
		return
	}
	body, err := s.appFreeQuotaBody(r.Context(), cfg, st, dev.KeyID, s.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "app_free_failed", "Could not read free messages")
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// errAppGuestKeyExpired: a guest key past its TTL or superseded.
var errAppGuestKeyExpired = errors.New("app guest key expired")

// appFreeDeviceFor returns the device whose free messages a key uses: the
// guest account's device, or the device currently linked to this account
// key. storage.ErrNotFound when there is none, it is blocked, or its App ID
// or environment is no longer allowed; errAppGuestKeyExpired for a guest key
// that is not the device's current one or is older than its TTL.
func (s *Server) appFreeDeviceFor(ctx context.Context, cfg config.AppAttestGuestConfig, st storage.AppAttestStore, v storage.KeyValidation) (storage.AppAttestDevice, error) {
	var dev storage.AppAttestDevice
	var err error
	if v.ConcurrencyClass == appGuestConcurrencyClass {
		dev, err = st.AppGuestDeviceForAccount(ctx, v.AccountID)
		ttl := time.Duration(cfg.GuestKeyTTLMinutes) * time.Minute
		if err == nil && (dev.GuestKeyID != v.KeyID || dev.GuestMintedAt.IsZero() || !s.now().Before(dev.GuestMintedAt.Add(ttl))) {
			err = errAppGuestKeyExpired
		}
	} else {
		dev, err = st.AppLinkedDeviceForKey(ctx, v.KeyID)
		if err == nil && dev.LinkedAccountID != v.AccountID {
			err = storage.ErrNotFound
		}
	}
	if err == nil && (dev.Blocked || !appAttestDeviceAllowed(cfg, dev)) {
		err = storage.ErrNotFound
	}
	return dev, err
}

// GET /admin/app-attest/summary (read scope).
func (s *Server) handleAdminAppAttestSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.adminReadAuthorized(w, r) {
		return
	}
	setNoStoreHeaders(w.Header())
	st, ok := s.appAttestStore()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "app_free_unavailable", "Not available")
		return
	}
	days, err := st.AppFreeSummary(r.Context(), appAttestSummaryDays, s.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "app_free_failed", "Could not read the summary")
		return
	}
	cfg := s.appAttestConfig(r.Context())
	s.appAttest.mu.Lock()
	inFlight := s.appAttest.inFlight
	ov := s.appAttest.override
	s.appAttest.mu.Unlock()
	rows := make([]map[string]any, 0, len(days))
	for _, d := range days {
		rows = append(rows, map[string]any{
			"day": d.Day, "messages": d.Messages, "new_device_messages": d.NewDeviceMsgs, "new_devices": d.NewDevices,
			"give_backs": d.GiveBacks, "requests": d.Requests, "prompt_tokens": d.PromptTokens, "completion_tokens": d.CompletionTokens,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":                   cfg.Enabled,
		"per_device_daily_messages": cfg.PerDeviceDailyMessages,
		"global_daily_messages":     cfg.GlobalDailyMessages,
		"new_device_daily_messages": cfg.NewDeviceDailyMessages(),
		"global_daily_new_devices":  cfg.GlobalDailyNewDevices,
		"free_in_flight":            inFlight,
		"override":                  ov,
		"days":                      rows,
	})
}

// POST /admin/app-attest/block {key_id} (operator scope).
func (s *Server) handleAdminAppAttestBlock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.adminAuthorized(w, r, adminScopeOperator) {
		return
	}
	st, ok := s.appAttestStore()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "app_free_unavailable", "Not available")
		return
	}
	var req struct {
		KeyID string `json:"key_id"`
	}
	if !readAppAttestJSON(w, r, &req) {
		return
	}
	if raw, err := appAttestB64.DecodeString(strings.TrimSpace(req.KeyID)); err != nil || len(raw) != appattest.KeyIDBytes {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "key_id must be the base64url App Attest key id")
		return
	}
	if err := st.BlockAppAttestDevice(r.Context(), strings.TrimSpace(req.KeyID), s.now()); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found_error", "not_found", "No such device")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "app_free_failed", "Could not block the device")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"blocked": true})
}

// GET or POST /admin/app-attest/override (operator scope). POST replaces the
// override; values can only lower the deployed limits.
func (s *Server) handleAdminAppAttestOverride(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.adminAuthorized(w, r, adminScopeOperator) {
		return
	}
	setNoStoreHeaders(w.Header())
	rs, ok := s.store.(appAttestRuntimeStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "app_free_unavailable", "Not available")
		return
	}
	if r.Method == http.MethodGet {
		raw, err := rs.AppAttestOverride(r.Context())
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, "server_error", "app_free_failed", "Could not read the override")
			return
		}
		var ov appAttestOverride
		_ = json.Unmarshal([]byte(raw), &ov)
		writeJSON(w, http.StatusOK, map[string]any{"override": ov})
		return
	}
	var ov appAttestOverride
	if !readAppAttestJSON(w, r, &ov) {
		return
	}
	for _, v := range []*int{ov.PerDeviceDailyMessages, ov.GlobalDailyMessages, ov.NewDeviceSharePercent, ov.GlobalDailyNewDevices, ov.NewDevicesPerIPPerDay, ov.FreeMaxOutputTokens, ov.FreeMaxInFlight} {
		if v != nil && *v < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Override values must be >= 0")
			return
		}
	}
	raw, _ := json.Marshal(ov)
	if err := rs.SetAppAttestOverride(r.Context(), string(raw), s.now()); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "app_free_failed", "Could not store the override")
		return
	}
	s.appAttest.mu.Lock()
	s.appAttest.override, s.appAttest.overrideAt = ov, s.now()
	s.appAttest.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"override": ov, "effective_enabled": ov.apply(s.cfg.Features.AppAttestGuest).Enabled})
}

// signInKeyMinter returns the key minter for a native sign-in route: the
// iPhone app's client name always gets a gated key (SPEC-006-R043/R046),
// any other value an ordinary key.
func (s *Server) signInKeyMinter(clientName string) func(string) (string, storage.APIKey, error) {
	if strings.EqualFold(strings.TrimSpace(clientName), gatedkey.DeviceClientName) {
		return s.keyMgr.GenerateGated
	}
	return s.keyMgr.Generate
}
