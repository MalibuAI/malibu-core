package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/outbound"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	routedBillingAdmitPath           = "/internal/routed-billing/admit"
	routedBillingClosePath           = "/internal/routed-billing/close"
	flopRoutedExecutionPath          = "/internal/flop/routed-execution"
	flopProofHeader                  = "X-Malibu-Flop-Proof"
	flopProofHeaderPrefix            = "x-malibu-flop-"
	flopProofQueueCapacity           = 256
	flopProofWorkerCount             = 2
	flopProofSubmitTimeout           = 5 * time.Second
	routedBillingTimeout             = 5 * time.Second
	routedCacheEpoch                 = 12 * time.Hour
	routedMaxResponseBytes           = 8 << 20
	routedMaxStreamBytes             = 16 << 20
	routedMaxStreamBytesCeiling      = 256 << 20
	routedMaxSSELineBytes            = 1 << 20
	routedMaxNonStreamLogprobsTokens = 512
	routedMaxTopLogprobs             = 20
	routedMaxLogprobsContentEntries  = 4096
	routedMaxLogprobsBytesLen        = 256
	routedMaxLogprobsPositiveEpsilon = 1e-3
	routedMaxContentParts            = 128
	routedMaxImageURLLen             = 4096
	routedMaxImagePartsPerRequest    = 100
	routedMaxDataImageEncodedBytes   = 6 << 20
	routedMaxDataImageDecodedBytes   = 4 << 20
	routedMaxTotalDataImageBytes     = 32 << 20
	defaultRoutedImageTokenBound     = 4096
	defaultRoutedUpstreamHeaderTimer = 15 * time.Second
)

var (
	errRoutedUnsupportedMedia     = errors.New("unsupported media content part for this model")
	errRoutedDownstreamWrite      = errors.New("routed downstream write failed")
	errRoutedUpstreamErrorPayload = errors.New("routed upstream returned explicit error payload")
	errRoutedStreamByteCap        = errors.New("routed SSE response exceeded byte limit")
	errRoutedStreamAdapterInvalid = errors.New("routed stream adapter rejected upstream payload")

	routedIPv4CurrentNetPrefix     = netip.MustParsePrefix("0.0.0.0/8")
	routedCGNATPrefix              = netip.MustParsePrefix("100.64.0.0/10")
	routedIPv4IETFProtocolPrefix   = netip.MustParsePrefix("192.0.0.0/24")
	routedIPv4TestNet1Prefix       = netip.MustParsePrefix("192.0.2.0/24")
	routedIPv4BenchmarkPrefix      = netip.MustParsePrefix("198.18.0.0/15")
	routedIPv4TestNet2Prefix       = netip.MustParsePrefix("198.51.100.0/24")
	routedIPv4TestNet3Prefix       = netip.MustParsePrefix("203.0.113.0/24")
	routedIPv4ReservedPrefix       = netip.MustParsePrefix("240.0.0.0/4")
	routedIPv6CompatPrefix         = netip.MustParsePrefix("::/96")
	routedIPv6DiscardPrefix        = netip.MustParsePrefix("100::/64")
	routedIPv6NAT64WellKnown       = netip.MustParsePrefix("64:ff9b::/96")
	routedIPv6NAT64LocalUse        = netip.MustParsePrefix("64:ff9b:1::/48")
	routedIPv6TeredoPrefix         = netip.MustParsePrefix("2001::/32")
	routedIPv6BenchmarkPrefix      = netip.MustParsePrefix("2001:2::/48")
	routedIPv6DocPrefix            = netip.MustParsePrefix("2001:db8::/32")
	routedIPv6SixToFourPrefix      = netip.MustParsePrefix("2002::/16")
	routedIPv6Doc3FFFPrefix        = netip.MustParsePrefix("3fff::/20")
	routedIPv6IPv4TranslatedPrefix = netip.MustParsePrefix("::ffff:0:0:0/96")
	routedIPv6SiteLocalPrefix      = netip.MustParsePrefix("fec0::/10")
)

type routedClientCacheKey struct {
	connectTimeout time.Duration
	headerTimeout  time.Duration
}

type routerBackendState struct {
	ordered              []config.RouterBackendModelConfig
	byKey                map[string]config.RouterBackendModelConfig
	modelSlots           map[string]*routedModelSlots
	freeDiscoveredVision *freeDiscoveredVisionMap
	breakerThresh        int
	breakerCooldown      time.Duration
	snapshotVersion      int64
	snapshotSHA256       string
	discoveredCount      int
	reloadedAt           time.Time
}

type routerBackendManager struct {
	cfg                     config.RouterBackendConfig
	state                   atomic.Pointer[routerBackendState]
	reloadMu                sync.Mutex
	baseModels              []config.RouterBackendModelConfig
	dynamicRelayRoutes      []GatewayPolicyRelayRoute
	dynamicRelayModels      []config.RouterBackendModelConfig
	dynamicVideoRoutes      []GatewayPolicyVideoRelayRoute
	dynamicVideoModels      []config.RouterBackendVideoModelConfig
	mergedVideoModels       atomic.Pointer[[]config.RouterBackendVideoModelConfig]
	retainedVideoKeys       atomic.Pointer[map[string]retainedVideoKeyEntry]
	retainedVideoTTL        atomic.Pointer[map[string]retainedVideoTTLEntry]
	discoveredModels        []config.RouterBackendModelConfig
	discoveredBySource      map[string][]config.RouterBackendModelConfig
	discoveredPresence      map[string]discoveredFieldPresence
	discoveredPresenceSrc   map[string]map[string]discoveredFieldPresence
	discoveredFreeVisionSrc map[string][]discoveredFreeVisionEntry
	freeDiscoveredVision    *freeDiscoveredVisionMap
	lastHiddenDuplicates    string // last logged discovery ids hidden as catalog duplicates (reloadMu)
	lastHiddenCount         int    // len of that set, for status (reloadMu)
	lastReloadErr           string
	client                  *http.Client
	nonStreamClient         *http.Client
	nonStreamHeaderTimeout  time.Duration
	dynamicNonStreamHeader  time.Duration
	dynamicNonStreamClient  *http.Client
	billingClient           *http.Client
	policyFn                func() *RuntimePolicy
	slots                   *routedSlotPool
	acctMu                  sync.Mutex
	acctInFlight            map[string]int
	cacheSecret             []byte

	headerClientsMu sync.Mutex
	headerClients   map[routedClientCacheKey]*http.Client

	requestGzipSlots chan struct{}
	uploads          routedUploadStats

	breakerMu sync.Mutex
	breakers  map[string]*routerBreakerState

	adaptiveMu sync.Mutex
	adaptive   map[string]*routedModelAdaptiveState

	prefixAffinityOnce sync.Once
	prefixAffinity     *routedPrefixAffinityMap

	legInFlightMu sync.Mutex
	legInFlight   map[string]int

	flopProofOnce sync.Once
	flopProofCh   chan flopProofSubmission

	imageFetcher *routedImageFetcher

	seller atomic.Pointer[sellerRouting]
}

func (m *routerBackendManager) activeImageFetcher() *routedImageFetcher {
	if m != nil && m.imageFetcher != nil {
		return m.imageFetcher
	}
	return defaultRoutedImageFetcher
}

type flopProofSubmission struct {
	submitURL string
	bearer    string
	requestID string
	holdID    string
	proof     string
	model     string
}

type routedUpstreamTarget struct {
	baseURL           string
	apiKey            string
	upstreamID        string
	headerTimeout     time.Duration
	equivalentGroup   string
	verifiedEquiv     *bool
	unlimitedEligible bool
	// zdr is the operator's zero-data-retention flag for this leg
	// (X-Malibu-Trust: zdr). Never inferred.
	zdr bool
}

func isRelayBaseURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.Contains(u.Path, "/_relay/")
}

// unlimitedTargetsFor restricts Unlimited Plan traffic strictly to relay or
// explicitly marked unlimited_eligible upstreams (checked against the full
// configured upstream count totalConfigured so trust/privacy filtering cannot
// narrow a multi-upstream model down to a single non-relay target). Single-target
// models without multi-upstream alternatives rely on coordinator admission only
// covering relay-backed Unlimited models.
func unlimitedTargetsFor(rawTargets []routedUpstreamTarget, totalConfigured int) []routedUpstreamTarget {
	out := make([]routedUpstreamTarget, 0, len(rawTargets))
	for _, t := range rawTargets {
		if t.unlimitedEligible || isRelayBaseURL(t.baseURL) {
			out = append(out, t)
		}
	}
	if len(out) > 0 {
		return out
	}
	if totalConfigured == 1 && len(rawTargets) == 1 {
		return rawTargets
	}
	return nil
}

type routerBreakerState struct {
	failures        int
	openUntil       time.Time
	rateLimitStreak int
	last429At       time.Time
	rateLimitUntil  time.Time
}

func cloneTransportWithHeaderTimeout(d time.Duration) *http.Transport {
	tr := outbound.NewTransport()
	tr.ResponseHeaderTimeout = d
	return tr
}

// routedTransport is the routed backend's transport: HTTP/1.1 only, so large
// concurrent uploads never share a TCP connection.
func routedTransport(headerTimeout time.Duration) *http.Transport {
	tr := outbound.NewHTTP1Transport()
	tr.ResponseHeaderTimeout = headerTimeout
	return tr
}

func routedTransportWithConnectTimeout(connectTimeout, headerTimeout time.Duration) *http.Transport {
	tr := routedTransport(headerTimeout)
	dialer := &net.Dialer{
		Timeout:   connectTimeout,
		KeepAlive: 30 * time.Second,
	}
	tr.DialContext = dialer.DialContext
	if tr.TLSHandshakeTimeout == 0 || connectTimeout < tr.TLSHandshakeTimeout {
		tr.TLSHandshakeTimeout = connectTimeout
	}
	return tr
}

func buildRouterBackendState(
	models []config.RouterBackendModelConfig,
	perModelCap int,
	prevSlots map[string]*routedModelSlots,
	breakerThresh int,
	breakerCooldown time.Duration,
	snapshotVersion int64,
	snapshotSHA256 string,
	discoveredCount int,
	reloadedAt time.Time,
) *routerBackendState {
	return buildRouterBackendStateWithNormalize(
		models,
		perModelCap,
		prevSlots,
		breakerThresh,
		breakerCooldown,
		snapshotVersion,
		snapshotSHA256,
		discoveredCount,
		reloadedAt,
		config.NormalizeModelKey,
	)
}

func buildRouterBackendStateWithNormalize(
	models []config.RouterBackendModelConfig,
	perModelCap int,
	prevSlots map[string]*routedModelSlots,
	breakerThresh int,
	breakerCooldown time.Duration,
	snapshotVersion int64,
	snapshotSHA256 string,
	discoveredCount int,
	reloadedAt time.Time,
	normalizeFn func(string) string,
) *routerBackendState {
	if normalizeFn == nil {
		normalizeFn = config.NormalizeModelKey
	}
	ordered := append([]config.RouterBackendModelConfig(nil), models...)
	byKey := make(map[string]config.RouterBackendModelConfig, len(ordered)*2)
	modelSlots := make(map[string]*routedModelSlots, len(ordered))
	if perModelCap < 1 {
		perModelCap = 1
	}
	for _, m := range ordered {
		if lower := strings.ToLower(strings.TrimSpace(m.ID)); lower != "" {
			if _, exists := byKey[lower]; !exists {
				byKey[lower] = m
			}
		}
		if norm := normalizeFn(m.ID); norm != "" {
			if _, exists := byKey[norm]; !exists {
				byKey[norm] = m
			}
		}
		if prevSlots != nil {
			if existing, ok := prevSlots[m.ID]; ok && existing != nil {
				modelSlots[m.ID] = existing
				continue
			}
		}
		modelSlots[m.ID] = newRoutedModelSlots(perModelCap)
	}
	// Index operator-configured aliases second so primary model IDs always win.
	for _, m := range ordered {
		for _, rawAlias := range m.Aliases {
			alias := strings.TrimSpace(rawAlias)
			if alias == "" || strings.EqualFold(alias, "default") || config.IsPoolModelID(alias) {
				continue
			}
			lower := strings.ToLower(alias)
			if _, exists := byKey[lower]; !exists {
				byKey[lower] = m
			}
			if norm := normalizeFn(alias); norm != "" && norm != "default" {
				if _, exists := byKey[norm]; !exists {
					byKey[norm] = m
				}
			}
		}
	}
	return &routerBackendState{
		ordered:         ordered,
		byKey:           byKey,
		modelSlots:      modelSlots,
		breakerThresh:   max(breakerThresh, 1),
		breakerCooldown: max(breakerCooldown, time.Second),
		snapshotVersion: snapshotVersion,
		snapshotSHA256:  snapshotSHA256,
		discoveredCount: discoveredCount,
		reloadedAt:      reloadedAt,
	}
}

func newRouterBackendManager(cfg config.RouterBackendConfig, keyHashSecret string, nonStreamTimeout time.Duration) *routerBackendManager {
	if !cfg.Enabled {
		return nil
	}
	perModelCap := max(cfg.PerModelConcurrency, 1)
	globalCap := max(cfg.MaxConcurrency, 1)
	secret := strings.TrimSpace(cfg.CacheKeySecret)
	if secret == "" {
		secret = keyHashSecret
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	timeout := time.Duration(max(cfg.TimeoutSeconds, 1)) * time.Second
	nonStreamHeaderTimeout := timeout
	if nonStreamTimeout > nonStreamHeaderTimeout {
		nonStreamHeaderTimeout = nonStreamTimeout
	}
	// Ensure upCtx deadline deterministically fires before Transport.ResponseHeaderTimeout
	// on non-streaming requests so there is no timer race.
	nonStreamHeaderTimeout += 30 * time.Second
	mgr := &routerBackendManager{
		cfg:                     cfg,
		baseModels:              append([]config.RouterBackendModelConfig(nil), cfg.Models...),
		discoveredModels:        nil,
		discoveredBySource:      make(map[string][]config.RouterBackendModelConfig),
		discoveredPresence:      make(map[string]discoveredFieldPresence),
		discoveredPresenceSrc:   make(map[string]map[string]discoveredFieldPresence),
		discoveredFreeVisionSrc: make(map[string][]discoveredFreeVisionEntry),
		client:                  &http.Client{Transport: routedTransport(timeout), CheckRedirect: noRedirect},
		nonStreamClient:         &http.Client{Transport: routedTransport(nonStreamHeaderTimeout), CheckRedirect: noRedirect},
		nonStreamHeaderTimeout:  nonStreamHeaderTimeout,
		billingClient:           &http.Client{Timeout: routedBillingTimeout, CheckRedirect: noRedirect},
		slots:                   newRoutedSlotPool(globalCap, time.Duration(cfg.SlotQueueMaxWaitMs)*time.Millisecond, cfg.SlotQueueMaxDepth),
		acctInFlight:            make(map[string]int),
		cacheSecret:             []byte(secret),
		headerClients:           make(map[routedClientCacheKey]*http.Client),
		requestGzipSlots:        make(chan struct{}, routedGzipConcurrency()),
		breakers:                make(map[string]*routerBreakerState),
		adaptive:                make(map[string]*routedModelAdaptiveState),
	}
	initial := buildRouterBackendState(
		cfg.Models,
		perModelCap,
		nil,
		max(cfg.BreakerFailureThreshold, 1),
		time.Duration(max(cfg.BreakerCooldownSeconds, 1))*time.Second,
		0,
		"",
		0,
		time.Time{},
	)
	mgr.state.Store(initial)
	staticVideos := append([]config.RouterBackendVideoModelConfig(nil), cfg.VideoModels...)
	mgr.mergedVideoModels.Store(&staticVideos)
	return mgr
}

func (m *routerBackendManager) currentState() *routerBackendState {
	if m == nil {
		return nil
	}
	return m.state.Load()
}

// storeStateLocked attaches the current immutable free-access vision map onto
// next before publishing it atomically. Caller must hold m.reloadMu.
func (m *routerBackendManager) storeStateLocked(next *routerBackendState) {
	if next != nil {
		next.freeDiscoveredVision = m.freeDiscoveredVision
	}
	m.state.Store(next)
}

func (m *routerBackendManager) orderedModels() []config.RouterBackendModelConfig {
	st := m.currentState()
	if st == nil {
		return nil
	}
	return st.ordered
}

func (s *Server) trackRoutedHold(holdID string) func() {
	if strings.TrimSpace(holdID) == "" {
		return func() {}
	}
	s.routedMu.Lock()
	if s.routedInFlight == nil {
		s.routedInFlight = make(map[string]struct{})
	}
	s.routedInFlight[holdID] = struct{}{}
	s.routedMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.routedMu.Lock()
			delete(s.routedInFlight, holdID)
			s.routedMu.Unlock()
		})
	}
}

// routedHoldsInFlightSnapshot copies the set of routed holds in flight.
func (s *Server) routedHoldsInFlightSnapshot() map[string]struct{} {
	s.routedMu.Lock()
	defer s.routedMu.Unlock()
	out := make(map[string]struct{}, len(s.routedInFlight))
	for id := range s.routedInFlight {
		out[id] = struct{}{}
	}
	return out
}

func (s *Server) isRoutedHoldInFlight(holdID string) bool {
	if strings.TrimSpace(holdID) == "" {
		return false
	}
	s.routedMu.Lock()
	defer s.routedMu.Unlock()
	_, ok := s.routedInFlight[holdID]
	return ok
}

// resolveRelayBinding derives the measured Relay origin and bearer key under reloadMu.
func (m *routerBackendManager) resolveRelayBinding() (origin, apiKey string, err error) {
	m.reloadMu.Lock()
	baseCopy := append([]config.RouterBackendModelConfig(nil), m.baseModels...)
	cfgCopy := m.cfg
	m.reloadMu.Unlock()
	return resolveMeasuredRelayBinding(cfgCopy, baseCopy)
}

func (m *routerBackendManager) currentPolicy() *RuntimePolicy {
	if m != nil && m.policyFn != nil {
		return m.policyFn()
	}
	return nil
}

// matchModel resolves model to its routed config. A "-free" spelling of the
// free access paid model resolves to the free access route (never the paid
// one), whether or not free access is on.
func (m *routerBackendManager) matchModel(model string) (config.RouterBackendModelConfig, bool) {
	if cfg, ok, handled := m.matchFreeAccessModel(model); handled {
		return cfg, ok
	}
	return m.matchModelBase(model)
}

func (m *routerBackendManager) matchModelBase(model string) (config.RouterBackendModelConfig, bool) {
	st := m.currentState()
	if st == nil {
		return config.RouterBackendModelConfig{}, false
	}
	if entry, ok := st.byKey[strings.ToLower(strings.TrimSpace(model))]; ok {
		return entry, true
	}
	if entry, ok := st.byKey[m.currentPolicy().NormalizeModelKey(model)]; ok {
		return entry, true
	}
	return config.RouterBackendModelConfig{}, false
}

func (m *routerBackendManager) endpointFor(modelCfg config.RouterBackendModelConfig) (baseURL, apiKey string) {
	baseURL = strings.TrimSpace(modelCfg.BaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(m.cfg.BaseURL)
	}
	apiKey = strings.TrimSpace(modelCfg.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(m.cfg.APIKey)
	}
	return strings.TrimRight(baseURL, "/"), apiKey
}

func resolveRoutedHeaderTimeout(upstreamSec, modelSec, globalSec int, defaultTimeout time.Duration) time.Duration {
	if upstreamSec > 0 {
		return time.Duration(upstreamSec) * time.Second
	}
	if modelSec > 0 {
		return time.Duration(modelSec) * time.Second
	}
	if globalSec > 0 {
		return time.Duration(globalSec) * time.Second
	}
	return defaultTimeout
}

func (m *routerBackendManager) upstreamsFor(modelCfg config.RouterBackendModelConfig) []routedUpstreamTarget {
	if len(modelCfg.Upstreams) > 0 {
		targets := make([]routedUpstreamTarget, 0, len(modelCfg.Upstreams))
		modelKey := strings.TrimSpace(modelCfg.APIKey)
		if modelKey == "" {
			modelKey = strings.TrimSpace(m.cfg.APIKey)
		}
		for _, u := range modelCfg.Upstreams {
			baseURL := strings.TrimRight(strings.TrimSpace(u.BaseURL), "/")
			if baseURL == "" {
				continue
			}
			apiKey := strings.TrimSpace(u.APIKey)
			if apiKey == "" {
				apiKey = modelKey
			}
			upstreamID := strings.TrimSpace(u.UpstreamID)
			if upstreamID == "" {
				upstreamID = strings.TrimSpace(modelCfg.UpstreamID)
			}
			targets = append(targets, routedUpstreamTarget{
				baseURL:           baseURL,
				apiKey:            apiKey,
				upstreamID:        upstreamID,
				headerTimeout:     resolveRoutedHeaderTimeout(u.HeaderTimeoutSeconds, modelCfg.HeaderTimeoutSeconds, m.cfg.HeaderTimeoutSeconds, defaultRoutedUpstreamHeaderTimer),
				equivalentGroup:   strings.TrimSpace(u.EquivalentGroup),
				verifiedEquiv:     u.VerifiedEquivalent,
				unlimitedEligible: u.UnlimitedEligible,
				zdr:               u.ZDR,
			})
		}
		if len(targets) > 0 {
			return targets
		}
	}
	baseURL, apiKey := m.endpointFor(modelCfg)
	return []routedUpstreamTarget{{
		baseURL:       baseURL,
		apiKey:        apiKey,
		upstreamID:    strings.TrimSpace(modelCfg.UpstreamID),
		headerTimeout: resolveRoutedHeaderTimeout(0, modelCfg.HeaderTimeoutSeconds, m.cfg.HeaderTimeoutSeconds, 0),
		// A model-level zdr flag covers only the model's own base_url, never
		// the shared global router base_url.
		zdr: modelCfg.ZDR && strings.TrimSpace(modelCfg.BaseURL) != "",
	}}
}

func (m *routerBackendManager) clientForNonStreamHeader(headerTimeout time.Duration) *http.Client {
	if headerTimeout <= m.nonStreamHeaderTimeout {
		return m.nonStreamClient
	}
	m.headerClientsMu.Lock()
	defer m.headerClientsMu.Unlock()
	if m.dynamicNonStreamClient != nil && headerTimeout <= m.dynamicNonStreamHeader {
		return m.dynamicNonStreamClient
	}
	if old := m.dynamicNonStreamClient; old != nil {
		old.CloseIdleConnections()
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	c := &http.Client{
		Transport:     routedTransport(headerTimeout),
		CheckRedirect: noRedirect,
	}
	m.dynamicNonStreamClient = c
	m.dynamicNonStreamHeader = headerTimeout
	return c
}

func (m *routerBackendManager) clientForAttempt(connectTimeout time.Duration, streaming bool) *http.Client {
	return m.clientForAttemptWithNonStreamHeader(connectTimeout, m.nonStreamHeaderTimeout, streaming)
}

func (m *routerBackendManager) clientForAttemptWithNonStreamHeader(connectTimeout, nonStreamHeaderTimeout time.Duration, streaming bool) *http.Client {
	headerTimeout := connectTimeout
	if !streaming {
		headerTimeout = nonStreamHeaderTimeout
		if headerTimeout < connectTimeout {
			headerTimeout = connectTimeout
		}
	}
	key := routedClientCacheKey{
		connectTimeout: connectTimeout,
		headerTimeout:  headerTimeout,
	}
	m.headerClientsMu.Lock()
	defer m.headerClientsMu.Unlock()
	if m.headerClients == nil {
		m.headerClients = make(map[routedClientCacheKey]*http.Client)
	}
	if c, ok := m.headerClients[key]; ok {
		return c
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	c := &http.Client{
		Transport:     routedTransportWithConnectTimeout(connectTimeout, headerTimeout),
		CheckRedirect: noRedirect,
	}
	m.headerClients[key] = c
	return c
}

func (m *routerBackendManager) breakerState(endpoint string) *routerBreakerState {
	if m.breakers == nil {
		m.breakers = make(map[string]*routerBreakerState)
	}
	st, ok := m.breakers[endpoint]
	if !ok {
		st = &routerBreakerState{}
		m.breakers[endpoint] = st
	}
	return st
}

func (m *routerBackendManager) breakerOpen(endpoint string, now time.Time) bool {
	m.breakerMu.Lock()
	defer m.breakerMu.Unlock()
	st := m.breakers[endpoint]
	return st != nil && !st.openUntil.IsZero() && now.Before(st.openUntil)
}

func (m *routerBackendManager) allBreakersOpen(modelCfg config.RouterBackendModelConfig, now time.Time) bool {
	if m == nil {
		return true
	}
	targets := m.filterEligibleTargets(modelCfg, m.upstreamsFor(modelCfg))
	if len(targets) == 0 {
		return true
	}
	for _, target := range targets {
		if !m.breakerOpen(target.baseURL, now) {
			return false
		}
	}
	return true
}

func (m *routerBackendManager) allBreakersOrRateLimited(modelCfg config.RouterBackendModelConfig, now time.Time) (allBroken, allCooled bool) {
	if m == nil {
		return true, false
	}
	_, _, allBroken, allCooled = m.checkEligibleAvailability(modelCfg, m.upstreamsFor(modelCfg), now)
	return allBroken, allCooled
}

func (m *routerBackendManager) recordSuccess(endpoint string) {
	m.breakerMu.Lock()
	if st := m.breakers[endpoint]; st != nil {
		st.failures = 0
		st.openUntil = time.Time{}
		st.rateLimitStreak = 0
		st.last429At = time.Time{}
		st.rateLimitUntil = time.Time{}
	}
	m.breakerMu.Unlock()
}

func (m *routerBackendManager) recordFailure(endpoint string, now time.Time) {
	threshold := max(m.cfg.BreakerFailureThreshold, 1)
	cooldown := time.Duration(max(m.cfg.BreakerCooldownSeconds, 1)) * time.Second
	if st := m.currentState(); st != nil {
		if st.breakerThresh > 0 {
			threshold = st.breakerThresh
		}
		if st.breakerCooldown > 0 {
			cooldown = st.breakerCooldown
		}
	}
	m.breakerMu.Lock()
	st := m.breakerState(endpoint)
	st.failures++
	if st.failures >= threshold {
		st.openUntil = now.Add(cooldown)
	}
	m.breakerMu.Unlock()
}

// acquireSlots takes the account's routed concurrency slot (never waits),
// then one global and one per-model routed slot. With wait.allow and the slot
// queue enabled it waits FIFO for the global/model slots for up to
// router_backend.slot_queue_max_wait_ms, holding the account slot meanwhile;
// ctx ending gives up the place. Refusals hold nothing. The returned release
// is idempotent; waited reports whether the request queued.
func (m *routerBackendManager) acquireSlots(ctx context.Context, modelID, accountID string, accountLimit int, wait routedSlotWait) (release func(), code string, ok, waited bool) {
	release, _, code, ok, waited = m.acquireSlotsWithRemaining(ctx, modelID, accountID, accountLimit, wait)
	return release, code, ok, waited
}

func (m *routerBackendManager) acquireSlotsWithRemaining(ctx context.Context, modelID, accountID string, accountLimit int, wait routedSlotWait) (release func(), remaining int, code string, ok, waited bool) {
	if accountID != "" && accountLimit > 0 {
		m.acctMu.Lock()
		if m.acctInFlight[accountID] >= accountLimit {
			m.acctMu.Unlock()
			return nil, 0, "account_concurrency_exceeded", false, false
		}
		m.acctInFlight[accountID]++
		remaining = max(0, accountLimit-m.acctInFlight[accountID])
		m.acctMu.Unlock()
	}
	var acctOnce sync.Once
	releaseAcct := func() {
		acctOnce.Do(func() {
			if accountID == "" || accountLimit <= 0 {
				return
			}
			m.acctMu.Lock()
			if cur := m.acctInFlight[accountID]; cur <= 1 {
				delete(m.acctInFlight, accountID)
			} else {
				m.acctInFlight[accountID] = cur - 1
			}
			m.acctMu.Unlock()
		})
	}

	var ms *routedModelSlots
	if st := m.currentState(); st != nil {
		ms = st.modelSlots[modelID]
	}
	releaseSlots, ok, waited := m.slots.acquire(ctx, ms, wait)
	if !ok {
		releaseAcct()
		return nil, 0, "routed_backend_busy", false, waited
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			releaseSlots()
			releaseAcct()
		})
	}, remaining, "", true, waited
}

// acquireGlobalAndModelSlots acquires global and per-model routed slots without
// claiming a per-account general routed concurrency slot (used after an
// Unlimited Plan request releases its general lease and wins an Unlimited slot).
func (m *routerBackendManager) acquireGlobalAndModelSlots(ctx context.Context, modelID string, wait routedSlotWait) (func(), string, bool) {
	release, code, ok, _ := m.acquireSlots(ctx, modelID, "", 0, wait)
	return release, code, ok
}

// routedSlotWaitFor decides whether a routed request may wait for a slot.
// Spillover attempts and non-final models[] fallback candidates never wait
// (they have somewhere else to go while the request deadline is fresh);
// demo subjects and instant-signup-bounded accounts never wait, so cheap
// identities cannot hold queue places. The account ID bounds one account's
// waiters; bodyBytes counts against the queued-bytes bound.
func (s *Server) routedSlotWaitFor(r *http.Request, accountID string, spillover bool, bodyBytes int) routedSlotWait {
	if s.routerBackend == nil || !s.routerBackend.slots.queueEnabled() {
		return routedSlotWait{} // queue off: no extra lookups on the hot path
	}
	if spillover || fallbackAttemptLedgerFrom(r) != nil || accountID == "" || strings.HasPrefix(accountID, "demo:") || s.isInstantSignupBounded(accountID) {
		return routedSlotWait{}
	}
	return routedSlotWait{allow: true, key: accountID, bytes: int64(bodyBytes)}
}

func (m *routerBackendManager) cacheKeyFor(cacheScope, upstreamModel string, now time.Time) string {
	bucket := now.UTC().Unix() / int64(routedCacheEpoch.Seconds())
	mac := hmac.New(sha256.New, m.cacheSecret)
	writeLenPrefixed(mac, "spec006-routed-cache-v1")
	var bbuf [8]byte
	binary.BigEndian.PutUint64(bbuf[:], uint64(bucket))
	mac.Write(bbuf[:])
	writeLenPrefixed(mac, cacheScope)
	writeLenPrefixed(mac, upstreamModel)
	sum := mac.Sum(nil)
	return "rk_" + hex.EncodeToString(sum[:16])
}

func writeLenPrefixed(mac interface{ Write([]byte) (int, error) }, s string) {
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(s)))
	_, _ = mac.Write(l[:])
	_, _ = mac.Write([]byte(s))
}

func parseOptionalTokenInt(raw json.RawMessage) (int64, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false, nil
	}
	var i int64
	if err := json.Unmarshal(trimmed, &i); err == nil {
		return i, true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return 0, false, errors.New("token limit must be an integer")
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, false, errors.New("token limit must be an integer")
	}
	if _, trailing := dec.Token(); !errors.Is(trailing, io.EOF) {
		return 0, false, errors.New("token limit must be an integer")
	}
	f, err := strconv.ParseFloat(num.String(), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f ||
		f < float64(math.MinInt64) || f >= math.Ldexp(1, 63) {
		return 0, false, errors.New("token limit must be an integer")
	}
	return int64(f), true, nil
}

