package ws_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/config"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
)

// firstMessageStore counts credential-bootstrap mint transactions.
type firstMessageStore struct {
	*auth.Store
	mints *int
}

func (s firstMessageStore) MintBootstrapToken(ctx context.Context, req auth.BootstrapMintRequest) (auth.BootstrapMint, error) {
	*s.mints++
	return s.Store.MintBootstrapToken(ctx, req)
}

func newFirstMessageHarness(t *testing.T) (providerHarness, firstMessageStore, auth.ReferralPolicy) {
	t.Helper()
	store := firstMessageStore{Store: openRevokedIdentityStore(t), mints: new(int)}
	policy := revokedIdentityPolicy()
	h := newProviderHarnessWithServerOptions(t, store, []providerws.Option{
		providerws.WithReferralPolicy(policy),
	}, func(cfg *config.Config) { liveBootstrapPosture(cfg) })
	t.Cleanup(h.HTTP.Close)
	return h, store, policy
}

func codeWithOtherTag(t *testing.T, policy auth.ReferralPolicy) string {
	t.Helper()
	policy.HMACKeys = map[string]string{policy.CurrentKeyID: strings.Repeat("x", 32)}
	code, err := auth.EncodeReferralCode(policy, auth.ReferralTypeSeed, policy.CurrentKeyID, "seedtag")
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// SPEC-003 FR-C9.7, FR-C9.8: a code with an invalid format or tag is refused
// on the first message, before a challenge.
func TestFirstMessageReferralCodeFormatAndTag(t *testing.T) {
	h, store, policy := newFirstMessageHarness(t)
	const bootstrapID = "mp-000000000000000000000000000000e1"
	for _, kind := range []string{"v1", "v2", "bootstrap"} {
		for name, code := range map[string]string{"malformed": "not-a-referral-code", "tag": codeWithOtherTag(t, policy)} {
			t.Run(kind+"_"+name, func(t *testing.T) {
				msg, wantReason := validHello("code-provider"), "invalid_token"
				switch kind {
				case "v2":
					msg = validAuthInitialWithFreshKey(t, "code-provider")
				case "bootstrap":
					msg, wantReason = credentialBootstrapInitial(t, bootstrapID, make([]byte, 32)), "referral_invalid"
				}
				msg["referral_code"] = code
				_, got := sendFirstMessage(t, h.HTTP.URL, "", msg, 1)
				if !got.closed || len(got.texts) != 0 || got.closeCode != providerws.CloseInvalidToken || got.closeReason != wantReason {
					t.Fatalf("outcome = %+v, want close %s before any reply", got, wantReason)
				}
			})
		}
	}
	if *store.mints != 0 {
		t.Fatalf("mints = %d, want 0", *store.mints)
	}
	if records := h.Provider.Admission().Records(nil); len(records) != 0 {
		t.Fatalf("provisional records = %+v, want none", records)
	}
}

// A credential bootstrap without a code gets a challenge only for a stored
// identity that is not yet confirmed.
func TestCredentialBootstrapWithoutCodeNeedsUnconfirmedIdentity(t *testing.T) {
	h, store, policy := newFirstMessageHarness(t)
	const providerID = "mp-000000000000000000000000000000e2"
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(name string, key ed25519.PublicKey, reason string) {
		t.Helper()
		before := *store.mints
		_, got := sendFirstMessage(t, h.HTTP.URL, "", credentialBootstrapInitial(t, providerID, key), 1)
		if !got.closed || got.closeCode != providerws.CloseInvalidToken || got.closeReason != reason || *store.mints != before {
			t.Fatalf("%s: outcome = %+v mints = %d, want close %s without a mint", name, got, *store.mints-before, reason)
		}
	}
	exchange := func(code string) providerws.AuthResponse {
		t.Helper()
		initial := credentialBootstrapInitial(t, providerID, pub)
		if code != "" {
			initial["referral_code"] = code
		}
		conn, got := sendFirstMessage(t, h.HTTP.URL, "", initial, 1)
		if got.closed {
			t.Fatalf("outcome = %+v, want auth_challenge", got)
		}
		var challenge providerws.AuthChallenge
		if err := json.Unmarshal(got.texts[0], &challenge); err != nil {
			t.Fatal(err)
		}
		fields := signedCredentialBootstrapProofFields(t, priv, providerID, challenge, initial)
		if code != "" {
			fields["referral_code"] = code
		}
		writeAuthProofWithFields(t, conn, challenge, providerID, nil, fields)
		return readAuthResponse(t, conn)
	}

	refused("no identity", pub, "referral_required")
	if got := exchange(seedRevokedIdentityReferral(t, store.Store, policy, "seedrecovery")); got.Status != "accepted" {
		t.Fatalf("mint = %+v", got)
	}
	refused("other key", otherPub, "bootstrap_identity_mismatch")
	recovered := exchange("")
	if recovered.Status != "accepted" || recovered.AssignedProviderToken == "" {
		t.Fatalf("recovery = %+v", recovered)
	}
	if err := store.MarkTokenUsed(context.Background(), recovered.AssignedProviderToken); err != nil {
		t.Fatal(err)
	}
	refused("confirmed identity", pub, "bootstrap_token_used")
}
