package router

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Media prices in GET /v1/models (SPEC-006 §media discovery).
//
// The coordinator owns buyer media prices (billing.media_rate_card) and
// publishes them, unsigned, at GET /v1/media-rate-card; the media hold path
// prices from the same table. The gateway proxies that document on the
// buyer host and folds the rows into each routed media model's `pricing`
// so a client can show an exact estimate before it submits a job. Prices
// never go into the signed /v1/rate-card (its schema is closed).
//
// Pricing is best effort: when the coordinator has no media rate card (an
// older coordinator answers 404) the media entries are listed without
// `pricing`, and the last good table keeps being used across a blip.

const (
	publicMediaRateCardPath = "/v1/media-rate-card"
	// mediaPricingFetchTimeout bounds the synchronous fetch a /v1/models
	// request makes when no fresh table is cached.
	mediaPricingFetchTimeout = 3 * time.Second
	// mediaPricingRetryBackoff spaces fetches after a failure so a
	// coordinator without the endpoint costs one call per minute, not one
	// per /v1/models request.
	mediaPricingRetryBackoff = time.Minute
	// mediaPricingMaxUnitCredits mirrors the coordinator's per-unit bound.
	mediaPricingMaxUnitCredits = int64(1) << 40
)

type mediaRateCardImageRow struct {
	Size            string `json:"size"`
	Quality         string `json:"quality"`
	CreditsPerImage int64  `json:"credits_per_image"`
}

type mediaRateCardVideoRow struct {
	Resolution         string `json:"resolution"`
	MaxDurationSeconds int64  `json:"max_duration_seconds"`
	CreditsPerSecond   int64  `json:"credits_per_second"`
}

type mediaRateCardModel struct {
	Kind   string                  `json:"kind"`
	Images []mediaRateCardImageRow `json:"images"`
	Videos []mediaRateCardVideoRow `json:"videos"`
}

type mediaRateCardDoc struct {
	Object               string                        `json:"object"`
	Currency             string                        `json:"currency"`
	USDPerMillionCredits float64                       `json:"usd_per_million_credits"`
	Models               map[string]mediaRateCardModel `json:"models"`
}

// mediaPricing is a parsed, validated media rate card.
type mediaPricing struct {
	usdPerM float64
	models  map[string]mediaRateCardModel
}

type mediaPricingState struct {
	mu       sync.Mutex
	hash     [32]byte
	parsed   *mediaPricing
	retryAt  time.Time
	fetching bool
}

func parseMediaRateCard(body []byte) (*mediaPricing, bool) {
	var doc mediaRateCardDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	if doc.Object != "media_rate_card" || doc.Currency != "usd" || doc.Models == nil ||
		!(doc.USDPerMillionCredits > 0) || math.IsInf(doc.USDPerMillionCredits, 0) {
		return nil, false
	}
	out := &mediaPricing{usdPerM: doc.USDPerMillionCredits, models: make(map[string]mediaRateCardModel, len(doc.Models))}
	for id, m := range doc.Models {
		out.models[strings.ToLower(strings.TrimSpace(id))] = m
	}
	return out, true
}

// mediaUSD converts credits to USD rounded to whole micro-USD.
func (p *mediaPricing) mediaUSD(credits int64) float64 {
	return math.Round(float64(credits)*p.usdPerM) / 1e6
}

// currentMediaPricing returns the media price table, fetching it when no
// fresh copy is cached. nil means no prices can be stated right now.
func (s *Server) currentMediaPricing(ctx context.Context, r *http.Request) *mediaPricing {
	if s == nil {
		return nil
	}
	st := &s.mediaPricing
	if cached, ok := s.lookupPublicFeed(publicMediaRateCardPath); ok && cached.status == http.StatusOK {
		return st.parse(cached.body)
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now()
	}
	st.mu.Lock()
	if st.fetching || now.Before(st.retryAt) {
		last := st.parsed
		st.mu.Unlock()
		return last
	}
	st.fetching = true
	st.mu.Unlock()

	fctx, cancel := context.WithTimeout(ctx, mediaPricingFetchTimeout)
	fetched := s.fetchPublicFeed(fctx, r, s.coordinatorBuyerURL(), publicMediaRateCardPath, false)
	cancel()

	ok := fetched.status == http.StatusOK && !fetched.transportErr && !fetched.gatewayErr
	var parsed *mediaPricing
	if ok {
		if parsed = st.parse(fetched.body); parsed != nil {
			s.storePublicFeed(publicMediaRateCardPath, fetched.status, fetched.header, fetched.body)
		}
	}
	st.mu.Lock()
	st.fetching = false
	if parsed == nil {
		st.retryAt = now.Add(mediaPricingRetryBackoff)
		parsed = st.parsed
	}
	st.mu.Unlock()
	return parsed
}

// parse returns the parsed table for body, reusing the last parse when the
// bytes are unchanged and keeping the last good table if body is invalid.
func (st *mediaPricingState) parse(body []byte) *mediaPricing {
	sum := sha256.Sum256(body)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.parsed != nil && st.hash == sum {
		return st.parsed
	}
	p, ok := parseMediaRateCard(body)
	if !ok {
		return st.parsed
	}
	st.hash, st.parsed = sum, p
	return p
}

