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
	if !m.InputReference || s.routerBackend == nil {
		return false
	}
	base := s.videoModelBase(m)
	if s.videoRelayTarget(base) {
		_, ok := s.routerBackend.cfg.VideoBuyerRefKey()
		return !ok
	}
	return config.LooksLikeVideoRelayBase(base)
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

// logVideoBuyerRefConfig logs once at startup which start-frame models are
// refused for want of buyer reference configuration. No secret material
// and no base URL is logged.
func (s *Server) logVideoBuyerRefConfig() {
	var blocked []string
	for _, m := range s.videoModels() {
		if s.videoStartFrameBlocked(m) {
			blocked = append(blocked, m.ID)
		}
	}
	if len(blocked) == 0 {
		return
	}
	_, secretOK := s.routerBackend.cfg.VideoBuyerRefKey()
	slog.Error("relay video start frames are refused: the buyer reference is not configured for these models; text-to-video is unaffected",
		"models", blocked,
		"buyer_ref_secret_valid", secretOK,
		"relay_base_urls_configured", len(s.routerBackend.cfg.VideoRelayBaseURLs),
		"secret_env", config.EnvVideoBuyerRefSecret, "bases_env", config.EnvVideoRelayBaseURLs)
}
