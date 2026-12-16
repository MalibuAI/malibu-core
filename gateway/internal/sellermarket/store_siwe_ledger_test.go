package sellermarket

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	dcrecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(context.Background(), filepath.Join(t.TempDir(), "seller.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testOffer(id, account, fp string) Offer {
	return Offer{
		ID: id, SellerAccountID: account, ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "gpt-5.1", UpstreamModel: "gpt-5.1",
		EncryptedKey: "ct", KeyFingerprint: fp, KeyLast4: "abcd",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 5_000,
		TermsVersion: SellerTermsVersion, AckProviderTermsAt: testAckAt, AckPersistsStateAt: testAckAt,
	}
}

var testAckAt = time.Unix(1_700_000_000, 0).UTC()

func TestStoreOfferCRUDAndGlobalCredentialUniqueness(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	o, err := s.CreateOffer(ctx, testOffer("off_1", "acct_a", "fp1"))
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	if !o.Healthy || o.Status != OfferStatusActive || o.PricingMode != PricingModeCostMultiplier || o.CostMultiplierBps != 5_000 {
		t.Fatalf("unexpected defaults: %+v", o)
	}
	// Same credential listed by a different seller is still a duplicate.
	if _, err := s.CreateOffer(ctx, testOffer("off_2", "acct_b", "fp1")); !errors.Is(err, ErrDuplicateOffer) {
		t.Fatalf("want ErrDuplicateOffer, got %v", err)
	}
	other := testOffer("off_3", "acct_a", "fp1")
	other.Model = "gpt-5.1-mini"
	if _, err := s.CreateOffer(ctx, other); err != nil {
		t.Fatalf("same key on other model should be allowed: %v", err)
	}
	if _, err := s.GetOfferForAccount(ctx, "acct_b", "off_1"); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("cross-account read must be not found, got %v", err)
	}
	list, _ := s.ListOffersByAccount(ctx, "acct_a")
	if len(list) != 2 {
		t.Fatalf("ListOffersByAccount = %d", len(list))
	}
	raw, _ := json.Marshal(o)
	if strings.Contains(string(raw), `"ct"`) || strings.Contains(string(raw), "fp1") {
		t.Fatalf("offer JSON leaked key material: %s", raw)
	}

	bad := testOffer("off_4", "acct_a", "fp4")
	bad.PricingMode, bad.CostMultiplierBps = PricingModeCostMultiplier, 7_001
	if _, err := s.CreateOffer(ctx, bad); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("want ErrInvalidOffer for multiplier, got %v", err)
	}
	bad.PricingMode, bad.CostMultiplierBps = PricingModeBuyback, DefaultBuybackBps
	if _, err := s.CreateOffer(ctx, bad); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("want ErrInvalidOffer for retired buyback, got %v", err)
	}
	bad.PricingMode, bad.CostMultiplierBps, bad.CapDailyCredits = PricingModeCostMultiplier, 5_000, -1
	if _, err := s.CreateOffer(ctx, bad); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("want ErrInvalidOffer for cap, got %v", err)
	}

	if err := s.DeleteOffer(ctx, "acct_b", "off_1"); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("cross-account delete must fail, got %v", err)
	}
	if err := s.DeleteOffer(ctx, "acct_a", "off_1"); err != nil {
		t.Fatalf("DeleteOffer: %v", err)
	}
}

func TestStoreUpdateOfferPatchRules(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if _, err := s.CreateOffer(ctx, testOffer("off_1", "acct_a", "fp1")); err != nil {
		t.Fatal(err)
	}
	mode := PricingModeCostMultiplier
	m := 6_000
	capCredits := int64(25 * CreditsPerUSD)
	o, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{PricingMode: &mode, CostMultiplierBps: &m, CapDailyCredits: &capCredits})
	if err != nil || o.CostMultiplierBps != 6_000 || o.EffectiveCostBps() != 6_000 || o.CapDailyCredits != 25*CreditsPerUSD || o.SellerEarnedCredits(1_000_001) != 600_000 {
		t.Fatalf("UpdateOffer = %+v, %v", o, err)
	}
	bb := PricingModeBuyback
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{PricingMode: &bb, CostMultiplierBps: &m}); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("retired buyback with multiplier must be rejected: %v", err)
	}
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{PricingMode: &bb}); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("retired buyback patch must be rejected: %v", err)
	}
	if _, err := s.UpdateOffer(ctx, "acct_b", "off_1", OfferPatch{CapDailyCredits: &capCredits}); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("cross-account patch must be not found, got %v", err)
	}
	weird := "system:chronic_failure"
	if _, err := s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &weird}); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("seller must not set system status, got %v", err)
	}
}

