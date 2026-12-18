package ehbp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	maxProblemDetailsBytes = 64 << 10
	defaultDiscoveryTTL    = 10 * time.Second
)

type preservingReadCloser struct {
	io.Reader
	io.Closer
}

type tokenOwningReadCloser struct {
	io.ReadCloser
	onComplete func()
	onError    func()
	once       sync.Once
}

func (r *tokenOwningReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err == io.EOF {
		r.once.Do(r.onComplete)
	} else if err != nil {
		r.once.Do(r.onError)
	}
	return n, err
}

func (r *tokenOwningReadCloser) Close() error {
	r.once.Do(r.onComplete)
	return r.ReadCloser.Close()
}

// Transport implements http.RoundTripper to transparently encrypt/decrypt HTTP bodies via EHBP.
type Transport struct {
	httpClient *http.Client
	origin     *url.URL
	keysQuery  string

	mu                       sync.Mutex
	serverIdentity           *Identity
	lastSessionRecoveryToken *SessionRecoveryToken
	requestGeneration        uint64
}

var _ http.RoundTripper = (*Transport)(nil)

// Option configures a Transport.
type Option func(*Transport)

// WithHTTPClient customizes the underlying HTTP client used for key discovery and round-trips.
func WithHTTPClient(c *http.Client) Option {
	return func(t *Transport) {
		if c != nil {
			t.httpClient = c
		}
	}
}

// WithKeysQuery appends a raw query string (e.g. "model=deepseek-v4.1-flash-1214-uncensored-tee")
// when fetching /.well-known/hpke-keys.
func WithKeysQuery(rawQuery string) Option {
	return func(t *Transport) {
		t.keysQuery = strings.TrimPrefix(rawQuery, "?")
	}
}

func applyOptions(t *Transport, opts []Option) {
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
}

// NewTransport creates a Transport and discovers the server's public key from /.well-known/hpke-keys.
func NewTransport(server string, opts ...Option) (*Transport, error) {
	origin, err := parseOrigin(server)
	if err != nil {
		return nil, err
	}
	t := &Transport{
		httpClient: &http.Client{Timeout: defaultDiscoveryTTL},
		origin:     origin,
	}
	applyOptions(t, opts)
	if err := t.SyncServerPublicKey(); err != nil {
		return nil, err
	}
	return t, nil
}

// NewTransportWithConfig creates a Transport from pre-fetched RFC 9458 key configuration bytes.
func NewTransportWithConfig(server string, hpkeConfig []byte, opts ...Option) (*Transport, error) {
	origin, err := parseOrigin(server)
	if err != nil {
		return nil, err
	}
	id, err := UnmarshalPublicConfig(hpkeConfig)
	if err != nil {
		return nil, err
	}
	t := &Transport{
		serverIdentity: id,
		httpClient:     &http.Client{Timeout: defaultDiscoveryTTL},
		origin:         origin,
	}
	applyOptions(t, opts)
	return t, nil
}

// NewTransportWithIdentity creates a Transport pinned directly to a known Identity.
func NewTransportWithIdentity(serverIdentity *Identity, opts ...Option) (*Transport, error) {
	if serverIdentity == nil || serverIdentity.pk == nil {
		return nil, Errorf(InvalidInput, "server identity is required")
	}
	t := &Transport{
		serverIdentity: serverIdentity,
		httpClient:     &http.Client{Timeout: defaultDiscoveryTTL},
	}
	applyOptions(t, opts)
	return t, nil
}

func parseOrigin(server string) (*url.URL, error) {
	u, err := url.Parse(server)
	if err != nil {
		return nil, Errorf(InvalidInput, "parse server URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, Errorf(InvalidInput, "base URL must include an HTTP origin")
	}
	if u.User != nil {
		return nil, Errorf(InvalidInput, "base URL must not include credentials")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		portOf(a) == portOf(b)
}

func isKeysContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return strings.EqualFold(strings.TrimSpace(contentType), KeysMediaType)
	}
	return strings.EqualFold(mediaType, KeysMediaType)
}

func isProblemJSONContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return strings.HasPrefix(strings.ToLower(contentType), ProblemJSONMediaType)
	}
	return strings.EqualFold(mediaType, ProblemJSONMediaType)
}

// SyncServerPublicKey fetches /.well-known/hpke-keys from the configured origin (bounded & redirect-checked).
func (t *Transport) SyncServerPublicKey() error {
	if t.origin == nil {
		return Errorf(InvalidInput, "cannot sync public key without origin")
	}
	keysURL := &url.URL{
		Scheme:   t.origin.Scheme,
		Host:     t.origin.Host,
		Path:     KeysPath,
		RawQuery: t.keysQuery,
	}
	req, err := http.NewRequest(http.MethodGet, keysURL.String(), nil)
	if err != nil {
		return Errorf(InvalidInput, "build key discovery request: %w", err)
	}

	client := *t.httpClient
	if client.Timeout <= 0 {
		client.Timeout = defaultDiscoveryTTL
	}
	// Disallow cross-origin redirects on key discovery.
	origCheckRedirect := client.CheckRedirect
	client.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if r.URL != nil && !sameOrigin(t.origin, r.URL) {
			return Errorf(UnexpectedRedirect, "cross-origin redirect during key discovery")
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(r, via)
		}
		if len(via) >= 5 {
			return Errorf(UnexpectedRedirect, "too many redirects during key discovery")
		}
		return nil
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch server public key: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return Errorf(InvalidKeyConfig, "key discovery returned status %d", resp.StatusCode)
	}
	if !isKeysContentType(resp.Header.Get("Content-Type")) {
		return Errorf(InvalidKeyConfig, "invalid key discovery content type: %s", resp.Header.Get("Content-Type"))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxDiscoveryBytes+1))
	if err != nil {
		return fmt.Errorf("read key discovery body: %w", err)
	}
	if int64(len(raw)) > MaxDiscoveryBytes {
		return Errorf(InvalidKeyConfig, "key discovery response exceeded %d bytes", MaxDiscoveryBytes)
	}
	id, err := UnmarshalPublicConfig(raw)
	if err != nil {
		return err
	}

	t.mu.Lock()
	t.serverIdentity = id
	t.mu.Unlock()
	return nil
}

