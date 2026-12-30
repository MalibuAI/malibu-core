package gatedkey

import (
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestHasDuplicateKeys(t *testing.T) {
	dup := []string{
		`{"a":1,"a":2}`,
		`{"a":1,"\u0061":2}`,
		`{"m":[{"role":"user","role":"tool"}]}`,
		`{"x":{"y":{"z":1,"z":2}}}`,
		`{"m":[1,{"a":[{}],"b":2,"b":3}]}`,
		`{"t":1e400,"a":1,"a":2}`,
		`not json`, // fails closed
	}
	for _, b := range dup {
		if !hasDuplicateKeys([]byte(b)) {
			t.Errorf("%s: duplicate not found", b)
		}
	}
	clean := []string{
		`{"a":1,"b":{"a":1},"c":[{"a":1},{"a":2}]}`,
		`{"m":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}],"stream":true}`,
		`[{"a":1},{"a":1}]`,
		`{"t":1e400,"u":[],"v":{}}`,
		`"scalar"`,
	}
	for _, b := range clean {
		if hasDuplicateKeys([]byte(b)) {
			t.Errorf("%s: false duplicate", b)
		}
	}
}

func TestBodyRefusal(t *testing.T) {
	refused := []string{
		`{"model":"m","messages":[{"role":"user","content":"a","content":[{"type":"image_url"}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url"}],"content":"a"}]}`,
		`{"model":"m","temperature":1e400,"messages":[{"role":"user","content":[{"type":"image_url"}],"content":"a"}]}`,
		`{"model":"m","model":"n"}`,
		`{"model":"m","messages":[{"role":"user","content":null}]}`,
		`{"model":"m","messages":[{"role":"user","content":"a","name":1}]}`,
		`{"model":"m","messages":[{"role":"user","content":"a","name":"x"}]}`,
	}
	for _, b := range refused {
		if BodyRefusal([]byte(b)) == "" {
			t.Errorf("%s: allowed", b)
		}
	}
	if msg := BodyRefusal([]byte(`{"model":"m","messages":[{"role":"user","content":"a"}]}`)); msg != "" {
		t.Errorf("plain message refused: %s", msg)
	}
	if !ModelListed(" DeepSeek-V4.1-Flash-1214-Uncensored-TEE ") || ModelListed("other-tee") {
		t.Error("ModelListed")
	}
}

// TEERouterOrigin must match tee-router's listener in the TEE compose
// files, or every listed model would answer 503.
func TestTEERouterOriginMatchesCompose(t *testing.T) {
	u, err := url.Parse(TEERouterOrigin)
	if err != nil || u.Scheme != "http" {
		t.Fatalf("TEERouterOrigin %q", TEERouterOrigin)
	}
	for _, f := range []string{"docker-compose.prod.yaml", "docker-compose.staging.yaml"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "tee", f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "TEE_ROUTER_LISTEN: "+u.Host) {
			t.Errorf("%s: TEE_ROUTER_LISTEN is not %s", f, u.Host)
		}
	}
}

func TestMessageCount(t *testing.T) {
	for in, want := range map[string]int{
		`{}`:                                    0,
		`{"messages":[]}`:                       0,
		`{"messages":[{},{"a":{}}]}`:            2,
		`{"messages":[{"content":"{\"[{"},{}]}`: 2,
		`{"messages":[{"content":"\\"},{}]}`:    2,
		`{"stream_options":{},"messages":[{}]}`: 1,
		`{"a":[[{}]],"messages":[{"b":[{}]}]}`:  1,
	} {
		if got := messageCount([]byte(in)); got != want {
			t.Errorf("messageCount(%s) = %d, want %d", in, got, want)
		}
	}
}

func TestBodyRefusalMessageCount(t *testing.T) {
	msg := func(n int) []byte {
		return []byte(`{"stream":true,"stream_options":{"include_usage":true},"messages":[` + strings.Repeat(`{"role":"user","content":"{}"},`, n-1) + `{"role":"user","content":"hi"}]}`)
	}
	if got := BodyRefusal(msg(MaxMessages)); got != "" {
		t.Errorf("%d messages refused: %s", MaxMessages, got)
	}
	if got := BodyRefusal(msg(MaxMessages + 1)); got == "" || !strings.Contains(got, strconv.Itoa(MaxMessages)) {
		t.Errorf("%d messages: %q", MaxMessages+1, got)
	}
}

// A body with far more keys or elements than an allowed body can hold is
// refused by the byte pass, before it is decoded.
func TestBodyRefusalShapeCaps(t *testing.T) {
	msg := `"messages":[{"role":"user","content":"hi"}]`
	many := func(unit string, n int) string { return strings.Repeat(unit, n) }
	for name, body := range map[string]string{
		"keys in a message": `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"` + many(`,"k":0`, 2*MaxMessages+70) + `}]}`,
		"keys at the top":   `{"model":"m","stream":true,` + msg + many(`,"k":0`, 2*MaxMessages+70) + `}`,
		"null messages":     `{"model":"m","stream":true,"messages":[` + many("null,", 3*MaxMessages+70) + `null]}`,
		"empty arrays":      `{"model":"m","stream":true,"messages":[` + many("[],", 3*MaxMessages+70) + `[]]}`,
		"keys in model":     `{"stream":true,` + msg + `,"model":{"a":0` + many(`,"k":0`, 2*MaxMessages+70) + `}}`,
	} {
		if got := BodyRefusal([]byte(body)); got != "Gated requests may only use the chat fields listed for them" {
			t.Errorf("%s: refusal %q", name, got)
		}
	}
	var b strings.Builder
	b.WriteString(`{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[`)
	for i := 0; i < MaxMessages; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"role":"user","content":"a, b: c"}`)
	}
	b.WriteString(`]}`)
	if got := BodyRefusal([]byte(b.String())); got != "" {
		t.Errorf("512 allowed messages refused: %q", got)
	}
}