func hasNonEmptyHeaderValue(h http.Header, key string) bool {
	for _, v := range h.Values(key) {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// mergeRouterBackendModels appends configured router-only models absent from
// coordinator discovery, upgrades idle zero-provider entries that have a healthy
// routed fallback, omits remaining offline zero-provider entries (preserving
// routing-class entries with objective != ""), and strips local-only node/slot
// capacity fields from active hybrid entries backed by a healthy routed model.
func (s *Server) mergeRouterBackendModels(body map[string]any, poolID string, isDemo bool) {
	if s.routerBackend == nil || !s.cfg.RouterBackend.Enabled || poolID != "" || body == nil {
		return
	}
	data, ok := body["data"].([]any)
	if !ok {
		data = []any{}
	}
	now := s.now().UTC()
	created := s.createdAt
	if created <= 0 {
		created = now.Unix()
	}
	pol := s.policy()
	ordered := s.routerBackend.orderedModels()
	byExistingID := make(map[string][]int, len(data)*2)
	for i, existing := range data {
		if isCoordinatorModelClassEntry(existing) {
			continue
		}
		existingMap, ok := existing.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := existingMap["id"].(string); strings.TrimSpace(id) != "" {
			lower := strings.ToLower(strings.TrimSpace(id))
			byExistingID[lower] = append(byExistingID[lower], i)
			if norm := pol.NormalizeModelKey(id); norm != "" && norm != lower {
				byExistingID[norm] = append(byExistingID[norm], i)
			}
		}
	}
	// Plan idle coordinator placeholder replacements and active hybrid matches
	// before populating seenExactLower so replaced or omitted offline entries
	// do not suppress live routed entries' aliases. When duplicate coordinator
	// rows share a lowercase/normalized key, active rows win and offline rows
	// are left to be omitted.
	orderMatchedExisting := make(map[int]bool, len(ordered))
	upgradeSlotToOrder := make(map[int]int)
	hybridMatchedSlot := make(map[int]bool)
	for orderIdx, m := range ordered {
		normID := pol.NormalizeModelKey(m.ID)
		lowerID := strings.ToLower(strings.TrimSpace(m.ID))
		var matches []int
		seenSlot := map[int]bool{}
		addMatches := func(key string) {
			if key == "" {
				return
			}
			for _, idx := range byExistingID[key] {
				if !seenSlot[idx] {
					seenSlot[idx] = true
					matches = append(matches, idx)
				}
			}
		}
		addMatches(lowerID)
		if normID != lowerID {
			addMatches(normID)
		}
		if len(matches) == 0 {
			continue
		}
		orderMatchedExisting[orderIdx] = true
		if s.routerBackend.allBreakersOpen(m, now) {
			continue
		}
		hasActive := false
		for _, idx := range matches {
			if isActiveCoordinatorCatalogEntry(data[idx]) {
				hasActive = true
				hybridMatchedSlot[idx] = true
			}
		}
		if hasActive {
			continue
		}
		for _, idx := range matches {
			if _, claimed := upgradeSlotToOrder[idx]; !claimed && shouldUpgradeIdleCatalogEntry(data[idx]) {
				upgradeSlotToOrder[idx] = orderIdx
				break
			}
		}
	}
	seenNorm := make(map[string]struct{}, len(data)+len(ordered))
	seenExactLower := make(map[string]bool, len(data)*2+len(ordered))
	for i, item := range data {
		if _, upgraded := upgradeSlotToOrder[i]; upgraded {
			continue
		}
		if shouldUpgradeIdleCatalogEntry(item) {
			continue
		}
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := entry["id"].(string); ok && id != "" {
			seenNorm[pol.NormalizeModelKey(id)] = struct{}{}
			seenExactLower[strings.ToLower(id)] = true
		}
		for _, alias := range extractStringSlice(entry["aliases"]) {
			if alias != "" {
				seenExactLower[strings.ToLower(alias)] = true
			}
		}
	}
	// Reserve all configured model primary IDs before emitting aliases so an
	// alias on one route never claims another model's primary id (even when
	// that model's breakers are currently open).
	for _, m := range ordered {
		if lower := strings.ToLower(strings.TrimSpace(m.ID)); lower != "" {
			seenExactLower[lower] = true
		}
	}
	upgradedEntries := make(map[int]map[string]any, len(upgradeSlotToOrder))
	upgradeOrderToSlot := make(map[int]int, len(upgradeSlotToOrder))
	for slot, orderIdx := range upgradeSlotToOrder {
		upgradeOrderToSlot[orderIdx] = slot
	}
	appendedRouted := make([]any, 0, len(ordered))
	for orderIdx, m := range ordered {
		normID := pol.NormalizeModelKey(m.ID)
		if orderMatchedExisting[orderIdx] {
			if slot, ok := upgradeOrderToSlot[orderIdx]; ok {
				upgradedEntries[slot] = s.buildRoutedModelEntry(m, created, isDemo, seenExactLower)
				if normID != "" {
					seenNorm[normID] = struct{}{}
				}
			}
			continue
		}
		if _, exists := seenNorm[normID]; exists {
			continue
		}
		if s.routerBackend.allBreakersOpen(m, now) {
			continue
		}
		seenNorm[normID] = struct{}{}
		appendedRouted = append(appendedRouted, s.buildRoutedModelEntry(m, created, isDemo, seenExactLower))
	}
	merged := make([]any, 0, len(data)+len(appendedRouted))
	omittedAny := false
	for i, item := range data {
		if upgraded, ok := upgradedEntries[i]; ok {
			merged = append(merged, upgraded)
			continue
		}
		if shouldUpgradeIdleCatalogEntry(item) {
			omittedAny = true
			continue
		}
		if hybridMatchedSlot[i] {
			if entry, ok := item.(map[string]any); ok {
				item = cloneMapWithoutKeys(entry, "provider_count", "ready_provider_count", "total_slots", "slots_free")
			}
		}
		merged = append(merged, item)
	}
	merged = append(merged, appendedRouted...)
	for _, entry := range s.freeAccessModelEntries(created, isDemo, seenExactLower) {
		merged = append(merged, entry)
	}
	for _, entry := range s.autoRoutingModelEntries(created, isDemo, seenExactLower) {
		merged = append(merged, entry)
	}
	if omittedAny {
		survivingIDs := make(map[string]struct{}, len(merged))
		for _, item := range merged {
			if entry, ok := item.(map[string]any); ok {
				if id, ok := entry["id"].(string); ok && id != "" {
					survivingIDs[id] = struct{}{}
				}
			}
		}
		for i, item := range merged {
			if !isCoordinatorModelClassEntry(item) {
				continue
			}
			entry := item.(map[string]any)
			members := extractStringSlice(entry["members"])
			if len(members) == 0 {
				continue
			}
			filtered := make([]any, 0, len(members))
			changed := false
			for _, member := range members {
				if _, ok := survivingIDs[member]; ok {
					filtered = append(filtered, member)
				} else {
					changed = true
				}
			}
			if changed {
				dst := make(map[string]any, len(entry))
				for k, v := range entry {
					dst[k] = v
				}
				dst["members"] = filtered
				merged[i] = dst
			}
		}
	}
	body["data"] = merged
}

func isCoordinatorModelClassEntry(raw any) bool {
	existingMap, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	obj, ok := existingMap["objective"].(string)
	return ok && strings.TrimSpace(obj) != ""
}

func isActiveCoordinatorCatalogEntry(raw any) bool {
	existingMap, ok := raw.(map[string]any)
	if !ok || isCoordinatorModelClassEntry(raw) {
		return false
	}
	avail, hasAvail := existingMap["available"].(bool)
	return !hasAvail || avail
}

func cloneMapWithoutKeys(src map[string]any, drop ...string) map[string]any {
	hasAny := false
	for _, k := range drop {
		if _, exists := src[k]; exists {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return src
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	for _, k := range drop {
		delete(dst, k)
	}
	return dst
}

func shouldUpgradeIdleCatalogEntry(raw any) bool {
	existingMap, ok := raw.(map[string]any)
	if !ok || isCoordinatorModelClassEntry(raw) {
		return false
	}
	if avail, hasAvail := existingMap["available"].(bool); !hasAvail || avail {
		return false
	}
	rawCount, hasCount := existingMap["provider_count"]
	if !hasCount {
		return false
	}
	count, ok := exactJSONNumberInt64(rawCount)
	return ok && count == 0
}

func exactJSONNumberInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		parsed, err := n.Int64()
		if err == nil {
			return parsed, true
		}
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f ||
			f < float64(math.MinInt64) || f >= math.Ldexp(1, 63) {
			return 0, false
		}
		return int64(f), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n ||
			n < float64(math.MinInt64) || n >= math.Ldexp(1, 63) {
			return 0, false
		}
		return int64(n), true
	case float32:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f ||
			f < float64(math.MinInt64) || f >= math.Ldexp(1, 63) {
			return 0, false
		}
		return int64(f), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case uint64:
		if n > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case uint:
		if uint64(n) > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case uint32:
		return int64(n), true
	default:
		return 0, false
	}
}

func (s *Server) buildRoutedModelEntry(m config.RouterBackendModelConfig, created int64, isDemo bool, seenExactLower map[string]bool) map[string]any {
	ownedBy := publicOwnedBy(m.OwnedBy)
	maxOut := s.effectiveRouterMaxOutputTokens(m, isDemo)
	toolChoice := []string{}
	if m.Tools {
		toolChoice = []string{"auto", "none", "required", "named"}
	}
	caps := map[string]any{
		"max_output_tokens": maxOut,
		"vision":            m.Vision,
		"reasoning":         m.Reasoning,
		"tools":             m.Tools,
		"response_format":   m.ResponseFormat,
		"tool_choice":       toolChoice,
	}
	if m.Reasoning {
		caps["supported_reasoning_efforts"] = m.EffectiveSupportedReasoningEfforts()
		caps["reasoning_field"] = m.EffectiveReasoningField()
	}
	if m.Tools && m.EffectiveCustomTools() {
		caps["custom_tools"] = true
	}
	ctxWindow := s.effectiveRouterContextWindow(m)
	if ctxWindow > 0 {
		caps["context_length"] = ctxWindow
		caps["max_context_tokens"] = ctxWindow
	}
	if m.EHBPEnabled && strings.TrimSpace(m.EHBPUpstreamURL) != "" && s.cfg.Features.EHBP.Enabled {
		caps["ehbp"] = true
	}
	entry := map[string]any{
		"id":                   m.ID,
		"object":               "model",
		"created":              routedModelCreatedAt(m, created),
		"owned_by":             ownedBy,
		"available":            true,
		"routed":               true,
		"aliases":              routedModelAliases(m, seenExactLower, s.cfg.Features.PublishPublicModelIDs()),
		"max_output_tokens":    maxOut,
		"supported_parameters": supportedParametersForCapabilities(m.Tools, m.Reasoning, m.ResponseFormat),
		"capabilities":         caps,
	}
	if ctxWindow > 0 {
		entry["context_length"] = ctxWindow
		entry["max_context_tokens"] = ctxWindow
	}
	return entry
}

func supportedParametersForCapabilities(tools, reasoning, responseFormat bool) []string {
	params := []string{"max_tokens", "temperature", "top_p", "stop", "seed", "frequency_penalty", "presence_penalty"}
	if tools {
		params = append(params, "tools", "tool_choice", "parallel_tool_calls")
	}
	if reasoning {
		params = append(params, "reasoning_effort")
	}
	if responseFormat {
		params = append(params, "response_format")
	}
	sort.Strings(params)
	return params
}

func routedModelAliases(m config.RouterBackendModelConfig, seenExactLower map[string]bool, includePublicIDs bool) []string {
	candidates := make([]string, 0, len(m.Aliases)+4)
	candidates = append(candidates, m.Aliases...)
	if includePublicIDs {
		candidates = append(candidates, config.ModelAliases(m.ID, m.Aliases...)...)
	} else {
		candidates = append(candidates, config.ModelAliasesWithoutPublicIDs(m.ID, m.Aliases...)...)
	}
	out := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		alias := strings.TrimSpace(candidate)
		if alias == "" || strings.EqualFold(alias, m.ID) || !isPublicModelID(alias) || strings.HasPrefix(strings.ToLower(alias), "pool/") {
			continue
		}
		lower := strings.ToLower(alias)
		if seenExactLower[lower] {
			continue
		}
		seenExactLower[lower] = true
		out = append(out, alias)
		if len(out) >= 64 {
			break
		}
	}
	return out
}

func (s *Server) effectiveRouterMaxOutputTokens(m config.RouterBackendModelConfig, isDemo bool) int64 {
	return s.effectiveRouterMaxOutputTokensWithPolicy(m, isDemo, s.policy())
}

func (s *Server) effectiveRouterMaxOutputTokensWithPolicy(m config.RouterBackendModelConfig, isDemo bool, p *RuntimePolicy) int64 {
	if p == nil {
		p = s.policy()
	}
	limits := p.Limits
	var limit int64
	if explicit, ok := limits.ExplicitModelMaxOutputTokens(m.ID); ok && explicit > 0 {
		limit = explicit
		if m.MaxOutputTokens > 0 && m.MaxOutputTokens < limit {
			limit = m.MaxOutputTokens
		}
	} else if m.MaxOutputTokens > 0 {
		limit = m.MaxOutputTokens
	} else if s.cfg.RouterBackend.Discovery.Enabled {
		if s.cfg.RouterBackend.Discovery.DefaultMaxOutputTokens > 0 {
			limit = s.cfg.RouterBackend.Discovery.DefaultMaxOutputTokens
		} else {
			limit = defaultDiscoveryMaxOutputTokens
		}
	} else {
		limit = limits.MaxOutputTokensForModel(m.ID)
	}
	if isDemo && limits.DemoMaxTokensPerRequest > 0 && limits.DemoMaxTokensPerRequest < limit {
		limit = limits.DemoMaxTokensPerRequest
	}
	return limit
}

// routedOmittedMaxOutputTokens returns the output cap for a plaintext routed
// request that names no output limit, given the request's resolved ceiling
// (effectiveRouterMaxOutputTokensWithPolicy, the /v1/models value). The EHBP
// lane does not use it: it cannot see a limit inside the sealed body. For a
// model with a configured max_output_tokens it is
// min(router_backend.default_omitted_max_output_tokens, ceiling); a model
// without one keeps the ceiling. The caller MUST use the returned value both as the upstream
// cap and as the billing hold's MaxOutputTokensBound, so the hold never sits
// below what the upstream may generate.
func (s *Server) routedOmittedMaxOutputTokens(m config.RouterBackendModelConfig, ceiling int64) int64 {
	if m.MaxOutputTokens <= 0 || ceiling <= 0 {
		return ceiling
	}
	if def := s.cfg.RouterBackend.EffectiveDefaultOmittedMaxOutputTokens(); def > 0 && def < ceiling {
		return def
	}
	return ceiling
}

func (s *Server) coordinatorServesModel(ctx context.Context, model string) (bool, error) {
	if strings.TrimSpace(model) == "" {
		return false, nil
	}
	cached, err := s.statusFromPoolz(ctx)
	if err != nil {
		return false, err
	}
	pol := s.policy()
	norm := pol.NormalizeModelKey(model)
	lower := strings.ToLower(strings.TrimSpace(model))
	for _, m := range cached.Models {
		if strings.ToLower(strings.TrimSpace(m.ID)) == lower || pol.NormalizeModelKey(m.ID) == norm {
			return m.Available || m.ProviderCount > 0, nil
		}
	}
	for id := range cached.ServingMaxContextTokens {
		if strings.ToLower(strings.TrimSpace(id)) == lower || pol.NormalizeModelKey(id) == norm {
			return true, nil
		}
	}
	return false, nil
}

type routedBillingAdmitRequest struct {
	// offlineNoUnlimited / offlineNoPass (never sent) mark a lane that cannot
	// serve Unlimited or Malibu Pass (EHBP): offline admit refuses those
	// classes for it before reserving anything.
	offlineNoUnlimited bool
	offlineNoPass      bool

	HoldID               string `json:"hold_id,omitempty"`
	AccountID            string `json:"account_id"`
	RequestID            string `json:"request_id"`
	Model                string `json:"model"`
	Funding              string `json:"funding"`
	Day                  string `json:"day"`
	MaxPromptTokensBound int64  `json:"max_prompt_tokens_bound"`
	MaxOutputTokensBound int64  `json:"max_output_tokens_bound"`
	ClampOutputTokens    bool   `json:"clamp_output_tokens,omitempty"`
	// KeyID is the calling API key (SPEC-052-R006); the coordinator decodes
	// this body strictly, so it must run a version that knows the field.
	KeyID string `json:"key_id,omitempty"`
	// VideoInput carries optional bounded video-input metering hints (#64).
	VideoInput *routedVideoInputPayload `json:"video_input,omitempty"`
	// FreeAccess asks for the free access admit (router_backend.free_access).
	// A coordinator that does not know the field refuses the body, so a free
	// request is never admitted as a paid one.
	FreeAccess bool `json:"free_access,omitempty"`
	// AccountVerified reports whether the gateway verified an OAuth identity
	// (github or google) for account_id (sent only on free access admits;
	// defaults false).
	AccountVerified bool `json:"account_verified,omitempty"`
	// CacheWrite says the request forwards prompt-cache breakpoints to a
	// Claude upstream, which then bills cache writes above the input rate:
	// the coordinator reserves the prompt at its cache-write rate and
	// prices reported cache-write tokens at it. A coordinator that does
	// not know the field refuses the body, so such a request is never
	// admitted at the plain input rate. Never sent offline.
	CacheWrite bool `json:"cache_write,omitempty"`
	// UnlimitedOverflow asks the coordinator to apply the account's
	// payg_overflow busy behavior (sent only for a request without
	// X-Wait-For-Slot whose account reported payg_overflow), and
	// UnlimitedSlotsFull says this gateway's Unlimited slots for the
	// account are all taken (unlimited_busy_behavior.go). Never sent offline.
	UnlimitedOverflow  bool `json:"unlimited_overflow,omitempty"`
	UnlimitedSlotsFull bool `json:"unlimited_slots_full,omitempty"`
	// ChildKey marks a request authenticated by a reseller child key
	// (mp_subkey1...). Coordinator enforces strict PAYG-USDC-only isolation.
	ChildKey bool `json:"child_key,omitempty"`
}

type routedBillingAdmitResponse struct {
	// clampedAfter is the refusal code a clamped retry answered (set by
	// admitRoutedBillingWithBalanceClamp, never sent on the wire).
	clampedAfter      string
	HoldID            string `json:"hold_id"`
	AccountID         string `json:"account_id"`
	RequestID         string `json:"request_id"`
	Model             string `json:"model"`
	NormalizedModel   string `json:"normalized_model"`
	Funding           string `json:"funding"`
	Day               string `json:"day"`
	MaxOutputTokens   int64  `json:"max_output_tokens,omitempty"`
	BoundCredits      int64  `json:"bound_credits"`
	PromoBoundCredits int64  `json:"promo_bound_credits,omitempty"`
	StripeFunded      bool   `json:"stripe_funded,omitempty"`
	WholesaleApplied  bool   `json:"wholesale_applied,omitempty"`
	// UnlimitedApplied marks a zero-bound Unlimited Plan hold (SPEC-005
	// Appendix I); unlimited_plan.go applies its gateway rules.
	UnlimitedApplied bool `json:"unlimited_applied,omitempty"`
	// PassApplied marks a zero-bound Malibu Pass hold; pass_plan.go applies
	// its traffic class and replica-safe RPM limit.
	PassApplied bool   `json:"pass_applied,omitempty"`
	PassTier    string `json:"pass_tier,omitempty"`
	PassRPM     int    `json:"pass_rpm_limit,omitempty"`
	// UnlimitedAgents is the subscription's agent count on an Unlimited
	// admit (0 from an older coordinator defaults to 1 legacy seat =
	// unlimitedSlotsPerSeat, i.e. 5 concurrent slots).
	UnlimitedAgents int `json:"unlimited_agents,omitempty"`
	// UnlimitedLane ("fast" or "slow") and UnlimitedDailyResetMs come with an
	// Unlimited admit for the X-Malibu-Priority and X-Malibu-Daily-Reset-At
	// response headers (absent from an older coordinator).
	UnlimitedLane         string `json:"unlimited_lane,omitempty"`
	UnlimitedDailyResetMs int64  `json:"unlimited_daily_reset_ms,omitempty"`
	// UnlimitedDebtPct and UnlimitedDebtWarning come with a slow-lane
	// Unlimited admit for the X-Malibu-Slow-Lane-Debt early-warning header
	// (SPEC-005 I.13a; absent from an older coordinator).
	UnlimitedDebtPct     int  `json:"unlimited_debt_pct,omitempty"`
	UnlimitedDebtWarning bool `json:"unlimited_debt_warning,omitempty"`
	// BillingMode is "payg_overflow" on a prepaid hold an Unlimited
	// subscriber's busy slots or slow lane overflowed onto PAYG credits;
	// BusyBehavior is the account's Unlimited busy behavior on an Unlimited
	// or overflow admit (both absent from an older coordinator).
	BillingMode  string `json:"billing_mode,omitempty"`
	BusyBehavior string `json:"busy_behavior,omitempty"`
	// FreeAccessApplied is the coordinator's confirmation of a zero-bound
	// free access hold.
	FreeAccessApplied         bool   `json:"free_access_applied,omitempty"`
	FreeAccessTier            string `json:"free_access_tier,omitempty"`
	PromptRatePerMtok         int64  `json:"prompt_rate_per_mtok"`
	PromptCacheHitRatePerMtok int64  `json:"prompt_cache_hit_rate_per_mtok"`
	CompletionRateMtok        int64  `json:"completion_rate_per_mtok"`
	GlobalMultiplierPPM       int64  `json:"global_multiplier_ppm"`
	// PromptCacheWritePPM is the hold's cache-write multiple of the prompt
	// rate, set only for a cache_write admit; the close carries
	// cache_write_prompt_tokens only when it is set.
	PromptCacheWritePPM         int64  `json:"prompt_cache_write_ppm,omitempty"`
	VideoPricingMode            string `json:"video_pricing_mode,omitempty"`
	VideoMaxUnits               int64  `json:"video_max_units,omitempty"`
	VideoUnitRate               int64  `json:"video_unit_rate,omitempty"`
	VideoBoundCredits           int64  `json:"video_bound_credits,omitempty"`
	VideoRateCardSHA256         string `json:"video_rate_card_sha256,omitempty"`
	VideoVisualIncludedInPrompt bool   `json:"video_visual_included_in_prompt,omitempty"`
	// OfflineEligible, PrepaidAvailableCredits and KeyRemainingCredits are
	// the coordinator's offline-admission snapshot (SPEC-005 §2.1d item 6);
	// routed_offline_admit.go keeps them for an outage.
	OfflineEligible         bool   `json:"offline_eligible,omitempty"`
	PrepaidAvailableCredits int64  `json:"prepaid_available_credits,omitempty"`
	KeyRemainingCredits     *int64 `json:"key_remaining_credits,omitempty"`
	// The rest of an offline admit v2/v3 snapshot (sent with offline_eligible):
	// protocol version, per-hold late-admit cap, long-context prefill tiers
	// (nil when not reported), Unlimited headroom and prompt weight, Pass
	// headroom, weights, and slot limit, free access requests left.
	OfflineAdmitVersion         int                  `json:"offline_admit_version,omitempty"`
	LateAdmitMaxCredits         int64                `json:"late_admit_max_credits,omitempty"`
	LongContextPrefillTiers     *[]routedOfflineTier `json:"long_context_prefill_tiers,omitempty"`
	UnlimitedOfflineUnits       int64                `json:"unlimited_offline_units,omitempty"`
	UnlimitedInputWeightPPM     int64                `json:"unlimited_input_weight_ppm,omitempty"`
	PassOfflineUnits            int64                `json:"pass_offline_units,omitempty"`
	PassInputWeightPPM          int64                `json:"pass_input_weight_ppm,omitempty"`
	PassCachedWeightPPM         int64                `json:"pass_cached_weight_ppm,omitempty"`
	PassMaxConcurrentSlots      int                  `json:"pass_max_concurrent_slots,omitempty"`
	FreeAccessRemainingRequests int64                `json:"free_access_remaining_requests,omitempty"`
	FreeAccessGlobalRemaining   int64                `json:"free_access_global_remaining,omitempty"`
	// Offline marks a hold this gateway admitted offline. Set only locally
	// by tryRoutedOfflineAdmit, never decoded from a coordinator answer.
	Offline bool `json:"-"`
	// offlinePassSlotRelease releases the local Pass slot reserved by an
	// offline Pass admit (unexported, never decoded from JSON).
	offlinePassSlotRelease func()
}

// ptrInt64 returns a pointer to a copy of v.
func ptrInt64(v int64) *int64 { return &v }

// routedRedriveCachedTokens applies routedCloseCachedTokens to a journaled
// close. A record without the rate (written before it was journaled) keeps
// its recorded count, the behaviour it was written under.
func routedRedriveCachedTokens(cached int64, hitRatePerMtok *int64) int64 {
	if hitRatePerMtok == nil {
		if cached < 0 {
			return 0
		}
		return cached
	}
	return routedCloseCachedTokens(cached, *hitRatePerMtok)
}

// routedCloseCachedTokens is the cached_prompt_tokens a routed close sends:
// the count only when the admit response carried a nonzero
// prompt_cache_hit_rate_per_mtok, else 0 (omitted from the body). A
// coordinator from before prompt-cache-hit billing (#102) never returns that
// rate, rejects the field, and charges cached tokens at the prompt rate; the
// current one prices cached tokens at the prompt rate too when the hold's hit
// rate is 0 (effectiveRoutedCacheRate), so dropping the count loses nothing.
func routedCloseCachedTokens(cached, hitRatePerMtok int64) int64 {
	if hitRatePerMtok <= 0 || cached < 0 {
		return 0
	}
	return cached
}

// routedCloseCacheWriteTokens is the cache_write_prompt_tokens a routed close
// sends: the upstream-reported cache-write count, within the prompt tokens
// not already counted as cached, and only on a hold admitted with
// cache_write (a nonzero prompt_cache_write_ppm); otherwise 0 (omitted).
func routedCloseCacheWriteTokens(write, prompt, cached, writePPM int64) int64 {
	if writePPM <= 0 || write <= 0 {
		return 0
	}
	return min(write, max(prompt-cached, 0))
}

// routedRequestMayWritePromptCache reports whether the routed request
// forwards buyer prompt-cache breakpoints, which happens only on a
// /v1/messages request with breakpoints, a credential cache scope, and a
// route whose Claude-native passthrough is on (the upstream id decides per
// attempt, so any Claude target counts).
func routedRequestMayWritePromptCache(modelCfg config.RouterBackendModelConfig, targets []routedUpstreamTarget, hints *anthropicNativeHints, cacheSalt string) bool {
	if hints == nil || cacheSalt == "" || modelCfg.DisableAnthropicNative || !hints.carriesCacheControl() {
		return false
	}
	for _, t := range targets {
		if config.IsAnthropicClaudeModel(t.upstreamID) {
			return true
		}
	}
	return false
}

// routedCloseCompatCacheWriteDrops counts close compat retries that dropped a
// non-zero cache_write_prompt_tokens after a 400 invalid_request_body reply.
var routedCloseCompatCacheWriteDrops atomic.Int64

// buildRoutedPayloadForCacheDrop is overridable in tests to cover rebuild
// failures when dropping prompt-cache breakpoints.
var buildRoutedPayloadForCacheDrop = buildRoutedRequestPayloadDetailed

// routedBillingCloseRequest: cached_prompt_tokens is omitted when zero. A
// coordinator from before prompt-cache-hit billing (#102) decodes this body
// strictly and does not know the field; the current coordinator reads a
// missing value as 0. The other fields are the pre-#102 set.
type routedBillingCloseRequest struct {
	HoldID             string `json:"hold_id"`
	PromptTokens       int64  `json:"prompt_tokens"`
	CachedPromptTokens int64  `json:"cached_prompt_tokens,omitempty"`
	// CacheWritePromptTokens is sent only on a hold admitted with
	// cache_write (see routedCloseCacheWriteTokens).
	CacheWritePromptTokens int64                    `json:"cache_write_prompt_tokens,omitempty"`
	CompletionTokens       int64                    `json:"completion_tokens"`
	VideoInput             *routedVideoInputPayload `json:"video_input,omitempty"`
	UseBound               bool                     `json:"use_bound"`
	UseBoundObserved       bool                     `json:"use_bound_observed,omitempty"`
	SettleReason           string                   `json:"settle_reason"`
	// Seller attribution (SPEC-005), set only for seller-served closes.
	SupplierOfferID     string `json:"supplier_offer_id,omitempty"`
	SellerAccountID     string `json:"seller_account_id,omitempty"`
	SellerPayoutAddress string `json:"seller_payout_address,omitempty"`
	SellerEarnedCredits int64  `json:"seller_earned_credits,omitempty"`
}

type routedBillingCloseResponse struct {
	ChargeID                  int64  `json:"charge_id"`
	HoldID                    string `json:"hold_id"`
	RequestID                 string `json:"request_id"`
	Funding                   string `json:"funding"`
	PromptTokens              int64  `json:"prompt_tokens"`
	CachedPromptTokens        int64  `json:"cached_prompt_tokens"`
	CompletionTokens          int64  `json:"completion_tokens"`
	VideoPricingMode          string `json:"video_pricing_mode,omitempty"`
	VideoBilledUnits          int64  `json:"video_billed_units,omitempty"`
	VideoCredits              int64  `json:"video_credits,omitempty"`
	VideoVisualTokensDeducted int64  `json:"video_visual_tokens_deducted,omitempty"`
	GrossCredits              int64  `json:"gross_credits"`
	ProviderCredits           int64  `json:"provider_credits"`
	OperatorCredits           int64  `json:"operator_credits"`
	SettleReason              string `json:"settle_reason"`
	// OverdraftCredits is the USDC deficit increase an offline hold's close
	// caused (SPEC-005 §2.1d item 6); absent on every other close.
	OverdraftCredits int64 `json:"overdraft_credits,omitempty"`
	// sellerDropped: the coordinator refused the seller the close named and
	// the close settled without it (closeRoutedBillingWithResponse). Not
	// part of the wire answer.
	sellerDropped bool
}

type routedBillingHTTPError struct {
	Status    int
	Type      string
	Code      string
	Message   string
	RawStatus int
	RawCode   string
	// RetryAfter is the coordinator's wait on plan_slow_lane_paced.
	RetryAfter time.Duration
	// PaceReason is the coordinator's closed-vocabulary internal pace
	// classification on plan_slow_lane_paced (logs/busy-retry only; never
	// emitted in buyer-facing responses).
	PaceReason string
	// BusyBehavior is the account's Unlimited busy behavior reported on a
	// plan_slots_busy or plan_slow_lane_paced refusal, and OverflowDeclined
	// says a PAYG overflow was tried and the balance could not cover it (the
	// request is refused at once, never held). Internal only.
	BusyBehavior     string
	OverflowDeclined bool
	// Unclampable marks an internal 402 refusal where retrying with
	// ClampOutputTokens=true cannot succeed (no prepaid row, zero available,
	// Stripe-blocked, or legacy routed_model_billing_unsupported).
	Unclampable bool
	// ClampRetry marks the error of the clamped second admit attempt; an
	// offline admit never follows it.
	ClampRetry bool
	// clampAfter is the first attempt's refusal code on a ClampRetry error
	// (SPEC-006-R046 item 6: only insufficient_balance may move an
	// unreachable clamp retry to the free lane).
	clampAfter string
	// NeverConnected marks a transport failure that proves the request never
	// reached the coordinator (no connection was made, or it was never sent).
	NeverConnected bool
}

func (e *routedBillingHTTPError) Error() string {
	return fmt.Sprintf("routed billing HTTP %d (%s): %s", e.Status, e.Code, e.Message)
}

func (s *Server) admitRoutedBilling(ctx context.Context, req routedBillingAdmitRequest) (routedBillingAdmitResponse, *routedBillingHTTPError) {
	var out routedBillingAdmitResponse
	err := s.callRoutedBillingJSON(ctx, routedBillingAdmitPath, req, &out)
	if err != nil {
		return routedBillingAdmitResponse{}, err
	}
	if strings.TrimSpace(out.HoldID) == "" {
		return routedBillingAdmitResponse{}, &routedBillingHTTPError{
			Status: http.StatusServiceUnavailable, Type: "server_error", Code: "routed_billing_unavailable",
			Message: "Service temporarily unavailable. Please try again shortly.", RawStatus: http.StatusOK,
		}
	}
	return out, nil
}

func newGatewayRoutedHoldID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "rh_" + hex.EncodeToString(buf[:]), nil
}

// admitRoutedBillingWithBalanceClamp attempts a standard routed admission first,
// and on a balance, allowance, or key-budget refusal with MaxOutputTokensBound > 1,
// retries once with ClampOutputTokens=true and a fresh gateway-generated hold_id
// so high-max-output models remain usable without colliding with RequestID retries
// (MalibuAI/malibu-core#268).
func (s *Server) admitRoutedBillingWithBalanceClamp(ctx context.Context, req routedBillingAdmitRequest) (routedBillingAdmitResponse, *routedBillingHTTPError) {
	// The caller sends its own hold id (routedOfflineAdmitHoldID): a late
	// admit of the same request reuses it, and an ambiguous first admit is
	// cancelled by it (journalAmbiguousAdmitCancel).
	req.ClampOutputTokens = false
	mark := s.offlineAdmit.sealMark(req.AccountID, req.KeyID)
	ctx1, cancel1 := context.WithTimeout(ctx, routedBillingTimeout)
	resp, err := s.admitRoutedBilling(ctx1, req)
	cancel1()
	s.observeRoutedAdmitForOfflineSince(req, resp, err, &mark)
	if err == nil {
		return resp, nil
	}
	if (err.Code != "insufficient_balance" && err.Code != "allowance_exhausted" && err.Code != "key_budget_exceeded") ||
		err.Unclampable || err.RawCode == "routed_model_billing_unsupported" || req.MaxOutputTokensBound <= 1 {
		return routedBillingAdmitResponse{}, err
	}
	clampHoldID, idErr := newGatewayRoutedHoldID()
	if idErr != nil {
		// ClampRetry: the first attempt was a definite refusal, so this is
		// neither an outage (no offline admit) nor an ambiguous admit.
		return routedBillingAdmitResponse{}, &routedBillingHTTPError{
			Status:     http.StatusServiceUnavailable,
			Type:       "server_error",
			Code:       "routed_billing_unavailable",
			Message:    "Service temporarily unavailable. Please try again shortly.",
			ClampRetry: true,
			clampAfter: err.Code,
		}
	}
	clampReq := req
	clampReq.HoldID = clampHoldID
	clampReq.ClampOutputTokens = true
	ctx2, cancel2 := context.WithTimeout(ctx, routedBillingTimeout)
	resp2, err2 := s.admitRoutedBilling(ctx2, clampReq)
	cancel2()
	if err2 == nil {
		if strings.TrimSpace(resp2.HoldID) == "" || resp2.MaxOutputTokens <= 0 || resp2.MaxOutputTokens > req.MaxOutputTokensBound {
			cancelHoldID := strings.TrimSpace(resp2.HoldID)
			if cancelHoldID == "" {
				cancelHoldID = clampHoldID
			}
			s.cancelPreDispatchRoutedHold(req, cancelHoldID, "invalid_clamped_admit", resp2.Funding, resp2.Day, false)
			return routedBillingAdmitResponse{}, &routedBillingHTTPError{
				Status:     http.StatusServiceUnavailable,
				Type:       "server_error",
				Code:       "routed_billing_unavailable",
				Message:    "Service temporarily unavailable. Please try again shortly.",
				ClampRetry: true,
				clampAfter: err.Code,
			}
		}
		resp2.clampedAfter = err.Code
		return resp2, nil
	}
	// Attempt 1 already validated the base JSON schema on the coordinator, so a
	// 400 invalid_request_body on Attempt 2 (which adds only hold_id and
	// clamp_output_tokens) uniquely identifies an older DisallowUnknownFields coordinator.
	if err2.RawStatus == http.StatusBadRequest && err2.RawCode == "invalid_request_body" {
		return routedBillingAdmitResponse{}, err
	}
	if err2.RawStatus < 400 || err2.RawStatus >= 500 {
		// As for a first admit: blocked from offline admit. A restart drops
		// an unjournaled block safely: it also drops the id-less dedupe
		// state that could adopt the id, and an unwritten cancel leaves the
		// hold open (closed by its owner or the reaper).
		s.offlineAdmit.markRequestKnown(req.AccountID, req.RequestID)
		s.cancelPreDispatchRoutedHold(req, clampHoldID, journal.RoutedSettleReasonAdmitRetryAmbiguous, req.Funding, req.Day, true)
		s.offlineAdmit.markRequestKnown(req.AccountID, req.RequestID)
	}
	err2.ClampRetry = true
	err2.clampAfter = err.Code
	return routedBillingAdmitResponse{}, err2
}

// journalAmbiguousAdmitCancel journals a zero-credit cancel of a first admit
// that failed ambiguously (transport error or 5xx: the coordinator may have
// committed the hold) and was not admitted offline, so the reaper never
// charges a refused request at its bound. Recovery sends it after the
// ambiguous-admit grace and seals it on 404. None is written after a failed
// dial (no hold can exist) or once the journal is at half its byte cap. The
// request id is blocked from offline admit whether or not the cancel is written (an adopted id would
// be served under a new hold whose late admit finds the request settled).
func (s *Server) journalAmbiguousAdmitCancel(req routedBillingAdmitRequest, admitErr *routedBillingHTTPError) {
	if !routedOfflineTrigger(admitErr) || admitErr.ClampRetry || admitErr.NeverConnected || req.HoldID == "" || s.journal == nil {
		return
	}
	// Blocked from offline admit whether or not the cancel is written (kept
	// in memory past scans; only an id-less retry in this process can reuse
	// the id): marked before the write and again after it, for a pass that
	// scanned before the record landed.
	s.offlineAdmit.markRequestKnown(req.AccountID, req.RequestID)
	defer s.offlineAdmit.markRequestKnown(req.AccountID, req.RequestID)
	if !s.routedOfflineJournalHasRoom() {
		slog.Warn("journal at half its byte cap: no zero-credit cancel for an ambiguous routed admit",
			"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", req.HoldID)
		return
	}
	if err := s.journal.WriteEffect(journal.Record{
		Version:            journal.RecordVersion,
		Kind:               journal.KindEffect,
		AccountID:          req.AccountID,
		RequestID:          req.RequestID + journal.RoutedHoldRequestIDInfix + req.HoldID,
		Effect:             journal.EffectRoutedClose,
		WrittenAtUnixMS:    s.now().UTC().UnixMilli(),
		RoutedHoldID:       req.HoldID,
		RoutedSettleReason: journal.RoutedSettleReasonAdmitRetryAmbiguous,
		RoutedModel:        req.Model,
		RoutedFunding:      req.Funding,
		RoutedDay:          req.Day,
	}); err != nil {
		slog.Warn("failed to journal zero-credit cancel for an ambiguous routed admit",
			"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", req.HoldID, "admit_status", admitErr.RawStatus, "journal_error", err)
	}
}

// cancelPreDispatchRoutedHold performs best-effort zero-credit cancellation by
// holdID for a hold that never dispatched upstream (invalid_clamped_admit or
// admit_retry_ambiguous), journaling EffectRoutedClose under a hold-scoped
// RequestID so it can never collide with a subsequent buyer retry reusing
// req.RequestID / Idempotency-Key.
func (s *Server) cancelPreDispatchRoutedHold(req routedBillingAdmitRequest, holdID, reason, funding, day string, journalOnNotFound bool) {
	var cancelErr *routedBillingHTTPError
	for attempt := 0; attempt < 2; attempt++ {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), routedBillingTimeout)
		cancelErr = s.closeRoutedBilling(closeCtx, routedBillingCloseRequest{
			HoldID:       holdID,
			SettleReason: reason,
		})
		closeCancel()
		isTerminal4xx := cancelErr != nil && cancelErr.RawStatus >= 400 && cancelErr.RawStatus < 500 && cancelErr.RawStatus != http.StatusTooManyRequests
		if cancelErr == nil || cancelErr.Status == http.StatusNotFound || cancelErr.Status == http.StatusConflict || isTerminal4xx {
			break
		}
	}
	if cancelErr == nil || cancelErr.Status == http.StatusConflict || (!journalOnNotFound && cancelErr.Status == http.StatusNotFound) {
		return
	}
	if s.journal != nil {
		if wErr := s.journal.WriteEffect(journal.Record{
			Version:            journal.RecordVersion,
			Kind:               journal.KindEffect,
			AccountID:          req.AccountID,
			RequestID:          req.RequestID + journal.RoutedHoldRequestIDInfix + holdID,
			Effect:             journal.EffectRoutedClose,
			WrittenAtUnixMS:    s.now().UTC().UnixMilli(),
			RoutedHoldID:       holdID,
			RoutedUseBound:     false,
			RoutedSettleReason: reason,
			RoutedModel:        req.Model,
			RoutedFunding:      funding,
			RoutedDay:          day,
		}); wErr != nil {
			slog.Warn("failed to journal zero-credit cancel for pre-dispatch routed hold",
				"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", holdID, "reason", reason, "close_error", cancelErr, "journal_error", wErr)
		}
		return
	}
	if cancelErr.Status != http.StatusNotFound {
		slog.Warn("failed to cancel pre-dispatch routed hold",
			"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", holdID, "reason", reason, "error", cancelErr)
	}
}

func (s *Server) closeRoutedBilling(ctx context.Context, req routedBillingCloseRequest) *routedBillingHTTPError {
	_, err := s.closeRoutedBillingWithResponse(ctx, req)
	return err
}

func (s *Server) closeRoutedBillingWithResponse(ctx context.Context, req routedBillingCloseRequest) (routedBillingCloseResponse, *routedBillingHTTPError) {
	var out routedBillingCloseResponse
	err := s.callRoutedBillingJSON(ctx, routedBillingClosePath, req, &out)
	// Preserve zero compat floor during gateway-first rolling deploys or
	// coordinator rollbacks: an older DisallowUnknownFields coordinator rejects
	// use_bound_observed with 400 invalid_request_body.
	// The same holds for cache_write_prompt_tokens during gateway-first
	// skew or after a coordinator rollback (even for an in-flight hold that
	// froze prompt_cache_write_ppm, the rolled-back coordinator ignores it
	// and closes at the plain prompt rate, strictly within the hold bound).
	// Log and count any drop so an unintended undercharge stays observable.
	if err != nil && (req.UseBoundObserved || req.CacheWritePromptTokens != 0) && err.RawStatus == http.StatusBadRequest && err.RawCode == "invalid_request_body" {
		if req.CacheWritePromptTokens != 0 {
			routedCloseCompatCacheWriteDrops.Add(1)
			slog.Warn("routed billing close compat retry dropped cache_write_prompt_tokens",
				"hold_id", req.HoldID,
				"cache_write_prompt_tokens", req.CacheWritePromptTokens,
				"use_bound_observed", req.UseBoundObserved,
				"settle_reason", req.SettleReason,
			)
		}
		compatReq := req
		compatReq.UseBoundObserved = false
		compatReq.CacheWritePromptTokens = 0
		out = routedBillingCloseResponse{}
		err = s.callRoutedBillingJSON(ctx, routedBillingClosePath, compatReq, &out)
	}
	// routed_hold_seller_mismatch leaves the hold active (unlike other 409s).
	// Retry once without seller fields so actual buyer usage settles cleanly
	// instead of stalling until the reaper closes at BoundCredits.
	if err != nil && err.RawStatus == http.StatusConflict && err.RawCode == "routed_hold_seller_mismatch" &&
		(req.SupplierOfferID != "" || req.SellerAccountID != "" || req.SellerPayoutAddress != "") {
		slog.Warn("routed billing close hit seller mismatch; retrying without seller attribution",
			"hold_id", cutHoldSellerLogValue(req.HoldID),
			"offer_id", cutHoldSellerLogValue(req.SupplierOfferID),
			"settle_reason", req.SettleReason,
		)
		noSeller := req
		noSeller.SupplierOfferID = ""
		noSeller.SellerAccountID = ""
		noSeller.SellerPayoutAddress = ""
		noSeller.SellerEarnedCredits = 0
		out, err = s.closeRoutedBillingWithResponse(ctx, noSeller)
		out.sellerDropped = err == nil
		return out, err
	}
	return out, err
}

// coordinatorBillingCall is one service-token call to a coordinator billing
// lane (routed §2.1d, media §2.1e). transportFailed is set when no usable
// HTTP answer came back (unreachable, unencodable, unreadable).
type coordinatorBillingCall struct {
	status          int
	body            []byte
	transportFailed bool
	// neverConnected: the request provably never reached the coordinator.
	neverConnected bool
}

// doCoordinatorBillingJSON sends payload (nil for GET) to the coordinator
// buyer listener with the gateway service token, without redirects, and
// reads at most maxBody bytes of the answer.
func (s *Server) doCoordinatorBillingJSON(ctx context.Context, method, path string, payload any, timeout time.Duration, maxBody int64) coordinatorBillingCall {
	return s.doCoordinatorBillingJSONWithBearer(ctx, method, path, payload, timeout, maxBody, s.cfg.Coordinator.UpstreamCoordinatorBearer())
}

