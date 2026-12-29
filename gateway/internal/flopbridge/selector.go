package flopbridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxDiscoveryBodyBytes    = 16 << 20 // 16 MiB snapshot cap
	maxOfferBodyBytes        = 256 << 10
	maxWeightsBodyBytes      = 2 << 20
	routingWeightsTTL        = 60 * time.Second
	routingWeightsRetryDelay = 10 * time.Second
	routingWeightsTimeout    = 3 * time.Second
	sybilRetryDelay          = 30 * time.Second
	maxSybilFallbackAge      = 1 * time.Hour
)

// Candidate represents a verified, eligible FLOP miner ready for a session.
type Candidate struct {
	Miner               string
	Pubkey              [32]byte
	Endpoint            string
	Model               string
	ModelHash           string
	MinEscrowWei        *big.Int
	EffectiveEscrowFLOP float64
	MaxTokens           int
	Source              string
	SignedOffer         json.RawMessage
}

type badMinerEntry struct {
	until  time.Time
	reason string
}

type cachedCatalog struct {
	fetchedAt time.Time
	miners    []catalogMinerRecord
}

type routingWeightInfo struct {
	weight   float64
	excluded bool
}

type cachedRoutingWeights struct {
	fetchedAt time.Time
	retryAt   time.Time
	byPubkey  map[[32]byte]routingWeightInfo
}

type cachedFlopMesh struct {
	fetchedAt time.Time
	miners    []flopMeshMinerItem
}

type cachedSybilMap struct {
	fetchedAt  time.Time
	lastGoodAt time.Time
	retryAt    time.Time
	pubkeys    map[[32]byte]string
}

// Selector discovers, filters, ranks, and liveness-checks FLOP miners using
// TensorMesh picker, Firstset catalog snapshots, FLOPMesh fleet + network-map,
// and static fallbacks.
type Selector struct {
	cfg               Config
	excludedPubkeys   map[[32]byte]struct{}
	httpClient        *http.Client
	weightsHTTPClient *http.Client
	now               func() time.Time

	mu              sync.Mutex
	sybilFetchMu    sync.Mutex
	flopMeshFetchMu sync.Mutex
	badMiners       map[[32]byte]badMinerEntry
	catalog         *cachedCatalog
	flopMesh        *cachedFlopMesh
	sybilMap        *cachedSybilMap
	weights         *cachedRoutingWeights
}

// NewSelector constructs a miner selector from a validated Config.
func NewSelector(cfg Config, httpClient *http.Client) (*Selector, error) {
	excluded, err := cfg.ExcludedPubkeys()
	if err != nil {
		return nil, err
	}
	weightsClient := httpClient
	if httpClient == nil {
		timeout := time.Duration(max(cfg.Catalog.TimeoutSeconds, cfg.Picker.TimeoutSeconds, cfg.FlopMesh.TimeoutSeconds)) * time.Second
		httpClient = NewSafeHTTPClient(timeout, cfg.Runner.AllowLoopbackMiners)
		allowLoopbackWeights := cfg.Runner.AllowLoopbackMiners || isLoopbackEndpointURL(cfg.RoutingWeightsURL)
		weightsClient = NewSafeHTTPClient(routingWeightsTimeout, allowLoopbackWeights)
	}
	if cfg.FlopMesh.IsEnabled() && strings.TrimSpace(cfg.FlopMesh.MinersURL) != DefaultFlopMeshMinersURL && strings.TrimSpace(cfg.FlopMesh.NetworkMapURL) == "" {
		log.Printf("flopbridge: warning: custom flopmesh.miners_url set with empty flopmesh.network_map_url; Sybil filtering is disabled")
	}
	return &Selector{
		cfg:               cfg,
		excludedPubkeys:   excluded,
		httpClient:        httpClient,
		weightsHTTPClient: weightsClient,
		now:               time.Now,
		badMiners:         make(map[[32]byte]badMinerEntry),
	}, nil
}

// MarkBad puts a miner pubkey in cooldown for bad_miner_ttl_s after an offer
// or session failure.
func (s *Selector) MarkBad(pubkey [32]byte, reason string) {
	ttl := time.Duration(s.cfg.Session.BadMinerTTLSeconds) * time.Second
	if ttl <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.badMiners[pubkey] = badMinerEntry{
		until:  s.now().Add(ttl),
		reason: strings.TrimSpace(reason),
	}
}

// ClearBad removes a miner pubkey from cooldown.
func (s *Selector) ClearBad(pubkey [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.badMiners, pubkey)
}

func (s *Selector) isEligible(pub [32]byte, attempted map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, sybil map[[32]byte]string) bool {
	if _, excluded := s.excludedPubkeys[pub]; excluded {
		return false
	}
	if _, flagged := sybil[pub]; flagged {
		return false
	}
	if w, ok := weights[pub]; ok && (w.excluded || w.weight <= 0) {
		return false
	}
	if _, tried := attempted[pub]; tried {
		return false
	}
	if s.isBad(pub) {
		return false
	}
	return true
}

// IsMinerEligible reports whether a miner pubkey is currently eligible for routing
// (not excluded, not Sybil-flagged, not zero-weighted, not already attempted, not in cooldown).
func (s *Selector) IsMinerEligible(ctx context.Context, pub [32]byte, attempted map[[32]byte]struct{}) bool {
	weights := s.getRoutingWeights(ctx)
	sybil := s.getSybilPubkeys(ctx)
	return s.isEligible(pub, attempted, weights, sybil)
}

func routingPriorityWeight(pub [32]byte, weights map[[32]byte]routingWeightInfo) float64 {
	if w, ok := weights[pub]; ok && !w.excluded && w.weight > 0 {
		if w.weight > 1.0 {
			return 2.0
		}
		return w.weight
	}
	return 1.0
}

type routingWeightsEnvelope struct {
	Weights []struct {
		SS58Address string  `json:"ss58_address"`
		PubkeyHex   string  `json:"pubkey_hex"`
		Weight      float64 `json:"weight"`
		Excluded    bool    `json:"excluded"`
	} `json:"weights"`
}

