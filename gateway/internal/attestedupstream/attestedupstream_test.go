package attestedupstream

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func policyBytes(t *testing.T, s string) ([]byte, string) {
	t.Helper()
	sum := sha256.Sum256([]byte(s))
	return []byte(s), hex.EncodeToString(sum[:])
}

const goodPolicy = `{"version":1,"adapter":"test-adapter","models":["m-1"],"config":{"k":"v"}}`

func TestLoadPolicyChecksHashBeforeParsing(t *testing.T) {
	raw, sum := policyBytes(t, goodPolicy)
	p, err := LoadPolicy(raw, sum)
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	if p.SHA256Hex() != sum || !p.AllowsModel("M-1") || p.AllowsModel("m-2") || p.AllowsModel("") {
		t.Fatalf("unexpected policy %+v", p)
	}
	// One changed byte: refused, and the error does not echo content.
	tampered := []byte(strings.Replace(goodPolicy, "m-1", "m-2", 1))
	if _, err := LoadPolicy(tampered, sum); err == nil || strings.Contains(err.Error(), "test-adapter") {
		t.Fatalf("tampered policy: err=%v", err)
	}
	// Not even malformed JSON is parsed when the hash differs.
	if _, err := LoadPolicy([]byte("{"), sum); err == nil || !strings.Contains(err.Error(), "measured sha256") {
		t.Fatalf("hash must be checked first: %v", err)
	}
	if _, err := LoadPolicy(raw, strings.ToUpper(sum)); err == nil {
		t.Fatal("uppercase hash must be refused")
	}
}

func TestLoadPolicyRejectsBadDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"version":       `{"version":2,"adapter":"a","models":["m"],"config":{}}`,
		"no adapter":    `{"version":1,"adapter":"","models":["m"],"config":{}}`,
		"padded":        `{"version":1,"adapter":" a","models":["m"],"config":{}}`,
		"no models":     `{"version":1,"adapter":"a","models":[],"config":{}}`,
		"empty model":   `{"version":1,"adapter":"a","models":[" "],"config":{}}`,
		"config array":  `{"version":1,"adapter":"a","models":["m"],"config":[]}`,
		"no config":     `{"version":1,"adapter":"a","models":["m"]}`,
		"unknown field": `{"version":1,"adapter":"a","models":["m"],"config":{},"x":1}`,
		"trailing":      `{"version":1,"adapter":"a","models":["m"],"config":{}} {}`,
	} {
		raw, sum := policyBytes(t, doc)
		if _, err := LoadPolicy(raw, sum); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type fakeUpstream struct{}

func (fakeUpstream) Do(context.Context, *Request) (*Response, error) {
	return nil, ErrNoAttestedInstance
}

func TestRegistryAndNew(t *testing.T) {
	var gotDeps Deps
	Register("test-adapter", func(cfg json.RawMessage, d Deps) (Upstream, error) {
		gotDeps = d
		return fakeUpstream{}, nil
	})
	defer func() {
		registryMu.Lock()
		delete(registry, "test-adapter")
		registryMu.Unlock()
	}()
	raw, sum := policyBytes(t, goodPolicy)
	p, err := LoadPolicy(raw, sum)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(p, Deps{APIKey: "k"}); err != nil {
		t.Fatalf("New: %v", err)
	}
	if gotDeps.PolicySHA256 != sum || gotDeps.Now == nil || gotDeps.Logger == nil || gotDeps.APIKey != "k" {
		t.Fatalf("deps not filled: %+v", gotDeps)
	}
	p.Adapter = "not-compiled-in"
	if _, err := New(p, Deps{}); err == nil || strings.Contains(err.Error(), "not-compiled-in") {
		t.Fatalf("unknown adapter: %v", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("duplicate Register must panic")
			}
		}()
		Register("test-adapter", func(json.RawMessage, Deps) (Upstream, error) { return nil, nil })
	}()
}

func validEnvelope() Envelope {
	t0 := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	return Envelope{
		Version:      EnvelopeVersion,
		PolicySHA256: strings.Repeat("ab", 32),
		InstanceID:   "inst-1",
		NonceHex:     strings.Repeat("01", 32),
		VerifiedAt:   t0,
		ExpiresAt:    t0.Add(10 * time.Minute),
		CPU:          CPUEvidence{Type: "intel-tdx", QuoteB64: base64.StdEncoding.EncodeToString([]byte("quote")), TCBStatus: "not_appraised"},
		GPU:          []GPUEvidence{{Type: "nvidia-eat", Token: "a.b.c"}},
		Binding:      json.RawMessage(`{"scheme":"x"}`),
	}
}