func (t *Transport) ServerIdentity() *Identity {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.serverIdentity
}

func (t *Transport) GetSessionRecoveryToken() *SessionRecoveryToken {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastSessionRecoveryToken
}

func (t *Transport) setToken(generation uint64, token *SessionRecoveryToken) {
	t.mu.Lock()
	if t.requestGeneration == generation {
		if t.lastSessionRecoveryToken != nil && t.lastSessionRecoveryToken != token {
			t.lastSessionRecoveryToken.Zeroize()
		}
		t.lastSessionRecoveryToken = token
	}
	t.mu.Unlock()
}

func (t *Transport) validateRequest(req *http.Request) error {
	if req == nil || req.URL == nil {
		return Errorf(InvalidInput, "request has no URL")
	}
	if req.URL.User != nil {
		return Errorf(InvalidInput, "request URL must not include credentials")
	}
	if t.origin != nil && !sameOrigin(t.origin, req.URL) {
		return Errorf(InvalidInput, "request URL must match configured origin %s", t.origin)
	}
	for name := range req.Header {
		if IsReservedHeaderName(name) {
			return Errorf(InvalidInput, "reserved protocol header cannot be set by callers: %s", name)
		}
	}
	return nil
}

func (t *Transport) roundTripper() http.RoundTripper {
	if t.httpClient != nil && t.httpClient.Transport != nil {
		return t.httpClient.Transport
	}
	return http.DefaultTransport
}

func isKeyConfigMismatchResponse(resp *http.Response) (bool, string, error) {
	if resp.StatusCode != http.StatusUnprocessableEntity {
		return false, "", nil
	}
	if !isProblemJSONContentType(resp.Header.Get("Content-Type")) {
		return false, "", nil
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxProblemDetailsBytes+1))
	if err != nil {
		return false, "", fmt.Errorf("read problem response: %w", err)
	}
	if len(bodyBytes) > maxProblemDetailsBytes {
		resp.Body = &preservingReadCloser{
			Reader: io.MultiReader(bytes.NewReader(bodyBytes), resp.Body),
			Closer: resp.Body,
		}
		return false, "", nil
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	resp.ContentLength = int64(len(bodyBytes))

	var problem problemDetails
	if err := json.Unmarshal(bodyBytes, &problem); err != nil {
		return false, "", nil
	}
	if problem.Type != KeyConfigProblemType {
		return false, "", nil
	}
	return true, problem.Title, nil
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.validateRequest(req); err != nil {
		return nil, err
	}
	serverID := t.ServerIdentity()
	if serverID == nil {
		return nil, Errorf(InvalidKeyConfig, "server identity not initialized")
	}

	t.mu.Lock()
	t.requestGeneration++
	generation := t.requestGeneration
	t.lastSessionRecoveryToken = nil
	t.mu.Unlock()

	newReq := req.Clone(req.Context())
	newReq.RequestURI = ""
	newReq.Host = ""

	reqCtx, err := serverID.EncryptRequestWithContext(newReq)
	if err != nil {
		return nil, fmt.Errorf("encrypt request: %w", err)
	}

	var token *SessionRecoveryToken
	if reqCtx != nil {
		token, err = ExtractSessionRecoveryToken(reqCtx)
		if err != nil {
			return nil, fmt.Errorf("extract session recovery token: %w", err)
		}
		t.setToken(generation, token)
	}

	resp, err := t.roundTripper().RoundTrip(newReq)
	if err != nil {
		t.setToken(generation, nil)
		return nil, err
	}

	if reqCtx != nil {
		rekey, title, checkErr := isKeyConfigMismatchResponse(resp)
		if checkErr != nil {
			_ = resp.Body.Close()
			t.setToken(generation, nil)
			return nil, checkErr
		}
		if rekey {
			_ = resp.Body.Close()
			t.setToken(generation, nil)
			if title == "" {
				title = "key configuration mismatch"
			}
			return nil, NewKeyConfigError(Errorf(KeyConfigMismatch, "%s", title))
		}
		if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
			_ = resp.Body.Close()
			t.setToken(generation, nil)
			return nil, Errorf(UnexpectedRedirect, "status %d in response to encrypted request", resp.StatusCode)
		}
		if resp.Header.Get(ResponseNonceHeader) == "" && resp.StatusCode >= http.StatusBadRequest {
			t.setToken(generation, nil)
			return resp, nil
		}
		if err := DecryptResponseWithToken(resp, token); err != nil {
			_ = resp.Body.Close()
			t.setToken(generation, nil)
			return nil, err
		}
		if decReader, ok := resp.Body.(*DerivedStreamingDecryptReader); ok {
			decReader.SetRequireFinalFrame(true)
		}
		resp.Body = &tokenOwningReadCloser{
			ReadCloser: resp.Body,
			onComplete: func() { t.setToken(generation, nil) },
			onError:    func() { t.setToken(generation, nil) },
		}
	}

	return resp, nil
}
