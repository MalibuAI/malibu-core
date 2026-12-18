package router

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Public unauthenticated buyer-host feeds (issue #1004). These are
// already served on coordinator.malibu.tech / stats.malibu.tech; the
// buyer API host must mount the same GET paths so SDKs using
// base_url=https://api.malibu.tech/v1 can read prices and pool snapshot.
const (
	// Match coordinator signed-feed contracts in
	// coordinator/internal/buyer/autotune_feeds.go
	// (maxAutotuneFeedBytes / maxAutotuneSidecarBytes). A valid
	// rate-card between 1 MiB and 4 MiB must pass through api.malibu.tech.
	publicRateCardMaxBytes       = 4 << 20
	publicRateCardSigMaxBytes    = 16 << 10
	publicStatsMaxBytes          = 1 << 20
	publicUpstreamTimeout        = 10 * time.Second
	publicStatsCacheTTL          = 30 * time.Second
	publicRateCardCacheTTL       = 5 * time.Minute
	publicRateCardMergedCacheTTL = 60 * time.Second
	// publicRateCardMergedFailureTTL bounds how often a failing coordinator
	// is asked for the merged view.
	publicRateCardMergedFailureTTL = 5 * time.Second
	publicStatsRPM                 = 60
)

const (
	publicRateCardPath    = "/v1/rate-card"
	publicRateCardSigPath = "/v1/rate-card.sig"
	// publicRateCardMergedKey is the cache key (and upstream path plus fixed
	// query) of the coordinator's merged view: the signed rows plus
	// billing.routed_rate_card rows. Only this constant query is ever sent;
	// client query strings are never forwarded.
	publicRateCardMergedKey           = "/v1/rate-card?include_routed=1"
	publicRateCardMergedQuery         = "include_routed=1"
	publicStatsPath                   = "/v1/stats/overview"
	publicStatsRoutabilityPath        = "/v1/stats/routability"
	publicStatsModelsPath             = "/v1/stats/models"
	publicStatsProvidersPath          = "/v1/stats/providers"
	publicStatsGenesisLeaderboardPath = "/v1/stats/genesis-leaderboard"
	publicStatsFlopLeaderboardPath    = "/v1/stats/flop-leaderboard"
)

var errInvalidPublicUpstream = errors.New("invalid public upstream")

var publicUpstreamHeaderAllowlist = []string{
	"Content-Type",
	"Cache-Control",
	"ETag",
	"Last-Modified",
	"Expires",
	"Retry-After",
	"Allow",
	"Vary",
	"X-Stats-Generated-At",
}

var publicUpstreamAllowedHeaders = func() map[string]bool {
	allowed := make(map[string]bool, len(publicUpstreamHeaderAllowlist))
	for _, name := range publicUpstreamHeaderAllowlist {
		allowed[http.CanonicalHeaderKey(name)] = true
	}
	return allowed
}()

type publicFeedCacheEntry struct {
	expiresAt time.Time
	status    int
	header    http.Header
	body      []byte
}

type publicFeedFetch struct {
	status       int
	header       http.Header
	body         []byte
	transportErr bool
	gatewayErr   bool
}

func isPublicStatsPath(path string) bool {
	switch path {
	case publicStatsPath, publicStatsRoutabilityPath, publicStatsModelsPath, publicStatsProvidersPath, publicStatsGenesisLeaderboardPath, publicStatsFlopLeaderboardPath, "/v1/network-stats":
		return true
	default:
		return false
	}
}

func isRateCardPairPath(path string) bool {
	return path == publicRateCardPath || path == publicRateCardSigPath
}

func publicFeedMaxBytes(upstreamPath string) int64 {
	switch upstreamPath {
	case publicRateCardPath, publicRateCardMergedKey:
		return publicRateCardMaxBytes
	case publicRateCardSigPath:
		return publicRateCardSigMaxBytes
	default:
		return publicStatsMaxBytes
	}
}

func publicFeedCacheTTL(upstreamPath string) time.Duration {
	if isPublicStatsPath(upstreamPath) {
		return publicStatsCacheTTL
	}
	if upstreamPath == publicRateCardMergedKey {
		// The routed rows reload on SIGHUP without a catalog release, so the
		// merged view is held for less time than the signed pair.
		return publicRateCardMergedCacheTTL
	}
	return publicRateCardCacheTTL
}

const maxRateCardModelQueryBytes = 256

func (s *Server) handlePublicRateCard(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		modelQuery := strings.TrimSpace(r.URL.Query().Get("model"))
		expandRaw := strings.TrimSpace(r.URL.Query().Get("expand_aliases"))
		expandAliases := expandRaw == "1" || strings.EqualFold(expandRaw, "true")
		if modelQuery != "" || expandAliases {
			s.serveDerivedRateCardView(w, r, modelQuery, expandAliases)
			return
		}
		includeRaw := strings.TrimSpace(r.URL.Query().Get("include_routed"))
		if includeRaw == "1" || strings.EqualFold(includeRaw, "true") {
			s.serveMergedRateCard(w, r)
			return
		}
	}
	s.proxyPublicUpstream(w, r, s.coordinatorBuyerURL(), publicRateCardPath, "coordinator_rate_card_error", "Coordinator rate-card error")
}

