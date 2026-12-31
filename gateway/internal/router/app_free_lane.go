package router

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
)

// SPEC-006-R046 free lane: sealed chat on the guest model that Malibu pays
// for, 10 messages per App Attest device per UTC day under a global cap.
// It serves guest keys, and the linked account key of an unfunded account
// when the coordinator would refuse it for balance (an unfunded account
// never has less than a guest).

const (
	appFreeSettleTimeout  = 5 * time.Second
	appFreeSettleAttempts = 3
)

func isTransientAppFreeSettleErr(err error) bool {
	// Never retry after handoff already exhausted its full SettleWait, even if
	// the underlying wrapped error is context.DeadlineExceeded.
	if errors.Is(err, handoff.ErrNoPrimary) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

type ehbpErrorFunc func(w http.ResponseWriter, status int, errType, code, message string)

// appFreeLane is one reserved free message. settle ends it exactly once.
type appFreeLane struct {
	s        *Server
	st       storage.AppAttestStore
	cfg      config.AppAttestGuestConfig
	day      string
	token    string
	device   string
	newToday bool
	once     sync.Once
}

// settle ends the reservation (issue #675). wrote marks a request written
// to tee-router, which goes into the daily cost row with its tokens.
// counted marks a message that is used: an answer (appFreeAnswered), a
// refusal of the request itself (appFreeCountsRefusal), or an outcome the
// caller can bring about once the request was written (a disconnect, the
// free time limit). Every other outcome, a Malibu-side outage with no
// answer, gives the message back (SPEC-006 R046, SPEC-IOS-001 R053; capped
// per device per day).
func (l *appFreeLane) settle(wrote, counted bool, promptTok, compTok int64) {
	if l == nil {
		return
	}
	l.once.Do(func() {
		defer l.s.appFreeRelease(l.device)
		req := storage.AppFreeSettle{
			Day:              l.day,
			Token:            l.token,
			DeviceKeyID:      l.device,
			NewToday:         l.newToday,
			GiveBack:         !counted,
			MaxGiveBacks:     l.cfg.MaxGiveBacksPerDevice,
			Reached:          wrote || counted,
			PromptTokens:     max(promptTok, 0),
			CompletionTokens: max(compTok, 0),
		}
		var err error
		for attempt := 1; attempt <= appFreeSettleAttempts; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), appFreeSettleTimeout)
			err = l.st.SettleAppFreeMessage(ctx, req)
			cancel()
			if err == nil || !isTransientAppFreeSettleErr(err) || attempt == appFreeSettleAttempts {
				break
			}
			time.Sleep(time.Duration(attempt) * 250 * time.Millisecond)
		}
		if err != nil {
			slog.Warn("app free settle failed", "error", err)
		}
	})
}

func (s *Server) appFreeRelease(device string) {
	st := s.appAttest
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.inFlight > 0 {
		st.inFlight--
	}
	if n := st.perDevice[device]; n <= 1 {
		delete(st.perDevice, device)
	} else {
		st.perDevice[device] = n - 1
	}
}

// appGuestDevice checks a guest key before anything else on the sealed
// path: the block is on, the device is current and not blocked, the key is
// the device's current guest key and younger than the guest key TTL. It
// answers the refusal itself.
func (s *Server) appGuestDevice(w http.ResponseWriter, r *http.Request, writeError ehbpErrorFunc, v *storage.KeyValidation, model string) (storage.AppAttestDevice, config.AppAttestGuestConfig, storage.AppAttestStore, bool) {
	cfg := s.appAttestConfig(r.Context())
	st, ok := s.appAttestStore()
	if !cfg.Enabled || !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "app_free_unavailable", "Free messages are not available right now")
		return storage.AppAttestDevice{}, cfg, nil, false
	}
	if model != cfg.Model {
		writeError(w, http.StatusForbidden, "permission_error", "app_free_model_unavailable", "Guest keys can use only the free model")
		return storage.AppAttestDevice{}, cfg, nil, false
	}
	dev, err := st.AppGuestDeviceForAccount(r.Context(), v.AccountID)
	switch {
	case errors.Is(err, storage.ErrNotFound) || (err == nil && dev.GuestKeyID != v.KeyID):
		writeError(w, http.StatusUnauthorized, "authentication_error", "app_guest_key_expired", "This guest key has expired; the app will get a new one")
		return dev, cfg, nil, false
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "app_free_unavailable", "Free messages are not available right now")
		return dev, cfg, nil, false
	case dev.Blocked || !appAttestDeviceAllowed(cfg, dev):
		writeError(w, http.StatusForbidden, "permission_error", "appattest_device_blocked", "Guest chat is not available on this device")
		return dev, cfg, nil, false
	}
	ttl := time.Duration(cfg.GuestKeyTTLMinutes) * time.Minute
	if dev.GuestMintedAt.IsZero() || !s.now().Before(dev.GuestMintedAt.Add(ttl)) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "app_guest_key_expired", "This guest key has expired; the app will get a new one")
		return dev, cfg, nil, false
	}
	return dev, cfg, st, true
}

