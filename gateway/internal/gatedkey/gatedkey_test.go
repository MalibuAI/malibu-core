package gatedkey

import "testing"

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
	}
	for _, b := range refused {
		if BodyRefusal([]byte(b)) == "" {
			t.Errorf("%s: allowed", b)
		}
	}
	if msg := BodyRefusal([]byte(`{"model":"m","messages":[{"role":"user","content":"a","name":"x"}]}`)); msg != "" {
		t.Errorf("plain message refused: %s", msg)
	}
	if !ModelListed(" DeepSeek-V4.1-Flash-1214-Uncensored-TEE ") || ModelListed("other-tee") {
		t.Error("ModelListed")
	}
}
