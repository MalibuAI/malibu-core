package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Realtime event allowlists (SPEC-006-R041). Every object the gateway checks
// is parsed into a map, whose keys are exact, and rebuilt from it. A
// duplicate or differently cased key therefore cannot mean one thing here and
// another upstream.

type rtObject = map[string]json.RawMessage

type realtimeReject struct{ code, msg string }

// rtCaller is the model a caller event is checked against. It counts the
// audio and image bytes of the event, which are not text.
type rtCaller struct {
	config.RouterBackendAudioModelConfig
	media int
	// text counts the text checked so far; max is what the event may have.
	text, max int
}

// check applies the safety floor to caller text. The size limit comes first,
// so text that is too long costs nothing: neither work nor allowance.
func (m *rtCaller) check(v string) *realtimeReject {
	if m.text+len(v) > m.max {
		return m.tooLong()
	}
	m.text += len(v)
	if e := checkMediaLegalSafetyFloor(v); e != nil {
		return &realtimeReject{e.code, e.msg}
	}
	return nil
}

func (m *rtCaller) tooLong() *realtimeReject {
	if m.max < realtimeEventTextMax {
		return &realtimeReject{"usage_limit_exceeded", "The session has reached its limit of text; reconnect to continue"}
	}
	return &realtimeReject{"invalid_request", fmt.Sprintf("an event may carry at most %d bytes of text", realtimeEventTextMax)}
}

// checkRaw is check for every string, names included, inside a JSON value.
// Each is checked on its own: a tool with a sex field and a child option is
// ordinary. It reads tokens, so it also sees the values of repeated keys.
func (m *rtCaller) checkRaw(raw json.RawMessage) *realtimeReject {
	if m.text+len(raw) > m.max {
		return m.tooLong()
	}
	for dec := json.NewDecoder(bytes.NewReader(raw)); ; {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return &realtimeReject{"invalid_request", "the event has an invalid value"}
		}
		if v, ok := tok.(string); ok {
			if rej := m.check(v); rej != nil {
				return rej
			}
		}
	}
}

func rtUnsupported(format string, a ...any) *realtimeReject {
	return &realtimeReject{"unsupported_option", fmt.Sprintf(format, a...)}
}

// realtimeClientEvents maps each accepted caller event to its fields.
var realtimeClientEvents = map[string][]string{
	"session.update":             {"session"},
	"input_audio_buffer.append":  {"audio"},
	"input_audio_buffer.commit":  {},
	"input_audio_buffer.clear":   {},
	"output_audio_buffer.clear":  {},
	"conversation.item.create":   {"item", "previous_item_id"},
	"conversation.item.delete":   {"item_id"},
	"conversation.item.truncate": {"item_id", "content_index", "audio_end_ms"},
	"response.create":            {"response"},
	"response.cancel":            {"response_id"},
}

var (
	rtSessionFields  = []string{"type", "model", "instructions", "output_modalities", "audio", "tools", "tool_choice", "parallel_tool_calls", "temperature", "max_output_tokens", "reasoning", "truncation"}
	rtResponseFields = []string{"instructions", "output_modalities", "audio", "tools", "tool_choice", "parallel_tool_calls", "temperature", "max_output_tokens", "conversation", "metadata", "input"}
	rtItemFields     = map[string][]string{
		"message":              {"id", "type", "object", "status", "role", "content"},
		"function_call":        {"id", "type", "object", "status", "call_id", "name", "arguments"},
		"function_call_output": {"id", "type", "object", "status", "call_id", "output"},
		// Refers to an item already in the conversation.
		"item_reference": {"id", "type"},
	}
)

func rawString(raw json.RawMessage) string {
	var v string
	_ = json.Unmarshal(raw, &v)
	return v
}

func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func rtParse(raw json.RawMessage, name string, fields []string) (rtObject, *realtimeReject) {
	var o rtObject
	if json.Unmarshal(raw, &o) != nil || o == nil {
		return nil, &realtimeReject{"invalid_request", name + " must be an object"}
	}
	if fields != nil {
		for k := range o {
			if !containsField(fields, k) {
				return nil, rtUnsupported("%s.%s is not supported", name, k)
			}
		}
	}
	return o, nil
}

