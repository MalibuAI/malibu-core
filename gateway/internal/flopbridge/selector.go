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
	maxDiscoveryBodyBytes    = 8 << 20 // 8 MiB snapshot cap
	maxOfferBodyBytes        = 256 << 10
	maxWeightsBodyBytes      = 2 << 20
	routingWeightsTTL        = 60 * time.Second
	routingWeightsRetryDelay = 10 * time.Second
	routingWeightsTimeout    = 3 * time.Second
)

// Candidate represents a verified, eligible FLOP miner ready for a session.
type Candidate struct {
	Miner               string
	Pubkey              [32]byte
	Endpoint            string
	Model               string
	MinEscrowWei        *big.Int
	EffectiveEscrowFLOP float64
	MaxTokens           int
	Source              string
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

// Selector discovers, filters, ranks, and liveness-checks FLOP miners using
// TensorMesh picker, Firstset catalog snapshots, and static fallbacks.
type Selector struct {
	cfg               Config
	excludedPubkeys   map[[32]byte]struct{}
	httpClient        *http.Client
	weightsHTTPClient *http.Client
	now               func() time.Time

	mu        sync.Mutex
	badMiners map[[32]byte]badMinerEntry
	catalog   *cachedCatalog
	weights   *cachedRoutingWeights
}

// NewSelector constructs a miner selector from a validated Config.
func NewSelector(cfg Config, httpClient *http.Client) (*Selector, error) {
	excluded, err := cfg.ExcludedPubkeys()
	if err != nil {
		return nil, err
	}
	weightsClient := httpClient
	if httpClient == nil {
		timeout := time.Duration(max(cfg.Catalog.TimeoutSeconds, cfg.Picker.TimeoutSeconds)) * time.Second
		httpClient = NewSafeHTTPClient(timeout, cfg.Runner.AllowLoopbackMiners)
		allowLoopbackWeights := cfg.Runner.AllowLoopbackMiners || isLoopbackEndpointURL(cfg.RoutingWeightsURL)
		weightsClient = NewSafeHTTPClient(routingWeightsTimeout, allowLoopbackWeights)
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

func (s *Selector) isEligible(pub [32]byte, attempted map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo) bool {
	if _, excluded := s.excludedPubkeys[pub]; excluded {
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
	selected := make([]Candidate, 0, limit)
	seenInCall := make(map[[32]byte]struct{})
	for k := range attempted {
		seenInCall[k] = struct{}{}
	}

	hasPrioritized := false
	if s.cfg.Picker.IsEnabled() {
		if cand, ok := s.pickCandidate(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights); ok {
			selected = append(selected, cand)
			seenInCall[cand.Pubkey] = struct{}{}
			if routingPriorityWeight(cand.Pubkey, weights) > 1.0 {
				hasPrioritized = true
			}
			if len(selected) >= limit && (len(weights) == 0 || hasPrioritized || !s.cfg.Catalog.IsEnabled()) {
				return selected, nil
			}
		}
	}

	if s.cfg.Catalog.IsEnabled() && strings.TrimSpace(s.cfg.Catalog.PickURL) != "" {
		need := limit - len(selected)
		if need < 1 {
			need = 1
		}
		fromPick, err := s.selectFromFirstsetPick(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, need)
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

	if s.cfg.Catalog.IsEnabled() && (len(selected) < limit || (len(weights) > 0 && !hasPrioritized)) {
		need := limit - len(selected)
		if need < 1 {
			need = 1
		}
		fromCat, err := s.selectFromCatalog(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, need)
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
		fromStatic := s.selectFromStatic(ctx, model, requestedMaxTokens, maxEscrowWei, seenInCall, weights, limit-len(selected))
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

func (s *Selector) pickCandidate(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo) (Candidate, bool) {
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
	if !s.isEligible(pub, seen, weights) {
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

func (s *Selector) selectFromFirstsetPick(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, limit int) ([]Candidate, error) {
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
		if !s.isEligible(pub, seen, weights) {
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

func (s *Selector) selectFromCatalog(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, limit int) ([]Candidate, error) {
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
		cand, score, settled, ok := s.evalCatalogRecord(rec, model, requestedMaxTokens, baseEscrowWei, maxEscrowWei, seen, weights)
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

func (s *Selector) evalCatalogRecord(rec catalogMinerRecord, model string, requestedMaxTokens int, baseEscrowWei, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo) (Candidate, float64, int, bool) {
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
	if !s.isEligible(pub, seen, weights) {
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

func (s *Selector) selectFromStatic(ctx context.Context, model string, requestedMaxTokens int, maxEscrowWei *big.Int, seen map[[32]byte]struct{}, weights map[[32]byte]routingWeightInfo, limit int) []Candidate {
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
		if err != nil || !s.isEligible(pub, seen, weights) {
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
	return cand, true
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