func (s *Selector) getRoutingWeights(ctx context.Context) map[[32]byte]routingWeightInfo {
	weightsURL := strings.TrimSpace(s.cfg.RoutingWeightsURL)
	if weightsURL == "" {
		return nil
	}
	now := s.now()
	s.mu.Lock()
	cached := s.weights
	if cached != nil && (now.Sub(cached.fetchedAt) < routingWeightsTTL || (!cached.retryAt.IsZero() && now.Before(cached.retryAt))) {
		out := cached.byPubkey
		s.mu.Unlock()
		return out
	}
	s.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, routingWeightsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, weightsURL, nil)
	if err != nil {
		s.recordWeightsFetchFailure(now)
		return nil
	}
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(s.cfg.RoutingWeightsToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := s.weightsHTTPClient
	if client == nil {
		client = s.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		s.recordWeightsFetchFailure(now)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.recordWeightsFetchFailure(now)
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWeightsBodyBytes))
	if err != nil {
		s.recordWeightsFetchFailure(now)
		return nil
	}
	var parsed routingWeightsEnvelope
	if err := json.Unmarshal(body, &parsed); err != nil {
		s.recordWeightsFetchFailure(now)
		return nil
	}
	byPubkey := make(map[[32]byte]routingWeightInfo, len(parsed.Weights))
	for _, entry := range parsed.Weights {
		var pub [32]byte
		var ok bool
		if hexStr := strings.TrimSpace(entry.PubkeyHex); len(hexStr) == 64 {
			if raw, err := hex.DecodeString(hexStr); err == nil && len(raw) == 32 {
				copy(pub[:], raw)
				ok = true
			}
		}
		if !ok && strings.TrimSpace(entry.SS58Address) != "" {
			if _, decoded, err := DecodeSS58(entry.SS58Address); err == nil {
				pub = decoded
				ok = true
			}
		}
		if !ok {
			continue
		}
		byPubkey[pub] = routingWeightInfo{
			weight:   entry.Weight,
			excluded: entry.Excluded,
		}
	}
	s.mu.Lock()
	s.weights = &cachedRoutingWeights{
		fetchedAt: s.now(),
		byPubkey:  byPubkey,
	}
	s.mu.Unlock()
	return byPubkey
}

func (s *Selector) recordWeightsFetchFailure(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Fail open to default weight 1.0 when unreachable; back off briefly before retrying.
	s.weights = &cachedRoutingWeights{
		fetchedAt: now.Add(-routingWeightsTTL),
		retryAt:   now.Add(routingWeightsRetryDelay),
		byPubkey:  nil,
	}
}