func containsField(list []string, v string) bool {
	for _, f := range list {
		if f == v {
			return true
		}
	}
	return false
}

func rtRaw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// rtScalars requires each present field to be a string, number or boolean.
func rtScalars(o rtObject, name string, fields ...string) *realtimeReject {
	for _, k := range fields {
		if raw := bytes.TrimSpace(o[k]); len(raw) > 0 && (raw[0] == '{' || raw[0] == '[') {
			return &realtimeReject{"invalid_request", name + "." + k + " must be a plain value"}
		}
	}
	return nil
}

// rtNameRE is what an id or name may look like, so that neither can carry
// text past the safety check.
var rtNameRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// checkNames requires each present field to be a plain name.
func (m *rtCaller) checkNames(o rtObject, name string, fields ...string) *realtimeReject {
	for _, k := range fields {
		if isNull(o[k]) {
			continue
		}
		v := rawString(o[k])
		if !rtNameRE.MatchString(v) {
			return &realtimeReject{"invalid_request", name + "." + k + " must be a short name of letters, digits, _, -, . and :"}
		}
		if k == "name" {
			if rej := m.check(v); rej != nil {
				return rej
			}
		}
	}
	return nil
}

// rtChild checks an optional object field that has only plain values.
func rtChild(o rtObject, name, key string, fields ...string) *realtimeReject {
	if isNull(o[key]) {
		return nil
	}
	c, rej := rtParse(o[key], name+"."+key, fields)
	if rej != nil {
		return rej
	}
	if rej := rtScalars(c, name+"."+key, fields...); rej != nil {
		return rej
	}
	o[key] = rtRaw(c)
	return nil
}

// sanitizeRealtimeClientEvent returns the event to send upstream and how many
// bytes of text it took, also when it is refused. left is the text the
// session may still send. ev is rebuilt in place.
func sanitizeRealtimeClientEvent(model config.RouterBackendAudioModelConfig, ev rtObject, left int) ([]byte, int, *realtimeReject) {
	m := &rtCaller{RouterBackendAudioModelConfig: model, max: min(left, realtimeEventTextMax)}
	if rej := m.event(ev); rej != nil {
		return nil, m.text, rej
	}
	out := rtRaw(ev)
	if rawString(ev["type"]) == "input_audio_buffer.append" {
		return out, 0, nil
	}
	text := len(out) - m.media
	if text > m.max {
		return nil, m.text, m.tooLong()
	}
	return out, text, nil
}

func (m *rtCaller) event(ev rtObject) *realtimeReject {
	typ := rawString(ev["type"])
	fields, ok := realtimeClientEvents[typ]
	if !ok {
		return &realtimeReject{"unsupported_event", "This event type is not supported"}
	}
	for k := range ev {
		if k != "type" && k != "event_id" && !containsField(fields, k) {
			return rtUnsupported("%s is not supported on %s", k, typ)
		}
		if k != "session" && k != "item" && k != "response" {
			if rej := rtScalars(ev, typ, k); rej != nil {
				return rej
			}
			if strings.HasSuffix(k, "_id") && k != "event_id" {
				if rej := m.checkNames(ev, typ, k); rej != nil {
					return rej
				}
			}
		}
	}
	m.media += len(ev["audio"])
	if typ == "input_audio_buffer.append" && len(ev["audio"]) < 4 {
		return &realtimeReject{"invalid_request", "audio must not be empty"}
	}
	var rej *realtimeReject
	switch typ {
	case "session.update":
		ev["session"], rej = sanitizeRealtimeSession(m, ev["session"])
	case "response.create":
		if !isNull(ev["response"]) {
			ev["response"], rej = sanitizeRealtimeResponse(m, ev["response"])
		}
	case "conversation.item.create":
		ev["item"], rej = sanitizeRealtimeItem(m, ev["item"])
	}
	return rej
}

