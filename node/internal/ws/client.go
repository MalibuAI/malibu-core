package ws

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/MalibuAI/malibu-core/node/internal/backend/llamaserver"
	"github.com/MalibuAI/malibu-core/node/internal/jcs"
)

const (
	defaultDialTimeout        = 15 * time.Second
	defaultReadTimeout        = 60 * time.Second
	defaultWriteTimeout       = 30 * time.Second
	defaultHeartbeatInterval  = 5 * time.Second
	defaultInitialBackoff     = 1 * time.Second
	defaultMaxBackoff         = 30 * time.Second
	maxProviderWSMessageBytes = 4 << 20
)

// InferenceExecutor runs one inference request against a local backend.
type InferenceExecutor interface {
	ChatCompletion(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error)
}

// ClientConfig configures a Coordinator WebSocket Client.
type ClientConfig struct {
	WSURL             string
	ProviderToken     string
	Hello             Hello
	UseAuthV2         bool
	ReceiptKey        ed25519.PrivateKey
	IdentityKey       ed25519.PrivateKey
	HeartbeatInterval time.Duration
	DialTimeout       time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	Logger            *log.Logger
	OnConnected       func(HelloAck)
}

// Client manages the provider WebSocket lifecycle and inference dispatch.
type Client struct {
	cfg      ClientConfig
	executor InferenceExecutor
	log      *log.Logger
}

