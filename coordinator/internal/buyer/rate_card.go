package buyer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

type recommendationRateCardResponse struct {
	Version              string                               `json:"version"`
	PolicyVersion        string                               `json:"policy_version"`
	GeneratedAt          string                               `json:"generated_at"`
	USDPerMillionCredits float64                              `json:"usd_per_million_credits"`
	Rows                 map[string]recommendationRateCardRow `json:"rows"`
}

type recommendationRateCardRow struct {
	PromptRatePerMtok         int64 `json:"prompt_rate_per_mtok"`
	PromptCacheHitRatePerMtok int64 `json:"prompt_cache_hit_rate_per_mtok"`
	CompletionRatePerMtok     int64 `json:"completion_rate_per_mtok"`
	ProviderShareBPS          int64 `json:"provider_share_bps"`
	GlobalMultiplierPPM       int64 `json:"global_multiplier_ppm"`
}

type recommendationRateCardModelResponse struct {
	Version              string                               `json:"version"`
	PolicyVersion        string                               `json:"policy_version"`
	GeneratedAt          string                               `json:"generated_at"`
	USDPerMillionCredits float64                              `json:"usd_per_million_credits"`
	Model                string                               `json:"model"`
	ResolvedKey          string                               `json:"resolved_key"`
	Row                  recommendationRateCardRow            `json:"row"`
	Rows                 map[string]recommendationRateCardRow `json:"rows"`
}

type recommendationRateCardVersionProjection struct {
	GlobalMultiplierPPM  int64                                `json:"global_multiplier_ppm"`
	ProviderShareBPS     int64                                `json:"provider_share_bps"`
	Rows                 map[string]recommendationRateCardRow `json:"rows"`
	USDPerMillionCredits json.RawMessage                      `json:"usd_per_million_credits"`
}

const maxRateCardModelQueryBytes = 256

type rateCardIndexedRow struct {
	key string
	row recommendationRateCardRow
}

type rateCardLookupCache struct {
	hash          [32]byte
	card          recommendationRateCardResponse
	signedVersion string
	routedKeys    map[string]bool
	pubToCanon    map[string]string
	exact         map[string]recommendationRateCardRow
	lower         map[string]rateCardIndexedRow
	norm          map[string]rateCardIndexedRow
	defaultRow    *rateCardIndexedRow
}

func buildRateCardLookupCache(hash [32]byte, card recommendationRateCardResponse, signedVersion string, routedKeys map[string]bool, pubToCanon map[string]string) *rateCardLookupCache {
	keys := make([]string, 0, len(card.Rows))
	for k := range card.Rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	built := &rateCardLookupCache{
		hash:          hash,
		card:          card,
		signedVersion: signedVersion,
		routedKeys:    routedKeys,
		pubToCanon:    pubToCanon,
		exact:         make(map[string]recommendationRateCardRow, len(card.Rows)),
		lower:         make(map[string]rateCardIndexedRow, len(card.Rows)),
		norm:          make(map[string]rateCardIndexedRow, len(card.Rows)),
	}
	for _, k := range keys {
		row := card.Rows[k]
		if strings.EqualFold(k, "default") {
			if built.defaultRow == nil || k == "default" {
				entry := rateCardIndexedRow{key: k, row: row}
				built.defaultRow = &entry
			}
			continue
		}
		built.exact[k] = row
		lk := strings.ToLower(k)
		if _, exists := built.lower[lk]; !exists {
			built.lower[lk] = rateCardIndexedRow{key: k, row: row}
		}
		if nk := billing.NormalizeModelKeyWithOverlay(k, pubToCanon); nk != "" && !strings.EqualFold(nk, "default") {
			if _, exists := built.norm[nk]; !exists {
				built.norm[nk] = rateCardIndexedRow{key: k, row: row}
			}
		}
	}
	return built
}

