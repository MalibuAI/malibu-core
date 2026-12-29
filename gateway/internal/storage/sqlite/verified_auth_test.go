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

	// 5. Legacy GitHub account without verified email marker stays isolated.
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_gh_legacy", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_gh_legacy", Provider: "github", ProviderUserID: "gh-legacy", Email: "legacy@example.com", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	legacyRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "email", ProviderUserID: "legacy@example.com", Email: "legacy@example.com",
		LinkByEmail: true, AccountID: "acct_legacy_email", SignupEventID: "se_legacy", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || !legacyRes.IsNewAccount || legacyRes.Account.AccountID == "acct_gh_legacy" {
		t.Fatalf("legacy unverified GitHub row must not link: res=%+v err=%v", legacyRes, err)
	}

	// 6. GitHub account with verified deliverable email links into (google, apple, email, github).
	ghRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "github", ProviderUserID: "gh-99", Email: "bob@example.com",
		LinkByEmail: true, AccountID: "acct_gh", SignupEventID: "se_gh", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || !ghRes.IsNewAccount {
		t.Fatalf("seed verified github: res=%+v err=%v", ghRes, err)
	}
	bobRes, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "email", ProviderUserID: "bob@example.com", Email: "bob@example.com",
		LinkByEmail: true, AccountID: "acct_bob_email", SignupEventID: "se_bob", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || bobRes.IsNewAccount || !bobRes.LinkedExisting || bobRes.Account.AccountID != "acct_gh" {
		t.Fatalf("expected verified email to link with verified GitHub account for bob: res=%+v err=%v", bobRes, err)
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

func TestPrimaryAccountEmailPrecedenceAndVerifiedResultEmail(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Account with only noreply GitHub email returns "".
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_noreply", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_noreply", Provider: "github", ProviderUserID: "gh-noreply", Email: "12345+dev@users.noreply.github.com", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	got, err := store.PrimaryAccountEmail(ctx, "acct_noreply")
	if err != nil || got != "" {
		t.Fatalf("expected empty email for noreply GitHub, got (%q, %v)", got, err)
	}

	// Precedence: google > email > apple > github.
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_prec", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider, sub, email, want string
		offset                     time.Duration
	}{
		{"github", "gh-1", "gh@example.com", "gh@example.com", 0},
		{"apple", "ap-1", "ap@example.com", "ap@example.com", time.Second},
		{"email", "em@example.com", "em@example.com", "em@example.com", 2 * time.Second},
		{"google", "gg-1", "gg@example.com", "gg@example.com", 3 * time.Second},
	} {
		if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_prec", Provider: tc.provider, ProviderUserID: tc.sub, Email: tc.email, CreatedAt: now.Add(tc.offset)}); err != nil {
			t.Fatal(err)
		}
		got, err := store.PrimaryAccountEmail(ctx, "acct_prec")
		if err != nil || got != tc.want {
			t.Fatalf("after adding %s: got (%q, %v), want %q", tc.provider, got, err, tc.want)
		}
	}

	// Create, link, and repeat login (with empty email on repeat Apple token) return Email.
	created, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "google", ProviderUserID: "g-mail", Email: "carol@example.com",
		LinkByEmail: true, AccountID: "acct_carol", SignupEventID: "se_carol", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now,
	})
	if err != nil || created.Email != "carol@example.com" {
		t.Fatalf("create email: res=%+v err=%v", created, err)
	}
	linked, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "apple", ProviderUserID: "ap-carol", Email: "carol@example.com",
		LinkByEmail: true, AccountID: "acct_carol_2", SignupEventID: "se_carol_2", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now.Add(time.Second),
	})
	if err != nil || !linked.LinkedExisting || linked.Email != "carol@example.com" {
		t.Fatalf("link email: res=%+v err=%v", linked, err)
	}
	repeat, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "apple", ProviderUserID: "ap-carol", Email: "",
		LinkByEmail: false, AccountID: "acct_carol_3", SignupEventID: "se_carol_3", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now.Add(2 * time.Second),
	})
	if err != nil || repeat.Email != "carol@example.com" {
		t.Fatalf("repeat email: res=%+v err=%v", repeat, err)
	}
	// Repeat Apple login when Apple row itself has empty email falls back to PrimaryAccountEmail.
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_carol", Provider: "apple", ProviderUserID: "ap-carol-empty", Email: "", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	fallback, err := store.ResolveOrCreateVerifiedAccount(ctx, VerifiedAccountRequest{
		Provider: "apple", ProviderUserID: "ap-carol-empty", Email: "",
		LinkByEmail: false, AccountID: "acct_carol_4", SignupEventID: "se_carol_4", ClientIP: "1.2.3.4",
		WindowStart: now.Add(-24 * time.Hour), Now: now.Add(3 * time.Second),
	})
	if err != nil || fallback.Email != "carol@example.com" {
		t.Fatalf("fallback email: res=%+v err=%v", fallback, err)
	}
}