func (s *Server) fetchAndStoreRateCardPair(ctx context.Context, r *http.Request, baseURL, requestedPath string, allowIfNoneMatch bool) (bodyFetch, sigFetch publicFeedFetch) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		bodyFetch = s.fetchPublicFeed(ctx, r, baseURL, publicRateCardPath, allowIfNoneMatch && requestedPath == publicRateCardPath)
	}()
	go func() {
		defer wg.Done()
		sigFetch = s.fetchPublicFeed(ctx, r, baseURL, publicRateCardSigPath, allowIfNoneMatch && requestedPath == publicRateCardSigPath)
	}()
	wg.Wait()
	if bodyFetch.status == http.StatusOK && !bodyFetch.transportErr && !bodyFetch.gatewayErr &&
		sigFetch.status == http.StatusOK && !sigFetch.transportErr && !sigFetch.gatewayErr {
		s.storeRateCardPair(bodyFetch, sigFetch)
	}
	return bodyFetch, sigFetch
}

// resolveRateCardBody returns the coordinator's merged rate card (signed rows
// plus billing.routed_rate_card rows) that every gateway price lookup reads:
// the ?model= and ?expand_aliases views, fallback price ranking and discovery
// price parity. A coordinator without routed rows (or one that predates
// include_routed) answers with the signed bytes, so the result is never
// narrower than the signed card. The unfiltered /v1/rate-card keeps serving
// the signed bytes paired with /v1/rate-card.sig.
//
// Concurrent misses share one upstream fetch, run detached from any single
// request so a disconnecting client cannot cancel it for the others; each
// waiter stops waiting when its own request ends. A failed fetch is shared
// with its waiters and remembered for publicRateCardMergedFailureTTL, so a
// slow or failing coordinator costs at most one fetch per window instead of
// one per waiter. On failure the signed body is used when it is fresh in the
// cache; on a cold cache the shared fetch first fetches the signed pair once
// (never narrower than before this view existed). The signed body is never
// stored under the merged key.
func (s *Server) resolveRateCardBody(r *http.Request) (http.Header, []byte, bool, publicFeedFetch) {
	if cached, ok := s.lookupPublicFeed(publicRateCardMergedKey); ok {
		return cached.header, cached.body, true, publicFeedFetch{}
	}
	flight := s.mergedRateCardFlight(r)
	select {
	case <-flight.done:
	case <-r.Context().Done():
		return nil, nil, false, publicFeedFetch{transportErr: true}
	}
	fetched := flight.fetched
	if fetched.transportErr || fetched.gatewayErr || fetched.status != http.StatusOK {
		if signed, ok := s.lookupPublicFeed(publicRateCardPath); ok {
			return signed.header, signed.body, true, publicFeedFetch{}
		}
		return fetched.header, fetched.body, false, fetched
	}
	return fetched.header, fetched.body, true, fetched
}

// mergedRateCardFetch is one shared upstream fetch of the merged view.
type mergedRateCardFetch struct {
	done     chan struct{}
	fetched  publicFeedFetch
	finished time.Time
}