// appLinkedCandidate reports whether an account key may fall back to the
// free lane (R058): the block is on with unfunded_accounts, the request is
// gated sealed chat on the guest model, and the key is named in a current,
// not-blocked link. Lookup failures answer false (the paid refusal stands).
func (s *Server) appLinkedCandidate(r *http.Request, v *storage.KeyValidation, model string) (storage.AppAttestDevice, config.AppAttestGuestConfig, storage.AppAttestStore, bool) {
	if v == nil || !gatedRequest(r.Context()) || v.ConcurrencyClass == appGuestConcurrencyClass {
		return storage.AppAttestDevice{}, config.AppAttestGuestConfig{}, nil, false
	}
	cfg := s.appAttestConfig(r.Context())
	st, ok := s.appAttestStore()
	if !cfg.Enabled || !cfg.UnfundedAccounts || !ok || model != cfg.Model {
		return storage.AppAttestDevice{}, cfg, nil, false
	}
	dev, err := s.appFreeDeviceFor(r.Context(), cfg, st, *v)
	if err != nil {
		return storage.AppAttestDevice{}, cfg, nil, false
	}
	return dev, cfg, st, true
}

// appFreeRefusal is a free-lane refusal, written by the caller.
type appFreeRefusal struct {
	status     int
	errType    string
	code       string
	message    string
	retryAfter int
}

func (f *appFreeRefusal) write(w http.ResponseWriter, writeError ehbpErrorFunc) {
	if f.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(f.retryAfter))
	}
	writeError(w, f.status, f.errType, f.code, f.message)
}

// appFreeReserve takes the in-flight slot and one free message for dev, or
// returns the refusal for the caller to write (or, in the clamp band, to
// ignore in favour of the shorter paid answer).
func (s *Server) appFreeReserve(cfg config.AppAttestGuestConfig, st storage.AppAttestStore, dev storage.AppAttestDevice, bodyLen int) (*appFreeLane, *appFreeRefusal) {
	if int64(bodyLen) > cfg.FreeMaxRequestBytes {
		return nil, &appFreeRefusal{status: http.StatusRequestEntityTooLarge, errType: "invalid_request_error", code: "app_free_request_too_large", message: "This message is too long for a free message"}
	}
	state := s.appAttest
	state.mu.Lock()
	if state.inFlight >= cfg.FreeMaxInFlight || state.perDevice[dev.KeyID] >= 1 {
		state.mu.Unlock()
		return nil, &appFreeRefusal{status: http.StatusTooManyRequests, errType: "rate_limit_exceeded", code: "app_free_busy", message: "Free messages are busy; try again in a moment", retryAfter: 5}
	}
	state.inFlight++
	state.perDevice[dev.KeyID]++
	state.mu.Unlock()

	now := s.now().UTC()
	day := now.Format("2006-01-02")
	lane := &appFreeLane{
		s: s, st: st, cfg: cfg, day: day, token: mustID("afr"), device: dev.KeyID,
		newToday: dev.CreatedAt.UTC().Format("2006-01-02") == day,
	}
	ctx, cancel := context.WithTimeout(context.Background(), appFreeSettleTimeout)
	defer cancel()
	_, err := st.ReserveAppFreeMessage(ctx, storage.AppFreeReserve{
		Day:         day,
		Token:       lane.token,
		DeviceKeyID: dev.KeyID,
		NewToday:    lane.newToday,
		Limits: storage.AppFreeLimits{
			PerDevice:       cfg.PerDeviceDailyMessages,
			Global:          cfg.GlobalDailyMessages,
			NewDeviceGlobal: cfg.NewDeviceDailyMessages(),
		},
		Now: now,
	})
	if errors.Is(err, storage.ErrAppFreeDuplicate) {
		// The token is new for every admission, so a duplicate is this
		// call's own write answered again after a handover retry.
		err = nil
	}
	if err != nil {
		s.appFreeRelease(dev.KeyID)
		untilReset := max(int(nextUTCMidnight(now).Sub(now).Seconds()), 1)
		switch {
		case errors.Is(err, storage.ErrAppFreeDeviceLimit):
			return nil, &appFreeRefusal{status: http.StatusTooManyRequests, errType: "rate_limit_exceeded", code: "app_free_device_limit", message: "No free messages left today on this device", retryAfter: untilReset}
		case errors.Is(err, storage.ErrAppFreeGlobalLimit):
			return nil, &appFreeRefusal{status: http.StatusTooManyRequests, errType: "rate_limit_exceeded", code: "app_free_global_limit", message: "Free messages are used up for today", retryAfter: untilReset}
		default:
			return nil, &appFreeRefusal{status: http.StatusServiceUnavailable, errType: "service_unavailable", code: "app_free_unavailable", message: "Free messages are not available right now"}
		}
	}
	return lane, nil
}

