package buyer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

func mediaRateCardTestStore(t *testing.T, card config.MediaRateCard) *billing.Store {
	t.Helper()
	reqLog, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatalf("open request log: %v", err)
	}
	t.Cleanup(func() { _ = reqLog.Close() })
	store, err := billing.NewStore(reqLog.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	store.SetMediaRateCard(card)
	return store
}

func TestMediaRateCardServesBillingTable(t *testing.T) {
	card := config.MediaRateCard{
		"img-a": {Kind: config.MediaKindImage, Images: []config.MediaImageRate{
			{Size: "1536x1024", Quality: "low", CreditsPerImage: 30000},
			{Size: "1024x1024", Quality: "high", CreditsPerImage: 190000},
			{Size: "1024x1024", Quality: "low", CreditsPerImage: 20000},
		}},
		"vid-a": {Kind: config.MediaKindVideo, Videos: []config.MediaVideoRate{
			{Resolution: "1280x720", MaxDurationSeconds: 10, CreditsPerSecond: 80000},
			{Resolution: "1280x720", MaxDurationSeconds: 5, CreditsPerSecond: 90000},
		}},
	}
	if err := card.Validate(); err != nil {
		t.Fatalf("fixture invalid: %v", err)
	}
	store := mediaRateCardTestStore(t, card)
	s := NewServer(nil, zerolog.Nop(), time.Unix(1716768000, 0), WithBilling(store, config.RewardsConfig{}), WithRateCardUSDPerMillionCredits(1.0))

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Fatalf("Cache-Control = %q", got)
	}
	var doc mediaRateCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Object != "media_rate_card" || doc.Currency != "usd" || doc.USDPerMillionCredits != 1.0 || len(doc.Models) != 2 || doc.Digest != card.Digest() {
		t.Fatalf("doc header = %+v", doc)
	}
	img := doc.Models["img-a"]
	if img.Kind != "image" || len(img.Images) != 3 || len(img.Videos) != 0 {
		t.Fatalf("image entry = %+v", img)
	}
	// Rows are sorted by size, then quality.
	want := []mediaRateCardImageRow{
		{Size: "1024x1024", Quality: "high", CreditsPerImage: 190000, USDPerImage: 0.19},
		{Size: "1024x1024", Quality: "low", CreditsPerImage: 20000, USDPerImage: 0.02},
		{Size: "1536x1024", Quality: "low", CreditsPerImage: 30000, USDPerImage: 0.03},
	}
	for i, w := range want {
		if img.Images[i] != w {
			t.Fatalf("images[%d] = %+v, want %+v", i, img.Images[i], w)
		}
	}
	vid := doc.Models["vid-a"]
	if vid.Kind != "video" || len(vid.Videos) != 2 {
		t.Fatalf("video entry = %+v", vid)
	}
	if vid.Videos[0] != (mediaRateCardVideoRow{Resolution: "1280x720", MaxDurationSeconds: 5, CreditsPerSecond: 90000, USDPerSecond: 0.09}) ||
		vid.Videos[1] != (mediaRateCardVideoRow{Resolution: "1280x720", MaxDurationSeconds: 10, CreditsPerSecond: 80000, USDPerSecond: 0.08}) {
		t.Fatalf("video rows = %+v", vid.Videos)
	}

	head := httptest.NewRecorder()
	s.Handler().ServeHTTP(head, httptest.NewRequest(http.MethodHead, "/v1/media-rate-card", nil))
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD = %d, %d body bytes", head.Code, head.Body.Len())
	}
}

func TestMediaRateCardEmptyTableIsEmptyObject(t *testing.T) {
	store := mediaRateCardTestStore(t, nil)
	s := NewServer(nil, zerolog.Nop(), time.Unix(1716768000, 0), WithBilling(store, config.RewardsConfig{}), WithRateCardUSDPerMillionCredits(1.0))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["models"]) != "{}" {
		t.Fatalf("models = %s, want {}", raw["models"])
	}
}

func TestMediaRateCardUnavailableWithoutBillingOrRate(t *testing.T) {
	store := mediaRateCardTestStore(t, nil)
	cases := map[string][]Option{
		"no billing store": {WithRateCardUSDPerMillionCredits(1.0)},
		"zero credit rate": {WithBilling(store, config.RewardsConfig{}), WithRateCardUSDPerMillionCredits(0)},
		"huge credit rate": {WithBilling(store, config.RewardsConfig{}), WithRateCardUSDPerMillionCredits(1e300)},
	}
	for name, opts := range cases {
		s := NewServer(nil, zerolog.Nop(), time.Unix(1716768000, 0), opts...)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d", name, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s: Cache-Control = %q", name, got)
		}
	}
}

func TestMediaRateCardHidesRestrictedEntriesWithoutGatewayToken(t *testing.T) {
	card := config.MediaRateCard{
		"img-public": {Kind: config.MediaKindImage, Images: []config.MediaImageRate{{Size: "1024x1024", Quality: "low", CreditsPerImage: 10000}}},
		"img-partner": {
			Kind: config.MediaKindImage, CryptoOnly: true, Restricted: true,
			Images: []config.MediaImageRate{{Size: "1024x1024", Quality: "standard", CreditsPerImage: 20000}},
		},
	}
	store := mediaRateCardTestStore(t, card)
	s := NewServer(nil, zerolog.Nop(), time.Unix(1716768000, 0),
		WithBilling(store, config.RewardsConfig{}),
		WithRateCardUSDPerMillionCredits(1.0),
		WithGatewayServiceToken("gw-rate-secret"),
	)

	// Unauthenticated request hides Restricted entry and crypto_only field.
	pubRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(pubRec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if pubRec.Code != http.StatusOK || pubRec.Header().Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("pub = %d headers=%v", pubRec.Code, pubRec.Header())
	}
	var pubDoc mediaRateCardResponse
	if err := json.Unmarshal(pubRec.Body.Bytes(), &pubDoc); err != nil {
		t.Fatal(err)
	}
	if _, ok := pubDoc.Models["img-partner"]; ok {
		t.Fatalf("unauthenticated /v1/media-rate-card leaked restricted model")
	}
	if _, ok := pubDoc.Models["img-public"]; !ok {
		t.Fatalf("missing public model")
	}

	// Authenticated gateway request receives restricted entry with no-store.
	authReq := httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil)
	authReq.Header.Set("Authorization", "Bearer gw-rate-secret")
	authRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK || authRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("auth = %d headers=%v", authRec.Code, authRec.Header())
	}
	var authDoc mediaRateCardResponse
	if err := json.Unmarshal(authRec.Body.Bytes(), &authDoc); err != nil {
		t.Fatal(err)
	}
	if e, ok := authDoc.Models["img-partner"]; !ok || !e.CryptoOnly {
		t.Fatalf("authenticated gateway missing restricted model or crypto_only: %+v", authDoc.Models)
	}
}
