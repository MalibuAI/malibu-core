package config

import (
	"strings"
	"testing"
)

func TestMediaRateCardValidateAndLookup(t *testing.T) {
	good := MediaRateCard{
		"img": {Kind: MediaKindImage, Images: []MediaImageRate{{Size: "1024x1024", Quality: "hd", CreditsPerImage: 5}}},
		"vid": {Kind: MediaKindVideo, Videos: []MediaVideoRate{
			{Resolution: "720p", MaxDurationSeconds: 5, CreditsPerSecond: 6},
			{Resolution: "720p", MaxDurationSeconds: 20, CreditsPerSecond: 5},
		}},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if p, ok := good.ImagePrice(" IMG ", "1024X1024", "HD"); !ok || p.UnitCredits != 5 {
		t.Fatalf("ImagePrice = %+v, %v", p, ok)
	}
	if _, ok := good.ImagePrice("img", "1024x1024", "standard"); ok {
		t.Fatal("unpriced quality resolved")
	}
	if p, ok := good.VideoPrice("vid", "720p", 5); !ok || p.UnitCredits != 6 || p.MaxDuration != 5 {
		t.Fatalf("VideoPrice(5) = %+v, %v", p, ok)
	}
	if p, ok := good.VideoPrice("vid", "720p", 6); !ok || p.UnitCredits != 5 || p.MaxDuration != 20 {
		t.Fatalf("VideoPrice(6) = %+v, %v", p, ok)
	}
	if _, ok := good.VideoPrice("vid", "720p", 21); ok {
		t.Fatal("duration above every tier resolved")
	}
	if _, ok := good.VideoPrice("img", "1024x1024", 1); ok {
		t.Fatal("image model resolved as video")
	}

	bad := map[string]MediaRateCard{
		"upper key":       {"IMG": good["img"]},
		"default key":     {"default": good["img"]},
		"bad kind":        {"x": {Kind: "audio"}},
		"image no rows":   {"x": {Kind: MediaKindImage}},
		"image mixed":     {"x": {Kind: MediaKindImage, Images: good["img"].Images, Videos: good["vid"].Videos}},
		"zero price":      {"x": {Kind: MediaKindImage, Images: []MediaImageRate{{Size: "a", Quality: "b"}}}},
		"huge price":      {"x": {Kind: MediaKindImage, Images: []MediaImageRate{{Size: "a", Quality: "b", CreditsPerImage: MaxMediaUnitCredits + 1}}}},
		"dup image":       {"x": {Kind: MediaKindImage, Images: []MediaImageRate{{Size: "a", Quality: "b", CreditsPerImage: 1}, {Size: "a", Quality: "b", CreditsPerImage: 2}}}},
		"empty quality":   {"x": {Kind: MediaKindImage, Images: []MediaImageRate{{Size: "a", CreditsPerImage: 1}}}},
		"video too long":  {"x": {Kind: MediaKindVideo, Videos: []MediaVideoRate{{Resolution: "a", MaxDurationSeconds: MaxMediaVideoSeconds + 1, CreditsPerSecond: 1}}}},
		"video zero tier": {"x": {Kind: MediaKindVideo, Videos: []MediaVideoRate{{Resolution: "a", CreditsPerSecond: 1}}}},
		"dup video":       {"x": {Kind: MediaKindVideo, Videos: []MediaVideoRate{{Resolution: "a", MaxDurationSeconds: 5, CreditsPerSecond: 1}, {Resolution: "a", MaxDurationSeconds: 5, CreditsPerSecond: 2}}}},
		// 11s at 8/s = 88 < 10s at 10/s = 100: a longer job would cost less.
		"cheaper longer tier": {"x": {Kind: MediaKindVideo, Videos: []MediaVideoRate{{Resolution: "a", MaxDurationSeconds: 10, CreditsPerSecond: 10}, {Resolution: "a", MaxDurationSeconds: 60, CreditsPerSecond: 8}}}},
	}
	for name, card := range bad {
		if err := card.Validate(); err == nil || !strings.Contains(err.Error(), "billing.media_rate_card") {
			t.Errorf("%s: Validate = %v, want error", name, err)
		}
	}

	if good.Digest() != good.Digest() || len(good.Digest()) != 64 || good.Digest() == (MediaRateCard{}).Digest() {
		t.Fatal("digest is not stable or does not depend on the table")
	}
	cryptoCard := MediaRateCard{
		"img": {Kind: MediaKindImage, CryptoOnly: true, Images: good["img"].Images},
		"vid": good["vid"],
	}
	if err := cryptoCard.Validate(); err != nil {
		t.Fatalf("Validate crypto card: %v", err)
	}
	if cryptoCard.Digest() == good.Digest() {
		t.Fatal("crypto_only did not change rate card digest")
	}
	if p, ok := cryptoCard.ImagePrice("img", "1024x1024", "hd"); !ok || !p.CryptoOnly {
		t.Fatalf("ImagePrice CryptoOnly = %+v, %v", p, ok)
	}
	if p, ok := cryptoCard.VideoPrice("vid", "720p", 5); !ok || p.CryptoOnly {
		t.Fatalf("VideoPrice CryptoOnly = %+v, %v", p, ok)
	}
}
