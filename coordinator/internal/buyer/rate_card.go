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

func (s *Server) handleRateCard(w http.ResponseWriter, r *http.Request) {
	served := s.rateCardServeSnapshot()
	modelQuery := strings.TrimSpace(r.URL.Query().Get("model"))
	if modelQuery != "" && r.Method == http.MethodGet {
		card, ok := s.recommendationRateCardSnapshot(served)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "rate_card_unavailable", "Signed rate card invalid")
			return
		}
		resolvedKey, row, found := resolveRateCardLookupRow(card.Rows, modelQuery)
		if !found {
			writeError(w, http.StatusNotFound, "model_not_found", "Requested model has no rate-card row")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(recommendationRateCardModelResponse{
			Version:              card.Version,
			PolicyVersion:        card.PolicyVersion,
			GeneratedAt:          card.GeneratedAt,
			USDPerMillionCredits: card.USDPerMillionCredits,
			Model:                modelQuery,
			ResolvedKey:          resolvedKey,
			Row:                  row,
			Rows:                 map[string]recommendationRateCardRow{modelQuery: row},
		})
		return
	}
	if served.feeds.rateCardEnabled() {
		s.serveAutotuneFeedBytes(w, r, served.feeds.RateCardJSON, true)
		return
	}

	rewards, usdPerMillionCredits := served.rewards, served.usdPerM
	rows := buildRecommendationRateCardRows(rewards)
	version := recommendationRateCardVersion(rows, billing.ParseShareBps(rewards.ProviderShare), billing.ParseMultiplierPPM(rewards.GlobalMultiplier), usdPerMillionCredits)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(recommendationRateCardResponse{
		Version:              version,
		PolicyVersion:        "autotune-policy-v1",
		GeneratedAt:          s.now().UTC().Format(time.RFC3339),
		USDPerMillionCredits: usdPerMillionCredits,
		Rows:                 rows,
	})
}

func (s *Server) recommendationRateCardSnapshot(served rateCardServeState) (recommendationRateCardResponse, bool) {
	if served.feeds.rateCardEnabled() {
		var card recommendationRateCardResponse
		if err := json.Unmarshal(served.feeds.RateCardJSON, &card); err != nil {
			return recommendationRateCardResponse{}, false
		}
		return card, true
	}
	rewards, usdPerMillionCredits := served.rewards, served.usdPerM
	rows := buildRecommendationRateCardRows(rewards)
	version := recommendationRateCardVersion(rows, billing.ParseShareBps(rewards.ProviderShare), billing.ParseMultiplierPPM(rewards.GlobalMultiplier), usdPerMillionCredits)
	return recommendationRateCardResponse{
		Version:              version,
		PolicyVersion:        "autotune-policy-v1",
		GeneratedAt:          s.now().UTC().Format(time.RFC3339),
		USDPerMillionCredits: usdPerMillionCredits,
		Rows:                 rows,
	}, true
}

func resolveRateCardLookupRow(rows map[string]recommendationRateCardRow, model string) (string, recommendationRateCardRow, bool) {
	query := strings.TrimSpace(model)
	if query == "" || len(rows) == 0 {
		return "", recommendationRateCardRow{}, false
	}
	allowDefault := strings.EqualFold(query, "default")
	if row, ok := rows[query]; ok && (allowDefault || query != "default") {
		return query, row, true
	}
	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allowDefault && k == "default" {
			continue
		}
		if strings.EqualFold(k, query) {
			return k, rows[k], true
		}
	}
	norm := billing.NormalizeModelKey(query)
	if norm != "" && (allowDefault || norm != "default") {
		if row, ok := rows[norm]; ok {
			return norm, row, true
		}
		for _, k := range keys {
			if !allowDefault && k == "default" {
				continue
			}
			if strings.EqualFold(k, norm) || billing.NormalizeModelKey(k) == norm {
				return k, rows[k], true
			}
		}
	}
	for _, alias := range billing.ModelAliases(query) {
		if !allowDefault && alias == "default" {
			continue
		}
		if row, ok := rows[alias]; ok {
			return alias, row, true
		}
	}
	return "", recommendationRateCardRow{}, false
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