func sanitizeRealtimeSession(m *rtCaller, raw json.RawMessage) (json.RawMessage, *realtimeReject) {
	o, rej := rtParse(raw, "session", rtSessionFields)
	if rej != nil {
		return nil, rej
	}
	// The model is fixed by the connection. SDKs repeat it here.
	delete(o, "model")
	if v, ok := o["type"]; ok && rawString(v) != "realtime" {
		return nil, rtUnsupported("session.type must be realtime")
	}
	o["type"] = rtRaw("realtime")
	if rej := sanitizeRealtimeShared(m, o, "session"); rej != nil {
		return nil, rej
	}
	return rtRaw(o), nil
}

func sanitizeRealtimeResponse(m *rtCaller, raw json.RawMessage) (json.RawMessage, *realtimeReject) {
	o, rej := rtParse(raw, "response", rtResponseFields)
	if rej != nil {
		return nil, rej
	}
	if rej := sanitizeRealtimeShared(m, o, "response"); rej != nil {
		return nil, rej
	}
	if !isNull(o["input"]) {
		var items []json.RawMessage
		if json.Unmarshal(o["input"], &items) != nil {
			return nil, &realtimeReject{"invalid_request", "response.input must be a list of items"}
		}
		for i := range items {
			if items[i], rej = sanitizeRealtimeItem(m, items[i]); rej != nil {
				return nil, rej
			}
		}
		o["input"] = rtRaw(items)
	}
	return rtRaw(o), nil
}