// ehbpGCMTagBytes is the AES-GCM tag on every sealed response frame: a frame
// of exactly this length carries empty plaintext, the authenticated
// end-of-stream frame (ehbp DerivedResponseWriter.Finish).
const ehbpGCMTagBytes = 16

// ehbpFrameTally follows the plaintext length prefixes of a sealed EHBP
// response as it is relayed, without decrypting anything: the gateway sees
// only frame sizes, which are already visible on the wire.
type ehbpFrameTally struct {
	hdr       [4]byte
	hdrN      int
	frameLen  uint32
	remaining uint32
	// dataFrames counts complete frames with plaintext; final is set when
	// the end-of-stream frame arrived whole.
	dataFrames int
	final      bool
	// writeFailed: a write to the client failed (the client left).
	writeFailed bool
}

func (t *ehbpFrameTally) observe(b []byte) {
	for len(b) > 0 {
		if t.remaining > 0 {
			n := min(uint32(len(b)), t.remaining)
			t.remaining -= n
			b = b[n:]
			if t.remaining == 0 {
				switch {
				case t.frameLen == ehbpGCMTagBytes:
					t.final = true
				case t.frameLen > ehbpGCMTagBytes:
					t.dataFrames++
				}
			}
			continue
		}
		n := copy(t.hdr[t.hdrN:], b)
		t.hdrN += n
		b = b[n:]
		if t.hdrN < len(t.hdr) {
			return
		}
		t.hdrN = 0
		// A zero length has no body (the ehbp reader skips such frames).
		t.frameLen = binary.BigEndian.Uint32(t.hdr[:])
		t.remaining = t.frameLen
	}
}

// appFreeAnswered reports whether a sealed 200 answer delivered content to
// the guest, which is when a free message counts (issue #675): the
// authenticated end-of-stream frame reached the client, tee-router reported
// usage, or at least one complete frame of content did. An attested
// streamed answer opens with one evidence preamble frame, which is not
// content. A stream cut off before its first content frame gives the
// message back.
func appFreeAnswered(t ehbpFrameTally, hasUsage, attestedStream bool) bool {
	if t.final || hasUsage {
		return true
	}
	preamble := 0
	if attestedStream {
		preamble = 1
	}
	return t.dataFrames > preamble
}

// appFreeGatedGivesBack reports whether a gated answer gives the free
// message back whatever frames reached the guest: tee-router released no
// checked text because the upstream stream failed or the safety check was
// unavailable. Keep-alive and stop frames are not content.
func appFreeGatedGivesBack(outcome string, released bool) bool {
	if released {
		return false
	}
	return outcome == gatedkey.OutcomeUnavailable || outcome == gatedkey.OutcomeStreamError
}

// appFreeCountsRefusal reports whether a non-200 answer from tee-router uses
// the free message: a gated pass-through refusal of the request (content
// policy, context too long, language, parameter) or an answer over the size
// limit, for which the model already ran. Any other refusal can come from
// Malibu's side (a route or key problem) and gives the message back.
func appFreeCountsRefusal(status int, code string) bool {
	switch status {
	case http.StatusBadRequest:
		return gatedkey.PassThrough400(code)
	case http.StatusRequestEntityTooLarge:
		return code == teeUpstreamResponseTooLarge
	}
	return false
}