func (s *Selector) isBad(pub [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.badMiners[pub]
	if !ok {
		return false
	}
	if !s.now().Before(entry.until) {
		delete(s.badMiners, pub)
		return false
	}
	return true
}

// SelectCandidates returns up to `limit` live-probed candidate miners for the
// requested canonical FLOP model ID.
func (s *Selector) SelectCandidates(ctx context.Context, model string, requestedMaxTokens int, attempted map[[32]byte]struct{}, limit int) ([]Candidate, error) {
	if limit <= 0 {
		limit = 1
	}
	maxEscrowWei, err := FlopDecimalToWei(s.cfg.Session.MaxEscrowFLOP)
	if err != nil {
		return nil, err
	}
	weights := s.getRoutingWeights(ctx)
	sybil := s.getSybilPubkeys(ctx)
	selected := make([]Candidate, 0, limit)
	seenInCall := make(map[[32]byte]struct{})
	for k := range attempted {
		seenInCall[k] = struct{}{}
	}

	hasPrioritized := false
	if s.cfg.Picker.IsEnabled() {
		if cand, ok := s.pickCandidate(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, sybil); ok {
			selected = append(selected, cand)
			seenInCall[cand.Pubkey] = struct{}{}
			if routingPriorityWeight(cand.Pubkey, weights) > 1.0 {
				hasPrioritized = true
			}
			if len(selected) >= limit && (len(weights) == 0 || hasPrioritized || (!s.cfg.Catalog.IsEnabled() && !s.cfg.FlopMesh.IsEnabled())) {
				return selected, nil
			}
		}
	}

	if s.cfg.Catalog.IsEnabled() && strings.TrimSpace(s.cfg.Catalog.PickURL) != "" {
		need := limit - len(selected)
		if need < 1 {
			need = 1
		}
		fromPick, err := s.selectFromFirstsetPick(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, sybil, need)
		if err == nil {
			for _, cand := range fromPick {
				selected = append(selected, cand)
				seenInCall[cand.Pubkey] = struct{}{}
				if routingPriorityWeight(cand.Pubkey, weights) > 1.0 {
					hasPrioritized = true
				}
			}
		}
	}

	if s.cfg.FlopMesh.IsEnabled() && (len(selected) < limit || (len(weights) > 0 && !hasPrioritized)) {
		need := limit - len(selected)
		if need < 1 {
			need = 1
		}
		fromMesh, err := s.selectFromFlopMesh(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, sybil, need)
		if err == nil {
			for _, cand := range fromMesh {
				selected = append(selected, cand)
				seenInCall[cand.Pubkey] = struct{}{}
				if routingPriorityWeight(cand.Pubkey, weights) > 1.0 {
					hasPrioritized = true
				}
			}
		}
	}

	if s.cfg.Catalog.IsEnabled() && (len(selected) < limit || (len(weights) > 0 && !hasPrioritized)) {
		need := limit - len(selected)
		if need < 1 {
			need = 1
		}
		fromCat, err := s.selectFromCatalog(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, sybil, need)
		if err == nil {
			for _, cand := range fromCat {
				selected = append(selected, cand)
				seenInCall[cand.Pubkey] = struct{}{}
				if routingPriorityWeight(cand.Pubkey, weights) > 1.0 {
					hasPrioritized = true
				}
			}
		}
	}

	if len(s.cfg.StaticMiners) > 0 && len(selected) < limit {
		fromStatic := s.selectFromStatic(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, sybil, limit-len(selected))
		selected = append(selected, fromStatic...)
	}

	if len(selected) == 0 {
		return nil, fmt.Errorf("%w: model %q", ErrNoHealthyMiner, model)
	}
	if len(weights) > 0 && len(selected) > 1 {
		slices.SortStableFunc(selected, func(a, b Candidate) int {
			return cmp.Compare(routingPriorityWeight(b.Pubkey, weights), routingPriorityWeight(a.Pubkey, weights))
		})
	}
	if len(selected) > limit {
		selected = selected[:limit]
	}
	return selected, nil
}

type pickerResponse struct {
	Miner             string  `json:"miner"`
	Endpoint          string  `json:"endpoint"`
	Model             string  `json:"model"`
	MaxFLOP           float64 `json:"max_flop"`
	MinEscrowFLOP     float64 `json:"min_escrow_flop"`
	MaxTokens         int     `json:"max_tokens"`
	FreeSlots         *int    `json:"free_slots"`
	Error             string  `json:"error"`
	MinFLOPNow        float64 `json:"min_flop_now"`
	RetryAfterSeconds int     `json:"retry_after_seconds"`
}

func (s *Selector) pickCandidate(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, sybil map[[32]byte]string) (Candidate, bool) {
	escrow := s.cfg.Session.EscrowFLOP
	resp, err := s.queryPicker(ctx, model, escrow)
	if err != nil {
		return Candidate{}, false
	}
	// If the picker tells us dynamic min_flop_now / min_escrow_flop is higher than
	// escrow_flop but within our configured max_escrow_flop cap, retry once cleanly.
	retryEscrow := math.Max(resp.MinFLOPNow, resp.MinEscrowFLOP)
	if resp.Error != "" && retryEscrow > escrow && retryEscrow <= s.cfg.Session.MaxEscrowFLOP {
		retryResp, retryErr := s.queryPicker(ctx, model, retryEscrow)
		if retryErr == nil && retryResp.Error == "" {
			resp = retryResp
			escrow = retryEscrow
		}
	}
	if resp.Error != "" || strings.TrimSpace(resp.Miner) == "" || strings.TrimSpace(resp.Endpoint) == "" {
		return Candidate{}, false
	}
	if resp.FreeSlots != nil && *resp.FreeSlots <= 0 {
		return Candidate{}, false
	}
	if resp.Model != "" && !strings.EqualFold(strings.TrimSpace(resp.Model), strings.TrimSpace(model)) {
		return Candidate{}, false
	}
	_, pub, err := DecodeSS58(resp.Miner)
	if err != nil {
		return Candidate{}, false
	}
	if !s.isEligible(pub, seen, weights, sybil) {
		return Candidate{}, false
	}
	endpoint, err := ValidateEndpointURL(resp.Endpoint, s.cfg.Runner.AllowLoopbackMiners)
	if err != nil {
		return Candidate{}, false
	}
	if resp.MinEscrowFLOP > s.cfg.Session.MaxEscrowFLOP {
		return Candidate{}, false
	}
	effEscrow := math.Max(escrow, resp.MinEscrowFLOP)
	cand := Candidate{
		Miner:               strings.TrimSpace(resp.Miner),
		Pubkey:              pub,
		Endpoint:            endpoint,
		Model:               model,
		EffectiveEscrowFLOP: effEscrow,
		MaxTokens:           clampPositiveTokens(requestedMaxTokens, resp.MaxTokens, s.cfg.Session.MaxTokens),
		Source:              "picker",
	}
	probed, ok := s.probeCandidateOffer(ctx, cand, maxEscrowWei)
	if !ok {
		s.MarkBad(pub, "picker offer probe failed")
		return Candidate{}, false
	}
	return probed, true
}

func (s *Selector) queryPicker(ctx context.Context, model string, escrow float64) (pickerResponse, error) {
	u, err := url.Parse(s.cfg.Picker.URL)
	if err != nil {
		return pickerResponse{}, err
	}
	q := u.Query()
	q.Set("flop", strconv.FormatFloat(escrow, 'f', -1, 64))
	q.Set("model", model)
	u.RawQuery = q.Encode()

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Picker.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return pickerResponse{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", FlopBridgeUserAgent)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return pickerResponse{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOfferBodyBytes))
	if err != nil {
		return pickerResponse{}, err
	}
	var parsed pickerResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return pickerResponse{}, err
	}
	if resp.StatusCode >= 400 && parsed.Error == "" {
		parsed.Error = fmt.Sprintf("http %d", resp.StatusCode)
	}
	return parsed, nil
}

type firstsetPickPrice struct {
	MinEscrow   string `json:"minEscrow"`
	MaxDuration string `json:"maxDuration"`
	MaxTurns    int    `json:"maxTurns"`
	SeenAt      string `json:"seenAt"`
}

type firstsetPickItem struct {
	Account         string             `json:"account"`
	Origin          string             `json:"origin"`
	ModelHash       string             `json:"modelHash"`
	EnclaveKey      string             `json:"enclaveKey"`
	Price           *firstsetPickPrice `json:"price"`
	CapGflopsPerSec float64            `json:"capGflopsPerSec"`
	Ready24h        float64            `json:"ready24h"`
	LatencyMs       float64            `json:"latencyMs"`
	LastReady       string             `json:"lastReady"`
}

type firstsetPickResponse struct {
	Model      string             `json:"model"`
	MaxEscrow  string             `json:"maxEscrow"`
	Candidates int                `json:"candidates"`
	Pick       *firstsetPickItem  `json:"pick"`
	Fallbacks  []firstsetPickItem `json:"fallbacks"`
}

func (s *Selector) selectFromFirstsetPick(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, sybil map[[32]byte]string, limit int) ([]Candidate, error) {
	pickURL := strings.TrimSpace(s.cfg.Catalog.PickURL)
	if pickURL == "" {
		return nil, nil
	}
	u, err := url.Parse(pickURL)
	if err != nil {
		return nil, err
	}
	n := max(limit, s.cfg.Catalog.MaxOfferProbeRank)
	if n < 1 {
		n = 1
	}
	if n > 10 {
		n = 10
	}
	q := u.Query()
	q.Set("model", model)
	q.Set("max_escrow", maxEscrowWei.String())
	q.Set("n", strconv.Itoa(n))
	u.RawQuery = q.Encode()

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Catalog.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", FlopBridgeUserAgent)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("firstset pick HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOfferBodyBytes))
	if err != nil {
		return nil, err
	}
	var parsed firstsetPickResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode firstset pick: %w", err)
	}
	if parsed.Model != "" && !strings.EqualFold(strings.TrimSpace(parsed.Model), strings.TrimSpace(model)) {
		return nil, nil
	}

	items := make([]firstsetPickItem, 0, 1+len(parsed.Fallbacks))
	if parsed.Pick != nil {
		items = append(items, *parsed.Pick)
	}
	items = append(items, parsed.Fallbacks...)

	localSeen := make(map[[32]byte]struct{}, len(items))
	candidates := make([]Candidate, 0, len(items))
	for _, item := range items {
		_, pub, err := DecodeSS58(item.Account)
		if err != nil {
			continue
		}
		if _, dup := localSeen[pub]; dup {
			continue
		}
		if !s.isEligible(pub, seen, weights, sybil) {
			continue
		}
		endpoint, err := ValidateEndpointURL(item.Origin, s.cfg.Runner.AllowLoopbackMiners)
		if err != nil {
			continue
		}
		minWei := big.NewInt(0)
		if item.Price != nil && strings.TrimSpace(item.Price.MinEscrow) != "" {
			parsedWei, err := ParseWeiString(item.Price.MinEscrow)
			if err != nil || parsedWei.Cmp(maxEscrowWei) > 0 {
				continue
			}
			minWei = parsedWei
		}
		effFLOP := math.Max(s.cfg.Session.EscrowFLOP, WeiToFLOPFloat(minWei))
		localSeen[pub] = struct{}{}
		candidates = append(candidates, Candidate{
			Miner:               strings.TrimSpace(item.Account),
			Pubkey:              pub,
			Endpoint:            endpoint,
			Model:               model,
			ModelHash:           strings.TrimSpace(item.ModelHash),
			MinEscrowWei:        minWei,
			EffectiveEscrowFLOP: effFLOP,
			MaxTokens:           clampPositiveTokens(requestedMaxTokens, 0, s.cfg.Session.MaxTokens),
			Source:              "firstset-pick",
		})
	}

	if len(weights) > 0 && len(candidates) > 1 {
		slices.SortStableFunc(candidates, func(a, b Candidate) int {
			return cmp.Compare(routingPriorityWeight(b.Pubkey, weights), routingPriorityWeight(a.Pubkey, weights))
		})
	}

	out := make([]Candidate, 0, limit)
	for _, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		probed, ok := s.probeCandidateOffer(ctx, cand, maxEscrowWei)
		if !ok {
			s.MarkBad(cand.Pubkey, "firstset pick offer probe failed")
			continue
		}
		out = append(out, probed)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

