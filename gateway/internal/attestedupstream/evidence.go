package attestedupstream

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// EnvelopeVersion is the evidence bundle format version.
const EnvelopeVersion = 1

// MaxBundleBytes bounds one serialized evidence bundle.
const MaxBundleBytes = 1 << 20

// MaxEvidenceTTL bounds how long one instance verification may be reused
// (expires_at - verified_at). tee-router enforces it, whatever the adapter.
const MaxEvidenceTTL = 30 * time.Minute

// DigestPrefix prefixes the evidence digest wherever it is written.
const DigestPrefix = "sha256:"

// Envelope is the evidence for one backend instance verification, in the form
// returned to clients. Field order is the serialization order.
type Envelope struct {
	Version      int    `json:"v"`
	PolicySHA256 string `json:"policy_sha256"`
	// InstanceID is the backend's id for the verified instance.
	InstanceID string `json:"instance_id"`
	// NonceHex is the fresh 32-byte nonce tee-router chose for this
	// verification, as 64 lowercase hex characters.
	NonceHex   string        `json:"nonce"`
	VerifiedAt time.Time     `json:"verified_at"`
	ExpiresAt  time.Time     `json:"expires_at"`
	CPU        CPUEvidence   `json:"cpu"`
	GPU        []GPUEvidence `json:"gpu"`
	// Binding is adapter-defined: how the quote's report_data commits to the
	// nonce and to the key the prompt was encrypted to, with the inputs a
	// verifier needs to recompute it. A JSON object.
	Binding json.RawMessage `json:"binding"`
}

// CPUEvidence is the CPU TEE quote. Type is "intel-tdx".
//
// TCBStatus says whether the adapter appraised the platform TCB (PCS TCB
// info, PCK CRL, advisories): "not_appraised", or the appraised status
// (e.g. "UpToDate", "OutOfDate"). A verifier must appraise TCB itself when
// it is "not_appraised". EventLog is the optional event log a verifier
// replays into the RTMRs (needed when an RTMR carries per-instance events).
type CPUEvidence struct {
	Type      string `json:"type"`
	QuoteB64  string `json:"quote"`
	TCBStatus string `json:"tcb_status"`
	EventLog  string `json:"event_log,omitempty"`
}

// GPUEvidence is one GPU attestation result. Type is "nvidia-eat" for the
// overall NVIDIA attestation token (JWT) appraised against the envelope nonce
// binding, or "nvidia-eat-gpu" for one per-GPU detached token.
type GPUEvidence struct {
	Type  string `json:"type"`
	Token string `json:"token"`
}

// Evidence is a sealed Envelope: its exact bytes and their SHA-256. Clients
// fetch the bytes by digest and check the hash themselves, so no party that
// relays them can substitute other evidence.
//
// tee-router never trusts how an adapter built an Evidence: it re-parses and
// re-validates Bundle with Open before using it.
type Evidence struct {
	Bundle []byte
	Digest [32]byte
}

// TCBNotAppraised is the cpu.tcb_status of an adapter that does not appraise
// the platform TCB. Any other value is an Intel PCS TCB status.
const TCBNotAppraised = "not_appraised"

var tcbStatuses = map[string]bool{
	TCBNotAppraised:                     true,
	"UpToDate":                          true,
	"SWHardeningNeeded":                 true,
	"ConfigurationNeeded":               true,
	"ConfigurationAndSWHardeningNeeded": true,
	"OutOfDate":                         true,
	"OutOfDateConfigurationNeeded":      true,
	"Revoked":                           true,
}

// TCBAcceptable reports whether a platform with this status may be served:
// anything known except a revoked or out-of-date platform.
func TCBAcceptable(status string) bool {
	return tcbStatuses[status] && status != "Revoked" && !strings.HasPrefix(status, "OutOfDate")
}

// DigestString returns "sha256:<hex>".
func (e *Evidence) DigestString() string { return DigestPrefix + hex.EncodeToString(e.Digest[:]) }

