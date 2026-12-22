package config

import "testing"

func TestMediaRateCardVoiceValidation(t *testing.T) {
	ok := MediaRateCard{"tts": {Kind: MediaKindSpeech, CreditsPerUnit: 15}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	img := []MediaImageRate{{Size: "1024x1024", Quality: "hd", CreditsPerImage: 1}}
	for name, e := range map[string]MediaRateCardEntry{
		"no price":            {Kind: MediaKindSpeech},
		"negative price":      {Kind: MediaKindRealtime, CreditsPerUnit: -1},
		"price over bound":    {Kind: MediaKindTranscription, CreditsPerUnit: MaxMediaUnitCredits + 1},
		"image rows on voice": {Kind: MediaKindSpeech, CreditsPerUnit: 1, Images: img},
		"unit price on image": {Kind: MediaKindImage, CreditsPerUnit: 1, Images: img},
		"unknown kind":        {Kind: "music", CreditsPerUnit: 1},
	} {
		if err := (MediaRateCard{"m": e}).Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// The digest of a table without voice rows must not move: stored holds
	// record it. The value is the sha256 of the pre-voice canonical JSON.
	legacy := MediaRateCard{"m": {Kind: MediaKindImage, Images: img}}
	if got, want := legacy.Digest(), "e28722a54c0ff96588673f6bc31aab13492faaea059e5b3531f8fce1da77dc28"; got != want {
		t.Fatalf("legacy digest = %s, want %s", got, want)
	}
}