// NewClient constructs a coordinator WebSocket client.
func NewClient(cfg ClientConfig, executor InferenceExecutor) (*Client, error) {
	if cfg.WSURL == "" {
		return nil, errors.New("ws_url is required")
	}
	if executor == nil {
		return nil, errors.New("inference executor is required")
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = defaultReadTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultWriteTimeout
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	if cfg.Hello.Type == "" {
		cfg.Hello.Type = "hello"
	}
	if cfg.Hello.Version == 0 {
		cfg.Hello.Version = 1
	}
	if cfg.Hello.Tier == 0 {
		cfg.Hello.Tier = 1
	}
	if cfg.Hello.MaxConcurrency < 1 {
		cfg.Hello.MaxConcurrency = 1
	}
	if len(cfg.IdentityKey) == 0 && len(cfg.ReceiptKey) > 0 {
		cfg.IdentityKey = cfg.ReceiptKey
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Client{
		cfg:      cfg,
		executor: executor,
		log:      logger,
	}, nil
}

func (c *Client) usesAuthV2() bool {
	return c.cfg.UseAuthV2 || c.cfg.Hello.Version == 2 || len(c.cfg.ReceiptKey) > 0 || len(c.cfg.IdentityKey) > 0
}

// RunWithReconnect connects to the coordinator and automatically reconnects
// with exponential backoff until ctx is cancelled.
func (c *Client) RunWithReconnect(ctx context.Context) error {
	backoff := c.cfg.InitialBackoff
	for {
		if ctx.Err() != nil {
			return nil
		}
		connected, err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = c.cfg.InitialBackoff
		}
		c.log.Printf("coordinator session ended: %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, c.cfg.MaxBackoff)
	}
}

// runOnce dials, handshakes, and runs one session. It reports whether the
// handshake succeeded so RunWithReconnect can reset backoff.
func (c *Client) runOnce(ctx context.Context) (bool, error) {
	headers := http.Header{}
	if c.cfg.ProviderToken != "" {
		headers.Set("Authorization", "Bearer "+c.cfg.ProviderToken)
	}
	dialer := gobwas.Dialer{
		Timeout: c.cfg.DialTimeout,
		Header:  gobwas.HandshakeHeaderHTTP(headers),
	}
	raw, buffered, _, err := dialer.Dial(ctx, c.cfg.WSURL)
	if err != nil {
		return false, fmt.Errorf("dial %s: %w", c.cfg.WSURL, err)
	}
	if buffered != nil {
		gobwas.PutReader(buffered)
	}

	s := &session{
		client: c,
		conn:   &lockedConn{Conn: raw, readTimeout: c.cfg.ReadTimeout, writeTimeout: c.cfg.WriteTimeout},
		active: make(map[string]*activeRequest),
		tps:    c.cfg.Hello.ThroughputTPSEstimate,
	}
	stopOnCancel := context.AfterFunc(ctx, func() {
		_ = raw.Close()
	})
	defer stopOnCancel()
	defer raw.Close()

	var ack HelloAck
	if c.usesAuthV2() {
		ack, err = s.handshakeV2()
	} else {
		ack, err = s.handshakeV1()
	}
	if err != nil {
		return false, fmt.Errorf("handshake: %w", err)
	}
	if c.cfg.OnConnected != nil {
		c.cfg.OnConnected(ack)
	}
	return true, s.run(ctx, ack)
}

type lockedConn struct {
	net.Conn
	mu           sync.Mutex
	readTimeout  time.Duration
	writeTimeout time.Duration
}

func (c *lockedConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.SetWriteDeadline(time.Now().Add(c.writeTimeout))
	n, err := c.Conn.Write(b)
	if err != nil {
		_ = c.Conn.Close()
	}
	return n, err
}

func (c *lockedConn) Read(b []byte) (int, error) {
	_ = c.SetReadDeadline(time.Now().Add(c.readTimeout))
	return c.Conn.Read(b)
}

type activeRequest struct {
	cancel         context.CancelFunc
	deliveredBytes int64
}

type pendingRekey struct {
	id          string
	oldKID      string
	coordPub    string
	providerPub string
	selected    string
	expiresAt   string
	next        pillarBKeyMaterial
}

type session struct {
	client     *Client
	conn       *lockedConn
	assignedID string

	encrypted bool
	sealMu    sync.Mutex
	keys      pillarBKeyMaterial
	nextP2C   uint64
	nextC2P   uint64
	rekey     *pendingRekey

	mu       sync.Mutex
	active   map[string]*activeRequest
	draining bool
	served   int
	busy     time.Duration
	tps      float64
	wg       sync.WaitGroup
}

func (s *session) handshakeV1() (HelloAck, error) {
	if err := s.send(s.client.cfg.Hello); err != nil {
		return HelloAck{}, err
	}
	raw, err := wsutil.ReadServerText(s.conn)
	if err != nil {
		return HelloAck{}, err
	}
	var ack HelloAck
	if err := json.Unmarshal(raw, &ack); err != nil {
		return HelloAck{}, fmt.Errorf("decode hello_ack: %w", err)
	}
	if ack.Type != "hello_ack" {
		return HelloAck{}, fmt.Errorf("expected hello_ack, got %q", ack.Type)
	}
	s.assignedID = ack.AssignedID
	if err := s.sendReady(); err != nil {
		return HelloAck{}, err
	}
	return ack, nil
}

func (s *session) handshakeV2() (HelloAck, error) {
	identityKey := s.client.cfg.IdentityKey
	if len(identityKey) == 0 {
		identityKey = s.client.cfg.ReceiptKey
	}
	if len(identityKey) != ed25519.PrivateKeySize {
		return HelloAck{}, errors.New("auth v2 requires an Ed25519 identity or receipt signing key")
	}

	ecdhPriv, ecdhPub, err := newX25519Keypair()
	if err != nil {
		return HelloAck{}, fmt.Errorf("generate X25519 keypair: %w", err)
	}
	ecdhPubB64 := base64.RawURLEncoding.EncodeToString(ecdhPub)

	h := s.client.cfg.Hello
	models := []string{h.ModelID}
	initial := map[string]any{
		"type":                          "auth_request",
		"version":                       2,
		"stage":                         "initial",
		"provider_id":                   h.ProviderID,
		"hostname":                      h.Hostname,
		"model_id":                      h.ModelID,
		"model_params_b":                h.ModelParamsB,
		"ram_gb":                        h.RAMGB,
		"max_context_tokens":            h.MaxContextTokens,
		"max_concurrency":               h.MaxConcurrency,
		"throughput_tps_estimate":       h.ThroughputTPSEstimate,
		"binary_version":                h.BinaryVersion,
		"provider_ecdh_public_key":      ecdhPubB64,
		"provider_admission_public_key": base64.StdEncoding.EncodeToString(identityKey.Public().(ed25519.PublicKey)),
		"supported_models":              models,
		"publishes_supported_models":    true,
		"tier2_capabilities": Tier2Caps{
			EncryptedLeg:                   true,
			Attestation:                    false,
			AEADSuites:                     []string{pillarBAEADA256GCM},
			ResponseChunkPlaintextEnvelope: true,
			InBandAEADRekeyV1:              true,
			TrustedPoolV1:                  true,
			WSMaxMessageBytes:              maxProviderWSMessageBytes,
		},
	}
	if h.RuntimeSource != "" {
		initial["runtime_source"] = h.RuntimeSource
	}
	if h.ModelHash != "" {
		initial["model_hash"] = h.ModelHash
	}
	if h.ModelHashAlgorithm != "" {
		initial["model_hash_algorithm"] = h.ModelHashAlgorithm
	}
	if h.CompatibilitySetID != "" {
		initial["compatibility_set_id"] = h.CompatibilitySetID
	}
	if h.ReferralCode != "" {
		initial["referral_code"] = h.ReferralCode
	}
	if len(s.client.cfg.ReceiptKey) == ed25519.PrivateKeySize {
		initial["provider_receipt_public_key"] = base64.StdEncoding.EncodeToString(s.client.cfg.ReceiptKey.Public().(ed25519.PublicKey))
	}
	if h.CatalogReleaseID != "" && h.CatalogPolicyVersion != "" && h.CandidateCatalogSHA256 != "" && h.CatalogSignerKeyID != "" && h.CandidateRowIdentity != "" {
		initial["catalog_release_id"] = h.CatalogReleaseID
		initial["catalog_policy_version"] = h.CatalogPolicyVersion
		initial["catalog_candidate_sha256"] = h.CandidateCatalogSHA256
		initial["catalog_signer_key_id"] = h.CatalogSignerKeyID
		initial["catalog_row_identity"] = h.CandidateRowIdentity
	}

	initialRaw, err := json.Marshal(initial)
	if err != nil {
		return HelloAck{}, fmt.Errorf("encode auth_request initial: %w", err)
	}
	if err := s.writeText(initialRaw); err != nil {
		return HelloAck{}, err
	}

	rawChallenge, err := wsutil.ReadServerText(s.conn)
	if err != nil {
		return HelloAck{}, fmt.Errorf("read auth_challenge: %w", err)
	}
	var head struct {
		Type   string             `json:"type"`
		Status string             `json:"status"`
		Error  *AuthResponseError `json:"error"`
	}
	if err := json.Unmarshal(rawChallenge, &head); err != nil {
		return HelloAck{}, fmt.Errorf("decode challenge frame: %w", err)
	}
	if head.Type == "auth_response" && head.Error != nil {
		return HelloAck{}, fmt.Errorf("coordinator auth rejected (%s): %s", head.Error.Code, head.Error.Message)
	}
	if head.Type != "auth_challenge" {
		return HelloAck{}, fmt.Errorf("expected auth_challenge, got %q", head.Type)
	}
	var challenge AuthChallenge
	if err := json.Unmarshal(rawChallenge, &challenge); err != nil {
		return HelloAck{}, fmt.Errorf("decode auth_challenge: %w", err)
	}

	transcript, err := computeInitialTranscriptSHA256(initialRaw)
	if err != nil {
		return HelloAck{}, err
	}
	proofTuple, err := jcs.CanonicalJSON(map[string]any{
		"auth_attempt_id":          challenge.AuthAttemptID,
		"provider_id":              h.ProviderID,
		"binary_version":           h.BinaryVersion,
		"provider_ecdh_public_key": ecdhPubB64,
		"transcript_sha256":        transcript,
	})
	if err != nil {
		return HelloAck{}, fmt.Errorf("canonicalize auth proof tuple: %w", err)
	}
	proofMsg := map[string]any{
		"type":                                 "auth_request",
		"version":                              2,
		"stage":                                "proof",
		"auth_attempt_id":                      challenge.AuthAttemptID,
		"provider_id":                          h.ProviderID,
		"attestation_token":                    nil,
		"supported_models":                     models,
		"publishes_supported_models":           true,
		"identity_signature":                   base64.StdEncoding.EncodeToString(ed25519.Sign(identityKey, proofTuple)),
		"identity_signature_transcript_sha256": transcript,
	}
	if err := s.send(proofMsg); err != nil {
		return HelloAck{}, err
	}

	rawResp, err := wsutil.ReadServerText(s.conn)
	if err != nil {
		return HelloAck{}, fmt.Errorf("read auth_response: %w", err)
	}
	var resp AuthResponse
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		return HelloAck{}, fmt.Errorf("decode auth_response: %w", err)
	}
	if resp.Status != "accepted" {
		if resp.Error != nil {
			return HelloAck{}, fmt.Errorf("coordinator refused session (%s): %s", resp.Error.Code, resp.Error.Message)
		}
		return HelloAck{}, fmt.Errorf("coordinator refused session with status %q", resp.Status)
	}
	if resp.Tier2Session == nil || !resp.Tier2Session.EncryptedLeg.Enabled {
		return HelloAck{}, errors.New("coordinator did not enable Pillar B encrypted leg")
	}

	assignedID := resp.AssignedID
	if assignedID == "" {
		assignedID = challenge.AssignedID
	}
	s.assignedID = assignedID

	selectedAEAD := challenge.SelectedAEAD
	if selectedAEAD == "" {
		selectedAEAD = challenge.SelectedAEADSuite
	}
	if selectedAEAD == "" {
		selectedAEAD = resp.Tier2Session.EncryptedLeg.Alg
	}
	coordPub, _, err := parseX25519PublicKey(challenge.CoordinatorECDHPublicKey)
	if err != nil {
		return HelloAck{}, err
	}
	keys, err := derivePillarBKeys(ecdhPriv, coordPub, h.ProviderID, assignedID, selectedAEAD)
	if err != nil {
		return HelloAck{}, err
	}
	s.keys = keys
	s.encrypted = true

	if err := s.sendReady(); err != nil {
		return HelloAck{}, err
	}
	return HelloAck{
		Type:                   "auth_response",
		CoordinatorVersion:     resp.Version,
		AssignedID:             assignedID,
		HeartbeatIntervalS:     resp.HeartbeatIntervalS,
		Tier:                   resp.Tier,
		AssignedProviderToken:  resp.AssignedProviderToken,
		AuthState:              resp.AuthState,
		CatalogCompatible:      resp.CatalogCompatible,
		CatalogReleaseID:       resp.CatalogReleaseID,
		CatalogPolicyVersion:   resp.CatalogPolicyVersion,
		CandidateCatalogSHA256: resp.CandidateCatalogSHA256,
		CatalogSignerKeyID:     resp.CatalogSignerKeyID,
		EncryptedLegEnabled:    true,
	}, nil
}

func computeInitialTranscriptSHA256(frame []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(frame))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return "", fmt.Errorf("decode initial frame for transcript: %w", err)
	}
	canonical, err := jcs.CanonicalJSON(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalize initial frame for transcript: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return base64.StdEncoding.EncodeToString(sum[:]), nil
}