func retireAfter(n int) FailureTransition {
	return func(o *Offer, _ int, _ time.Time) (string, time.Duration) {
		if o.Status == OfferStatusActive && o.ConsecutiveFailures >= n {
			o.Status = OfferStatusChronicFailure
			return HealthEventRetired, time.Hour
		}
		return HealthEventBackoff, 30 * time.Second
	}
}

func TestStoreFailureSuccessRestoreLifecycle(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if _, err := s.CreateOffer(ctx, testOffer("off_1", "acct_a", "fp1")); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if o, err := s.RestoreOfferTx(ctx, "acct_a", "off_1", now); !errors.Is(err, ErrInvalidOffer) || o.ID != "" {
		t.Fatalf("restoring an offer that is not retired must fail, got %+v, %v", o, err)
	}
	o, err := s.RecordOfferFailureTx(ctx, "off_1", 503, "upstream_5xx", strings.Repeat("x", 1000), now, retireAfter(2))
	if err != nil || o.Healthy || o.ConsecutiveFailures != 1 || !o.BackoffUntil.Equal(now.Add(30*time.Second)) || len(o.LastErrorMessage) != maxHealthReasonLen {
		t.Fatalf("first failure = %+v, %v", o, err)
	}
	o, _ = s.RecordOfferFailureTx(ctx, "off_1", 503, "upstream_5xx", "boom", now.Add(time.Minute), retireAfter(2))
	if o.Status != OfferStatusChronicFailure {
		t.Fatalf("expected retirement, got %q", o.Status)
	}
	active, _ := s.ListActiveOffers(ctx)
	if len(active) != 0 {
		t.Fatalf("retired offer still active")
	}
	// A live success never un-retires; check-again does.
	o, recovered, err := s.RecordOfferSuccessTx(ctx, "off_1", now.Add(2*time.Minute))
	if err != nil || !recovered || o.Status != OfferStatusChronicFailure || !o.Healthy {
		t.Fatalf("success = %+v, %v, %v", o, recovered, err)
	}
	if _, err := s.RestoreOfferTx(ctx, "acct_b", "off_1", now); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("cross-account restore must fail, got %v", err)
	}
	o, err = s.RestoreOfferTx(ctx, "acct_a", "off_1", now.Add(3*time.Minute))
	if err != nil || o.Status != OfferStatusActive || o.ConsecutiveFailures != 0 {
		t.Fatalf("restore = %+v, %v", o, err)
	}
	logs, _ := s.ListHealthLog(ctx, "acct_a", 10)
	want := []string{HealthEventRestored, HealthEventRecovery, HealthEventRetired, HealthEventBackoff}
	if len(logs) != len(want) {
		t.Fatalf("health log len = %d", len(logs))
	}
	for i, e := range logs {
		if e.EventType != want[i] {
			t.Fatalf("log[%d] = %q, want %q", i, e.EventType, want[i])
		}
	}
	if other, _ := s.ListHealthLog(ctx, "acct_b", 10); len(other) != 0 {
		t.Fatal("health log leaked across accounts")
	}

	// Paused offers stay paused through failures, and a policy cannot revive them.
	inactive := OfferStatusInactive
	_, _ = s.UpdateOffer(ctx, "acct_a", "off_1", OfferPatch{Status: &inactive})
	revive := func(o *Offer, _ int, _ time.Time) (string, time.Duration) {
		o.Status = OfferStatusActive
		return HealthEventBackoff, 0
	}
	if _, err := s.RecordOfferFailureTx(ctx, "off_1", 500, "x", "", now, revive); err == nil {
		t.Fatal("policy must not change paused status")
	}
	if _, err := s.RecordOfferFailureTx(ctx, "missing", 500, "x", "", now, retireAfter(2)); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("missing offer: %v", err)
	}
}

