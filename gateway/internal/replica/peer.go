package replica

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// PeerServerName is the name both peers put in, and expect from, the peer
// certificate.
const PeerServerName = "malibu-gateway-peer"

// SeedBytes is the length of the shared peer key seed.
const SeedBytes = ed25519.SeedSize

// PeerIdentity is the peer channel's key and certificate. Every replica of the
// app derives the same identity from the same seed (the seed comes from a key
// only replicas of the app can obtain), and each side accepts exactly that
// public key from the other: the channel admits only another holder of the
// seed.
type PeerIdentity struct {
	pub  ed25519.PublicKey
	cert tls.Certificate
	// also are other keys accepted from a peer, for rotating the seed: a
	// side that already has the new seed accepts the old key until both
	// sides run the new seed.
	also []ed25519.PublicKey
}

// AcceptAlso makes the identity also accept a peer presenting the key of
// another seed (the previous one, while a seed is rotated). It does not
// change the key this side presents.
func (p *PeerIdentity) AcceptAlso(seed []byte) error {
	other, err := NewPeerIdentity(seed)
	if err != nil {
		return err
	}
	p.also = append(p.also, other.pub)
	return nil
}

func (p *PeerIdentity) accepts(k ed25519.PublicKey) bool {
	if bytes.Equal(k, p.pub) {
		return true
	}
	for _, a := range p.also {
		if bytes.Equal(k, a) {
			return true
		}
	}
	return false
}

// NewPeerIdentity derives the identity from a 32-byte seed. Ed25519 signing is
// deterministic and the certificate template is fixed, so every holder of the
// seed builds byte-identical certificates.
func NewPeerIdentity(seed []byte) (*PeerIdentity, error) {
	if len(seed) != SeedBytes {
		return nil, fmt.Errorf("replica: peer key seed must be %d bytes, got %d", SeedBytes, len(seed))
	}
	if bytes.Equal(seed, make([]byte, SeedBytes)) {
		return nil, errors.New("replica: peer key seed is all zero")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: PeerServerName},
		DNSNames:              []string{PeerServerName},
		NotBefore:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2126, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(nil, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, fmt.Errorf("replica: build peer certificate: %w", err)
	}
	return &PeerIdentity{pub: pub, cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}}, nil
}

// Fingerprint is the SHA-256 of the peer public key, for logs.
func (p *PeerIdentity) Fingerprint() string {
	sum := sha256.Sum256(p.pub)
	return fmt.Sprintf("%x", sum[:8])
}

// verifyPeer accepts exactly one certificate whose key is our own key.
func (p *PeerIdentity) verifyPeer(raw [][]byte, _ [][]*x509.Certificate) error {
	if len(raw) != 1 {
		return errors.New("replica: peer must present exactly one certificate")
	}
	c, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return fmt.Errorf("replica: peer certificate: %w", err)
	}
	k, ok := c.PublicKey.(ed25519.PublicKey)
	if !ok || !p.accepts(k) {
		return errors.New("replica: peer certificate key is not this app's peer key")
	}
	// Self-signed with the pinned key (not a CA, so CheckSignatureFrom does
	// not apply): the signature proves the presenter holds the private key
	// only together with the TLS handshake, which TLS 1.3 already checks.
	if err := c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature); err != nil {
		return fmt.Errorf("replica: peer certificate signature: %w", err)
	}
	// The rest of the certificate must be the one NewPeerIdentity makes.
	if now := time.Now(); now.Before(c.NotBefore) || now.After(c.NotAfter) {
		return errors.New("replica: peer certificate is outside its validity")
	}
	if c.Subject.CommonName != PeerServerName || len(c.DNSNames) != 1 || c.DNSNames[0] != PeerServerName {
		return errors.New("replica: peer certificate names another service")
	}
	var server, client bool
	for _, u := range c.ExtKeyUsage {
		server = server || u == x509.ExtKeyUsageServerAuth
		client = client || u == x509.ExtKeyUsageClientAuth
	}
	if !server || !client {
		return errors.New("replica: peer certificate lacks server and client use")
	}
	return nil
}

// ServerTLS is the source side: TLS 1.3, a client certificate is required and
// must carry the peer key.
func (p *PeerIdentity) ServerTLS() *tls.Config {
	return &tls.Config{
		MinVersion:            tls.VersionTLS13,
		Certificates:          []tls.Certificate{p.cert},
		ClientAuth:            tls.RequireAnyClientCert,
		VerifyPeerCertificate: p.verifyPeer,
	}
}

