package main

import (
	"encoding/json"
	"testing"
)

// The gateway sizes the routed hold to the X-Malibu-Max-Tokens it sends, so
// tee-router must keep every output limit in the sealed body at or below that
// cap and inject it when the body names none.
func TestPrepareUpstreamPayloadOutputCapClampsOrInjects(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		want             map[string]int64 // field -> value; absent fields must stay absent
	}{
		{"chat omitted injects max_tokens", "/v1/chat/completions", `{"model":"m","messages":[]}`, map[string]int64{"max_tokens": 16384}},
		{"chat null limits inject max_tokens", "/v1/chat/completions", `{"model":"m","max_tokens":null,"max_completion_tokens":null,"messages":[]}`, map[string]int64{"max_tokens": 16384}},
		{"chat max_tokens above cap clamps", "/v1/chat/completions", `{"model":"m","max_tokens":65536,"messages":[]}`, map[string]int64{"max_tokens": 16384}},
		{"chat max_completion_tokens above cap clamps", "/v1/chat/completions", `{"model":"m","max_completion_tokens":65536,"messages":[]}`, map[string]int64{"max_completion_tokens": 16384}},
		{"chat both above cap clamp", "/v1/chat/completions", `{"model":"m","max_tokens":50000,"max_completion_tokens":65536,"messages":[]}`, map[string]int64{"max_tokens": 16384, "max_completion_tokens": 16384}},
		{"chat below cap kept", "/v1/chat/completions", `{"model":"m","max_tokens":100,"messages":[]}`, map[string]int64{"max_tokens": 100}},
		{"chat non-integer clamps", "/v1/chat/completions", `{"model":"m","max_tokens":1e9,"messages":[]}`, map[string]int64{"max_tokens": 16384}},
		{"responses omitted injects max_output_tokens", "/v1/responses", `{"model":"m","input":"x"}`, map[string]int64{"max_output_tokens": 16384}},
		{"responses above cap clamps", "/v1/responses", `{"model":"m","input":"x","max_output_tokens":65536}`, map[string]int64{"max_output_tokens": 16384}},
		{"messages omitted injects max_tokens", "/v1/messages", `{"model":"m","messages":[]}`, map[string]int64{"max_tokens": 16384}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, status, code, msg := prepareUpstreamPayload(tc.path, []byte(tc.body), "m", "", 16384, false, false, "")
			if status != 0 {
				t.Fatalf("status=%d code=%s msg=%s", status, code, msg)
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(out, &obj); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
				want, expected := tc.want[field]
				raw, present := obj[field]
				if !expected {
					if present && string(raw) != "null" {
						t.Fatalf("%s=%s, want absent: %s", field, raw, out)
					}
					continue
				}
				var got int64
				if err := json.Unmarshal(raw, &got); err != nil || got != want {
					t.Fatalf("%s=%s, want %d: %s", field, raw, want, out)
				}
			}
		})
	}
}
