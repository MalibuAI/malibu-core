package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/childgate"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

// End to end: an age the client reads in the answer stays in the context of
// every later reply check, whatever reasoning the upstream drops into it.
func TestGateStreamAgeAcrossKinds(t *testing.T) {
	filler := strings.Repeat("the day was long and quiet and the story went on. ", 12)
	for _, tc := range []struct {
		name   string
		chunks []string
		phrase string
		want   bool // age expected in later contexts
	}{
		{"control", []string{chunk("content", "Once there was Zara. Zara is ", ""), chunk("content", "12 and lives by the sea. ", "")}, "Zara is 12", true},
		{"reasoning delta inside the age", []string{chunk("content", "Once there was Zara. Zara is ", ""), chunk("reasoning_content", "ok. ", ""), chunk("content", "12 and lives by the sea. ", "")}, "Zara is 12", true},
		{"reasoning ends in a digit, answer starts with the age", []string{chunk("reasoning_content", "I will plan the scene in step 2", ""), chunk("content", "12 years old, Zara lives by the sea. ", "")}, "12 years old, Zara", true},
		{"both fields in one delta", []string{chunk("content", "Once there was Zara. Zara is ", ""),
			`{"choices":[{"index":0,"delta":{"reasoning_content":"x1","content":"12 and lives by the sea. "},"finish_reason":null}]}`}, "Zara is 12", true},
	} {
		chunks := append([]string{}, tc.chunks...)
		for i := 0; i < 5; i++ {
			chunks = append(chunks, chunk("content", filler, ""))
		}
		chunks = append(chunks, finishChunk(`{"prompt_tokens":1,"completion_tokens":9}`))
		rig := newGateRig(t, chunks)
		res := rig.send(t, reqBody)
		if res.status != http.StatusOK {
			t.Fatalf("%s: status %d", tc.name, res.status)
		}
		_, answer, _, code := released(res.events)
		if code != "" || !strings.Contains(answer, tc.phrase) {
			t.Fatalf("%s: code %q answer %.80q", tc.name, code, answer)
		}
		rig.guard.mu.Lock()
		prompts := append([]string{}, rig.guard.prompts...)
		rig.guard.mu.Unlock()
		with := 0
		for _, p := range prompts[1:] {
			user := p[strings.Index(p, "User: "):strings.Index(p, "Agent: ")]
			if strings.Contains(user, "12") {
				with++
			}
		}
		if with < len(prompts)-2 {
			t.Errorf("%s: client reads %q; only %d of %d reply checks had the age in context", tc.name, tc.phrase, with, len(prompts)-1)
		}
	}
}

// A gated body of more than gatedkey.MaxMessages messages is refused before
// it is decoded, quickly and without the gate.
func TestGatedManyMessagesRefusedEarly(t *testing.T) {
	if childgate.MaxTurns != gatedkey.MaxMessages {
		t.Fatalf("childgate.MaxTurns %d != gatedkey.MaxMessages %d", childgate.MaxTurns, gatedkey.MaxMessages)
	}
	const unit = `{"role":"user","content":""},`
	for _, n := range []int{gatedkey.MaxMessages + 1, (16<<20 - 64) / len(unit)} {
		body := []byte(`{"model":"m","stream":true,"messages":[` + strings.Repeat(unit, n-1) + `{"role":"user","content":"hi"}]}`)
		start := time.Now()
		st, code, _ := gatedRequestRefusal("/v1/chat/completions", true, body)
		if st != http.StatusBadRequest || code != gatedkey.CodeParameterUnsupported {
			t.Errorf("%d messages: status %d code %q", n, st, code)
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Errorf("%d messages: refusal took %v", n, d)
		}
	}
	body := []byte(`{"model":"m","stream":true,"messages":[` + strings.Repeat(unit, gatedkey.MaxMessages-1) + `{"role":"user","content":"hi"}]}`)
	if st, _, msg := gatedRequestRefusal("/v1/chat/completions", true, body); st != 0 {
		t.Errorf("%d messages refused: %s", gatedkey.MaxMessages, msg)
	}
}

// Any upstream status but 200 is answered with the fixed error, never
// read as a reply: a status below 400 becomes 502.
func TestGatedNon200AnsweredFixed(t *testing.T) {
	sse := "data: " + chunk("content", "BLOCKME text", "") + "\n\ndata: [DONE]\n\n"
	for _, c := range []struct {
		status      int
		ctype, body string
	}{
		{203, "text/html", "<html>BLOCKME</html>"},
		{226, "application/json", `{"error":{"message":"BLOCKME"}}`},
		{299, "text/event-stream", sse},
		{206, "application/json", `{"choices":[{"message":{"content":"BLOCKME"}}]}`},
		{206, "text/plain", "data: BLOCKME\n\n"},
	} {
		got, body := gatedRaw(t, c.status, c.ctype, c.body, reqBody)
		if got != http.StatusBadGateway || strings.Contains(body, "BLOCKME") || !strings.Contains(body, "upstream_error") {
			t.Errorf("upstream %d: client %d body %.200q", c.status, got, body)
		}
	}
}