// doCoordinatorBillingJSONWithBearer is doCoordinatorBillingJSON with the
// given gateway credential (the payout credential for seller-ledger routes).
func (s *Server) doCoordinatorBillingJSONWithBearer(ctx context.Context, method, path string, payload any, timeout time.Duration, maxBody int64, bearer string) coordinatorBillingCall {
	base := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	if base == "" {
		return coordinatorBillingCall{transportFailed: true, neverConnected: true}
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return coordinatorBillingCall{transportFailed: true, neverConnected: true}
		}
		body = bytes.NewReader(raw)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, base+path, body)
	if err != nil {
		return coordinatorBillingCall{transportFailed: true, neverConnected: true}
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.DefaultClient
	if s.routerBackend != nil && s.routerBackend.billingClient != nil && timeout <= routedBillingTimeout {
		client = s.routerBackend.billingClient
	} else {
		client = &http.Client{
			Transport: s.coordinatorBillingTransport,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return coordinatorBillingCall{transportFailed: true, neverConnected: CoordinatorDialFailed(err)}
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return coordinatorBillingCall{transportFailed: true}
	}
	return coordinatorBillingCall{status: resp.StatusCode, body: respBody}
}

// CoordinatorDialFailed reports a transport error that proves no connection
// was made (a failed dial or a refused connection), so the coordinator never
// saw the request. Any other error (timeout, reset, EOF, TLS) is ambiguous.
// The coordinator retry transport (cmd/gateway) uses the same test to decide
// which admits it may re-send.
func CoordinatorDialFailed(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// buyerBalanceRefusal maps the coordinator's shared balance refusals (every
// gateway-metered lane) to the buyer answer; what names the job in the
// allowance message.
func buyerBalanceRefusal(code, what string) (int, string, string, string) {
	switch code {
	case "insufficient_balance":
		return http.StatusPaymentRequired, "insufficient_balance", "insufficient_balance", "Insufficient balance. " + malibuPlansOffer + "."
	case "key_budget_exceeded":
		return http.StatusPaymentRequired, "insufficient_quota", "key_budget_exceeded", keyBudgetExceededMessage
	default:
		return http.StatusTooManyRequests, "insufficient_quota", "allowance_exhausted", "Daily stake allowance exhausted for " + what
	}
}

func (s *Server) callRoutedBillingJSON(ctx context.Context, path string, payload any, out any) *routedBillingHTTPError {
	call := s.doCoordinatorBillingJSON(ctx, http.MethodPost, path, payload, routedBillingTimeout, 64<<10)
	if call.transportFailed || call.status >= 500 {
		return &routedBillingHTTPError{
			Status: http.StatusServiceUnavailable, Type: "server_error", Code: "routed_billing_unavailable",
			Message: "Service temporarily unavailable. Please try again shortly.", RawStatus: call.status,
			NeverConnected: call.transportFailed && call.neverConnected,
		}
	}
	if call.status >= 200 && call.status < 300 {
		if out != nil {
			if err := json.Unmarshal(call.body, out); err != nil {
				return &routedBillingHTTPError{
					Status: http.StatusServiceUnavailable, Type: "server_error", Code: "routed_billing_unavailable",
					Message: "Service temporarily unavailable. Please try again shortly.", RawStatus: call.status,
				}
			}
		}
		return nil
	}
	if call.status == http.StatusNotFound && path == routedBillingAdmitPath {
		return &routedBillingHTTPError{
			Status: http.StatusServiceUnavailable, Type: "server_error", Code: "routed_billing_unavailable",
			Message: "Service temporarily unavailable. Please try again shortly.", RawStatus: call.status,
		}
	}
	var env struct {
		Error struct {
			Type         string `json:"type"`
			Code         string `json:"code"`
			Message      string `json:"message"`
			RetryAfterMs int64  `json:"retry_after_ms"`
			PaceReason   string `json:"pace_reason"`
			Unclampable  bool   `json:"unclampable"`
			// busy_behavior and overflow_declined ride on plan_slots_busy
			// and plan_slow_lane_paced (internal wire only).
			BusyBehavior     string `json:"busy_behavior"`
			OverflowDeclined bool   `json:"overflow_declined"`
		} `json:"error"`
	}
	_ = json.Unmarshal(call.body, &env)
	switch env.Error.Code {
	case "plan_slow_lane_paced":
		ms := env.Error.RetryAfterMs
		if ms <= 0 {
			ms = 1000
		} else if ms > 3_600_000 {
			ms = 3_600_000
		}
		wait := time.Duration(ms) * time.Millisecond
		return &routedBillingHTTPError{Status: http.StatusTooManyRequests, Type: "rate_limit_exceeded", Code: "plan_slow_lane_paced", Message: unlimitedPacedHTTPMessage(env.Error.OverflowDeclined), RawStatus: call.status, RawCode: env.Error.Code, RetryAfter: wait, PaceReason: normalizeInternalPaceReason(env.Error.PaceReason),
			BusyBehavior: normalizeUnlimitedBusyBehavior(env.Error.BusyBehavior), OverflowDeclined: env.Error.OverflowDeclined}
	case "pass_slow_lane_paced":
		ms := env.Error.RetryAfterMs
		if ms <= 0 {
			ms = 60_000
		} else if ms > 3_600_000 {
			ms = 3_600_000
		}
		wait := time.Duration(ms) * time.Millisecond
		return &routedBillingHTTPError{Status: http.StatusTooManyRequests, Type: "rate_limit_exceeded", Code: "pass_slow_lane_paced", Message: "Request pacing is active; retry after Retry-After.", RawStatus: call.status, RawCode: env.Error.Code, RetryAfter: wait}
	case "routed_model_unpriced":
		return &routedBillingHTTPError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "routed_model_unpriced", Message: "Model has no active pricing", RawStatus: call.status, RawCode: env.Error.Code}
	case "insufficient_balance", "key_budget_exceeded", "allowance_exhausted":
		st, typ, code, msg := buyerBalanceRefusal(env.Error.Code, "this request")
		return &routedBillingHTTPError{Status: st, Type: typ, Code: code, Message: msg, RawStatus: call.status, RawCode: env.Error.Code, Unclampable: env.Error.Unclampable}
	case "model_not_allowed_for_key":
		return &routedBillingHTTPError{Status: http.StatusForbidden, Type: "permission_error", Code: "model_not_allowed_for_key", Message: keyModelNotAllowedMessage, RawStatus: call.status, RawCode: env.Error.Code}
	case "routed_model_billing_unsupported":
		// Legacy Coordinator compatibility during rolling deploys: an unfunded
		// account with no allowance grant or prepaid balance row maps to 402
		// insufficient_balance while preserving RawStatus/RawCode for offline
		// refusal observation. Gateway-side wholesale/selector checks still
		// emit 403 routed_model_billing_unsupported directly.
		st, typ, code, msg := buyerBalanceRefusal("insufficient_balance", "this request")
		return &routedBillingHTTPError{Status: st, Type: typ, Code: code, Message: msg, RawStatus: call.status, RawCode: env.Error.Code, Unclampable: true}
	case "plan_slots_busy":
		return &routedBillingHTTPError{Status: http.StatusTooManyRequests, Type: "rate_limit_exceeded", Code: "plan_slots_busy", Message: "All Unlimited plan agent slots are busy; retry when one finishes", RawStatus: call.status, RawCode: env.Error.Code,
			BusyBehavior: normalizeUnlimitedBusyBehavior(env.Error.BusyBehavior), OverflowDeclined: env.Error.OverflowDeclined}
	case "pass_slots_busy":
		return &routedBillingHTTPError{Status: http.StatusTooManyRequests, Type: "rate_limit_exceeded", Code: "pass_slots_busy", Message: "Pass concurrent request limit reached; retry shortly.", RawStatus: call.status, RawCode: env.Error.Code}
	case "routed_hold_conflict":
		return &routedBillingHTTPError{Status: http.StatusConflict, Type: "invalid_request_error", Code: "duplicate_request_id", Message: "Request ID has already been used", RawStatus: call.status, RawCode: env.Error.Code}
	case "routed_hold_not_found":
		return &routedBillingHTTPError{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "routed_hold_not_found", Message: "Billing hold not found", RawStatus: call.status, RawCode: env.Error.Code}
	default:
		if path == routedBillingAdmitPath {
			return &routedBillingHTTPError{
				Status: http.StatusServiceUnavailable, Type: "server_error", Code: "routed_billing_unavailable",
				Message:   "Service temporarily unavailable. Please try again shortly.",
				RawStatus: call.status, RawCode: env.Error.Code,
			}
		}
		return &routedBillingHTTPError{
			Status: call.status, Type: env.Error.Type, Code: env.Error.Code, Message: env.Error.Message,
			RawStatus: call.status, RawCode: env.Error.Code,
		}
	}
}

// buildRoutedRequestPayload rebuilds the outbound upstream request body from a
// strict field and message allowlist, setting store=false, stripping user, and
// deriving an opaque rotating prompt_cache_key.
func buildRoutedRequestPayload(
	rawBody []byte,
	chat chatRequest,
	modelCfg config.RouterBackendModelConfig,
	upstreamID string,
	maxCompletionTokens int64,
	cacheKey string,
) ([]byte, error) {
	return buildRoutedRequestPayloadWithHints(rawBody, chat, modelCfg, upstreamID, maxCompletionTokens, cacheKey, nil, "")
}

// anthropicCacheSaltFor returns the per-credential prompt-cache salt for
// Claude upstreams: the credential's routed cache key, or "" when the request
// has no credential scope (then cache_control is not forwarded at all).
func anthropicCacheSaltFor(cacheScope, cacheKey string) string {
	if strings.TrimSpace(cacheScope) == "" {
		return ""
	}
	return cacheKey
}

func buildRoutedRequestPayloadWithHints(
	rawBody []byte,
	chat chatRequest,
	modelCfg config.RouterBackendModelConfig,
	upstreamID string,
	maxCompletionTokens int64,
	cacheKey string,
	hints *anthropicNativeHints,
	cacheSalt string,
) ([]byte, error) {
	body, _, err := buildRoutedRequestPayloadDetailed(rawBody, chat, modelCfg, upstreamID, maxCompletionTokens, cacheKey, hints, cacheSalt)
	return body, err
}

func buildRoutedRequestPayloadDetailed(
	rawBody []byte,
	chat chatRequest,
	modelCfg config.RouterBackendModelConfig,
	upstreamID string,
	maxCompletionTokens int64,
	cacheKey string,
	hints *anthropicNativeHints,
	cacheSalt string,
) ([]byte, map[string]bool, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &rawMap); err != nil {
		return nil, nil, err
	}
	allowRemote := modelCfg.AllowRemoteImageURLs || modelCfg.EffectiveInlineRemoteImageURLs()
	msgs, err := rebuildAllowlistedMessages(rawMap["messages"], modelCfg.Vision, allowRemote)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(upstreamID) == "" {
		upstreamID = modelCfg.UpstreamID
	}
	out := map[string]any{
		"model":                 upstreamID,
		"messages":              msgs,
		"max_completion_tokens": maxCompletionTokens,
		"store":                 false,
	}
	if cacheKey != "" {
		out["prompt_cache_key"] = cacheKey
	}
	if chat.Stream {
		out["stream"] = true
		out["stream_options"] = map[string]any{"include_usage": true}
	} else if _, ok := rawMap["stream"]; ok {
		out["stream"] = false
	}
	var logprobsTrue bool
	if rawLP, ok := rawMap["logprobs"]; ok && !bytes.Equal(bytes.TrimSpace(rawLP), []byte("null")) {
		var lp bool
		if err := json.Unmarshal(rawLP, &lp); err != nil {
			return nil, nil, &routedClientRequestError{code: "invalid_request", message: "logprobs must be a boolean"}
		}
		logprobsTrue = lp
	}
	var hasTopLogprobs bool
	var topLogprobs int64
	if rawTLP, ok := rawMap["top_logprobs"]; ok && !bytes.Equal(bytes.TrimSpace(rawTLP), []byte("null")) {
		trimmed := bytes.TrimSpace(rawTLP)
		s := string(trimmed)
		var n int64
		if strings.HasPrefix(s, "-") || strings.ContainsAny(s, ".eE") || json.Unmarshal(trimmed, &n) != nil || n < 0 || n > routedMaxTopLogprobs {
			return nil, nil, &routedClientRequestError{code: "invalid_request", message: "top_logprobs must be an integer between 0 and 20"}
		}
		hasTopLogprobs = true
		topLogprobs = n
	}
	if hasTopLogprobs && !logprobsTrue {
		return nil, nil, &routedClientRequestError{code: "invalid_request", message: "top_logprobs requires logprobs: true"}
	}
	if logprobsTrue {
		if !modelCfg.EffectiveLogprobs() {
			return nil, nil, &routedClientRequestError{code: "unsupported_parameter", message: "logprobs is not supported on this model"}
		}
		if !chat.Stream {
			capVal, hasCap := explicitMaxOutputTokens(rawMap)
			// dispatchRoutedChatWithPolicy clamps maxCompletionTokens to min(modelMax, max_tokens, max_completion_tokens),
			// so checking both explicit capVal and maxCompletionTokens guarantees outbound max_completion_tokens <= 512.
			if !hasCap || capVal > routedMaxNonStreamLogprobsTokens || maxCompletionTokens <= 0 || maxCompletionTokens > routedMaxNonStreamLogprobsTokens {
				return nil, nil, &routedClientRequestError{
					code:    "invalid_request",
					message: fmt.Sprintf("logprobs require stream: true or max_tokens <= %d", routedMaxNonStreamLogprobsTokens),
				}
			}
		}
		out["logprobs"] = true
		if hasTopLogprobs {
			out["top_logprobs"] = topLogprobs
		}
	}
	nativeCustomAllowed := modelCfg.Tools && modelCfg.EffectiveCustomTools()
	emulateCustomTools := modelCfg.Tools && !nativeCustomAllowed
	var emulatedCustomTools map[string]bool
	var declaredFunctionNames map[string]bool
	for _, key := range []string{
		"temperature", "top_p", "stop", "presence_penalty",
		"frequency_penalty", "seed", "response_format", "tools", "tool_choice",
		"parallel_tool_calls",
	} {
		if val, ok := rawMap[key]; ok && !bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
			var decoded any
			if err := json.Unmarshal(val, &decoded); err != nil {
				return nil, nil, &routedClientRequestError{code: "invalid_request", message: fmt.Sprintf("invalid %s", key)}
			}
			switch key {
			case "tools":
				normTools, emuNames, fnNames, err := validateAndNormalizeRoutedToolsWithEmulation(decoded, nativeCustomAllowed, emulateCustomTools)
				if err != nil {
					return nil, nil, err
				}
				decoded = normTools
				emulatedCustomTools = emuNames
				declaredFunctionNames = fnNames
			case "tool_choice":
				normChoice, choiceCustomName, err := validateAndNormalizeRoutedToolChoiceWithEmulation(decoded, nativeCustomAllowed, emulateCustomTools)
				if err != nil {
					return nil, nil, err
				}
				if choiceCustomName != "" {
					if declaredFunctionNames[choiceCustomName] {
						return nil, nil, &routedClientRequestError{
							code:    "invalid_tool_choice",
							message: fmt.Sprintf("tool_choice type \"custom\" cannot select function tool %q", choiceCustomName),
						}
					}
					if emulateCustomTools {
						if emulatedCustomTools == nil {
							emulatedCustomTools = make(map[string]bool)
						}
						emulatedCustomTools[choiceCustomName] = true
					}
				} else if emulateCustomTools && len(emulatedCustomTools) > 0 {
					// Check the normalized choice so a typeless {"function": ...}
					// choice is checked too.
					if choiceMap, ok := normChoice.(map[string]any); ok {
						if typ, _ := choiceMap["type"].(string); strings.EqualFold(strings.TrimSpace(typ), "function") {
							if fnMap, ok := choiceMap["function"].(map[string]any); ok {
								if targetName, _ := fnMap["name"].(string); emulatedCustomTools[targetName] {
									return nil, nil, &routedClientRequestError{
										code:    "invalid_tool_choice",
										message: fmt.Sprintf("tool_choice type \"function\" cannot select custom tool %q", targetName),
									}
								}
							}
						}
					}
				}
				decoded = normChoice
			}
			out[key] = decoded
		}
	}
	reasoningCtrl, err := extractChatReasoningEffortControls(rawMap)
	if err != nil {
		return nil, nil, err
	}
	if reasoningCtrl.present {
		if !modelCfg.Reasoning && reasoningCtrl.effort != "none" {
			code := "unsupported_parameter"
			if reasoningCtrl.source != "reasoning_effort" {
				code = "invalid_request"
			}
			return nil, nil, &routedClientRequestError{
				code:    code,
				message: fmt.Sprintf("%s %q is not supported on this model", reasoningCtrl.source, strings.TrimSpace(reasoningCtrl.effort)),
			}
		}
		norm, valid := config.NormalizeRoutedReasoningEffort(modelCfg, reasoningCtrl.effort)
		if !valid {
			code := "unsupported_parameter"
			if reasoningCtrl.source != "reasoning_effort" {
				code = "invalid_request"
			}
			return nil, nil, &routedClientRequestError{
				code:    code,
				message: fmt.Sprintf("%s %q is not supported", reasoningCtrl.source, strings.TrimSpace(reasoningCtrl.effort)),
			}
		}
		out["reasoning_effort"] = norm
	}
	// GPT-5/6 family routes reject reasoning_effort="none" when tools are
	// supplied; promote "none" to "low" (when supported) so tool calls succeed.
	if toolsVal, hasTools := out["tools"]; hasTools {
		if toolItems, _ := toolsVal.([]any); len(toolItems) > 0 {
			if eff, _ := out["reasoning_effort"].(string); eff == "none" && config.IsOpenAIGPT5Or6Model(modelCfg.ID, upstreamID) {
				for _, supported := range modelCfg.EffectiveSupportedReasoningEfforts() {
					if supported == "low" {
						out["reasoning_effort"] = "low"
						break
					}
				}
			}
		}
	}
	if !nativeCustomAllowed {
		if emulateCustomTools {
			if err := rewriteEmulatedCustomToolHistoryInMessages(msgs); err != nil {
				return nil, nil, err
			}
		} else {
			if msgs, _ := out["messages"].([]map[string]any); len(msgs) > 0 {
				for _, msg := range msgs {
					if tcs, ok := msg["tool_calls"].([]map[string]any); ok {
						for _, tc := range tcs {
							if typ, _ := tc["type"].(string); strings.EqualFold(strings.TrimSpace(typ), "custom") {
								return nil, nil, &routedClientRequestError{code: "unsupported_tool_type", message: "custom tool calls are not supported on this route"}
							}
							if _, hasCustom := tc["custom"]; hasCustom {
								return nil, nil, &routedClientRequestError{code: "unsupported_tool_type", message: "custom tool calls are not supported on this route"}
							}
						}
					}
				}
			}
		}
	}
	// The upstream id alone decides: a non-Claude failover leg of a claude-*
	// catalog model must not receive Anthropic-native fields.
	if hints != nil && !modelCfg.DisableAnthropicNative && config.IsAnthropicClaudeModel(upstreamID) {
		applyAnthropicNativeHints(out, hints, cacheSalt)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	return encoded, emulatedCustomTools, nil
}

func (s *Server) effectiveRouterContextWindow(m config.RouterBackendModelConfig) int {
	if m.ContextWindow > 0 {
		return m.ContextWindow
	}
	if s.cfg.RouterBackend.Discovery.DefaultContextWindow > 0 {
		return s.cfg.RouterBackend.Discovery.DefaultContextWindow
	}
	return 32768
}

type routedClientRequestError struct {
	code    string
	message string
}

func (e *routedClientRequestError) Error() string {
	return e.message
}

func (s *Server) willDispatchRouted(ctx context.Context, r *http.Request, model string) (config.RouterBackendModelConfig, bool, error) {
	if s == nil || s.routerBackend == nil {
		return config.RouterBackendModelConfig{}, false, nil
	}
	modelCfg, isRouted := s.routerBackend.matchModel(model)
	if !isRouted {
		return config.RouterBackendModelConfig{}, false, nil
	}
	// The free access route is served only by the gateway's free path; the
	// fleet never takes it (and never bills it as the paid model).
	if modelCfg.FreeAccess {
		return modelCfg, true, nil
	}
	// A TEE-routed model is served only by its configured TEE route: provider
	// pool nodes advertising the same id never take its traffic.
	if isTEERoutedModel(modelCfg) {
		return modelCfg, true, nil
	}
	// X-Malibu-Trust tee and zdr are served only by routed legs; the fleet
	// is never in either tier.
	if r != nil && trustTierRequiresRoutedTier(trustTierFromContext(r.Context())) {
		return modelCfg, true, nil
	}
	if modelCfg.AllowSpillover && r != nil && hasNonEmptyHeaderValue(r.Header, poolSelectHeader) {
		return config.RouterBackendModelConfig{}, false, nil
	}
	// A hybrid model whose caller opted out of spillover (X-Malibu-Spillover:
	// false) stays on the local pool even when no provider is online: the
	// caller sees no_provider_available instead of a routed-lane refusal or an
	// upstream dispatch.
	if modelCfg.AllowSpillover && r != nil && !spilloverHeaderAllows(r) {
		return config.RouterBackendModelConfig{}, false, nil
	}
	candidates := make([]string, 0, 2+len(modelCfg.Aliases))
	seen := make(map[string]struct{}, 2+len(modelCfg.Aliases))
	addCandidate := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, trimmed)
	}
	addCandidate(model)
	addCandidate(modelCfg.ID)
	for _, alias := range modelCfg.Aliases {
		addCandidate(alias)
	}
	for _, candidate := range candidates {
		coordServes, poolErr := s.coordinatorServesModel(ctx, candidate)
		if poolErr != nil {
			if s.routedDispatchSurvivesPoolzOutage(poolErr) {
				// The coordinator is unreachable past the last-good /poolz
				// window: the fleet cannot serve without it, so the routed
				// leg (offline admit) is the only path that can.
				return modelCfg, true, nil
			}
			return config.RouterBackendModelConfig{}, false, poolErr
		}
		if coordServes {
			return modelCfg, false, nil
		}
	}
	return modelCfg, true, nil
}

// routedDispatchSurvivesPoolzOutage reports whether a routed model keeps its
// routed dispatch when /poolz cannot answer: only with offline admit on, and
// only when the coordinator looks down (no HTTP answer, or a 5xx). A 4xx
// (operator key refused, or anything else), an unreadable answer or a
// cancelled caller fail closed as before: the coordinator is up, so the fleet
// must not be bypassed at routed rates. So does a /poolz failure within 30 s
// of an admit the coordinator answered.
func (s *Server) routedDispatchSurvivesPoolzOutage(poolErr error) bool {
	if !s.offlineAdmitConfig().Enabled || poolErr == nil || errors.Is(poolErr, context.Canceled) {
		return false
	}
	s.offlineAdmit.mu.Lock()
	answered := s.offlineAdmit.answeredAt
	s.offlineAdmit.mu.Unlock()
	if d := s.now().Sub(answered); !answered.IsZero() && d >= 0 && d < 30*time.Second {
		return false
	}
	var statusErr *poolzStatusError
	if errors.As(poolErr, &statusErr) {
		return statusErr.code >= 500
	}
	// No HTTP answer: only a failed dial, a refused connection or a timeout
	// means down. A TLS, certificate, DNS or proxy error is a
	// misconfiguration of a coordinator that may be up, and fails closed.
	var urlErr *url.Error
	if !errors.As(poolErr, &urlErr) {
		return false
	}
	if CoordinatorDialFailed(poolErr) {
		var dnsErr *net.DNSError
		return !errors.As(poolErr, &dnsErr)
	}
	return urlErr.Timeout()
}

// isTEERoutedModel reports whether m is pinned to a TEE route: EHBP is
// enabled and an EHBP upstream is configured.
func isTEERoutedModel(m config.RouterBackendModelConfig) bool {
	return m.EHBPEnabled && strings.TrimSpace(m.EHBPUpstreamURL) != ""
}

func routedModelCreatedAt(m config.RouterBackendModelConfig, fallback int64) int64 {
	if m.CreatedAt > 0 {
		return m.CreatedAt
	}
	if ts := config.DefaultCatalogCreatedAt(m.ID, m.UpstreamID); ts > 0 {
		return ts
	}
	if fallback > 0 {
		return fallback
	}
	return time.Now().UTC().Unix()
}

// normalizeRoutedFunctionTool rebuilds a function tool from its allowlisted
// fields only: name, description, parameters and strict, nested under
// "function" (the flat form is accepted and rewritten). Every other field,
// buyer cache_control included, is dropped: tools lead the upstream
// prompt-cache prefix, ahead of the per-credential cache scope, so a
// tools-only cache entry would be shared.
func normalizeRoutedFunctionTool(tool map[string]any, index int) (map[string]any, string, error) {
	src := tool
	prefix := fmt.Sprintf("tools[%d]", index)
	if rawFn, ok := tool["function"]; ok && rawFn != nil {
		fn, ok := rawFn.(map[string]any)
		if !ok {
			return nil, "", &routedClientRequestError{code: "invalid_tools", message: prefix + ".function must be an object"}
		}
		src = fn
		prefix += ".function"
	}
	name, ok := src["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return nil, "", &routedClientRequestError{code: "invalid_tools", message: prefix + ".name is required"}
	}
	fn := map[string]any{"name": name}
	if v, ok := src["description"]; ok && v != nil {
		desc, ok := v.(string)
		if !ok {
			return nil, "", &routedClientRequestError{code: "invalid_tools", message: prefix + ".description must be a string"}
		}
		fn["description"] = desc
	}
	if v, ok := src["parameters"]; ok && v != nil {
		params, ok := v.(map[string]any)
		if !ok {
			return nil, "", &routedClientRequestError{code: "invalid_tools", message: prefix + ".parameters must be an object"}
		}
		fn["parameters"] = params
	}
	if v, ok := src["strict"]; ok && v != nil {
		strict, ok := v.(bool)
		if !ok {
			return nil, "", &routedClientRequestError{code: "invalid_tools", message: prefix + ".strict must be a boolean"}
		}
		fn["strict"] = strict
	}
	return map[string]any{"type": "function", "function": fn}, name, nil
}

// routedUnsupportedToolTypeError refuses a tool the routed lane cannot price.
// Provider-side tools (web search, code execution, file search and the
// like) run upstream with per-call fees and injected results that the rate
// card does not cover, so only function tools (and custom tools where the
// model allows them) are accepted.
func routedUnsupportedToolTypeError(index int, typ string) error {
	if strings.TrimSpace(typ) == "" {
		return &routedClientRequestError{code: "unsupported_tool_type", message: fmt.Sprintf("tools[%d].type is required; only function tools are supported on this route", index)}
	}
	return &routedClientRequestError{code: "unsupported_tool_type", message: fmt.Sprintf("tools[%d].type %q is not supported; only function tools are supported on this route", index, typ)}
}

func validateAndNormalizeRoutedTools(raw any, customAllowed bool) (any, error) {
	out, _, _, err := validateAndNormalizeRoutedToolsWithEmulation(raw, customAllowed, false)
	return out, err
}

func validateAndNormalizeRoutedToolsWithEmulation(raw any, nativeCustomAllowed, emulateCustomTools bool) (any, map[string]bool, map[string]bool, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, nil, nil, &routedClientRequestError{code: "invalid_tools", message: "tools must be an array"}
	}
	if len(items) == 0 {
		return raw, nil, nil, nil
	}
	out := make([]any, len(items))
	var emulated map[string]bool
	var declaredFunctions map[string]bool
	for i, item := range items {
		tool, ok := item.(map[string]any)
		if !ok {
			return nil, nil, nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("tools[%d] must be an object", i)}
		}
		var typ string
		rawType, hasType := tool["type"]
		if hasType && rawType != nil {
			s, ok := rawType.(string)
			if !ok {
				return nil, nil, nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("tools[%d].type must be a string", i)}
			}
			typ = s
		}
		_, hasCustom := tool["custom"]
		if (!hasType || rawType == nil) && !hasCustom {
			// A typeless or type:null entry with a function object (or flat
			// name) is rebuilt strictly as a function tool, dropping any other
			// keys; entries with neither are refused below.
			if _, isFn := tool["function"].(map[string]any); isFn {
				typ = "function"
			} else if _, hasName := tool["name"]; hasName {
				typ = "function"
			}
		}
		if !strings.EqualFold(strings.TrimSpace(typ), "custom") {
			if hasCustom && !nativeCustomAllowed {
				return nil, nil, nil, &routedClientRequestError{code: "unsupported_tool_type", message: "custom tools are not supported on this route"}
			}
			if !strings.EqualFold(strings.TrimSpace(typ), "function") {
				return nil, nil, nil, routedUnsupportedToolTypeError(i, typ)
			}
			clean, fnName, err := normalizeRoutedFunctionTool(tool, i)
			if err != nil {
				return nil, nil, nil, err
			}
			if emulated[fnName] {
				return nil, nil, nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("tools contains duplicate tool name %q", fnName)}
			}
			if declaredFunctions == nil {
				declaredFunctions = make(map[string]bool)
			}
			declaredFunctions[fnName] = true
			out[i] = clean
			continue
		}
		if !nativeCustomAllowed && !emulateCustomTools {
			return nil, nil, nil, &routedClientRequestError{code: "unsupported_tool_type", message: "custom tools are not supported on this route"}
		}
		cleanCustom, err := normalizeAndValidateRoutedCustomToolEntry(tool)
		if err != nil {
			return nil, nil, nil, err
		}
		if emulateCustomTools {
			customObj, _ := cleanCustom["custom"].(map[string]any)
			name, _ := customObj["name"].(string)
			if declaredFunctions[name] || emulated[name] {
				return nil, nil, nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("tools contains duplicate tool name %q", name)}
			}
			if emulated == nil {
				emulated = make(map[string]bool)
			}
			emulated[name] = true
			out[i] = map[string]any{
				"type":     "function",
				"function": responsesCustomToolAsFunction(customObj),
			}
		} else {
			out[i] = cleanCustom
		}
	}
	return out, emulated, declaredFunctions, nil
}

func normalizeAndValidateRoutedCustomToolEntry(tool map[string]any) (map[string]any, error) {
	src, hasCustomObj := tool["custom"].(map[string]any)
	if hasCustomObj {
		for k := range tool {
			if k != "type" && k != "custom" {
				return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("custom tool has unexpected top-level field %q", k)}
			}
		}
	} else if _, rawCustomPresent := tool["custom"]; rawCustomPresent {
		return nil, &routedClientRequestError{code: "invalid_tools", message: "tool.custom must be an object"}
	} else {
		src = tool
	}
	for k := range src {
		if hasCustomObj && k != "name" && k != "description" && k != "format" {
			return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("custom tool has unsupported field %q", k)}
		}
		if !hasCustomObj && k != "type" && k != "name" && k != "description" && k != "format" {
			return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("custom tool has unsupported field %q", k)}
		}
	}
	name, _ := src["name"].(string)
	if strings.TrimSpace(name) == "" {
		return nil, &routedClientRequestError{code: "invalid_tools", message: "custom tool name is required"}
	}
	custom := map[string]any{"name": name}
	if rawDesc, hasDesc := src["description"]; hasDesc && rawDesc != nil {
		desc, ok := rawDesc.(string)
		if !ok {
			return nil, &routedClientRequestError{code: "invalid_tools", message: "custom tool description must be a string"}
		}
		if desc != "" {
			custom["description"] = desc
		}
	}
	if rawFmt, hasFmt := src["format"]; hasFmt && rawFmt != nil {
		cleanFmt, err := normalizeAndValidateCustomToolFormat(rawFmt)
		if err != nil {
			return nil, err
		}
		custom["format"] = cleanFmt
	}
	return map[string]any{
		"type":   "custom",
		"custom": custom,
	}, nil
}

func normalizeAndValidateCustomToolFormat(raw any) (map[string]any, error) {
	if raw == nil {
		return nil, nil
	}
	fmtMap, ok := raw.(map[string]any)
	if !ok || len(fmtMap) == 0 {
		return nil, &routedClientRequestError{code: "invalid_tools", message: "custom tool format must be a non-empty object"}
	}
	typ, _ := fmtMap["type"].(string)
	switch typ {
	case "text":
		for k := range fmtMap {
			if k != "type" {
				return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("text format does not support field %q", k)}
			}
		}
		return map[string]any{"type": "text"}, nil
	case "grammar":
		src := fmtMap
		isNested := false
		if rawNested, hasNested := fmtMap["grammar"]; hasNested {
			for k := range fmtMap {
				if k != "type" && k != "grammar" {
					return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("grammar format does not support field %q alongside grammar", k)}
				}
			}
			nested, ok := rawNested.(map[string]any)
			if !ok {
				return nil, &routedClientRequestError{code: "invalid_tools", message: "custom tool grammar must be an object"}
			}
			src = nested
			isNested = true
		} else {
			for k := range fmtMap {
				if k != "type" && k != "syntax" && k != "definition" {
					return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("grammar format does not support field %q", k)}
				}
			}
		}
		syntax, _ := src["syntax"].(string)
		definition, defOK := src["definition"].(string)
		if (syntax != "regex" && syntax != "lark") || !defOK || definition == "" {
			return nil, &routedClientRequestError{code: "invalid_tools", message: "custom tool grammar requires syntax (regex or lark) and non-empty definition"}
		}
		for k := range src {
			if k != "syntax" && k != "definition" && (isNested || k != "type") {
				return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("custom tool grammar has unsupported field %q", k)}
			}
		}
		return map[string]any{
			"type": "grammar",
			"grammar": map[string]any{
				"syntax":     syntax,
				"definition": definition,
			},
		}, nil
	default:
		return nil, &routedClientRequestError{code: "invalid_tools", message: fmt.Sprintf("unsupported custom tool format type %q", typ)}
	}
}

func validateAndNormalizeRoutedToolChoice(raw any, customAllowed bool) (any, error) {
	out, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(raw, customAllowed, false)
	return out, err
}

func validateAndNormalizeRoutedToolChoiceWithEmulation(raw any, nativeCustomAllowed, emulateCustomTools bool) (any, string, error) {
	if raw == nil {
		return nil, "", nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		switch v := raw.(type) {
		case string:
			switch norm := strings.ToLower(strings.TrimSpace(v)); norm {
			case "none", "auto", "required":
				return norm, "", nil
			}
			return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: fmt.Sprintf("tool_choice %q is not supported; use none, auto, required or a named function", v)}
		default:
			return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: "tool_choice must be a string or an object"}
		}
	}
	var typ string
	rawType, hasType := m["type"]
	if hasType && rawType != nil {
		s, ok := rawType.(string)
		if !ok {
			return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: "tool_choice.type must be a string"}
		}
		typ = s
	}
	_, hasCustom := m["custom"]
	if (!hasType || rawType == nil) && !hasCustom {
		if _, isFn := m["function"].(map[string]any); isFn {
			typ = "function"
		} else if _, hasName := m["name"]; hasName {
			typ = "function"
		}
	}
	if !strings.EqualFold(strings.TrimSpace(typ), "custom") {
		if hasCustom && !nativeCustomAllowed {
			return nil, "", &routedClientRequestError{code: "unsupported_tool_type", message: "custom tool_choice is not supported on this route"}
		}
		if !strings.EqualFold(strings.TrimSpace(typ), "function") {
			if strings.TrimSpace(typ) == "" {
				return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: "tool_choice.type is required"}
			}
			return nil, "", &routedClientRequestError{code: "unsupported_tool_type", message: fmt.Sprintf("tool_choice type %q is not supported; only function tools are supported on this route", typ)}
		}
		// Rebuild a named function choice from its name alone (nested
		// or flat form).
		src := m
		if rawFn, ok := m["function"]; ok && rawFn != nil {
			fn, ok := rawFn.(map[string]any)
			if !ok {
				return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: "tool_choice.function must be an object"}
			}
			src = fn
		}
		name, ok := src["name"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: "tool_choice function name is required"}
		}
		return map[string]any{
			"type":     "function",
			"function": map[string]any{"name": name},
		}, "", nil
	}
	if !nativeCustomAllowed && !emulateCustomTools {
		return nil, "", &routedClientRequestError{code: "unsupported_tool_type", message: "custom tool_choice is not supported on this route"}
	}
	var name string
	if rawCustom, hasCustom := m["custom"]; hasCustom {
		for k := range m {
			if k != "type" && k != "custom" {
				return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: fmt.Sprintf("custom tool_choice has unexpected field %q", k)}
			}
		}
		cm, ok := rawCustom.(map[string]any)
		if !ok {
			return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: "tool_choice.custom must be an object"}
		}
		for k := range cm {
			if k != "name" {
				return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: fmt.Sprintf("tool_choice.custom has unsupported field %q", k)}
			}
		}
		name, _ = cm["name"].(string)
	} else {
		for k := range m {
			if k != "type" && k != "name" {
				return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: fmt.Sprintf("custom tool_choice has unsupported field %q", k)}
			}
		}
		name, _ = m["name"].(string)
	}
	if strings.TrimSpace(name) == "" {
		return nil, "", &routedClientRequestError{code: "invalid_tool_choice", message: "custom tool_choice name is required"}
	}
	if emulateCustomTools {
		return map[string]any{
			"type":     "function",
			"function": map[string]any{"name": name},
		}, name, nil
	}
	return map[string]any{
		"type":   "custom",
		"custom": map[string]any{"name": name},
	}, "", nil
}

type routedVisionBudget struct {
	imageCount     int
	totalDataBytes int64
}

func rebuildAllowlistedMessages(raw json.RawMessage, allowVision, allowRemoteImageURLs bool) ([]map[string]any, error) {
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil || len(msgs) == 0 {
		return nil, errors.New("messages must be a non-empty array")
	}
	budget := &routedVisionBudget{}
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		clean := make(map[string]any, 4)
		for _, k := range []string{"role", "content", "name", "tool_calls", "tool_call_id", "reasoning_content"} {
			val, ok := msg[k]
			if !ok {
				continue
			}
			switch k {
			case "content":
				contentVal, err := rebuildAllowlistedMessageContent(val, allowVision, allowRemoteImageURLs, budget)
				if err != nil {
					return nil, err
				}
				clean[k] = contentVal
			case "tool_calls":
				if bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
					continue
				}
				tc, err := rebuildAllowlistedToolCalls(val)
				if err != nil {
					return nil, err
				}
				clean[k] = tc
			default:
				var decoded any
				if err := json.Unmarshal(val, &decoded); err != nil {
					return nil, fmt.Errorf("invalid message.%s", k)
				}
				clean[k] = decoded
			}
		}
		if _, hasRole := clean["role"]; !hasRole {
			return nil, errors.New("message.role is required")
		}
		out = append(out, clean)
	}
	return out, nil
}

func isForbiddenRoutedImageIP(addr netip.Addr) bool {
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		if routedIPv4CurrentNetPrefix.Contains(addr) ||
			routedCGNATPrefix.Contains(addr) ||
			routedIPv4IETFProtocolPrefix.Contains(addr) ||
			routedIPv4TestNet1Prefix.Contains(addr) ||
			routedIPv4BenchmarkPrefix.Contains(addr) ||
			routedIPv4TestNet2Prefix.Contains(addr) ||
			routedIPv4TestNet3Prefix.Contains(addr) ||
			routedIPv4ReservedPrefix.Contains(addr) {
			return true
		}
		return false
	}
	if addr.Is6() {
		b := addr.As16()
		if routedIPv6NAT64LocalUse.Contains(addr) ||
			routedIPv6DiscardPrefix.Contains(addr) ||
			routedIPv6TeredoPrefix.Contains(addr) ||
			routedIPv6BenchmarkPrefix.Contains(addr) ||
			routedIPv6DocPrefix.Contains(addr) ||
			routedIPv6Doc3FFFPrefix.Contains(addr) ||
			routedIPv6IPv4TranslatedPrefix.Contains(addr) ||
			routedIPv6SiteLocalPrefix.Contains(addr) {
			return true
		}
		if routedIPv6CompatPrefix.Contains(addr) || routedIPv6NAT64WellKnown.Contains(addr) {
			embedded := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
			return isForbiddenRoutedImageIP(embedded)
		}
		if routedIPv6SixToFourPrefix.Contains(addr) {
			embedded := netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
			return isForbiddenRoutedImageIP(embedded)
		}
	}
	return false
}

func isNumericOrHexHostname(host string) bool {
	if host == "" {
		return false
	}
	for _, r := range host {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == 'x' || r == 'X' || r == '.') {
			return false
		}
	}
	return true
}

func validateRoutedImageURL(rawURL string, allowRemoteURLs bool, budget *routedVisionBudget) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("invalid image_url.url")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return "", errors.New("invalid image_url.url")
		}
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "data:") {
		header, payload, ok := strings.Cut(trimmed, ",")
		if !ok {
			return "", errors.New("invalid image_url.url")
		}
		switch strings.ToLower(header) {
		case "data:image/png;base64",
			"data:image/jpeg;base64",
			"data:image/webp;base64",
			"data:image/gif;base64":
		default:
			return "", errRoutedUnsupportedMedia
		}
		if len(payload) == 0 || int64(len(payload)) > routedMaxDataImageEncodedBytes {
			return "", errors.New("image_url data payload exceeds size limit")
		}
		decoded, err := base64.StdEncoding.DecodeString(payload)
		if err != nil || len(decoded) == 0 {
			return "", errors.New("invalid image_url base64 payload")
		}
		if int64(len(decoded)) > routedMaxDataImageDecodedBytes {
			return "", errors.New("image_url decoded payload exceeds size limit")
		}
		if budget != nil {
			budget.totalDataBytes += int64(len(decoded))
			if budget.totalDataBytes > routedMaxTotalDataImageBytes {
				return "", errors.New("total image_url data payload exceeds request size limit")
			}
		}
		return trimmed, nil
	}

	if !allowRemoteURLs {
		return "", errRoutedUnsupportedMedia
	}
	if len(trimmed) > routedMaxImageURLLen {
		return "", errors.New("image_url.url exceeds maximum length")
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Host == "" {
		return "", errors.New("invalid image_url.url")
	}
	host := strings.TrimRight(strings.TrimSpace(u.Hostname()), ".")
	if host == "" {
		return "", errors.New("invalid image_url.url")
	}
	hostLower := strings.ToLower(host)
	if hostLower == "localhost" ||
		strings.HasSuffix(hostLower, ".localhost") ||
		strings.HasSuffix(hostLower, ".local") ||
		strings.HasSuffix(hostLower, ".internal") ||
		hostLower == "metadata.google.internal" {
		return "", errors.New("invalid image_url.url")
	}
	ipCandidate := host
	if zoneIdx := strings.IndexByte(ipCandidate, '%'); zoneIdx >= 0 {
		ipCandidate = ipCandidate[:zoneIdx]
	}
	if isNumericOrHexHostname(ipCandidate) {
		addr, parseErr := netip.ParseAddr(ipCandidate)
		if parseErr != nil || !addr.Is4() || addr.String() != ipCandidate || isForbiddenRoutedImageIP(addr) {
			return "", errors.New("invalid image_url.url")
		}
		return trimmed, nil
	}
	if addr, parseErr := netip.ParseAddr(ipCandidate); parseErr == nil {
		if isForbiddenRoutedImageIP(addr) {
			return "", errors.New("invalid image_url.url")
		}
	}
	return trimmed, nil
}