type catalogSnapshot struct {
	GeneratedAt string               `json:"generatedAt"`
	Miners      []catalogMinerRecord `json:"miners"`
}

type catalogMinerRecord struct {
	Account    string `json:"account"`
	Status     string `json:"status"`
	Active     bool   `json:"active"`
	KeyBinding struct {
		Status string `json:"status"`
	} `json:"keyBinding"`
	Model     string  `json:"model"`
	ModelHash string  `json:"modelHash"`
	MinEscrow *string `json:"minEscrow"`
	Uptime    *struct {
		Ready24h float64 `json:"ready24h"`
	} `json:"uptime"`
	Reliability *struct {
		Settled          int `json:"settled"`
		Timeouts         int `json:"timeouts"`
		ForceOpenExpired int `json:"forceOpenExpired"`
		OfferOpenFailed  int `json:"offerOpenFailed"`
		Slashes          int `json:"slashes"`
	} `json:"reliability"`
	Endpoints []struct {
		Origin string `json:"origin"`
		Status string `json:"status"`
	} `json:"endpoints"`
}

type scoredCatalogCandidate struct {
	cand    Candidate
	score   float64
	settled int
}

func (s *Selector) selectFromCatalog(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, sybil map[[32]byte]string, limit int) ([]Candidate, error) {
	records, err := s.getCatalogMiners(ctx)
	if err != nil {
		return nil, err
	}
	baseEscrowWei, err := FlopDecimalToWei(s.cfg.Session.EscrowFLOP)
	if err != nil {
		return nil, err
	}
	var ranked []scoredCatalogCandidate
	for _, rec := range records {
		cand, score, settled, ok := s.evalCatalogRecord(rec, model, requestedMaxTokens, baseEscrowWei, maxEscrowWei, seen, weights, sybil)
		if !ok {
			continue
		}
		ranked = append(ranked, scoredCatalogCandidate{cand: cand, score: score, settled: settled})
	}
	slices.SortFunc(ranked, func(a, b scoredCatalogCandidate) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.settled, a.settled); c != 0 {
			return c
		}
		if a.cand.MinEscrowWei != nil && b.cand.MinEscrowWei != nil {
			if c := a.cand.MinEscrowWei.Cmp(b.cand.MinEscrowWei); c != 0 {
				return c
			}
		}
		return cmp.Compare(a.cand.Miner, b.cand.Miner)
	})

	maxProbes := s.cfg.Catalog.MaxOfferProbeRank
	if len(ranked) > maxProbes {
		ranked = ranked[:maxProbes]
	}
	out := make([]Candidate, 0, limit)
	for _, item := range ranked {
		if ctx.Err() != nil {
			break
		}
		probed, ok := s.probeCandidateOffer(ctx, item.cand, maxEscrowWei)
		if !ok {
			s.MarkBad(item.cand.Pubkey, "catalog offer probe failed")
			continue
		}
		out = append(out, probed)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *Selector) evalCatalogRecord(rec catalogMinerRecord, model string, requestedMaxTokens int, baseEscrowWei, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, sybil map[[32]byte]string) (Candidate, float64, int, bool) {
	if !strings.EqualFold(strings.TrimSpace(rec.Status), "ok") || !rec.Active {
		return Candidate{}, 0, 0, false
	}
	if !strings.EqualFold(strings.TrimSpace(rec.KeyBinding.Status), "bound") {
		return Candidate{}, 0, 0, false
	}
	if !strings.EqualFold(strings.TrimSpace(rec.Model), strings.TrimSpace(model)) {
		return Candidate{}, 0, 0, false
	}
	_, pub, err := DecodeSS58(rec.Account)
	if err != nil {
		return Candidate{}, 0, 0, false
	}
	if !s.isEligible(pub, seen, weights, sybil) {
		return Candidate{}, 0, 0, false
	}
	settled := 0
	failures := 0
	if rec.Reliability != nil {
		if s.cfg.Catalog.MustHaveZeroSlashes() && rec.Reliability.Slashes > 0 {
			return Candidate{}, 0, 0, false
		}
		settled = rec.Reliability.Settled
		failures = rec.Reliability.Timeouts + rec.Reliability.ForceOpenExpired + rec.Reliability.OfferOpenFailed
	}
	if settled < s.cfg.Catalog.MinSettled {
		return Candidate{}, 0, 0, false
	}
	minWei := big.NewInt(0)
	if rec.MinEscrow != nil && strings.TrimSpace(*rec.MinEscrow) != "" {
		parsed, err := ParseWeiString(*rec.MinEscrow)
		if err != nil {
			return Candidate{}, 0, 0, false
		}
		minWei = parsed
	}
	if minWei.Cmp(maxEscrowWei) > 0 {
		return Candidate{}, 0, 0, false
	}
	endpoint := ""
	for _, ep := range rec.Endpoints {
		epStatus := strings.ToLower(strings.TrimSpace(ep.Status))
		if epStatus != "" && epStatus != "ok" && epStatus != "up" && epStatus != "healthy" {
			continue
		}
		valid, err := ValidateEndpointURL(ep.Origin, s.cfg.Runner.AllowLoopbackMiners)
		if err != nil {
			continue
		}
		endpoint = valid
		break
	}
	if endpoint == "" {
		return Candidate{}, 0, 0, false
	}
	effWei := baseEscrowWei
	if minWei.Cmp(effWei) > 0 {
		effWei = minWei
	}
	effFLOP := math.Max(s.cfg.Session.EscrowFLOP, WeiToFLOPFloat(effWei))
	attempts := settled + failures
	successRate := 1.0
	if attempts > 0 {
		successRate = float64(settled) / float64(attempts)
	}
	ready := 1.0
	if rec.Uptime != nil && rec.Uptime.Ready24h > 0 {
		ready = rec.Uptime.Ready24h
	}
	priorityWeight := routingPriorityWeight(pub, weights)
	return Candidate{
		Miner:               strings.TrimSpace(rec.Account),
		Pubkey:              pub,
		Endpoint:            endpoint,
		Model:               model,
		ModelHash:           strings.TrimSpace(rec.ModelHash),
		MinEscrowWei:        minWei,
		EffectiveEscrowFLOP: effFLOP,
		MaxTokens:           clampPositiveTokens(requestedMaxTokens, 0, s.cfg.Session.MaxTokens),
		Source:              "catalog",
	}, successRate * ready * priorityWeight, settled, true
}

