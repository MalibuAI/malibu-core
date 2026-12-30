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