// sanitizeRealtimeShared checks the fields sessions and responses share.
func sanitizeRealtimeShared(m *rtCaller, o rtObject, name string) *realtimeReject {
	if rej := rtScalars(o, name, "parallel_tool_calls", "temperature", "max_output_tokens", "conversation"); rej != nil {
		return rej
	}
	if rej := rtChild(o, name, "reasoning", "effort"); rej != nil {
		return rej
	}
	if raw := bytes.TrimSpace(o["truncation"]); len(raw) > 0 && raw[0] != '"' {
		if rej := rtChild(o, name, "truncation", "type", "retention_ratio"); rej != nil {
			return rej
		}
	}
	if !isNull(o["output_modalities"]) {
		var v []string
		if json.Unmarshal(o["output_modalities"], &v) != nil || len(v) > 2 {
			return &realtimeReject{"invalid_request", name + ".output_modalities must be a list of strings"}
		}
	}
	if !isNull(o["metadata"]) {
		var v map[string]string
		if json.Unmarshal(o["metadata"], &v) != nil || len(v) > 16 {
			return &realtimeReject{"invalid_request", name + ".metadata must map at most 16 names to strings"}
		}
		o["metadata"] = rtRaw(v)
		if rej := m.checkRaw(o["metadata"]); rej != nil {
			return rej
		}
	}
	if !isNull(o["instructions"]) {
		if rej := m.checkText(o["instructions"], name+".instructions"); rej != nil {
			return rej
		}
	}
	if !isNull(o["tools"]) {
		// Hosted tools (MCP servers, search) would run on the operator's
		// upstream account.
		var tools []json.RawMessage
		if json.Unmarshal(o["tools"], &tools) != nil || len(tools) > 128 {
			return &realtimeReject{"invalid_request", name + ".tools must be a list of at most 128 tools"}
		}
		if rej := m.checkRaw(o["tools"]); rej != nil {
			return rej
		}
		for i := range tools {
			t, rej := rtParse(tools[i], name+".tools", []string{"type", "name", "description", "parameters", "strict"})
			if rej != nil {
				return rej
			}
			if rawString(t["type"]) != "function" {
				return rtUnsupported("only function tools are supported")
			}
			if rej := rtScalars(t, name+".tools", "description", "strict"); rej != nil {
				return rej
			}
			if rej := m.checkNames(t, name+".tools", "name"); rej != nil {
				return rej
			}
			tools[i] = rtRaw(t)
		}
		o["tools"] = rtRaw(tools)
	}
	if tc := o["tool_choice"]; !isNull(tc) && rawString(tc) == "" {
		t, rej := rtParse(tc, name+".tool_choice", []string{"type", "name"})
		if rej != nil {
			return rej
		}
		if rawString(t["type"]) != "function" {
			return rtUnsupported("%s.tool_choice may only name a function", name)
		}
		if rej := m.checkNames(t, name+".tool_choice", "name"); rej != nil {
			return rej
		}
		o["tool_choice"] = rtRaw(t)
	}
	if isNull(o["audio"]) {
		return nil
	}
	audio, rej := rtParse(o["audio"], name+".audio", []string{"input", "output"})
	if rej != nil {
		return rej
	}
	if !isNull(audio["input"]) {
		in, rej := rtParse(audio["input"], name+".audio.input", []string{"format", "turn_detection", "transcription", "noise_reduction"})
		if rej != nil {
			return rej
		}
		const at = ".audio.input"
		if rej := rtChild(in, name+at, "format", "type", "rate"); rej != nil {
			return rej
		}
		// idle_timeout_ms is left out: it makes the model speak, and the
		// caller pay, without a caller.
		if rej := rtChild(in, name+at, "turn_detection", "type", "threshold", "prefix_padding_ms", "silence_duration_ms", "create_response", "interrupt_response", "eagerness"); rej != nil {
			return rej
		}
		if rej := rtChild(in, name+at, "noise_reduction", "type"); rej != nil {
			return rej
		}
		if !isNull(in["transcription"]) {
			if m.InputTranscriptionModel == "" {
				return rtUnsupported("input transcription is not available on this model")
			}
			t, rej := rtParse(in["transcription"], name+".audio.input.transcription", []string{"model", "language", "prompt"})
			if rej != nil {
				return rej
			}
			if rej := m.checkNames(t, name+at+".transcription", "language"); rej != nil {
				return rej
			}
			if !isNull(t["prompt"]) {
				if rej := m.checkText(t["prompt"], name+at+".transcription.prompt"); rej != nil {
					return rej
				}
			}
			t["model"] = rtRaw(m.InputTranscriptionModel)
			in["transcription"] = rtRaw(t)
		}
		audio["input"] = rtRaw(in)
	}
	if !isNull(audio["output"]) {
		out, rej := rtParse(audio["output"], name+".audio.output", []string{"format", "voice", "speed"})
		if rej != nil {
			return rej
		}
		if rej := rtChild(out, name+".audio.output", "format", "type", "rate"); rej != nil {
			return rej
		}
		if rej := rtScalars(out, name+".audio.output", "speed"); rej != nil {
			return rej
		}
		if !isNull(out["voice"]) {
			v := rawString(out["voice"])
			if !m.HasVoice(v) {
				return rtUnsupported("voice is not supported; use one of %s", strings.Join(m.Voices, ", "))
			}
		}
		audio["output"] = rtRaw(out)
	}
	o["audio"] = rtRaw(audio)
	return nil
}