func (s *Selector) getCatalogMiners(ctx context.Context) ([]catalogMinerRecord, error) {
	ttl := time.Duration(s.cfg.Catalog.CacheTTLSeconds) * time.Second
	now := s.now()
	if ttl > 0 {
		s.mu.Lock()
		cached := s.catalog
		if cached != nil && now.Sub(cached.fetchedAt) < ttl {
			out := cached.miners
			s.mu.Unlock()
			return out, nil
		}
		s.mu.Unlock()
	}

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Catalog.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, s.cfg.Catalog.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", FlopBridgeUserAgent)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBodyBytes))
	if err != nil {
		return nil, err
	}
	var snap catalogSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return nil, fmt.Errorf("decode catalog snapshot: %w", err)
	}
	if ttl > 0 {
		s.mu.Lock()
		s.catalog = &cachedCatalog{fetchedAt: s.now(), miners: snap.Miners}
		s.mu.Unlock()
	}
	return snap.Miners, nil
}

type flexibleFloat float64

func (f *flexibleFloat) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		*f = flexibleFloat(v)
		return nil
	}
	var v float64
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*f = flexibleFloat(v)
	return nil
}

type flopMeshMinersEnvelope struct {
	UpdatedAt  string              `json:"updatedAt"`
	ReadyCount int                 `json:"readyCount"`
	Data       []flopMeshMinerItem `json:"data"`
}

type flopMeshMinerItem struct {
	Miner             string        `json:"miner"`
	Endpoint          string        `json:"endpoint"`
	Model             string        `json:"model"`
	Ready             bool          `json:"ready"`
	GasPaused         bool          `json:"gasPaused"`
	SignedOffer       bool          `json:"signed_offer"`
	CapacityFits      bool          `json:"capacity_fits"`
	CapacityFreeSlots int           `json:"capacity_free_slots"`
	MinEscrowFlop     flexibleFloat `json:"minEscrowFlop"`
	InProgress        int           `json:"in_progress"`
	LatencyMs         flexibleFloat `json:"latencyMs"`
}

type flopMeshNetworkMap struct {
	OK        bool   `json:"ok"`
	UpdatedAt string `json:"updatedAt"`
	Operators []struct {
		Operator        string  `json:"operator"`
		PrimarySybilCid *string `json:"primarySybilCid"`
		VOrganic        float64 `json:"vOrganic"`
		VSybilExcluded  float64 `json:"vSybilExcluded"`
		Miners          []struct {
			Miner          string  `json:"miner"`
			VOrganic       float64 `json:"vOrganic"`
			VSybilExcluded float64 `json:"vSybilExcluded"`
		} `json:"miners"`
	} `json:"operators"`
	ExcludedSybilOperators []struct {
		Operator   string `json:"operator"`
		IsSybil    bool   `json:"isSybil"`
		SampleSS58 string `json:"sampleSs58"`
	} `json:"excludedSybilOperators"`
	ClosedLoopClusters []struct {
		ClusterID  string `json:"clusterId"`
		SampleSS58 string `json:"sampleSs58"`
		TopMiners  []struct {
			Miner string `json:"miner"`
		} `json:"topMiners"`
	} `json:"closedLoopClusters"`
}

// buildSybilPubkeys extracts canonical [32]byte SS58 pubkeys from FLOPMesh network-map,
// mirroring coordinator/internal/flop/poller.go:BuildSybilExclusionSet.
// Never matches on unauthenticated operator name strings.
func buildSybilPubkeys(netMap *flopMeshNetworkMap) (map[[32]byte]string, error) {
	if netMap == nil || !netMap.OK {
		return nil, errors.New("network-map ok=false")
	}
	if len(netMap.ExcludedSybilOperators) == 0 && len(netMap.ClosedLoopClusters) == 0 && len(netMap.Operators) == 0 {
		return nil, errors.New("network-map empty payload")
	}
	out := make(map[[32]byte]string)
	addAddr := func(addr, reason string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		if _, pub, err := DecodeSS58(addr); err == nil {
			if _, exists := out[pub]; !exists {
				out[pub] = reason
			}
		}
	}
	for _, op := range netMap.ExcludedSybilOperators {
		if !op.IsSybil {
			continue
		}
		addAddr(op.SampleSS58, "excluded_sybil_operator")
	}
	for _, cl := range netMap.ClosedLoopClusters {
		reason := "closed_loop_cluster"
		if cid := strings.TrimSpace(cl.ClusterID); cid != "" {
			reason = "closed_loop_cluster:" + cid
		}
		addAddr(cl.SampleSS58, reason)
		for _, tm := range cl.TopMiners {
			addAddr(tm.Miner, reason)
		}
	}
	for _, op := range netMap.Operators {
		opAllSybil := op.PrimarySybilCid != nil && strings.TrimSpace(*op.PrimarySybilCid) != "" && op.VOrganic == 0 && op.VSybilExcluded > 0
		for _, m := range op.Miners {
			if opAllSybil || (m.VSybilExcluded > 0 && m.VOrganic == 0) {
				addAddr(m.Miner, "network_map_sybil_only")
			}
		}
	}
	return out, nil
}

func (s *Selector) cachedSybilLocked(now time.Time, ttl time.Duration) (map[[32]byte]string, bool) {
	cached := s.sybilMap
	if cached != nil && ((ttl > 0 && now.Sub(cached.fetchedAt) < ttl) || (!cached.retryAt.IsZero() && now.Before(cached.retryAt))) {
		if !cached.lastGoodAt.IsZero() && now.Sub(cached.lastGoodAt) <= maxSybilFallbackAge {
			return cached.pubkeys, true
		}
		return nil, true
	}
	return nil, false
}

func (s *Selector) lastGoodSybilFallback(now time.Time) map[[32]byte]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sybilMap != nil && !s.sybilMap.lastGoodAt.IsZero() && now.Sub(s.sybilMap.lastGoodAt) <= maxSybilFallbackAge {
		return s.sybilMap.pubkeys
	}
	return nil
}