func (s *session) run(ctx context.Context, ack HelloAck) error {
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.wg.Wait()

	hbInterval := s.client.cfg.HeartbeatInterval
	if ack.HeartbeatIntervalS > 0 {
		hbInterval = time.Duration(ack.HeartbeatIntervalS) * time.Second
	}

	go func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-ticker.C:
				if err := s.sendHeartbeat(); err != nil {
					cancel()
					_ = s.conn.Close()
					return
				}
			}
		}
	}()

	for {
		frame, err := wsutil.ReadServerText(s.conn)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if err := s.handleFrame(sessCtx, frame); err != nil {
			return err
		}
	}
}

func (s *session) handleFrame(ctx context.Context, frame []byte) error {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(frame, &head); err != nil {
		return fmt.Errorf("decode frame header: %w", err)
	}

	switch head.Type {
	case "inference_request":
		req, err := s.decodeInferenceRequest(frame)
		if err != nil {
			return err
		}
		return s.dispatchInference(ctx, req)

	case "cancel_request":
		var cancelReq CancelRequest
		if err := json.Unmarshal(frame, &cancelReq); err != nil {
			return fmt.Errorf("decode cancel_request: %w", err)
		}
		s.mu.Lock()
		if active := s.active[cancelReq.RequestID]; active != nil {
			active.deliveredBytes = cancelReq.DeliveredOutputBytes
			active.cancel()
		}
		s.mu.Unlock()
		return nil

	case "preflight":
		var pre PreflightRequest
		if err := json.Unmarshal(frame, &pre); err != nil {
			return fmt.Errorf("decode preflight: %w", err)
		}
		return s.handlePreflight(pre)

	case "warm_up":
		return s.sendReady()

	case "drain":
		go s.drain()
		return nil

	case "aead_rekey_request":
		return s.handleAEADRekeyRequest(frame)

	case "aead_rekey_commit":
		return s.handleAEADRekeyCommit(frame)

	default:
		// Ignore unknown control frames for forward compatibility.
		return nil
	}
}

