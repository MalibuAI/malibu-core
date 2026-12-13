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

	// Startup migration moves wallet-only accounts to prepaid while preserving dual-identity GitHub and keyless prepaid_*.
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

	// Returning CompleteWalletAuthLogin also moves a wallet-only account whose quota_class was still 'default' to 'prepaid'.
	if _, err := store.db.ExecContext(ctx, `UPDATE accounts SET quota_class = 'default' WHERE account_id = 'acct_legacy_wallet'`); err != nil {
		t.Fatalf("reset wallet quota_class: %v", err)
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
	res := loginWallet("solana", "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin", "legacy_upgrade", time.Second)
	if res.Created || res.Account.AccountID != "acct_legacy_wallet" || res.Account.QuotaClass != "prepaid" {
		t.Fatalf("returning login did not update wallet-only quota_class to prepaid: %+v", res)
	}

	// Returning wallet login on a wallet+github account keeps quota_class='default'.
	resDual := loginWallet("evm", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "dual_wallet", 2*time.Second)
	if resDual.Created || resDual.Account.AccountID != "acct_wallet_plus_github" || resDual.Account.QuotaClass != "default" {
		t.Fatalf("returning login dropped default quota on wallet+github account: %+v", resDual)
	}

	// Linking a non-wallet identity onto an existing wallet-only prepaid account restores default via login and startup migration.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO account_identities(account_id, provider, provider_user_id, created_at) VALUES ('acct_legacy_wallet', 'github', 'gh_linked_99', ?)`, encodeTime(now)); err != nil {
		t.Fatalf("link github identity: %v", err)
	}
	resRestore := loginWallet("solana", "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin", "restore_default", 3*time.Second)
	if resRestore.Account.QuotaClass != "default" {
		t.Fatalf("CompleteWalletAuthLogin restore = %+v, want quota_class=default", resRestore)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE accounts SET quota_class = 'prepaid' WHERE account_id = 'acct_legacy_wallet'`); err != nil {
		t.Fatalf("reset to prepaid before migrate check: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate restore: %v", err)
	}
	restoredAcct, err := store.LookupAccount(ctx, "acct_legacy_wallet")
	if err != nil || restoredAcct.QuotaClass != "default" {
		t.Fatalf("Migrate restore = (%+v, %v), want quota_class=default", restoredAcct, err)
	}
}