func (c *rateCardLookupCache) lookup(model string) (string, recommendationRateCardRow, bool) {
	query := strings.TrimSpace(model)
	if query == "" || c == nil {
		return "", recommendationRateCardRow{}, false
	}
	if strings.EqualFold(query, "default") {
		if c.defaultRow != nil {
			return c.defaultRow.key, c.defaultRow.row, true
		}
		return "", recommendationRateCardRow{}, false
	}
	if row, ok := c.exact[query]; ok {
		return query, row, true
	}
	if entry, ok := c.lower[strings.ToLower(query)]; ok {
		return entry.key, entry.row, true
	}
	norm := billing.NormalizeModelKeyWithOverlay(query, c.pubToCanon)
	if norm != "" && !strings.EqualFold(norm, "default") {
		if row, ok := c.exact[norm]; ok {
			return norm, row, true
		}
		if entry, ok := c.lower[norm]; ok {
			return entry.key, entry.row, true
		}
		if entry, ok := c.norm[norm]; ok {
			return entry.key, entry.row, true
		}
	}
	for _, alias := range billing.ModelAliases(query) {
		if alias == "" || strings.EqualFold(alias, "default") {
			continue
		}
		if row, ok := c.exact[alias]; ok {
			return alias, row, true
		}
		if entry, ok := c.lower[strings.ToLower(alias)]; ok {
			return entry.key, entry.row, true
		}
		if entry, ok := c.norm[billing.NormalizeModelKeyWithOverlay(alias, c.pubToCanon)]; ok {
			return entry.key, entry.row, true
		}
	}
	return "", recommendationRateCardRow{}, false
}

func writeRateCardModelError(w http.ResponseWriter, method string, status int, code, msg string) {
	if method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		return
	}
	writeError(w, status, code, msg)
}