func (s *session) decodeInferenceRequest(frame []byte) (InferenceRequest, error) {
	var req InferenceRequest
	if err := json.Unmarshal(frame, &req); err != nil {
		return InferenceRequest{}, fmt.Errorf("decode inference_request: %w", err)
	}
	if !s.encrypted {
		return req, nil
	}
	if !req.Encrypted || req.Enc == nil {
		return InferenceRequest{}, errors.New("received plaintext inference_request on encrypted session")
	}
	if req.Enc.Seq < s.nextC2P {
		return InferenceRequest{}, fmt.Errorf("replayed inference_request seq %d < %d", req.Enc.Seq, s.nextC2P)
	}
	aad := s.frameAAD("inference_request", "c2p", req.RequestID, req.Stream, req.Enc.Seq)
	plaintext, err := openPillarBFrame(s.keys.C2PKey, s.keys.C2PNonceBase, s.keys.KeyID, req.Enc.Seq, aad, *req.Enc)
	if err != nil {
		return InferenceRequest{}, fmt.Errorf("decrypt inference_request %s: %w", req.RequestID, err)
	}
	s.nextC2P = req.Enc.Seq + 1

	var inner struct {
		Body            string `json:"body"`
		MaxOutputTokens *int   `json:"max_output_tokens,omitempty"`
		BodyEncoding    string `json:"body_encoding,omitempty"`
		ConversationKey string `json:"conversation_key,omitempty"`
		ServedModelID   string `json:"served_model_id,omitempty"`
	}
	if err := json.Unmarshal(plaintext, &inner); err != nil {
		return InferenceRequest{}, fmt.Errorf("decode decrypted inference_request: %w", err)
	}
	req.Body = inner.Body
	req.MaxOutputTokens = inner.MaxOutputTokens
	req.BodyEncoding = inner.BodyEncoding
	req.ConversationKey = inner.ConversationKey
	if inner.ServedModelID != "" {
		req.ServedModelID = inner.ServedModelID
	}
	return req, nil
}

