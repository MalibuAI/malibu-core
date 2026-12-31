// Package gatedkey owns the code constants shared by the gateway and
// tee-router for gated keys (SPEC-006-R043). Every value here is a code
// constant: no database row, runtime policy, kill switch or env value can
// widen what a gated key may do, or turn its limits off.
package gatedkey

import (
	"bytes"
	"encoding/json"
	"strings"
)

const (
	// DeviceClientName is the device sign-in client name that always
	// receives a gated key. Anyone may choose it; choosing it only adds the
	// limits.
	DeviceClientName = "malibu-iphone"

	// HopHeader tells tee-router, on the authenticated internal hop, that
	// the request was made with a gated key. Its presence only adds limits;
	// the gateway sets it for every gated request and for no other.
	HopHeader = "X-Malibu-Gated-Key"

	// AppliedHeader is set by tee-router on every response to a request
	// that carried HopHeader, so the gateway can refuse a response from a
	// tee-router that did not apply the gated limits. tee-router never
	// copies upstream headers, so an upstream cannot set it.
	AppliedHeader = "X-Malibu-Gated-Applied"

	// AppliedValue is AppliedHeader's value. A tee-router release that
	// changes which limits it applies changes this value, so a gateway
	// never accepts a tee-router that applies fewer limits than it expects.
	// "2": the child-safety gate (SPEC-054 R038) runs on every gated request.
	AppliedValue = "2"

	// TEERouterOrigin is the only origin a gated request is forwarded to:
	// tee-router's listener in the measured TEE deployment.
	TEERouterOrigin = "http://127.0.0.1:18443"

	// OutcomeTrailer and ReleasedTrailer are hop trailers tee-router sets
	// on a gated stream for the gateway (never relayed to the client): how
	// the stream ended (one of the Outcome values) and whether any checked
	// text was released to the client ("1" or "0"). A gateway that sees no
	// OutcomeTrailer keeps its usual handling.
	OutcomeTrailer  = "X-Malibu-Gated-Outcome"
	ReleasedTrailer = "X-Malibu-Gated-Released"

	OutcomeOK          = "ok"           // the reply ended normally
	OutcomeCut         = "cut"          // the gate stopped the reply
	OutcomeUnavailable = "unavailable"  // the safety check failed mid-reply
	OutcomeStreamError = "stream_error" // the upstream stream failed

	// tee-router's own refusals for gated requests.
	CodeContentPolicy        = "content_policy_violation"
	CodeContextTooLong       = "context_too_long"
	CodeUnsupportedLanguage  = "unsupported_language"
	CodeParameterUnsupported = "gated_parameter_unsupported"
	CodeSafetyUnavailable    = "safety_check_unavailable"
)

// teeModels is the code-constant list of tee-router models a gated key may
// call through sealed chat.
var teeModels = map[string]bool{
	"deepseek-v4.1-flash-1214-uncensored-tee": true,
}

// ModelListed reports whether model (compared case-insensitively) is on the
// gated tee-router model list.
func ModelListed(model string) bool {
	return teeModels[strings.ToLower(strings.TrimSpace(model))]
}

// Models returns the gated model list.
func Models() []string {
	out := make([]string, 0, len(teeModels))
	for m := range teeModels {
		out = append(out, m)
	}
	return out
}

// PassThrough400 reports whether code is a tee-router 400 refusal that a
// gated caller receives as is.
func PassThrough400(code string) bool {
	switch code {
	case CodeContentPolicy, CodeContextTooLong, CodeUnsupportedLanguage, CodeParameterUnsupported:
		return true
	}
	return false
}

// allowedFields are the only top-level chat completions fields a gated
// request may carry. Keys are matched exactly, so a case variant of any
// field (for example "Tools" or "N") is refused like an unknown field.
var allowedFields = map[string]bool{
	"model":                 true,
	"messages":              true,
	"stream":                true,
	"stream_options":        true,
	"max_tokens":            true,
	"max_completion_tokens": true,
	"temperature":           true,
	"top_p":                 true,
	"seed":                  true,
	"frequency_penalty":     true,
	"presence_penalty":      true,
	"reasoning_effort":      true,
	"n":                     true,
	"logprobs":              true,
}

// numberFields are the allowed fields that must be JSON numbers.
var numberFields = []string{"max_tokens", "max_completion_tokens", "temperature", "top_p", "seed", "frequency_penalty", "presence_penalty"}

var reasoningEfforts = map[string]bool{"low": true, "medium": true, "high": true}

var allowedRoles = map[string]bool{"system": true, "developer": true, "user": true, "assistant": true}