func sanitizeRealtimeItem(m *rtCaller, raw json.RawMessage) (json.RawMessage, *realtimeReject) {
	probe, rej := rtParse(raw, "item", nil)
	if rej != nil {
		return nil, rej
	}
	fields, ok := rtItemFields[rawString(probe["type"])]
	if !ok {
		return nil, rtUnsupported("item.type must be message, function_call or function_call_output")
	}
	o, rej := rtParse(raw, "item", fields)
	if rej != nil {
		return nil, rej
	}
	if rej := m.checkNames(o, "item", "id", "object", "status", "role", "call_id", "name"); rej != nil {
		return nil, rej
	}
	for _, k := range []string{"arguments", "output"} {
		if !isNull(o[k]) {
			if rej := m.checkText(o[k], "item."+k); rej != nil {
				return nil, rej
			}
		}
	}
	if isNull(o["content"]) {
		return rtRaw(o), nil
	}
	var parts []json.RawMessage
	if json.Unmarshal(o["content"], &parts) != nil {
		return nil, &realtimeReject{"invalid_request", "item.content must be a list"}
	}
	for i := range parts {
		p, rej := rtParse(parts[i], "item.content", nil)
		if rej != nil {
			return nil, rej
		}
		var allowed []string
		switch rawString(p["type"]) {
		case "input_text", "output_text":
			allowed = []string{"type", "text"}
			if rej := m.checkText(p["text"], "item.content.text"); rej != nil {
				return nil, rej
			}
		case "input_audio", "output_audio":
			allowed = []string{"type", "audio", "transcript"}
			if !isNull(p["transcript"]) {
				if rej := m.checkText(p["transcript"], "item.content.transcript"); rej != nil {
					return nil, rej
				}
			}
			m.media += len(p["audio"])
		case "input_image":
			allowed = []string{"type", "image_url", "detail"}
			if !m.InputImages {
				return nil, rtUnsupported("images are not supported by this model")
			}
			// Inline only: the upstream must not fetch URLs for a caller.
			if !strings.HasPrefix(rawString(p["image_url"]), "data:image/") {
				return nil, rtUnsupported("image_url must be a data: URL")
			}
			m.media += len(p["image_url"])
		default:
			return nil, rtUnsupported("this item.content type is not supported")
		}
		for k := range p {
			if !containsField(allowed, k) {
				return nil, rtUnsupported("item.content.%s is not supported here", k)
			}
		}
		if rej := rtScalars(p, "item.content", allowed...); rej != nil {
			return nil, rej
		}
		parts[i] = rtRaw(p)
	}
	o["content"] = rtRaw(parts)
	return rtRaw(o), nil
}

func (m *rtCaller) checkText(raw json.RawMessage, name string) *realtimeReject {
	var v string
	if json.Unmarshal(raw, &v) != nil {
		return &realtimeReject{"invalid_request", name + " must be a string"}
	}
	if len(v) > realtimeTextMax {
		return &realtimeReject{"invalid_request", fmt.Sprintf("%s must be at most %d bytes", name, realtimeTextMax)}
	}
	return m.check(v)
}

// Server events: known types and known fields only, so a provider's own
// extensions, account details and model names never reach the caller.
var (
	rtServerTypes = func() map[string]bool {
		out := map[string]bool{"error": true}
		for _, group := range []struct{ prefix, names string }{
			{"session.", "created updated"},
			{"conversation.", "created"},
			{"conversation.item.", "created added done truncated deleted"},
			{"conversation.item.input_audio_transcription.", "delta segment completed failed"},
			{"input_audio_buffer.", "committed cleared speech_started speech_stopped"},
			{"output_audio_buffer.", "started stopped cleared"},
			{"response.", "created done"},
			{"response.output_item.", "added done"},
			{"response.content_part.", "added done"},
			{"response.output_text.", "delta done"},
			{"response.output_audio.", "delta done"},
			{"response.output_audio_transcript.", "delta done"},
			{"response.function_call_arguments.", "delta done"},
		} {
			for _, n := range strings.Fields(group.names) {
				out[group.prefix+n] = true
			}
		}
		return out
	}()
	rtServerFields = []string{"type", "event_id", "session", "conversation", "item", "previous_item_id", "item_id", "content_index", "output_index",
		"response_id", "response", "part", "delta", "text", "transcript", "audio", "call_id", "name", "arguments", "audio_start_ms", "audio_end_ms",
		"error", "usage", "id", "start", "end", "speaker"}
	rtServerResponse = []string{"id", "object", "status", "status_details", "output", "conversation_id", "output_modalities", "max_output_tokens", "audio", "usage", "metadata"}
	rtServerItem     = []string{"id", "type", "object", "status", "role", "content", "call_id", "name", "arguments", "output"}
	rtServerPart     = []string{"type", "text", "audio", "transcript"}
	rtServerUsage    = []string{"type", "seconds", "total_tokens", "input_tokens", "output_tokens", "input_token_details", "output_token_details"}
	// rtErrorTokenRE is what an upstream error parameter may look like;
	// anything else is dropped with the message.
	rtErrorTokenRE = regexp.MustCompile(`^[A-Za-z0-9_.\[\]-]{1,128}$`)
	// rtErrorCodes are the upstream error codes about the caller's events.
	// Others can describe the operator's account.
	rtErrorCodes = []string{"invalid_value", "invalid_type", "invalid_event", "invalid_request", "missing_required_parameter", "unknown_parameter",
		"conversation_already_has_active_response", "response_cancel_not_active", "input_audio_buffer_commit_empty",
		"item_not_found", "item_truncate_invalid_item_id", "content_filter", "session_expired"}
)