func (s *session) handleAEADRekeyRequest(frame []byte) error {
	if !s.encrypted {
		return nil
	}
	var req AEADRekeyRequest
	if err := json.Unmarshal(frame, &req); err != nil {
		return fmt.Errorf("decode aead_rekey_request: %w", err)
	}
	if req.Version != 1 || req.AssignedID != s.assignedID || req.OldKID != s.keys.KeyID {
		return fmt.Errorf("invalid aead_rekey_request binding")
	}
	coordPub, _, err := parseX25519PublicKey(req.CoordinatorECDHPublicKey)
	if err != nil {
		return fmt.Errorf("parse rekey coordinator public key: %w", err)
	}
	priv, pub, err := newX25519Keypair()
	if err != nil {
		return err
	}
	nextKeys, err := derivePillarBKeys(priv, coordPub, s.client.cfg.Hello.ProviderID, s.assignedID, req.SelectedAEAD)
	if err != nil {
		return fmt.Errorf("derive rekey keys: %w", err)
	}
	pubB64 := base64.RawURLEncoding.EncodeToString(pub)
	s.rekey = &pendingRekey{
		id:          req.RekeyID,
		oldKID:      req.OldKID,
		coordPub:    req.CoordinatorECDHPublicKey,
		providerPub: pubB64,
		selected:    req.SelectedAEAD,
		expiresAt:   req.ExpiresAt,
		next:        nextKeys,
	}
	return s.send(AEADRekeyResponse{
		Type:                  "aead_rekey_response",
		Version:               1,
		RekeyID:               req.RekeyID,
		AssignedID:            s.assignedID,
		OldKID:                req.OldKID,
		NewKID:                nextKeys.KeyID,
		ProviderECDHPublicKey: pubB64,
	})
}