// BodyRefusal returns a non-empty message when a decrypted gated chat body
// must be refused with CodeParameterUnsupported: it carries a field outside
// the allowlist, asks for n other than 1 or for log probabilities, or has a
// message that is not plain text (role and content only) from a system,
// developer, user or assistant role. A body that is not a JSON object returns "" and is left
// to the normal request checks, which refuse it.
func BodyRefusal(body []byte) string {
	// Counted before anything is decoded, so a body of very many small
	// messages costs no memory.
	msgs, keys, elems := bodyShape(body)
	if msgs > MaxMessages {
		return "Gated requests may send at most 512 messages"
	}
	// An allowed body has a few keys at the top, two per message and one in
	// stream_options; anything far past that is refused before decoding.
	if keys > 2*MaxMessages+64 || elems > 3*MaxMessages+64 {
		return "Gated requests may only use the chat fields listed for them"
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return ""
	}
	// A repeated key at any depth is refused, so no later parser can pick a
	// different value than the one checked here.
	if hasDuplicateKeys(body) {
		return "Gated requests may not repeat a field"
	}
	for k := range obj {
		if !allowedFields[k] {
			return "Gated requests may only use the chat fields listed for them"
		}
	}
	if raw, ok := present(obj, "n"); ok {
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil || n != 1 {
			return "Gated requests may not ask for more than one choice"
		}
	}
	if raw, ok := present(obj, "logprobs"); ok && !bytes.Equal(raw, []byte("false")) {
		return "Gated requests may not ask for log probabilities"
	}
	// No field but the messages carries free text past the gate: the
	// sampling fields must be numbers, reasoning_effort one of its levels,
	// stream_options only include_usage, and the model a string.
	for _, k := range numberFields {
		if raw, ok := present(obj, k); ok {
			var f float64
			if raw[0] == '"' || json.Unmarshal(raw, &f) != nil {
				return "Gated requests may only send numbers in the sampling fields"
			}
		}
	}
	if raw, ok := present(obj, "reasoning_effort"); ok {
		var e string
		if json.Unmarshal(raw, &e) != nil || !reasoningEfforts[e] {
			return "Gated requests may only ask for low, medium or high reasoning effort"
		}
	}
	if raw, ok := present(obj, "stream_options"); ok {
		var so map[string]json.RawMessage
		if json.Unmarshal(raw, &so) != nil || so == nil {
			return "Gated requests may only set include_usage in stream_options"
		}
		for k, v := range so {
			v = bytes.TrimSpace(v)
			if k != "include_usage" || !(bytes.Equal(v, []byte("true")) || bytes.Equal(v, []byte("false"))) {
				return "Gated requests may only set include_usage in stream_options"
			}
		}
	}
	if raw, ok := present(obj, "model"); ok {
		var m string
		if json.Unmarshal(raw, &m) != nil {
			return "Gated requests must name the model as a string"
		}
	}
	if raw, ok := present(obj, "messages"); ok {
		var msgs []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &msgs); err != nil {
			return "Gated requests may only send text messages"
		}
		for _, m := range msgs {
			for k := range m {
				// No name field: the gate checks role and content only (R038).
				if k != "role" && k != "content" {
					return "Gated requests may only send text messages"
				}
			}
			var role, content string
			if json.Unmarshal(m["role"], &role) != nil || !allowedRoles[role] {
				return "Gated requests may only send text messages"
			}
			if raw := bytes.TrimSpace(m["content"]); len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &content) != nil {
				return "Gated requests may only send text messages"
			}
		}
	}
	return ""
}

// MaxMessages is the most messages a gated body may hold (the child-safety
// gate's MaxTurns). BodyRefusal counts them before decoding the body.
const MaxMessages = 512

// messageCount counts the objects directly inside an array directly inside
// the top-level object (in an allowed body, the messages).
func messageCount(body []byte) int {
	n, _, _ := bodyShape(body)
	return n
}

// bodyShape reads body in one pass over its bytes, outside strings, without
// decoding it: msgs counts the objects directly inside an array directly
// inside the top-level object, keys the colons and elems the commas.
func bodyShape(body []byte) (msgs, keys, elems int) {
	in, esc := false, false
	depth := 0
	var outer [2]byte // the first two containers on the open path
	for _, b := range body {
		switch {
		case esc:
			esc = false
		case in:
			switch b {
			case '\\':
				esc = true
			case '"':
				in = false
			}
		case b == '"':
			in = true
		case b == ':':
			keys++
		case b == ',':
			elems++
		case b == '{' || b == '[':
			if b == '{' && depth == 2 && outer == [2]byte{'{', '['} {
				msgs++
			}
			if depth < 2 {
				outer[depth] = b
			}
			depth++
		case b == '}' || b == ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return msgs, keys, elems
}

// hasDuplicateKeys reports whether any JSON object in body repeats a key
// (after escape decoding). It fails closed: a body it cannot walk to the
// end also reports true.
func hasDuplicateKeys(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // a number too large for a float is not a walk error
	type frame struct {
		obj    bool
		keys   map[string]bool
		expect bool // next string token in an object is a key
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if err != nil {
			return true
		}
		top := (*frame)(nil)
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.obj && top.expect {
			if d, ok := tok.(json.Delim); ok && d == '}' {
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					return false
				}
				stack[len(stack)-1].expect = stack[len(stack)-1].obj
				continue
			}
			key, _ := tok.(string)
			if top.keys[key] {
				return true
			}
			top.keys[key] = true
			top.expect = false
			continue
		}
		switch d := tok.(type) {
		case json.Delim:
			switch d {
			case '{':
				stack = append(stack, &frame{obj: true, keys: map[string]bool{}, expect: true})
				continue
			case '[':
				stack = append(stack, &frame{})
				continue
			case ']':
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					return false
				}
			}
		}
		// A value ended: the enclosing object expects a key next.
		if len(stack) == 0 {
			return false
		}
		if t := stack[len(stack)-1]; t.obj {
			t.expect = true
		}
	}
}

func present(obj map[string]json.RawMessage, field string) (json.RawMessage, bool) {
	raw, ok := obj[field]
	if !ok {
		return nil, false
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, false
	}
	return raw, true
}

// HasDuplicateKeys reports whether any JSON object in body repeats a key.
// It fails closed: a body it cannot walk to the end also reports true.
func HasDuplicateKeys(body []byte) bool { return hasDuplicateKeys(body) }