func TestStoreDailySpendRollover(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	o := testOffer("off_1", "acct_a", "fp1")
	o.CapDailyCredits = CreditsPerUSD
	created, err := s.CreateOffer(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	day1 := created.DailySpentDay
	t1, err := time.Parse(time.DateOnly, day1)
	if err != nil {
		t.Fatalf("parse DailySpentDay %q: %v", day1, err)
	}
	day2 := t1.AddDate(0, 0, 1).Format(time.DateOnly)
	if _, got, _ := s.AddOfferDailySpend(ctx, "off_1", day1, 400_000); got != 400_000 {
		t.Fatalf("spend = %d", got)
	}
	if _, got, _ := s.AddOfferDailySpend(ctx, "off_1", day1, 100_000); got != 500_000 {
		t.Fatalf("spend = %d", got)
	}
	got, _ := s.GetOffer(ctx, "off_1")
	if rem := got.RemainingDailyCapCredits(day1); rem != 500_000 {
		t.Fatalf("remaining = %d", rem)
	}
	if rem := got.RemainingDailyCapCredits(day2); rem != CreditsPerUSD {
		t.Fatalf("remaining next day = %d", rem)
	}
	if _, got, _ := s.AddOfferDailySpend(ctx, "off_1", day2, 7); got != 7 {
		t.Fatalf("rollover spend = %d", got)
	}
	// A late write for an earlier day never moves the day back or wipes spend.
	if day, got, _ := s.AddOfferDailySpend(ctx, "off_1", day1, 3); day != day2 || got != 10 {
		t.Fatalf("stale-day spend = %s %d", day, got)
	}
	for _, bad := range []int64{-1, MaxCapDailyCredits + 1} {
		if _, _, err := s.AddOfferDailySpend(ctx, "off_1", day2, bad); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("delta %d: %v", bad, err)
		}
	}
	if _, _, err := s.AddOfferDailySpend(ctx, "off_1", "12/15/2026", 1); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("bad day: %v", err)
	}
	for i := 0; i < 3; i++ {
		_, _, _ = s.AddOfferDailySpend(ctx, "off_1", day2, MaxCapDailyCredits)
	}
	if _, err := s.ListActiveOffers(ctx); err != nil {
		t.Fatalf("saturated spend broke reload: %v", err)
	}
	if _, _, err := s.AddOfferDailySpend(ctx, "gone", day2, 1); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("missing offer: %v", err)
	}
}

func testWallet(t *testing.T) (*secp256k1.PrivateKey, string) {
	t.Helper()
	priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(priv.PubKey().SerializeUncompressed()[1:])
	addr, err := auth.ComputeEIP55Address(h.Sum(nil)[12:32])
	if err != nil {
		t.Fatal(err)
	}
	return priv, addr
}

func personalSign(priv *secp256k1.PrivateKey, msg string) string {
	h := sha3.NewLegacyKeccak256()
	_, _ = fmt.Fprintf(h, "\x19Ethereum Signed Message:\n%d%s", len(msg), msg)
	compact := dcrecdsa.SignCompact(priv, h.Sum(nil), false)
	rsv := append(append([]byte{}, compact[1:65]...), compact[0])
	return "0x" + hex.EncodeToString(rsv)
}