func (s *session) handleAEADRekeyCommit(frame []byte) error {
	if !s.encrypted || s.rekey == nil {
		return errors.New("unexpected aead_rekey_commit without active rekey")
	}
	var commit AEADRekeyConfirmation
	if err := json.Unmarshal(frame, &commit); err != nil {
		return fmt.Errorf("decode aead_rekey_commit: %w", err)
	}
	pending := s.rekey
	if !commit.Encrypted || commit.Version != 1 || commit.RekeyID != pending.id || commit.AssignedID != s.assignedID ||
		commit.OldKID != pending.oldKID || commit.NewKID != pending.next.KeyID {
		return errors.New("invalid aead_rekey_commit binding")
	}
	aad := s.frameAAD("aead_rekey_commit", "c2p", pending.id, false, 0)
	plaintext, err := openPillarBFrame(pending.next.C2PKey, pending.next.C2PNonceBase, pending.next.KeyID, 0, aad, commit.Enc)
	if err != nil {
		return fmt.Errorf("open aead_rekey_commit: %w", err)
	}
	var proof AEADRekeyProof
	if err := json.Unmarshal(plaintext, &proof); err != nil {
		return fmt.Errorf("decode aead_rekey_proof: %w", err)
	}
	if proof.Type != "aead_rekey_proof" || proof.RekeyID != pending.id || proof.ProviderID != s.client.cfg.Hello.ProviderID ||
		proof.AssignedID != s.assignedID || proof.OldKID != pending.oldKID || proof.NewKID != pending.next.KeyID ||
		proof.ProviderECDHPublicKey != pending.providerPub || proof.CoordinatorECDHPublicKey != pending.coordPub {
		return errors.New("aead_rekey_proof mismatch")
	}

	s.sealMu.Lock()
	defer s.sealMu.Unlock()
	committedAAD := s.frameAAD("aead_rekey_committed", "p2c", pending.id, false, 0)
	enc, err := sealPillarBFrame(pending.next.P2CKey, pending.next.P2CNonceBase, pending.next.KeyID, 0, committedAAD, plaintext)
	if err != nil {
		return fmt.Errorf("seal aead_rekey_committed: %w", err)
	}
	if err := s.send(AEADRekeyConfirmation{
		Type:       "aead_rekey_committed",
		Version:    1,
		RekeyID:    pending.id,
		AssignedID: s.assignedID,
		OldKID:     pending.oldKID,
		NewKID:     pending.next.KeyID,
		Encrypted:  true,
		Enc:        enc,
	}); err != nil {
		return err
	}
	s.keys = pending.next
	s.nextP2C = 1
	s.nextC2P = 1
	s.rekey = nil
	return nil
}

func (s *session) handlePreflight(pre PreflightRequest) error {
	maxCtx := s.client.cfg.Hello.MaxContextTokens
	maxConc := s.client.cfg.Hello.MaxConcurrency
	ack := PreflightAck{
		Type:             "preflight_ack",
		RequestID:        pre.RequestID,
		MaxContextTokens: maxCtx,
	}
	s.mu.Lock()
	switch {
	case s.draining:
		ack.Reason = "draining"
	case len(s.active) >= maxConc:
		ack.Reason = "queue_full"
	case pre.EstimatedTokens > maxCtx && maxCtx > 0:
		ack.Reason = "context_exceeds_capacity"
	default:
		ack.Accepted = true
	}
	s.mu.Unlock()
	return s.send(ack)
}

func (s *session) drain() {
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		return
	}
	s.draining = true
	inflight := len(s.active)
	s.mu.Unlock()

	_ = s.send(DrainStatus{
		Type:             "drain_status",
		Phase:            "starting",
		InflightRequests: inflight,
	})
	s.wg.Wait()
	_ = s.send(DrainStatus{
		Type:             "drain_status",
		Phase:            "complete",
		InflightRequests: 0,
	})
}

func (s *session) dispatchInference(ctx context.Context, req InferenceRequest) error {
	maxConc := s.client.cfg.Hello.MaxConcurrency
	s.mu.Lock()
	if s.draining || len(s.active) >= maxConc || s.active[req.RequestID] != nil {
		s.mu.Unlock()
		return s.sendEnd(req, InferenceResponseEnd{
			Type:                  "inference_response_end",
			RequestID:             req.RequestID,
			Status:                "error_queue_full",
			Error:                 "provider queue full or draining",
			TerminalStateTSUnixMS: time.Now().UnixMilli(),
		})
	}
	if req.BodyEncoding != "" {
		s.mu.Unlock()
		return s.sendEnd(req, InferenceResponseEnd{
			Type:                  "inference_response_end",
			RequestID:             req.RequestID,
			Status:                "error_internal",
			Error:                 "unsupported body encoding",
			TerminalStateTSUnixMS: time.Now().UnixMilli(),
		})
	}
	reqCtx, cancel := context.WithCancel(ctx)
	activeReq := &activeRequest{cancel: cancel}
	s.active[req.RequestID] = activeReq
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer cancel()
		started := time.Now()
		end := s.executeInference(reqCtx, req, activeReq)
		s.mu.Lock()
		delete(s.active, req.RequestID)
		if end.Status == "complete" {
			s.served++
			s.busy += time.Since(started)
		}
		s.mu.Unlock()
		if err := s.sendEnd(req, end); err != nil {
			s.client.log.Printf("send inference_response_end %s: %v", req.RequestID, err)
		}
	}()
	return nil
}