// Seal validates env and serializes it.
func Seal(env Envelope) (*Evidence, error) {
	env.VerifiedAt = env.VerifiedAt.UTC()
	env.ExpiresAt = env.ExpiresAt.UTC()
	if err := validateEnvelope(&env); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("evidence: %w", err)
	}
	if len(raw) > MaxBundleBytes {
		return nil, fmt.Errorf("evidence: bundle exceeds %d bytes", MaxBundleBytes)
	}
	return &Evidence{Bundle: raw, Digest: sha256.Sum256(raw)}, nil
}

// Open strictly parses and validates a bundle: one JSON object, no unknown
// fields, no trailing data, every Seal rule. tee-router uses it so what it
// enforces comes from the bytes it serves, not from how the adapter built them.
func Open(bundle []byte) (*Envelope, error) {
	if len(bundle) == 0 || len(bundle) > MaxBundleBytes {
		return nil, errors.New("evidence: bundle empty or too large")
	}
	dec := json.NewDecoder(bytes.NewReader(bundle))
	dec.DisallowUnknownFields()
	var env Envelope
	if err := dec.Decode(&env); err != nil {
		return nil, fmt.Errorf("evidence: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("evidence: trailing data after bundle")
	}
	if err := validateEnvelope(&env); err != nil {
		return nil, err
	}
	// Byte-exact: the bundle must be what Seal writes for these values, so a
	// case-variant or duplicate key, reordering or extra whitespace cannot
	// make another JSON reader see different values from the ones checked.
	canon, err := json.Marshal(env)
	if err != nil || !bytes.Equal(canon, bundle) {
		return nil, errors.New("evidence: bundle is not in canonical form")
	}
	return &env, nil
}

func validateEnvelope(env *Envelope) error {
	if env.Version != EnvelopeVersion {
		return fmt.Errorf("evidence: version must be %d", EnvelopeVersion)
	}
	if _, err := ParsePolicySHA256(env.PolicySHA256); err != nil {
		return errors.New("evidence: policy_sha256 is required")
	}
	if strings.TrimSpace(env.InstanceID) == "" {
		return errors.New("evidence: instance_id is required")
	}
	if n, err := hex.DecodeString(env.NonceHex); err != nil || len(n) != 32 || strings.ToLower(env.NonceHex) != env.NonceHex {
		return errors.New("evidence: nonce must be 32 bytes as lowercase hex")
	}
	if env.VerifiedAt.IsZero() || !env.ExpiresAt.After(env.VerifiedAt) {
		return errors.New("evidence: verified_at and a later expires_at are required")
	}
	if env.CPU.Type != "intel-tdx" {
		return errors.New("evidence: cpu.type must be intel-tdx")
	}
	if !tcbStatuses[env.CPU.TCBStatus] {
		return errors.New("evidence: cpu.tcb_status must be \"not_appraised\" or an Intel PCS TCB status")
	}
	if env.ExpiresAt.Sub(env.VerifiedAt) > MaxEvidenceTTL {
		return fmt.Errorf("evidence: expires_at - verified_at exceeds %s", MaxEvidenceTTL)
	}
	if q, err := base64.StdEncoding.DecodeString(env.CPU.QuoteB64); err != nil || len(q) == 0 {
		return errors.New("evidence: cpu.quote must be non-empty standard base64")
	}
	if len(env.GPU) == 0 {
		return errors.New("evidence: at least one gpu evidence entry is required")
	}
	overall := 0
	for i, g := range env.GPU {
		if (g.Type != "nvidia-eat" && g.Type != "nvidia-eat-gpu") || strings.TrimSpace(g.Token) == "" {
			return fmt.Errorf("evidence: gpu[%d] must be a non-empty nvidia-eat or nvidia-eat-gpu token", i)
		}
		if g.Type == "nvidia-eat" {
			overall++
		}
	}
	if overall != 1 {
		return errors.New("evidence: exactly one overall nvidia-eat token is required")
	}
	b := bytes.TrimSpace(env.Binding)
	if len(b) == 0 || b[0] != '{' || !json.Valid(b) {
		return errors.New("evidence: binding must be a JSON object")
	}
	if err := checkNoDuplicateKeys(b); err != nil {
		return err
	}
	return nil
}

// ParseDigest parses a digest written as 64 lowercase hex, with or without
// the "sha256:" prefix.
func ParseDigest(s string) ([32]byte, bool) {
	var out [32]byte
	s = strings.TrimPrefix(s, DigestPrefix)
	if len(s) != 64 || strings.ToLower(s) != s {
		return out, false
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return out, false
	}
	copy(out[:], b)
	return out, true
}

// Store keeps recently served evidence bundles so clients can fetch them by
// digest. It is bounded by entry count, total bytes and age.
type Store struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int
	ttl      time.Duration
	now      func() time.Time
	bytes    int
	order    *list.List // front = most recently stored
	items    map[[32]byte]*list.Element
}

