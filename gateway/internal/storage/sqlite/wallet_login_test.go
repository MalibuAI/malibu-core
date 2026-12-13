package sqlite

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func walletNonceHash(nonce string) []byte {
	h := sha256.Sum256([]byte("wallet:" + nonce))
	return h[:]
}

func TestWalletAuthChallengeCapAndAtomicConsume(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := fixedTime()

	// Verify schema gate still sits at 19 alongside additive wallet_auth_challenges table.
	var maxVer int
	if err := store.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil {
		t.Fatalf("schema_migrations query: %v", err)
	}
	if maxVer != maxKnownSchemaVersion {
		t.Fatalf("schema_migrations MAX(version) = %d, want %d", maxVer, maxKnownSchemaVersion)
	}

	// Store up to maxPerIP challenges for IP 1.2.3.4, then verify cap enforcement.
	for i := 0; i < 2; i++ {
		if err := store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
			NonceHash:     walletNonceHash(fmt.Sprintf("n%d", i)),
			Chain:         "solana",
			WalletAddress: "11111111111111111111111111111112",
			Domain:        "malibu.tech",
			Message:       "msg",
			ClientIP:      "1.2.3.4",
			CreatedAt:     now,
			ExpiresAt:     now.Add(5 * time.Minute),
		}, 2, now); err != nil {
			t.Fatalf("StoreWalletAuthChallengeWithCap %d: %v", i, err)
		}
	}
	if err := store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
		NonceHash:     walletNonceHash("n2"),
		Chain:         "solana",
		WalletAddress: "11111111111111111111111111111112",
		Domain:        "malibu.tech",
		Message:       "msg",
		ClientIP:      "1.2.3.4",
		CreatedAt:     now,
		ExpiresAt:     now.Add(5 * time.Minute),
	}, 2, now); !errors.Is(err, storage.ErrRateLimit) {
		t.Fatalf("third active challenge err = %v, want ErrRateLimit", err)
	}

	// Once expired, StoreWalletAuthChallengeWithCap reaps stale rows and permits a new challenge.
	later := now.Add(6 * time.Minute)
	activeHash := walletNonceHash("fresh")
	if err := store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
		NonceHash:     activeHash,
		Chain:         "evm",
		WalletAddress: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		Domain:        "malibu.tech",
		Message:       "siwe",
		ClientIP:      "1.2.3.4",
		CreatedAt:     later,
		ExpiresAt:     later.Add(5 * time.Minute),
	}, 2, later); err != nil {
		t.Fatalf("StoreWalletAuthChallengeWithCap after expiry: %v", err)
	}

	// First login succeeds and creates a prepaid-only account (0 daily free tokens).
	keyHash := sha256.Sum256([]byte("mp_wallet_key_1"))
	res, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
		NonceHash:     activeHash,
		Chain:         "evm",
		WalletAddress: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		AccountID:     "acct_wallet_1",
		ClientIP:      "1.2.3.4",
		SignupLimit:   3,
		SubnetLimit:   100,
		GlobalLimit:   100,
		APIKey: storage.APIKey{
			KeyID:         "key_w1",
			KeyHash:       keyHash[:],
			KeyHashPrefix: "mp_wallet_k",
		},
		SignupEvent: storage.SignupEvent{
			EventID:  "se_w1",
			ClientIP: "1.2.3.4",
			Provider: "evm",
		},
		Now: later.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CompleteWalletAuthLogin: %v", err)
	}
	if !res.Created || res.Account.AccountID != "acct_wallet_1" || res.Account.QuotaClass != "prepaid" {
		t.Fatalf("unexpected login result: %+v", res)
	}

	// Replay with the same challenge must fail atomically with ErrWalletChallengeConsumed.
	keyHash2 := sha256.Sum256([]byte("mp_wallet_key_2"))
	if _, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
		NonceHash:     activeHash,
		Chain:         "evm",
		WalletAddress: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		AccountID:     "acct_wallet_2",
		APIKey: storage.APIKey{
			KeyID:         "key_w2",
			KeyHash:       keyHash2[:],
			KeyHashPrefix: "mp_wallet_2",
		},
		Now: later.Add(2 * time.Second),
	}); !errors.Is(err, storage.ErrWalletChallengeConsumed) {
		t.Fatalf("replay CompleteWalletAuthLogin err = %v, want ErrWalletChallengeConsumed", err)
	}

	// Returning login with a fresh challenge reuses acct_wallet_1.
	reuseHash := walletNonceHash("reuse")
	if err := store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
		NonceHash:     reuseHash,
		Chain:         "evm",
		WalletAddress: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		Domain:        "malibu.tech",
		Message:       "siwe2",
		ClientIP:      "1.2.3.4",
		CreatedAt:     later,
		ExpiresAt:     later.Add(5 * time.Minute),
	}, 5, later); err != nil {
		t.Fatalf("StoreWalletAuthChallengeWithCap reuse: %v", err)
	}
	res2, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
		NonceHash:     reuseHash,
		Chain:         "evm",
		WalletAddress: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		AccountID:     "acct_should_not_use",
		APIKey: storage.APIKey{
			KeyID:         "key_w3",
			KeyHash:       keyHash2[:],
			KeyHashPrefix: "mp_wallet_2",
		},
		Now: later.Add(3 * time.Second),
	})
	if err != nil {
		t.Fatalf("CompleteWalletAuthLogin reuse: %v", err)
	}
	if res2.Created || res2.Account.AccountID != "acct_wallet_1" {
		t.Fatalf("expected existing acct_wallet_1 reuse, got %+v", res2)
	}

	// Blocked account fails closed with ErrAccountBlocked.
	if _, err := store.db.ExecContext(ctx, `UPDATE accounts SET status = 'blocked' WHERE account_id = 'acct_wallet_1'`); err != nil {
		t.Fatalf("block account: %v", err)
	}
	blockedHash := walletNonceHash("blocked")
	_ = store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
		NonceHash:     blockedHash,
		Chain:         "evm",
		WalletAddress: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		Domain:        "malibu.tech",
		Message:       "siwe3",
		ClientIP:      "1.2.3.4",
		CreatedAt:     later,
		ExpiresAt:     later.Add(5 * time.Minute),
	}, 5, later)
	keyHash4 := sha256.Sum256([]byte("mp_wallet_key_4"))
	if _, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
		NonceHash:     blockedHash,
		Chain:         "evm",
		WalletAddress: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		AccountID:     "acct_should_not_use2",
		APIKey: storage.APIKey{
			KeyID:         "key_w4",
			KeyHash:       keyHash4[:],
			KeyHashPrefix: "mp_wallet_4",
		},
		Now: later.Add(4 * time.Second),
	}); !errors.Is(err, storage.ErrAccountBlocked) {
		t.Fatalf("blocked login err = %v, want ErrAccountBlocked", err)
	}
}