func (s *Server) handleRateCard(w http.ResponseWriter, r *http.Request) {
	served := s.rateCardServeSnapshot()
	modelQuery := strings.TrimSpace(r.URL.Query().Get("model"))
	if modelQuery != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if len(modelQuery) > maxRateCardModelQueryBytes {
			writeRateCardModelError(w, r.Method, http.StatusNotFound, "model_not_found", "Requested model has no rate-card row")
			return
		}
		index, ok := s.recommendationRateCardIndex(served)
		if !ok {
			writeRateCardModelError(w, r.Method, http.StatusServiceUnavailable, "autotune_feed_not_found", "Signed rate card invalid")
			return
		}
		resolvedKey, row, found := index.lookup(modelQuery)
		if !found {
			if canon := gatewayPolicyPublicModelAliasFrom(served.gatewayPolicy, modelQuery); canon != "" {
				resolvedKey, row, found = index.lookup(canon)
			}
		}
		if !found {
			writeRateCardModelError(w, r.Method, http.StatusNotFound, "model_not_found", "Requested model has no rate-card row")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		respVersion := index.card.Version
		if index.routedKeys[resolvedKey] {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Malibu-Rate-Card-Merged", "routed")
		} else {
			w.Header().Set("Cache-Control", "private, max-age=60")
			if index.signedVersion != "" {
				respVersion = index.signedVersion
			}
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(recommendationRateCardModelResponse{
			Version:              respVersion,
			PolicyVersion:        index.card.PolicyVersion,
			GeneratedAt:          index.card.GeneratedAt,
			USDPerMillionCredits: index.card.USDPerMillionCredits,
			Model:                modelQuery,
			ResolvedKey:          resolvedKey,
			Row:                  row,
			Rows:                 map[string]recommendationRateCardRow{modelQuery: row},
		})
		return
	}
	includeRoutedRaw := strings.TrimSpace(r.URL.Query().Get("include_routed"))
	includeRouted := strings.EqualFold(includeRoutedRaw, "true") || includeRoutedRaw == "1"
	if served.feeds.rateCardEnabled() {
		if !includeRouted || len(served.routed) == 0 {
			s.serveAutotuneFeedBytes(w, r, served.feeds.RateCardJSON, true)
			return
		}
		index, ok := s.recommendationRateCardIndex(served)
		if !ok {
			writeRateCardModelError(w, r.Method, http.StatusServiceUnavailable, "autotune_feed_not_found", "Signed rate card invalid")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Malibu-Rate-Card-Merged", "routed")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(index.card)
		return
	}

	rewards, usdPerMillionCredits := served.rewards, served.usdPerM
	if includeRouted && len(served.routed) > 0 {
		rewards = billing.EffectiveRewardsConfig(served.rewards, served.routed)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Malibu-Rate-Card-Merged", "routed")
	}
	rows := buildRecommendationRateCardRows(rewards)
	version := recommendationRateCardVersion(rows, billing.ParseShareBps(rewards.ProviderShare), billing.ParseMultiplierPPM(rewards.GlobalMultiplier), usdPerMillionCredits)

	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = json.NewEncoder(w).Encode(recommendationRateCardResponse{
		Version:              version,
		PolicyVersion:        "autotune-policy-v1",
		GeneratedAt:          s.now().UTC().Format(time.RFC3339),
		USDPerMillionCredits: usdPerMillionCredits,
		Rows:                 rows,
	})
}

func rateCardIndexHash(served rateCardServeState) [32]byte {
	h := sha256.New()
	if served.feeds.rateCardEnabled() {
		h.Write([]byte("signed:"))
		h.Write(served.feeds.RateCardJSON)
	} else {
		h.Write([]byte("unsigned:"))
		if b, err := json.Marshal(served.rewards.RateCard); err == nil {
			h.Write(b)
		}
	}
	h.Write([]byte("|routed:"))
	h.Write([]byte(served.routed.Digest()))
	h.Write([]byte("|share:"))
	h.Write([]byte(strconv.FormatInt(billing.ParseShareBps(served.rewards.ProviderShare), 10)))
	h.Write([]byte("|mul:"))
	h.Write([]byte(strconv.FormatInt(billing.ParseMultiplierPPM(served.rewards.GlobalMultiplier), 10)))
	h.Write([]byte("|usd:"))
	h.Write([]byte(strconv.FormatFloat(served.usdPerM, 'f', -1, 64)))
	if served.gatewayPolicy != nil {
		h.Write([]byte("|gp:"))
		h.Write([]byte(served.gatewayPolicy.SHA256))
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func mergeRoutedRowsIntoCard(card *recommendationRateCardResponse, rewards config.RewardsConfig, routed config.RoutedRateCard) map[string]bool {
	if card == nil || len(routed) == 0 {
		return nil
	}
	if card.Rows == nil {
		card.Rows = make(map[string]recommendationRateCardRow, len(routed))
	}
	routedKeys := make(map[string]bool, len(routed))
	providerShareBPS := billing.ParseShareBps(rewards.ProviderShare)
	globalMultiplierPPM := billing.ParseMultiplierPPM(rewards.GlobalMultiplier)
	keys := make([]string, 0, len(routed))
	for k := range routed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "" || key == "default" {
			continue
		}
		if _, exists := card.Rows[key]; exists {
			continue
		}
		// A routed row identical to a rewards row (the tolerated handoff
		// overlap) is already published as that row's signed row, possibly
		// under its normalized projection key: never add it again as routed.
		if _, inRewards := rewards.RateCard[key]; inRewards {
			continue
		}
		card.Rows[key] = recommendationRateCardRowFromEntry(routed[key], providerShareBPS, globalMultiplierPPM)
		routedKeys[key] = true
	}
	if v := recommendationRateCardVersion(card.Rows, providerShareBPS, globalMultiplierPPM, card.USDPerMillionCredits); v != "" {
		card.Version = v
	}
	return routedKeys
}

func (s *Server) recommendationRateCardIndex(served rateCardServeState) (*rateCardLookupCache, bool) {
	sum := rateCardIndexHash(served)
	var pubToCanon map[string]string
	if served.gatewayPolicy != nil {
		pubToCanon = served.gatewayPolicy.PublicModelIDs
	}
	if served.feeds.rateCardEnabled() {
		s.rateCardIndexMu.Lock()
		cached := s.rateCardIndex
		s.rateCardIndexMu.Unlock()
		if cached != nil && cached.hash == sum {
			return cached, true
		}
		var card recommendationRateCardResponse
		if err := json.Unmarshal(served.feeds.RateCardJSON, &card); err != nil {
			return nil, false
		}
		signedVersion := card.Version
		routedKeys := mergeRoutedRowsIntoCard(&card, served.rewards, served.routed)
		built := buildRateCardLookupCache(sum, card, signedVersion, routedKeys, pubToCanon)
		s.rateCardIndexMu.Lock()
		s.rateCardIndex = built
		s.rateCardIndexMu.Unlock()
		return built, true
	}
	rewards, usdPerMillionCredits := billing.EffectiveRewardsConfig(served.rewards, served.routed), served.usdPerM
	rows := buildRecommendationRateCardRows(rewards)
	version := recommendationRateCardVersion(rows, billing.ParseShareBps(rewards.ProviderShare), billing.ParseMultiplierPPM(rewards.GlobalMultiplier), usdPerMillionCredits)
	card := recommendationRateCardResponse{
		Version:              version,
		PolicyVersion:        "autotune-policy-v1",
		GeneratedAt:          s.now().UTC().Format(time.RFC3339),
		USDPerMillionCredits: usdPerMillionCredits,
		Rows:                 rows,
	}
	routedKeys := make(map[string]bool, len(served.routed))
	for k := range served.routed {
		if _, isNative := served.rewards.RateCard[k]; !isNative && k != "default" {
			routedKeys[k] = true
		}
	}
	return buildRateCardLookupCache(sum, card, "", routedKeys, pubToCanon), true
}

func (s *Server) handleRateCardSig(w http.ResponseWriter, r *http.Request) {
	served := s.rateCardServeSnapshot()
	s.serveAutotuneFeedBytes(w, r, served.feeds.RateCardSig, served.feeds.rateCardEnabled())
}

func buildRecommendationRateCardRows(rewards config.RewardsConfig) map[string]recommendationRateCardRow {
	rows := make(map[string]recommendationRateCardRow, len(rewards.RateCard))
	providerShareBPS := billing.ParseShareBps(rewards.ProviderShare)
	globalMultiplierPPM := billing.ParseMultiplierPPM(rewards.GlobalMultiplier)
	keys := make([]string, 0, len(rewards.RateCard))
	for key := range rewards.RateCard {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		normalized := recommendationRateCardProjectionKey(key)
		if normalized == "" {
			continue
		}
		if normalized != key {
			continue
		}
		rows[normalized] = recommendationRateCardRowFromEntry(rewards.RateCard[key], providerShareBPS, globalMultiplierPPM)
	}
	for _, key := range keys {
		normalized := recommendationRateCardProjectionKey(key)
		if normalized == "" {
			continue
		}
		if _, exists := rows[normalized]; exists {
			continue
		}
		rows[normalized] = recommendationRateCardRowFromEntry(rewards.RateCard[key], providerShareBPS, globalMultiplierPPM)
	}
	return rows
}

func recommendationRateCardProjectionKey(key string) string {
	if key == "default" {
		return key
	}
	normalized := billing.NormalizeModelKey(key)
	if normalized == "default" {
		return ""
	}
	return normalized
}

func recommendationRateCardRowFromEntry(entry config.RateCardEntry, providerShareBPS, globalMultiplierPPM int64) recommendationRateCardRow {
	return recommendationRateCardRow{
		PromptRatePerMtok:         entry.PromptCreditsPerMtok,
		PromptCacheHitRatePerMtok: entry.EffectivePromptCacheHitCreditsPerMtok(),
		CompletionRatePerMtok:     entry.CompletionCreditsPerMtok,
		ProviderShareBPS:          providerShareBPS,
		GlobalMultiplierPPM:       globalMultiplierPPM,
	}
}

func recommendationRateCardVersion(rows map[string]recommendationRateCardRow, providerShareBPS, globalMultiplierPPM int64, usdPerMillionCredits float64) string {
	b, err := canonicalRecommendationRateCardVersionBytes(rows, providerShareBPS, globalMultiplierPPM, usdPerMillionCredits)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func canonicalRecommendationRateCardVersionBytes(rows map[string]recommendationRateCardRow, providerShareBPS, globalMultiplierPPM int64, usdPerMillionCredits float64) ([]byte, error) {
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString(`{"global_multiplier_ppm":`)
	b.WriteString(strconv.FormatInt(globalMultiplierPPM, 10))
	b.WriteString(`,"provider_share_bps":`)
	b.WriteString(strconv.FormatInt(providerShareBPS, 10))
	b.WriteString(`,"rows":{`)
	for i, key := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		encodedKey, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		row := rows[key]
		b.Write(encodedKey)
		b.WriteString(`:{"completion_rate_per_mtok":`)
		b.WriteString(strconv.FormatInt(row.CompletionRatePerMtok, 10))
		b.WriteString(`,"global_multiplier_ppm":`)
		b.WriteString(strconv.FormatInt(row.GlobalMultiplierPPM, 10))
		b.WriteString(`,"prompt_cache_hit_rate_per_mtok":`)
		b.WriteString(strconv.FormatInt(row.PromptCacheHitRatePerMtok, 10))
		b.WriteString(`,"prompt_rate_per_mtok":`)
		b.WriteString(strconv.FormatInt(row.PromptRatePerMtok, 10))
		b.WriteString(`,"provider_share_bps":`)
		b.WriteString(strconv.FormatInt(row.ProviderShareBPS, 10))
		b.WriteByte('}')
	}
	b.WriteString(`},"usd_per_million_credits":`)
	b.WriteString(strconv.FormatFloat(usdPerMillionCredits, 'f', -1, 64))
	b.WriteByte('}')
	return []byte(b.String()), nil
}
