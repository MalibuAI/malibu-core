package sqlite

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestVerifiedEmailLinkingRules(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Seed a Google account with dotted gmail address.
	googleRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "google", ProviderUserID: "g-1", Email: "alice.smith@gmail.com",
		LinkByEmail: true, AccountID: "acct_g1", SignupEventID: "se_g1", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || !googleRes.IsNewAccount || googleRes.LinkedExisting {
		t.Fatalf("seed google: res=%+v err=%v", googleRes, err)
	}

	// 2. Email OTP with non-dotted canonical gmail links to the Google account.
	emailRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "email", ProviderUserID: "alicesmith@gmail.com", Email: "alicesmith@gmail.com",
		LinkByEmail: true, AccountID: "acct_e1", SignupEventID: "se_e1", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || emailRes.IsNewAccount || !emailRes.LinkedExisting || emailRes.Account.AccountID != "acct_g1" {
		t.Fatalf("expected email to link to acct_g1: res=%+v err=%v", emailRes, err)
	}

	// 3. Apple with real verified email links to the same Google account.
	appleRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "apple", ProviderUserID: "apple-sub-1", Email: "alice.smith+tag@googlemail.com",
		LinkByEmail: true, AccountID: "acct_a1", SignupEventID: "se_a1", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || appleRes.IsNewAccount || !appleRes.LinkedExisting || appleRes.Account.AccountID != "acct_g1" {
		t.Fatalf("expected apple to link to acct_g1: res=%+v err=%v", appleRes, err)
	}

	// 4. Apple Private Relay stays separate even with LinkByEmail=true.
	relayRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "apple", ProviderUserID: "apple-sub-relay", Email: "xyz123@privaterelay.appleid.com",
		LinkByEmail: true, AccountID: "acct_relay", SignupEventID: "se_relay", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || !relayRes.IsNewAccount || relayRes.Account.AccountID == "acct_g1" {
		t.Fatalf("expected private relay account separate: res=%+v err=%v", relayRes, err)
	}

	// 5. GitHub account with same email is NOT linked into (google, apple, email).
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_gh", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_gh", Provider: "github", ProviderUserID: "gh-99", Email: "bob@example.com", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	bobRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "email", ProviderUserID: "bob@example.com", Email: "bob@example.com",
		LinkByEmail: true, AccountID: "acct_bob_email", SignupEventID: "se_bob", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || !bobRes.IsNewAccount || bobRes.Account.AccountID == "acct_gh" {
		t.Fatalf("expected GitHub isolation for bob: res=%+v err=%v", bobRes, err)
	}
}