func TestSIWEChallengeMintAndValidate(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	priv, addr := testWallet(t)
	now := time.Now().UTC()
	ch, err := CreateSIWEChallenge(ctx, s, strings.ToLower(addr), "1.2.3.4", 0, now)
	if err != nil {
		t.Fatalf("CreateSIWEChallenge: %v", err)
	}
	if ch.WalletAddress != addr || !strings.Contains(ch.Message, sellerSIWEStatement) || !strings.Contains(ch.Message, "Chain ID: 8453") {
		t.Fatalf("bad challenge: %+v", ch)
	}
	// Buyer-login style messages are not accepted: the signature must cover the stored seller message.
	buyerMsg, _ := auth.FormatWalletAuthMessage(auth.WalletAuthChainEVM, addr, auth.WalletAuthDomain, auth.WalletAuthURI, ch.Nonce, now, ch.ExpiresAt)
	if _, _, _, err := VerifySIWEAndMintKey(ctx, s, addr, ch.Nonce, personalSign(priv, buyerMsg), "", false, now); !errors.Is(err, ErrInvalidSIWESignature) {
		t.Fatalf("buyer message signature must fail, got %v", err)
	}
	// Failed attempts (bad signature, wrong address) do not burn the nonce.
	_, otherAddr := testWallet(t)
	if _, _, _, err := VerifySIWEAndMintKey(ctx, s, otherAddr, ch.Nonce, personalSign(priv, ch.Message), "", false, now); !errors.Is(err, ErrChallengeAddressMismatch) {
		t.Fatalf("address mismatch: %v", err)
	}
	key, meta, _, err := VerifySIWEAndMintKey(ctx, s, addr, ch.Nonce, personalSign(priv, ch.Message), "  bot\x00 one  ", false, now)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !IsSellerAPIKey(key) || meta.SellerAccount != SellerAccountIDForWallet(addr) || meta.Label != "bot one" || strings.Contains(meta.KeyPrefix, key[len(meta.KeyPrefix):]) {
		t.Fatalf("bad mint: %q %+v", key, meta)
	}
	if _, _, _, err := VerifySIWEAndMintKey(ctx, s, addr, ch.Nonce, personalSign(priv, ch.Message), "", false, now); !errors.Is(err, ErrChallengeUsed) {
		t.Fatalf("nonce must be single-use, got %v", err)
	}
	got, ok, err := ValidateSellerAPIKey(ctx, s, key, now)
	if err != nil || !ok || got.ID != meta.ID {
		t.Fatalf("validate: %+v %v %v", got, ok, err)
	}
	if _, ok, _ := ValidateSellerAPIKey(ctx, s, key+"0", now); ok {
		t.Fatal("tampered key validated")
	}
	if _, ok, _ := ValidateSellerAPIKey(ctx, s, "sk-buyer", now); ok {
		t.Fatal("non-seller key validated")
	}
	keys, _ := s.ListSellerAPIKeys(ctx, meta.SellerAccount)
	if len(keys) != 1 {
		t.Fatalf("ListSellerAPIKeys = %d", len(keys))
	}
	if err := s.RevokeSellerAPIKey(ctx, "other", meta.ID); !errors.Is(err, ErrSellerKeyNotFound) {
		t.Fatalf("cross-account revoke: %v", err)
	}
	if err := s.RevokeSellerAPIKey(ctx, meta.SellerAccount, meta.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ValidateSellerAPIKey(ctx, s, key, now); ok {
		t.Fatal("revoked key validated")
	}
}

func TestSIWEChallengeExpiryAndPerIPCap(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	priv, addr := testWallet(t)
	now := time.Now().UTC()
	for i := 0; i < 2; i++ {
		if _, err := CreateSIWEChallenge(ctx, s, addr, "9.9.9.9", 2, now); err != nil {
			t.Fatalf("challenge %d: %v", i, err)
		}
	}
	if _, err := CreateSIWEChallenge(ctx, s, addr, "9.9.9.9", 2, now); !errors.Is(err, ErrChallengeRateLimited) {
		t.Fatalf("want rate limit, got %v", err)
	}
	if _, err := CreateSIWEChallenge(ctx, s, addr, "8.8.8.8", 2, now); err != nil {
		t.Fatalf("other IP: %v", err)
	}
	later := now.Add(siweChallengeTTL + time.Second)
	ch, err := CreateSIWEChallenge(ctx, s, addr, "9.9.9.9", 2, later)
	if err != nil {
		t.Fatalf("cap must reset after expiry: %v", err)
	}
	if _, _, _, err := VerifySIWEAndMintKey(ctx, s, addr, ch.Nonce, personalSign(priv, ch.Message), "", false, ch.ExpiresAt); !errors.Is(err, ErrChallengeExpired) {
		t.Fatalf("want expired, got %v", err)
	}
	if _, _, _, err := VerifySIWEAndMintKey(ctx, s, addr, "nope", "0x00", "", false, later); !errors.Is(err, ErrChallengeNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
	if _, err := CreateSIWEChallenge(ctx, s, "0x0000000000000000000000000000000000000000", "", 0, now); !errors.Is(err, ErrInvalidSellerAddress) {
		t.Fatalf("zero address: %v", err)
	}
}

func TestSellerKeyPerAccountCap(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for i := 0; i < MaxActiveSellerKeysPerAccount; i++ {
		if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: fmt.Sprintf("k%d", i), SellerAccount: "a", KeyHash: fmt.Sprintf("h%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: "kx", SellerAccount: "a", KeyHash: "hx"}); !errors.Is(err, ErrTooManySellerKeys) {
		t.Fatalf("want cap, got %v", err)
	}
	_ = s.RevokeSellerAPIKey(ctx, "a", "k0")
	if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: "kx", SellerAccount: "a", KeyHash: "hx"}); err != nil {
		t.Fatalf("revoking frees a slot: %v", err)
	}
}

// Session keys expire, stop counting toward the cap once expired, and at the
// cap evict the oldest session keys; keys without expiry are never evicted.
func TestSellerSessionKeysExpireAndEvict(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	at := func(i int) time.Time { return now.Add(time.Duration(i) * time.Second) }
	// 5 permanent keys and 15 session keys fill the cap.
	for i := 0; i < 5; i++ {
		if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: fmt.Sprintf("p%d", i), SellerAccount: "a", KeyHash: fmt.Sprintf("hp%d", i), CreatedAt: at(i)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 15; i++ {
		if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: fmt.Sprintf("s%02d", i), SellerAccount: "a", KeyHash: fmt.Sprintf("hs%d", i), CreatedAt: at(10 + i), ExpiresAt: at(10 + i).Add(SellerSessionKeyTTL)}); err != nil {
			t.Fatal(err)
		}
	}
	// A permanent key at the cap is refused.
	if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: "px", SellerAccount: "a", KeyHash: "hpx", CreatedAt: at(40)}); !errors.Is(err, ErrTooManySellerKeys) {
		t.Fatalf("permanent key at the cap: %v", err)
	}
	// A session key at the cap evicts the oldest session key only.
	evicted, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: "snew", SellerAccount: "a", KeyHash: "hsnew", CreatedAt: at(41), ExpiresAt: at(41).Add(SellerSessionKeyTTL)})
	if err != nil || len(evicted) != 1 || evicted[0] != "s00" {
		t.Fatalf("session key at the cap: %v %v", evicted, err)
	}
	if _, ok, _ := s.LookupSellerAPIKeyByHash(ctx, "hs0", now); ok {
		t.Fatal("an evicted session key still authenticates")
	}
	for _, h := range []string{"hp0", "hs1", "hsnew"} {
		if _, ok, err := s.LookupSellerAPIKeyByHash(ctx, h, now); !ok || err != nil {
			t.Fatalf("%s should still authenticate: %v", h, err)
		}
	}
	// Expired session keys stop authenticating and free their slots.
	if _, err := s.db.ExecContext(ctx, `UPDATE seller_api_keys SET expires_at = ? WHERE id IN ('s01', 's02')`, formatFixedTime(now.Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.LookupSellerAPIKeyByHash(ctx, "hs1", now); ok {
		t.Fatal("an expired session key still authenticates")
	}
	if ev, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: "px2", SellerAccount: "a", KeyHash: "hpx2", CreatedAt: at(42)}); err != nil || len(ev) != 0 {
		t.Fatalf("expired keys must free cap slots: %v %v", ev, err)
	}
	// A cap held only by permanent keys refuses a session key too.
	for i := 0; i < MaxActiveSellerKeysPerAccount; i++ {
		if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: fmt.Sprintf("b%d", i), SellerAccount: "b", KeyHash: fmt.Sprintf("hb%d", i), CreatedAt: at(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SaveSellerAPIKey(ctx, SellerAPIKey{ID: "bs", SellerAccount: "b", KeyHash: "hbs", CreatedAt: at(50), ExpiresAt: at(50).Add(SellerSessionKeyTTL)}); !errors.Is(err, ErrTooManySellerKeys) {
		t.Fatalf("session key against a cap of permanent keys: %v", err)
	}
	// Revoke by hash: once only, then not found.
	if err := s.RevokeSellerAPIKeyByHash(ctx, "hsnew", now); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeSellerAPIKeyByHash(ctx, "hsnew", now); !errors.Is(err, ErrSellerKeyNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	if !IsSellerSessionKey(" Malibu Console ", false) || !IsSellerSessionKey("cli", true) || IsSellerSessionKey("cli", false) {
		t.Fatal("IsSellerSessionKey")
	}
}

// Opening a database from before session keys adds expires_at once and gives
// existing Console keys the session lifetime; other keys keep no expiry.
func TestSellerKeyExpiryColumnBackfill(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "seller.db")
	s, err := OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE seller_api_keys DROP COLUMN expires_at`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, k := range []struct{ id, label string }{{"old_console", SellerSessionKeyLabel}, {"old_cli", "agent"}} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO seller_api_keys (id, seller_account_id, wallet_address, key_prefix, key_hash, label, status, created_at) VALUES (?, 'a', '', '', ?, ?, 'active', ?)`,
			k.id, "h_"+k.id, k.label, formatFixedTime(now.Add(-48*time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	s, err = OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, ok, _ := s.LookupSellerAPIKeyByHash(ctx, "h_old_console", now); ok {
		t.Fatal("a Console key older than the session lifetime must expire after the upgrade")
	}
	if k, ok, _ := s.LookupSellerAPIKeyByHash(ctx, "h_old_cli", now); !ok || !k.ExpiresAt.IsZero() {
		t.Fatalf("a CLI key must keep no expiry: %v %+v", ok, k)
	}
	// An older colour, sharing the database after the column exists, mints
	// Console keys without expiry; the next start fixes them, and expired
	// session keys are marked revoked so an older image refuses them too.
	for _, k := range []struct {
		id  string
		age time.Duration
	}{{"overlap_old", 30 * time.Hour}, {"overlap_new", time.Hour}} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO seller_api_keys (id, seller_account_id, wallet_address, key_prefix, key_hash, label, status, created_at) VALUES (?, 'a', '', '', ?, ?, 'active', ?)`,
			k.id, "h_"+k.id, SellerSessionKeyLabel, formatFixedTime(now.Add(-k.age))); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	s, err = OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	status := func(id string) (st, exp string) {
		if err := s.db.QueryRowContext(ctx, `SELECT status, COALESCE(expires_at, '') FROM seller_api_keys WHERE id = ?`, id).Scan(&st, &exp); err != nil {
			t.Fatal(err)
		}
		return
	}
	for id, want := range map[string]string{"old_console": "revoked", "overlap_old": "revoked", "overlap_new": "active", "old_cli": "active"} {
		if st, _ := status(id); st != want {
			t.Fatalf("%s status = %s, want %s", id, st, want)
		}
	}
	if _, exp := status("overlap_new"); exp == "" {
		t.Fatal("a Console key minted by an older colour must get an expiry at the next start")
	}
	if _, exp := status("old_cli"); exp != "" {
		t.Fatal("a CLI key must keep no expiry")
	}
	// A zero lookup time never makes expired keys live.
	if _, ok, _ := s.LookupSellerAPIKeyByHash(ctx, "h_overlap_old", time.Time{}); ok {
		t.Fatal("zero time revived an expired key")
	}
}

type ledgerStub struct {
	mu      sync.Mutex
	paths   []string
	bodies  []map[string]any
	auth    []string
	respond func(path string, body map[string]any) (int, any)
}

func (l *ledgerStub) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		l.mu.Lock()
		l.paths = append(l.paths, r.URL.Path)
		l.bodies = append(l.bodies, body)
		l.auth = append(l.auth, r.Header.Get("Authorization"))
		l.mu.Unlock()
		st, v := l.respond(r.URL.Path, body)
		w.WriteHeader(st)
		if s, ok := v.(string); ok {
			_, _ = io.WriteString(w, s)
			return
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func coordErr(code string) map[string]any {
	return map[string]any{"error": map[string]any{"type": "x", "code": code, "message": "internal detail /var/secret"}}
}

func TestLedgerClientHappyPaths(t *testing.T) {
	ctx := context.Background()
	_, addr := testWallet(t)
	stub := &ledgerStub{respond: func(path string, b map[string]any) (int, any) {
		sa := b["seller_account_id"]
		switch path {
		case LedgerPathWallet:
			return 200, map[string]any{"seller_account_id": sa, "payout_address": b["payout_address"], "updated_at_utc": "t"}
		case LedgerPathSummary:
			return 200, map[string]any{"seller_account_id": sa, "available_credits": 2_000_000, "min_payout_credits": 1_000_000,
				"recent_earnings": []any{map[string]any{"earning_id": 1, "offer_id": "off_1", "seller_account_id": sa, "amount_credits": 5}}}
		case LedgerPathPayouts:
			return 200, map[string]any{"payouts": []any{}}
		case LedgerPathWithdraw:
			return 200, map[string]any{"payout_id": "sp_1", "seller_account_id": sa, "status": "queued", "amount_credits": 2_000_000}
		}
		return 404, coordErr("not_found")
	}}
	srv := stub.server(t)
	c, err := NewLedgerClient(srv.URL+"/", func() string { return "svc-token" }, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := c.BindWallet(ctx, "acct_a", strings.ToLower(addr))
	if err != nil || w.PayoutAddress != addr {
		t.Fatalf("BindWallet = %+v, %v", w, err)
	}
	sum, err := c.Summary(ctx, "acct_a", 999)
	if err != nil || sum.AvailableCredits != 2_000_000 || len(sum.RecentEarnings) != 1 {
		t.Fatalf("Summary = %+v, %v", sum, err)
	}
	payouts, err := c.ListPayouts(ctx, "acct_a", 0)
	if err != nil || payouts == nil || len(payouts) != 0 {
		t.Fatalf("ListPayouts = %v, %v", payouts, err)
	}
	p, err := c.Withdraw(ctx, "acct_a", WithdrawRequest{ExpectedPayoutAddress: addr})
	if err != nil || p.PayoutID != "sp_1" {
		t.Fatalf("Withdraw = %+v, %v", p, err)
	}
	if stub.bodies[1]["limit"].(float64) != MaxLedgerListLimit || stub.bodies[2]["limit"].(float64) != 50 {
		t.Fatalf("limits not clamped: %v %v", stub.bodies[1], stub.bodies[2])
	}
	if _, has := stub.bodies[3]["amount_credits"]; has {
		t.Fatal("zero amount must be omitted so the Coordinator withdraws all available")
	}
	for i, a := range stub.auth {
		if a != "Bearer svc-token" {
			t.Fatalf("auth[%d] = %q", i, a)
		}
	}
}

func TestLedgerClientErrorMappingFailsClosed(t *testing.T) {
	ctx := context.Background()
	var status int
	var resp any
	stub := &ledgerStub{respond: func(string, map[string]any) (int, any) { return status, resp }}
	srv := stub.server(t)
	c, _ := NewLedgerClient(srv.URL, func() string { return "svc" }, nil)

	const unavail = "seller_ledger_unavailable"
	pass := func(st int, code string) [4]any { return [4]any{st, coordErr(code), st, code} }
	cases := [][4]any{ // coordinator status, body, want status, want code
		pass(400, "seller_payout_minimum_not_met"),
		pass(412, "seller_payout_wallet_required"),
		pass(429, "seller_payout_velocity_exceeded"),
		pass(503, "seller_transfer_verifier_unavailable"),
		pass(503, unavail),
		{409, coordErr("seller_payout_wallet_locked"), 409, "payout_wallet_locked"},
		{500, coordErr("seller_ledger_invariant"), 503, unavail},
		{401, coordErr("unauthorized"), 503, unavail},
		{404, coordErr("not_found"), 503, unavail},
		{502, coordErr("seller_payout_minimum_not_met"), 503, unavail},
		{400, "<html>", 503, unavail},
		{200, "not json", 503, unavail},
		{200, map[string]any{"payout_id": "p", "seller_account_id": "acct_other"}, 503, unavail},
	}
	for i, tc := range cases {
		status, resp = tc[0].(int), tc[1]
		_, err := c.Withdraw(ctx, "acct_a", WithdrawRequest{})
		var le *LedgerError
		if !errors.As(err, &le) || le.Status != tc[2].(int) || le.Code != tc[3].(string) {
			t.Fatalf("case %d: got %v", i, err)
		}
		if strings.Contains(le.Message, "/var/secret") {
			t.Fatalf("case %d: coordinator message leaked", i)
		}
	}

	status, resp = 200, map[string]any{"seller_account_id": "acct_a", "recent_earnings": []any{map[string]any{"seller_account_id": "acct_b"}}}
	if _, err := c.Summary(ctx, "acct_a", 10); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("foreign earning row must fail closed, got %v", err)
	}

	before := len(stub.paths)
	if _, err := c.Summary(ctx, "", 10); err == nil {
		t.Fatal("empty seller account must be rejected")
	}
	if _, err := c.BindWallet(ctx, "acct_a", "0xnotanaddress"); err == nil {
		t.Fatal("invalid address must be rejected")
	}
	if _, err := c.Withdraw(ctx, "acct_a", WithdrawRequest{AmountCredits: -5}); err == nil {
		t.Fatal("negative amount must be rejected")
	}
	if len(stub.paths) != before {
		t.Fatal("invalid input reached the Coordinator")
	}

	noTok, _ := NewLedgerClient(srv.URL, func() string { return "" }, nil)
	if _, err := noTok.Summary(ctx, "acct_a", 1); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("missing token must fail closed, got %v", err)
	}
	down, _ := NewLedgerClient("http://127.0.0.1:1", func() string { return "svc" }, &http.Client{Timeout: time.Second})
	if _, err := down.Summary(ctx, "acct_a", 1); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("unreachable must fail closed, got %v", err)
	}
	var nilClient *LedgerClient
	if _, err := nilClient.Summary(ctx, "acct_a", 1); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("nil client must fail closed, got %v", err)
	}
	for _, bad := range []string{"", "ftp://x", "http://", "http://u:p@h", "http://h?x=1"} {
		if _, err := NewLedgerClient(bad, func() string { return "t" }, nil); err == nil {
			t.Fatalf("NewLedgerClient(%q) accepted", bad)
		}
	}
}

func TestStorePolicyPanicRollsBackAndPolicyCannotRedirect(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	mustOffer := func(id, fp string) {
		if _, err := s.CreateOffer(ctx, testOffer(id, "acct_a", fp)); err != nil {
			t.Fatal(err)
		}
	}
	mustOffer("off_a", "fpa")
	mustOffer("off_b", "fpb")
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		_, _ = s.RecordOfferFailureTx(ctx, "off_a", 500, "x", "", time.Time{}, func(*Offer, int, time.Time) (string, time.Duration) {
			panic("policy bug")
		})
	}()
	// The single connection must be usable and the failed write rolled back.
	o, err := s.RecordOfferFailureTx(ctx, "off_a", 500, "x", "", time.Time{}, func(o *Offer, _ int, _ time.Time) (string, time.Duration) {
		o.ID, o.SellerAccountID, o.ConsecutiveFailures = "off_b", "acct_evil", 99
		return HealthEventBackoff, time.Second
	})
	if err != nil || o.ID != "off_a" || o.ConsecutiveFailures != 1 {
		t.Fatalf("after panic: %+v, %v", o, err)
	}
	b, _ := s.GetOffer(ctx, "off_b")
	if b.ConsecutiveFailures != 0 {
		t.Fatal("policy redirected the write to another offer")
	}
	if logs, _ := s.ListHealthLog(ctx, "acct_evil", 10); len(logs) != 0 {
		t.Fatal("policy redirected the health log")
	}
}

func TestStoreMigrationsVersioned(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "seller.db")
	s, err := OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var v int
	if _ = s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); v != len(storeMigrations) {
		t.Fatalf("schema version = %d", v)
	}
	_, _ = s.db.ExecContext(ctx, `PRAGMA user_version = 999`)
	_ = s.Close()
	if _, err := OpenStore(ctx, path); err == nil {
		t.Fatal("newer schema must be refused")
	}
}

func TestAppendProbeFailureOwnership(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if _, err := s.CreateOffer(ctx, testOffer("off_1", "acct_a", "fp1")); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendProbeFailure(ctx, "acct_b", "off_1", 401, "forged", time.Time{}); !errors.Is(err, ErrOfferNotFound) {
		t.Fatalf("cross-account probe log: %v", err)
	}
	if err := s.AppendProbeFailure(ctx, "acct_a", "off_1", 401, "bad key", time.Time{}); err != nil {
		t.Fatal(err)
	}
	logs, _ := s.ListHealthLog(ctx, "acct_a", 10)
	if len(logs) != 1 || logs[0].EventType != HealthEventProbe {
		t.Fatalf("logs = %+v", logs)
	}
}

func TestNormalizeClientIPAndRequiredIP(t *testing.T) {
	same := []string{"::1", "0:0:0:0:0:0:0:1", "0::1", "::0:1"}
	for _, ip := range same {
		if NormalizeClientIP(ip) != NormalizeClientIP("::1") {
			t.Fatalf("%s not normalized", ip)
		}
	}
	if NormalizeClientIP("::ffff:127.0.0.1") != "127.0.0.1" || NormalizeClientIP("2001:db8::1") != NormalizeClientIP("2001:db8::ffff") || NormalizeClientIP("nope") != "" {
		t.Fatal("bad normalization")
	}
	s := openTestStore(t)
	_, addr := testWallet(t)
	if _, err := CreateSIWEChallenge(context.Background(), s, addr, "", 5, time.Time{}); !errors.Is(err, ErrClientIPRequired) {
		t.Fatalf("empty IP must be refused when capped: %v", err)
	}
	if got := sanitizeLabel(strings.Repeat("é", 40) + "\u202e"); len(got) > maxLabelLen || strings.ContainsRune(got, 0x202e) {
		t.Fatalf("label = %q", got)
	}
}

func TestLedgerClientRequiresHTTPSAndListPayoutsShape(t *testing.T) {
	for _, ok := range []string{"https://coord.example", "http://127.0.0.1:8080", "http://localhost:1", "http://[::1]:2"} {
		if _, err := NewLedgerClient(ok, func() string { return "t" }, nil); err != nil {
			t.Fatalf("%s rejected: %v", ok, err)
		}
	}
	if _, err := NewLedgerClient("http://coord.example", func() string { return "t" }, nil); err == nil {
		t.Fatal("cleartext non-loopback accepted")
	}
	stub := &ledgerStub{respond: func(string, map[string]any) (int, any) { return 200, map[string]any{} }}
	srv := stub.server(t)
	c, _ := NewLedgerClient(srv.URL, func() string { return "svc" }, nil)
	if _, err := c.ListPayouts(context.Background(), "acct_a", 1); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("missing payouts key must fail closed: %v", err)
	}
	// A supplied client that follows redirects must still never resend the token.
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	before := len(stub.paths)
	rc, _ := NewLedgerClient(redir.URL, func() string { return "svc" }, &http.Client{})
	if _, err := rc.Summary(context.Background(), "acct_a", 1); !errors.Is(err, ErrLedgerUnavailable) || len(stub.paths) != before {
		t.Fatalf("redirect followed: %v", err)
	}
}

func TestSellerBindTicketIsAccountBoundSingleUseAndShortLived(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Now().UTC()
	raw, err := s.IssueBindTicket(ctx, "acct_a", now)
	if err != nil || !strings.HasPrefix(raw, SellerBindTicketPrefix) {
		t.Fatalf("issue: %q %v", raw, err)
	}
	for _, tc := range []struct {
		raw, account string
		at           time.Time
	}{{raw, "acct_b", now}, {raw, "acct_a", now.Add(SellerBindTicketTTL)}, {"", "acct_a", now}, {SellerBindTicketPrefix + "zz", "acct_a", now}, {raw + "0", "acct_a", now}} {
		if err := s.CheckBindTicket(ctx, tc.raw, tc.account, tc.at); !errors.Is(err, ErrBindTicketInvalid) {
			t.Fatalf("check %+v: %v", tc, err)
		}
		if err := s.ConsumeBindTicket(ctx, tc.raw, tc.account, tc.at); !errors.Is(err, ErrBindTicketInvalid) {
			t.Fatalf("consume %+v: %v", tc, err)
		}
	}
	if err := s.CheckBindTicket(ctx, raw, "acct_a", now); err != nil {
		t.Fatalf("live ticket: %v", err)
	}
	if err := s.ConsumeBindTicket(ctx, raw, "acct_a", now); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if err := s.ConsumeBindTicket(ctx, raw, "acct_a", now); !errors.Is(err, ErrBindTicketInvalid) {
		t.Fatalf("second consume: %v", err)
	}
	old, _ := s.IssueBindTicket(ctx, "acct_a", now)
	newer, _ := s.IssueBindTicket(ctx, "acct_a", now)
	if err := s.CheckBindTicket(ctx, old, "acct_a", now); !errors.Is(err, ErrBindTicketInvalid) {
		t.Fatalf("a newer sign-in must replace the old ticket: %v", err)
	}
	if err := s.CheckBindTicket(ctx, newer, "acct_a", now); err != nil {
		t.Fatalf("newest ticket: %v", err)
	}
}