// rtKeep parses an object and keeps the given fields.
func rtKeep(raw json.RawMessage, fields []string) rtObject {
	var o rtObject
	if json.Unmarshal(raw, &o) != nil || o == nil {
		return nil
	}
	for k := range o {
		if !containsField(fields, k) {
			delete(o, k)
		}
	}
	return o
}

func rtKeepItem(raw json.RawMessage) json.RawMessage {
	o := rtKeep(raw, rtServerItem)
	if o == nil {
		return rtRaw(nil)
	}
	if !isNull(o["content"]) {
		var parts []json.RawMessage
		_ = json.Unmarshal(o["content"], &parts)
		for i := range parts {
			parts[i] = rtRaw(rtKeep(parts[i], rtServerPart))
		}
		o["content"] = rtRaw(parts)
	}
	return rtRaw(o)
}

// rtKeepAudio rebuilds the audio settings of a session or response. The
// transcription model is the upstream's name for it, so it is left out.
func rtKeepAudio(raw json.RawMessage) json.RawMessage {
	o := rtKeep(raw, []string{"input", "output"})
	if in := rtKeep(o["input"], []string{"format", "turn_detection", "transcription", "noise_reduction"}); in != nil {
		if t := rtKeep(in["transcription"], []string{"language", "prompt"}); t != nil {
			in["transcription"] = rtRaw(t)
		} else {
			delete(in, "transcription")
		}
		o["input"] = rtRaw(in)
	}
	if out := rtKeep(o["output"], []string{"format", "voice", "speed"}); out != nil {
		o["output"] = rtRaw(out)
	}
	return rtRaw(o)
}

// realtimeServerEvent is an upstream event ready for the caller.
type realtimeServerEvent struct {
	out        []byte
	typ        string
	responseID string
	status     string
	hasOutput  bool // the finished response lists output
	// tokens is the usage a finished response or transcription reports.
	tokens int64
}

// rtTranscriptionTokensPerSecond converts a transcription that reports its
// length into the tokens that audio takes as model input.
const rtTranscriptionTokensPerSecond = 10

