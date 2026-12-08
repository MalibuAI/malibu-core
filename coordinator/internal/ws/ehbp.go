package ws

import (
	"context"
	"encoding/json"
)

const ehbpBodyEncodingV1 = "ehbp-v1"

type ehbpEncodingContextKey struct{}

// WithEHBPEncoding marks a coordinator->provider relay dispatch as end-to-end
// encrypted under EHBP (`body_encoding: "ehbp-v1"`). Coordinator-visible
// conversation keys and fleet caches are stripped on dispatch.
func WithEHBPEncoding(ctx context.Context) context.Context {
	return context.WithValue(ctx, ehbpEncodingContextKey{}, true)
}

// IsEHBPEncoding reports whether ctx carries an EHBP-encrypted dispatch.
func IsEHBPEncoding(ctx context.Context) bool {
	enabled, _ := ctx.Value(ehbpEncodingContextKey{}).(bool)
	return enabled
}

func parseEHBPKeyFields(raw map[string]json.RawMessage, configB64, keyID *string) {
	if rawConfig, ok := raw["ehbp_key_config"]; ok {
		var val string
		if err := json.Unmarshal(rawConfig, &val); err == nil {
			*configB64 = val
		}
	}
	if rawID, ok := raw["ehbp_key_id"]; ok {
		var val string
		if err := json.Unmarshal(rawID, &val); err == nil {
			*keyID = val
		}
	}
}

func (s *Server) acceptEHBPKey(providerID, assignedID, configB64, keyID string) {
	if s == nil || s.pool == nil || configB64 == "" {
		return
	}
	if _, err := s.pool.SetEHBPKey(providerID, assignedID, configB64, keyID); err != nil {
		s.log.Warn().Err(err).Str("provider_id", providerID).Msg("ehbp key advertisement rejected")
	}
}

func (s *Server) acceptHeartbeatEHBPKey(providerID, assignedID string, payload []byte) {
	hb, _, _, err := ParseHeartbeat(payload)
	if err != nil {
		return
	}
	if hb.EHBPKeyConfigB64 != "" {
		s.acceptEHBPKey(providerID, assignedID, hb.EHBPKeyConfigB64, hb.EHBPKeyID)
	}
}
