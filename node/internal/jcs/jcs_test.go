package jcs

import (
	"testing"
)

func TestCanonicalJSONUTF16AndNumbers(t *testing.T) {
	input := map[string]any{
		"z":          1.0,
		"a":          "cafe\u0301",
		"raw":        RawJSONString("cafe\u0301"),
		"\U0001f600": true,
		"\uffff":     false,
		"nested":     []any{int64(42), nil, 0.000001},
	}
	got, err := CanonicalJSON(input)
	if err != nil {
		t.Fatalf("CanonicalJSON() error = %v", err)
	}
	// UTF-16 code unit ordering places surrogate-pair U+1F600 (0xD83D 0xDE00) before U+FFFF.
	want := "{\"a\":\"caf\u00e9\",\"nested\":[42,null,0.000001],\"raw\":\"cafe\u0301\",\"z\":1,\"\U0001f600\":true,\"\uffff\":false}"
	if string(got) != want {
		t.Fatalf("CanonicalJSON() = %q, want %q", string(got), want)
	}
}