func TestWalletAuthChallengeConcurrentSingleConsume(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := fixedTime()
	nonceHash := walletNonceHash("concurrent")
	if err := store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
		NonceHash:     nonceHash,
		Chain:         "solana",
		WalletAddress: "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin",
		Domain:        "malibu.tech",
		Message:       "siws",
		ClientIP:      "9.9.9.9",
		CreatedAt:     now,
		ExpiresAt:     now.Add(5 * time.Minute),
	}, 10, now); err != nil {
		t.Fatalf("StoreWalletAuthChallengeWithCap: %v", err)
	}

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			kh := sha256.Sum256([]byte(fmt.Sprintf("mp_conc_%d", idx)))
			_, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
				NonceHash:     nonceHash,
				Chain:         "solana",
				WalletAddress: "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin",
				AccountID:     fmt.Sprintf("acct_conc_%d", idx),
				ClientIP:      "9.9.9.9",
				SignupLimit:   1,
				SubnetLimit:   100,
				GlobalLimit:   100,
				APIKey: storage.APIKey{
					KeyID:         fmt.Sprintf("key_conc_%d", idx),
					KeyHash:       kh[:],
					KeyHashPrefix: fmt.Sprintf("mp_conc_%d", idx),
				},
				Now: now.Add(time.Second),
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)

	var successes, consumed int
	for err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, storage.ErrWalletChallengeConsumed):
			consumed++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if successes != 1 || consumed != workers-1 {
		t.Fatalf("concurrent race outcomes: successes=%d consumed=%d, want 1 and %d", successes, consumed, workers-1)
	}

	// Only 1 signup slot in public_issuance_events should have been consumed across the 6 concurrent calls.
	var signupCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM public_issuance_events WHERE surface = 'signup_wallet' AND client_ip = '9.9.9.9'`).Scan(&signupCount); err != nil {
		t.Fatalf("count public_issuance_events: %v", err)
	}
	if signupCount != 1 {
		t.Fatalf("public_issuance_events count = %d, want 1", signupCount)
	}

	// PruneExpiredWalletAuthChallenges deletes expired challenges past the 15m grace period.
	if pruned, err := store.PruneExpiredWalletAuthChallenges(ctx, now.Add(30*time.Minute)); err != nil || pruned != 1 {
		t.Fatalf("PruneExpiredWalletAuthChallenges: pruned=%d err=%v, want pruned=1", pruned, err)
	}
}

func TestWalletAuthMigratesWalletOnlyToPrepaidAndPreservesGitHubLinked(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := fixedTime()

	for _, acct := range []storage.Account{
		{AccountID: "acct_legacy_wallet", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acct_wallet_plus_github", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "prepaid_keyless_1", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now},
	} {
		if err := store.CreateAccount(ctx, acct); err != nil {
			t.Fatalf("CreateAccount %s: %v", acct.AccountID, err)
		}
	}
	for _, q := range [][3]string{
		{"acct_legacy_wallet", "solana", "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"},
		{"acct_wallet_plus_github", "evm", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"},
		{"acct_wallet_plus_github", "github", "424242"},
	} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO account_identities(account_id, provider, provider_user_id, email, created_at) VALUES(?, ?, ?, '', ?)`, q[0], q[1], q[2], encodeTime(now)); err != nil {
			t.Fatalf("insert identity %v: %v", q, err)
		}
	}

	// Simulate a pre-migration DB by clearing the one-shot marker, then verify Migrate
	// backfills wallet-only accounts to prepaid while preserving dual-identity and keyless prepaid_*.
	if _, err := store.db.ExecContext(ctx, `DELETE FROM runtime_config WHERE key = ?`, walletOnlyPrepaidMigrationKey); err != nil {
		t.Fatalf("clear migration marker: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for id, want := range map[string]string{
		"acct_legacy_wallet":      "prepaid",
		"acct_wallet_plus_github": "default",
		"prepaid_keyless_1":       "prepaid",
	} {
		acct, err := store.LookupAccount(ctx, id)
		if err != nil || acct.QuotaClass != want {
			t.Fatalf("LookupAccount(%s) = (%+v, %v), want quota_class=%s", id, acct, err, want)
		}
	}
	var markerVal string
	if err := store.db.QueryRowContext(ctx, `SELECT value FROM runtime_config WHERE key = ?`, walletOnlyPrepaidMigrationKey).Scan(&markerVal); err != nil || markerVal != "done" {
		t.Fatalf("migration marker = (%q, %v), want done", markerVal, err)
	}

	// Deliberate post-migration overrides must survive subsequent Migrate restarts and returning logins.
	for id, qc := range map[string]string{"acct_legacy_wallet": "default", "acct_wallet_plus_github": "prepaid"} {
		if _, err := store.db.ExecContext(ctx, `UPDATE accounts SET quota_class = ? WHERE account_id = ?`, qc, id); err != nil {
			t.Fatalf("override %s: %v", id, err)
		}
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	loginWallet := func(chain, addr, tag string, at time.Duration) storage.WalletAuthLoginResult {
		t.Helper()
		nh := walletNonceHash(tag)
		if err := store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
			NonceHash: nh, Chain: chain, WalletAddress: addr, Domain: "malibu.tech",
			Message: "sign", ClientIP: "1.2.3.4", CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		}, 5, now); err != nil {
			t.Fatalf("StoreWalletAuthChallengeWithCap(%s): %v", tag, err)
		}
		kh := sha256.Sum256([]byte("mp_" + tag))
		res, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
			NonceHash: nh, Chain: chain, WalletAddress: addr, AccountID: "acct_unused_" + tag,
			APIKey: storage.APIKey{KeyID: "key_" + tag, KeyHash: kh[:], KeyHashPrefix: "mp_test"},
			Now:    now.Add(at),
		})
		if err != nil {
			t.Fatalf("CompleteWalletAuthLogin(%s): %v", tag, err)
		}
		return res
	}
	res := loginWallet("solana", "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin", "override_wallet", time.Second)
	if res.Created || res.Account.AccountID != "acct_legacy_wallet" || res.Account.QuotaClass != "default" {
		t.Fatalf("wallet override did not survive restart + returning login: %+v", res)
	}
	resDual := loginWallet("evm", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "override_dual", 2*time.Second)
	if resDual.Created || resDual.Account.AccountID != "acct_wallet_plus_github" || resDual.Account.QuotaClass != "prepaid" {
		t.Fatalf("dual-identity override did not survive restart + returning login: %+v", resDual)
	}
}