func TestEmailAuthCodeAttemptsAndAppleNonceReplay(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	codeHash := sha256.Sum256([]byte("123456"))
	badHash := sha256.Sum256([]byte("000000"))
	err := store.StoreEmailAuthCode(ctx, storage.EmailAuthCode{
		CodeID: "ec_1", CanonicalEmail: "user@example.com", Email: "user@example.com",
		CodeHash: codeHash[:], ClientIP: "1.2.3.4", MaxAttempts: 2,
		CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute),
	}, now.Add(-time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}

	// First wrong attempt increments and returns ErrEmailCodeInvalid.
	_, err = store.VerifyAndConsumeEmailAuthCode(ctx, EmailOTPVerifyRequest{
		CodeID: "ec_1", CanonicalEmail: "user@example.com", CodeHash: badHash[:],
		AccountReq: VerifiedAccountRequest{AccountID: "acct_1", SignupEventID: "se_1", Now: now},
		APIKey:     storage.APIKey{KeyID: "k1", KeyHash: []byte("kh1"), KeyHashPrefix: "mp_1"},
	})
	if !errors.Is(err, storage.ErrEmailCodeInvalid) {
		t.Fatalf("expected ErrEmailCodeInvalid, got %v", err)
	}

	// Second wrong attempt locks the code permanently.
	_, err = store.VerifyAndConsumeEmailAuthCode(ctx, EmailOTPVerifyRequest{
		CodeID: "ec_1", CanonicalEmail: "user@example.com", CodeHash: badHash[:],
		AccountReq: VerifiedAccountRequest{AccountID: "acct_1", SignupEventID: "se_1", Now: now},
		APIKey:     storage.APIKey{KeyID: "k1", KeyHash: []byte("kh1"), KeyHashPrefix: "mp_1"},
	})
	if !errors.Is(err, storage.ErrEmailCodeLocked) {
		t.Fatalf("expected ErrEmailCodeLocked, got %v", err)
	}

	// Right code after lock is still rejected.
	_, err = store.VerifyAndConsumeEmailAuthCode(ctx, EmailOTPVerifyRequest{
		CodeID: "ec_1", CanonicalEmail: "user@example.com", CodeHash: codeHash[:],
		AccountReq: VerifiedAccountRequest{AccountID: "acct_1", SignupEventID: "se_1", Now: now},
		APIKey:     storage.APIKey{KeyID: "k1", KeyHash: []byte("kh1"), KeyHashPrefix: "mp_1"},
	})
	if !errors.Is(err, storage.ErrEmailCodeLocked) {
		t.Fatalf("expected ErrEmailCodeLocked after max attempts, got %v", err)
	}

	// Apple token hash replay protection.
	th := sha256.Sum256([]byte("apple.jwt.token"))
	if err := store.ConsumeAppleTokenHash(ctx, th[:], now.Add(time.Hour), now); err != nil {
		t.Fatalf("first consume failed: %v", err)
	}
	if err := store.ConsumeAppleTokenHash(ctx, th[:], now.Add(time.Hour), now); !errors.Is(err, storage.ErrAppleTokenReused) {
		t.Fatalf("expected ErrAppleTokenReused, got %v", err)
	}

	// Blocked account cannot be bypassed by a second sub of the same provider sharing canonical email.
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_banned", Status: "blocked", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_banned", Provider: "google", ProviderUserID: "g-banned-1", Email: "banned.user@gmail.com", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "google", ProviderUserID: "g-banned-2", Email: "banneduser@gmail.com",
		LinkByEmail: true, AccountID: "acct_evasion", SignupEventID: "se_evasion", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	}); !errors.Is(err, storage.ErrAccountInactive) {
		t.Fatalf("expected ErrAccountInactive on banned email evasion, got %v", err)
	}

	// Out-of-order ConsumePriorEmailAuthCodes for an older code must NOT consume the newer code.
	c1 := storage.EmailAuthCode{CodeID: "ec_old", CanonicalEmail: "race@example.com", Email: "race@example.com", CodeHash: codeHash[:], ClientIP: "1.2.3.4", MaxAttempts: 5, CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	c2 := storage.EmailAuthCode{CodeID: "ec_new", CanonicalEmail: "race@example.com", Email: "race@example.com", CodeHash: codeHash[:], ClientIP: "1.2.3.4", MaxAttempts: 5, CreatedAt: now.Add(time.Second), ExpiresAt: now.Add(10 * time.Minute)}
	if err := store.StoreEmailAuthCode(ctx, c1, now.Add(-time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmailAuthCode(ctx, c2, now.Add(-time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.ConsumePriorEmailAuthCodes(ctx, "race@example.com", "ec_new", now); err != nil {
		t.Fatal(err)
	}
	if err := store.ConsumePriorEmailAuthCodes(ctx, "race@example.com", "ec_old", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyAndConsumeEmailAuthCode(ctx, EmailOTPVerifyRequest{
		CodeID: "ec_new", CanonicalEmail: "race@example.com", CodeHash: codeHash[:],
		AccountReq: VerifiedAccountRequest{AccountID: "acct_race", SignupEventID: "se_race", Now: now},
		APIKey:     storage.APIKey{KeyID: "k_race", KeyHash: []byte("kh_race"), KeyHashPrefix: "mp_r"},
	}); err != nil {
		t.Fatalf("expected newer OTP ec_new to remain usable, got %v", err)
	}
}