func rtUsageTokens(raw json.RawMessage) int64 {
	var u struct {
		Total   int64   `json:"total_tokens"`
		Input   int64   `json:"input_tokens"`
		Output  int64   `json:"output_tokens"`
		Seconds float64 `json:"seconds"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return 0
	}
	const most = 1 << 40 // far above any real session, so sums cannot overflow
	tokens := max(min(u.Total, most), min(u.Input, most)+min(u.Output, most), 0)
	if tokens == 0 && u.Seconds > 0 {
		tokens = int64(min(u.Seconds, 86400)*rtTranscriptionTokensPerSecond) + 1
	}
	return tokens
}

// filterRealtimeServerEvent rebuilds an upstream event for the caller and
// reports whether to deliver it at all. callerEvent maps an event id named by
// an error back to the caller's own.
func filterRealtimeServerEvent(publicModel string, msg []byte, callerEvent func(string) string) (realtimeServerEvent, bool) {
	var none realtimeServerEvent
	ev := rtKeep(msg, rtServerFields)
	res := realtimeServerEvent{typ: rawString(ev["type"])}
	if !rtServerTypes[res.typ] {
		return none, false
	}
	if res.typ == "error" {
		var e rtObject
		_ = json.Unmarshal(ev["error"], &e)
		if id := rawString(e["event_id"]); id != "" && callerEvent != nil {
			e["event_id"] = rtRaw(callerEvent(id))
		}
		res.out = rtRaw(rtObject{"type": rtRaw("error"), "event_id": rtRaw(rawString(ev["event_id"])), "error": rtRaw(cleanRealtimeError(e))})
		return res, true
	}
	if raw, has := ev["session"]; has {
		sess := rtKeep(raw, append([]string{"id", "object", "expires_at"}, rtSessionFields...))
		if sess == nil {
			return none, false
		}
		sess["model"] = rtRaw(publicModel)
		// Without the caller's own it is the provider's default prompt.
		delete(sess, "instructions")
		if !isNull(sess["audio"]) {
			sess["audio"] = rtKeepAudio(sess["audio"])
		}
		ev["session"] = rtRaw(sess)
	}
	if raw := ev["conversation"]; !isNull(raw) {
		ev["conversation"] = rtRaw(rtKeep(raw, []string{"id", "object"}))
	}
	if raw := ev["item"]; !isNull(raw) {
		ev["item"] = rtKeepItem(raw)
	}
	if raw := ev["part"]; !isNull(raw) {
		ev["part"] = rtRaw(rtKeep(raw, rtServerPart))
	}
	if raw := ev["error"]; !isNull(raw) {
		var e rtObject
		_ = json.Unmarshal(raw, &e)
		ev["error"] = rtRaw(cleanRealtimeError(e))
	}
	if res.typ == "conversation.item.input_audio_transcription.completed" {
		res.tokens = rtUsageTokens(ev["usage"])
	}
	if raw := ev["usage"]; !isNull(raw) {
		ev["usage"] = rtRaw(rtKeep(raw, rtServerUsage))
	}
	if raw, has := ev["response"]; has {
		resp := rtKeep(raw, rtServerResponse)
		if resp == nil {
			return none, false
		}
		res.responseID, res.status = rawString(resp["id"]), rawString(resp["status"])
		if res.typ == "response.done" {
			res.tokens = rtUsageTokens(resp["usage"])
		}
		if !isNull(resp["usage"]) {
			resp["usage"] = rtRaw(rtKeep(resp["usage"], rtServerUsage))
		}
		if !isNull(resp["audio"]) {
			resp["audio"] = rtKeepAudio(resp["audio"])
		}
		if !isNull(resp["output"]) {
			var items []json.RawMessage
			_ = json.Unmarshal(resp["output"], &items)
			res.hasOutput = len(items) > 0
			for i := range items {
				items[i] = rtKeepItem(items[i])
			}
			resp["output"] = rtRaw(items)
		}
		if !isNull(resp["status_details"]) {
			var d rtObject
			_ = json.Unmarshal(resp["status_details"], &d)
			clean := rtObject{}
			for _, k := range []string{"type", "reason"} {
				if v := rawString(d[k]); rtErrorTokenRE.MatchString(v) {
					clean[k] = rtRaw(v)
				}
			}
			if !isNull(d["error"]) {
				var e rtObject
				_ = json.Unmarshal(d["error"], &e)
				clean["error"] = rtRaw(cleanRealtimeError(e))
			}
			resp["status_details"] = rtRaw(clean)
		}
		ev["response"] = rtRaw(resp)
	}
	res.out = rtRaw(ev)
	return res, true
}

// cleanRealtimeError keeps the parts of an upstream error that are about the
// caller's event. The rest can name the provider or the operator's account.
func cleanRealtimeError(e rtObject) rtObject {
	out := rtObject{"message": rtRaw("The voice provider reported an error for this event"), "type": rtRaw("server_error"), "code": rtRaw("provider_error")}
	if rawString(e["type"]) == "invalid_request_error" {
		out["type"] = rtRaw("invalid_request_error")
	}
	if v := rawString(e["code"]); containsField(rtErrorCodes, v) {
		out["code"] = rtRaw(v)
	}
	for _, k := range []string{"param", "event_id"} {
		if v := rawString(e[k]); rtErrorTokenRE.MatchString(v) {
			out[k] = rtRaw(v)
		}
	}
	return out
}
