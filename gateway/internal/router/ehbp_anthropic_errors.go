package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// ehbpAnthropicErrorWriter wraps the response of an EHBP /v1/messages request
// so that a JSON error written by any helper in the OpenAI shape
// ({"error":{...}}) reaches the buyer in the Anthropic shape (SPEC-054-R009
// item 1). Only a JSON response with status >= 400 is buffered; encrypted
// bodies, successes and errors already in the Anthropic shape pass through
// unchanged.
type ehbpAnthropicErrorWriter struct {
	http.ResponseWriter
	status    int
	buffering bool
	buf       bytes.Buffer
}

func newEHBPAnthropicErrorWriter(w http.ResponseWriter) *ehbpAnthropicErrorWriter {
	return &ehbpAnthropicErrorWriter{ResponseWriter: w}
}

func (w *ehbpAnthropicErrorWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	ct := strings.ToLower(w.Header().Get("Content-Type"))
	if status >= http.StatusBadRequest && strings.HasPrefix(ct, "application/json") {
		w.buffering = true
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *ehbpAnthropicErrorWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.buffering {
		return w.buf.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *ehbpAnthropicErrorWriter) Flush() {
	if w.buffering {
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *ehbpAnthropicErrorWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// finish writes a buffered error, converted to the Anthropic shape when it
// is an OpenAI-shaped error body.
func (w *ehbpAnthropicErrorWriter) finish() {
	if !w.buffering {
		return
	}
	var body struct {
		Type  string `json:"type"`
		Error *struct {
			Type      string `json:"type"`
			Code      string `json:"code"`
			Message   string `json:"message"`
			Retryable *bool  `json:"retryable"`
		} `json:"error"`
	}
	raw := w.buf.Bytes()
	if json.Unmarshal(raw, &body) == nil && body.Type != "error" && body.Error != nil && body.Error.Message != "" {
		w.Header().Del("Content-Length")
		var override []bool
		if body.Error.Retryable != nil {
			override = append(override, *body.Error.Retryable)
		}
		writeAnthropicMessagesError(w.ResponseWriter, w.status, anthropicErrorTypeFromOpenAI(body.Error.Type, body.Error.Code), body.Error.Code, body.Error.Message, override...)
		return
	}
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write(raw)
}
