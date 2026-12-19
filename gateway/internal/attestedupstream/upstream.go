package attestedupstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"
)

// ErrNoAttestedInstance is returned (wrapped) when no backend instance passed
// verification. Nothing was sent to the backend.
var ErrNoAttestedInstance = errors.New("attestedupstream: no backend instance passed attestation")

// ErrRequestRefused is returned (wrapped) when the adapter refuses the
// request itself as malformed for this upstream. tee-router answers 400, so a
// buyer-shaped refusal never counts as a backend failure. An adapter SHOULD
// refuse before discovery or attestation; a Response with a 400 status is
// equivalent.
var ErrRequestRefused = errors.New("attestedupstream: request refused by the upstream adapter")

// ErrResponseTooLarge is returned (wrapped) when the backend's response
// exceeds the adapter's size limit. The size follows from the request
// (max_tokens, logprobs), so tee-router answers 413 and it never counts as a
// backend failure.
var ErrResponseTooLarge = errors.New("attestedupstream: response exceeds the size limit")

// Request is one inference request, already prepared by tee-router.
type Request struct {
	// Path is the OpenAI-compatible path, e.g. /v1/chat/completions.
	Path string
	// Model is the model name in Body.
	Model string
	// Body is the plaintext JSON request. The adapter must send it only
	// encrypted to a key that the instance's attestation binds, and must not
	// retain it after Do returns.
	Body   []byte
	Stream bool
	// RequestID is the gateway request id, for the adapter's logs only.
	RequestID string
}

// Response is the backend's answer. Body is plaintext (the adapter decrypts
// it) and must be closed by the caller. Header carries at least Content-Type.
//
// Evidence is the verification that let the prompt be sent. A Response with
// StatusCode < 400 and no Evidence is a contract violation, and tee-router
// treats it as a failure.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser
	Evidence   *Evidence
}

// Upstream sends requests to attested backend instances.
//
// Do must fail closed: when no instance verifies, it returns an error wrapping
// ErrNoAttestedInstance and sends nothing. Verified instances may be cached for
// a short time; Evidence then repeats until re-verification.
type Upstream interface {
	Do(ctx context.Context, req *Request) (*Response, error)
}

// Deps are tee-router's inputs to an adapter.
type Deps struct {
	// HTTP is the outbound client. Adapters must use it (or a clone of its
	// transport) so tee-router's egress settings apply.
	HTTP *http.Client
	// APIKey is the backend credential. It is not part of the policy.
	APIKey string
	// PolicySHA256 is the hex hash of the loaded policy; adapters put it in
	// every Envelope.
	PolicySHA256 string
	Logger       *slog.Logger
	Now          func() time.Time
}

// Factory builds an Upstream from the policy's adapter config.
type Factory func(config json.RawMessage, deps Deps) (Upstream, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{}
)

// Register makes an adapter available under name. It panics on an empty name,
// a nil factory or a duplicate, since registration happens in init.
func Register(name string, f Factory) {
	if name == "" || f == nil {
		panic("attestedupstream: Register needs a name and a factory")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[name]; dup {
		panic("attestedupstream: adapter registered twice: " + name)
	}
	registry[name] = f
}

// Registered returns the names of the compiled-in adapters, sorted.
func Registered() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// New builds the Upstream named by p.Adapter.
func New(p *Policy, deps Deps) (Upstream, error) {
	if p == nil {
		return nil, errors.New("attestedupstream: policy is required")
	}
	registryMu.RLock()
	f, ok := registry[p.Adapter]
	registryMu.RUnlock()
	if !ok {
		// The adapter name comes from the private policy; do not echo it.
		return nil, errors.New("attestedupstream: the policy's adapter is not compiled into this build")
	}
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	deps.PolicySHA256 = p.SHA256Hex()
	u, err := f(p.Config, deps)
	if err != nil {
		return nil, fmt.Errorf("attestedupstream: adapter config: %w", err)
	}
	if u == nil {
		return nil, errors.New("attestedupstream: adapter returned no upstream")
	}
	return u, nil
}