// ClientTLS is the follower side. Chain verification is replaced by the key
// pin in VerifyPeerCertificate (the certificate is self-signed by design).
// ServerName is intentionally left empty so Go's http.Transport sends the
// target URL hostname as TLS SNI for L4 SNI passthrough proxies; verifyPeer
// still enforces the pinned Ed25519 key and PeerServerName inside the cert.
func (p *PeerIdentity) ClientTLS() *tls.Config {
	return &tls.Config{
		MinVersion:            tls.VersionTLS13,
		Certificates:          []tls.Certificate{p.cert},
		InsecureSkipVerify:    true, //nolint:gosec // replaced by the exact key pin in verifyPeer
		VerifyPeerCertificate: p.verifyPeer,
	}
}

// Client returns an HTTP client for the follower.
func (p *PeerIdentity) Client(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		// Never follow a redirect: it could lead off the pinned channel.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig:     p.ClientTLS(),
			ForceAttemptHTTP2:   false,
			MaxIdleConns:        2,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
}

// ForwardTransport carries buyers' requests to the peer. Every request gets
// its own connection, because net/http may send a request again when a reused
// one breaks. There is no limit on the answer's duration.
func (p *PeerIdentity) ForwardTransport() *http.Transport {
	return &http.Transport{
		TLSClientConfig:     p.ClientTLS(),
		DialContext:         (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		DisableKeepAlives:   true,
		DisableCompression:  true,
	}
}

// CallTransport carries the store calls of answers to the peer. Calls have an
// id, so connections are reused.
func (p *PeerIdentity) CallTransport() *http.Transport {
	return &http.Transport{
		TLSClientConfig:     p.ClientTLS(),
		DialContext:         (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxConnsPerHost:     128,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  true,
	}
}

// Handler serves POST /peer/v1/sync/{name} for the named sources. It must only
// be mounted on the peer listener, whose TLS config is ServerTLS.
// StatusHeader carries the reason of a 503 from the source, so the follower
// maps it to a typed error instead of reading the message.
const StatusHeader = "X-Malibu-Replica-Status"

// statusCode names a source-side 503 reason on the wire.
func statusCode(err error) string {
	switch {
	case errors.Is(err, ErrSourceBusy):
		return "busy"
	case errors.Is(err, ErrCoolingDown):
		return "resting"
	case errors.Is(err, ErrEmptySource):
		return "empty"
	case errors.Is(err, ErrNeedFullSync):
		return "need-full-sync"
	}
	return ""
}

// StallTimeout bounds one write to a follower. A follower that stops reading
// ends its pass, so it cannot hold the source's read snapshot (which keeps
// the primary's WAL from being reset) or its pass lock.
var StallTimeout = 30 * time.Second

// MaxPassDuration bounds one pass on the source side.
const MaxPassDuration = 30 * time.Minute

// stallWriter refreshes the connection's write deadline before every write.
type stallWriter struct {
	w       io.Writer
	rc      *http.ResponseController
	started bool
	begin   time.Time
	sent    int64
}

// MinPassRate is the slowest average rate, in bytes per second, a follower
// may read a pass at once the pass has run for StallTimeout. A reader that
// trickles just enough to pass the stall deadline cannot hold the source's
// pass lock and snapshot for MaxPassDuration.
var MinPassRate int64 = 512 << 10

var errTooSlow = errors.New("replica: follower reads the pass too slowly")

func (s *stallWriter) Write(p []byte) (int, error) {
	now := time.Now()
	if !s.started {
		s.started, s.begin = true, now
	} else if el := now.Sub(s.begin); el > StallTimeout && float64(s.sent) < float64(MinPassRate)*el.Seconds() {
		return 0, errTooSlow
	}
	if err := s.rc.SetWriteDeadline(now.Add(StallTimeout)); err != nil {
		return 0, err
	}
	n, err := s.w.Write(p)
	s.sent += int64(n)
	return n, err
}

// PeerStatus reports the primary's live handoff/fence state over the peer
// channel so a standby running -sync-final can verify the primary is quiet.
type PeerStatus struct {
	// Role is one of the PeerRole values; empty means primary.
	Role           string            `json:"role,omitempty"`
	Fenced         bool              `json:"fenced"`
	InFlight       int               `json:"in_flight"`
	JournalPending int64             `json:"journal_pending"`
	Generations    map[string]string `json:"generations,omitempty"`
	// Serving: this primary takes buyers' requests, forwarded ones included.
	Serving bool `json:"serving,omitempty"`
	// Forwards: this standby will take forwarded requests once it serves.
	Forwards bool `json:"forwards,omitempty"`
	// Answers names the store calls that this gateway takes, once it serves,
	// from answers that go on at the peer.
	Answers string `json:"answers,omitempty"`
}

// DatabasesManifest is returned by GET /peer/v1/databases so a standby can
// distinguish a config mismatch from a database the primary failed to open.
type DatabasesManifest struct {
	Version        int               `json:"v"`
	Role           string            `json:"role,omitempty"`
	Databases      []string          `json:"databases"`
	Configured     []string          `json:"configured"`
	Retired        []string          `json:"retired,omitempty"`
	CertsEnabled   bool              `json:"certs_enabled"`
	Fenced         bool              `json:"fenced"`
	InFlight       int               `json:"in_flight"`
	JournalPending int64             `json:"journal_pending"`
	Generations    map[string]string `json:"generations,omitempty"`
	Serving        bool              `json:"serving,omitempty"`
	Forwards       bool              `json:"forwards,omitempty"`
	Answers        string            `json:"answers,omitempty"`
	// JournalEnabled: this primary serves its settlement journal under
	// JournalSegmentsPath. A capability flag only (omitted when off): it is
	// not part of ProtocolVersion or of any parity check.
	JournalEnabled bool `json:"journal_enabled,omitempty"`
}

// ForwardPrefix is where a primary takes buyers' requests from the peer that
// was the primary before it.
const ForwardPrefix = "/peer/v1/forward"

// HandlerOptions configures optional peer endpoints served alongside sync.
type HandlerOptions struct {
	// Configured is the list of database names the primary is configured to
	// replicate (e.g. ["gateway", "seller"]). Defaults to the keys of sources.
	Configured []string
	// Retired lists database names explicitly retired on this gateway so peers
	// still configuring them can skip syncing without reporting parity errors.
	Retired []string
	// CaddyDataDir, when non-empty, enables GET /peer/v1/certs for C1
	// in-TEE ACME certificate replication.
	CaddyDataDir string
	// StatusFunc, when non-nil, populates live fence/drain status fields on
	// GET /peer/v1/databases.
	StatusFunc func() PeerStatus
	// Forward, when non-nil, serves requests under ForwardPrefix. It gets
	// them without the prefix.
	Forward http.Handler
	// Answers, when non-nil, serves AnswersPath: the store calls of answers
	// that the former primary still runs.
	Answers http.Handler
	// Journal, when non-nil, serves the settlement journal's durable bytes
	// under JournalSegmentsPath (see journal.go in this package). When nil
	// the routes do not exist.
	Journal JournalSource
}

// AnswersPath is where a primary takes store calls of its peer's answers.
const AnswersPath = "/peer/v1/answers"

// FetchDatabasesManifest queries GET /peer/v1/databases over the peer client.
func FetchDatabasesManifest(ctx context.Context, client *http.Client, baseURL string) (DatabasesManifest, error) {
	var m DatabasesManifest
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/peer/v1/databases", nil)
	if err != nil {
		return m, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return m, fmt.Errorf("replica: fetch databases manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return m, fmt.Errorf("replica: fetch databases manifest: source answered %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	if err := decodeDatabasesManifest(resp.Body, &m); err != nil {
		return m, fmt.Errorf("replica: decode databases manifest: %w", err)
	}
	if m.Version != ProtocolVersion {
		return m, fmt.Errorf("replica: source manifest protocol %d not supported (this build speaks %d)", m.Version, ProtocolVersion)
	}
	sort.Strings(m.Databases)
	sort.Strings(m.Configured)
	sort.Strings(m.Retired)
	return m, nil
}

// decodeDatabasesManifest is FetchDatabasesManifest's decoder. It does not
// refuse unknown fields: a newer primary adds optional ones (journal_enabled)
// that an older standby must ignore.
func decodeDatabasesManifest(body io.Reader, m any) error {
	return json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(m)
}

// Handler serves POST /peer/v1/sync/{name} (and GET /peer/v1/databases and,
// when configured, GET /peer/v1/certs) for the named sources.
func Handler(sources map[string]*Source, opts ...HandlerOptions) http.Handler {
	var opt HandlerOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	serving := make([]string, 0, len(sources))
	for name := range sources {
		serving = append(serving, name)
	}
	sort.Strings(serving)
	configured := append([]string(nil), opt.Configured...)
	if len(configured) == 0 {
		configured = append([]string(nil), serving...)
	}
	sort.Strings(configured)
	var retired []string
	if len(opt.Retired) > 0 {
		seen := make(map[string]struct{}, len(opt.Retired))
		for _, name := range opt.Retired {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			retired = append(retired, name)
		}
		sort.Strings(retired)
	}
	certsDir := strings.TrimSpace(opt.CaddyDataDir)
	var certsMu sync.Mutex

	mux := http.NewServeMux()
	mux.HandleFunc("GET /peer/v1/databases", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "peer certificate required", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		m := DatabasesManifest{
			Version:      ProtocolVersion,
			Databases:    serving,
			Configured:   configured,
			Retired:      retired,
			CertsEnabled: certsDir != "",
		}
		if opt.StatusFunc != nil {
			st := opt.StatusFunc()
			m.Role = st.Role
			m.Fenced = st.Fenced
			m.InFlight = st.InFlight
			m.JournalPending = st.JournalPending
			m.Serving = st.Serving
			m.Forwards = st.Forwards
			m.Answers = st.Answers
			if len(st.Generations) > 0 {
				m.Generations = st.Generations
			}
		}
		m.JournalEnabled = opt.Journal != nil
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("GET /peer/v1/certs", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "peer certificate required", http.StatusForbidden)
			return
		}
		if certsDir == "" {
			http.NotFound(w, r)
			return
		}
		if !certsMu.TryLock() {
			w.Header().Set(StatusHeader, "busy")
			http.Error(w, ErrSourceBusy.Error(), http.StatusServiceUnavailable)
			return
		}
		defer certsMu.Unlock()
		bundle, err := ReadCertBundle(certsDir)
		if errors.Is(err, ErrEmptyCerts) {
			w.Header().Set(StatusHeader, "empty")
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			slog.Warn("replica cert bundle read failed", "error", err)
			http.Error(w, "certificate bundle unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		sw := &stallWriter{w: w, rc: http.NewResponseController(w)}
		_ = json.NewEncoder(sw).Encode(bundle)
	})
	mux.HandleFunc("POST /peer/v1/sync/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "peer certificate required", http.StatusForbidden)
			return
		}
		src, ok := sources[r.PathValue("name")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if src.IsBusy() {
			w.Header().Set(StatusHeader, statusCode(ErrSourceBusy))
			http.Error(w, ErrSourceBusy.Error(), http.StatusServiceUnavailable)
			return
		}
		req, theirs, err := ParseSyncRequest(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), MaxPassDuration)
		defer cancel()
		sw := &stallWriter{w: w, rc: http.NewResponseController(w)}
		began := time.Now()
		err = src.ServeWithRequest(ctx, sw, req, theirs)
		if d := time.Since(began); d > 10*time.Second {
			slog.Info("replica slow pass", "db", r.PathValue("name"), "duration_ms", d.Milliseconds(), "error", err)
		}
		switch {
		case err == nil:
		case !sw.started && errors.Is(err, ErrNeedFullSync):
			w.Header().Set(StatusHeader, statusCode(err))
			http.Error(w, err.Error(), http.StatusConflict)
		case !sw.started && (errors.Is(err, ErrSourceBusy) || errors.Is(err, ErrEmptySource) || errors.Is(err, ErrCoolingDown)):
			w.Header().Set(StatusHeader, statusCode(err))
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		case !sw.started:
			slog.Warn("replica sync failed", "db", r.PathValue("name"), "error", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
		default:
			// Headers are gone once the stream started; the follower sees
			// a truncated stream and rolls back.
			slog.Warn("replica sync failed", "db", r.PathValue("name"), "error", err)
		}
	})
	if opt.Answers != nil {
		mux.HandleFunc("POST "+AnswersPath, func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				http.Error(w, "peer certificate required", http.StatusForbidden)
				return
			}
			opt.Answers.ServeHTTP(w, r)
		})
	}
	if opt.Journal != nil {
		registerJournalRoutes(mux, opt.Journal)
	}
	if opt.Forward == nil {
		return mux
	}
	// Not through the mux, which answers an unclean path with a redirect to
	// the prefixed one.
	forward := http.StripPrefix(ForwardPrefix, opt.Forward)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, ForwardPrefix+"/") {
			mux.ServeHTTP(w, r)
			return
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "peer certificate required", http.StatusForbidden)
			return
		}
		forward.ServeHTTP(w, r)
	})
}