func TestWalletUpgradePrepaidToDefaultAndCaps(t *testing.T) {
	ctx, store, now := context.Background(), newTestStore(t), fixedTime()
	for _, a := range []storage.Account{
		{AccountID: "acct_w1", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acct_w2", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acct_wd", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acct_ghd", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "acct_duald", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now},
		{AccountID: "prepaid_k1", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now},
	} {
		if err := store.CreateAccount(ctx, a); err != nil {
			t.Fatalf("CreateAccount %s: %v", a.AccountID, err)
		}
	}
	for _, id := range [][3]string{
		{"acct_w1", "evm", "0x1111111111111111111111111111111111111111"},
		{"acct_w2", "solana", "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"},
		{"acct_wd", "evm", "0x2222222222222222222222222222222222222222"},
		{"acct_ghd", "github", "gh_100"},
		{"acct_duald", "evm", "0x3333333333333333333333333333333333333333"},
		{"acct_duald", "github", "gh_101"},
	} {
		_, _ = store.db.ExecContext(ctx, `INSERT INTO account_identities(account_id, provider, provider_user_id, email, created_at) VALUES(?, ?, ?, '', ?)`, id[0], id[1], id[2], encodeTime(now))
	}
	for _, blocked := range []string{"prepaid_k1", "acct_ghd", "acct_duald"} {
		if ok, err := store.UpgradeWalletPrepaidToDefault(ctx, blocked, storage.AuditEvent{}); err != nil || ok {
			t.Fatalf("blocked %s = (%v,%v)", blocked, ok, err)
		}
	}
	caps := []storage.IssuanceCap{{Surface: storage.SignupSurfaceWalletFreeGrant, Key: "1.2.3.4", Limit: 1}}
	if ok, err := store.UpgradeWalletPrepaidToDefaultWithCaps(ctx, "acct_wd", now.Add(-24*time.Hour), now, caps, storage.AuditEvent{}); err != nil || ok {
		t.Fatalf("already default = (%v,%v)", ok, err)
	}
	if can, err := store.CanGrantWalletFreeTierWithCaps(ctx, "acct_w1", now.Add(-24*time.Hour), caps); err != nil || !can {
		t.Fatalf("CanGrant before cap = (%v,%v)", can, err)
	}
	if ok, err := store.UpgradeWalletPrepaidToDefaultWithCaps(ctx, "acct_w1", now.Add(-24*time.Hour), now, caps, storage.AuditEvent{
		EventID: "aud_1", AccountID: "acct_w1", Actor: "acct_w1", Type: "wallet_free_tier_unlocked", Payload: `{"reason":"eth_mainnet_nonce","chain":"evm"}`, CreatedAt: now,
	}); err != nil || !ok {
		t.Fatalf("w1 upgrade = (%v,%v)", ok, err)
	}
	if a, _ := store.LookupAccount(ctx, "acct_w1"); a.QuotaClass != "default" {
		t.Fatalf("w1=%q", a.QuotaClass)
	}
	if can, err := store.CanGrantWalletFreeTierWithCaps(ctx, "acct_w2", now.Add(-24*time.Hour), caps); err != nil || can {
		t.Fatalf("CanGrant after cap = (%v,%v)", can, err)
	}
	if ok, err := store.UpgradeWalletPrepaidToDefaultWithCaps(ctx, "acct_w2", now.Add(-24*time.Hour), now, caps, storage.AuditEvent{}); !errors.Is(err, storage.ErrRateLimit) || ok {
		t.Fatalf("w2 capped = (%v,%v)", ok, err)
	}
	if ok, err := store.UpgradeWalletPrepaidToDefault(ctx, "acct_w2", storage.AuditEvent{
		EventID: "aud_2", AccountID: "acct_w2", Actor: "acct_w2", Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now,
	}); err != nil || !ok {
		t.Fatalf("w2 deposit upgrade = (%v,%v)", ok, err)
	}
	if ok, err := store.DowngradeWalletDefaultToPrepaid(ctx, "acct_w1", true, storage.AuditEvent{}); err != nil || ok {
		t.Fatalf("refund must preserve Option A: (%v,%v)", ok, err)
	}
	if ok, err := store.DowngradeWalletDefaultToPrepaid(ctx, "acct_w2", true, storage.AuditEvent{
		EventID: "aud_rev_2", AccountID: "acct_w2", Actor: "acct_w2", Type: "wallet_free_tier_revoked", Payload: `{"reason":"deposit_below_threshold"}`, CreatedAt: now,
	}); err != nil || !ok {
		t.Fatalf("refund must demote deposit unlock: (%v,%v)", ok, err)
	}
	if ok, err := store.DowngradeWalletDefaultToPrepaid(ctx, "acct_w1", false, storage.AuditEvent{
		EventID: "aud_disp_1", AccountID: "acct_w1", Actor: "acct_w1", Type: "wallet_free_tier_revoked", Payload: `{"reason":"stripe_dispute"}`, CreatedAt: now,
	}); err != nil || !ok {
		t.Fatalf("dispute must demote Option A: (%v,%v)", ok, err)
	}
	if ok, _ := store.UpgradeWalletPrepaidToDefault(ctx, "acct_w1", storage.AuditEvent{}); ok {
		t.Fatal("dispute-revoked wallet must stay blocked from Option B")
	}
	if ok, _ := store.CanGrantWalletFreeTierWithCaps(ctx, "acct_w1", now.Add(-24*time.Hour), []storage.IssuanceCap{{Surface: storage.SignupSurfaceWalletFreeGrant, Key: "9.9.9.9", Limit: 5}}); ok {
		t.Fatal("dispute-revoked wallet must stay blocked from Option A")
	}

	// Stripe dispute while wallet-only account is still prepaid records block once and blocks Option A/B.
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_disp_p", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_, _ = store.db.ExecContext(ctx, `INSERT INTO account_identities(account_id, provider, provider_user_id, email, created_at) VALUES('acct_disp_p', 'evm', '0x4444444444444444444444444444444444444444', '', ?)`, encodeTime(now))
	da := storage.AuditEvent{EventID: "aud_dp1", AccountID: "acct_disp_p", Actor: "acct_disp_p", Type: "wallet_free_tier_revoked", Payload: `{"reason":"stripe_dispute_or_clawback"}`, CreatedAt: now}
	if ok, err := store.DowngradeWalletDefaultToPrepaid(ctx, "acct_disp_p", false, da); err != nil || !ok {
		t.Fatalf("prepaid dispute = (%v,%v)", ok, err)
	}
	da.EventID = "aud_dp2"
	if ok, err := store.DowngradeWalletDefaultToPrepaid(ctx, "acct_disp_p", false, da); err != nil || ok {
		t.Fatalf("dup prepaid dispute = (%v,%v)", ok, err)
	}
	var rc int
	if _ = store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE actor='acct_disp_p' AND event_type='wallet_free_tier_revoked'`).Scan(&rc); rc != 1 {
		t.Fatalf("revCount=%d", rc)
	}
	dc := []storage.IssuanceCap{{Surface: storage.SignupSurfaceWalletFreeGrant, Key: "9.9.9.9", Limit: 5}}
	if ok, _ := store.CanGrantWalletFreeTierWithCaps(ctx, "acct_disp_p", now.Add(-24*time.Hour), dc); ok {
		t.Fatal("dispute-locked prepaid passed CanGrant")
	}
	if ok, _ := store.UpgradeWalletPrepaidToDefaultWithCaps(ctx, "acct_disp_p", now.Add(-24*time.Hour), now, dc, storage.AuditEvent{}); ok {
		t.Fatal("dispute-locked prepaid passed Upgrade")
	}
}
