package router

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Relay buyer reference (SPEC-006-R033 item 13). A relay video upstream
// applies per-account limits by this keyed, non-reversible reference; the
// account id itself never leaves the gateway.
const (
	videoBuyerRefHeader = "X-Malibu-Buyer-Ref"
	videoBuyerRefPrefix = "malibu-relay-buyer-ref:v1:"
)

// videoBuyerRef is lowercase hex(HMAC-SHA256(key, prefix + accountID)),
// 64 characters.
func videoBuyerRef(key []byte, accountID string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(videoBuyerRefPrefix))
	m.Write([]byte(accountID))
	return hex.EncodeToString(m.Sum(nil))
}

// videoRelayTarget reports whether base is a configured relay base.
func (s *Server) videoRelayTarget(base string) bool {
	return s.routerBackend != nil && s.routerBackend.cfg.IsVideoRelayBase(base)
}

// videoStartFrameBlocked reports a model that takes start frames but must
// not be sent one: a relay target while the buyer reference secret is
// missing or short (every account would share one anonymous budget at the
// relay), or a base that names a relay route but is not a listed relay
// base. Text-to-video is unaffected.
func (s *Server) videoStartFrameBlocked(m config.RouterBackendVideoModelConfig) bool {
	if !m.InputReference {
		return false
	}
	return s.videoBuyerRefMissing(m)
}

// videoBuyerRefMissing reports a model whose upstream would count a fetched
// input (frame or clip) against an anonymous buyer: a relay target without
// the buyer reference secret, or a base that looks like a relay but is not
// listed as one.
func (s *Server) videoBuyerRefMissing(m config.RouterBackendVideoModelConfig) bool {
	if s.routerBackend == nil {
		return false
	}
	base := s.videoModelBase(m)
	if s.videoRelayTarget(base) {
		_, ok := s.routerBackend.cfg.VideoBuyerRefKey()
		return !ok
	}
	return config.LooksLikeVideoRelayBase(base)
}

// videoStartFrameRefused reports a start frame that must not be sent for
// this caller: the model is blocked, or it is a relay target and the
// account id is empty (the relay would count the frame as anonymous).
func (s *Server) videoStartFrameRefused(m config.RouterBackendVideoModelConfig, accountID string) bool {
	if s.videoStartFrameBlocked(m) {
		return true
	}
	return m.InputReference && accountID == "" && s.videoRelayTarget(s.videoModelBase(m))
}

// setVideoBuyerRef adds the buyer reference to an upstream create bound
// for a relay base. It is never set on polls, content fetches or deletes,
// never for another base, and not when the account id is empty.
func (s *Server) setVideoBuyerRef(h http.Header, base, accountID string) {
	if accountID == "" || !s.videoRelayTarget(base) {
		return
	}
	key, ok := s.routerBackend.cfg.VideoBuyerRefKey()
	if !ok {
		return
	}
	h.Set(videoBuyerRefHeader, videoBuyerRef(key, accountID))
}

// logVideoBuyerRefConfig logs once at startup: the start-frame models
// refused for want of buyer reference configuration (ERROR), a secret that
// is set but unusable (WARN, its length only), and how many relay models
// get the reference, with the secret's fingerprint (INFO). No secret
// material and no base URL is logged.
func (s *Server) logVideoBuyerRefConfig() {
	cfg := s.routerBackend.cfg
	_, secretOK := cfg.VideoBuyerRefKey()
	var noSecret, unlisted, disabled []string
	relay := 0
	for _, m := range s.videoModels() {
		base := s.videoModelBase(m)
		target := s.videoRelayTarget(base)
		if target {
			relay++
		}
		if !m.InputReference || !(target || config.LooksLikeVideoRelayBase(base)) {
			continue
		}
		switch {
		case !s.videoInputReferenceEnabled(m):
			disabled = append(disabled, m.ID)
		case target && !secretOK:
			noSecret = append(noSecret, m.ID)
		case !target:
			unlisted = append(unlisted, m.ID)
		}
	}
	if cfg.VideoBuyerRefSecret != "" && !secretOK {
		slog.Warn("relay buyer reference secret is set but unusable (needs at least 32 bytes, no surrounding whitespace, not one repeated byte); it is treated as missing",
			"secret_bytes", len(cfg.VideoBuyerRefSecret), "secret_env", config.EnvVideoBuyerRefSecret)
	}
	if len(noSecret) > 0 {
		slog.Error("relay video start frames are refused: the buyer reference secret is missing or unusable; set router_backend.video_buyer_ref_secret or the env value; text-to-video is unaffected",
			"models", noSecret, "secret_env", config.EnvVideoBuyerRefSecret)
	}
	if len(unlisted) > 0 {
		slog.Error("relay video start frames are refused: the model's base is a relay route that is not listed in router_backend.video_relay_base_urls; list it there or in the env value; text-to-video is unaffected",
			"models", unlisted, "relay_base_urls_configured", len(cfg.VideoRelayBaseURLs), "bases_env", config.EnvVideoRelayBaseURLs)
	}
	if len(disabled) > 0 {
		slog.Info("relay video start frames are disabled: public.base_url is not https, so no start frame is offered for these models",
			"models", disabled)
	}
	if fp, ok := cfg.VideoBuyerRefFingerprint(); ok && relay > 0 {
		slog.Info("relay buyer reference active", "relay_models", relay, "secret_fingerprint", fp)
	}
}
