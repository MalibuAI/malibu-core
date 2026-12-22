package billing

import (
	"context"
	"errors"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func voiceRateCard() config.MediaRateCard {
	card := testMediaRateCard()
	card["tts-model"] = config.MediaRateCardEntry{Kind: config.MediaKindSpeech, CreditsPerUnit: 15}
	card["stt-model"] = config.MediaRateCardEntry{Kind: config.MediaKindTranscription, CreditsPerUnit: 4}
	card["rt-model"] = config.MediaRateCardEntry{Kind: config.MediaKindRealtime, CreditsPerUnit: 900}
	return card
}

func voiceAdmission(account, req, kind, model string, units int64) MediaHoldAdmission {
	return MediaHoldAdmission{
		AccountID: account, RequestID: req, Model: model, Kind: kind,
		Size: config.MediaAudioSize, Units: units, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
	}
}

func TestVoiceMediaHoldsChargeDeliveredUnits(t *testing.T) {
	store := openMediaTestStore(t)
	card := voiceRateCard()
	if err := card.Validate(); err != nil {
		t.Fatal(err)
	}
	store.SetMediaRateCard(card)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-v", 1_000_000)
	want := int64(1_000_000)
	for _, tc := range []struct {
		kind, model             string
		units, delivered, price int64
	}{
		{config.MediaKindSpeech, "tts-model", 1200, 1200, 15},
		{config.MediaKindTranscription, "stt-model", 600, 37, 4},
		{config.MediaKindRealtime, "rt-model", 60, 21, 900},
	} {
		h, err := store.AdmitMediaHold(ctx, voiceAdmission("acct-v", "req-"+tc.kind, tc.kind, tc.model, tc.units))
		if err != nil {
			t.Fatalf("%s admit: %v", tc.kind, err)
		}
		if h.Kind != tc.kind || h.UnitCredits != tc.price || h.BoundCredits != tc.units*tc.price {
			t.Fatalf("%s hold = %+v", tc.kind, h)
		}
		c, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: tc.delivered, Now: mediaTestNow})
		if err != nil {
			t.Fatalf("%s close: %v", tc.kind, err)
		}
		if c.Kind != tc.kind || c.GrossCredits != tc.delivered*tc.price || c.RefundedCredits != (tc.units-tc.delivered)*tc.price {
			t.Fatalf("%s charge = %+v", tc.kind, c)
		}
		want -= c.GrossCredits
		if b := mustBalance(t, store, "acct-v"); b.Available() != want {
			t.Fatalf("%s balance = %d, want %d", tc.kind, b.Available(), want)
		}
	}
	var floor int64
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractVoiceMedia {
		t.Fatalf("compat floor after a voice hold = %d, %v", floor, err)
	}
}

func TestVoiceMediaAdmissionRefusals(t *testing.T) {
	store := openMediaTestStore(t)
	store.SetMediaRateCard(voiceRateCard())
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-v", 100_000)
	base := voiceAdmission("acct-v", "req", config.MediaKindSpeech, "tts-model", 10)
	for name, tc := range map[string]struct {
		edit func(*MediaHoldAdmission)
		want error
	}{
		"unknown model":       {func(a *MediaHoldAdmission) { a.Model = "nope" }, ErrMediaUnpriced},
		"kind mismatch":       {func(a *MediaHoldAdmission) { a.Kind = config.MediaKindRealtime }, ErrMediaUnpriced},
		"image model as tts":  {func(a *MediaHoldAdmission) { a.Model = "img-model" }, ErrMediaUnpriced},
		"zero units":          {func(a *MediaHoldAdmission) { a.Units = 0 }, ErrMediaInvalid},
		"too many characters": {func(a *MediaHoldAdmission) { a.Units = config.MaxMediaSpeechCharacters + 1 }, ErrMediaInvalid},
		"segment too long": {func(a *MediaHoldAdmission) {
			a.Kind, a.Model, a.Units = config.MediaKindRealtime, "rt-model", config.MaxMediaRealtimeSeconds+1
		}, ErrMediaInvalid},
		"quality":      {func(a *MediaHoldAdmission) { a.Quality = "hd" }, ErrMediaInvalid},
		"other size":   {func(a *MediaHoldAdmission) { a.Size = "large" }, ErrMediaInvalid},
		"over balance": {func(a *MediaHoldAdmission) { a.Units = 90_000 }, ErrMediaInsufficientPrepaid},
	} {
		in := base
		in.RequestID = "req-" + name
		tc.edit(&in)
		if _, err := store.AdmitMediaHold(ctx, in); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	if b := mustBalance(t, store, "acct-v"); b.Available() != 100_000 {
		t.Fatalf("a refused admit moved the balance: %d", b.Available())
	}
}

// A database written before the voice kinds keeps its rows, accepts voice
// rows after the widening, and records no new compat floor until one exists.
func TestVoiceMediaWidensLegacyKindCheck(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-v", 1_000_000)
	var reverse []schemaCheckWidening
	for _, w := range mediaVoiceKindWidenings {
		reverse = append(reverse, schemaCheckWidening{table: w.table, from: w.to, to: w.from})
	}
	if err := store.widenSchemaChecks(ctx, reverse, 0); err != nil {
		t.Fatal(err)
	}
	old := admitImage(t, store, "acct-v", "img-old", 1)
	store.SetMediaRateCard(voiceRateCard())
	in := voiceAdmission("acct-v", "tts-1", config.MediaKindSpeech, "tts-model", 10)
	if _, err := store.AdmitMediaHold(ctx, in); err == nil {
		t.Fatal("the legacy CHECK accepted a voice hold; the test does not exercise the widening")
	}
	for i := 0; i < 2; i++ { // idempotent
		if err := store.ensureMediaBillingTables(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var floor int64
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor >= billingCompatContractVoiceMedia {
		t.Fatalf("compat floor after widening alone = %d, %v", floor, err)
	}
	if _, err := store.AdmitMediaHold(ctx, in); err != nil {
		t.Fatalf("voice hold after widening: %v", err)
	}
	if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: old.HoldID, Outcome: MediaOutcomeSucceeded, DeliveredUnits: 1, Now: mediaTestNow}); err != nil {
		t.Fatalf("pre-widening hold no longer closes: %v", err)
	}
}
