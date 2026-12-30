package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

// gatedHopRequest reports whether the gateway marked the request as made
// with a gated key. Any non-empty value counts: the header only adds limits.
func gatedHopRequest(r *http.Request) bool {
	for _, v := range r.Header.Values(gatedkey.HopHeader) {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// gatedRequestRefusal returns a non-zero status when a gated request must be
// refused: it is not sealed chat completions, or its decrypted body asks for
// more than reply text (gatedkey.BodyRefusal).
func gatedRequestRefusal(path string, isEncrypted bool, body []byte) (int, string, string) {
	if !isEncrypted || path != "/v1/chat/completions" {
		return http.StatusBadRequest, gatedkey.CodeParameterUnsupported, "Gated requests must be sealed chat completions"
	}
	if msg := gatedkey.BodyRefusal(body); msg != "" {
		return http.StatusBadRequest, gatedkey.CodeParameterUnsupported, msg
	}
	// The gate checks replies in held-back windows, so gated requests must
	// stream (R038).
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return 0, "", "" // not a JSON object: left to the normal checks, which refuse it
	}
	if !bytes.Equal(bytes.TrimSpace(obj["stream"]), []byte("true")) {
		return http.StatusBadRequest, gatedkey.CodeParameterUnsupported, "Gated requests must stream"
	}
	return 0, "", ""
}