// mergedRateCardFlight returns the in-flight fetch, a recent failed one, or
// starts a new fetch.
func (s *Server) mergedRateCardFlight(r *http.Request) *mergedRateCardFetch {
	s.rateCardMergedFetchMu.Lock()
	defer s.rateCardMergedFetchMu.Unlock()
	if f := s.rateCardMergedFetch; f != nil {
		select {
		case <-f.done:
			if s.now().Sub(f.finished) < publicRateCardMergedFailureTTL {
				return f // a recent failure (successes are served from the cache)
			}
		default:
			return f // in flight
		}
	}
	f := &mergedRateCardFetch{done: make(chan struct{})}
	s.rateCardMergedFetch = f
	// The fetch reads only a private copy of the request, never r itself.
	req := r.Clone(context.Background())
	baseURL := s.coordinatorBuyerURL()
	go func() {
		var fetched publicFeedFetch
		published := false
		// A panic here is outside every handler's recovery: record a gateway
		// error for the waiters instead of taking the process down.
		defer func() {
			if rec := recover(); rec != nil && !published {
				slog.Error("merged rate-card fetch panicked", "panic", rec)
				// The lock is never held across a call that can panic, so
				// taking it here cannot deadlock; time.Now avoids a clock
				// hook that may itself have panicked.
				s.rateCardMergedFetchMu.Lock()
				f.fetched = publicFeedFetch{gatewayErr: true, status: http.StatusBadGateway}
				f.finished = time.Now()
				s.rateCardMergedFetchMu.Unlock()
				close(f.done)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), publicUpstreamTimeout)
		defer cancel()
		fetched = s.fetchPublicFeed(ctx, req, baseURL, publicRateCardMergedKey, false)
		ok := !fetched.transportErr && !fetched.gatewayErr && fetched.status == http.StatusOK
		if ok {
			s.storePublicFeed(publicRateCardMergedKey, fetched.status, fetched.header, fetched.body)
		} else if _, warm := s.lookupPublicFeed(publicRateCardPath); !warm {
			// Cold cache: fetch the signed pair once, here, so every waiter
			// can fall back to it (as price lookups did before the merged
			// view) without each sending its own request.
			signedCtx, signedCancel := context.WithTimeout(context.Background(), publicUpstreamTimeout)
			s.fetchAndStoreRateCardPair(signedCtx, req, baseURL, publicRateCardPath, false)
			signedCancel()
		}
		finished := s.now()
		s.rateCardMergedFetchMu.Lock()
		f.fetched = fetched
		f.finished = finished
		if ok && s.rateCardMergedFetch == f {
			s.rateCardMergedFetch = nil
		}
		published = true
		s.rateCardMergedFetchMu.Unlock()
		close(f.done)
	}()
	return f
}

// mergedRateCardHeaders sets the client cache headers for a derived merged-view
// response (?expand_aliases): no-store plus the unsigned marker when the
// coordinator merged routed rows, else the derived-view default.
func mergedRateCardHeaders(w http.ResponseWriter, upstream http.Header) {
	if strings.EqualFold(strings.TrimSpace(upstream.Get("X-Malibu-Rate-Card-Merged")), "routed") {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Malibu-Rate-Card-Merged", "routed")
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
}

// signedRateCardIndex is the signed card's version and row keys, so a
// ?model= answer for a signed row reports the signed version (as the
// coordinator's own ?model= does) and a routed row is marked unsigned.
type signedRateCardIndex struct {
	hash    [32]byte
	version string
	keys    map[string]bool
}

func (s *Server) signedRateCardIndexFor(r *http.Request) (*signedRateCardIndex, bool) {
	var body []byte
	if cached, ok := s.lookupPublicFeed(publicRateCardPath); ok {
		body = cached.body
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), publicUpstreamTimeout)
		defer cancel()
		bodyFetch, _ := s.fetchAndStoreRateCardPair(ctx, r, s.coordinatorBuyerURL(), publicRateCardPath, false)
		if bodyFetch.transportErr || bodyFetch.gatewayErr || bodyFetch.status != http.StatusOK {
			return nil, false
		}
		body = bodyFetch.body
	}
	sum := sha256.Sum256(body)
	s.rateCardSignedIndexMu.Lock()
	cached := s.rateCardSignedIndex
	s.rateCardSignedIndexMu.Unlock()
	if cached != nil && cached.hash == sum {
		return cached, true
	}
	var doc publicRateCardDoc
	if err := json.Unmarshal(body, &doc); err != nil || doc.Rows == nil {
		return nil, false
	}
	built := &signedRateCardIndex{hash: sum, version: doc.Version, keys: make(map[string]bool, len(doc.Rows))}
	for k := range doc.Rows {
		built.keys[k] = true
	}
	s.rateCardSignedIndexMu.Lock()
	s.rateCardSignedIndex = built
	s.rateCardSignedIndexMu.Unlock()
	return built, true
}

