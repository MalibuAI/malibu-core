package buyer

import (
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

// GET /v1/media-rate-card publishes the buyer prices in force for image and
// video generation (billing.media_rate_card, SPEC-005 §2.1e) so clients can
// show an exact estimate before a job is submitted. It is the same table the
// media hold path prices from, so the published number and the charge cannot
// drift.
//
// It is deliberately a separate, unsigned document: the signed /v1/rate-card
// feed has a closed exact-key schema (SPEC-023 FeedSchema-A) that installed
// CLIs enforce, so media rows must never be added to it.

const mediaRateCardObject = "media_rate_card"

// maxMediaUSDPerMillionCredits bounds the published conversion rate so no
// derived USD figure can overflow to an infinity a client cannot encode.
const maxMediaUSDPerMillionCredits = 1e6

type mediaRateCardImageRow struct {
	Size            string  `json:"size"`
	Quality         string  `json:"quality"`
	CreditsPerImage int64   `json:"credits_per_image"`
	USDPerImage     float64 `json:"usd_per_image"`
}

type mediaRateCardVideoRow struct {
	Resolution         string  `json:"resolution"`
	MaxDurationSeconds int64   `json:"max_duration_seconds"`
	CreditsPerSecond   int64   `json:"credits_per_second"`
	USDPerSecond       float64 `json:"usd_per_second"`
}

// mediaRateCardAudio is the price of a voice model: speech per input
// character, transcription and realtime per second.
type mediaRateCardAudio struct {
	Unit           string  `json:"unit"`
	CreditsPerUnit int64   `json:"credits_per_unit"`
	USDPerUnit     float64 `json:"usd_per_unit"`
}

type mediaRateCardModel struct {
	Kind       string                  `json:"kind"`
	CryptoOnly bool                    `json:"crypto_only,omitempty"`
	Images     []mediaRateCardImageRow `json:"images,omitempty"`
	Videos     []mediaRateCardVideoRow `json:"videos,omitempty"`
	Audio      *mediaRateCardAudio     `json:"audio,omitempty"`
}

type mediaRateCardResponse struct {
	Object               string  `json:"object"`
	Currency             string  `json:"currency"`
	USDPerMillionCredits float64 `json:"usd_per_million_credits"`
	// Digest identifies the table in force; every media hold records the
	// same value (billing.media_rate_card digest), so a client can tell
	// which table an estimate came from.
	Digest string                        `json:"digest"`
	Models map[string]mediaRateCardModel `json:"models"`
}

// mediaCreditsUSD converts list credits to USD, rounded to whole micro-USD
// so float noise never reaches a client.
func mediaCreditsUSD(credits int64, usdPerMillionCredits float64) float64 {
	return math.Round(float64(credits)*usdPerMillionCredits) / 1e6
}

func buildMediaRateCardResponse(card config.MediaRateCard, usdPerMillionCredits float64, includeRestricted bool) mediaRateCardResponse {
	out := mediaRateCardResponse{
		Object:               mediaRateCardObject,
		Currency:             "usd",
		USDPerMillionCredits: usdPerMillionCredits,
		Digest:               card.Digest(),
		Models:               make(map[string]mediaRateCardModel, len(card)),
	}
	for model, e := range card {
		if e.Restricted && !includeRestricted {
			continue
		}
		m := mediaRateCardModel{Kind: e.Kind}
		if includeRestricted {
			m.CryptoOnly = e.CryptoOnly
		}
		switch e.Kind {
		case config.MediaKindImage:
			m.Images = make([]mediaRateCardImageRow, 0, len(e.Images))
			for _, r := range e.Images {
				m.Images = append(m.Images, mediaRateCardImageRow{
					Size: r.Size, Quality: r.Quality, CreditsPerImage: r.CreditsPerImage,
					USDPerImage: mediaCreditsUSD(r.CreditsPerImage, usdPerMillionCredits),
				})
			}
			sort.Slice(m.Images, func(i, j int) bool {
				if m.Images[i].Size != m.Images[j].Size {
					return m.Images[i].Size < m.Images[j].Size
				}
				return m.Images[i].Quality < m.Images[j].Quality
			})
		case config.MediaKindVideo:
			m.Videos = make([]mediaRateCardVideoRow, 0, len(e.Videos))
			for _, r := range e.Videos {
				m.Videos = append(m.Videos, mediaRateCardVideoRow{
					Resolution: r.Resolution, MaxDurationSeconds: r.MaxDurationSeconds, CreditsPerSecond: r.CreditsPerSecond,
					USDPerSecond: mediaCreditsUSD(r.CreditsPerSecond, usdPerMillionCredits),
				})
			}
			sort.Slice(m.Videos, func(i, j int) bool {
				if m.Videos[i].Resolution != m.Videos[j].Resolution {
					return m.Videos[i].Resolution < m.Videos[j].Resolution
				}
				return m.Videos[i].MaxDurationSeconds < m.Videos[j].MaxDurationSeconds
			})
		case config.MediaKindSpeech, config.MediaKindTranscription, config.MediaKindRealtime:
			unit := "second"
			if e.Kind == config.MediaKindSpeech {
				unit = "character"
			}
			m.Audio = &mediaRateCardAudio{Unit: unit, CreditsPerUnit: e.CreditsPerUnit, USDPerUnit: mediaCreditsUSD(e.CreditsPerUnit, usdPerMillionCredits)}
		default:
			continue
		}
		out.Models[model] = m
	}
	return out
}

func (s *Server) handleMediaRateCard(w http.ResponseWriter, r *http.Request) {
	store, _, _ := s.billingState()
	_, _, usdPerM := s.recommendationRateCardState()
	var card config.MediaRateCard
	if store != nil {
		card = store.MediaRateCard()
	}
	// usd_per_million_credits must be a usable positive rate; without one
	// no USD figure can be stated, so the endpoint reports itself
	// unavailable instead of publishing zeros.
	if store == nil || !(usdPerM > 0) || usdPerM > maxMediaUSDPerMillionCredits {
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusServiceUnavailable, "media_rate_card_unavailable", "Media prices are unavailable")
		return
	}
	includeRestricted := strings.TrimSpace(s.gatewayServiceToken) != "" &&
		auth.GatewayInternalBearerMatches(r.Header, s.gatewayServiceToken) != auth.BearerKindNone
	body, err := json.Marshal(buildMediaRateCardResponse(card, usdPerM, includeRestricted))
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusServiceUnavailable, "media_rate_card_unavailable", "Media prices are unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Add("Vary", "Authorization")
	if includeRestricted {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=60")
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}