func (s *Selector) getSybilPubkeys(ctx context.Context) map[[32]byte]string {
	if !s.cfg.FlopMesh.IsEnabled() {
		return nil
	}
	netMapURL := strings.TrimSpace(s.cfg.FlopMesh.NetworkMapURL)
	if netMapURL == "" {
		return nil
	}
	ttl := time.Duration(s.cfg.FlopMesh.NetworkMapTTLSecs) * time.Second

	s.mu.Lock()
	if out, ok := s.cachedSybilLocked(s.now(), ttl); ok {
		s.mu.Unlock()
		return out
	}
	s.mu.Unlock()

	// Single-flight refresh with non-blocking stale-while-revalidate: if a
	// refresh is already running and we have a non-expired fallback snapshot,
	// return it immediately instead of blocking hot routing requests.
	if !s.sybilFetchMu.TryLock() {
		if fb := s.lastGoodSybilFallback(s.now()); fb != nil {
			return fb
		}
		s.sybilFetchMu.Lock()
	}
	defer s.sybilFetchMu.Unlock()

	s.mu.Lock()
	if out, ok := s.cachedSybilLocked(s.now(), ttl); ok {
		s.mu.Unlock()
		return out
	}
	s.mu.Unlock()

	if ctx.Err() != nil {
		return s.lastGoodSybilFallback(s.now())
	}

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.FlopMesh.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, netMapURL, nil)
	if err != nil {
		return s.recordSybilFetchFailure(s.now())
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", FlopBridgeUserAgent)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return s.lastGoodSybilFallback(s.now())
		}
		return s.recordSybilFetchFailure(s.now())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return s.recordSybilFetchFailure(s.now())
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBodyBytes+1))
	if err != nil || len(body) > maxDiscoveryBodyBytes {
		return s.recordSybilFetchFailure(s.now())
	}
	var parsed flopMeshNetworkMap
	if err := json.Unmarshal(body, &parsed); err != nil {
		return s.recordSybilFetchFailure(s.now())
	}
	pubkeys, err := buildSybilPubkeys(&parsed)
	if err != nil {
		return s.recordSybilFetchFailure(s.now())
	}
	ts := s.now()
	s.mu.Lock()
	s.sybilMap = &cachedSybilMap{
		fetchedAt:  ts,
		lastGoodAt: ts,
		pubkeys:    pubkeys,
	}
	s.mu.Unlock()
	return pubkeys
}

func (s *Selector) recordSybilFetchFailure(now time.Time) map[[32]byte]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Bounded last-good fallback (1h max age); fail-open after expiry so outages never halt routing.
	if s.sybilMap != nil && !s.sybilMap.lastGoodAt.IsZero() && now.Sub(s.sybilMap.lastGoodAt) <= maxSybilFallbackAge {
		s.sybilMap = &cachedSybilMap{
			fetchedAt:  s.sybilMap.fetchedAt,
			lastGoodAt: s.sybilMap.lastGoodAt,
			retryAt:    now.Add(sybilRetryDelay),
			pubkeys:    s.sybilMap.pubkeys,
		}
		return s.sybilMap.pubkeys
	}
	s.sybilMap = &cachedSybilMap{
		retryAt: now.Add(sybilRetryDelay),
		pubkeys: nil,
	}
	return nil
}

func (s *Selector) getFlopMeshMiners(ctx context.Context) ([]flopMeshMinerItem, error) {
	ttl := time.Duration(s.cfg.FlopMesh.CacheTTLSeconds) * time.Second
	if ttl > 0 {
		s.mu.Lock()
		cached := s.flopMesh
		if cached != nil && s.now().Sub(cached.fetchedAt) < ttl {
			out := cached.miners
			s.mu.Unlock()
			return out, nil
		}
		s.mu.Unlock()
	}

	// Single-flight miners fetch so concurrent cold-cache requests do not each
	// buffer up to maxDiscoveryBodyBytes.
	s.flopMeshFetchMu.Lock()
	defer s.flopMeshFetchMu.Unlock()

	if ttl > 0 {
		s.mu.Lock()
		cached := s.flopMesh
		if cached != nil && s.now().Sub(cached.fetchedAt) < ttl {
			out := cached.miners
			s.mu.Unlock()
			return out, nil
		}
		s.mu.Unlock()
	}

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.FlopMesh.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, s.cfg.FlopMesh.MinersURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", FlopBridgeUserAgent)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("flopmesh miners HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxDiscoveryBodyBytes {
		return nil, fmt.Errorf("flopmesh miners response exceeds %d bytes", maxDiscoveryBodyBytes)
	}
	var snap flopMeshMinersEnvelope
	if err := json.Unmarshal(body, &snap); err != nil {
		return nil, fmt.Errorf("decode flopmesh miners: %w", err)
	}
	if ttl > 0 {
		s.mu.Lock()
		s.flopMesh = &cachedFlopMesh{fetchedAt: s.now(), miners: snap.Data}
		s.mu.Unlock()
	}
	return snap.Data, nil
}

func (s *Selector) selectFromFlopMesh(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, sybil map[[32]byte]string, limit int) ([]Candidate, error) {
	items, err := s.getFlopMeshMiners(ctx)
	if err != nil {
		return nil, err
	}
	type rankedMesh struct {
		cand       Candidate
		weight     float64
		minEscrow  float64
		inProgress int
		latencyMs  float64
	}
	localSeen := make(map[[32]byte]struct{}, len(items))
	var ranked []rankedMesh
	for _, item := range items {
		if !item.Ready || item.GasPaused || !item.SignedOffer || !item.CapacityFits || item.CapacityFreeSlots <= 0 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(item.Model), strings.TrimSpace(model)) {
			continue
		}
		minEscrow := float64(item.MinEscrowFlop)
		if math.IsNaN(minEscrow) || math.IsInf(minEscrow, 0) || minEscrow < 0 || minEscrow > s.cfg.Session.MaxEscrowFLOP {
			continue
		}
		_, pub, err := DecodeSS58(item.Miner)
		if err != nil {
			continue
		}
		if _, dup := localSeen[pub]; dup {
			continue
		}
		if !s.isEligible(pub, seen, weights, sybil) {
			continue
		}
		endpoint, err := ValidateEndpointURL(item.Endpoint, s.cfg.Runner.AllowLoopbackMiners)
		if err != nil {
			continue
		}
		minWei, err := FlopDecimalToWei(minEscrow)
		if err != nil || minWei.Cmp(maxEscrowWei) > 0 {
			continue
		}
		latency := float64(item.LatencyMs)
		if math.IsNaN(latency) || math.IsInf(latency, 0) || latency <= 0 {
			latency = math.MaxFloat64
		}
		localSeen[pub] = struct{}{}
		ranked = append(ranked, rankedMesh{
			cand: Candidate{
				Miner:               strings.TrimSpace(item.Miner),
				Pubkey:              pub,
				Endpoint:            endpoint,
				Model:               model,
				MinEscrowWei:        minWei,
				EffectiveEscrowFLOP: math.Max(s.cfg.Session.EscrowFLOP, minEscrow),
				MaxTokens:           clampPositiveTokens(requestedMaxTokens, 0, s.cfg.Session.MaxTokens),
				Source:              "flopmesh",
			},
			weight:     routingPriorityWeight(pub, weights),
			minEscrow:  minEscrow,
			inProgress: item.InProgress,
			latencyMs:  latency,
		})
	}
	slices.SortFunc(ranked, func(a, b rankedMesh) int {
		if c := cmp.Compare(b.weight, a.weight); c != 0 {
			return c
		}
		if c := cmp.Compare(a.minEscrow, b.minEscrow); c != 0 {
			return c
		}
		if c := cmp.Compare(a.inProgress, b.inProgress); c != 0 {
			return c
		}
		if c := cmp.Compare(a.latencyMs, b.latencyMs); c != 0 {
			return c
		}
		return cmp.Compare(a.cand.Miner, b.cand.Miner)
	})
	maxProbes := s.cfg.FlopMesh.MaxOfferProbeRank
	if len(ranked) > maxProbes {
		ranked = ranked[:maxProbes]
	}
	out := make([]Candidate, 0, limit)
	for _, item := range ranked {
		if ctx.Err() != nil {
			break
		}
		probed, ok := s.probeCandidateOffer(ctx, item.cand, maxEscrowWei)
		if !ok {
			s.MarkBad(item.cand.Pubkey, "flopmesh offer probe failed")
			continue
		}
		out = append(out, probed)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *Selector) selectFromStatic(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, sybil map[[32]byte]string, limit int) []Candidate {
	type weightedStatic struct {
		cfg    StaticMinerConfig
		pub    [32]byte
		ep     string
		weight float64
	}
	var eligible []weightedStatic
	for _, sm := range s.cfg.StaticMiners {
		if len(sm.Models) > 0 && !slices.ContainsFunc(sm.Models, func(m string) bool {
			return strings.EqualFold(strings.TrimSpace(m), strings.TrimSpace(model))
		}) {
			continue
		}
		_, pub, err := DecodeSS58(sm.Miner)
		if err != nil || !s.isEligible(pub, seen, weights, sybil) {
			continue
		}
		endpoint, err := ValidateEndpointURL(sm.Endpoint, s.cfg.Runner.AllowLoopbackMiners)
		if err != nil {
			continue
		}
		eligible = append(eligible, weightedStatic{
			cfg:    sm,
			pub:    pub,
			ep:     endpoint,
			weight: routingPriorityWeight(pub, weights),
		})
	}
	if len(weights) > 0 && len(eligible) > 1 {
		slices.SortStableFunc(eligible, func(a, b weightedStatic) int {
			return cmp.Compare(b.weight, a.weight)
		})
	}
	out := make([]Candidate, 0, limit)
	for _, item := range eligible {
		if ctx.Err() != nil || len(out) >= limit {
			break
		}
		cand := Candidate{
			Miner:               strings.TrimSpace(item.cfg.Miner),
			Pubkey:              item.pub,
			Endpoint:            item.ep,
			Model:               model,
			EffectiveEscrowFLOP: s.cfg.Session.EscrowFLOP,
			MaxTokens:           clampPositiveTokens(requestedMaxTokens, 0, s.cfg.Session.MaxTokens),
			Source:              "static",
		}
		probed, ok := s.probeCandidateOffer(ctx, cand, maxEscrowWei)
		if !ok {
			s.MarkBad(item.pub, "static offer probe failed")
			continue
		}
		out = append(out, probed)
	}
	return out
}