// serveMergedRateCard answers /v1/rate-card?include_routed=1 with the
// coordinator's merged view. Its bytes are not covered by /v1/rate-card.sig.
func (s *Server) serveMergedRateCard(w http.ResponseWriter, r *http.Request) {
	if !s.admitPublicStatsFeed(w, r, publicRateCardMergedKey) {
		return
	}
	header, body, ok, fetch := s.resolveRateCardBody(r)
	if !ok && r.Context().Err() != nil {
		return // the client went away; not a coordinator error
	}
	if !ok {
		s.writeFetchedPublicFeed(w, r, fetch, "coordinator_rate_card_error", "Coordinator rate-card error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.EqualFold(strings.TrimSpace(header.Get("X-Malibu-Rate-Card-Merged")), "routed") {
		// The full merged view is the same for every caller and is already
		// held here for up to 60 s, so shared caches may hold it for 60 s
		// too. A no-store answer would send every page view through a site's
		// rewrite proxy to this gateway, where all of them share one per-IP
		// bucket.
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("X-Malibu-Rate-Card-Merged", "routed")
		// Append, so a CORS Vary: Origin stays; also name Origin when the
		// CORS layer did not (a request without Origin), so a shared cache
		// never answers a browser with a copy stored without CORS headers.
		addVaryToken(w.Header(), "Accept-Encoding")
		addVaryToken(w.Header(), "Origin")
	} else {
		// A signed body served under the merged URL (fallback after a failed
		// merged fetch, or a coordinator that ignored include_routed) is
		// never stored in shared caches under the merged URL.
		w.Header().Set("Cache-Control", "private, max-age=60")
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

type publicRateCardDoc struct {
	Version              string                     `json:"version"`
	PolicyVersion        string                     `json:"policy_version"`
	GeneratedAt          string                     `json:"generated_at"`
	USDPerMillionCredits json.RawMessage            `json:"usd_per_million_credits,omitempty"`
	Rows                 map[string]json.RawMessage `json:"rows"`
}

type publicRateCardIndexedRow struct {
	key string
	row json.RawMessage
}

type publicRateCardDerivedCache struct {
	hash          [32]byte
	routerState   *routerBackendState
	doc           publicRateCardDoc
	exact         map[string]json.RawMessage
	lower         map[string]publicRateCardIndexedRow
	norm          map[string]publicRateCardIndexedRow
	defaultRow    *publicRateCardIndexedRow
	expandedBytes []byte
}

func (s *Server) derivedRateCardCache(rawBody []byte) (*publicRateCardDerivedCache, bool) {
	sum := sha256.Sum256(rawBody)
	var curRouterState *routerBackendState
	if s.routerBackend != nil {
		curRouterState = s.routerBackend.currentState()
	}
	s.rateCardDerivedMu.Lock()
	cached := s.rateCardDerived
	s.rateCardDerivedMu.Unlock()
	if cached != nil && cached.hash == sum && cached.routerState == curRouterState {
		return cached, true
	}

	var doc publicRateCardDoc
	if err := json.Unmarshal(rawBody, &doc); err != nil || doc.Rows == nil {
		return nil, false
	}

	keys := make([]string, 0, len(doc.Rows))
	for k := range doc.Rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	built := &publicRateCardDerivedCache{
		hash:        sum,
		routerState: curRouterState,
		doc:         doc,
		exact:       make(map[string]json.RawMessage, len(doc.Rows)),
		lower:       make(map[string]publicRateCardIndexedRow, len(doc.Rows)),
		norm:        make(map[string]publicRateCardIndexedRow, len(doc.Rows)),
	}
	for _, k := range keys {
		row := doc.Rows[k]
		if strings.EqualFold(k, "default") {
			if built.defaultRow == nil || k == "default" {
				entry := publicRateCardIndexedRow{key: k, row: row}
				built.defaultRow = &entry
			}
			continue
		}
		built.exact[k] = row
		lk := strings.ToLower(k)
		if _, exists := built.lower[lk]; !exists {
			built.lower[lk] = publicRateCardIndexedRow{key: k, row: row}
		}
		if nk := config.NormalizeModelKey(k); nk != "" && !strings.EqualFold(nk, "default") {
			if _, exists := built.norm[nk]; !exists {
				built.norm[nk] = publicRateCardIndexedRow{key: k, row: row}
			}
		}
	}

	expandedRows := make(map[string]json.RawMessage, len(doc.Rows))
	for k, v := range doc.Rows {
		expandedRows[k] = v
	}
	if curRouterState != nil {
		for _, m := range curRouterState.ordered {
			_, row, ok := s.lookupPublicRateCardRowCached(built, m.ID)
			if !ok {
				continue
			}
			aliases := make([]string, 0, 1+len(m.Aliases)+4)
			aliases = append(aliases, m.ID)
			aliases = append(aliases, m.Aliases...)
			aliases = append(aliases, config.ModelAliases(m.ID, m.Aliases...)...)
			for _, alias := range aliases {
				alias = strings.TrimSpace(alias)
				if alias == "" || strings.EqualFold(alias, "default") {
					continue
				}
				if _, exists := expandedRows[alias]; !exists {
					expandedRows[alias] = row
				}
			}
		}
	}
	expandedDoc := doc
	expandedDoc.Rows = expandedRows
	expandedBytes, err := json.Marshal(expandedDoc)
	if err != nil {
		return nil, false
	}
	built.expandedBytes = expandedBytes

	s.rateCardDerivedMu.Lock()
	if s.routerBackend == nil || s.routerBackend.currentState() == curRouterState {
		s.rateCardDerived = built
	}
	s.rateCardDerivedMu.Unlock()
	return built, true
}

func writeDerivedRateCardError(w http.ResponseWriter, method string, status int, errType, code, msg string) {
	if method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		return
	}
	writeError(w, status, errType, code, msg)
}

func (s *Server) serveDerivedRateCardView(w http.ResponseWriter, r *http.Request, modelQuery string, expandAliases bool) {
	if !s.admitPublicStatsFeed(w, r, publicRateCardPath) {
		return
	}
	if len(modelQuery) > maxRateCardModelQueryBytes {
		writeDerivedRateCardError(w, r.Method, http.StatusNotFound, "invalid_request_error", "not_found", "Requested model has no rate-card row")
		return
	}
	mergedHeader, rawBody, ok, fetch := s.resolveRateCardBody(r)
	if !ok && r.Context().Err() != nil {
		return // the client went away; not a coordinator error
	}
	if !ok {
		s.writeFetchedPublicFeed(w, r, fetch, "coordinator_rate_card_error", "Coordinator rate-card error")
		return
	}
	cache, ok := s.derivedRateCardCache(rawBody)
	if !ok {
		writeDerivedRateCardError(w, r.Method, http.StatusBadGateway, "api_error", "coordinator_rate_card_error", "Coordinator rate-card error")
		return
	}
	if modelQuery != "" {
		resolvedKey, row, found := s.lookupPublicRateCardRowCached(cache, modelQuery)
		if !found {
			writeDerivedRateCardError(w, r.Method, http.StatusNotFound, "invalid_request_error", "not_found", "Requested model has no rate-card row")
			return
		}
		version := cache.doc.Version
		w.Header().Set("Cache-Control", "private, max-age=60")
		if strings.EqualFold(strings.TrimSpace(mergedHeader.Get("X-Malibu-Rate-Card-Merged")), "routed") {
			// The body carries routed rows. A signed row answers with the
			// signed card's version (matching /v1/rate-card and its .sig, as
			// the coordinator's own ?model= does); any other row is unsigned.
			if signed, ok := s.signedRateCardIndexFor(r); ok && signed.keys[resolvedKey] {
				version = signed.version
			} else {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Malibu-Rate-Card-Merged", "routed")
			}
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			return
		}
		resp := map[string]any{
			"version":        version,
			"policy_version": cache.doc.PolicyVersion,
			"generated_at":   cache.doc.GeneratedAt,
			"model":          modelQuery,
			"resolved_key":   resolvedKey,
			"row":            row,
			"rows":           map[string]json.RawMessage{modelQuery: row},
		}
		if len(cache.doc.USDPerMillionCredits) > 0 {
			resp["usd_per_million_credits"] = cache.doc.USDPerMillionCredits
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if expandAliases {
		mergedRateCardHeaders(w, mergedHeader)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(cache.expandedBytes)
		return
	}
}

func (s *Server) lookupPublicRateCardRowCached(cache *publicRateCardDerivedCache, model string) (string, json.RawMessage, bool) {
	query := strings.TrimSpace(model)
	if query == "" || cache == nil {
		return "", nil, false
	}
	if strings.EqualFold(query, "default") {
		if cache.defaultRow != nil {
			return cache.defaultRow.key, cache.defaultRow.row, true
		}
		return "", nil, false
	}
	candidates := []string{query}
	if s.routerBackend != nil {
		if m, ok := s.routerBackend.matchModel(query); ok {
			candidates = append(candidates, m.ID)
			candidates = append(candidates, m.Aliases...)
		}
	}
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		if cand == "" || strings.EqualFold(cand, "default") {
			continue
		}
		if row, ok := cache.exact[cand]; ok {
			return cand, row, true
		}
		if entry, ok := cache.lower[strings.ToLower(cand)]; ok {
			return entry.key, entry.row, true
		}
	}
	pol := s.policy()
	for _, cand := range candidates {
		norm := pol.NormalizeModelKey(cand)
		if norm != "" && !strings.EqualFold(norm, "default") {
			if row, ok := cache.exact[norm]; ok {
				return norm, row, true
			}
			if entry, ok := cache.lower[norm]; ok {
				return entry.key, entry.row, true
			}
			if entry, ok := cache.norm[norm]; ok {
				return entry.key, entry.row, true
			}
		}
		for _, alias := range config.ModelAliases(cand) {
			if alias == "" || strings.EqualFold(alias, "default") {
				continue
			}
			if row, ok := cache.exact[alias]; ok {
				return alias, row, true
			}
			if entry, ok := cache.lower[strings.ToLower(alias)]; ok {
				return entry.key, entry.row, true
			}
			if entry, ok := cache.norm[config.NormalizeModelKey(alias)]; ok {
				return entry.key, entry.row, true
			}
		}
	}
	return "", nil, false
}

func (s *Server) handlePublicRateCardSig(w http.ResponseWriter, r *http.Request) {
	s.proxyPublicUpstream(w, r, s.coordinatorBuyerURL(), publicRateCardSigPath, "coordinator_rate_card_error", "Coordinator rate-card error")
}

func (s *Server) handlePublicStatsOverview(w http.ResponseWriter, r *http.Request) {
	s.proxyPublicUpstream(w, r, s.coordinatorOperatorURL(), publicStatsPath, "coordinator_stats_error", "Coordinator stats error")
}

func (s *Server) handlePublicStatsRoutability(w http.ResponseWriter, r *http.Request) {
	s.proxyPublicUpstream(w, r, s.coordinatorOperatorURL(), publicStatsRoutabilityPath, "coordinator_stats_error", "Coordinator stats error")
}

func (s *Server) handlePublicStatsProviders(w http.ResponseWriter, r *http.Request) {
	s.proxyPublicUpstream(w, r, s.coordinatorOperatorURL(), publicStatsProvidersPath, "coordinator_stats_error", "Coordinator stats error")
}

func (s *Server) handlePublicStatsGenesisLeaderboard(w http.ResponseWriter, r *http.Request) {
	s.proxyPublicUpstream(w, r, s.coordinatorOperatorURL(), publicStatsGenesisLeaderboardPath, "coordinator_stats_error", "Coordinator stats error")
}

func (s *Server) handlePublicStatsFlopLeaderboard(w http.ResponseWriter, r *http.Request) {
	s.proxyPublicUpstream(w, r, s.coordinatorOperatorURL(), publicStatsFlopLeaderboardPath, "coordinator_stats_error", "Coordinator stats error")
}

func (s *Server) proxyPublicUpstream(w http.ResponseWriter, r *http.Request, baseURL, upstreamPath, errorCode, errorMessage string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if isPublicStatsPath(upstreamPath) && !s.admitPublicStatsFeed(w, r, upstreamPath) {
		return
	}
	if cached, ok := s.lookupPublicFeed(upstreamPath); ok {
		writePublicFeed(w, r.Method, cached.status, cached.header, cached.body)
		return
	}
	if isRateCardPairPath(upstreamPath) {
		s.proxyRateCardPair(w, r, baseURL, upstreamPath, errorCode, errorMessage)
		return
	}
	s.proxySinglePublicFeed(w, r, baseURL, upstreamPath, errorCode, errorMessage)
}

func (s *Server) admitPublicStatsFeed(w http.ResponseWriter, r *http.Request, upstreamPath string) bool {
	if s == nil || s.publicStatsLimits == nil {
		return true
	}
	ip := s.clientIP(r)
	if ip == "" {
		ip = "unknown"
	}
	decision := s.publicStatsLimits.allow(ip+"|"+upstreamPath, s.now())
	if decision.Admitted {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
	w.Header().Set("Cache-Control", "public, max-age=30, s-maxage=30, stale-while-revalidate=60")
	w.Header().Set("Vary", "Accept-Encoding, Origin")
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
		"code":                "rate_limited",
		"message":             "rate limited",
		"retry_after_seconds": decision.RetryAfterSeconds,
	}})
	return false
}

func (s *Server) proxySinglePublicFeed(w http.ResponseWriter, r *http.Request, baseURL, upstreamPath, errorCode, errorMessage string) {
	ctx, cancel := context.WithTimeout(r.Context(), publicUpstreamTimeout)
	defer cancel()
	fetched := s.fetchPublicFeed(ctx, r, baseURL, upstreamPath, true)
	s.writeFetchedPublicFeed(w, r, fetched, errorCode, errorMessage)
	if fetched.status == http.StatusOK && !fetched.transportErr && !fetched.gatewayErr {
		s.storePublicFeed(upstreamPath, fetched.status, fetched.header, fetched.body)
	}
}

func (s *Server) proxyRateCardPair(w http.ResponseWriter, r *http.Request, baseURL, requestedPath, errorCode, errorMessage string) {
	ctx, cancel := context.WithTimeout(r.Context(), publicUpstreamTimeout)
	defer cancel()
	bodyFetch, sigFetch := s.fetchAndStoreRateCardPair(ctx, r, baseURL, requestedPath, true)
	requested := bodyFetch
	if requestedPath == publicRateCardSigPath {
		requested = sigFetch
	}
	s.writeFetchedPublicFeed(w, r, requested, errorCode, errorMessage)
}

func (s *Server) writeFetchedPublicFeed(w http.ResponseWriter, r *http.Request, fetched publicFeedFetch, errorCode, errorMessage string) {
	if fetched.transportErr {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "coordinator_unavailable", "Coordinator unavailable")
		return
	}
	if fetched.gatewayErr {
		writeError(w, http.StatusBadGateway, "api_error", errorCode, errorMessage)
		return
	}
	writePublicFeed(w, r.Method, fetched.status, fetched.header, fetched.body)
}

