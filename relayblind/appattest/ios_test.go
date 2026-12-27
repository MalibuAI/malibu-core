package appattest_test

import (
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-relayblind/appattest"
	"github.com/augstar/macprovider-relayblind/appattest/appattesttest"
)

const iosAppID = "TEAMPREFIX.tech.malibu.ios"

func iosFixture(t *testing.T) (*appattesttest.Fixture, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	f, err := appattesttest.NewFixtureAt(now)
	if err != nil {
		t.Fatal(err)
	}
	return f, now
}

func iosInput(f *appattesttest.Fixture, now time.Time, att appattesttest.Attestation, cdh []byte) appattest.AttestationInput {
	return appattest.AttestationInput{Attestation: att.Object, KeyID: att.KeyID, ClientDataHash: cdh, AppID: iosAppID, Now: now, Root: f.Root}
}

func TestVerifyIOSAttestation(t *testing.T) {
	f, now := iosFixture(t)
	cdh := sha256.Sum256([]byte("challenge"))
	// An iOS key has no macOS aclBlob and may carry any validation category.
	cat := uint32(1)
	att, err := f.Attest(appattesttest.AttestOptions{AppID: iosAppID, ClientDataHash: cdh[:], NoACL: true, Category: &cat})
	if err != nil {
		t.Fatal(err)
	}
	key, err := appattest.VerifyIOSAttestation(iosInput(f, now, att, cdh[:]), false)
	if err != nil {
		t.Fatalf("valid iOS attestation refused: %v", err)
	}
	if key.Development || len(key.PublicKey) != 65 {
		t.Fatalf("attested key = %+v", key)
	}
	// The macOS entry point still refuses it (no SIP aclBlob).
	if _, err := appattest.VerifyAttestation(iosInput(f, now, att, cdh[:])); err == nil {
		t.Fatal("macOS policy accepted a key without the aclBlob")
	}
}

func TestVerifyIOSAttestationDevelopmentAAGUID(t *testing.T) {
	f, now := iosFixture(t)
	cdh := sha256.Sum256([]byte("challenge"))
	dev := appattesttest.DevelopmentAAGUID
	att, err := f.Attest(appattesttest.AttestOptions{AppID: iosAppID, ClientDataHash: cdh[:], NoACL: true, AAGUID: &dev})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appattest.VerifyIOSAttestation(iosInput(f, now, att, cdh[:]), false); !errors.Is(err, appattest.ErrAttestationInvalid) {
		t.Fatalf("development AAGUID accepted without allowDevelopment: %v", err)
	}
	key, err := appattest.VerifyIOSAttestation(iosInput(f, now, att, cdh[:]), true)
	if err != nil || !key.Development {
		t.Fatalf("development AAGUID with allowDevelopment = %+v, %v", key, err)
	}
	// The macOS policy never accepts the development AAGUID.
	att2, err := f.Attest(appattesttest.AttestOptions{AppID: iosAppID, ClientDataHash: cdh[:], AAGUID: &dev})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appattest.VerifyAttestation(iosInput(f, now, att2, cdh[:])); err == nil {
		t.Fatal("macOS policy accepted the development AAGUID")
	}
}

func TestVerifyIOSAttestationRefusals(t *testing.T) {
	f, now := iosFixture(t)
	cdh := sha256.Sum256([]byte("challenge"))
	other := sha256.Sum256([]byte("other"))
	junk := [16]byte{'x'}
	cases := map[string]struct {
		opts appattesttest.AttestOptions
		edit func(*appattest.AttestationInput)
	}{
		"wrong app id":     {opts: appattesttest.AttestOptions{AppID: "TEAMPREFIX.tech.malibu.app"}},
		"wrong nonce":      {opts: appattesttest.AttestOptions{WrongNonce: true}},
		"no nonce":         {opts: appattesttest.AttestOptions{NoNonce: true}},
		"counter not zero": {opts: appattesttest.AttestOptions{Counter: 1}},
		"other aaguid":     {opts: appattesttest.AttestOptions{AAGUID: &junk}},
		"no AT flag":       {opts: appattesttest.AttestOptions{ClearATFlag: true}},
		"other credential": {opts: appattesttest.AttestOptions{OtherCredential: true}},
		"leaf expired":     {opts: appattesttest.AttestOptions{LeafExpired: true}},
		"leaf is a CA":     {opts: appattesttest.AttestOptions{LeafIsCA: true}},
		"no intermediate":  {opts: appattesttest.AttestOptions{NoIntermediate: true}},
		"extra top key":    {opts: appattesttest.AttestOptions{ExtraTopKey: true}},
		"empty receipt":    {opts: appattesttest.AttestOptions{EmptyReceipt: true}},
		"client data":      {edit: func(in *appattest.AttestationInput) { in.ClientDataHash = other[:] }},
		"short client":     {edit: func(in *appattest.AttestationInput) { in.ClientDataHash = cdh[:16] }},
		"other root":       {edit: func(in *appattest.AttestationInput) { in.Root = f.Inter }},
		"key id":           {edit: func(in *appattest.AttestationInput) { in.KeyID = other[:] }},
		"too early":        {edit: func(in *appattest.AttestationInput) { in.Now = now.Add(-48 * time.Hour) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			opts := tc.opts
			if opts.AppID == "" {
				opts.AppID = iosAppID
			}
			opts.ClientDataHash = cdh[:]
			opts.NoACL = true
			att, err := f.Attest(opts)
			if err != nil {
				t.Fatal(err)
			}
			in := iosInput(f, now, att, cdh[:])
			if tc.edit != nil {
				tc.edit(&in)
			}
			if _, err := appattest.VerifyIOSAttestation(in, true); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestIOSAssertionRoundTrip(t *testing.T) {
	f, now := iosFixture(t)
	cdh := sha256.Sum256([]byte("challenge"))
	att, err := f.Attest(appattesttest.AttestOptions{AppID: iosAppID, ClientDataHash: cdh[:], NoACL: true})
	if err != nil {
		t.Fatal(err)
	}
	key, err := appattest.VerifyIOSAttestation(iosInput(f, now, att, cdh[:]), false)
	if err != nil {
		t.Fatal(err)
	}
	next := sha256.Sum256([]byte("next challenge"))
	assertion, err := appattesttest.Assert(att.Key, iosAppID, 1, next[:])
	if err != nil {
		t.Fatal(err)
	}
	counter, err := appattest.VerifyAssertion(appattest.AssertionInput{Assertion: assertion, PublicKey: key.PublicKey, ClientDataHash: next[:], AppID: iosAppID})
	if err != nil || counter != 1 {
		t.Fatalf("assertion = %d, %v", counter, err)
	}
	if _, err := appattest.VerifyAssertion(appattest.AssertionInput{Assertion: assertion, PublicKey: key.PublicKey, ClientDataHash: cdh[:], AppID: iosAppID}); err == nil {
		t.Fatal("assertion verified against other client data")
	}
}
