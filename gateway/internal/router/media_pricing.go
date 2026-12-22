package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Media prices in GET /v1/models (SPEC-006-R032 item 9).
//
// The coordinator owns buyer media prices (billing.media_rate_card) and
// publishes them, unsigned, at GET /v1/media-rate-card; the media hold path
// prices from the same table. The gateway keeps one parsed copy, folds its
// rows into each routed media model's `pricing` so a client can show an
// exact estimate before it submits a job, and serves the rows of the models
// it routes at its own GET /v1/media-rate-card. Prices never go into the
// signed /v1/rate-card (its schema is closed).
//
// Staleness is bounded: a table is re-read after mediaPricingTTL, and a
// table that could not be refreshed is dropped mediaPricingMaxAge after its
// last successful read. A definitive coordinator answer that it has no
// table (404, 503, or a document that does not validate) drops it at once.
// Without a table, media entries are listed without `pricing`.

const (
	publicMediaRateCardPath = "/v1/media-rate-card"
	// mediaPricingTTL matches the coordinator's Cache-Control max-age.
	mediaPricingTTL = 60 * time.Second
	// mediaPricingMaxAge bounds how long a table that could not be
	// refreshed (transport error, other upstream failure) is still used.
	mediaPricingMaxAge = 300 * time.Second
	// mediaPricingFetchTimeout bounds one (background) fetch of the
	// coordinator table; mediaPricingColdWait bounds how long a listing
	// waits for it when the gateway has no usable copy at all.
	mediaPricingFetchTimeout = 3 * time.Second
	mediaPricingColdWait     = time.Second
	// mediaRateCardMaxBytes bounds the coordinator document.
	mediaRateCardMaxBytes = 1 << 20
	// mediaPricingRetryBackoff spaces fetches after a failure so a
	// coordinator without the endpoint costs one call per minute.
	mediaPricingRetryBackoff = time.Minute
	// mediaPricingMaxUnitCredits mirrors the coordinator's per-unit bound.
	mediaPricingMaxUnitCredits = int64(1) << 40
	// mediaPricingMaxUSDPerMillionCredits mirrors the coordinator bound.
	mediaPricingMaxUSDPerMillionCredits = 1e6
	// mediaPricingMaxSeconds mirrors the coordinator's per-job bound.
	mediaPricingMaxSeconds = 3600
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

type mediaRateCardAudio struct {
	Unit           string `json:"unit"`
	CreditsPerUnit int64  `json:"credits_per_unit"`
}

type mediaRateCardModel struct {
	Kind   string                  `json:"kind"`
	Images []mediaRateCardImageRow `json:"images,omitempty"`
	Videos []mediaRateCardVideoRow `json:"videos,omitempty"`
	Audio  *mediaRateCardAudio     `json:"audio,omitempty"`
}

// The buyer-host document repeats the coordinator's USD figures, computed
// from the same credits and rate.
type publicMediaImageRow struct {
	Size            string  `json:"size"`
	Quality         string  `json:"quality"`
	CreditsPerImage int64   `json:"credits_per_image"`
	USDPerImage     float64 `json:"usd_per_image"`
}

type publicMediaVideoRow struct {
	Resolution         string  `json:"resolution"`
	MaxDurationSeconds int64   `json:"max_duration_seconds"`
	CreditsPerSecond   int64   `json:"credits_per_second"`
	USDPerSecond       float64 `json:"usd_per_second"`
}

type publicMediaAudio struct {
	Unit           string  `json:"unit"`
	CreditsPerUnit int64   `json:"credits_per_unit"`
	USDPerUnit     float64 `json:"usd_per_unit"`
}

type publicMediaModel struct {
	Kind   string                `json:"kind"`
	Images []publicMediaImageRow `json:"images,omitempty"`
	Videos []publicMediaVideoRow `json:"videos,omitempty"`
	Audio  *publicMediaAudio     `json:"audio,omitempty"`
}

type publicMediaRateCardDoc struct {
	Object               string                      `json:"object"`
	Currency             string                      `json:"currency"`
	USDPerMillionCredits float64                     `json:"usd_per_million_credits"`
	Digest               string                      `json:"digest"`
	Models               map[string]publicMediaModel `json:"models"`
}

func (p *mediaPricing) publicModel(e mediaRateCardModel) publicMediaModel {
	out := publicMediaModel{Kind: e.Kind}
	for _, r := range e.Images {
		out.Images = append(out.Images, publicMediaImageRow{Size: r.Size, Quality: r.Quality, CreditsPerImage: r.CreditsPerImage, USDPerImage: p.mediaUSD(r.CreditsPerImage)})
	}
	for _, r := range e.Videos {
		out.Videos = append(out.Videos, publicMediaVideoRow{Resolution: r.Resolution, MaxDurationSeconds: r.MaxDurationSeconds, CreditsPerSecond: r.CreditsPerSecond, USDPerSecond: p.mediaUSD(r.CreditsPerSecond)})
	}
	if a := e.Audio; a != nil {
		out.Audio = &publicMediaAudio{Unit: a.Unit, CreditsPerUnit: a.CreditsPerUnit, USDPerUnit: p.mediaUSD(a.CreditsPerUnit)}
	}
	return out
}

type mediaRateCardDoc struct {
	Object               string                        `json:"object"`
	Currency             string                        `json:"currency"`
	USDPerMillionCredits float64                       `json:"usd_per_million_credits"`
	Digest               string                        `json:"digest"`
	Models               map[string]mediaRateCardModel `json:"models"`
}

// mediaPricing is a parsed, validated media rate card. It is never
// mutated after parseMediaRateCard returns it.
type mediaPricing struct {
	usdPerM float64
	digest  string
	models  map[string]mediaRateCardModel
}

type mediaPricingState struct {
	mu       sync.Mutex
	parsed   *mediaPricing
	readAt   time.Time // last successful read of parsed
	retryAt  time.Time // no fetch before this after a failure
	fetching bool
	done     chan struct{} // closed when the refresh in flight ends
	// async runs a background refresh; nil means a new goroutine. Tests
	// set it to run inline.
	async func(func())
}

func validMediaCredits(c int64) bool { return c > 0 && c <= mediaPricingMaxUnitCredits }

// parseMediaRateCard validates a coordinator document. A bad envelope
// rejects the whole document; a model entry that fails validation is left
// out and logged, and the rest of the table applies (SPEC-006-R032 item 9).
func parseMediaRateCard(body []byte) (*mediaPricing, bool) {
	var doc mediaRateCardDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	if doc.Object != "media_rate_card" || doc.Currency != "usd" || doc.Models == nil ||
		!(doc.USDPerMillionCredits > 0) || doc.USDPerMillionCredits > mediaPricingMaxUSDPerMillionCredits {
		return nil, false
	}
	out := &mediaPricing{usdPerM: doc.USDPerMillionCredits, digest: doc.Digest, models: make(map[string]mediaRateCardModel, len(doc.Models))}
	var dropped []string
	for id, m := range doc.Models {
		// A model entry that does not validate is left out (that model is
		// listed without pricing); the rest of the table still applies.
		if validMediaRateCardEntry(id, m) {
			out.models[id] = m
		} else {
			dropped = append(dropped, id)
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		if len(dropped) > 20 {
			dropped = dropped[:20]
		}
		for i, id := range dropped {
			if len(id) > 128 {
				dropped[i] = id[:128]
			}
		}
		slog.Warn("media rate card entries failed validation; those models are listed without prices", "models", dropped)
	}
	return out, true
}

func validMediaRateCardEntry(id string, m mediaRateCardModel) bool {
	if id == "" || id != strings.ToLower(strings.TrimSpace(id)) {
		return false
	}
	seen := map[string]bool{}
	switch m.Kind {
	case config.AudioKindSpeech, config.AudioKindTranscription, config.AudioKindRealtime:
		return len(m.Images) == 0 && len(m.Videos) == 0 && m.Audio != nil &&
			m.Audio.Unit == audioUnit(m.Kind) && validMediaCredits(m.Audio.CreditsPerUnit)
	case "image":
		if len(m.Images) == 0 || len(m.Videos) != 0 {
			return false
		}
		for _, r := range m.Images {
			k := config.NormalizeImageToken(r.Size) + "|" + config.NormalizeImageToken(r.Quality)
			if !validMediaCredits(r.CreditsPerImage) || seen[k] {
				return false
			}
			seen[k] = true
		}
	case "video":
		if len(m.Videos) == 0 || len(m.Images) != 0 {
			return false
		}
		for _, r := range m.Videos {
			k := config.NormalizeImageToken(r.Resolution) + "|" + strconv.FormatInt(r.MaxDurationSeconds, 10)
			if !validMediaCredits(r.CreditsPerSecond) || r.MaxDurationSeconds <= 0 || r.MaxDurationSeconds > mediaPricingMaxSeconds || seen[k] {
				return false
			}
			seen[k] = true
		}
	default:
		return false
	}
	return true
}

// mediaUSD converts credits to USD rounded to whole micro-USD.
func (p *mediaPricing) mediaUSD(credits int64) float64 {
	return math.Round(float64(credits)*p.usdPerM) / 1e6
}

func mediaPricingNow(s *Server) time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now().UTC()
}

// currentMediaPricing returns the media price table in force, refreshing
// it when it is older than mediaPricingTTL. nil means no prices can be
// stated right now. Only one fetch runs at a time, and it does not depend
// on any caller's request context, so a client that disconnects cannot
// withdraw prices for everyone.
func (s *Server) currentMediaPricing() *mediaPricing {
	if s == nil {
		return nil
	}
	st := &s.mediaPricing
	now := mediaPricingNow(s)
	st.mu.Lock()
	if age := now.Sub(st.readAt); st.parsed != nil && age >= 0 && age < mediaPricingTTL {
		p := st.parsed
		st.mu.Unlock()
		return p
	}
	usable := st.usableLocked(now)
	if !st.fetching && !(now.Before(st.retryAt) && st.retryAt.Sub(now) <= mediaPricingRetryBackoff) {
		// One refresh at a time, always off the request path and bounded
		// by mediaPricingFetchTimeout.
		st.fetching = true
		st.done = make(chan struct{})
		async := st.async
		if async == nil {
			async = func(f func()) { go f() }
		}
		done := st.done
		st.mu.Unlock()
		async(func() {
			defer close(done)
			s.refreshMediaPricing(mediaPricingFetchTimeout)
		})
		st.mu.Lock()
	}
	if usable != nil {
		st.mu.Unlock()
		return usable
	}
	if !st.fetching {
		p := st.usableLocked(mediaPricingNow(s))
		st.mu.Unlock()
		return p
	}
	done := st.done
	st.mu.Unlock()
	// No usable copy: wait briefly for the refresh in flight rather than
	// list no prices. Every cold caller waits on the same refresh.
	t := time.NewTimer(mediaPricingColdWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.usableLocked(mediaPricingNow(s))
}

// refreshMediaPricing runs one fetch and records its outcome. The caller
// has set st.fetching.
func (s *Server) refreshMediaPricing(timeout time.Duration) {
	st := &s.mediaPricing
	var parsed *mediaPricing
	var definitive bool
	func() {
		// A panic in the fetch must not leave fetching set, which would
		// stop every later refresh.
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("media rate card fetch panicked; keeping the last good table", "panic", rec)
				parsed, definitive = nil, false
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		parsed, definitive = s.fetchMediaRateCard(ctx)
	}()

	now := mediaPricingNow(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.fetching = false
	switch {
	case parsed != nil:
		st.parsed, st.readAt, st.retryAt = parsed, now, time.Time{}
	case definitive:
		st.parsed, st.retryAt = nil, now.Add(mediaPricingRetryBackoff)
	default:
		st.retryAt = now.Add(mediaPricingRetryBackoff)
	}
}

// usableLocked returns the cached table while it is within the hard age
// bound. Requires st.mu.
func (st *mediaPricingState) usableLocked(now time.Time) *mediaPricing {
	// A negative age (the wall clock stepped back) counts as expired.
	if age := now.Sub(st.readAt); st.parsed == nil || age < 0 || age > mediaPricingMaxAge {
		return nil
	}
	return st.parsed
}

// fetchMediaRateCard reads the coordinator table. definitive reports that
// the coordinator answered and has no usable table (as opposed to a
// transport failure, which keeps the last good table within its age bound).
func (s *Server) fetchMediaRateCard(ctx context.Context) (p *mediaPricing, definitive bool) {
	target, err := publicUpstreamURL(s.coordinatorBuyerURL(), publicMediaRateCardPath)
	if err != nil {
		return nil, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/json")
	if bearer := strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()); bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.doPublicUpstream(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusServiceUnavailable:
		return nil, true
	default:
		return nil, false
	}
	body, err := readMediaRateCardBody(resp, mediaRateCardMaxBytes)
	if err != nil {
		return nil, false
	}
	parsed, ok := parseMediaRateCard(body)
	if !ok {
		return nil, true
	}
	return parsed, false
}

func readMediaRateCardBody(resp *http.Response, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errMediaPricingTooLarge
	}
	return body, nil
}

var errMediaPricingTooLarge = errors.New("media rate card too large")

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
		credits[config.NormalizeImageToken(r.Size)+"|"+config.NormalizeImageToken(r.Quality)] = r.CreditsPerImage
	}
	bySize := map[string]any{}
	byQuality := map[string]int64{}
	complete := true
	minCredits := int64(0)
	for _, size := range m.Sizes {
		row := map[string]any{}
		for _, q := range m.Qualities {
			c, ok := credits[config.NormalizeImageToken(size)+"|"+config.NormalizeImageToken(q)]
			if !ok {
				complete = false
				continue
			}
			row[q] = p.mediaUSD(c)
			if minCredits == 0 || c < minCredits {
				minCredits = c
			}
			if prev, seen := byQuality[q]; seen && prev != c {
				complete = false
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
	// A per-quality table is exact only when every advertised size and
	// quality is priced and each quality costs the same at every size.
	if complete && len(byQuality) == len(m.Qualities) {
		qt := make(map[string]any, len(byQuality))
		for q, c := range byQuality {
			qt[q] = p.mediaUSD(c)
		}
		out["per_image_usd_by_quality"] = qt
	}
	return out
}

// videoTierCredits resolves the per-second credits for one duration the
// way the coordinator does (config.VideoPrice): the tier with the smallest
// max_duration_seconds that still covers the duration applies to the whole
// job.
func videoTierCredits(rows []mediaRateCardVideoRow, resolution string, seconds int) (int64, bool) {
	best := int64(0)
	bestMax := int64(0)
	for _, r := range rows {
		if config.NormalizeImageToken(r.Resolution) != resolution || r.MaxDurationSeconds < int64(seconds) {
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
			if sec <= 0 || sec > mediaPricingMaxSeconds {
				uniform = false
				continue
			}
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

// audioUnit is what one billed unit of a voice kind is.
func audioUnit(kind string) string {
	if kind == config.AudioKindSpeech {
		return "character"
	}
	return "second"
}

// audioPricing builds the `pricing` object of a voice model, nil if unpriced.
func (p *mediaPricing) audioPricing(m config.RouterBackendAudioModelConfig) map[string]any {
	if p == nil {
		return nil
	}
	e, ok := p.models[strings.ToLower(strings.TrimSpace(m.ID))]
	if !ok || e.Kind != m.Kind || e.Audio == nil {
		return nil
	}
	c := e.Audio.CreditsPerUnit
	out := map[string]any{"currency": "usd", "unit": audioUnit(m.Kind)}
	if m.Kind == config.AudioKindSpeech {
		out["per_million_characters_usd"] = float64(c) * p.usdPerM
	} else {
		out["per_second_usd"] = p.mediaUSD(c)
		out["per_minute_usd"] = math.Round(float64(c)*60*p.usdPerM) / 1e6
	}
	return out
}

// handlePublicMediaRateCard serves GET /v1/media-rate-card on the buyer
// host: the coordinator rows of the media models this gateway routes, so a
// row for a model that is not listed in /v1/models is never published.
func (s *Server) handlePublicMediaRateCard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.admitPublicStatsFeed(w, r, publicMediaRateCardPath) {
		return
	}
	p := s.currentMediaPricing()
	if p == nil {
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media_rate_card_unavailable", "Media prices are unavailable")
		return
	}
	models := map[string]publicMediaModel{}
	if s.routerBackend != nil && s.cfg.RouterBackend.Enabled {
		for _, m := range s.imageModels() {
			if m.IsRestricted() {
				continue
			}
			id := strings.ToLower(strings.TrimSpace(m.ID))
			if e, ok := p.models[id]; ok && e.Kind == "image" {
				models[id] = p.publicModel(e)
			}
		}
		for _, m := range s.videoModels() {
			if m.IsRestricted() {
				continue
			}
			id := strings.ToLower(strings.TrimSpace(m.ID))
			if e, ok := p.models[id]; ok && e.Kind == "video" {
				models[id] = p.publicModel(e)
			}
		}
		for _, m := range s.audioModels() {
			if m.IsRestricted() {
				continue
			}
			id := strings.ToLower(strings.TrimSpace(m.ID))
			if e, ok := p.models[id]; ok && e.Kind == m.Kind {
				models[id] = p.publicModel(e)
			}
		}
	}
	body, err := json.Marshal(publicMediaRateCardDoc{
		Object: "media_rate_card", Currency: "usd", USDPerMillionCredits: p.usdPerM, Digest: p.digest, Models: models,
	})
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media_rate_card_unavailable", "Media prices are unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=60")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}