func (s *Server) fetchPublicFeed(ctx context.Context, clientReq *http.Request, baseURL, upstreamPath string, forwardIfNoneMatch bool) publicFeedFetch {
	var target string
	var err error
	if upstreamPath == publicRateCardMergedKey {
		target, err = publicUpstreamURLWithQuery(baseURL, publicRateCardPath, publicRateCardMergedQuery)
	} else {
		target, err = publicUpstreamURL(baseURL, upstreamPath)
	}
	if err != nil {
		return publicFeedFetch{transportErr: true}
	}
	upReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return publicFeedFetch{transportErr: true}
	}
	upReq.Header.Set("X-Request-ID", requestID(clientReq))
	if upstreamPath == publicRateCardMergedKey {
		// Cached and served to every client: never let one caller's Accept
		// decide its representation.
		upReq.Header.Set("Accept", "application/json")
	} else if accept := strings.TrimSpace(clientReq.Header.Get("Accept")); accept != "" {
		upReq.Header.Set("Accept", accept)
	}
	if forwardIfNoneMatch {
		if match := strings.TrimSpace(clientReq.Header.Get("If-None-Match")); match != "" {
			upReq.Header.Set("If-None-Match", match)
		}
	}
	if ip := s.clientIP(clientReq); ip != "" {
		upReq.Header.Set("X-Real-IP", ip)
		upReq.Header.Set("X-Forwarded-For", ip)
	}
	resp, err := s.doPublicUpstream(upReq)
	if err != nil {
		return publicFeedFetch{transportErr: true}
	}
	defer resp.Body.Close()
	if isDisallowedPublicUpstreamStatus(resp.StatusCode) {
		return publicFeedFetch{gatewayErr: true}
	}
	limit := publicFeedMaxBytes(upstreamPath)
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return publicFeedFetch{gatewayErr: true}
	}
	if int64(len(body)) > limit {
		return publicFeedFetch{gatewayErr: true}
	}
	return publicFeedFetch{
		status: resp.StatusCode,
		header: resp.Header,
		body:   body,
	}
}

