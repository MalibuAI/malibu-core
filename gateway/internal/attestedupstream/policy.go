// Package attestedupstream is tee-router's generic interface to an inference
// backend that runs in a hardware TEE and proves it before every use.
//
// The public tree holds only this interface. A backend adapter registers
// itself with Register from a package that is compiled into a separately
// built tee-router image; the public image registers none, so a public build
// configured with an upstream policy refuses to start.
//
// Cryptographic verification is the adapter's job: it checks the TDX quote,
// the GPU attestation tokens and the binding to the instance's keys before it
// returns an Evidence. tee-router re-checks only what this package can see
// without the adapter (canonical bytes, policy hash, expiry, the reuse bound
// and the TCB status vocabulary); it does not re-verify the quote or tokens.
// A verifier of the served evidence must verify them itself.
//
// The backend's identity, address and measurement allowlist live in the
// upstream policy, a JSON document delivered as an encrypted env value. The
// measured compose file carries the policy's SHA-256 as a literal value, and
// tee-router refuses to start unless the delivered policy hashes to it. The
// compose hash therefore commits to the policy without publishing it: anyone
// given the policy can hash it and compare.
package attestedupstream

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// PolicyVersion is the only policy document version this build accepts.
const PolicyVersion = 1

// MaxPolicyBytes bounds the decoded policy document.
const MaxPolicyBytes = 1 << 20

// Policy is a parsed upstream policy. SHA256 is the hash of the exact bytes
// it was parsed from; it is the value the compose file commits to.
type Policy struct {
	Version int `json:"version"`
	// Adapter names the registered adapter that serves this policy.
	Adapter string `json:"adapter"`
	// Models lists the model names (as sent to the backend, case-insensitive)
	// this upstream may serve. A request for any other model is refused.
	Models []string `json:"models"`
	// Config is the adapter's own configuration: backend identity, address,
	// measurement allowlist. It must not hold credentials; those arrive in
	// separate env values (see Deps.APIKey) so the policy can be shared with
	// verifiers.
	Config json.RawMessage `json:"config"`

	SHA256 [32]byte `json:"-"`
}

// SHA256Hex returns the policy hash as lowercase hex.
func (p *Policy) SHA256Hex() string { return hex.EncodeToString(p.SHA256[:]) }

// AllowsModel reports whether model is listed in the policy.
func (p *Policy) AllowsModel(model string) bool {
	_, ok := p.CanonicalModel(model)
	return ok
}

// CanonicalModel returns the policy's own spelling of model (matched
// case-insensitively), so the backend always receives that spelling.
func (p *Policy) CanonicalModel(model string) (string, bool) {
	m := strings.TrimSpace(model)
	if m == "" {
		return "", false
	}
	for _, allowed := range p.Models {
		if strings.EqualFold(allowed, m) {
			return allowed, true
		}
	}
	return "", false
}

// ParsePolicySHA256 parses a 64-character lowercase hex SHA-256.
func ParsePolicySHA256(s string) ([32]byte, error) {
	var out [32]byte
	if len(s) != 64 || strings.ToLower(s) != s {
		return out, errors.New("upstream policy sha256 must be 64 lowercase hex characters")
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return out, errors.New("upstream policy sha256 must be 64 lowercase hex characters")
	}
	copy(out[:], b)
	return out, nil
}

// LoadPolicy checks raw against wantSHA256 (64 lowercase hex) and parses it.
// The hash is checked before the document is parsed, so a policy that does
// not match the measured commitment is never interpreted.
func LoadPolicy(raw []byte, wantSHA256 string) (*Policy, error) {
	want, err := ParsePolicySHA256(wantSHA256)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("upstream policy is empty")
	}
	if len(raw) > MaxPolicyBytes {
		return nil, fmt.Errorf("upstream policy exceeds %d bytes", MaxPolicyBytes)
	}
	got := sha256.Sum256(raw)
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		return nil, errors.New("upstream policy does not match its measured sha256")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Policy
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("upstream policy: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("upstream policy: trailing data after the JSON object")
	}
	if p.Version != PolicyVersion {
		return nil, fmt.Errorf("upstream policy: version must be %d", PolicyVersion)
	}
	if strings.TrimSpace(p.Adapter) == "" || p.Adapter != strings.TrimSpace(p.Adapter) {
		return nil, errors.New("upstream policy: adapter is required")
	}
	if len(p.Models) == 0 {
		return nil, errors.New("upstream policy: models must list at least one model")
	}
	for i, m := range p.Models {
		if strings.TrimSpace(m) == "" || m != strings.TrimSpace(m) {
			return nil, fmt.Errorf("upstream policy: models[%d] is empty or padded", i)
		}
	}
	trimmed := bytes.TrimSpace(p.Config)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("upstream policy: config must be a JSON object")
	}
	p.SHA256 = got
	return &p, nil
}