func (s *session) executeInference(ctx context.Context, req InferenceRequest, active *activeRequest) InferenceResponseEnd {
	chunksSent := 0
	sendChunk := func(data string) error {
		seq := chunksSent
		chunksSent++
		if s.encrypted {
			return s.sealAndSend("inference_response_chunk", req, map[string]any{
				"type": "inference_response_chunk_plaintext",
				"seq":  seq,
				"data": data,
			})
		}
		return s.send(InferenceResponseChunk{
			Type:      "inference_response_chunk",
			RequestID: req.RequestID,
			Seq:       seq,
			Data:      data,
		})
	}

	var onChunk func(llamaserver.StreamChunk) error
	if req.Stream {
		onChunk = func(ch llamaserver.StreamChunk) error {
			return sendChunk(ch.Data)
		}
	}

	result, err := s.client.executor.ChatCompletion(ctx, llamaserver.ChatRequest{
		Body:            []byte(req.Body),
		Stream:          req.Stream,
		MaxOutputTokens: req.MaxOutputTokens,
		ModelOverride:   req.ServedModelID,
	}, onChunk)

	if err != nil {
		end := InferenceResponseEnd{
			Type:                  "inference_response_end",
			RequestID:             req.RequestID,
			Status:                "error_internal",
			ChunksSent:            chunksSent,
			Error:                 err.Error(),
			TerminalStateTSUnixMS: time.Now().UnixMilli(),
		}
		switch {
		case ctx.Err() != nil:
			end.Status = "cancelled"
			end.Error = ""
			s.mu.Lock()
			deliveredBytes := active.deliveredBytes
			s.mu.Unlock()
			switch {
			case req.Stream && deliveredBytes > 0:
				if result != nil {
					if prefix := result.DeliveredPrefix(deliveredBytes); prefix != nil {
						s.attachSettlement(&req, &end, prefix, "buyer_cancel")
					}
				}
			case deliveredBytes == 0:
				emptyRes := &llamaserver.ChatResult{}
				if result != nil {
					emptyRes.Usage = result.Usage
				}
				s.attachSettlement(&req, &end, emptyRes, "buyer_cancel")
			}
		case errors.Is(err, llamaserver.ErrContextExceeded):
			end.Status = "error_context_exceeded"
		case errors.Is(err, llamaserver.ErrServerLoading):
			end.Status = "error_model_not_loaded"
		}
		return end
	}

	if req.Stream {
		if err := sendChunk("data: [DONE]\n\n"); err != nil {
			return InferenceResponseEnd{
				Type:                  "inference_response_end",
				RequestID:             req.RequestID,
				Status:                "error_internal",
				ChunksSent:            chunksSent,
				Error:                 err.Error(),
				TerminalStateTSUnixMS: time.Now().UnixMilli(),
			}
		}
	} else {
		if err := sendChunk(string(result.RawBody)); err != nil {
			return InferenceResponseEnd{
				Type:                  "inference_response_end",
				RequestID:             req.RequestID,
				Status:                "error_internal",
				ChunksSent:            chunksSent,
				Error:                 err.Error(),
				TerminalStateTSUnixMS: time.Now().UnixMilli(),
			}
		}
	}

	if result.TPS > 0 {
		s.mu.Lock()
		s.tps = result.TPS
		s.mu.Unlock()
	}

	end := InferenceResponseEnd{
		Type:                  "inference_response_end",
		RequestID:             req.RequestID,
		Status:                "complete",
		ChunksSent:            chunksSent,
		TerminalStateTSUnixMS: time.Now().UnixMilli(),
	}
	s.attachSettlement(&req, &end, result, "normal_done")
	return end
}