func TestSealIsDeterministicAndValidated(t *testing.T) {
	a, err := Seal(validEnvelope())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Seal(validEnvelope())
	if a.Digest != b.Digest || a.Digest != sha256.Sum256(a.Bundle) {
		t.Fatal("digest must be sha256 of the bundle and deterministic")
	}
	if d, ok := ParseDigest(a.DigestString()); !ok || d != a.Digest {
		t.Fatal("ParseDigest round trip")
	}
	opened, err := Open(a.Bundle)
	if err != nil || opened.PolicySHA256 != validEnvelope().PolicySHA256 || !opened.ExpiresAt.Equal(validEnvelope().ExpiresAt.UTC()) {
		t.Fatalf("Open of a sealed bundle: %v", err)
	}
	for name, raw := range map[string]string{
		"trailing": string(a.Bundle) + "{}",
		"unknown":  strings.Replace(string(a.Bundle), `{"v":1,`, `{"v":1,"extra":1,`, 1),
		"array":    "[]",
		"dupkey":   strings.Replace(string(a.Bundle), `{"v":1,`, `{"v":1,"v":1,`, 1),
		"casekey":  strings.Replace(string(a.Bundle), `"expires_at":`, `"Expires_At":`, 1),
		"spaced":   string(a.Bundle) + " ",
		"indented": strings.Replace(string(a.Bundle), `{"v":1,`, `{ "v":1,`, 1),
		"empty":    "",
	} {
		if _, err := Open([]byte(raw)); err == nil {
			t.Errorf("Open accepted %s bundle", name)
		}
	}
	revoked := validEnvelope()
	revoked.CPU.TCBStatus = "Revoked"
	if _, err := Seal(revoked); err != nil || TCBAcceptable("Revoked") || TCBAcceptable("OutOfDate") || !TCBAcceptable(TCBNotAppraised) || !TCBAcceptable("UpToDate") {
		t.Fatal("TCB vocabulary")
	}
	unknownTCB := validEnvelope()
	unknownTCB.CPU.TCBStatus = "fine"
	if _, err := Seal(unknownTCB); err == nil {
		t.Fatal("unknown tcb_status sealed")
	}
	withGPU := validEnvelope()
	withGPU.GPU = append(withGPU.GPU, GPUEvidence{Type: "nvidia-eat-gpu", Token: "g.p.u"})
	if _, err := Seal(withGPU); err != nil {
		t.Fatalf("per-GPU token refused: %v", err)
	}
	mut := map[string]func(*Envelope){
		"policy":   func(e *Envelope) { e.PolicySHA256 = "" },
		"inst":     func(e *Envelope) { e.InstanceID = " " },
		"nonce":    func(e *Envelope) { e.NonceHex = "01" },
		"upper":    func(e *Envelope) { e.NonceHex = strings.Repeat("AB", 32) },
		"expiry":   func(e *Envelope) { e.ExpiresAt = e.VerifiedAt },
		"cpu":      func(e *Envelope) { e.CPU.Type = "other" },
		"tcb":      func(e *Envelope) { e.CPU.TCBStatus = "" },
		"ttl":      func(e *Envelope) { e.ExpiresAt = e.VerifiedAt.Add(MaxEvidenceTTL + time.Second) },
		"2overall": func(e *Envelope) { e.GPU = append(e.GPU, GPUEvidence{Type: "nvidia-eat", Token: "x"}) },
		"0overall": func(e *Envelope) { e.GPU = []GPUEvidence{{Type: "nvidia-eat-gpu", Token: "x"}} },
		"quote":    func(e *Envelope) { e.CPU.QuoteB64 = "" },
		"gpu":      func(e *Envelope) { e.GPU = nil },
		"gputype":  func(e *Envelope) { e.GPU[0].Type = "x" },
		"binding":  func(e *Envelope) { e.Binding = json.RawMessage(`[]`) },
	}
	for name, f := range mut {
		e := validEnvelope()
		f(&e)
		if _, err := Seal(e); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestStoreBoundsAndTTL(t *testing.T) {
	now := time.Unix(0, 0)
	s := NewStore(2, 1<<20, time.Minute, func() time.Time { return now })
	mk := func(id string) *Evidence {
		e := validEnvelope()
		e.InstanceID = id
		ev, err := Seal(e)
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	a, b, c := mk("a"), mk("b"), mk("c")
	s.Put(a)
	s.Put(b)
	s.Put(a) // refresh a
	s.Put(c) // evicts b
	if _, ok := s.Get(b.Digest); ok {
		t.Fatal("b should be evicted")
	}
	got, ok := s.Get(a.Digest)
	if !ok || string(got) != string(a.Bundle) {
		t.Fatal("a missing")
	}
	got[0] = 'X'
	if again, _ := s.Get(a.Digest); again[0] == 'X' {
		t.Fatal("Get must return a copy")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := s.Get(c.Digest); ok {
		t.Fatal("expired entry returned")
	}
	small := NewStore(10, len(a.Bundle)+1, time.Minute, nil)
	small.Put(a)
	small.Put(c)
	if _, ok := small.Get(a.Digest); ok {
		t.Fatal("byte bound not enforced")
	}
}

func TestBindingDuplicateKeysRefused(t *testing.T) {
	for raw, ok := range map[string]bool{
		`{"a":1,"b":{"a":2,"c":[{"a":1},{"a":2}]}}`: true,
		`{"a":1,"a":2}`:         false,
		`{"a":1,"A":2}`:         false,
		`{"x":{"k":1,"k":2}}`:   false,
		`{"x":[{"k":1,"K":2}]}`: false,
	} {
		env := validEnvelope()
		env.Binding = json.RawMessage(raw)
		if _, err := Seal(env); (err == nil) != ok {
			t.Errorf("%s: sealed=%v", raw, err == nil)
		}
	}
}