func (s *Server) lookupPublicFeed(upstreamPath string) (publicFeedCacheEntry, bool) {
	if s == nil || s.publicFeedCache == nil {
		return publicFeedCacheEntry{}, false
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if isRateCardPairPath(upstreamPath) {
		body, okBody := s.publicFeedCache[publicRateCardPath]
		sig, okSig := s.publicFeedCache[publicRateCardSigPath]
		if !okBody || !okSig || !publicFeedCacheFresh(body, now) || !publicFeedCacheFresh(sig, now) {
			return publicFeedCacheEntry{}, false
		}
		if upstreamPath == publicRateCardPath {
			return body, true
		}
		return sig, true
	}
	entry, ok := s.publicFeedCache[upstreamPath]
	if !ok || !publicFeedCacheFresh(entry, now) {
		return publicFeedCacheEntry{}, false
	}
	return entry, true
}

func publicFeedCacheFresh(entry publicFeedCacheEntry, now time.Time) bool {
	return !entry.expiresAt.IsZero() && now.Before(entry.expiresAt)
}

func (s *Server) storePublicFeed(upstreamPath string, status int, header http.Header, body []byte) {
	if s == nil || s.publicFeedCache == nil {
		return
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now()
	}
	s.mu.Lock()
	s.publicFeedCache[upstreamPath] = publicFeedCacheEntry{
		expiresAt: now.Add(publicFeedCacheTTL(upstreamPath)),
		status:    status,
		header:    cloneHeader(header),
		body:      append([]byte(nil), body...),
	}
	s.mu.Unlock()
}

func (s *Server) storeRateCardPair(body, sig publicFeedFetch) {
	if s == nil || s.publicFeedCache == nil {
		return
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now()
	}
	expiresAt := now.Add(publicRateCardCacheTTL)
	s.mu.Lock()
	s.publicFeedCache[publicRateCardPath] = publicFeedCacheEntry{
		expiresAt: expiresAt,
		status:    body.status,
		header:    cloneHeader(body.header),
		body:      append([]byte(nil), body.body...),
	}
	s.publicFeedCache[publicRateCardSigPath] = publicFeedCacheEntry{
		expiresAt: expiresAt,
		status:    sig.status,
		header:    cloneHeader(sig.header),
		body:      append([]byte(nil), sig.body...),
	}
	s.mu.Unlock()
}

func writePublicFeed(w http.ResponseWriter, method string, status int, header http.Header, body []byte) {
	copyPublicUpstreamHeaders(w.Header(), header, status)
	w.WriteHeader(status)
	if method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func (s *Server) doPublicUpstream(req *http.Request) (*http.Response, error) {
	client := s.client
	if client == nil {
		client = http.DefaultClient
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return noRedirect.Do(req)
}

// publicUpstreamURLWithQuery is publicUpstreamURL with a fixed, gateway-owned
// query string (never one taken from a client request).
func publicUpstreamURLWithQuery(baseURL, path, rawQuery string) (string, error) {
	target, err := publicUpstreamURL(baseURL, path)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", err
	}
	u.RawQuery = rawQuery
	return u.String(), nil
}

func publicUpstreamURL(baseURL, path string) (string, error) {
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil {
		return "", err
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return "", errInvalidPublicUpstream
	}
	resolved := base.JoinPath(path)
	resolved.RawQuery = ""
	resolved.Fragment = ""
	resolved.User = nil
	return resolved.String(), nil
}

func isDisallowedPublicUpstreamStatus(status int) bool {
	return status >= 300 && status < 400 && status != http.StatusNotModified
}

func copyPublicUpstreamHeaders(dst, src http.Header, status int) {
	for key, values := range src {
		canon := http.CanonicalHeaderKey(key)
		if !publicUpstreamAllowedHeaders[canon] {
			continue
		}
		if canon != "Vary" {
			dst.Del(canon)
		}
		for _, value := range values {
			if strings.TrimSpace(value) == "" {
				continue
			}
			dst.Add(canon, value)
		}
	}
	if status != http.StatusNotModified && dst.Get("Content-Type") == "" {
		dst.Set("Content-Type", "application/json")
	}
}

func cloneHeader(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for key, values := range h {
		out[key] = append([]string(nil), values...)
	}
	return out
}

// addVaryToken appends token to Vary unless a Vary value already names it.
func addVaryToken(h http.Header, token string) {
	for _, v := range h.Values("Vary") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}