func rebuildAllowlistedMessageContent(raw json.RawMessage, allowVision, allowRemoteImageURLs bool, budget *routedVisionBudget) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, errors.New("invalid message.content")
		}
		return s, nil
	}
	if trimmed[0] != '[' {
		return nil, errors.New("invalid message.content")
	}
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return nil, errors.New("invalid message.content")
	}
	if len(parts) > routedMaxContentParts {
		return nil, fmt.Errorf("message.content exceeds maximum of %d parts", routedMaxContentParts)
	}
	cleanParts := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		var partType string
		if typeRaw, ok := part["type"]; !ok || json.Unmarshal(typeRaw, &partType) != nil {
			return nil, errRoutedUnsupportedMedia
		}
		switch partType {
		case "text":
			var textVal string
			if textRaw, ok := part["text"]; !ok || json.Unmarshal(textRaw, &textVal) != nil {
				return nil, errors.New("invalid text content part")
			}
			cleanParts = append(cleanParts, map[string]any{
				"type": "text",
				"text": textVal,
			})
		case "image_url":
			if !allowVision {
				return nil, errRoutedUnsupportedMedia
			}
			if budget != nil {
				budget.imageCount++
				if budget.imageCount > routedMaxImagePartsPerRequest {
					return nil, fmt.Errorf("image_url parts exceed maximum of %d per request", routedMaxImagePartsPerRequest)
				}
			}
			imgRaw, ok := part["image_url"]
			if !ok {
				return nil, errors.New("invalid image_url content part")
			}
			var imgObj map[string]json.RawMessage
			if err := json.Unmarshal(imgRaw, &imgObj); err != nil {
				return nil, errors.New("invalid image_url content part")
			}
			var urlVal string
			if urlRaw, hasURL := imgObj["url"]; !hasURL || json.Unmarshal(urlRaw, &urlVal) != nil {
				return nil, errors.New("invalid image_url.url")
			}
			validatedURL, err := validateRoutedImageURL(urlVal, allowRemoteImageURLs, budget)
			if err != nil {
				return nil, err
			}
			cleanImg := map[string]any{
				"url": validatedURL,
			}
			if detailRaw, hasDetail := imgObj["detail"]; hasDetail && !bytes.Equal(bytes.TrimSpace(detailRaw), []byte("null")) {
				var detailVal string
				if err := json.Unmarshal(detailRaw, &detailVal); err != nil {
					return nil, errors.New("invalid image_url.detail")
				}
				switch detailVal {
				case "auto", "low", "high":
					cleanImg["detail"] = detailVal
				default:
					return nil, errors.New("invalid image_url.detail")
				}
			}
			cleanParts = append(cleanParts, map[string]any{
				"type":      "image_url",
				"image_url": cleanImg,
			})
		default:
			return nil, errRoutedUnsupportedMedia
		}
	}
	return cleanParts, nil
}

func rebuildAllowlistedToolCalls(raw json.RawMessage) ([]map[string]any, error) {
	var calls []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, errors.New("invalid tool_calls")
	}
	out := make([]map[string]any, 0, len(calls))
	for _, tc := range calls {
		clean := make(map[string]any, 4)
		copyNumberJSON(tc, clean, "index")
		copyStringOrNullJSON(tc, clean, "id", "type")
		if fnRaw, ok := tc["function"]; ok && !bytes.Equal(bytes.TrimSpace(fnRaw), []byte("null")) {
			var fn map[string]json.RawMessage
			if err := json.Unmarshal(fnRaw, &fn); err != nil {
				return nil, errors.New("invalid tool_call.function")
			}
			cleanFn := make(map[string]any, 2)
			copyStringOrNullJSON(fn, cleanFn, "name", "arguments")
			clean["function"] = cleanFn
		}
		if customRaw, ok := tc["custom"]; ok && !bytes.Equal(bytes.TrimSpace(customRaw), []byte("null")) {
			var custom map[string]json.RawMessage
			if err := json.Unmarshal(customRaw, &custom); err != nil {
				return nil, errors.New("invalid tool_call.custom")
			}
			cleanCustom := make(map[string]any, 2)
			copyStringOrNullJSON(custom, cleanCustom, "name", "input")
			clean["custom"] = cleanCustom
		}
		out = append(out, clean)
	}
	return out, nil
}

type uncommittedSpilloverClaimDeleter interface {
	DeleteUncommittedSpilloverClaim(ctx context.Context, accountID, requestID string, createdAt time.Time) error
}

func deterministicRoutedIdempotencyRequestID(accountID, idempotencyKey string) string {
	sum := sha256.Sum256([]byte("routed-idem-v1:" + accountID + "\x00" + idempotencyKey))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func (s *Server) isRoutedSpilloverEligible(
	r *http.Request,
	authn authResult,
	subject usageSubject,
	requestedPrivacy, poolID, engineClass string,
	chat chatRequest,
	promptEstimate int64,
	rawBody []byte,
) (config.RouterBackendModelConfig, bool) {
	return s.isRoutedSpilloverEligibleWithPolicy(r, authn, subject, requestedPrivacy, poolID, engineClass, chat, promptEstimate, rawBody, s.policy())
}

const spilloverOptInHeader = "X-Malibu-Spillover"

func spilloverHeaderAllows(r *http.Request) bool {
	if r == nil {
		return true
	}
	values := r.Header.Values(spilloverOptInHeader)
	if len(values) == 0 {
		return true
	}
	if len(values) > 1 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(values[0])) {
	case "", "true", "1", "allow", "on", "yes":
		return true
	default:
		return false
	}
}

func spilloverBodyCompatible(modelCfg config.RouterBackendModelConfig, promptEstimate int64, rawBody []byte) bool {
	if !modelCfg.Vision && (bytes.Contains(rawBody, []byte(`"image_url"`)) || bytes.Contains(rawBody, []byte(`"input_image"`))) {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &fields); err != nil || fields == nil {
		return false
	}
	if rawTools, ok := fields["tools"]; ok {
		trimmed := bytes.TrimSpace(rawTools)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var tools []json.RawMessage
			if err := json.Unmarshal(trimmed, &tools); err != nil {
				return false
			}
			if len(tools) > 0 && !modelCfg.Tools {
				return false
			}
		}
	}
	if rawChoice, ok := fields["tool_choice"]; ok {
		trimmed := bytes.TrimSpace(rawChoice)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var mode string
			if err := json.Unmarshal(trimmed, &mode); err == nil {
				norm := strings.ToLower(strings.TrimSpace(mode))
				if norm == "" {
					return false
				}
				if norm != "none" && !modelCfg.Tools {
					return false
				}
			} else {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
					return false
				}
				if !modelCfg.Tools {
					return false
				}
			}
		}
	}
	if rawRF, ok := fields["response_format"]; ok {
		trimmed := bytes.TrimSpace(rawRF)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var rf struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(trimmed, &rf); err != nil {
				return false
			}
			rfType := strings.ToLower(strings.TrimSpace(rf.Type))
			if rfType != "" && rfType != "text" && !modelCfg.ResponseFormat {
				return false
			}
		}
	}
	reasoningCtrl, err := extractChatReasoningEffortControls(fields)
	if err != nil {
		return false
	}
	if reasoningCtrl.present {
		if reasoningCtrl.effort == "none" {
			if modelCfg.Reasoning && !config.ModelSupportsReasoningEffortAlias(modelCfg, "none") {
				return false
			}
		} else if !config.ModelSupportsReasoningEffortAlias(modelCfg, reasoningCtrl.effort) {
			return false
		}
	}
	var requestedMaxTokens int64
	for _, key := range []string{"max_tokens", "max_completion_tokens"} {
		if rawMax, ok := fields[key]; ok {
			trimmed := bytes.TrimSpace(rawMax)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.UseNumber()
			var num json.Number
			if err := dec.Decode(&num); err != nil {
				return false
			}
			v, err := num.Int64()
			if err != nil {
				return false
			}
			if v > requestedMaxTokens {
				requestedMaxTokens = v
			}
		}
	}
	if modelCfg.ContextWindow > 0 {
		required := promptEstimate
		if required < 0 {
			required = 0
		}
		if requestedMaxTokens > 0 {
			if required > math.MaxInt64-requestedMaxTokens {
				return false
			}
			required += requestedMaxTokens
		}
		if required > int64(modelCfg.ContextWindow) {
			return false
		}
	}
	return true
}

func (s *Server) isRoutedSpilloverEligibleWithPolicy(
	r *http.Request,
	authn authResult,
	subject usageSubject,
	requestedPrivacy, poolID, engineClass string,
	chat chatRequest,
	promptEstimate int64,
	rawBody []byte,
	p *RuntimePolicy,
) (config.RouterBackendModelConfig, bool) {
	if s.routerBackend == nil || r.Context().Err() != nil {
		return config.RouterBackendModelConfig{}, false
	}
	modelCfg, ok := s.routerBackend.matchModel(chat.Model)
	if !ok || !modelCfg.AllowSpillover {
		return config.RouterBackendModelConfig{}, false
	}
	if !spilloverHeaderAllows(r) {
		return config.RouterBackendModelConfig{}, false
	}
	if !spilloverBodyCompatible(modelCfg, promptEstimate, rawBody) {
		return config.RouterBackendModelConfig{}, false
	}
	if allBroken, allCooled := s.routerBackend.allBreakersOrRateLimited(modelCfg, s.now().UTC()); allBroken || allCooled {
		return config.RouterBackendModelConfig{}, false
	}
	if authn.Demo || authn.WalletSession != nil || s.isWholesaleAccountWithPolicy(subject.AccountID, p) {
		return config.RouterBackendModelConfig{}, false
	}
	if requestedPrivacy != privacyModePool || poolID != "" || engineClass != "" {
		return config.RouterBackendModelConfig{}, false
	}
	if hasNonEmptyHeaderValue(r.Header, privacyClassHeader) {
		return config.RouterBackendModelConfig{}, false
	}
	// Only called from handleChatCompletions after resolveRequestTrustTier +
	// withTrustTier; trustTierFromContext defaults to trustTierStandard when unset.
	if trustTierFromContext(r.Context()) != trustTierStandard {
		return config.RouterBackendModelConfig{}, false
	}
	if tier, code, _ := parseMalibuTrustHeader(r); code != "" || (tier != "" && tier != trustTierStandard) {
		return config.RouterBackendModelConfig{}, false
	}
	if strings.TrimSpace(r.Header.Get(swarmIDHeader)) != "" ||
		isHostedSwarmSeat(r.Context()) {
		return config.RouterBackendModelConfig{}, false
	}
	if hasNonEmptyHeaderValue(r.Header, poolSelectHeader) ||
		hasNonEmptyHeaderValue(r.Header, engineSelectHeader) ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Engine") ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Provider") ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Session") {
		return config.RouterBackendModelConfig{}, false
	}
	return modelCfg, true
}

func clearSpilloverHeaders(h http.Header) {
	h.Del("X-RateLimit-Limit")
	h.Del("X-RateLimit-Remaining")
	h.Del("X-RateLimit-Reset")
	h.Del("X-RateLimit-Limit-Requests")
	h.Del("X-RateLimit-Remaining-Requests")
	h.Del("X-RateLimit-Reset-Requests")
	h.Del(privacyModeHeader)
	h.Del(privacyModeDisclosureHeader)
}

func stripFlopHeaders(h http.Header) {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), flopProofHeaderPrefix) {
			h.Del(k)
		}
	}
}

func (s *Server) flopProofSubmitURL() string {
	if s.routerBackend == nil {
		return ""
	}
	explicit := strings.TrimSpace(s.routerBackend.cfg.CoordinatorFlopSubmitURL)
	if !s.routerBackend.cfg.FlopProofEnabled && explicit == "" {
		return ""
	}
	if explicit != "" {
		return explicit
	}
	base := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	if base == "" {
		return ""
	}
	return base + flopRoutedExecutionPath
}

func (s *Server) enqueueFlopProof(requestID, holdID, proof, model string) {
	proof = strings.TrimSpace(proof)
	if proof == "" || s.routerBackend == nil {
		return
	}
	submitURL := s.flopProofSubmitURL()
	if submitURL == "" {
		return
	}
	s.routerBackend.enqueueFlopProof(flopProofSubmission{
		submitURL: submitURL,
		bearer:    s.cfg.Coordinator.UpstreamCoordinatorBearer(),
		requestID: requestID,
		holdID:    holdID,
		proof:     proof,
		model:     model,
	})
}

func (m *routerBackendManager) enqueueFlopProof(sub flopProofSubmission) {
	m.flopProofOnce.Do(func() {
		m.flopProofCh = make(chan flopProofSubmission, flopProofQueueCapacity)
		for i := 0; i < flopProofWorkerCount; i++ {
			go m.runFlopProofWorker()
		}
	})
	select {
	case m.flopProofCh <- sub:
	default:
		slog.Warn("flop proof submission queue full; dropping attribution",
			"request_id", sub.requestID, "model", sub.model)
	}
}

func (m *routerBackendManager) runFlopProofWorker() {
	client := m.billingClient
	if client == nil {
		client = &http.Client{
			Timeout: flopProofSubmitTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	for sub := range m.flopProofCh {
		payloadBytes, err := json.Marshal(map[string]string{
			"request_id": sub.requestID,
			"hold_id":    sub.holdID,
			"proof":      sub.proof,
			"model":      sub.model,
		})
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), flopProofSubmitTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.submitURL, bytes.NewReader(payloadBytes))
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set("Authorization", "Bearer "+sub.bearer)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		cancel()
		if err != nil {
			slog.Warn("flop proof coordinator submit failed",
				"request_id", sub.requestID, "model", sub.model, "error", err)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			slog.Warn("flop proof coordinator submit rejected",
				"request_id", sub.requestID, "model", sub.model, "status", resp.StatusCode)
		}
	}
}

func routedPromptBound(upstreamBody []byte, modelCfg config.RouterBackendModelConfig) int64 {
	accounting, images := visionAccountingBody(upstreamBody)
	estimate := int64(0)
	if len(upstreamBody) > 0 {
		estimate = int64(math.Ceil(float64(len(accounting))/4.0)) + int64(images*visionMediaTokenAllowance)
	}
	reservation := estimate
	if upper, ok := promptTokenClassEstimate(accounting, promptTokenUpperWeights); ok {
		upper += int64(images * visionMediaTokenAllowance)
		if upper > reservation {
			reservation = upper
		}
	}
	baseBound := max(reservation+promptHeadroomTokens, estimate)
	bound := baseBound
	if modelCfg.Vision && images > 0 {
		perImage := int64(modelCfg.ImageTokenBound)
		if perImage <= 0 {
			perImage = defaultRoutedImageTokenBound
		}
		if perImage > visionMediaTokenAllowance {
			bound += int64(images) * (perImage - visionMediaTokenAllowance)
		}
		if minBound := int64(images) * perImage; bound < minBound {
			bound = minBound
		}
		if modelCfg.ContextWindow > 0 && baseBound <= int64(modelCfg.ContextWindow) && bound > int64(modelCfg.ContextWindow) {
			bound = int64(modelCfg.ContextWindow)
		}
	}
	return bound
}

// routedUpstreamFaultOutcome canonicalizes a dynamic adapter outcome onto the
// coordinator's upstream-fault allowlist (SPEC-005 Appendix I.15) so an
// unexpected string can never fall back to full hold bounds on a UseBound close.
func routedUpstreamFaultOutcome(outcome string) string {
	switch normalized := strings.ToLower(strings.TrimSpace(outcome)); normalized {
	case "invalid_provider_response", "stream_incomplete", "stream_truncated",
		"stream_malformed", "upstream_read_failed", "upstream_parse_failed":
		return normalized
	default:
		return "invalid_provider_response"
	}
}

// isPrepaidObservedDisconnectReason reports whether a UseBound close reason is
// eligible for observed-estimate settlement on prepaid holds.
func isPrepaidObservedDisconnectReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "client_disconnect_without_usage", "client_disconnect_after_dispatch":
		return true
	default:
		return false
	}
}

// routedPromptEstimateForPrepaidDisconnect estimates prompt tokens for prepaid
// observed-disconnect closes using the upper-bound weight table so rare UTF-8,
// punctuation, and long-context prefill tier cliffs are never undercounted.
func routedPromptEstimateForPrepaidDisconnect(upstreamBody []byte, promptBound int64, modelCfg config.RouterBackendModelConfig) int64 {
	return routedPromptEstimateWithWeights(upstreamBody, promptBound, modelCfg, promptTokenUpperWeights)
}

// probeObservedCompTokens estimates completion tokens already buffered during a
// streaming pre-token probe before a client disconnect.
func probeObservedCompTokens(probe routedPreTokenProbeResult, maxOutput int64) int64 {
	if probe.overOutputCap {
		return max(maxOutput, 0)
	}
	var bytesTotal, milliTotal int64
	for _, ch := range probe.bufferedChunks {
		b, m := routedTextMetricsWithWeights(ch, promptTokenUpperWeights)
		bytesTotal += b
		milliTotal += m
	}
	if len(probe.firstChunk) > 0 {
		b, m := routedTextMetricsWithWeights(probe.firstChunk, promptTokenUpperWeights)
		bytesTotal += b
		milliTotal += m
	}
	return routedEstimatedCompTokens(bytesTotal, milliTotal, maxOutput)
}

// routedPromptEstimateForClose returns a conservative token estimate for the
// request body: max(ceil(accountingBytes/3), promptTokenClassEstimate(accounting))
// using promptTokenUseBoundCloseWeights plus Vision media token allowances,
// floored at 1 for non-empty bodies when promptBound > 0 and clamped to
// [0, promptBound]. Using close-specific weights avoids undercounting mixed
// alphanumeric, digit, hex, JSON, and control-character payloads while avoiding
// the 2-4x worst-case headroom of promptBound.
func routedPromptEstimateForClose(upstreamBody []byte, promptBound int64, modelCfg config.RouterBackendModelConfig) int64 {
	return routedPromptEstimateWithWeights(upstreamBody, promptBound, modelCfg, promptTokenUseBoundCloseWeights)
}

func routedPromptEstimateWithWeights(upstreamBody []byte, promptBound int64, modelCfg config.RouterBackendModelConfig, weights promptTokenClassWeights) int64 {
	accounting, images := visionAccountingBody(upstreamBody)
	var est int64
	if len(upstreamBody) > 0 {
		est = int64(math.Ceil(float64(len(accounting)) / 3.0))
		if classEst, ok := promptTokenClassEstimate(accounting, weights); ok && classEst > est {
			est = classEst
		}
		est += int64(images * visionMediaTokenAllowance)
	}
	if modelCfg.Vision && images > 0 {
		perImage := int64(modelCfg.ImageTokenBound)
		if perImage <= 0 {
			perImage = defaultRoutedImageTokenBound
		}
		if perImage > visionMediaTokenAllowance {
			est += int64(images) * (perImage - visionMediaTokenAllowance)
		}
	}
	if len(upstreamBody) > 0 && promptBound > 0 && est < 1 {
		est = 1
	}
	return min(max(est, 0), max(promptBound, 0))
}

func routedEstimatedCompTokens(outputBytes, tokenMilli, maxOutput int64) int64 {
	if outputBytes <= 0 && tokenMilli <= 0 {
		return 0
	}
	est := int64(math.Ceil(float64(max(outputBytes, 0)) / 3.0))
	if tokenMilli > 0 {
		if classEst := (tokenMilli + 999) / 1000; classEst > est {
			est = classEst
		}
	}
	return min(max(est, 0), max(maxOutput, 0))
}

// routedDeliveredText tracks the plain text delivered on a routed stream
// relative to its usage frames: how much text had been delivered when the
// latest usage frame went out, and whether that frame came at or after the
// finish marker.
type routedDeliveredText struct {
	plainBytes   int64
	plainAtUsage int64
	sawFinish    bool
	usageFinal   bool
}

// observe records one normalized chunk written to the buyer.
func (d *routedDeliveredText) observe(raw []byte) {
	plain, hasUsage, hasFinish := routedPlainTextChunk(raw)
	d.plainBytes += plain
	if hasFinish {
		d.sawFinish = true
	}
	if hasUsage {
		d.plainAtUsage = d.plainBytes
		d.usageFinal = d.sawFinish
	}
}

// earlyEndCompTokens is the completion count for a stream that reported
// usage and then ended before its terminal marker. Final usage is used as
// reported. Otherwise the text delivered after the latest usage frame is
// added as ceil(bytes/4), so usage that kept pace with the output stays as
// reported. The added estimate does not raise the result above maxOutput.
func (d *routedDeliveredText) earlyEndCompTokens(reported, maxOutput int64) int64 {
	if d == nil || d.usageFinal {
		return reported
	}
	after := d.plainBytes - d.plainAtUsage
	if after <= 0 {
		return reported
	}
	return max(reported, min(reported+(after+3)/4, maxOutput))
}