func (s *session) attachSettlement(req *InferenceRequest, end *InferenceResponseEnd, res *llamaserver.ChatResult, terminalState string) {
	if res == nil {
		return
	}
	usageRaw, _ := json.Marshal(res.Usage)
	end.Usage = usageRaw
	if !receiptAuthorized(s.client.cfg.ReceiptKey, req.Settlement, req.RequestID, s.client.cfg.Hello) {
		return
	}
	receipt, err := signSettlementReceipt(s.client.cfg.ReceiptKey, req.Settlement, req.Settlement.ExpectedCatalogModelHash, res, terminalState, end.TerminalStateTSUnixMS)
	if err != nil {
		s.client.log.Printf("sign settlement receipt %s: %v", req.RequestID, err)
		return
	}
	end.Receipt = receipt
	end.ReceiptPendingDeadlineSeconds = req.Settlement.PendingDeadlineSeconds
	end.LateReceiptSettlement = "not_settled"
}

func (s *session) sendEnd(req InferenceRequest, end InferenceResponseEnd) error {
	if !s.encrypted {
		return s.send(end)
	}
	return s.sealAndSend("inference_response_end", req, end)
}

func (s *session) frameAAD(frameType, direction, requestID string, stream bool, seq uint64) aeadFrameAAD {
	return aeadFrameAAD{
		Type:       frameType,
		Direction:  direction,
		RequestID:  requestID,
		Stream:     stream,
		ProviderID: s.client.cfg.Hello.ProviderID,
		AssignedID: s.assignedID,
		Seq:        seq,
	}
}

func (s *session) sealAndSend(frameType string, req InferenceRequest, payload any) error {
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.sealMu.Lock()
	defer s.sealMu.Unlock()
	enc, err := sealPillarBFrame(s.keys.P2CKey, s.keys.P2CNonceBase, s.keys.KeyID, s.nextP2C, s.frameAAD(frameType, "p2c", req.RequestID, req.Stream, s.nextP2C), plaintext)
	if err != nil {
		return err
	}
	s.nextP2C++
	return s.send(map[string]any{
		"type":       frameType,
		"request_id": req.RequestID,
		"encrypted":  true,
		"enc":        enc,
	})
}

func (s *session) sendReady() error {
	s.mu.Lock()
	slotsTotal := s.client.cfg.Hello.MaxConcurrency
	slotsFree := max(slotsTotal-len(s.active), 0)
	s.mu.Unlock()

	return s.send(StateUpdate{
		Type:  "state_update",
		State: "ready",
		MetricsSnapshot: MetricsSnapshot{
			SlotsFree:  slotsFree,
			SlotsTotal: slotsTotal,
		},
	})
}

func (s *session) sendHeartbeat() error {
	h := s.client.cfg.Hello
	s.mu.Lock()
	slotsTotal := h.MaxConcurrency
	slotsFree := max(slotsTotal-len(s.active), 0)
	status := "ready"
	if s.draining {
		status = "draining"
	} else if slotsFree == 0 {
		status = "busy"
	}
	served := s.served
	busy := s.busy
	tps := s.tps
	s.served = 0
	s.busy = 0
	s.mu.Unlock()

	avgLatencyMS := 0.0
	tpsSinceLast := 0.0
	if served > 0 {
		avgLatencyMS = float64(busy.Milliseconds()) / float64(served)
		tpsSinceLast = tps
	}

	hb := Heartbeat{
		Type:                    "heartbeat",
		Status:                  status,
		ModelID:                 h.ModelID,
		ModelHash:               h.ModelHash,
		ModelHashAlgorithm:      h.ModelHashAlgorithm,
		ModelParamsB:            h.ModelParamsB,
		RAMGB:                   h.RAMGB,
		MaxContextTokens:        h.MaxContextTokens,
		MaxConcurrency:          slotsTotal,
		SlotsFree:               slotsFree,
		SlotsTotal:              slotsTotal,
		ThroughputTPSEstimate:   tps,
		RequestsServedSinceLast: served,
		AvgLatencyMSSinceLast:   avgLatencyMS,
		ThroughputTPSSinceLast:  tpsSinceLast,
		HardwareSummary:         h.HardwareSummary,
	}
	if err := s.send(hb); err != nil {
		return err
	}
	return s.writeFrame(gobwas.NewPingFrame(nil))
}

func (s *session) send(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.writeText(raw)
}

func (s *session) writeText(raw []byte) error {
	return s.writeFrame(gobwas.NewTextFrame(bytes.Clone(raw)))
}

func (s *session) writeFrame(f gobwas.Frame) error {
	compiled, err := gobwas.CompileFrame(gobwas.MaskFrameInPlace(f))
	if err != nil {
		return err
	}
	_, err = s.conn.Write(compiled)
	return err
}