type sessionOfferEnvelope struct {
	Offer *struct {
		Model     string `json:"model"`
		MinEscrow string `json:"minEscrow"`
		MaxTokens int    `json:"maxTokens"`
	} `json:"offer"`
	MinerSignature string `json:"minerSignature"`
}

type mailboxOffersEnvelope struct {
	Data []mailboxOfferRow `json:"data"`
}

type mailboxOfferRow struct {
	Offer          json.RawMessage `json:"offer"`
	MinerSignature string          `json:"minerSignature"`
	OnChainFacts   *struct {
		Active      *bool `json:"active"`
		Blacklisted bool  `json:"blacklisted"`
	} `json:"onChainFacts"`
}

type unsignedIntString string

func (u *unsignedIntString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*u = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		if !isAllASCIIDigits(s) {
			return fmt.Errorf("invalid unsigned integer string %q", s)
		}
		*u = unsignedIntString(s)
		return nil
	}
	if !isAllASCIIDigits(string(trimmed)) {
		return fmt.Errorf("invalid unsigned integer literal %q", string(trimmed))
	}
	*u = unsignedIntString(trimmed)
	return nil
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexBytes(s string, byteLen int) bool {
	if byteLen < 0 || !strings.HasPrefix(s, "0x") || len(s) != 2+byteLen*2 {
		return false
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

type mailboxOfferPayload struct {
	Miner         string            `json:"miner"`
	Model         string            `json:"model"`
	ModelHash     string            `json:"modelHash"`
	EnclaveKey    string            `json:"enclaveKey"`
	MinEscrow     unsignedIntString `json:"minEscrow"`
	MaxDuration   unsignedIntString `json:"maxDuration"`
	Expiry        unsignedIntString `json:"expiry"`
	Nonce         unsignedIntString `json:"nonce"`
	Precision     int               `json:"precision"`
	MaxTurns      int               `json:"maxTurns"`
	ReattestEvery int               `json:"reattestEvery"`
	CapacityHint  int               `json:"capacityHint"`
	MaxTokens     int               `json:"maxTokens"`
	Forward       json.RawMessage   `json:"forward"`
}

type validatedMailboxOffer struct {
	offerRaw       json.RawMessage
	minerSignature string
	minEscrowWei   *big.Int
	expiry         *big.Int
	maxTurns       int
	maxTokens      int
}

func (s *Selector) probeCandidateOffer(ctx context.Context, cand Candidate, maxEscrowWei *big.Int) (Candidate, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Session.OfferProbeTimeoutSecs)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, cand.Endpoint+"/session/offer", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return Candidate{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return Candidate{}, false
	}
	if resp.StatusCode == http.StatusServiceUnavailable && strings.TrimSpace(s.cfg.Session.OfferIndexerURL) != "" {
		_ = resp.Body.Close()
		return s.probeMailboxOffer(probeCtx, cand, maxEscrowWei)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Candidate{}, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOfferBodyBytes))
	if err != nil {
		return Candidate{}, false
	}
	var parsed sessionOfferEnvelope
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Offer == nil {
		return Candidate{}, false
	}
	if parsed.Offer.Model != "" && !strings.EqualFold(strings.TrimSpace(parsed.Offer.Model), strings.TrimSpace(cand.Model)) {
		return Candidate{}, false
	}
	if strings.TrimSpace(parsed.Offer.MinEscrow) != "" {
		offerWei, err := ParseWeiString(parsed.Offer.MinEscrow)
		if err != nil || offerWei.Cmp(maxEscrowWei) > 0 {
			return Candidate{}, false
		}
		cand.MinEscrowWei = offerWei
		offerFLOP := WeiToFLOPFloat(offerWei)
		if offerFLOP > cand.EffectiveEscrowFLOP {
			cand.EffectiveEscrowFLOP = offerFLOP
		}
	}
	if parsed.Offer.MaxTokens > 0 && parsed.Offer.MaxTokens < cand.MaxTokens {
		cand.MaxTokens = parsed.Offer.MaxTokens
	}
	cand.SignedOffer = json.RawMessage(bytes.Clone(body))
	return cand, true
}