// routedPlainTextChunk returns the plain text bytes of one normalized chat
// chunk (string fields other than the role, tool-call names and arguments,
// and the text of thinking_blocks and reasoning_details), and whether the
// chunk carries usage counts or a finish reason. JSON structure, ids and
// signatures are not counted.
func routedPlainTextChunk(raw []byte) (plain int64, hasUsage, hasFinish bool) {
	var v struct {
		Choices []struct {
			Message      map[string]any `json:"message"`
			Delta        map[string]any `json:"delta"`
			FinishReason *string        `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     float64 `json:"prompt_tokens"`
			CompletionTokens float64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("data: "))), &v) != nil {
		return 0, false, false
	}
	hasUsage = v.Usage != nil && (v.Usage.PromptTokens > 0 || v.Usage.CompletionTokens > 0)
	stringField := func(m map[string]any, key string) int64 {
		s, _ := m[key].(string)
		return int64(len(s))
	}
	for _, c := range v.Choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			hasFinish = true
		}
		for _, m := range []map[string]any{c.Message, c.Delta} {
			for k, x := range m {
				switch k {
				case "role":
				case "tool_calls":
					calls, _ := x.([]any)
					for _, call := range calls {
						callMap, _ := call.(map[string]any)
						fn, _ := callMap["function"].(map[string]any)
						plain += stringField(fn, "name") + stringField(fn, "arguments")
					}
				case "thinking_blocks", "reasoning_details":
					blocks, _ := x.([]any)
					for _, block := range blocks {
						blockMap, _ := block.(map[string]any)
						plain += stringField(blockMap, "text") + stringField(blockMap, "thinking") + stringField(blockMap, "summary")
					}
				default:
					if text, ok := x.(string); ok {
						plain += int64(len(text))
					}
				}
			}
		}
	}
	return plain, hasUsage, hasFinish
}

// routedTextCounter counts content, reasoning, tool-call, thinking_blocks, and
// reasoning_details bytes and class-weighted milli-tokens emitted on a
// normalized routed SSE stream (and updates seller text bytes when serving a
// seller offer) so UseBound closes can report delivered output estimates.
type routedTextCounter struct {
	*wholesaleStreamWriter
	bytes             *int64
	tokenMilli        *int64
	prepaidTokenMilli *int64
	sv                *sellerServed
	delivered         *routedDeliveredText
}

func (c routedTextCounter) Write(b []byte) (int, error) {
	c.hold()
	defer c.release()
	n, m := routedTextMetrics(b)
	if c.bytes != nil {
		*c.bytes += n
	}
	if c.tokenMilli != nil {
		*c.tokenMilli += m
	}
	if c.prepaidTokenMilli != nil {
		_, pm := routedTextMetricsWithWeights(b, promptTokenUpperWeights)
		*c.prepaidTokenMilli += pm
	}
	if c.sv != nil {
		c.sv.text += n
	}
	if c.delivered != nil {
		c.delivered.observe(b)
	}
	return c.wholesaleStreamWriter.Write(b)
}

func (s *Server) tryRoutedSpilloverChat(
	w http.ResponseWriter,
	r *http.Request,
	modelCfg config.RouterBackendModelConfig,
	subject usageSubject,
	rawBody []byte,
	chat chatRequest,
	demand *demandTelemetryState,
	claimLocalReservation bool,
	onCommit func(),
) bool {
	return s.tryRoutedSpilloverChatWithPolicy(w, r, modelCfg, subject, rawBody, chat, demand, claimLocalReservation, onCommit, s.policy())
}

// isUpstreamToWSFailoverEligibleWithPolicy gates pre-stream failover from a
// failed upstream routed leg back to the WS provider pool (#37 P2b). It
// strictly preserves opt-in (AllowSpillover), opt-out (X-Malibu-Spillover),
// TEE/ZDR/privacy-class/pin isolation, and non-demo/non-wholesale scope.
func (s *Server) isUpstreamToWSFailoverEligibleWithPolicy(
	r *http.Request,
	authn authResult,
	subject usageSubject,
	requestedPrivacy string,
	modelCfg config.RouterBackendModelConfig,
	p *RuntimePolicy,
) bool {
	if s.routerBackend == nil || r == nil || r.Context().Err() != nil {
		return false
	}
	if autoRoutingContextFrom(r.Context()) != nil {
		return false
	}
	if !modelCfg.AllowSpillover || isTEERoutedModel(modelCfg) {
		return false
	}
	if !spilloverHeaderAllows(r) {
		return false
	}
	if authn.Demo || authn.WalletSession != nil || s.isWholesaleAccountWithPolicy(subject.AccountID, p) || s.unlimitedEntitledFor(subject.AccountID, modelCfg.ID) || s.passEntitledFor(subject.AccountID, modelCfg.ID) {
		return false
	}
	if requestedPrivacy != privacyModePool || hasNonEmptyHeaderValue(r.Header, privacyClassHeader) {
		return false
	}
	// Only called from handleChatCompletions after resolveRequestTrustTier +
	// withTrustTier; any non-standard effective tier disables routed->fleet failover.
	if trustTierFromContext(r.Context()) != trustTierStandard {
		return false
	}
	if tier, code, _ := parseMalibuTrustHeader(r); code != "" || (tier != "" && tier != trustTierStandard) {
		return false
	}
	if strings.TrimSpace(r.Header.Get(swarmIDHeader)) != "" || isHostedSwarmSeat(r.Context()) {
		return false
	}
	if hasNonEmptyHeaderValue(r.Header, poolSelectHeader) ||
		hasNonEmptyHeaderValue(r.Header, engineSelectHeader) ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Engine") ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Provider") ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Session") {
		return false
	}
	return true
}

func (s *Server) tryRoutedSpilloverChatWithPolicy(
	w http.ResponseWriter,
	r *http.Request,
	modelCfg config.RouterBackendModelConfig,
	subject usageSubject,
	rawBody []byte,
	chat chatRequest,
	demand *demandTelemetryState,
	claimLocalReservation bool,
	onCommit func(),
	p *RuntimePolicy,
) bool {
	if !modelCfg.AllowSpillover {
		return false
	}
	// Preserve buyer-supplied Idempotency-Key deterministically across WS ->
	// routed spillover so replays dedupe cleanly (409) without double-charging.
	origReqID := requestID(r)
	rewroteReqIDHeader := false
	if idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key")); idemKey != "" &&
		requestIDClass(r) == retry503RequestIDClassGatewayGenerated {
		routedReqID := deterministicRoutedIdempotencyRequestID(subject.AccountID, idemKey)
		if curID := requestID(r); strings.Contains(curID, ":fb:") {
			routedReqID += curID[strings.Index(curID, ":fb:"):]
		} else {
			w.Header().Set("X-Request-ID", routedReqID)
			rewroteReqIDHeader = true
		}
		if routedReqID != requestID(r) {
			// Rebound to deterministic routedReqID: claim local dedupe for
			// routedReqID while onCommit still refunds any original Point B
			// reservation under the prior request ID.
			claimLocalReservation = true
		}
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, routedReqID))
	}
	ok := s.dispatchRoutedChatWithPolicy(w, r, modelCfg, subject, rawBody, chat, demand, true, false, claimLocalReservation, onCommit, p)
	if !ok && rewroteReqIDHeader && origReqID != "" {
		w.Header().Set("X-Request-ID", origReqID)
	}
	return ok
}

// routedLaneRefusal is a SPEC-006-R030 fail-closed refusal for a request
// that may not reach a plaintext routed upstream.
type routedLaneRefusal struct {
	status         int
	typ, code, msg string
}

// routedLaneRefusalFor is the one owner of the SPEC-006-R030 gates shared by
// every plaintext routed lane (chat, and images under SPEC-006-R032): only
// the pool privacy mode, no hosted swarm, no trusted pool or engine
// selectors, and no wholesale account. privacyRequired adds the account's
// privacy_required policy and the privacy-class header for lanes that have
// not already resolved them (chat resolves both before it gets here).
func (s *Server) routedLaneRefusalFor(r *http.Request, accountID, requestedPrivacy string, privacyRequired bool) *routedLaneRefusal {
	return s.routedLaneRefusalForWithPolicy(r, accountID, requestedPrivacy, privacyRequired, s.policy())
}

func (s *Server) routedLaneRefusalForWithPolicy(r *http.Request, accountID, requestedPrivacy string, privacyRequired bool, p *RuntimePolicy) *routedLaneRefusal {
	if requestedPrivacy != privacyModePool || privacyRequired {
		return &routedLaneRefusal{http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, "This model does not support privacy-class mode"}
	}
	if strings.TrimSpace(r.Header.Get(swarmIDHeader)) != "" ||
		isHostedSwarmSeat(r.Context()) {
		return &routedLaneRefusal{http.StatusBadRequest, "invalid_request_error", "routed_model_endpoint_unsupported", "This model does not support hosted swarm endpoints"}
	}
	if hasNonEmptyHeaderValue(r.Header, poolSelectHeader) ||
		hasNonEmptyHeaderValue(r.Header, engineSelectHeader) ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Engine") {
		return &routedLaneRefusal{http.StatusForbidden, "permission_error", "routed_model_billing_unsupported", "Trusted pool and engine selectors are unsupported on this model"}
	}
	if s.isWholesaleAccountWithPolicy(accountID, p) {
		return &routedLaneRefusal{http.StatusForbidden, "permission_error", "routed_model_billing_unsupported", "Wholesale accounts are unsupported on this model"}
	}
	return nil
}

func (s *Server) handleRoutedChat(
	w http.ResponseWriter,
	r *http.Request,
	authn authResult,
	subject usageSubject,
	requestedPrivacy string,
	rawBody []byte,
	chat chatRequest,
	demand *demandTelemetryState,
) {
	s.handleRoutedChatWithPolicy(w, r, authn, subject, requestedPrivacy, rawBody, chat, demand, s.policy())
}

func (s *Server) handleRoutedChatWithPolicy(
	w http.ResponseWriter,
	r *http.Request,
	authn authResult,
	subject usageSubject,
	requestedPrivacy string,
	rawBody []byte,
	chat chatRequest,
	demand *demandTelemetryState,
	p *RuntimePolicy,
) {
	_ = s.handleRoutedChatForFailoverWithPolicy(w, r, authn, subject, requestedPrivacy, rawBody, chat, demand, false, p)
}

// routedWriteTracker observes whether any HTTP status or body bytes have been
// committed to the underlying ResponseWriter so upstream -> WS failover is
// strictly impossible after headers or SSE bytes are written.
type routedWriteTracker struct {
	http.ResponseWriter
	committed atomic.Bool
}

func (t *routedWriteTracker) WriteHeader(status int) {
	t.committed.Store(true)
	t.ResponseWriter.WriteHeader(status)
}

func (t *routedWriteTracker) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.committed.Store(true)
	}
	return t.ResponseWriter.Write(p)
}

func (t *routedWriteTracker) Flush() {
	t.committed.Store(true)
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (t *routedWriteTracker) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}

// handleRoutedChatForFailoverWithPolicy executes a routed chat attempt and
// returns handled=false only when allowWSFailover is true AND the routed
// attempt failed pre-stream with zero bytes written and zero confirmed charge
// (no hold opened, or hold confirmed closed at 0 tokens with use_bound=false),
// signaling chat_proxy to fall through cleanly to the WS provider pool (#37 P2b).
func (s *Server) handleRoutedChatForFailoverWithPolicy(
	w http.ResponseWriter,
	r *http.Request,
	authn authResult,
	subject usageSubject,
	requestedPrivacy string,
	rawBody []byte,
	chat chatRequest,
	demand *demandTelemetryState,
	allowWSFailover bool,
	p *RuntimePolicy,
) bool {
	if p == nil {
		p = s.policy()
	}
	modelCfg, _ := s.routerBackend.matchModel(chat.Model)
	demand.setRoutedPath("routed")
	// Defense in depth: a TEE-only model never takes a plaintext routed leg.
	if s.teeSealedOnlyEnabled() && (isTEESlug(chat.Model) || modelConfigIsTEEOnly(modelCfg)) {
		demand.markGatewayFailure(http.StatusBadRequest, errCodeEHBPRequired)
		writeEHBPRequired(w)
		return true
	}

	// Fail-closed account and surface gates for router-only requests.
	if authn.Demo {
		demand.markGatewayFailure(http.StatusForbidden, "routed_model_demo_forbidden")
		writeError(w, http.StatusForbidden, "permission_error", "routed_model_demo_forbidden", "Demo callers cannot access this model")
		return true
	}
	if authn.WalletSession != nil {
		demand.markGatewayFailure(http.StatusForbidden, "routed_model_wallet_session_forbidden")
		writeError(w, http.StatusForbidden, "permission_error", "routed_model_wallet_session_forbidden", "Wallet sessions cannot access this model")
		return true
	}
	if ref := s.routedLaneRefusalForWithPolicy(r, subject.AccountID, requestedPrivacy, false, p); ref != nil {
		demand.markGatewayFailure(ref.status, ref.code)
		writeError(w, ref.status, ref.typ, ref.code, ref.msg)
		return true
	}
	if modelCfg.FreeAccess {
		// Free access never falls through to the fleet, and is sent with
		// the account's opaque reference for the relay's own daily limits.
		allowWSFailover = false
		ref := s.routerBackend.freeAccessAccountRef(subject.AccountID)
		if !s.routerBackend.freeAccessEnabled() || ref == "" {
			demand.markGatewayFailure(http.StatusTooManyRequests, errCodeFreeModelUnavailable)
			s.writeFreeAccessRefusal(w, http.StatusTooManyRequests, errCodeFreeModelUnavailable, freeAccessRetryAfterUnavailable, modelCfg.FreeAccessPaidModelID)
			return true
		}
		r = r.WithContext(withFreeAccessAccountRef(r.Context(), ref))
	}
	if autoRoutingContextFrom(r.Context()) != nil {
		allowWSFailover = false
	}
	origReqID := requestID(r)
	wsFailoverAllowed := allowWSFailover && s.isUpstreamToWSFailoverEligibleWithPolicy(r, authn, subject, requestedPrivacy, modelCfg, p)
	routedReq := r
	if idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key")); idemKey != "" &&
		requestIDClass(r) == retry503RequestIDClassGatewayGenerated {
		routedReqID := deterministicRoutedIdempotencyRequestID(subject.AccountID, idemKey)
		if curID := requestID(r); strings.Contains(curID, ":fb:") {
			routedReqID += curID[strings.Index(curID, ":fb:"):]
		} else {
			w.Header().Set("X-Request-ID", routedReqID)
		}
		routedReq = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, routedReqID))
	}

	var tracker *routedWriteTracker
	dispatchWriter := w
	if wsFailoverAllowed {
		tracker = &routedWriteTracker{ResponseWriter: w}
		dispatchWriter = tracker
	}
	handled := s.dispatchRoutedChatWithPolicy(dispatchWriter, routedReq, modelCfg, subject, rawBody, chat, demand, false, wsFailoverAllowed, true, nil, p)
	if !handled {
		if tracker != nil && tracker.committed.Load() {
			// Defense in depth: never fall through if any bytes/headers were committed.
			return true
		}
		if origReqID != "" {
			w.Header().Set("X-Request-ID", origReqID)
		}
		w.Header().Del("Retry-After")
		w.Header().Del(sellerSupplierHeader)
		stripFlopHeaders(w.Header())
		demand.setRoutedPath("")
	}
	return handled
}

// newRoutedChatRequest builds an upstream chat completion request carrying only
// allowlisted headers and optional request-write tracking.
func newRoutedChatRequest(ctx context.Context, target routedUpstreamTarget, bodyBytes []byte, stream bool, sent *routedSendState) (*http.Request, error) {
	reqCtx := ctx
	if sent != nil {
		trace := &httptrace.ClientTrace{
			GetConn: func(string) { sent.connected.Store(false) },
			GotConn: func(httptrace.GotConnInfo) { sent.connected.Store(true) },
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					sent.wrote.Store(true)
				}
			},
		}
		reqCtx = httptrace.WithClientTrace(ctx, trace)
	}
	upURL := target.baseURL + "/v1/chat/completions"
	// The winning response keeps this request reachable for the whole
	// stream; the payload lets go of bodyBytes once the request body is
	// released (body_budget.go, upstreamPayload). gzipRelayRequest may
	// replace it with a compressed payload.
	reqCtx, payload := withUpstreamPayload(reqCtx)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, upURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	payload.set(req, bodyBytes, nil)
	// Only send Authorization, Content-Type, Accept (plus Accept-Encoding:
	// identity for SSE streams to avoid upstream gzip buffering), the
	// gateway-owned traffic class of an Unlimited Plan request, and the
	// opaque per-account HMAC reference to Malibu relay targets (/_relay/).
	req.Header.Set("Authorization", "Bearer "+target.apiKey)
	req.Header.Set("Content-Type", "application/json")
	if isUnlimitedTrafficClass(ctx) {
		req.Header.Set(trafficClassHeader, trafficClassUnlimited)
	} else if isPassTrafficClass(ctx) {
		req.Header.Set(trafficClassHeader, trafficClassPass)
	}
	if ref := freeAccessAccountRefFrom(ctx); ref != "" && isRelayBaseURL(target.baseURL) {
		req.Header.Set(freeAccessAccountRefHeader, ref)
	}
	if ac := autoRoutingContextFrom(ctx); ac != nil && isRelayBaseURL(target.baseURL) {
		req.Header.Set(autoPinnedModelHeader, ac.PinnedRelaySlug)
		req.Header.Set(autoSelectorHeader, ac.SelectorCanonical)
		req.Header.Set(autoReasonHeader, ac.Reason)
		if ac.ConversationID != "" {
			req.Header.Set(autoConversationIDHeader, ac.ConversationID)
		}
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Accept-Encoding", "identity")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	return req, nil
}

func (s *Server) dispatchRoutedChat(
	w http.ResponseWriter,
	r *http.Request,
	modelCfg config.RouterBackendModelConfig,
	subject usageSubject,
	rawBody []byte,
	chat chatRequest,
	demand *demandTelemetryState,
	spillover bool,
	claimLocalReservation bool,
	onCommit func(),
) bool {
	return s.dispatchRoutedChatWithPolicy(w, r, modelCfg, subject, rawBody, chat, demand, spillover, false, claimLocalReservation, onCommit, s.policy())
}

func (s *Server) dispatchRoutedChatWithPolicy(
	w http.ResponseWriter,
	r *http.Request,
	modelCfg config.RouterBackendModelConfig,
	subject usageSubject,
	rawBody []byte,
	chat chatRequest,
	demand *demandTelemetryState,
	spillover bool,
	allowWSFailover bool,
	claimLocalReservation bool,
	onCommit func(),
	p *RuntimePolicy,
) bool {
	reqID := requestID(r)
	reqWallStart := time.Now()
	gatewayRespID := "chatcmpl-" + reqID
	if p == nil {
		p = s.policy()
	}

	if chat.MaxTokens != nil && *chat.MaxTokens <= 0 {
		if spillover {
			return false
		}
		demand.markGatewayFailure(http.StatusBadRequest, "max_tokens_exceeded")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "max_tokens_exceeded", "max_tokens must be at least 1")
		return true
	}
	effectiveMaxTokens := s.effectiveRouterMaxOutputTokensWithPolicy(modelCfg, false, p)
	if chat.MaxTokens != nil && *chat.MaxTokens < effectiveMaxTokens {
		effectiveMaxTokens = *chat.MaxTokens
	}
	mct, mctPresent, mctErr := parseOptionalTokenInt(chat.MaxCompletionTokens)
	if chat.MaxTokens == nil && mctErr == nil && !mctPresent {
		// No output limit named: the omitted default, never above the
		// ceiling. It is sent upstream as max_completion_tokens and is the
		// hold's MaxOutputTokensBound below.
		effectiveMaxTokens = s.routedOmittedMaxOutputTokens(modelCfg, effectiveMaxTokens)
	}
	if mctErr != nil {
		if spillover {
			return false
		}
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "max_completion_tokens must be an integer")
		return true
	} else if mctPresent {
		if mct <= 0 {
			if spillover {
				return false
			}
			demand.markGatewayFailure(http.StatusBadRequest, "max_tokens_exceeded")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "max_tokens_exceeded", "max_completion_tokens must be at least 1")
			return true
		}
		if mct < effectiveMaxTokens {
			effectiveMaxTokens = mct
		}
	}
	// Keep logprobs requests off the WS failover path so every exit honors
	// EffectiveLogprobs, non-stream caps, and strict response sanitization.
	// Checking rawBody pre-admit is intentionally fail-closed (also covers
	// allCooled/allBroken exits before buildRoutedRequestPayloadDetailed runs).
	if allowWSFailover && routedPayloadRequestsLogprobs(rawBody) {
		allowWSFailover = false
	}
	now := s.now().UTC()
	rawTargets := s.routerBackend.upstreamsFor(modelCfg)
	// Free access: only the free route's one relay target, outside the
	// breaker, cooldown and adaptive state of the paid model's legs.
	freeAccess := modelCfg.FreeAccess
	// Free requests share the paid model's per-model slot cap, so free
	// traffic can never take more routed capacity than the paid model has.
	slotModelID := modelCfg.ID
	if freeAccess {
		slotModelID = s.routerBackend.freeAccessSlotModelIDFor(modelCfg)
		rawTargets = s.routerBackend.freeAccessTargets(modelCfg)
		if spillover {
			return false
		}
		// The relay limits free use per account ref: never send without one.
		if len(rawTargets) == 0 || !s.routerBackend.freeAccessEnabled() || freeAccessAccountRefFrom(r.Context()) == "" {
			demand.markGatewayFailure(http.StatusTooManyRequests, errCodeFreeModelUnavailable)
			s.writeFreeAccessRefusal(w, http.StatusTooManyRequests, errCodeFreeModelUnavailable, freeAccessRetryAfterUnavailable, modelCfg.FreeAccessPaidModelID)
			return true
		}
	} else if subject.AccountID != "" &&
		subject.DemoIdentity == "" &&
		subject.WalletSessionID == "" &&
		!strings.HasPrefix(subject.AccountID, "demo:") &&
		freeAccessAccountRefFrom(r.Context()) == "" {
		if ref := s.routerBackend.freeAccessAccountRef(subject.AccountID); ref != "" {
			r = r.WithContext(withFreeAccessAccountRef(r.Context(), ref))
		}
	}
	totalConfiguredTargets := len(rawTargets)
	if tier := trustTierFromContext(r.Context()); tier != trustTierStandard {
		var ok bool
		if rawTargets, ok = s.trustTargets(tier, modelCfg, rawTargets); !ok {
			if spillover {
				return false
			}
			demand.markGatewayFailure(http.StatusBadRequest, privacyModeUnsatisfied)
			writeError(w, http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, trustTierUnsatisfiedMessage(tier))
			return true
		}
		if trustTierRequiresRoutedTier(tier) {
			w.Header().Set(malibuTrustHeader, tier)
		}
	}
	sortMode := malibuSortModeFromContext(r.Context())
	if sortMode == sortModePrivacy {
		rawTargets = privacyTargets(modelCfg, rawTargets)
		if len(rawTargets) == 0 || !s.cfg.Features.EHBP.Enabled {
			if spillover {
				return false
			}
			demand.markGatewayFailure(http.StatusBadRequest, privacyModeUnsatisfied)
			writeError(w, http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, "X-Malibu-Sort: privacy requires an attested TEE route")
			return true
		}
	}
	// Never perform outside-enclave gateway image fetches on TEE or privacy-routed requests.
	if trustTierFromContext(r.Context()) == trustTierTEE || sortMode == sortModePrivacy {
		falseVal := false
		modelCfg.InlineRemoteImageURLs = &falseVal
	}
	prefixKey := s.routerBackend.prefixAffinityKeyForRequest(subject, modelCfg, r, chat)
	var (
		targets              []routedUpstreamTarget
		allBroken, allCooled bool
	)
	if freeAccess {
		targets = rawTargets
	} else {
		targets, allBroken, allCooled = s.routerBackend.selectTargetsForAttemptWithOptions(modelCfg, rawTargets, now, sortMode, prefixKey)
	}
	if allCooled {
		if spillover || allowWSFailover {
			return false
		}
		if retryAfterSec := s.routerBackend.earliestRateLimitRetryAfterSeconds(modelCfg, now); retryAfterSec > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
		}
		demand.markGatewayFailure(http.StatusTooManyRequests, "routed_backend_busy")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "routed_backend_busy", "Service is temporarily busy. Please try again shortly.")
		return true
	}
	if allBroken || len(targets) == 0 {
		if spillover || allowWSFailover {
			return false
		}
		demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_backend_unavailable")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly.")
		return true
	}

	accountConc := s.concurrencyLimitForModelWithPolicy(subject.AccountID, modelCfg.ID, p)
	if strings.HasPrefix(subject.AccountID, "demo:") {
		accountConc = p.Quotas.DemoConcurrency
	}
	var probedPastAcctCap bool
	var releaseProbe func()
	slotWait := s.routedSlotWaitFor(r, subject.AccountID, spillover, len(rawBody))
	releaseSlot, acctRemaining, slotCode, acquired, slotWaited := s.routerBackend.acquireSlotsWithRemaining(r.Context(), slotModelID, subject.AccountID, accountConc, slotWait)
	if !acquired && !spillover && !freeAccess && slotCode == "account_concurrency_exceeded" &&
		subject.AccountID != "" && !strings.HasPrefix(subject.AccountID, "demo:") &&
		!(s.unlimitedNegativeCached(subject.AccountID, modelCfg.ID) && s.passNegativeCached(subject.AccountID, modelCfg.ID)) {
		if probeRel, probeOK := s.unlimitedSlots.tryAcquirePreAdmitProbe(subject.AccountID); probeOK {
			// The probe path never waits: it would hold the account's probe
			// for the whole wait.
			if releaseGlobal, gmCode, gmOK := s.routerBackend.acquireGlobalAndModelSlots(r.Context(), modelCfg.ID, routedSlotWait{}); gmOK {
				probedPastAcctCap = true
				releaseProbe = probeRel
				acquired = true
				var wrapOnce sync.Once
				releaseSlot = func() {
					wrapOnce.Do(func() {
						releaseGlobal()
						probeRel()
					})
				}
			} else {
				probeRel()
				slotCode = gmCode
			}
		}
	}
	if !acquired {
		if spillover {
			return false
		}
		if r.Context().Err() != nil && s.routerBackend.slots.queueEnabled() {
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return true
		}
		if freeAccess {
			s.routerBackend.setRoutedSlotRetryAfter(w, slotCode)
			retry := freeAccessRetryAfterUnavailable
			if ra := w.Header().Get("Retry-After"); ra != "" {
				retry = 0
			}
			demand.markGatewayFailure(http.StatusTooManyRequests, errCodeFreeModelUnavailable)
			s.writeFreeAccessRefusal(w, http.StatusTooManyRequests, errCodeFreeModelUnavailable, retry, modelCfg.FreeAccessPaidModelID)
			return true
		}
		msg := "Service is temporarily busy. Please try again shortly."
		if slotCode == "account_concurrency_exceeded" {
			if accountConc > 0 {
				setConcurrencyRateLimitHeaders(w, accountConc, 0, concurrencyRetryAfterSeconds, s.now())
			}
			msg = "Account concurrency limit exceeded"
		}
		s.routerBackend.setRoutedSlotRetryAfter(w, slotCode)
		demand.markGatewayFailure(http.StatusTooManyRequests, slotCode)
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", slotCode, msg)
		return true
	}
	defer releaseSlot()
	if slotWaited {
		// Up to slot_queue_max_wait_ms passed: re-check the client and
		// re-read the clock (admit day, journal time) and breaker state.
		if r.Context().Err() != nil {
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return true
		}
		now = s.now().UTC()
		if !freeAccess {
			targets, allBroken, allCooled = s.routerBackend.selectTargetsForAttemptWithOptions(modelCfg, rawTargets, now, sortMode, prefixKey)
		}
		if allCooled {
			if allowWSFailover {
				return false
			}
			if retryAfterSec := s.routerBackend.earliestRateLimitRetryAfterSeconds(modelCfg, now); retryAfterSec > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
			}
			demand.markGatewayFailure(http.StatusTooManyRequests, "routed_backend_busy")
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "routed_backend_busy", "Service is temporarily busy. Please try again shortly.")
			return true
		}
		if allBroken || len(targets) == 0 {
			if allowWSFailover {
				return false
			}
			demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_backend_unavailable")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly.")
			return true
		}
	}

	hasVideoParts, videoCheckErr := requestHasVideoInputParts(rawBody)
	if videoCheckErr != nil {
		if spillover {
			return false
		}
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_video_input")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_video_input", videoCheckErr.Error())
		return true
	}
	videoMeter := verifiedVideoInputMeterFromContext(r.Context())
	if hasVideoParts || videoMeter != nil {
		if status, errType, code, msg, blocked := checkVideoInputFreeTierGate(subject, chat.Model); blocked {
			if spillover {
				return false
			}
			demand.markGatewayFailure(status, code)
			writeError(w, status, errType, code, msg)
			return true
		}
	}
	if hasVideoParts && videoMeter == nil {
		if spillover {
			return false
		}
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_video_input")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_video_input", "Video input requires server-verified media metering")
		return true
	}
	if videoMeter != nil {
		if err := validateVerifiedVideoInputMeter(videoMeter); err != nil {
			if spillover {
				return false
			}
			demand.markGatewayFailure(http.StatusBadRequest, "invalid_video_input")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_video_input", err.Error())
			return true
		}
	}

	autoCtx := autoRoutingContextFrom(r.Context())
	var autoMatched *routedUpstreamTarget
	if autoCtx != nil {
		// Verify PinnedRelaySlug matches a surviving eligible relay leg before
		// overwriting targets with the synthetic /_relay/auto endpoint.
		var matched *routedUpstreamTarget
		requireZDR := autoCtx.RequireZDR || trustTierFromContext(r.Context()) == trustTierZDR
		for i := range targets {
			t := &targets[i]
			if !isStrictRelayPathURL(t.baseURL) {
				continue
			}
			legOrigin, err := urlOriginString(t.baseURL)
			if err != nil || legOrigin != autoCtx.RelayOrigin {
				continue
			}
			slug := strings.TrimSpace(t.upstreamID)
			if slug == "" {
				slug = strings.TrimSpace(modelCfg.ID)
			}
			if slug != autoCtx.PinnedRelaySlug {
				continue
			}
			if requireZDR && !t.zdr {
				continue
			}
			matched = t
			break
		}
		if matched == nil {
			if requireZDR || trustTierFromContext(r.Context()) != trustTierStandard {
				demand.markGatewayFailure(http.StatusBadRequest, privacyModeUnsatisfied)
				writeError(w, http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, trustTierUnsatisfiedMessage(trustTierZDR))
				return true
			}
			demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_backend_unavailable")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly.")
			return true
		}
		autoMatched = matched
		// Pin upstream dispatch to Relay /_relay/auto with the exact resolved
		// service slug so Coordinator admission, billing, and Relay dispatch agree.
		pinned := routedUpstreamTarget{
			baseURL:       strings.TrimRight(autoCtx.RelayOrigin, "/") + "/_relay/auto",
			apiKey:        autoCtx.RelayAPIKey,
			upstreamID:    autoCtx.PinnedRelaySlug,
			headerTimeout: matched.headerTimeout,
			zdr:           matched.zdr,
		}
		targets = []routedUpstreamTarget{pinned}
	}

	var nativeHints *anthropicNativeHints
	if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
		nativeHints = adapter.nativeHints.Load()
	}
	primaryUpstreamID := targets[0].upstreamID
	cacheKey := s.routerBackend.cacheKeyFor(subject.CacheScope, primaryUpstreamID, now)
	// promptCacheWriteOff: the coordinator cannot price prompt-cache
	// writes (see the admit below), so no breakpoint is forwarded; an
	// empty salt removes every cache_control.
	promptCacheWriteOff := false
	routedCacheSalt := func(key string) string {
		if promptCacheWriteOff {
			return ""
		}
		return anthropicCacheSaltFor(subject.CacheScope, key)
	}
	upstreamBody, emulatedCustomTools, err := buildRoutedRequestPayloadDetailed(rawBody, chat, modelCfg, primaryUpstreamID, effectiveMaxTokens, cacheKey, nativeHints, routedCacheSalt(cacheKey))
	if err != nil {
		if spillover {
			return false
		}
		if errors.Is(err, errRoutedUnsupportedMedia) {
			demand.markGatewayFailure(http.StatusBadRequest, "unsupported_media")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_media", err.Error())
			return true
		}
		var reqErr *routedClientRequestError
		if errors.As(err, &reqErr) {
			demand.markGatewayFailure(http.StatusBadRequest, reqErr.code)
			writeError(w, http.StatusBadRequest, "invalid_request_error", reqErr.code, reqErr.message)
			return true
		}
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		return true
	}
	// The upstream payload is a new copy of the body, held until the stream
	// commits; charge it to the request's hold (body_budget.go).
	if !requestBodyReleaseFrom(r.Context()).chargeCopy(int64(len(upstreamBody))) {
		if spillover {
			return false
		}
		demand.markGatewayFailure(http.StatusServiceUnavailable, "gateway_busy")
		writeGatewayBusy(w)
		return true
	}
	allowLogprobs := modelCfg.EffectiveLogprobs() && routedPayloadRequestsLogprobs(upstreamBody)
	promptBound := routedPromptBound(upstreamBody, modelCfg)
	promptEst := routedPromptEstimateForClose(upstreamBody, promptBound, modelCfg)
	prepaidPromptEst := routedPromptEstimateForPrepaidDisconnect(upstreamBody, promptBound, modelCfg)
	if !spillover {
		demand.setRequest(chat, "", "", effectiveMaxTokens)
		demand.setAttemptedTokens(promptBound, effectiveMaxTokens)
	}

	if r.Context().Err() != nil {
		if spillover {
			return false
		}
		demand.markTerminalOutcome(0, 0, "client_disconnect", true)
		return true
	}

	// Request-id dedupe before admission (#215). Every routed dispatch that
	// owns its request id refuses a concurrent duplicate through the
	// in-process in-flight set. The direct routed path writes nothing: it
	// also refuses an id a local-reservation path already used (one read),
	// and the coordinator's routed hold refuses every replay of a routed id.
	// Only a spillover keeps its durable zero-token claim, so a retry that
	// lands on the WS pool after a routed spillover still meets the id.
	durableClaim := claimLocalReservation && spillover
	if claimLocalReservation {
		inflightKey := routedInflightKey(subject.AccountID, reqID)
		if !s.routedInflight.claim(inflightKey) {
			if onCommit != nil {
				onCommit()
			}
			demand.markGatewayFailure(http.StatusConflict, "duplicate_request_id")
			writeError(w, http.StatusConflict, "invalid_request_error", "duplicate_request_id", "Request ID already has an active quota reservation")
			return true
		}
		defer s.routedInflight.release(inflightKey)
	}
	if claimLocalReservation && !spillover {
		used, probeErr := s.hasLocalRequestIDReservation(r.Context(), subject.AccountID, reqID)
		if probeErr != nil {
			demand.markGatewayFailure(http.StatusServiceUnavailable, "quota_reservation_failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "quota_reservation_failed", "Could not reserve request identity")
			return true
		}
		if used {
			demand.markGatewayFailure(http.StatusConflict, "duplicate_request_id")
			writeError(w, http.StatusConflict, "invalid_request_error", "duplicate_request_id", "Request ID already has an active quota reservation")
			return true
		}
	}

	var claimAt time.Time
	releaseUncommittedClaim := func() {
		if !durableClaim {
			return
		}
		if deleter, ok := s.store.(uncommittedSpilloverClaimDeleter); ok {
			if err := deleter.DeleteUncommittedSpilloverClaim(context.Background(), subject.AccountID, reqID, claimAt); err != nil {
				slog.Warn("failed to delete uncommitted spillover claim",
					"account_id", subject.AccountID, "request_id", reqID, "error", err)
			}
			return
		}
		_ = s.store.RefundReservation(context.Background(), subject.AccountID, reqID, s.now().Unix())
	}
	if durableClaim {
		claimAt = now
		maxAge := time.Duration(max(p.Quotas.ReservationMaxAgeHours, 1)) * time.Hour
		_, claimErr := s.store.ReserveQuota(r.Context(), storage.ReservationRequest{
			AccountID:       subject.AccountID,
			RequestID:       reqID,
			WindowDate:      now.Format("2006-01-02"),
			RequestedTokens: 0,
			AllowanceOnly:   true,
			CreatedAt:       claimAt,
			ExpiresAt:       claimAt.Add(maxAge),
		})
		if errors.Is(claimErr, storage.ErrReservationExists) {
			if onCommit != nil {
				onCommit()
			}
			demand.markGatewayFailure(http.StatusConflict, "duplicate_request_id")
			writeError(w, http.StatusConflict, "invalid_request_error", "duplicate_request_id", "Request ID already has an active quota reservation")
			return true
		}
		if claimErr != nil {
			if spillover {
				return false
			}
			demand.markGatewayFailure(http.StatusServiceUnavailable, "quota_reservation_failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "quota_reservation_failed", "Could not reserve request identity")
			return true
		}
	}

	accountVerified := false
	if freeAccess && subject.AccountID != "" && subject.DemoIdentity == "" &&
		subject.WalletSessionID == "" && !strings.HasPrefix(subject.AccountID, "demo:") {
		accountVerified = s.accountHasVerifiedIdentity(r.Context(), subject.AccountID)
	}
	isChild := isResellerChildRequest(r.Context())
	funding := "auto"
	if isChild {
		funding = "prepaid"
		freeAccess = false
	}
	admitReq := routedBillingAdmitRequest{
		HoldID:               s.routedOfflineAdmitHoldID(),
		AccountID:            subject.AccountID,
		RequestID:            reqID,
		Model:                modelCfg.ID,
		Funding:              funding,
		Day:                  now.Format("2006-01-02"),
		MaxPromptTokensBound: promptBound,
		MaxOutputTokensBound: effectiveMaxTokens,
		KeyID:                subject.KeyID,
		VideoInput:           videoMeter,
		FreeAccess:           freeAccess,
		AccountVerified:      accountVerified,
		CacheWrite:           routedRequestMayWritePromptCache(modelCfg, targets, nativeHints, routedCacheSalt(cacheKey)),
		ChildKey:             isChild,
	}
	// preUnlimitedRelease is a gateway Unlimited slot taken before the
	// admit for an account that opted in to PAYG overflow; the Unlimited
	// branch below uses it instead of acquiring (and possibly waiting for)
	// one. Released on every other exit.
	var preUnlimitedRelease func()
	var preUnlimitedRemaining int
	defer func() {
		if preUnlimitedRelease != nil {
			preUnlimitedRelease()
		}
	}()
	// Video input is never admitted under the plan: take no slot for it.
	if !isChild && !spillover && !freeAccess && !hasVideoParts && videoMeter == nil {
		admitReq.UnlimitedOverflow, admitReq.UnlimitedSlotsFull, preUnlimitedRelease, preUnlimitedRemaining = s.unlimitedOverflowAdmit(r, subject.AccountID, modelCfg.ID)
	}
	admitResp, admitErr := s.admitRoutedBillingWithBalanceClamp(context.Background(), admitReq)
	if admitErr != nil && admitReq.UnlimitedOverflow && admitErr.RawStatus == http.StatusBadRequest && admitErr.RawCode == "invalid_request_body" {
		// A coordinator that predates PAYG overflow (a rollback while this
		// gateway still caches payg_overflow) decodes admit strictly and
		// refuses the fields: admit again without them. Stripped first, as
		// the newest fields, so an older coordinator's other compat
		// retries (cache_write) are not taken for nothing.
		admitReq.UnlimitedOverflow, admitReq.UnlimitedSlotsFull = false, false
		admitReq.HoldID = s.routedOfflineAdmitHoldID()
		admitResp, admitErr = s.admitRoutedBillingWithBalanceClamp(context.Background(), admitReq)
	}
	// dropPromptCacheBreakpoints rebuilds the primary body without any
	// cache_control (and later attempts follow promptCacheWriteOff), for a
	// request whose hold carries no cache-write rate.
	dropPromptCacheBreakpoints := func() bool {
		rebuilt, rebuiltCustomTools, rebuildErr := buildRoutedPayloadForCacheDrop(rawBody, chat, modelCfg, primaryUpstreamID, effectiveMaxTokens, cacheKey, nativeHints, "")
		if rebuildErr != nil {
			return false
		}
		promptCacheWriteOff = true
		upstreamBody = rebuilt
		emulatedCustomTools = rebuiltCustomTools
		promptEst = routedPromptEstimateForClose(upstreamBody, promptBound, modelCfg)
		prepaidPromptEst = routedPromptEstimateForPrepaidDisconnect(upstreamBody, promptBound, modelCfg)
		return true
	}
	if admitErr != nil && admitReq.CacheWrite && admitErr.RawStatus == http.StatusBadRequest && admitErr.RawCode == "invalid_request_body" {
		// A coordinator that predates cache-write pricing decodes admit
		// strictly and refuses cache_write (a gateway deployed first, or a
		// coordinator rollback). Serve the request without forwarding
		// breakpoints, so the upstream writes no cache that would bill at
		// the input rate, and admit it again without the field. Fail closed
		// if rebuilding without breakpoints fails.
		if !dropPromptCacheBreakpoints() {
			releaseUncommittedClaim()
			if spillover {
				return false
			}
			demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_billing_unavailable")
			writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Could not prepare the request payload")
			return true
		}
		admitReq.CacheWrite = false
		admitReq.HoldID = s.routedOfflineAdmitHoldID()
		admitResp, admitErr = s.admitRoutedBillingWithBalanceClamp(context.Background(), admitReq)
	}
	if admitErr != nil && admitReq.AccountVerified && admitErr.RawStatus == http.StatusBadRequest && admitErr.RawCode == "invalid_request_body" {
		// A coordinator that predates account_verified decodes admit strictly
		// and refuses the field. Retry once without it so paid-tier free
		// access stays available during rollout skew while test_drive stays
		// fail-closed.
		admitReq.AccountVerified = false
		admitReq.HoldID = s.routedOfflineAdmitHoldID()
		admitResp, admitErr = s.admitRoutedBillingWithBalanceClamp(context.Background(), admitReq)
	}
	s.noteUnlimitedBusyFromAdmit(subject.AccountID, admitResp, admitErr)
	if !spillover && !freeAccess && shouldReadmitForOverflow(r, admitReq, admitErr) {
		// The account opted in to PAYG overflow but this request went
		// without the flag (no cached setting yet): the busy or paced
		// refusal wrote no hold, so admit the same request again asking
		// for the overflow.
		admitReq.UnlimitedOverflow, admitReq.UnlimitedSlotsFull = true, false
		admitReq.HoldID = s.routedOfflineAdmitHoldID()
		admitResp, admitErr = s.admitRoutedBillingWithBalanceClamp(context.Background(), admitReq)
		s.noteUnlimitedBusyFromAdmit(subject.AccountID, admitResp, admitErr)
	}
	if preUnlimitedRelease != nil && (admitErr != nil || !admitResp.UnlimitedApplied) {
		// Not a plan admit (refused, paced, or billed): give the slot
		// taken before the admit back now.
		preUnlimitedRelease()
		preUnlimitedRelease = nil
	}
	// paceReleasedLease is set when the slow-lane wait gave the general
	// routed lease back; a request that is then admitted as a normal billed
	// request must win it again before dispatch (non-Unlimited branch below).
	var paceReleasedLease bool
	var paceTrace unlimitedPaceTrace
	var earlySSE *earlySSEHold
	if !spillover && fallbackAttemptLedgerFrom(r) == nil && admitErr != nil && admitErr.Code == "plan_slow_lane_paced" && !admitErr.OverflowDeclined {
		// Unlimited slow lane: the coordinator refused with no hold and
		// said when the next request is admitted. Hold the request that
		// long (bounded) instead of failing it, so agents slow down rather
		// than stop. The general routed lease is released while waiting so
		// a paced account never pins global, model or account slots.
		// Skipped on spillover and non-final models fallback candidates so
		// fallback runs immediately while upCtx is still fresh.
		//
		// Gated early SSE keepalive hold: enabled ONLY for plaintext
		// stream: true requests (never stream: false, EHBP, spillover,
		// X-Wait-For-Slot: false, or non-final models fallback legs).
		// Never for a privacy-class or relay-blind request: the routed lane
		// refuses those before admission, and a privacy stream may carry no
		// SSE comment line (SPEC-049 §4.8) even if that ever changed.
		if chat.Stream && waitForUnlimitedSlotWith(r, admitErr.BusyBehavior) && !hasNonEmptyHeaderValue(r.Header, privacyClassHeader) && relayBlindExecutionFor(r) == nil {
			earlySSE = newEarlySSEHold(r.Context(), w)
			defer earlySSE.stop()
		}
		admitResp, admitErr, paceTrace = s.waitUnlimitedPace(r, admitReq, admitResp, admitErr, releaseSlot, earlySSE)
		paceReleasedLease = paceTrace.releasedLease
	}
	writeRoutedError := func(status int, errType, code, msg string) {
		if earlySSE != nil && earlySSE.isCommitted() {
			earlySSE.writeError(status, errType, code, msg)
			return
		}
		writeError(w, status, errType, code, msg)
	}
	if admitErr != nil && routedOfflineTrigger(admitErr) {
		// Coordinator admit outage: a funded request may be admitted
		// offline (SPEC-006-R030 item 3). Spillover keeps its pool
		// fallback, and every non-final models fallback leg (the only legs
		// carrying a fallback ledger) keeps its next candidate; the final
		// leg has no next candidate and may be admitted offline.
		refusal := routedOfflineRequestIDRefusal(r)
		switch {
		case refusal != "":
		case admitReq.ChildKey:
			refusal = "child_key"
		case spillover:
			refusal = "spillover"
		case fallbackAttemptLedgerFrom(r) != nil:
			refusal = "fallback_leg"
		case hasVideoParts || videoMeter != nil:
			refusal = "video_input"
		case paceReleasedLease:
			refusal = "unlimited"
		}
		if refusal == "" && admitReq.CacheWrite {
			// An offline hold has no cache-write rate: serve the request
			// without breakpoints rather than refuse it, or fail closed if
			// rebuilding without breakpoints fails.
			if dropPromptCacheBreakpoints() {
				admitReq.CacheWrite = false
			} else {
				refusal = "cache_write"
			}
		}
		if !admitReq.ChildKey {
			if offlineResp, ok := s.tryRoutedOfflineAdmit(admitReq, admitErr, refusal); ok {
				if offlineResp.offlinePassSlotRelease != nil {
					defer offlineResp.offlinePassSlotRelease()
				}
				admitResp, admitErr = offlineResp, nil
			} else {
				s.journalAmbiguousAdmitCancel(admitReq, admitErr)
			}
		} else {
			s.journalAmbiguousAdmitCancel(admitReq, admitErr)
		}
	}
	if admitErr != nil {
		// Only a definite 4xx refusal proves no hold exists. A transport
		// failure, coordinator 5xx or unreadable response may have created a
		// hold that is later reaped at its bound: never fall back from it.
		if admitErr.Status < 400 || admitErr.Status >= 500 {
			markFallbackBilled(r)
		}
		if admitErr.Status == http.StatusConflict {
			if durableClaim {
				if err := s.store.RefundReservation(context.Background(), subject.AccountID, reqID, s.now().Unix()); err != nil {
					slog.Warn("failed to finalize local conflict claim after routed_hold_conflict",
						"account_id", subject.AccountID, "request_id", reqID, "error", err)
				}
			}
			if onCommit != nil {
				onCommit()
			}
			demand.markGatewayFailure(admitErr.Status, admitErr.Code)
			writeRoutedError(admitErr.Status, admitErr.Type, admitErr.Code, admitErr.Message)
			return true
		}
		releaseUncommittedClaim()
		if spillover {
			return false
		}
		if freeAccess {
			if st, code, retryAfter, ok := s.freeAccessAdmitRefusal(admitErr); ok {
				demand.markGatewayFailure(st, code)
				s.writeFreeAccessRefusal(w, st, code, retryAfter, modelCfg.FreeAccessPaidModelID)
				return true
			}
		}
		if r.Context().Err() != nil && admitErr.Code == "plan_slow_lane_paced" {
			if earlySSE != nil && earlySSE.isCommitted() {
				earlySSE.markDisconnected()
			}
			s.logUnlimitedPacedRefusal(r, subject.AccountID, reqID, modelCfg.ID, "plaintext", "client_disconnect", admitErr.RetryAfter, 0, paceTrace, admitErr.PaceReason)
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return true
		}
		if (admitErr.Status == http.StatusPaymentRequired || (admitErr.Code == "allowance_exhausted" && admitReq.Funding == "auto")) && subject.AccountID != "" {
			s.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, false)
			s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
			if admitErr.Status == http.StatusPaymentRequired {
				s.maybeProbeAccountFundingAsync(subject.AccountID)
			}
		}
		if admitErr.Code == "plan_slots_busy" && (earlySSE == nil || !earlySSE.isCommitted()) {
			setConcurrencyRateLimitHeaders(w, unlimitedSlotsPerAccount, 0, concurrencyRetryAfterSeconds, s.now())
		}
		if admitErr.Code == "pass_slots_busy" && (earlySSE == nil || !earlySSE.isCommitted()) {
			w.Header().Set("Retry-After", "1")
			w.Header().Set(shouldRetryHeader, "true")
		}
		if admitErr.Code == "plan_slow_lane_paced" {
			if earlySSE != nil && earlySSE.isCommitted() {
				s.logUnlimitedPacedRefusal(r, subject.AccountID, reqID, modelCfg.ID, "plaintext", "sse_error", admitErr.RetryAfter, 0, paceTrace, admitErr.PaceReason)
				demand.markGatewayFailure(admitErr.Status, admitErr.Code)
				earlySSE.writePacedError(admitErr.Status, admitErr.Type, admitErr.Code, unlimitedPacedSSEMessageFor(admitErr.OverflowDeclined), admitErr.RetryAfter, s.now())
				return true
			}
			reportedS := setUnlimitedPacedHeaders(w.Header(), admitErr.RetryAfter, s.now())
			w.Header().Set(unlimitedPriorityHeader, unlimitedLaneSlow)
			s.logUnlimitedPacedRefusal(r, subject.AccountID, reqID, modelCfg.ID, "plaintext", "http_429", admitErr.RetryAfter, reportedS, paceTrace, admitErr.PaceReason)
		}
		if admitErr.Code == "pass_slow_lane_paced" && (earlySSE == nil || !earlySSE.isCommitted()) {
			retryS := min(max(int64((admitErr.RetryAfter+time.Second-1)/time.Second), 1), 3600)
			w.Header().Set("Retry-After", strconv.FormatInt(retryS, 10))
			w.Header().Set(shouldRetryHeader, "true")
		}
		demand.markGatewayFailure(admitErr.Status, admitErr.Code)
		writeRoutedError(admitErr.Status, admitErr.Type, admitErr.Code, admitErr.Message)
		return true
	}
	if durableClaim {
		if err := s.store.RefundReservation(context.Background(), subject.AccountID, reqID, s.now().Unix()); err != nil {
			slog.Warn("failed to close local request-id dedupe claim on routed commit",
				"account_id", subject.AccountID, "request_id", reqID, "error", err)
		}
	}
	if onCommit != nil {
		onCommit()
	}
	// admitCompletedAt anchors the 20m Unlimited hold lifetime budget right
	// after the coordinator creates the hold, so all subsequent pre-dispatch
	// waits (journal write, image fetch, slot waits, queue waits) are
	// subtracted from upBudget before upCtx is created.
	admitCompletedAt := s.now()
	// A free request is served only on the coordinator's confirmation of a
	// zero-bound free hold (an older coordinator, or any other admit, is
	// never served as free); a free hold never serves a paid request.
	if freeAccess != admitResp.FreeAccessApplied || (freeAccess && admitResp.BoundCredits != 0) {
		s.cancelPreDispatchRoutedHold(admitReq, admitResp.HoldID, "free_access_unconfirmed", admitResp.Funding, admitResp.Day, true)
		if freeAccess {
			demand.markGatewayFailure(http.StatusTooManyRequests, errCodeFreeModelUnavailable)
			s.writeFreeAccessRefusal(w, http.StatusTooManyRequests, errCodeFreeModelUnavailable, freeAccessRetryAfterUnavailable, modelCfg.FreeAccessPaidModelID)
			return true
		}
		demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_billing_unavailable")
		writeRoutedError(http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Service temporarily unavailable. Please try again shortly.")
		return true
	}
	if admitReq.CacheWrite && admitResp.PromptCacheWritePPM <= 0 && !promptCacheWriteOff {
		// The hold froze no cache-write rate: forward no breakpoints, so
		// no cache write is billed at the plain input rate. If the body
		// cannot be rebuilt, close the hold and refuse rather than forward
		// breakpoints.
		if !dropPromptCacheBreakpoints() {
			s.cancelPreDispatchRoutedHold(admitReq, admitResp.HoldID, "cache_write_rebuild_failed", admitResp.Funding, admitResp.Day, true)
			demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_billing_unavailable")
			writeRoutedError(http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Could not prepare the request payload")
			return true
		}
	}
	clamped := false
	if admitResp.MaxOutputTokens > 0 && admitResp.MaxOutputTokens < effectiveMaxTokens {
		effectiveMaxTokens = admitResp.MaxOutputTokens
		clamped = true
	}
	if spillover {
		demand.resetForRoutedSpillover()
		demand.setRequest(chat, "", "", effectiveMaxTokens)
		demand.setAttemptedTokens(promptBound, effectiveMaxTokens)
	}
	untrack := s.trackRoutedHold(admitResp.HoldID)
	defer untrack()

	var (
		sellerRoute   = s.activeSellerRouting()
		servedSeller  *sellerServed
		sellerOutcome sellerOutcomeState
	)
	var lastCloseResp routedBillingCloseResponse
	var confirmedZeroClose bool
	var servedUpstreamID string
	// observedCacheWriteTok is the served attempt's reported cache-write
	// prompt tokens, set where its usage is read (non-streaming or SSE).
	var observedCacheWriteTok int64
	isObservedUseBound := func(reason string) bool {
		return admitResp.UnlimitedApplied || admitResp.PassApplied || (chat.Stream && admitResp.Funding == "prepaid" && !admitResp.FreeAccessApplied && isPrepaidObservedDisconnectReason(reason))
	}
	closeHoldWithVisualObserved := func(promptTok, cachedTok, compTok, visualTok int64, useBound, useBoundObserved bool, reason string) {
		sellerAttributed := false
		if servedSeller != nil {
			// Every close of a seller-served hold waits for the record, also
			// one that names no seller: a close that overtook the record
			// would turn it into a refusal (routed_hold_conflict).
			servedSeller.resolveHoldSeller()
			var implausible bool
			promptTok, cachedTok, compTok, visualTok, useBound, sellerAttributed, implausible = sellerSettlement(promptTok, cachedTok, compTok, visualTok, useBound, reason, promptBound, effectiveMaxTokens, servedSeller.text)
			if implausible {
				sellerOutcome = sellerOutcomeState{set: true, sticky: true, status: http.StatusBadGateway}
			}
		}
		useBoundObserved = useBound && useBoundObserved && isObservedUseBound(reason)
		if useBoundObserved {
			cachedTok = 0
		}
		// `models` fallback: only a confirmed close at zero tokens without
		// use_bound leaves this attempt uncharged; anything else (a charge,
		// a bound close, an unconfirmed or failed close) stops fallback.
		zeroClose := !useBound && promptTok == 0 && compTok == 0 && visualTok == 0
		if cachedTok < 0 {
			cachedTok = 0
		}
		if cachedTok > promptTok {
			cachedTok = promptTok
		}
		if admitResp.PassApplied && !useBound && promptTok > 0 && s.cfg.RouterBackend.PassAbuseScoring.Enabled {
			s.recordPassClientTelemetryFromRequest(r, chat, subject.AccountID, promptTok, cachedTok)
		}
		cachedTok = routedCloseCachedTokens(cachedTok, admitResp.PromptCacheHitRatePerMtok)
		var writeTok int64
		if !useBound && !promptCacheWriteOff && !modelCfg.DisableAnthropicNative && config.IsAnthropicClaudeModel(servedUpstreamID) {
			writeTok = routedCloseCacheWriteTokens(observedCacheWriteTok, promptTok, cachedTok, admitResp.PromptCacheWritePPM)
		}
		var videoClose *routedVideoInputPayload
		if useBound || promptTok > 0 || compTok > 0 || visualTok > 0 {
			videoClose = buildRoutedVideoCloseInput(admitResp.VideoPricingMode, videoMeter, visualTok, admitResp.VideoVisualIncludedInPrompt)
		}
		reqBody := routedBillingCloseRequest{
			HoldID:                 admitResp.HoldID,
			PromptTokens:           promptTok,
			CachedPromptTokens:     cachedTok,
			CacheWritePromptTokens: writeTok,
			CompletionTokens:       compTok,
			VideoInput:             videoClose,
			UseBound:               useBound,
			UseBoundObserved:       useBoundObserved,
			SettleReason:           reason,
		}
		if sellerAttributed {
			sellerCloseAttribution(&reqBody, servedSeller, admitResp, promptBound, effectiveMaxTokens)
		}
		var cErr *routedBillingHTTPError
		// An offline hold's close always goes to the journal: recovery
		// sends it after the late admit (journalOfflineRoutedClose).
		// Hard ceiling on close retries (3 x routedBillingTimeout 5s + 550ms
		// backoff ~16s) so Unlimited holds always close well inside the 5m
		// margin between the 20m gateway cap and the 25m coordinator reaper.
		closeAllCtx, closeAllCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer closeAllCancel()
		for attempt, delay := range []time.Duration{0, 150 * time.Millisecond, 400 * time.Millisecond} {
			if admitResp.Offline {
				break
			}
			if attempt > 0 {
				time.Sleep(delay)
			}
			var closeResp routedBillingCloseResponse
			closeResp, cErr = s.closeRoutedBillingWithResponse(closeAllCtx, reqBody)
			if cErr == nil {
				lastCloseResp = closeResp
				if sellerAttributed && servedSeller.attributable && !closeResp.sellerDropped {
					s.recordSellerSpend(sellerRoute, servedSeller, closeResp.GrossCredits)
				}
			}
			if cErr == nil || cErr.Status == http.StatusNotFound || cErr.Status == http.StatusConflict {
				s.sealSettlementEffect(journal.Key{
					AccountID: subject.AccountID,
					RequestID: reqID,
					Effect:    journal.EffectRoutedDispatch,
				}, journal.SealSettled)
				if cErr == nil && zeroClose {
					confirmedZeroClose = true
				}
				if cErr != nil || !zeroClose {
					markFallbackBilled(r)
				}
				return
			}
			if cErr.Status >= 400 && cErr.Status < 500 {
				break
			}
		}
		markFallbackBilled(r)
		closeRec := journal.Record{
			Version:                         journal.RecordVersion,
			Kind:                            journal.KindEffect,
			AccountID:                       subject.AccountID,
			RequestID:                       reqID,
			Effect:                          journal.EffectRoutedClose,
			WrittenAtUnixMS:                 s.now().UTC().UnixMilli(),
			RoutedHoldID:                    admitResp.HoldID,
			PromptTokens:                    promptTok,
			RoutedCachedPromptTokens:        cachedTok,
			RoutedPromptCacheHitRatePerMtok: ptrInt64(admitResp.PromptCacheHitRatePerMtok),
			RoutedCacheWritePromptTokens:    writeTok,
			CompletionTokens:                compTok,
			RoutedUseBound:                  useBound,
			RoutedUseBoundObserved:          useBoundObserved,
			RoutedSettleReason:              reason,
			RoutedModel:                     modelCfg.ID,
			RoutedFunding:                   admitResp.Funding,
			RoutedDay:                       admitResp.Day,
			RoutedSupplierOfferID:           reqBody.SupplierOfferID,
			RoutedSellerAccountID:           reqBody.SellerAccountID,
			RoutedSellerPayoutAddress:       reqBody.SellerPayoutAddress,
			RoutedSellerEarnedCredits:       reqBody.SellerEarnedCredits,
		}
		if sellerAttributed && servedSeller.attributable {
			s.recordSellerSpend(sellerRoute, servedSeller, estimateRoutedGrossCredits(admitResp, promptTok, cachedTok, compTok, useBound, useBoundObserved, promptBound, effectiveMaxTokens))
		}
		if videoClose != nil {
			closeRec.RoutedVideoDurationSeconds = videoClose.DurationSeconds
			closeRec.RoutedVideoFrames = videoClose.Frames
			closeRec.RoutedVideoVisualTokens = videoClose.VisualTokens
			closeRec.RoutedVideoVisualIncluded = videoClose.VisualTokensIncludedInPrompt
		}
		if admitResp.Offline {
			s.journalOfflineRoutedClose(closeRec)
			return
		}
		if wErr := s.journal.WriteEffect(closeRec); wErr == nil {
			s.sealSettlementEffect(journal.Key{
				AccountID: subject.AccountID,
				RequestID: reqID,
				Effect:    journal.EffectRoutedDispatch,
			}, journal.SealSettled)
			slog.Warn("routed hold inline close failed; persisted measured EffectRoutedClose for recovery",
				"account_id", subject.AccountID, "request_id", reqID, "hold_id", admitResp.HoldID, "error", cErr)
		} else {
			slog.Warn("routed hold close and EffectRoutedClose journal write failed; journal recovery will close at bound",
				"account_id", subject.AccountID, "request_id", reqID, "hold_id", admitResp.HoldID, "error", cErr, "journal_error", wErr)
		}
	}
	closeHoldWithVisual := func(promptTok, cachedTok, compTok, visualTok int64, useBound bool, reason string) {
		closeHoldWithVisualObserved(promptTok, cachedTok, compTok, visualTok, useBound, false, reason)
	}
	closeHold := func(promptTok, cachedTok, compTok int64, useBound bool, reason string) {
		closeHoldWithVisualObserved(promptTok, cachedTok, compTok, 0, useBound, false, reason)
	}
	closeHoldObservedWithVisual := func(promptTok, cachedTok, compTok, visualTok int64, reason string) {
		observed := isObservedUseBound(reason)
		if observed {
			if !admitResp.UnlimitedApplied && prepaidPromptEst > promptTok {
				promptTok = prepaidPromptEst
			}
			cachedTok = 0
		} else {
			if reason == "completed_without_usage" || reason == "stream_output_exceeded" {
				promptTok, cachedTok, compTok = promptBound, 0, effectiveMaxTokens
			} else {
				promptTok, cachedTok, compTok = 0, 0, 0
			}
		}
		closeHoldWithVisualObserved(promptTok, cachedTok, compTok, visualTok, true, observed, reason)
	}
	closeHoldObserved := func(promptTok, cachedTok, compTok int64, reason string) {
		closeHoldObservedWithVisual(promptTok, cachedTok, compTok, 0, reason)
	}
	if clamped {
		rebuiltBody, rebuiltCustomTools, rebuildErr := buildRoutedRequestPayloadDetailed(rawBody, chat, modelCfg, primaryUpstreamID, effectiveMaxTokens, cacheKey, nativeHints, routedCacheSalt(cacheKey))
		if rebuildErr != nil {
			closeHold(0, 0, 0, false, "clamped_rebuild_failed")
			demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_billing_unavailable")
			writeRoutedError(http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Could not prepare the request payload")
			return true
		}
		upstreamBody = rebuiltBody
		emulatedCustomTools = rebuiltCustomTools
		promptEst = routedPromptEstimateForClose(upstreamBody, promptBound, modelCfg)
		prepaidPromptEst = routedPromptEstimateForPrepaidDisconnect(upstreamBody, promptBound, modelCfg)
		if adapter := responsesAdapterFromContext(r.Context()); adapter != nil {
			adapter.setEffectiveMaxOutputTokens(effectiveMaxTokens)
		}
		if !spillover {
			demand.setRequest(chat, "", "", effectiveMaxTokens)
			demand.setAttemptedTokens(promptBound, effectiveMaxTokens)
		}
	}

	// routedPromptBound already bounds each image_url part via ImageTokenBound
	// independently of URL vs data: URI form. Running post-admit ensures only
	// authenticated, admitted accounts within concurrency limits trigger
	// outbound fetches, and closeHold(0, 0, 0, false, ...) closes both online
	// holds and offline-admitted journal holds cleanly on error or disconnect.
	var remoteImageCache map[string]string
	if modelCfg.EffectiveInlineRemoteImageURLs() {
		inlinedBody, cache, fetchErr := s.routerBackend.activeImageFetcher().inline(r.Context(), subject.AccountID, upstreamBody)
		if fetchErr != nil {
			if r.Context().Err() != nil {
				if earlySSE != nil && earlySSE.isCommitted() {
					earlySSE.markDisconnected()
				}
				closeHold(0, 0, 0, false, "client_disconnect")
				demand.markTerminalOutcome(0, 0, "client_disconnect", true)
				return true
			}
			closeHold(0, 0, 0, false, "remote_image_fetch_failed")
			if errors.Is(fetchErr, errRoutedImageFetchTooManyConcurrent) {
				demand.markGatewayFailure(http.StatusTooManyRequests, "rate_limit_exceeded")
				writeRoutedError(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", fetchErr.Error())
				return true
			}
			if errors.Is(fetchErr, errRoutedImageFetchBusy) {
				demand.markGatewayFailure(http.StatusServiceUnavailable, "remote_image_fetch_busy")
				writeRoutedError(http.StatusServiceUnavailable, "server_error", "remote_image_fetch_busy", fetchErr.Error())
				return true
			}
			if errors.Is(fetchErr, errRoutedUnsupportedMedia) {
				demand.markGatewayFailure(http.StatusBadRequest, "unsupported_media")
				writeRoutedError(http.StatusBadRequest, "invalid_request_error", "unsupported_media", fetchErr.Error())
				return true
			}
			var reqErr *routedClientRequestError
			if errors.As(fetchErr, &reqErr) {
				demand.markGatewayFailure(http.StatusBadRequest, reqErr.code)
				writeRoutedError(http.StatusBadRequest, "invalid_request_error", reqErr.code, reqErr.message)
				return true
			}
			demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
			writeRoutedError(http.StatusBadRequest, "invalid_request_error", "invalid_request", fetchErr.Error())
			return true
		}
		upstreamBody = inlinedBody
		remoteImageCache = cache
	}
	if !modelCfg.AllowRemoteImageURLs {
		if rawErr := assertNoRawRemoteImageURLs(upstreamBody); rawErr != nil {
			closeHold(0, 0, 0, false, "remote_image_fetch_failed")
			demand.markGatewayFailure(http.StatusBadRequest, "unsupported_media")
			writeRoutedError(http.StatusBadRequest, "invalid_request_error", "unsupported_media", rawErr.Error())
			return true
		}
	}

	rlLimit, rlRemaining := 0, 0
	if !probedPastAcctCap && accountConc > 0 && subject.AccountID != "" {
		rlLimit, rlRemaining = accountConc, acctRemaining
	}
	if earlySSE == nil || !earlySSE.isCommitted() {
		setUnlimitedLaneHeaders(w.Header(), admitResp)
		setBillingModeHeader(w.Header(), admitResp)
	}
	// Unlimited Plan: release the general routed concurrency lease BEFORE
	// waiting for an Unlimited slot so waiting never pins globalSem/modelSem
	// or acctInFlight (releaseSlot is sync.Once-guarded across all held
	// leases), then restrict multi-upstream targets strictly to relay /
	// unlimited-eligible legs and re-acquire global/model slots.
	if admitResp.UnlimitedApplied {
		releaseSlot()
		if autoCtx == nil {
			targets = unlimitedTargetsFor(rawTargets, totalConfiguredTargets)
		} else if autoMatched == nil || len(unlimitedTargetsFor([]routedUpstreamTarget{*autoMatched}, totalConfiguredTargets)) == 0 {
			targets = nil
		}
		if len(targets) == 0 {
			closeHold(0, 0, 0, false, "unlimited_capacity_unavailable")
			demand.markGatewayFailure(http.StatusServiceUnavailable, "unlimited_capacity_unavailable")
			writeRoutedError(http.StatusServiceUnavailable, "server_error", "unlimited_capacity_unavailable", "Service temporarily unavailable. Please try again shortly.")
			return true
		}
		unlimitedLimit := unlimitedSlotLimit(admitResp.UnlimitedAgents)
		var releaseUnlimited func()
		var unlimitedRemaining int
		var ok bool
		if preUnlimitedRelease != nil && s.unlimitedSlots.inFlight(subject.AccountID) > unlimitedLimit {
			// Taken under a cached seat count above the admit's (seats
			// were removed): give it back and acquire under the admit's.
			preUnlimitedRelease()
			preUnlimitedRelease = nil
		}
		if preUnlimitedRelease != nil {
			releaseUnlimited, unlimitedRemaining, ok = preUnlimitedRelease, min(preUnlimitedRemaining, max(0, unlimitedLimit-s.unlimitedSlots.inFlight(subject.AccountID))), true
			preUnlimitedRelease = nil
		} else {
			releaseUnlimited, unlimitedRemaining, ok = s.unlimitedSlots.acquireWithRemaining(r.Context(), subject.AccountID, unlimitedLimit, waitForUnlimitedSlotWith(r, admitResp.BusyBehavior), s.modelSlotWait)
		}
		if !ok {
			closeHold(0, 0, 0, false, "unlimited_slots_busy")
			if r.Context().Err() != nil {
				if earlySSE != nil && earlySSE.isCommitted() {
					earlySSE.markDisconnected()
				}
				demand.markTerminalOutcome(0, 0, "client_disconnect", true)
				return true
			}
			if earlySSE == nil || !earlySSE.isCommitted() {
				setConcurrencyRateLimitHeaders(w, unlimitedLimit, 0, concurrencyRetryAfterSeconds, s.now())
			}
			demand.markGatewayFailure(http.StatusTooManyRequests, "plan_slots_busy")
			writeRoutedError(http.StatusTooManyRequests, "rate_limit_exceeded", "plan_slots_busy", "All Unlimited plan agent slots are busy; retry when one finishes")
			return true
		}
		defer releaseUnlimited()
		releaseUnlimitedInflight, inflightOK := s.unlimitedSlots.tryAcquireGatewayInflight(s.cfg.RouterBackend.UnlimitedMaxInflight)
		if !inflightOK {
			closeHold(0, 0, 0, false, "unlimited_capacity_unavailable")
			demand.markGatewayFailure(http.StatusServiceUnavailable, "unlimited_capacity_unavailable")
			writeRoutedError(http.StatusServiceUnavailable, "server_error", "unlimited_capacity_unavailable", "Service temporarily unavailable. Please try again shortly.")
			return true
		}
		defer releaseUnlimitedInflight()
		rlLimit, rlRemaining = unlimitedLimit, unlimitedRemaining
		s.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, true)
		s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
		resumeWait := slotWait
		resumeWait.resume = true
		releaseGlobalModel, gmCode, gmOK := s.routerBackend.acquireGlobalAndModelSlots(r.Context(), modelCfg.ID, resumeWait)
		if !gmOK {
			closeHold(0, 0, 0, false, gmCode)
			if r.Context().Err() != nil {
				if earlySSE != nil && earlySSE.isCommitted() {
					earlySSE.markDisconnected()
				}
				demand.markTerminalOutcome(0, 0, "client_disconnect", true)
				return true
			}
			if earlySSE == nil || !earlySSE.isCommitted() {
				s.routerBackend.setRoutedSlotRetryAfter(w, gmCode)
			}
			demand.markGatewayFailure(http.StatusTooManyRequests, gmCode)
			writeRoutedError(http.StatusTooManyRequests, "rate_limit_exceeded", gmCode, "Service is temporarily busy. Please try again shortly.")
			return true
		}
		defer releaseGlobalModel()
		r = r.WithContext(withUnlimitedTrafficClass(r.Context()))
	} else {
		if admitResp.PassApplied {
			if !admitResp.Offline {
				// Track live online Pass streams against max_concurrent_slots so
				// a subsequent coordinator outage cannot push total concurrency
				// past the tier ceiling. Offline Pass admits already acquired
				// their slot in tryRoutedOfflineAdmit.
				releasePassSlot := s.passSlots.track(subject.AccountID)
				defer releasePassSlot()
			}
			if releaseProbe != nil {
				// Release the pre-admit probe immediately once Pass is confirmed
				// while keeping the global/model slot held for the stream lifetime.
				// Coordinator admitPassCheckTx is the sole replica-safe authority
				// for Pass max_concurrent_slots online; during an outage,
				// tryRoutedOfflineAdmit enforces the snapshot's slot limit locally.
				releaseProbe()
			}
			if !admitResp.Offline {
				s.notePassAdmit(subject.AccountID, modelCfg.ID, true)
			}
			s.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, false)
			// Omit X-RateLimit-*-Requests until coordinator reports authoritative
			// Pass slot limit/remaining rather than emitting a clamped accountConc (e.g. 2).
			rlLimit, rlRemaining = 0, 0
			if perReplica := passPerReplicaRPMLimit(admitResp.PassRPM, s.cfg.RouterBackend.PassReplicaCount); perReplica > 0 && s.passRPMLimits != nil {
				decision := s.passRPMLimits.allowPerMinute(subject.AccountID, perReplica, s.now())
				if !decision.Admitted {
					releaseSlot()
					closeHold(0, 0, 0, false, "pass_rpm_exceeded")
					if earlySSE == nil || !earlySSE.isCommitted() {
						w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
						w.Header().Set(shouldRetryHeader, "true")
					}
					demand.markGatewayFailure(http.StatusTooManyRequests, "pass_rpm_exceeded")
					writeRoutedError(http.StatusTooManyRequests, "rate_limit_exceeded", "pass_rpm_exceeded", "Pass requests per minute limit exceeded. Please retry shortly.")
					return true
				}
			}
			r = r.WithContext(withPassTrafficClass(r.Context()))
		} else {
			if !admitResp.UnlimitedApplied && !isPaygOverflowAdmit(admitResp) && admitResp.Funding == "prepaid" && admitResp.BoundCredits > 0 && !admitResp.FreeAccessApplied && !admitResp.Offline {
				// Preserve an unexpired positive Pass mark (without extending TTL)
				// on funded prepaid non-Pass admits (e.g. payg_fallback) so a cold
				// funding cache does not re-clamp a paying Pass subscriber to 2;
				// accounts without a positive mark still record a 30s negative mark.
				s.notePassNegativeIfUnentitled(subject.AccountID, modelCfg.ID)
			} else {
				s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
			}
			// A PAYG overflow admit is an ordinary billed request, but the
			// account stays entitled to the plan on the model: keep the
			// positive mark so its next covered requests still probe admission.
			s.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, isPaygOverflowAdmit(admitResp))
		}
		if probedPastAcctCap && !admitResp.PassApplied {
			s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
			releaseSlot()
			closeHold(0, 0, 0, false, "account_concurrency_exceeded")
			if earlySSE == nil || !earlySSE.isCommitted() {
				// Nothing is billed: drop the overflow label.
				w.Header().Del(billingModeHeader)
			}
			if r.Context().Err() != nil {
				if earlySSE != nil && earlySSE.isCommitted() {
					earlySSE.markDisconnected()
				}
				demand.markTerminalOutcome(0, 0, "client_disconnect", true)
				return true
			}
			if earlySSE == nil || !earlySSE.isCommitted() {
				setConcurrencyRateLimitHeaders(w, accountConc, 0, concurrencyRetryAfterSeconds, s.now())
			}
			demand.markGatewayFailure(http.StatusTooManyRequests, "account_concurrency_exceeded")
			writeRoutedError(http.StatusTooManyRequests, "rate_limit_exceeded", "account_concurrency_exceeded", "Account concurrency limit exceeded")
			return true
		}
		if paceReleasedLease {
			// Rare: the plan ended during a slow-lane wait, so this is now
			// a normal billed request whose lease was given back. Win it
			// again or refuse; never dispatch a billed request without one.
			paceWait := slotWait
			paceWait.resume = true
			var (
				rel            func()
				reacqRemaining int
				code           string
				ok             bool
			)
			if admitResp.PassApplied {
				// Coordinator admitPassCheckTx enforces Pass max_concurrent_slots
				// across replicas, so re-acquire only global/model slots here
				// (same pattern as Unlimited handoff above).
				rel, code, ok = s.routerBackend.acquireGlobalAndModelSlots(r.Context(), modelCfg.ID, paceWait)
			} else {
				rel, reacqRemaining, code, ok, _ = s.routerBackend.acquireSlotsWithRemaining(r.Context(), modelCfg.ID, subject.AccountID, accountConc, paceWait)
			}
			if !ok {
				closeHold(0, 0, 0, false, code)
				if r.Context().Err() != nil {
					if earlySSE != nil && earlySSE.isCommitted() {
						earlySSE.markDisconnected()
					}
					demand.markTerminalOutcome(0, 0, "client_disconnect", true)
					return true
				}
				msg := "Service is temporarily busy. Please try again shortly."
				if code == "account_concurrency_exceeded" {
					if earlySSE == nil || !earlySSE.isCommitted() {
						setConcurrencyRateLimitHeaders(w, accountConc, 0, concurrencyRetryAfterSeconds, s.now())
					}
					msg = "Account concurrency limit exceeded"
				}
				if earlySSE == nil || !earlySSE.isCommitted() {
					s.routerBackend.setRoutedSlotRetryAfter(w, code)
				}
				demand.markGatewayFailure(http.StatusTooManyRequests, code)
				writeRoutedError(http.StatusTooManyRequests, "rate_limit_exceeded", code, msg)
				return true
			}
			defer rel()
			if !admitResp.PassApplied && accountConc > 0 {
				rlLimit, rlRemaining = accountConc, reacqRemaining
			}
		}
	}

	if r.Context().Err() != nil {
		closeHold(0, 0, 0, false, "client_disconnect_pre_dispatch")
		if earlySSE != nil && earlySSE.isCommitted() {
			earlySSE.markDisconnected()
		}
		demand.markTerminalOutcome(0, 0, "client_disconnect", true)
		return true
	}

	elapsedSinceAdmit := s.now().Sub(admitCompletedAt)
	if admitResp.UnlimitedApplied && elapsedSinceAdmit >= unlimitedMaxRequestBudget {
		closeHold(0, 0, 0, false, "unlimited_budget_exhausted")
		demand.markGatewayFailure(http.StatusGatewayTimeout, "upstream_timeout")
		if earlySSE != nil && earlySSE.isCommitted() {
			earlySSE.writeError(http.StatusGatewayTimeout, "server_error", "upstream_timeout", "Request timed out before dispatch. Please retry.")
		} else {
			writeRoutedError(http.StatusGatewayTimeout, "server_error", "upstream_timeout", "Request timed out before dispatch. Please retry.")
		}
		return true
	}

	journalRec := journal.Record{
		Version:            journal.RecordVersion,
		Kind:               journal.KindEffect,
		AccountID:          subject.AccountID,
		RequestID:          reqID,
		Effect:             journal.EffectRoutedDispatch,
		WrittenAtUnixMS:    s.now().UTC().UnixMilli(), // after any Unlimited or queue wait; cache keys keep the earlier now
		RoutedHoldID:       admitResp.HoldID,
		RoutedBoundCredits: admitResp.BoundCredits,
		RoutedModel:        modelCfg.ID,
		RoutedFunding:      admitResp.Funding,
		RoutedDay:          admitResp.Day,
	}
	if err := s.journal.WriteEffect(journalRec); err != nil {
		slog.Error("routed dispatch journal write failed; closing hold before dispatch",
			"account_id", subject.AccountID, "request_id", reqID, "hold_id", admitResp.HoldID, "error", err)
		// The hold may stay open if this close fails: never fall back from here.
		markFallbackBilled(r)
		for attempt := 0; attempt < 2 && !admitResp.Offline; attempt++ {
			if cErr := s.closeRoutedBilling(context.Background(), routedBillingCloseRequest{
				HoldID:       admitResp.HoldID,
				SettleReason: "journal_write_failed",
			}); cErr == nil || cErr.Status == http.StatusNotFound || cErr.Status == http.StatusConflict {
				break
			}
		}
		demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_billing_unavailable")
		writeRoutedError(http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Settlement journal unavailable")
		return true
	}

	admitWallMS := max(int64(0), time.Since(reqWallStart).Milliseconds())

	if p == nil {
		p = s.policy()
	}
	timeout := time.Duration(max(s.routerBackend.cfg.TimeoutSeconds, 1)) * time.Second
	upBudget := timeout
	httpClient := s.routerBackend.nonStreamClient
	nonStreamHeaderTimeout := s.routerBackend.nonStreamHeaderTimeout
	if chat.Stream {
		httpClient = s.routerBackend.client
		upBudget = s.effectiveRoutedStreamBudgetWithPolicy(subject.AccountID, modelCfg.ID, upBudget, effectiveMaxTokens, promptBound, chat.hasStructuredOutput(), p)
		upBudget = clampUnlimitedRequestBudget(upBudget, admitResp.UnlimitedApplied, elapsedSinceAdmit)
	} else {
		if nonStream := p.NonStreamRequestTimeout(); nonStream > upBudget {
			upBudget = nonStream
		}
		upBudget = clampUnlimitedRequestBudget(upBudget, admitResp.UnlimitedApplied, elapsedSinceAdmit)
		if neededHeader := upBudget + 30*time.Second; neededHeader > nonStreamHeaderTimeout {
			nonStreamHeaderTimeout = neededHeader
			httpClient = s.routerBackend.clientForNonStreamHeader(neededHeader)
		}
	}
	if httpClient == nil {
		httpClient = s.routerBackend.client
	}
	// upCtx bounds the entire dispatch for this hold (all target fallback
	// legs, upload retries, pre-token probes, and body reads); nothing below
	// raises upBudget or derives a longer-lived request context.
	upCtx, upCancel := context.WithTimeout(r.Context(), upBudget)
	defer upCancel()

	maxStreamBytes := int64(routedMaxStreamBytes)
	if chat.Stream {
		if scaled := effectiveMaxTokens * 2048; scaled > maxStreamBytes {
			maxStreamBytes = min(scaled, int64(routedMaxStreamBytesCeiling))
		}
	}
	maxPreTokenChunks, maxPreTokenBytes := s.routerBackend.effectivePreTokenLimits()

	var (
		resp                      *http.Response
		cancelWin                 func()
		endpoint                  string
		preTokenRes               *routedPreTokenProbeResult
		attemptWallStart          = time.Now()
		attemptHeaderDur          time.Duration
		hasAttemptHeaderDur       bool
		lastCloseReason           = "upstream_error"
		lastHTTPStatus            = http.StatusServiceUnavailable
		lastErrType               = "service_unavailable"
		lastErrCode               = "routed_backend_unavailable"
		lastErrMsg                = "Service temporarily unavailable. Please try again shortly."
		multiUpstream             = len(targets) > 1
		hadAnyAttempt             bool
		nonFailoverClientRejected bool
		skippedCooled             bool
		startIdx                  = 0
		// freeRetryAfter is the relay's wait on a free service refusal.
		freeRetryAfter time.Duration
	)
	anthropicSingleChoice := anthropicMessagesAdapterFromContext(r.Context()) != nil
	// Structured thinking (signatures, redacted/encrypted reasoning) is
	// surfaced to /v1/messages buyers only from a Claude upstream: opaque
	// reasoning from another provider would come back as a "signed" block
	// that Claude rejects on the next turn.
	keepThinkingFor := func(upstreamID string) bool {
		return anthropicSingleChoice && !modelCfg.DisableAnthropicNative && config.IsAnthropicClaudeModel(upstreamID)
	}

	// retryUploadOnce gives a request whose upload timed out one more attempt
	// at the same target, when no leg after idx is usable. Nothing has been
	// relayed, and the request keeps its one hold, which closes once with the
	// final outcome.
	var retriedUpload bool
	retryUploadOnce := func(idx int, target routedUpstreamTarget) {
		if retriedUpload || freeAccess { // free requests get one attempt
			return
		}
		for _, cand := range targets[idx+1:] {
			if !s.routerBackend.breakerOpen(cand.baseURL, s.now().UTC()) &&
				!s.routerBackend.rateLimitCooldownOpen(cand.baseURL, s.now().UTC()) {
				return
			}
		}
		retriedUpload = true
		s.routerBackend.uploads.retries.Add(1)
		targets = append(targets[:len(targets):len(targets)], target)
	}

	recordTargetOutcome := func(target routedUpstreamTarget, ok bool, status int, retryAfter time.Duration, elapsed time.Duration, countBreaker bool) {
		if servedSeller != nil {
			// Buyer disconnects and the shared deadline are not seller faults.
			if !sellerOutcome.sticky && (ok || (upCtx.Err() == nil && r.Context().Err() == nil)) {
				sellerOutcome = sellerOutcomeState{set: true, ok: ok, status: status}
			}
			return
		}
		if freeAccess || autoCtx != nil {
			// The free service shares the paid model's relay base URL, and
			// auto-routing shares a single /_relay/auto path across all models
			// (Relay enforces per-leg breakers): never strike the shared URL.
			return
		}
		if status == http.StatusRequestTimeout {
			// One large upload over a slow path does not show that the
			// backend is down: do not open the breaker for all traffic.
			countBreaker = false
			s.routerBackend.uploads.timeouts.Add(1)
		}
		attemptNow := s.now().UTC()
		latMs := float64(elapsed) / float64(time.Millisecond)
		if ok {
			s.routerBackend.recordSuccess(target.baseURL)
			s.routerBackend.recordAdaptiveOutcome(modelCfg, target.baseURL, true, 0, latMs, attemptNow)
			return
		}
		if status == http.StatusTooManyRequests {
			s.routerBackend.recordRateLimit(target.baseURL, attemptNow, retryAfter, countBreaker)
			s.routerBackend.recordAdaptiveOutcome(modelCfg, target.baseURL, false, 1.25, latMs, attemptNow)
			return
		}
		if countBreaker {
			s.routerBackend.recordFailure(target.baseURL, attemptNow)
		}
		s.routerBackend.recordAdaptiveOutcome(modelCfg, target.baseURL, false, 1.0, latMs, attemptNow)
	}

	recordProbeFailure := func(target routedUpstreamTarget, probe routedPreTokenProbeResult, elapsed time.Duration) {
		if probe.isRateLimitError {
			recordTargetOutcome(target, false, http.StatusTooManyRequests, 0, elapsed, true)
			lastCloseReason = "upstream_sse_error"
			lastHTTPStatus = http.StatusBadGateway
			lastErrMsg = "Service temporarily unavailable. Please try again shortly."
		} else {
			recordTargetOutcome(target, false, http.StatusBadGateway, 0, elapsed, true)
			if probe.isSSEError {
				lastCloseReason = "upstream_sse_error"
				lastHTTPStatus = http.StatusBadGateway
				lastErrMsg = "Service temporarily unavailable. Please try again shortly."
			} else if probe.isTTFTTimeout {
				lastCloseReason = "upstream_header_timeout"
				lastHTTPStatus = http.StatusGatewayTimeout
				lastErrMsg = "Request timed out. Please try again."
			} else {
				lastCloseReason = "upstream_error"
				lastHTTPStatus = http.StatusBadGateway
				lastErrMsg = "Service temporarily unavailable. Please try again shortly."
			}
		}
		lastErrType = "api_error"
		lastErrCode = "routed_backend_unavailable"
	}

	hasRemainingEquiv := func(idx int, cur routedUpstreamTarget) bool {
		for j := idx + 1; j < len(targets); j++ {
			cand := targets[j]
			if s.routerBackend.breakerOpen(cand.baseURL, s.now().UTC()) ||
				s.routerBackend.rateLimitCooldownOpen(cand.baseURL, s.now().UTC()) {
				continue
			}
			if areTargetsModelEquivalent(modelCfg, cur, cand) {
				return true
			}
		}
		return false
	}

	// Seller offers go first (never hedged); failures fall through below.
	// Auto-routed requests must stay on /_relay/auto and never detour to sellers.
	if autoCtx == nil && sellerRoute != nil && !admitResp.Offline && sellerRouteEligible(r, modelCfg, admitResp, sortMode, s.isWholesaleAccountWithPolicy(subject.AccountID, p), hasVideoParts || videoMeter != nil, nativeHints != nil, allowLogprobs) {
		sv, sentThenGone := s.trySellerOffers(r.Context(), upCtx, sellerRoute, sellerAttemptParams{
			rawBody: rawBody, remoteImageCache: remoteImageCache, chat: chat, modelCfg: modelCfg,
			maxTokens: effectiveMaxTokens, maxStreamBytes: maxStreamBytes,
			promptBound: promptBound, upBudget: upBudget,
			maxPreChunks: maxPreTokenChunks, maxPreBytes: maxPreTokenBytes,
			gatewayRespID: gatewayRespID, anthropicSingleChoice: anthropicSingleChoice,
			buyerAccountID: subject.AccountID, keepThinking: keepThinkingFor,
		})
		if sentThenGone {
			closeHoldObserved(promptEst, 0, 0, "client_disconnect_after_dispatch")
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return true
		}
		if sv != nil {
			servedSeller = sv
			// Who is paid is recorded on the hold before the close, which
			// may only name this seller; a streamed response does not wait
			// for it.
			s.startHoldSellerRecord(r.Context(), admitResp.HoldID, sv)
			defer sv.done()
			defer func() {
				if sellerOutcome.set {
					s.recordSellerOutcome(sellerRoute, sv.lease.Offer.ID, sellerOutcome.ok, sellerOutcome.status, "served response outcome")
				}
			}()
			w.Header().Set(sellerSupplierHeader, "marketplace")
			resp = sv.resp
			endpoint = strings.TrimRight(sv.lease.Offer.BaseURL, "/")
			servedUpstreamID = sv.lease.Offer.UpstreamModel
			preTokenRes = sv.probe
			attemptWallStart = sv.start
		}
	}

	// Optional equivalence-gated pre-token hedged racing when explicitly configured
	// (skipped for Unlimited and Pass traffic so it never races/fails over across targets).
	if resp == nil && !admitResp.UnlimitedApplied && !admitResp.PassApplied && chat.Stream && s.routerBackend.cfg.HedgedRacingDelayMs > 0 && len(targets) > 1 && areTargetsModelEquivalent(modelCfg, targets[0], targets[1]) {
		ttft0 := s.routerBackend.effectiveTTFTCutoff(modelCfg, targets[0], true, promptBound)
		ttft1 := s.routerBackend.effectiveTTFTCutoff(modelCfg, targets[1], hasRemainingEquiv(1, targets[1]), promptBound)
		var ranHedge bool
		win, winCancel, failP, failS := s.tryHedgedStreamPair(
			upCtx, r, rawBody, remoteImageCache, chat, modelCfg,
			targets[0], targets[1], upstreamBody, primaryUpstreamID,
			effectiveMaxTokens, maxStreamBytes, subject.CacheScope, routedCacheSalt, now,
			time.Duration(s.routerBackend.cfg.HedgedRacingDelayMs)*time.Millisecond,
			gatewayRespID, ttft0, ttft1, anthropicSingleChoice, &ranHedge,
		)
		if ranHedge {
			startIdx = 2
			recordNonCancelledLoser := func(loser *hedgedStreamOutcome) {
				if loser == nil {
					return
				}
				if loser.httpStatus != 0 && isRoutedFailoverStatus(loser.httpStatus, multiUpstream) {
					recordTargetOutcome(loser.target, false, loser.httpStatus, loser.retryAfter, loser.elapsed, true)
				} else if loser.probeErr != nil && !errors.Is(loser.probeErr, context.Canceled) {
					if loser.probe.isRateLimitError {
						recordTargetOutcome(loser.target, false, http.StatusTooManyRequests, 0, loser.elapsed, true)
					} else {
						recordTargetOutcome(loser.target, false, http.StatusBadGateway, 0, loser.elapsed, true)
					}
				} else if loser.reqErr != nil && !errors.Is(loser.reqErr, context.Canceled) && !errors.Is(loser.reqErr, errRequestBodyBudget) {
					// A leg the request-body budget kept from being sent
					// says nothing about its upstream.
					recordTargetOutcome(loser.target, false, http.StatusBadGateway, 0, loser.elapsed, true)
				}
			}
			if win != nil {
				cancelWin = winCancel
				recordNonCancelledLoser(failP)
				recordNonCancelledLoser(failS)
				s.routerBackend.recordTTFT(modelCfg, win.target.baseURL, promptBound, win.probe.ttft, s.now().UTC())
				resp = win.resp
				endpoint = win.target.baseURL
				servedUpstreamID = win.target.upstreamID
				pr := win.probe
				preTokenRes = &pr
				attemptWallStart = time.Now()
			} else {
				if r.Context().Err() != nil {
					reqSent := (failP != nil && failP.wroteRequest) || (failS != nil && failS.wroteRequest)
					if reqSent {
						closeHoldObserved(promptEst, 0, 0, "client_disconnect_after_dispatch")
					} else {
						closeHold(0, 0, 0, false, "client_disconnect_pre_response")
					}
					demand.markTerminalOutcome(0, 0, "client_disconnect", true)
					return true
				}
				hadAnyAttempt = true
				var rejectedOutcome *hedgedStreamOutcome
				for _, failed := range []*hedgedStreamOutcome{failP, failS} {
					if failed == nil || failed.httpStatus == 0 || isRoutedFailoverStatus(failed.httpStatus, multiUpstream) {
						continue
					}
					status, errType, errCode, errMsg := scrubRoutedUpstreamErrorWithBody(failed.httpStatus, failed.errBody)
					if rejectedOutcome == nil || errCode == "context_length_exceeded" || errCode == "unsupported_media" {
						rejectedOutcome = failed
						lastCloseReason = "upstream_rejected"
						lastHTTPStatus, lastErrType, lastErrCode, lastErrMsg = status, errType, errCode, errMsg
						nonFailoverClientRejected = lastHTTPStatus >= 400 && lastHTTPStatus < 500
						startIdx = len(targets)
						if errCode == "context_length_exceeded" || errCode == "unsupported_media" {
							break
						}
					}
				}
				for _, failed := range []*hedgedStreamOutcome{failP, failS} {
					if failed == nil || failed == rejectedOutcome {
						continue
					}
					// If a hedged sibling short-circuited on non-failover 4xx and canceled this attempt
					// while upCtx stayed live, skip recording a spurious failure or breaker strike.
					if upCtx.Err() == nil && failed.httpStatus == 0 &&
						(errors.Is(failed.reqErr, context.Canceled) || errors.Is(failed.probeErr, context.Canceled)) {
						continue
					}
					// A leg the request-body budget kept from being sent was
					// never tried: no failure or breaker strike for its upstream.
					if errors.Is(failed.reqErr, errRequestBodyBudget) {
						continue
					}
					if rejectedOutcome != nil {
						// Preserve genuine failure/breaker/rate-limit accounting for the sibling leg
						// without overwriting the deterministic 4xx rejection response.
						if failed.httpStatus != 0 && isRoutedFailoverStatus(failed.httpStatus, multiUpstream) {
							recordTargetOutcome(failed.target, false, failed.httpStatus, failed.retryAfter, failed.elapsed, true)
						} else if failed.probeErr != nil && !errors.Is(failed.probeErr, context.Canceled) {
							strike := upCtx.Err() == nil || failed.probe.isTTFTTimeout
							if failed.probe.isRateLimitError {
								recordTargetOutcome(failed.target, false, http.StatusTooManyRequests, 0, failed.elapsed, strike)
							} else {
								recordTargetOutcome(failed.target, false, http.StatusBadGateway, 0, failed.elapsed, strike)
							}
						} else if isTimeoutError(failed.reqErr) {
							recordTargetOutcome(failed.target, false, http.StatusGatewayTimeout, 0, failed.elapsed, upCtx.Err() == nil)
						} else if failed.reqErr != nil && !errors.Is(failed.reqErr, context.Canceled) {
							recordTargetOutcome(failed.target, false, http.StatusBadGateway, 0, failed.elapsed, upCtx.Err() == nil)
						}
						continue
					}
					if upCtx.Err() != nil && (failed.reqErr != nil || (failed.probeErr != nil && !failed.probe.isTTFTTimeout)) {
						lastCloseReason = "upstream_header_timeout"
						lastHTTPStatus = http.StatusGatewayTimeout
						lastErrType = "api_error"
						lastErrCode = "routed_backend_unavailable"
						lastErrMsg = "Request timed out. Please try again."
						startIdx = len(targets)
						break
					}
					if failed.httpStatus != 0 {
						recordTargetOutcome(failed.target, false, failed.httpStatus, failed.retryAfter, failed.elapsed, true)
						lastCloseReason = "upstream_error"
						lastHTTPStatus = http.StatusBadGateway
						lastErrType = "api_error"
						lastErrCode = "routed_backend_unavailable"
						lastErrMsg = "Service temporarily unavailable. Please try again shortly."
						if failed.httpStatus == http.StatusRequestTimeout {
							retryUploadOnce(1, failed.target)
						}
					} else if failed.probeErr != nil {
						recordProbeFailure(failed.target, failed.probe, failed.elapsed)
					} else if isTimeoutError(failed.reqErr) {
						recordTargetOutcome(failed.target, false, http.StatusGatewayTimeout, 0, failed.elapsed, upCtx.Err() == nil)
						lastCloseReason = "upstream_header_timeout"
						lastHTTPStatus = http.StatusGatewayTimeout
						lastErrType = "api_error"
						lastErrCode = "routed_backend_unavailable"
						lastErrMsg = "Request timed out. Please try again."
					} else if failed.reqErr != nil {
						recordTargetOutcome(failed.target, false, http.StatusBadGateway, 0, failed.elapsed, upCtx.Err() == nil)
						lastCloseReason = "upstream_transport_error"
						lastHTTPStatus = http.StatusBadGateway
						lastErrType = "api_error"
						lastErrCode = "routed_backend_unavailable"
						lastErrMsg = "Service temporarily unavailable. Please try again shortly."
					}
				}
			}
		}
	}
	if cancelWin != nil {
		defer cancelWin()
	}

	for i := startIdx; resp == nil && i < len(targets); i++ {
		target := targets[i]
		if r.Context().Err() != nil {
			closeHold(0, 0, 0, false, "client_disconnect_pre_dispatch")
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return true
		}
		if upCtx.Err() != nil {
			lastCloseReason = "upstream_header_timeout"
			lastHTTPStatus = http.StatusGatewayTimeout
			lastErrType = "api_error"
			lastErrCode = "routed_backend_unavailable"
			lastErrMsg = "Request timed out. Please try again."
			break
		}
		if !freeAccess && s.routerBackend.breakerOpen(target.baseURL, s.now().UTC()) {
			continue
		}
		if !freeAccess && s.routerBackend.rateLimitCooldownOpen(target.baseURL, s.now().UTC()) {
			skippedCooled = true
			continue
		}

		attemptBody := upstreamBody
		if target.upstreamID != primaryUpstreamID {
			attemptCacheKey := s.routerBackend.cacheKeyFor(subject.CacheScope, target.upstreamID, now)
			rebuilt, buildErr := buildRoutedRequestPayloadWithHints(rawBody, chat, modelCfg, target.upstreamID, effectiveMaxTokens, attemptCacheKey, nativeHints, routedCacheSalt(attemptCacheKey))
			if buildErr == nil && modelCfg.EffectiveInlineRemoteImageURLs() {
				rebuilt, buildErr = applyCachedRoutedRemoteImages(rebuilt, remoteImageCache)
			}
			if buildErr == nil && !modelCfg.AllowRemoteImageURLs {
				buildErr = assertNoRawRemoteImageURLs(rebuilt)
			}
			if buildErr != nil {
				lastCloseReason = "request_build_failed"
				lastHTTPStatus = http.StatusServiceUnavailable
				lastErrType = "service_unavailable"
				lastErrCode = "routed_backend_unavailable"
				lastErrMsg = "Service temporarily unavailable. Please try again shortly."
				continue
			}
			// This target's own payload is one more copy of the body; a
			// target whose payload does not fit is not tried (and takes no
			// breaker strike).
			if !requestBodyReleaseFrom(r.Context()).chargeCopy(int64(len(rebuilt))) {
				lastCloseReason = "gateway_busy"
				lastHTTPStatus = http.StatusServiceUnavailable
				lastErrType = "server_error"
				lastErrCode = "gateway_busy"
				lastErrMsg = "The gateway is holding too many request bodies right now. Retry shortly."
				continue
			}
			attemptBody = rebuilt
		}

		attemptClient := httpClient
		if target.headerTimeout > 0 {
			attemptClient = s.routerBackend.clientForAttemptWithNonStreamHeader(target.headerTimeout, nonStreamHeaderTimeout, chat.Stream)
		}

		var sent routedSendState
		upReq, reqErr := newRoutedChatRequest(upCtx, target, attemptBody, chat.Stream, &sent)
		if reqErr != nil {
			lastCloseReason = "request_build_failed"
			lastHTTPStatus = http.StatusServiceUnavailable
			lastErrType = "service_unavailable"
			lastErrCode = "routed_backend_unavailable"
			lastErrMsg = "Service temporarily unavailable. Please try again shortly."
			continue
		}

		s.routerBackend.gzipRelayRequest(upReq, target, attemptBody)

		attemptStart := time.Now()
		releaseLeg := s.routerBackend.acquireLegInFlight(target.baseURL)
		attemptResp, doErr := attemptClient.Do(upReq)
		if doErr != nil {
			releaseLeg()
			reqSent := sent.wrote.Load()
			if r.Context().Err() != nil {
				if reqSent {
					closeHoldObserved(promptEst, 0, 0, "client_disconnect_after_dispatch")
				} else {
					closeHold(0, 0, 0, false, "client_disconnect_pre_response")
				}
				demand.markTerminalOutcome(0, 0, "client_disconnect", true)
				return true
			}
			hadAnyAttempt = true
			elapsed := time.Since(attemptStart)
			// A cut-off upload is checked first: a connection the network gave
			// up on (ETIMEDOUT) also reports a timeout. Response header
			// timeouts start only after the request was written.
			cutOff := upCtx.Err() == nil && sent.interrupted()
			if errors.Is(upCtx.Err(), context.DeadlineExceeded) || (isTimeoutError(doErr) && !cutOff) {
				// Never strike any upstream circuit breaker when the shared request deadline (upCtx)
				// has expired; only per-upstream header/dial/TLS timeouts while upCtx is still live strike.
				strike := upCtx.Err() == nil && (chat.Stream || !reqSent)
				if upCtx.Err() == nil {
					recordTargetOutcome(target, false, http.StatusGatewayTimeout, 0, elapsed, strike)
				}
				lastCloseReason = "upstream_header_timeout"
				lastHTTPStatus = http.StatusGatewayTimeout
				lastErrType = "api_error"
				lastErrCode = "routed_backend_unavailable"
				lastErrMsg = "Request timed out. Please try again."
				if upCtx.Err() != nil {
					break
				}
				continue
			}
			if upCtx.Err() != nil {
				lastCloseReason = "upstream_header_timeout"
				lastHTTPStatus = http.StatusGatewayTimeout
				lastErrType = "api_error"
				lastErrCode = "routed_backend_unavailable"
				lastErrMsg = "Request timed out. Please try again."
				break
			}
			if cutOff {
				recordTargetOutcome(target, false, http.StatusRequestTimeout, 0, elapsed, false)
				retryUploadOnce(i, target)
			} else {
				recordTargetOutcome(target, false, http.StatusBadGateway, 0, elapsed, true)
			}
			lastCloseReason = "upstream_transport_error"
			lastHTTPStatus = http.StatusBadGateway
			lastErrType = "api_error"
			lastErrCode = "routed_backend_unavailable"
			lastErrMsg = "Service temporarily unavailable. Please try again shortly."
			continue
		}

		if attemptResp.StatusCode == http.StatusOK {
			hdrDur := time.Since(attemptStart)
			if !chat.Stream {
				resp = attemptResp
				endpoint = target.baseURL
				servedUpstreamID = target.upstreamID
				attemptWallStart = attemptStart
				attemptHeaderDur = hdrDur
				hasAttemptHeaderDur = true
				defer releaseLeg()
				break
			}
			hadAnyAttempt = true
			ttftCutoff := s.routerBackend.effectiveTTFTCutoff(modelCfg, target, hasRemainingEquiv(i, target), promptBound)
			probe, probeErr := probeRoutedSSEPreTokenWithLogprobs(
				upCtx,
				attemptResp.Body,
				ttftCutoff,
				attemptStart,
				chat.Model,
				gatewayRespID,
				effectiveMaxTokens,
				maxStreamBytes,
				maxPreTokenChunks,
				maxPreTokenBytes,
				anthropicSingleChoice,
				keepThinkingFor(target.upstreamID),
				allowLogprobs,
			)
			if probeErr == nil {
				if !freeAccess && autoCtx == nil {
					s.routerBackend.recordTTFT(modelCfg, target.baseURL, promptBound, probe.ttft, s.now().UTC())
				}
				resp = attemptResp
				endpoint = target.baseURL
				servedUpstreamID = target.upstreamID
				preTokenRes = &probe
				attemptWallStart = attemptStart
				attemptHeaderDur = hdrDur
				hasAttemptHeaderDur = true
				defer releaseLeg()
				break
			}
			releaseLeg()
			_ = attemptResp.Body.Close()
			if r.Context().Err() != nil {
				probeComp := int64(0)
				if !admitResp.UnlimitedApplied {
					probeComp = probeObservedCompTokens(probe, effectiveMaxTokens)
				}
				closeHoldObserved(promptEst, 0, probeComp, "client_disconnect_after_dispatch")
				demand.markTerminalOutcome(0, 0, "client_disconnect", true)
				return true
			}
			if upCtx.Err() != nil && !probe.isTTFTTimeout {
				lastCloseReason = "upstream_header_timeout"
				lastHTTPStatus = http.StatusGatewayTimeout
				lastErrType = "api_error"
				lastErrCode = "routed_backend_unavailable"
				lastErrMsg = "Request timed out. Please try again."
				break
			}
			recordProbeFailure(target, probe, time.Since(attemptStart))
			continue
		}

		retryAfter := parseRetryAfterDuration(attemptResp.Header.Get("Retry-After"), s.now().UTC())
		var errBody []byte
		// Read 400/413/422 error bodies for context_length_exceeded, image_input_unsupported,
		// and typed auto_* errors; unlimited traffic also reads 503 for ceiling refusals.
		if (attemptResp.StatusCode == http.StatusServiceUnavailable && isUnlimitedTrafficClass(r.Context())) ||
			(autoCtx != nil && attemptResp.StatusCode == http.StatusServiceUnavailable) ||
			attemptResp.StatusCode == http.StatusBadRequest ||
			attemptResp.StatusCode == http.StatusRequestEntityTooLarge ||
			attemptResp.StatusCode == http.StatusUnprocessableEntity {
			errBody, _ = io.ReadAll(io.LimitReader(attemptResp.Body, 64<<10))
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(attemptResp.Body, 64<<10))
		}
		_ = attemptResp.Body.Close()
		releaseLeg()
		elapsed := time.Since(attemptStart)

		if freeAccess {
			// The free service refused: a request error stays the buyer's
			// error; anything else (busy, no free offer, over its limit,
			// stopped) is the 429 that names the paid model. No next leg.
			hadAnyAttempt = true
			switch attemptResp.StatusCode {
			case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
				lastCloseReason = "upstream_rejected"
				lastHTTPStatus, lastErrType, lastErrCode, lastErrMsg = scrubRoutedUpstreamErrorWithBody(attemptResp.StatusCode, errBody)
				nonFailoverClientRejected = lastHTTPStatus >= 400 && lastHTTPStatus < 500
			default:
				lastCloseReason = "free_access_unavailable"
				freeRetryAfter = freeAccessUpstreamRetryAfter(retryAfter)
			}
			break
		}

		if autoCtx != nil && len(errBody) > 0 &&
			(attemptResp.StatusCode == http.StatusUnprocessableEntity || attemptResp.StatusCode == http.StatusServiceUnavailable) {
			var env relayAutoErrorEnvelope
			if json.Unmarshal(errBody, &env) == nil && strings.HasPrefix(strings.TrimSpace(env.Error.Code), "auto_") {
				hadAnyAttempt = true
				st, et, code, msg, _ := mapRelayAutoError(attemptResp.StatusCode, env)
				if isUnlimitedTrafficClass(r.Context()) && st == http.StatusServiceUnavailable && code == "auto_no_available_offers" {
					lastCloseReason = "unlimited_capacity_unavailable"
					lastHTTPStatus = http.StatusServiceUnavailable
					lastErrType = "server_error"
					lastErrCode = "unlimited_capacity_unavailable"
					lastErrMsg = "Service temporarily unavailable. Please try again shortly."
				} else {
					lastCloseReason = code
					lastHTTPStatus = st
					lastErrType = et
					lastErrCode = code
					lastErrMsg = msg
					nonFailoverClientRejected = st >= 400 && st < 500
				}
				break
			}
		}

		if attemptResp.StatusCode == http.StatusServiceUnavailable &&
			isUnlimitedTrafficClass(r.Context()) &&
			len(errBody) > 0 &&
			openAIErrorCode(errBody) == "unlimited_capacity_unavailable" {
			// Relay refused under the Unlimited cost ceiling: surface 503 directly
			// without failing over or penalizing the circuit breaker for standard traffic.
			hadAnyAttempt = true
			lastCloseReason = "unlimited_capacity_unavailable"
			lastHTTPStatus = http.StatusServiceUnavailable
			lastErrType = "server_error"
			lastErrCode = "unlimited_capacity_unavailable"
			lastErrMsg = "Service temporarily unavailable. Please try again shortly."
			break
		}

		if isRoutedFailoverStatus(attemptResp.StatusCode, multiUpstream) {
			hadAnyAttempt = true
			recordTargetOutcome(target, false, attemptResp.StatusCode, retryAfter, elapsed, true)
			lastCloseReason = "upstream_error"
			lastHTTPStatus = http.StatusBadGateway
			lastErrType = "api_error"
			lastErrCode = "routed_backend_unavailable"
			lastErrMsg = "Service temporarily unavailable. Please try again shortly."
			if attemptResp.StatusCode == http.StatusRequestTimeout {
				retryUploadOnce(i, target)
			}
			continue
		}

		hadAnyAttempt = true
		lastCloseReason = "upstream_rejected"
		lastHTTPStatus, lastErrType, lastErrCode, lastErrMsg = scrubRoutedUpstreamErrorWithBody(attemptResp.StatusCode, errBody)
		nonFailoverClientRejected = lastHTTPStatus >= 400 && lastHTTPStatus < 500
		break
	}

	// Release per-request remote image cache before streaming/closing completes.
	remoteImageCache = nil
	if resp == nil {
		if !hadAnyAttempt && isUnlimitedTrafficClass(r.Context()) {
			lastCloseReason = "unlimited_capacity_unavailable"
			lastHTTPStatus = http.StatusServiceUnavailable
			lastErrType = "server_error"
			lastErrCode = "unlimited_capacity_unavailable"
			lastErrMsg = "Service temporarily unavailable. Please try again shortly."
		} else if !hadAnyAttempt && skippedCooled {
			lastHTTPStatus = http.StatusTooManyRequests
			lastErrType = "rate_limit_error"
			lastErrCode = "routed_backend_busy"
			lastErrMsg = "Service is temporarily busy. Please try again shortly."
			if earlySSE == nil || !earlySSE.isCommitted() {
				if retryAfterSec := s.routerBackend.earliestRateLimitRetryAfterSeconds(modelCfg, s.now().UTC()); retryAfterSec > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
				}
			}
		}
		closeHold(0, 0, 0, false, lastCloseReason)
		if freeAccess && lastCloseReason != "upstream_rejected" {
			demand.markGatewayFailure(http.StatusTooManyRequests, errCodeFreeModelUnavailable)
			stripFlopHeaders(w.Header())
			s.writeFreeAccessRefusal(w, http.StatusTooManyRequests, errCodeFreeModelUnavailable, max(freeRetryAfter, freeAccessRetryAfterUnavailable), modelCfg.FreeAccessPaidModelID)
			return true
		}
		if r.Context().Err() != nil {
			if earlySSE != nil && earlySSE.isCommitted() {
				earlySSE.markDisconnected()
			}
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return true
		}
		if allowWSFailover && !allowLogprobs && confirmedZeroClose && !admitResp.UnlimitedApplied && !admitResp.PassApplied && !nonFailoverClientRejected && (earlySSE == nil || !earlySSE.isCommitted()) {
			return false
		}
		demand.markGatewayFailure(lastHTTPStatus, lastErrCode)
		if earlySSE == nil || !earlySSE.isCommitted() {
			stripFlopHeaders(w.Header())
		}
		writeRoutedError(lastHTTPStatus, lastErrType, lastErrCode, lastErrMsg)
		return true
	}
	defer func() {
		if chat.Stream {
			drainRoutedStream(resp.Body, upCancel)
		}
		_ = resp.Body.Close()
	}()

	flopProof := strings.TrimSpace(resp.Header.Get(flopProofHeader))
	if servedSeller != nil {
		flopProof = "" // FLOP proofs come only from Malibu upstreams
	}

	if !chat.Stream {
		respBytes, err := io.ReadAll(io.LimitReader(resp.Body, routedMaxResponseBytes+1))
		if err != nil || int64(len(respBytes)) > routedMaxResponseBytes {
			if r.Context().Err() != nil {
				closeHoldObserved(promptEst, 0, 0, "client_disconnect_without_usage")
				demand.markTerminalOutcome(0, 0, "client_disconnect", true)
				return true
			}
			recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
			if err == nil && int64(len(respBytes)) > routedMaxResponseBytes {
				// Intentionally billable (anti-abuse): upstream already generated >8 MiB of
				// billed output tokens triggered by the buyer's prompt/max_tokens; exempting
				// it would allow unbounded free upstream-burn retries.
				var respMilli int64
				if int64(math.Ceil(float64(len(respBytes))/3.0)) < effectiveMaxTokens {
					var ok bool
					respMilli, ok = promptTokenClassJSONMilli(respBytes, promptTokenUseBoundCloseWeights)
					if !ok {
						respMilli = promptTokenClassTextMilli(string(respBytes), promptTokenUseBoundCloseWeights)
					}
				}
				estComp := routedEstimatedCompTokens(int64(len(respBytes)), respMilli, effectiveMaxTokens)
				closeHoldObserved(promptEst, 0, estComp, "response_byte_cap_exceeded")
			} else {
				closeHold(0, 0, 0, true, "upstream_read_failed")
			}
			demand.markGatewayFailure(http.StatusBadGateway, "routed_backend_unavailable")
			stripFlopHeaders(w.Header())
			writeError(w, http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service returned an invalid response. Please try again.")
			return true
		}
		cleanBytes, pTok, cachedTok, writeTok, visualTok, cTok, hasUsage, hasContent, err := normalizeRoutedCompletionJSONFullWithLogprobs(respBytes, chat.Model, gatewayRespID, keepThinkingFor(servedUpstreamID), allowLogprobs, emulatedCustomTools)
		observedCacheWriteTok = writeTok
		if err == nil {
			if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
				adapter.structuredThinkingAllowed = keepThinkingFor(servedUpstreamID)
			}
		}
		if err != nil {
			recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
			if errors.Is(err, errRoutedUpstreamErrorPayload) {
				closeHold(0, 0, 0, false, "upstream_error_payload")
			} else {
				closeHold(0, 0, 0, true, "upstream_parse_failed")
			}
			demand.markGatewayFailure(http.StatusBadGateway, "routed_backend_unavailable")
			stripFlopHeaders(w.Header())
			writeError(w, http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service returned an invalid response. Please try again.")
			return true
		}
		if adapter := responsesAdapterFromContext(r.Context()); adapter != nil && !adapter.stream {
			if err := adapter.prepareNonStreamingResponse(cleanBytes); err != nil {
				recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
				closeHold(0, 0, 0, true, "upstream_parse_failed")
				demand.markGatewayFailure(http.StatusBadGateway, "routed_backend_unavailable")
				stripFlopHeaders(w.Header())
				writeError(w, http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service returned an invalid response. Please try again.")
				return true
			}
		}
		if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil && !adapter.stream {
			if err := adapter.prepareNonStreamingResponse(cleanBytes); err != nil {
				recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
				closeHold(0, 0, 0, true, "upstream_parse_failed")
				demand.markGatewayFailure(http.StatusBadGateway, "routed_backend_unavailable")
				stripFlopHeaders(w.Header())
				writeError(w, http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service returned an invalid response. Please try again.")
				return true
			}
		}
		elapsed := time.Since(attemptWallStart)
		tps := 0.0
		if cTok > 0 && elapsed > 0 {
			tps = float64(cTok) / elapsed.Seconds()
		}
		if servedSeller != nil {
			recordTargetOutcome(routedUpstreamTarget{}, true, http.StatusOK, 0, elapsed, false)
		} else if !freeAccess && autoCtx == nil {
			s.routerBackend.recordSuccess(endpoint)
			s.routerBackend.recordAdaptiveOutcomeWithTPS(modelCfg, endpoint, true, 0, float64(elapsed)/float64(time.Millisecond), tps, s.now().UTC())
			s.routerBackend.storePrefixAffinity(prefixKey, endpoint, s.now().UTC())
		}
		if hasUsage && !(pTok == 0 && cTok == 0 && hasContent) {
			if pTok > promptBound {
				slog.Warn("routed upstream prompt tokens exceeded reserved bound",
					"account_id", subject.AccountID, "request_id", reqID, "model", modelCfg.ID,
					"prompt_tokens", pTok, "prompt_bound", promptBound)
			}
			if cTok > effectiveMaxTokens {
				cTok = effectiveMaxTokens
			}
			closeHoldWithVisual(pTok, cachedTok, cTok, visualTok, false, "completed")
			s.enqueueFlopProof(reqID, admitResp.HoldID, flopProof, modelCfg.ID)
			// Non-streaming routed responses do not separate prefill (TTFT) from
			// decode duration; record cached prompt tokens and uptime only.
			demand.setRoutedStats(0, 0, cachedTok, true)
			demand.markTerminalOutcome(pTok, cTok, "ok", true)
		} else {
			outBytes, outMilli := routedTextMetrics(cleanBytes)
			estComp := routedEstimatedCompTokens(outBytes, outMilli, effectiveMaxTokens)
			if hasContent && estComp == 0 && effectiveMaxTokens > 0 {
				estComp = 1
			}
			closeHoldObservedWithVisual(promptEst, 0, estComp, visualTok, "completed_without_usage")
			demand.setRoutedStats(0, 0, 0, false)
			demand.markTerminalOutcome(promptEst, estComp, "ok", true)
		}
		stripFlopHeaders(w.Header())
		if lastCloseResp.VideoPricingMode != "" {
			writeVideoInputUsageHeaders(w.Header(), lastCloseResp.VideoPricingMode, lastCloseResp.VideoBilledUnits, lastCloseResp.VideoCredits)
		} else if admitResp.VideoPricingMode != "" {
			w.Header().Set(videoPricingModeHeader, admitResp.VideoPricingMode)
		}
		s.stampRoutedMalibuTEEHeader(w.Header(), modelCfg, endpoint, servedSeller != nil)
		stampAutoRoutingResponseHeaders(w.Header(), resp.Header, autoCtx)
		if rlLimit > 0 {
			setConcurrencyRateLimitHeaders(w, rlLimit, rlRemaining, 0, s.now())
		}
		if shouldEmitServerTiming(r) {
			setRoutedServerTiming(w.Header(), resp.Header, admitWallMS, attemptHeaderDur.Milliseconds(), elapsed.Milliseconds(), time.Since(reqWallStart).Milliseconds(), hasAttemptHeaderDur)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cleanBytes)
		return true
	}

	// Streaming SSE response: first meaningful token already arrived in preTokenRes,
	// so commit HTTP 200 and replay buffered metadata + first token chunk now.
	firstTokenWall := time.Now()
	if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
		if preTokenRes.sawUsage && preTokenRes.promptTok > 0 {
			cached := preTokenRes.cachedPromptTok
			if cached < 0 || cached > preTokenRes.promptTok {
				cached = 0
			}
			created := preTokenRes.cacheCreationTok
			if created < 0 || created > preTokenRes.promptTok-cached {
				created = 0
			}
			adapter.setStartUsage(anthropicUsage{
				InputTokens:              preTokenRes.promptTok - cached - created,
				CacheCreationInputTokens: created,
				CacheReadInputTokens:     cached,
			})
		} else {
			adapter.setPromptEstimate(promptBound)
		}
	}
	if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
		adapter.structuredThinkingAllowed = keepThinkingFor(servedUpstreamID)
	}
	if servedSeller == nil && !freeAccess && autoCtx == nil {
		s.routerBackend.storePrefixAffinity(prefixKey, endpoint, s.now().UTC())
	}
	if earlySSE != nil && earlySSE.isCommitted() {
		earlySSE.stop()
		if earlySSE.adapter != nil {
			// Adapter deferred message_start / response.created while raw
			// `: keepalive\n\n` comments held the stream open.
			w.WriteHeader(http.StatusOK)
		}
	} else {
		stripFlopHeaders(w.Header())
		if admitResp.VideoPricingMode != "" {
			w.Header().Set(videoPricingModeHeader, admitResp.VideoPricingMode)
		}
		s.stampRoutedMalibuTEEHeader(w.Header(), modelCfg, endpoint, servedSeller != nil)
		stampAutoRoutingResponseHeaders(w.Header(), resp.Header, autoCtx)
		if rlLimit > 0 {
			setConcurrencyRateLimitHeaders(w, rlLimit, rlRemaining, 0, s.now())
		}
		if shouldEmitServerTiming(r) {
			setRoutedServerTiming(w.Header(), resp.Header, admitWallMS, attemptHeaderDur.Milliseconds(), preTokenRes.ttft.Milliseconds(), time.Since(reqWallStart).Milliseconds(), hasAttemptHeaderDur)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
	}
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	// The answer is committed (a 200 is written, so a model fallback writer
	// is committed too) and the attempts are over: no retry, hedge, seller,
	// failover or spillover can send the body again (after the loop above
	// this function only returns true). Give the request body back now
	// rather than when the stream ends (body_budget.go, requestBodyRelease).
	if admitResp.PassApplied && s.cfg.RouterBackend.PassAbuseScoring.Enabled {
		chat.keepToolLoopShape()
	}
	chat.forgetPrompt()
	rawBody, upstreamBody, nativeHints = nil, nil, nil
	if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
		adapter.nativeHints.Store(nil)
	}
	releaseRequestBody(r.Context())

	// Emit SSE keepalives (Anthropic `event: ping` on /v1/messages, `: keepalive`
	// on Chat/Responses) during long thinking or tool-generation pauses (#155).
	keepalive := &wholesaleStreamWriter{w: w, flusher: flusher}
	var deliveredOutputBytes int64
	var deliveredTokenMilli int64
	var deliveredPrepaidTokenMilli int64
	deliveredText := &routedDeliveredText{}
	streamWriter := http.ResponseWriter(routedTextCounter{
		wholesaleStreamWriter: keepalive,
		bytes:                 &deliveredOutputBytes,
		tokenMilli:            &deliveredTokenMilli,
		prepaidTokenMilli:     &deliveredPrepaidTokenMilli,
		sv:                    servedSeller,
		delivered:             deliveredText,
	})
	disconnectCompEst := func() int64 {
		milli := deliveredTokenMilli
		if !admitResp.UnlimitedApplied && deliveredPrepaidTokenMilli > milli {
			milli = deliveredPrepaidTokenMilli
		}
		return routedEstimatedCompTokens(deliveredOutputBytes, milli, effectiveMaxTokens)
	}
	stopKeepalives := startWholesaleKeepalives(r.Context().Done(), keepalive, false)
	defer stopKeepalives()

	noDeliveredContent := func(relayedContent bool) bool {
		if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
			return !relayedContent || !adapter.hasEmittedContentBlock()
		}
		return !relayedContent
	}

	runStreamRelay := func() (pTok, cachedTok, visualTok, cTok int64, sawUsage, relayedContent, cleanEOF bool, err error) {
		pTok = preTokenRes.promptTok
		cachedTok = preTokenRes.cachedPromptTok
		observedCacheWriteTok = preTokenRes.cacheCreationTok
		visualTok = preTokenRes.visualTok
		cTok = preTokenRes.compTok
		sawUsage = preTokenRes.sawUsage
		relayedContent = preTokenRes.hasContent
		streamFilter := newRoutedCustomToolStreamFilter(emulatedCustomTools, maxStreamBytes)
		emitFilteredChunk := func(rawChunk []byte) error {
			if streamFilter == nil {
				return emitNormalizedRoutedSSEChunk(r.Context(), streamWriter, keepalive, rawChunk)
			}
			outChunks, fErr := streamFilter.ProcessChunk(rawChunk)
			if fErr != nil {
				return fErr
			}
			for _, c := range outChunks {
				if wErr := emitNormalizedRoutedSSEChunk(r.Context(), streamWriter, keepalive, c); wErr != nil {
					return wErr
				}
			}
			return nil
		}
		flushFilter := func() error {
			if streamFilter == nil {
				return nil
			}
			outChunks, fErr := streamFilter.Flush()
			if fErr != nil {
				return fErr
			}
			for _, c := range outChunks {
				if wErr := emitNormalizedRoutedSSEChunk(r.Context(), streamWriter, keepalive, c); wErr != nil {
					return wErr
				}
			}
			return nil
		}
		for _, chunk := range preTokenRes.bufferedChunks {
			if wErr := emitFilteredChunk(chunk); wErr != nil {
				return pTok, cachedTok, visualTok, cTok, sawUsage, relayedContent, false, wErr
			}
		}
		if len(preTokenRes.firstChunk) > 0 {
			if wErr := emitFilteredChunk(preTokenRes.firstChunk); wErr != nil {
				return pTok, cachedTok, visualTok, cTok, sawUsage, relayedContent, false, wErr
			}
		}
		if preTokenRes.overOutputCap {
			if wErr := flushFilter(); wErr != nil {
				return pTok, cachedTok, visualTok, cTok, sawUsage, relayedContent, false, wErr
			}
			return pTok, cachedTok, visualTok, cTok, sawUsage, relayedContent, true, nil
		}
		return relayRoutedSSEScannerWithCacheWriteAndLogprobs(
			r.Context(), streamWriter, keepalive, preTokenRes.scanner, preTokenRes.lr,
			chat.Model, gatewayRespID, effectiveMaxTokens,
			pTok, cachedTok, visualTok, cTok, sawUsage, relayedContent,
			keepThinkingFor(servedUpstreamID),
			allowLogprobs,
			preTokenRes.sawReasoningDelta, preTokenRes.sawVisibleDelta, preTokenRes.sawFinishReason,
			streamFilter, &observedCacheWriteTok,
		)
	}
	pTok, cachedTok, visualTok, cTok, sawUsage, relayedContent, cleanEOF, sseErr := runStreamRelay()
	stopKeepalives()
	keepalive.hold()
	defer keepalive.release()
	emptyZeroTokens := !sawUsage && noDeliveredContent(relayedContent) && pTok == 0 && cTok == 0
	// Completion count for a with-usage close of a stream that did not
	// complete (routedDeliveredText.earlyEndCompTokens). A stream that
	// completes closes with its reported usage.
	earlyEndCompTokens := func() int64 {
		return deliveredText.earlyEndCompTokens(cTok, effectiveMaxTokens)
	}
	if sseErr != nil {
		adapterFailed := false
		adapterOutcome := "invalid_provider_response"
		if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
			if adapter.hasStreamInvalid() || (adapter.streamOutcome != "" && adapter.streamOutcome != "ok") {
				adapterFailed = true
				if adapter.streamOutcome != "" && adapter.streamOutcome != "ok" {
					adapterOutcome = adapter.streamOutcome
				}
			}
		}
		if adapter := responsesAdapterFromContext(r.Context()); adapter != nil {
			if adapter.streamOutcome != "" && adapter.streamOutcome != "ok" {
				adapterFailed = true
				adapterOutcome = adapter.streamOutcome
			}
		}
		if adapterFailed {
			recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
			if sawUsage {
				billedComp := earlyEndCompTokens()
				closeHold(pTok, cachedTok, billedComp, false, adapterOutcome)
				demand.markRoutedStreamError(pTok, billedComp, adapterOutcome)
			} else if emptyZeroTokens {
				closeHold(0, 0, 0, false, adapterOutcome)
				demand.markRoutedStreamError(0, 0, adapterOutcome)
			} else if adapterOutcome == "stream_output_exceeded" {
				estComp := routedEstimatedCompTokens(deliveredOutputBytes, deliveredTokenMilli, effectiveMaxTokens)
				if !noDeliveredContent(relayedContent) && estComp == 0 && effectiveMaxTokens > 0 {
					estComp = 1
				}
				closeHoldObserved(promptEst, 0, estComp, adapterOutcome)
				demand.markRoutedStreamError(promptEst, estComp, adapterOutcome)
			} else {
				closeHold(0, 0, 0, true, routedUpstreamFaultOutcome(adapterOutcome))
				demand.markRoutedStreamError(pTok, cTok, adapterOutcome)
			}
			if flusher != nil {
				flusher.Flush()
			}
			return true
		}
		if r.Context().Err() != nil || errors.Is(sseErr, errRoutedDownstreamWrite) {
			if sawUsage {
				billedComp := earlyEndCompTokens()
				closeHold(pTok, cachedTok, billedComp, false, "client_disconnect_with_usage")
				demand.markTerminalOutcome(pTok, billedComp, "client_disconnect", true)
			} else {
				estComp := disconnectCompEst()
				closeHoldObserved(promptEst, 0, estComp, "client_disconnect_without_usage")
				demand.markTerminalOutcome(promptEst, estComp, "client_disconnect", true)
			}
			return true
		}
		if errors.Is(sseErr, errRoutedStreamAdapterInvalid) {
			recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
			billedComp := cTok
			if sawUsage {
				billedComp = earlyEndCompTokens()
				closeHold(pTok, cachedTok, billedComp, false, "invalid_provider_response")
			} else if emptyZeroTokens {
				closeHold(0, 0, 0, false, "invalid_provider_response")
			} else {
				closeHold(0, 0, 0, true, "invalid_provider_response")
			}
			demand.markRoutedStreamError(pTok, billedComp, "invalid_provider_response")
			if flusher != nil {
				flusher.Flush()
			}
			return true
		}
		if !errors.Is(sseErr, errRoutedStreamByteCap) {
			recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
		}
		billedComp := cTok
		if sawUsage {
			billedComp = earlyEndCompTokens()
			closeHold(pTok, cachedTok, billedComp, false, "stream_error_with_usage")
		} else if errors.Is(sseErr, errRoutedUpstreamErrorPayload) && !relayedContent {
			closeHold(0, 0, 0, false, "upstream_sse_error")
		} else if emptyZeroTokens {
			closeHold(0, 0, 0, false, "empty_stream_abort")
		} else if errors.Is(sseErr, errRoutedStreamByteCap) {
			estComp := routedEstimatedCompTokens(deliveredOutputBytes, deliveredTokenMilli, effectiveMaxTokens)
			closeHoldObserved(promptEst, 0, estComp, "stream_byte_cap_exceeded")
		} else {
			closeHold(0, 0, 0, true, "stream_incomplete")
		}
		demand.markRoutedStreamError(pTok, billedComp, "routed_backend_unavailable")
		writeSSEError(w, "Stream interrupted. Please try again.", "api_error", "routed_backend_unavailable")
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	if !cleanEOF {
		if r.Context().Err() != nil {
			if sawUsage {
				billedComp := earlyEndCompTokens()
				closeHold(pTok, cachedTok, billedComp, false, "client_disconnect_with_usage")
				demand.markTerminalOutcome(pTok, billedComp, "client_disconnect", true)
			} else {
				estComp := disconnectCompEst()
				closeHoldObserved(promptEst, 0, estComp, "client_disconnect_without_usage")
				demand.markTerminalOutcome(promptEst, estComp, "client_disconnect", true)
			}
			return true
		}
		recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
		billedComp := cTok
		if sawUsage {
			billedComp = earlyEndCompTokens()
			closeHold(pTok, cachedTok, billedComp, false, "stream_truncated_with_usage")
		} else if emptyZeroTokens {
			closeHold(0, 0, 0, false, "empty_stream_truncated")
		} else {
			closeHold(0, 0, 0, true, "stream_truncated")
		}
		demand.markRoutedStreamError(pTok, billedComp, "routed_backend_unavailable")
		writeSSEError(w, "Stream interrupted. Please try again.", "api_error", "routed_backend_unavailable")
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	if !sawUsage && !emptyZeroTokens {
		if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
			adapter.setFallbackStreamUsage(promptBound, effectiveMaxTokens)
		}
		if adapter := responsesAdapterFromContext(r.Context()); adapter != nil {
			adapter.setFallbackStreamUsage(promptBound, effectiveMaxTokens)
		}
	}
	_, doneErr := io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	// Re-evaluate after [DONE] in case the adapter emitted no content blocks.
	emptyZeroTokens = !sawUsage && noDeliveredContent(relayedContent) && pTok == 0 && cTok == 0
	upstreamFailed := false
	clientWriteFailed := doneErr != nil
	streamOutcome := "invalid_provider_response"
	if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
		if adapter.hasStreamInvalid() || (adapter.streamOutcome != "" && adapter.streamOutcome != "ok") {
			upstreamFailed = true
			if adapter.streamOutcome != "" && adapter.streamOutcome != "ok" {
				streamOutcome = adapter.streamOutcome
			}
		} else if adapter.writeErr != nil {
			clientWriteFailed = true
		}
	}
	if adapter := responsesAdapterFromContext(r.Context()); adapter != nil {
		if adapter.streamOutcome != "" && adapter.streamOutcome != "ok" {
			upstreamFailed = true
			streamOutcome = adapter.streamOutcome
		} else if adapter.writeErr != nil {
			clientWriteFailed = true
		}
	}
	if upstreamFailed {
		recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
		if sawUsage {
			billedComp := earlyEndCompTokens()
			closeHold(pTok, cachedTok, billedComp, false, streamOutcome)
			demand.markRoutedStreamError(pTok, billedComp, streamOutcome)
		} else if emptyZeroTokens {
			closeHold(0, 0, 0, false, streamOutcome)
			demand.markRoutedStreamError(0, 0, streamOutcome)
		} else if streamOutcome == "stream_output_exceeded" {
			estComp := routedEstimatedCompTokens(deliveredOutputBytes, deliveredTokenMilli, effectiveMaxTokens)
			if !noDeliveredContent(relayedContent) && estComp == 0 && effectiveMaxTokens > 0 {
				estComp = 1
			}
			closeHoldObserved(promptEst, 0, estComp, streamOutcome)
			demand.markRoutedStreamError(promptEst, estComp, streamOutcome)
		} else {
			closeHold(0, 0, 0, true, routedUpstreamFaultOutcome(streamOutcome))
			demand.markRoutedStreamError(0, 0, streamOutcome)
		}
		return true
	}
	if clientWriteFailed {
		if sawUsage {
			closeHold(pTok, cachedTok, cTok, false, "client_disconnect_with_usage")
			demand.markTerminalOutcome(pTok, cTok, "client_disconnect", true)
		} else if emptyZeroTokens {
			closeHold(0, 0, 0, false, "client_disconnect_without_usage")
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
		} else {
			estComp := disconnectCompEst()
			closeHoldObserved(promptEst, 0, estComp, "client_disconnect_without_usage")
			demand.markTerminalOutcome(promptEst, estComp, "client_disconnect", true)
		}
		return true
	}
	if emptyZeroTokens {
		// Upstream terminated cleanly with zero tokens and zero delivered content
		// blocks before first content delivery: refund hold cleanly (#155).
		recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, false, http.StatusBadGateway, 0, time.Since(attemptWallStart), true)
		closeHold(0, 0, 0, false, "empty_stream_no_content")
		demand.markRoutedStreamError(0, 0, "empty_stream_no_content")
		return true
	}
	recordTargetOutcome(routedUpstreamTarget{baseURL: endpoint}, true, http.StatusOK, 0, preTokenRes.ttft, false)
	decodeDur := time.Since(firstTokenWall)
	if sawUsage {
		if pTok > promptBound {
			slog.Warn("routed upstream prompt tokens exceeded reserved bound",
				"account_id", subject.AccountID, "request_id", reqID, "model", modelCfg.ID,
				"prompt_tokens", pTok, "prompt_bound", promptBound)
		}
		closeHoldWithVisual(pTok, cachedTok, cTok, visualTok, false, "completed")
		s.enqueueFlopProof(reqID, admitResp.HoldID, flopProof, modelCfg.ID)
		demand.setRoutedStats(preTokenRes.ttft, decodeDur, cachedTok, true)
		demand.markTerminalOutcome(pTok, cTok, "ok", true)
	} else {
		estComp := routedEstimatedCompTokens(deliveredOutputBytes, deliveredTokenMilli, effectiveMaxTokens)
		if !noDeliveredContent(relayedContent) && estComp == 0 && effectiveMaxTokens > 0 {
			estComp = 1
		}
		closeHoldObservedWithVisual(promptEst, 0, estComp, visualTok, "completed_without_usage")
		demand.setRoutedStats(preTokenRes.ttft, 0, 0, false)
		demand.markTerminalOutcome(promptEst, estComp, "ok", true)
	}
	return true
}

var routedContextCapacityPrefix = regexp.MustCompile(`^This model's maximum context length is ([1-9][0-9]{0,18}) tokens\.`)

func scrubRoutedUpstreamError(statusCode int) (int, string, string, string) {
	return scrubRoutedUpstreamErrorWithBody(statusCode, nil)
}

func scrubRoutedUpstreamErrorWithBody(statusCode int, body []byte) (int, string, string, string) {
	if (statusCode == http.StatusBadRequest || statusCode == http.StatusRequestEntityTooLarge || statusCode == http.StatusUnprocessableEntity) && len(body) > 0 {
		var envelope struct {
			Error map[string]json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &envelope) == nil {
			var code string
			if json.Unmarshal(envelope.Error["code"], &code) == nil {
				code = strings.TrimSpace(code)
				if (statusCode == http.StatusBadRequest || statusCode == http.StatusRequestEntityTooLarge) &&
					(code == "context_length_exceeded" || code == "context_exceeds_capacity") {
					msg := "Request exceeds the model's maximum context length."
					var raw string
					if json.Unmarshal(envelope.Error["message"], &raw) == nil {
						if match := routedContextCapacityPrefix.FindStringSubmatch(raw); match != nil {
							if n, err := strconv.ParseInt(match[1], 10, 64); err == nil && n > 0 {
								msg = fmt.Sprintf("This model's maximum context length is %d tokens.", n)
							}
						}
					}
					return http.StatusBadRequest, "invalid_request_error", "context_length_exceeded", msg
				}
				if (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) &&
					(code == "image_input_unsupported" || code == "unsupported_media") {
					return http.StatusBadRequest, "invalid_request_error", "unsupported_media", unsupportedImageInputMessage
				}
			}
		}
	}
	if statusCode == http.StatusNotFound {
		return http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly."
	}
	if statusCode == http.StatusRequestTimeout {
		// The gateway's upload to the backend timed out, not the buyer's: the
		// buyer's own slow upload is refused in request_body.go.
		return http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly."
	}
	if statusCode >= 400 && statusCode < 500 {
		switch statusCode {
		case http.StatusBadRequest:
			return statusCode, "invalid_request_error", "routed_backend_error", "Invalid request. Please check your parameters and try again."
		case http.StatusRequestEntityTooLarge:
			return statusCode, "invalid_request_error", "routed_backend_error", "Request payload exceeds limit"
		case http.StatusUnsupportedMediaType:
			return statusCode, "invalid_request_error", "routed_backend_error", "Unsupported media type"
		case http.StatusUnprocessableEntity:
			return statusCode, "invalid_request_error", "routed_backend_error", "Invalid request. Please check your parameters and try again."
		default:
			return statusCode, "invalid_request_error", "routed_backend_error", "Invalid request. Please check your parameters and try again."
		}
	}
	return http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly."
}

func hasNonNullJSON(src map[string]json.RawMessage, key string) bool {
	val, ok := src[key]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(val)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func normalizeRoutedCompletionJSON(raw []byte, canonicalModel, gatewayRespID string) ([]byte, int64, int64, int64, bool, bool, error) {
	encoded, pTok, cachedTok, _, cTok, hasUsage, hasContent, err := normalizeRoutedCompletionJSONDetailed(raw, canonicalModel, gatewayRespID, false)
	return encoded, pTok, cachedTok, cTok, hasUsage, hasContent, err
}

func normalizeRoutedCompletionJSONDetailed(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking bool) ([]byte, int64, int64, int64, int64, bool, bool, error) {
	return normalizeRoutedCompletionJSONDetailedWithLogprobs(raw, canonicalModel, gatewayRespID, keepStructuredThinking, false)
}

func normalizeRoutedCompletionJSONDetailedWithLogprobs(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking, allowLogprobs bool) ([]byte, int64, int64, int64, int64, bool, bool, error) {
	encoded, pTok, cachedTok, _, visualTok, cTok, hasUsage, hasContent, err := normalizeRoutedCompletionJSONFullWithLogprobs(raw, canonicalModel, gatewayRespID, keepStructuredThinking, allowLogprobs, nil)
	return encoded, pTok, cachedTok, visualTok, cTok, hasUsage, hasContent, err
}

func normalizeRoutedCompletionJSONWithCustomTools(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking bool, emulatedCustomTools map[string]bool) ([]byte, int64, int64, int64, int64, bool, bool, error) {
	encoded, pTok, cachedTok, _, visualTok, cTok, hasUsage, hasContent, err := normalizeRoutedCompletionJSONFullWithLogprobs(raw, canonicalModel, gatewayRespID, keepStructuredThinking, false, emulatedCustomTools)
	return encoded, pTok, cachedTok, visualTok, cTok, hasUsage, hasContent, err
}

func normalizeRoutedCompletionJSONFull(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking bool, emulatedCustomTools map[string]bool) ([]byte, int64, int64, int64, int64, int64, bool, bool, error) {
	return normalizeRoutedCompletionJSONFullWithLogprobs(raw, canonicalModel, gatewayRespID, keepStructuredThinking, false, emulatedCustomTools)
}

func normalizeRoutedCompletionJSONFullWithLogprobs(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking, allowLogprobs bool, emulatedCustomTools map[string]bool) ([]byte, int64, int64, int64, int64, int64, bool, bool, error) {
	var src map[string]json.RawMessage
	if err := json.Unmarshal(raw, &src); err != nil {
		return nil, 0, 0, 0, 0, 0, false, false, err
	}
	if hasNonNullJSON(src, "error") {
		return nil, 0, 0, 0, 0, 0, false, false, errRoutedUpstreamErrorPayload
	}
	choices, hasContent, _, _, err := rebuildAllowlistedChoicesWithMeta(src["choices"], false, keepStructuredThinking, allowLogprobs)
	if err != nil {
		return nil, 0, 0, 0, 0, 0, false, false, err
	}
	rewriteEmulatedCustomToolCallsInChoices(choices, emulatedCustomTools)
	out := map[string]any{
		"id":      gatewayRespID,
		"object":  "chat.completion",
		"model":   canonicalModel,
		"choices": choices,
	}
	copyNumberJSON(src, out, "created")
	var pTok, cachedTok, writeTok, visualTok, cTok int64
	var hasUsage bool
	if hasNonNullJSON(src, "usage") {
		cleanUsage, p, cached, visual, c, ok := scrubRoutedUsageDetailed(src["usage"])
		if ok {
			if c > 0 {
				if _, hasCompDetails := cleanUsage["completion_tokens_details"]; !hasCompDetails {
					hasReasoning, hasVisible := choicesReasoningVisibility(choices, "message")
					if hasReasoning && !hasVisible {
						cleanUsage["completion_tokens_details"] = map[string]any{
							"reasoning_tokens": c,
						}
					}
				}
			}
			out["usage"] = cleanUsage
			pTok, cachedTok, visualTok, cTok, hasUsage = p, cached, visual, c, true
			writeTok = scrubbedUsageCacheWriteTokens(cleanUsage)
		}
	}
	encoded, err := json.Marshal(out)
	return encoded, pTok, cachedTok, writeTok, visualTok, cTok, hasUsage, hasContent, err
}

// scrubbedUsageCacheWriteTokens reads the cache-write count
// scrubRoutedUsageDetailed put in prompt_tokens_details (0 when absent).
func scrubbedUsageCacheWriteTokens(cleanUsage map[string]any) int64 {
	if pd, ok := cleanUsage["prompt_tokens_details"].(map[string]any); ok {
		if cw, ok := pd["cache_write_tokens"].(int64); ok && cw > 0 {
			return cw
		}
	}
	return 0
}

func emitNormalizedRoutedSSEChunk(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, cleanChunk []byte) error {
	if wrap, ok := w.(*wholesaleStreamWriter); ok {
		wrap.hold()
		defer wrap.release()
	}
	if _, wErr := fmt.Fprintf(w, "data: %s\n\n", cleanChunk); wErr != nil {
		return fmt.Errorf("%w: %v", errRoutedDownstreamWrite, wErr)
	}
	if flusher != nil {
		flusher.Flush()
	}
	if adapter := anthropicMessagesAdapterFromContext(ctx); adapter != nil && adapter.hasStreamInvalid() {
		return errRoutedStreamAdapterInvalid
	}
	return nil
}

func relayRoutedSSEScanner(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	scanner *streamLineReader,
	lr *io.LimitedReader,
	canonicalModel, gatewayRespID string,
	maxOutputTokens int64,
	promptTok, cachedPromptTok, visualTok, compTok int64,
	sawUsage, relayedContent bool,
	keepStructuredThinking bool,
) (outPromptTok, outCachedPromptTok, outVisualTok, outCompTok int64, outSawUsage, outRelayedContent, cleanEOF bool, err error) {
	return relayRoutedSSEScannerWithFilter(
		ctx, w, flusher, scanner, lr,
		canonicalModel, gatewayRespID, maxOutputTokens,
		promptTok, cachedPromptTok, visualTok, compTok,
		sawUsage, relayedContent, keepStructuredThinking, nil,
	)
}

func relayRoutedSSEScannerWithFilter(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	scanner *streamLineReader,
	lr *io.LimitedReader,
	canonicalModel, gatewayRespID string,
	maxOutputTokens int64,
	promptTok, cachedPromptTok, visualTok, compTok int64,
	sawUsage, relayedContent bool,
	keepStructuredThinking bool,
	streamFilter *routedCustomToolStreamFilter,
) (outPromptTok, outCachedPromptTok, outVisualTok, outCompTok int64, outSawUsage, outRelayedContent, cleanEOF bool, err error) {
	return relayRoutedSSEScannerWithVisibility(
		ctx, w, flusher, scanner, lr,
		canonicalModel, gatewayRespID, maxOutputTokens,
		promptTok, cachedPromptTok, visualTok, compTok,
		sawUsage, relayedContent, keepStructuredThinking,
		false, false, false,
		streamFilter,
	)
}

func relayRoutedSSEScannerWithVisibility(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	scanner *streamLineReader,
	lr *io.LimitedReader,
	canonicalModel, gatewayRespID string,
	maxOutputTokens int64,
	promptTok, cachedPromptTok, visualTok, compTok int64,
	sawUsage, relayedContent bool,
	keepStructuredThinking bool,
	sawReasoningDelta, sawVisibleDelta, sawFinishReason bool,
	streamFilter *routedCustomToolStreamFilter,
) (outPromptTok, outCachedPromptTok, outVisualTok, outCompTok int64, outSawUsage, outRelayedContent, cleanEOF bool, err error) {
	return relayRoutedSSEScannerWithCacheWrite(
		ctx, w, flusher, scanner, lr,
		canonicalModel, gatewayRespID, maxOutputTokens,
		promptTok, cachedPromptTok, visualTok, compTok,
		sawUsage, relayedContent, keepStructuredThinking,
		sawReasoningDelta, sawVisibleDelta, sawFinishReason,
		streamFilter, nil,
	)
}

// relayRoutedSSEScannerWithCacheWrite is relayRoutedSSEScannerWithVisibility
// that also raises *cacheWriteTok to the largest cache-write prompt count a
// usage chunk reports (cumulative, like the other counts); nil skips it.
func relayRoutedSSEScannerWithCacheWrite(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	scanner *streamLineReader,
	lr *io.LimitedReader,
	canonicalModel, gatewayRespID string,
	maxOutputTokens int64,
	promptTok, cachedPromptTok, visualTok, compTok int64,
	sawUsage, relayedContent bool,
	keepStructuredThinking bool,
	sawReasoningDelta, sawVisibleDelta, sawFinishReason bool,
	streamFilter *routedCustomToolStreamFilter,
	cacheWriteTok *int64,
) (outPromptTok, outCachedPromptTok, outVisualTok, outCompTok int64, outSawUsage, outRelayedContent, cleanEOF bool, err error) {
	return relayRoutedSSEScannerWithCacheWriteAndLogprobs(
		ctx, w, flusher, scanner, lr, canonicalModel, gatewayRespID, maxOutputTokens,
		promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent,
		keepStructuredThinking, false, sawReasoningDelta, sawVisibleDelta, sawFinishReason,
		streamFilter, cacheWriteTok,
	)
}

func relayRoutedSSEScannerWithCacheWriteAndLogprobs(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	scanner *streamLineReader,
	lr *io.LimitedReader,
	canonicalModel, gatewayRespID string,
	maxOutputTokens int64,
	promptTok, cachedPromptTok, visualTok, compTok int64,
	sawUsage, relayedContent bool,
	keepStructuredThinking bool,
	allowLogprobs bool,
	sawReasoningDelta, sawVisibleDelta, sawFinishReason bool,
	streamFilter *routedCustomToolStreamFilter,
	cacheWriteTok *int64,
) (outPromptTok, outCachedPromptTok, outVisualTok, outCompTok int64, outSawUsage, outRelayedContent, cleanEOF bool, err error) {
	if scanner == nil || lr == nil {
		return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, errRoutedPreTokenEOF
	}
	emitChunk := func(rawChunk []byte) error {
		if streamFilter == nil {
			return emitNormalizedRoutedSSEChunk(ctx, w, flusher, rawChunk)
		}
		outChunks, fErr := streamFilter.ProcessChunk(rawChunk)
		if fErr != nil {
			return fErr
		}
		for _, c := range outChunks {
			if wErr := emitNormalizedRoutedSSEChunk(ctx, w, flusher, c); wErr != nil {
				return wErr
			}
		}
		return nil
	}
	flushFilter := func() error {
		if streamFilter == nil {
			return nil
		}
		outChunks, fErr := streamFilter.Flush()
		if fErr != nil {
			return fErr
		}
		for _, c := range outChunks {
			if wErr := emitNormalizedRoutedSSEChunk(ctx, w, flusher, c); wErr != nil {
				return wErr
			}
		}
		return nil
	}
	var dataLines []string
	var pendingEventBytes int
	flushEvent := func() (done bool, flushErr error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		pendingEventBytes = 0
		if payload == "" {
			return false, nil
		}
		if payload == "[DONE]" {
			if fErr := flushFilter(); fErr != nil {
				return false, fErr
			}
			cleanEOF = true
			return true, nil
		}
		meta, parseErr := normalizeRoutedSSEChunkWithStateAndLogprobs([]byte(payload), canonicalModel, gatewayRespID, keepStructuredThinking, allowLogprobs, sawReasoningDelta, sawVisibleDelta, sawFinishReason)
		if parseErr != nil {
			return false, parseErr
		}
		if meta.errStatus != 0 {
			return false, errRoutedUpstreamErrorPayload
		}
		if meta.hasReasoningDelta {
			sawReasoningDelta = true
		}
		if meta.hasVisibleDelta {
			sawVisibleDelta = true
		}
		if meta.finishReason != "" {
			sawFinishReason = true
		}
		if meta.hasContent {
			relayedContent = true
		}
		if meta.hasUsage && (meta.promptTok > 0 || meta.compTok > 0) {
			if meta.promptTok > promptTok {
				promptTok = meta.promptTok
			}
			if meta.cachedPromptTok > cachedPromptTok {
				cachedPromptTok = meta.cachedPromptTok
			}
			if cachedPromptTok > promptTok {
				cachedPromptTok = promptTok
			}
			if cacheWriteTok != nil && meta.cacheCreationTok > *cacheWriteTok {
				*cacheWriteTok = meta.cacheCreationTok
			}
			if cacheWriteTok != nil {
				if maxWrite := max(promptTok-cachedPromptTok, 0); *cacheWriteTok > maxWrite {
					*cacheWriteTok = maxWrite
				}
			}
			if meta.visualTok > visualTok {
				visualTok = meta.visualTok
			}
			if meta.compTok > compTok {
				compTok = meta.compTok
			}
			if maxOutputTokens > 0 && compTok > maxOutputTokens {
				compTok = maxOutputTokens
			}
			sawUsage = true
		}
		if wErr := emitChunk(meta.cleanChunk); wErr != nil {
			return false, wErr
		}
		if meta.hasUsage && maxOutputTokens > 0 && meta.compTok > maxOutputTokens {
			if fErr := flushFilter(); fErr != nil {
				return false, fErr
			}
			cleanEOF = true
			return true, nil
		}
		return false, nil
	}

	var scanErr error
	for {
		rawLine, readErr := scanner.ReadLine()
		if readErr != nil && readErr != io.EOF {
			scanErr = readErr
			break
		}
		if readErr == io.EOF && len(rawLine) == 0 {
			break
		}
		if ctx.Err() != nil {
			return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, ctx.Err()
		}
		if lr.N <= 0 {
			return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, errRoutedStreamByteCap
		}
		line := strings.TrimRight(string(rawLine), "\r\n")
		if line == "" {
			done, fErr := flushEvent()
			if fErr != nil {
				return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, fErr
			}
			if done {
				return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, true, nil
			}
			if readErr == io.EOF {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			if readErr == io.EOF {
				break
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			// Match the 1 MiB single-line cap across multi-line data: events.
			// (probeRoutedSSEPreTokenWithLogprobs already enforces maxBufferedBytes, default 128 KiB.)
			pendingEventBytes += len(val) + 1
			if pendingEventBytes > routedMaxSSELineBytes {
				return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, errRoutedStreamByteCap
			}
			dataLines = append(dataLines, val)
		}
		if readErr == io.EOF {
			break
		}
	}
	if scanErr != nil {
		return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, scanErr
	}
	if lr.N <= 0 {
		return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, errRoutedStreamByteCap
	}
	if _, fErr := flushEvent(); fErr != nil {
		return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, fErr
	}
	if fErr := flushFilter(); fErr != nil {
		return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, false, fErr
	}
	return promptTok, cachedPromptTok, visualTok, compTok, sawUsage, relayedContent, cleanEOF, nil
}

type routedSSEChunkMeta struct {
	cleanChunk         []byte
	promptTok          int64
	cachedPromptTok    int64
	cacheCreationTok   int64
	visualTok          int64
	compTok            int64
	hasUsage           bool
	hasReasoningTokens bool
	hasReasoningDelta  bool
	hasVisibleDelta    bool
	errStatus          int
	hasContent         bool
	finishReason       string
	hasToolCalls       bool
	choiceCount        int
}

func normalizeRoutedSSEChunkDetailed(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking bool) (routedSSEChunkMeta, error) {
	return normalizeRoutedSSEChunkWithState(raw, canonicalModel, gatewayRespID, keepStructuredThinking, false, false, false)
}

func normalizeRoutedSSEChunkWithState(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking, priorReasoning, priorVisible, priorFinish bool) (routedSSEChunkMeta, error) {
	return normalizeRoutedSSEChunkWithStateAndLogprobs(raw, canonicalModel, gatewayRespID, keepStructuredThinking, false, priorReasoning, priorVisible, priorFinish)
}

func normalizeRoutedSSEChunkWithStateAndLogprobs(raw []byte, canonicalModel, gatewayRespID string, keepStructuredThinking, allowLogprobs, priorReasoning, priorVisible, priorFinish bool) (routedSSEChunkMeta, error) {
	var meta routedSSEChunkMeta
	var src map[string]json.RawMessage
	if err := json.Unmarshal(raw, &src); err != nil {
		return meta, err
	}
	if hasNonNullJSON(src, "error") {
		meta.errStatus = sseErrorStatusCode(src["error"])
		return meta, nil
	}
	choices, hasContent, finishReason, hasToolCalls, err := rebuildAllowlistedChoicesWithMeta(src["choices"], true, keepStructuredThinking, allowLogprobs)
	if err != nil {
		return meta, err
	}
	meta.hasContent = hasContent
	meta.hasReasoningDelta, meta.hasVisibleDelta = choicesReasoningVisibility(choices, "delta")
	meta.finishReason = finishReason
	meta.hasToolCalls = hasToolCalls
	meta.choiceCount = len(choices)
	out := map[string]any{
		"id":      gatewayRespID,
		"object":  "chat.completion.chunk",
		"model":   canonicalModel,
		"choices": choices,
	}
	copyNumberJSON(src, out, "created")
	if hasNonNullJSON(src, "usage") {
		cleanUsage, p, cached, visual, c, ok := scrubRoutedUsageDetailed(src["usage"])
		if ok && (p > 0 || c > 0) {
			if c > 0 {
				if _, hasCompDetails := cleanUsage["completion_tokens_details"]; !hasCompDetails {
					effReasoning := priorReasoning || meta.hasReasoningDelta
					effVisible := priorVisible || meta.hasVisibleDelta
					effFinish := priorFinish || meta.finishReason != ""
					if effReasoning && !effVisible && effFinish {
						cleanUsage["completion_tokens_details"] = map[string]any{
							"reasoning_tokens": c,
						}
					}
				}
			}
			out["usage"] = cleanUsage
			meta.promptTok, meta.cachedPromptTok, meta.visualTok, meta.compTok, meta.hasUsage = p, cached, visual, c, true
			if _, hasCompDetails := cleanUsage["completion_tokens_details"]; hasCompDetails {
				meta.hasReasoningTokens = true
			}
			meta.cacheCreationTok = scrubbedUsageCacheWriteTokens(cleanUsage)
		}
	}
	encoded, err := json.Marshal(out)
	meta.cleanChunk = encoded
	return meta, err
}

func choicesReasoningVisibility(choices []map[string]any, msgKey string) (hasReasoning, hasVisible bool) {
	for _, choice := range choices {
		m, ok := choice[msgKey].(map[string]any)
		if !ok {
			continue
		}
		if s, ok := m["reasoning_content"].(string); ok && s != "" {
			hasReasoning = true
		}
		if blocks, ok := m["thinking_blocks"].([]map[string]any); ok && len(blocks) > 0 {
			hasReasoning = true
		}
		if details, ok := m["reasoning_details"].([]map[string]any); ok && len(details) > 0 {
			hasReasoning = true
		}
		if s, ok := m["content"].(string); ok && s != "" {
			hasVisible = true
		}
		if s, ok := m["refusal"].(string); ok && s != "" {
			hasVisible = true
		}
		if tcs, ok := m["tool_calls"].([]map[string]any); ok && len(tcs) > 0 {
			hasVisible = true
		}
	}
	return hasReasoning, hasVisible
}

func rebuildAllowlistedChoices(raw json.RawMessage, streaming bool) ([]map[string]any, bool, error) {
	choices, hasContent, _, _, err := rebuildAllowlistedChoicesWithMeta(raw, streaming, false, false)
	return choices, hasContent, err
}

func rebuildAllowlistedChoicesWithMeta(raw json.RawMessage, streaming, keepStructuredThinking, allowLogprobs bool) ([]map[string]any, bool, string, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if !streaming {
			return nil, false, "", false, errors.New("choices must be non-empty")
		}
		return []map[string]any{}, false, "", false, nil
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, false, "", false, err
	}
	if !streaming && len(items) == 0 {
		return nil, false, "", false, errors.New("choices must be non-empty")
	}
	msgKey := "message"
	if streaming {
		msgKey = "delta"
	}
	hasContent := false
	firstFinishReason := ""
	hasToolCalls := false
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		choice := make(map[string]any, 4)
		copyNumberJSON(item, choice, "index")
		copyStringOrNullJSON(item, choice, "finish_reason")
		if fr, ok := choice["finish_reason"].(string); ok && strings.TrimSpace(fr) != "" && firstFinishReason == "" {
			firstFinishReason = strings.TrimSpace(fr)
		}
		if msgRaw, ok := item[msgKey]; ok && !bytes.Equal(bytes.TrimSpace(msgRaw), []byte("null")) {
			var m map[string]json.RawMessage
			if err := json.Unmarshal(msgRaw, &m); err != nil {
				return nil, false, "", false, err
			}
			cleanMsg := make(map[string]any, 6)
			copyStringOrNullJSON(m, cleanMsg, "role", "content", "reasoning_content", "refusal")
			if keepStructuredThinking {
				copyStringOrNullJSON(m, cleanMsg, "reasoning_signature")
			}
			if _, hasRC := cleanMsg["reasoning_content"]; !hasRC || cleanMsg["reasoning_content"] == "" || cleanMsg["reasoning_content"] == nil {
				if rawRC, ok := m["reasoning_content"]; ok {
					if reasoningStr := extractReasoningText(rawRC); reasoningStr != "" {
						cleanMsg["reasoning_content"] = reasoningStr
						hasContent = true
					}
				}
			}
			if _, hasRC := cleanMsg["reasoning_content"]; !hasRC || cleanMsg["reasoning_content"] == "" || cleanMsg["reasoning_content"] == nil {
				if rawReasoning, ok := m["reasoning"]; ok {
					if reasoningStr := extractReasoningText(rawReasoning); reasoningStr != "" {
						cleanMsg["reasoning_content"] = reasoningStr
						hasContent = true
					}
				}
			}
			// Structured thinking (signatures, encrypted reasoning) is kept only
			// for the /v1/messages adapter, which turns it into Anthropic thinking
			// blocks; /v1/chat/completions keeps its existing response shape.
			if rawTB, ok := m["thinking_blocks"]; keepStructuredThinking && ok && !bytes.Equal(bytes.TrimSpace(rawTB), []byte("null")) {
				if blocks := scrubAllowlistedThinkingBlocks(rawTB); len(blocks) > 0 {
					cleanMsg["thinking_blocks"] = blocks
					hasContent = true
				}
			}
			if rawRD, ok := m["reasoning_details"]; keepStructuredThinking && ok && !bytes.Equal(bytes.TrimSpace(rawRD), []byte("null")) {
				if details := scrubAllowlistedReasoningDetails(rawRD); len(details) > 0 {
					cleanMsg["reasoning_details"] = details
					hasContent = true
				}
			}
			for _, f := range []string{"content", "reasoning_content", "refusal"} {
				if s, ok := cleanMsg[f].(string); ok && s != "" {
					hasContent = true
				}
			}
			if tcRaw, hasTC := m["tool_calls"]; hasTC && !bytes.Equal(bytes.TrimSpace(tcRaw), []byte("null")) {
				tc, err := rebuildAllowlistedToolCalls(tcRaw)
				if err != nil {
					return nil, false, "", false, err
				}
				if len(tc) > 0 {
					hasContent = true
					hasToolCalls = true
				}
				cleanMsg["tool_calls"] = tc
			}
			choice[msgKey] = cleanMsg
		}
		if allowLogprobs {
			if lpRaw, ok := item["logprobs"]; ok && !bytes.Equal(bytes.TrimSpace(lpRaw), []byte("null")) {
				if cleanLP := scrubAllowlistedLogprobs(lpRaw); cleanLP != nil {
					choice["logprobs"] = cleanLP
				}
			}
		}
		out = append(out, choice)
	}
	return out, hasContent, firstFinishReason, hasToolCalls, nil
}

// explicitMaxOutputTokens returns the minimum positive integer cap explicitly
// provided in max_tokens or max_completion_tokens. If either present non-null
// field is invalid or non-positive, it returns (0, false) to fail closed.
func explicitMaxOutputTokens(rawMap map[string]json.RawMessage) (int64, bool) {
	var minCap int64
	found := false
	for _, key := range []string{"max_tokens", "max_completion_tokens"} {
		raw, ok := rawMap[key]
		if !ok {
			continue
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		s := string(trimmed)
		var n int64
		if strings.HasPrefix(s, "-") || strings.ContainsAny(s, ".eE") || json.Unmarshal(trimmed, &n) != nil || n < 1 {
			return 0, false
		}
		if !found || n < minCap {
			minCap = n
			found = true
		}
	}
	return minCap, found
}

// routedPayloadRequestsLogprobs reports whether the validated outbound upstream
// payload requested logprobs: true.
func routedPayloadRequestsLogprobs(payload []byte) bool {
	var req struct {
		Logprobs bool `json:"logprobs"`
	}
	return json.Unmarshal(payload, &req) == nil && req.Logprobs
}

type rawLogprobEntry struct {
	Token       *string         `json:"token"`
	Logprob     *float64        `json:"logprob"`
	Bytes       json.RawMessage `json:"bytes"`
	TopLogprobs json.RawMessage `json:"top_logprobs"`
}

// scrubAllowlistedLogprobs rebuilds choice.logprobs strictly from the OpenAI
// chat content allowlist using a streaming decoder so oversized upstream arrays
// never trigger unbounded pre-cap allocations. Malformed entries are dropped
// and content/top_logprobs arrays are bounded at routedMaxLogprobsContentEntries
// / routedMaxTopLogprobs.
func scrubAllowlistedLogprobs(raw json.RawMessage) map[string]any {
	var obj struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	trimmed := bytes.TrimSpace(obj.Content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil
	}
	content := make([]map[string]any, 0)
	sawAny := false
	for count := 0; dec.More() && count < routedMaxLogprobsContentEntries; count++ {
		sawAny = true
		var rawItem json.RawMessage
		if err := dec.Decode(&rawItem); err != nil {
			return nil
		}
		if entry := scrubAllowlistedLogprobEntry(rawItem, true); entry != nil {
			content = append(content, entry)
		}
	}
	if sawAny && len(content) == 0 {
		return nil
	}
	return map[string]any{"content": content}
}

func scrubAllowlistedLogprobEntry(raw json.RawMessage, allowTop bool) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return nil
	}
	var entry rawLogprobEntry
	if err := json.Unmarshal(trimmed, &entry); err != nil {
		return nil
	}
	if entry.Token == nil || entry.Logprob == nil {
		return nil
	}
	lp := *entry.Logprob
	if math.IsNaN(lp) || math.IsInf(lp, 0) || lp > routedMaxLogprobsPositiveEpsilon {
		return nil
	}
	out := map[string]any{
		"token":   *entry.Token,
		"logprob": lp,
	}
	if len(entry.Bytes) > 0 {
		bTrim := bytes.TrimSpace(entry.Bytes)
		if bytes.Equal(bTrim, []byte("null")) {
			out["bytes"] = nil
		} else if bs, ok := decodeAllowlistedLogprobBytes(bTrim); ok {
			out["bytes"] = bs
		}
	}
	if allowTop && len(entry.TopLogprobs) > 0 {
		tTrim := bytes.TrimSpace(entry.TopLogprobs)
		if len(tTrim) > 0 && !bytes.Equal(tTrim, []byte("null")) {
			dec := json.NewDecoder(bytes.NewReader(tTrim))
			tok, err := dec.Token()
			if err == nil && tok == json.Delim('[') {
				tops := make([]map[string]any, 0)
				validTops := true
				for count := 0; dec.More() && count < routedMaxTopLogprobs; count++ {
					var rawTop json.RawMessage
					if err := dec.Decode(&rawTop); err != nil {
						validTops = false
						break
					}
					if te := scrubAllowlistedLogprobEntry(rawTop, false); te != nil {
						tops = append(tops, te)
					}
				}
				if validTops {
					out["top_logprobs"] = tops
				}
			}
		}
	}
	return out
}

func decodeAllowlistedLogprobBytes(raw []byte) ([]int, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, false
	}
	bs := make([]int, 0)
	for dec.More() {
		if len(bs) >= routedMaxLogprobsBytesLen {
			return nil, false
		}
		elem, err := dec.Token()
		if err != nil {
			return nil, false
		}
		num, ok := elem.(json.Number)
		if !ok {
			return nil, false
		}
		s := num.String()
		b, err := strconv.ParseUint(s, 10, 8)
		if err != nil {
			return nil, false
		}
		bs = append(bs, int(b))
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim(']') {
		return nil, false
	}
	return bs, true
}

func scrubAllowlistedThinkingBlocks(raw json.RawMessage) []map[string]any {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		clean := make(map[string]any, 4)
		copyStringOrNullJSON(item, clean, "type", "thinking", "signature", "data")
		if typ, _ := clean["type"].(string); typ == "thinking" || typ == "redacted_thinking" {
			out = append(out, clean)
		}
	}
	return out
}

func scrubAllowlistedReasoningDetails(raw json.RawMessage) []map[string]any {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		clean := make(map[string]any, 5)
		copyStringOrNullJSON(item, clean, "type", "text", "signature", "data", "id", "format")
		copyNumberJSON(item, clean, "index")
		if typ, _ := clean["type"].(string); typ == "reasoning.text" || typ == "reasoning.encrypted" || typ == "reasoning.summary" {
			out = append(out, clean)
		}
	}
	return out
}

func scrubRoutedUsage(raw json.RawMessage) (map[string]any, int64, int64, int64, bool) {
	out, p, cached, _, c, ok := scrubRoutedUsageDetailed(raw)
	return out, p, cached, c, ok
}

func scrubRoutedUsageDetailed(raw json.RawMessage) (map[string]any, int64, int64, int64, int64, bool) {
	var u struct {
		PromptTokens             *int64 `json:"prompt_tokens"`
		CompletionTokens         *int64 `json:"completion_tokens"`
		TotalTokens              *int64 `json:"total_tokens"`
		ReasoningTokens          *int64 `json:"reasoning_tokens"`
		PromptCacheHitTokens     *int64 `json:"prompt_cache_hit_tokens"`
		CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
		CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
		VideoTokens              *int64 `json:"video_tokens"`
		VisualTokens             *int64 `json:"visual_tokens"`
		PromptTokensDetails      *struct {
			CachedTokens        *int64 `json:"cached_tokens"`
			CacheWriteTokens    *int64 `json:"cache_write_tokens"`
			CacheCreationTokens *int64 `json:"cache_creation_tokens"`
			VideoTokens         *int64 `json:"video_tokens"`
			VisualTokens        *int64 `json:"visual_tokens"`
		} `json:"prompt_tokens_details"`
		InputTokensDetails *struct {
			CachedTokens        *int64 `json:"cached_tokens"`
			CacheWriteTokens    *int64 `json:"cache_write_tokens"`
			CacheCreationTokens *int64 `json:"cache_creation_tokens"`
			VideoTokens         *int64 `json:"video_tokens"`
			VisualTokens        *int64 `json:"visual_tokens"`
		} `json:"input_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens *int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
		OutputTokensDetails *struct {
			ReasoningTokens *int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil, 0, 0, 0, 0, false
	}
	if u.PromptTokens == nil || u.CompletionTokens == nil {
		return nil, 0, 0, 0, 0, false
	}
	p := *u.PromptTokens
	c := *u.CompletionTokens
	if p < 0 || c < 0 {
		return nil, 0, 0, 0, 0, false
	}
	if u.TotalTokens != nil && *u.TotalTokens < 0 {
		return nil, 0, 0, 0, 0, false
	}
	if p > math.MaxInt64-c {
		return nil, 0, 0, 0, 0, false
	}
	var cached int64
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil && *u.PromptTokensDetails.CachedTokens > 0 {
		cached = *u.PromptTokensDetails.CachedTokens
	} else if u.InputTokensDetails != nil && u.InputTokensDetails.CachedTokens != nil && *u.InputTokensDetails.CachedTokens > 0 {
		cached = *u.InputTokensDetails.CachedTokens
	} else if u.PromptCacheHitTokens != nil && *u.PromptCacheHitTokens > 0 {
		cached = *u.PromptCacheHitTokens
	} else if u.CacheReadInputTokens != nil && *u.CacheReadInputTokens > 0 {
		cached = *u.CacheReadInputTokens
	}
	if cached > p {
		cached = p
	}
	var cacheWrite int64
	switch {
	case u.PromptTokensDetails != nil && u.PromptTokensDetails.CacheWriteTokens != nil && *u.PromptTokensDetails.CacheWriteTokens > 0:
		cacheWrite = *u.PromptTokensDetails.CacheWriteTokens
	case u.PromptTokensDetails != nil && u.PromptTokensDetails.CacheCreationTokens != nil && *u.PromptTokensDetails.CacheCreationTokens > 0:
		cacheWrite = *u.PromptTokensDetails.CacheCreationTokens
	case u.InputTokensDetails != nil && u.InputTokensDetails.CacheWriteTokens != nil && *u.InputTokensDetails.CacheWriteTokens > 0:
		cacheWrite = *u.InputTokensDetails.CacheWriteTokens
	case u.InputTokensDetails != nil && u.InputTokensDetails.CacheCreationTokens != nil && *u.InputTokensDetails.CacheCreationTokens > 0:
		cacheWrite = *u.InputTokensDetails.CacheCreationTokens
	case u.CacheCreationInputTokens != nil && *u.CacheCreationInputTokens > 0:
		cacheWrite = *u.CacheCreationInputTokens
	}
	if cacheWrite > p-cached {
		cacheWrite = p - cached
	}
	var visual int64
	switch {
	case u.PromptTokensDetails != nil && u.PromptTokensDetails.VideoTokens != nil && *u.PromptTokensDetails.VideoTokens > 0:
		visual = *u.PromptTokensDetails.VideoTokens
	case u.PromptTokensDetails != nil && u.PromptTokensDetails.VisualTokens != nil && *u.PromptTokensDetails.VisualTokens > 0:
		visual = *u.PromptTokensDetails.VisualTokens
	case u.InputTokensDetails != nil && u.InputTokensDetails.VideoTokens != nil && *u.InputTokensDetails.VideoTokens > 0:
		visual = *u.InputTokensDetails.VideoTokens
	case u.InputTokensDetails != nil && u.InputTokensDetails.VisualTokens != nil && *u.InputTokensDetails.VisualTokens > 0:
		visual = *u.InputTokensDetails.VisualTokens
	case u.VideoTokens != nil && *u.VideoTokens > 0:
		visual = *u.VideoTokens
	case u.VisualTokens != nil && *u.VisualTokens > 0:
		visual = *u.VisualTokens
	}
	if visual > maxGatewayVideoInputVisualTokens {
		visual = maxGatewayVideoInputVisualTokens
	}
	total := p + c
	promptDetails := map[string]any{
		"cached_tokens": cached,
	}
	if cacheWrite > 0 {
		promptDetails["cache_write_tokens"] = cacheWrite
	}
	if visual > 0 {
		promptDetails["video_tokens"] = visual
	}
	out := map[string]any{
		"prompt_tokens":         p,
		"completion_tokens":     c,
		"total_tokens":          total,
		"prompt_tokens_details": promptDetails,
	}
	var reasoning int64
	if u.ReasoningTokens != nil && *u.ReasoningTokens > 0 {
		reasoning = *u.ReasoningTokens
	}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens != nil && *u.CompletionTokensDetails.ReasoningTokens > reasoning {
		reasoning = *u.CompletionTokensDetails.ReasoningTokens
	}
	if u.OutputTokensDetails != nil && u.OutputTokensDetails.ReasoningTokens != nil && *u.OutputTokensDetails.ReasoningTokens > reasoning {
		reasoning = *u.OutputTokensDetails.ReasoningTokens
	}
	if reasoning > c {
		reasoning = c
	}
	if reasoning > 0 {
		out["completion_tokens_details"] = map[string]any{
			"reasoning_tokens": reasoning,
		}
	}
	return out, p, cached, visual, c, true
}

func copyStringOrNullJSON(src map[string]json.RawMessage, dst map[string]any, keys ...string) {
	for _, k := range keys {
		v, ok := src[k]
		if !ok {
			continue
		}
		trimmed := bytes.TrimSpace(v)
		if bytes.Equal(trimmed, []byte("null")) {
			dst[k] = nil
			continue
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			dst[k] = s
		}
	}
}

func copyNumberJSON(src map[string]json.RawMessage, dst map[string]any, keys ...string) {
	for _, k := range keys {
		v, ok := src[k]
		if !ok {
			continue
		}
		var n int64
		if err := json.Unmarshal(bytes.TrimSpace(v), &n); err == nil {
			dst[k] = n
		}
	}
}

func isTimeoutError(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