func validMediaCredits(c int64) bool { return c > 0 && c <= mediaPricingMaxUnitCredits }

// imagePricing builds the `pricing` object of an image model from the rows
// for the sizes and qualities the model advertises. nil when none is priced.
func (p *mediaPricing) imagePricing(m config.RouterBackendImageModelConfig) map[string]any {
	if p == nil {
		return nil
	}
	e, ok := p.models[strings.ToLower(strings.TrimSpace(m.ID))]
	if !ok || e.Kind != "image" {
		return nil
	}
	credits := make(map[string]int64, len(e.Images))
	for _, r := range e.Images {
		if validMediaCredits(r.CreditsPerImage) {
			credits[config.NormalizeImageToken(r.Size)+"|"+config.NormalizeImageToken(r.Quality)] = r.CreditsPerImage
		}
	}
	bySize := map[string]any{}
	byQuality := map[string]int64{}
	uniform := true
	minCredits := int64(0)
	for _, size := range m.Sizes {
		row := map[string]any{}
		for _, q := range m.Qualities {
			c, ok := credits[config.NormalizeImageToken(size)+"|"+config.NormalizeImageToken(q)]
			if !ok {
				uniform = false
				continue
			}
			row[q] = p.mediaUSD(c)
			if minCredits == 0 || c < minCredits {
				minCredits = c
			}
			if prev, seen := byQuality[q]; seen && prev != c {
				uniform = false
			}
			byQuality[q] = c
		}
		if len(row) > 0 {
			bySize[size] = row
		}
	}
	if minCredits == 0 {
		return nil
	}
	out := map[string]any{
		"currency":              "usd",
		"unit":                  "image",
		"per_image_usd":         p.mediaUSD(minCredits),
		"per_image_usd_by_size": bySize,
	}
	// A per-quality table is exact only when every advertised size has the
	// same price for that quality.
	if uniform && len(byQuality) == len(m.Qualities) {
		qt := make(map[string]any, len(byQuality))
		for q, c := range byQuality {
			qt[q] = p.mediaUSD(c)
		}
		out["per_image_usd_by_quality"] = qt
	}
	return out
}

// videoTierCredits resolves the per-second credits for one duration the
// way the coordinator does: the tier with the smallest max_duration_seconds
// that still covers the duration applies to the whole job.
func videoTierCredits(rows []mediaRateCardVideoRow, resolution string, seconds int) (int64, bool) {
	best := int64(0)
	bestMax := int64(0)
	for _, r := range rows {
		if config.NormalizeImageToken(r.Resolution) != resolution || !validMediaCredits(r.CreditsPerSecond) {
			continue
		}
		if r.MaxDurationSeconds < int64(seconds) {
			continue
		}
		if bestMax == 0 || r.MaxDurationSeconds < bestMax {
			best, bestMax = r.CreditsPerSecond, r.MaxDurationSeconds
		}
	}
	return best, bestMax > 0
}

// videoPricing builds the `pricing` object of a video model for the sizes
// and durations it advertises. nil when none is priced.
func (p *mediaPricing) videoPricing(m config.RouterBackendVideoModelConfig) map[string]any {
	if p == nil {
		return nil
	}
	e, ok := p.models[strings.ToLower(strings.TrimSpace(m.ID))]
	if !ok || e.Kind != "video" {
		return nil
	}
	seconds := append([]int(nil), m.Seconds...)
	sort.Ints(seconds)
	perSecondByRes := map[string]any{}
	totals := map[string]any{}
	minCredits := int64(0)
	for _, size := range m.Sizes {
		res := config.NormalizeImageToken(size)
		row := map[string]any{}
		rate := int64(0)
		uniform := true
		for _, sec := range seconds {
			c, ok := videoTierCredits(e.Videos, res, sec)
			if !ok {
				uniform = false
				continue
			}
			row[strconv.Itoa(sec)] = p.mediaUSD(c * int64(sec))
			if rate != 0 && rate != c {
				uniform = false
			}
			rate = c
			if minCredits == 0 || c < minCredits {
				minCredits = c
			}
		}
		if len(row) == 0 {
			continue
		}
		totals[size] = row
		if uniform {
			perSecondByRes[size] = p.mediaUSD(rate)
		}
	}
	if minCredits == 0 {
		return nil
	}
	out := map[string]any{
		"currency":                  "usd",
		"unit":                      "second",
		"per_second_usd":            p.mediaUSD(minCredits),
		"usd_by_resolution_seconds": totals,
	}
	if len(perSecondByRes) > 0 {
		out["per_second_usd_by_resolution"] = perSecondByRes
	}
	return out
}

func (s *Server) handlePublicMediaRateCard(w http.ResponseWriter, r *http.Request) {
	s.proxyPublicUpstream(w, r, s.coordinatorBuyerURL(), publicMediaRateCardPath, "coordinator_media_rate_card_error", "Coordinator media rate-card error")
}