func (s *Selector) probeMailboxOffer(ctx context.Context, cand Candidate, maxEscrowWei *big.Int) (Candidate, bool) {
	baseURL := strings.TrimSpace(s.cfg.Session.OfferIndexerURL)
	if baseURL == "" {
		return Candidate{}, false
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return Candidate{}, false
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/session-offers"
	q := url.Values{}
	q.Set("miner", cand.Miner)
	q.Set("limit", "10")
	q.Set("lease", "1")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Candidate{}, false
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", FlopBridgeUserAgent)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return Candidate{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Candidate{}, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOfferBodyBytes+1))
	if err != nil || len(body) > maxOfferBodyBytes {
		return Candidate{}, false
	}
	var env mailboxOffersEnvelope
	if err := json.Unmarshal(body, &env); err != nil || len(env.Data) == 0 {
		return Candidate{}, false
	}

	serverLeased := strings.EqualFold(strings.TrimSpace(resp.Header.Get("X-Flop-Offer-Lease")), "leased")
	var best *validatedMailboxOffer
	for _, row := range env.Data {
		candOffer, ok := validateMailboxOfferRow(row, cand, maxEscrowWei)
		if !ok {
			continue
		}
		if serverLeased {
			copied := candOffer
			best = &copied
			break
		}
		if best == nil || isBetterMailboxOffer(candOffer, *best, s.cfg.Session.Pool.Enabled) {
			copied := candOffer
			best = &copied
		}
	}
	if best == nil {
		return Candidate{}, false
	}

	cleanEnvelope, err := json.Marshal(struct {
		Offer          json.RawMessage `json:"offer"`
		MinerSignature string          `json:"minerSignature"`
	}{
		Offer:          best.offerRaw,
		MinerSignature: best.minerSignature,
	})
	if err != nil {
		return Candidate{}, false
	}
	cand.MinEscrowWei = best.minEscrowWei
	if offerFLOP := WeiToFLOPFloat(best.minEscrowWei); offerFLOP > cand.EffectiveEscrowFLOP {
		cand.EffectiveEscrowFLOP = offerFLOP
	}
	if best.maxTokens > 0 && best.maxTokens < cand.MaxTokens {
		cand.MaxTokens = best.maxTokens
	}
	cand.SignedOffer = json.RawMessage(cleanEnvelope)
	return cand, true
}

// validateMailboxOfferRow performs stateless pre-flight validation on a single
// mailbox indexer row. Because Selector holds no Substrate RPC client, offer
// fields that depend on live chain state — block-height expiry (`offer.expiry > block`),
// `feeProfile`, `usedOfferNonces`, exact `modelHash` when the discovery source
// omitted it, and cryptographic sr25519 verification of `minerSignature` against
// `sessionOfferMessage(genesisHash, offer)` — are enforced downstream by the
// Node runner (@flop-labs/sdk / bounded_runtime.mjs) and on-chain before any
// funds are escrowed.
func validateMailboxOfferRow(row mailboxOfferRow, cand Candidate, maxEscrowWei *big.Int) (validatedMailboxOffer, bool) {
	offerTrimmed := bytes.TrimSpace(row.Offer)
	if len(offerTrimmed) == 0 || offerTrimmed[0] != '{' {
		return validatedMailboxOffer{}, false
	}
	if !isHexBytes(row.MinerSignature, 64) {
		return validatedMailboxOffer{}, false
	}
	if row.OnChainFacts != nil && (row.OnChainFacts.Blacklisted || (row.OnChainFacts.Active != nil && !*row.OnChainFacts.Active)) {
		return validatedMailboxOffer{}, false
	}
	var parsed mailboxOfferPayload
	if err := json.Unmarshal(offerTrimmed, &parsed); err != nil {
		return validatedMailboxOffer{}, false
	}
	if fwd := bytes.TrimSpace(parsed.Forward); len(fwd) > 0 && !bytes.Equal(fwd, []byte("null")) && !bytes.Equal(fwd, []byte("false")) {
		return validatedMailboxOffer{}, false
	}
	_, offerPub, err := DecodeSS58(parsed.Miner)
	if err != nil || offerPub != cand.Pubkey {
		return validatedMailboxOffer{}, false
	}
	if !isHexBytes(parsed.ModelHash, 32) || !isHexBytes(parsed.EnclaveKey, 32) {
		return validatedMailboxOffer{}, false
	}
	if strings.TrimSpace(cand.ModelHash) != "" {
		if !strings.EqualFold(strings.TrimSpace(parsed.ModelHash), strings.TrimSpace(cand.ModelHash)) {
			return validatedMailboxOffer{}, false
		}
		if parsed.Model != "" && !strings.EqualFold(strings.TrimSpace(parsed.Model), strings.TrimSpace(cand.Model)) {
			return validatedMailboxOffer{}, false
		}
	} else if parsed.Model == "" || !strings.EqualFold(strings.TrimSpace(parsed.Model), strings.TrimSpace(cand.Model)) {
		return validatedMailboxOffer{}, false
	}
	if parsed.MaxTurns < 1 || parsed.Precision < 0 || parsed.ReattestEvery < 0 || parsed.CapacityHint < 0 {
		return validatedMailboxOffer{}, false
	}
	minEscrowWei, err := ParseWeiString(string(parsed.MinEscrow))
	if err != nil || minEscrowWei.Cmp(maxEscrowWei) > 0 {
		return validatedMailboxOffer{}, false
	}
	maxDuration, err := ParseWeiString(string(parsed.MaxDuration))
	if err != nil || maxDuration.Sign() <= 0 {
		return validatedMailboxOffer{}, false
	}
	expiry, err := ParseWeiString(string(parsed.Expiry))
	if err != nil || expiry.Sign() <= 0 {
		return validatedMailboxOffer{}, false
	}
	if _, err := ParseWeiString(string(parsed.Nonce)); err != nil {
		return validatedMailboxOffer{}, false
	}
	return validatedMailboxOffer{
		offerRaw:       json.RawMessage(bytes.Clone(offerTrimmed)),
		minerSignature: row.MinerSignature,
		minEscrowWei:   minEscrowWei,
		expiry:         expiry,
		maxTurns:       parsed.MaxTurns,
		maxTokens:      parsed.MaxTokens,
	}, true
}

func isBetterMailboxOffer(a, b validatedMailboxOffer, preferMultiTurn bool) bool {
	if preferMultiTurn {
		aMulti := a.maxTurns > 1
		bMulti := b.maxTurns > 1
		if aMulti != bMulti {
			return aMulti
		}
	}
	if c := a.minEscrowWei.Cmp(b.minEscrowWei); c != 0 {
		return c < 0
	}
	if a.maxTurns != b.maxTurns {
		return a.maxTurns > b.maxTurns
	}
	return a.expiry.Cmp(b.expiry) > 0
}

func clampPositiveTokens(requested, upstreamCap, configCap int) int {
	limit := configCap
	if limit <= 0 {
		limit = 2048
	}
	if upstreamCap > 0 && upstreamCap < limit {
		limit = upstreamCap
	}
	if requested > 0 && requested < limit {
		return requested
	}
	return limit
}

var ErrNoHealthyMiner = errors.New("no healthy FLOP miners available")