type storeEntry struct {
	digest [32]byte
	bundle []byte
	stored time.Time
}

// NewStore returns a Store. now may be nil.
func NewStore(maxItems, maxBytes int, ttl time.Duration, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{maxItems: maxItems, maxBytes: maxBytes, ttl: ttl, now: now, order: list.New(), items: map[[32]byte]*list.Element{}}
}

// Put records ev. Storing the same digest again refreshes its age.
func (s *Store) Put(ev *Evidence) {
	if s == nil || ev == nil || len(ev.Bundle) > s.maxBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if el, ok := s.items[ev.Digest]; ok {
		el.Value.(*storeEntry).stored = now
		s.order.MoveToFront(el)
		return
	}
	cp := append([]byte(nil), ev.Bundle...)
	s.items[ev.Digest] = s.order.PushFront(&storeEntry{digest: ev.Digest, bundle: cp, stored: now})
	s.bytes += len(cp)
	for s.order.Len() > s.maxItems || s.bytes > s.maxBytes {
		s.removeLocked(s.order.Back())
	}
}

// Get returns a copy of the bundle with digest d, if it is still held.
func (s *Store) Get(d [32]byte) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[d]
	if !ok {
		return nil, false
	}
	e := el.Value.(*storeEntry)
	if s.now().Sub(e.stored) > s.ttl {
		s.removeLocked(el)
		return nil, false
	}
	return append([]byte(nil), e.bundle...), true
}

func (s *Store) removeLocked(el *list.Element) {
	if el == nil {
		return
	}
	e := el.Value.(*storeEntry)
	s.order.Remove(el)
	delete(s.items, e.digest)
	s.bytes -= len(e.bundle)
}

// checkNoDuplicateKeys refuses a JSON value in which any object, at any
// depth, repeats a key, including under Unicode case folding: readers
// disagree on which duplicate wins.
func checkNoDuplicateKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		obj  bool
		keys map[string]struct{}
		key  bool // next token in an object is a key
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.New("evidence: binding is not valid JSON")
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.obj && top.key {
			if d, ok := tok.(json.Delim); ok && d == '}' {
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].obj {
					stack[len(stack)-1].key = true
				}
				continue
			}
			k, _ := tok.(string)
			// Fold as encoding/json matches names case-insensitively.
			folded := strings.ToUpper(strings.ToLower(k))
			if _, dup := top.keys[folded]; dup {
				return errors.New("evidence: binding repeats a key")
			}
			top.keys[folded] = struct{}{}
			top.key = false
			continue
		}
		switch d := tok.(type) {
		case json.Delim:
			switch d {
			case '{':
				stack = append(stack, &frame{obj: true, keys: map[string]struct{}{}, key: true})
				continue
			case '[':
				stack = append(stack, &frame{})
				continue
			default: // '}' handled above; ']'
				stack = stack[:len(stack)-1]
			}
		}
		// A value was completed: the enclosing object expects a key next.
		if len(stack) > 0 && stack[len(stack)-1].obj {
			stack[len(stack)-1].key = true
		}
	}
}
