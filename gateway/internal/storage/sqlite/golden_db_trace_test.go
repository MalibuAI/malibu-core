package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type goldenTraceStep struct {
	Action string         `json:"action"`
	Before map[string]any `json:"before"`
	After  map[string]any `json:"after"`
}

// snapshotInstantSignupDB adds the SPEC-006-R031 email variables for one
// email: whether any provider's identity holds its canonical form, and how
// many instant-signup identities exist for it.
func snapshotInstantSignupDB(t *testing.T, store *Store, accountID, email, ipKey string) map[string]any {
	t.Helper()
	snap := snapshotBuyerAuthDB(t, store, accountID, nil, nil)
	want := storage.CanonicalEmail(email)
	rows, err := store.db.Query(`SELECT provider, provider_user_id, email FROM account_identities`)
	if err != nil {
		t.Fatalf("scan identities: %v", err)
	}
	defer rows.Close()
	claim, mints := "none", 0
	for rows.Next() {
		var provider, userID, stored string
		if err := rows.Scan(&provider, &userID, &stored); err != nil {
			t.Fatalf("scan identity: %v", err)
		}
		if storage.CanonicalEmail(stored) == want {
			claim = "claimed"
		}
		if provider == "instant_email" && userID == want {
			mints++
		}
	}
	snap["email_claim"] = claim
	snap["instant_mints"] = mints
	var slots int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM public_issuance_events WHERE surface = ? AND client_ip = ?`, storage.SignupSurfaceInstant, ipKey).Scan(&slots); err != nil {
		t.Fatalf("count instant slots: %v", err)
	}
	snap["instant_slots"] = slots
	return snap
}

func snapshotBuyerAuthDB(t *testing.T, store *Store, accountID string, handoffHash, walletNonceHash []byte) map[string]any {
	t.Helper()
	acctStatus := "none"
	quotaClass := "none"
	_ = store.db.QueryRow(`SELECT status, quota_class FROM accounts WHERE account_id = ?`, accountID).Scan(&acctStatus, &quotaClass)

	handoffStatus := "none"
	consumptions := 0
	var consumedAt, expiresAt string
	if len(handoffHash) > 0 {
		if err := store.db.QueryRow(`SELECT consumed_at, expires_at FROM oauth_handoffs WHERE token_hash = ?`, handoffHash).Scan(&consumedAt, &expiresAt); err == nil {
			if consumedAt != "" {
				handoffStatus = "consumed"
				consumptions = 1
			} else {
				handoffStatus = "pending"
			}
		}
	}

	walletStatus := "none"
	walletConsumptions := 0
	var walletConsumedAt, walletExpiresAt string
	if len(walletNonceHash) > 0 {
		if err := store.db.QueryRow(`SELECT consumed_at, expires_at FROM wallet_auth_challenges WHERE nonce_hash = ?`, walletNonceHash).Scan(&walletConsumedAt, &walletExpiresAt); err == nil {
			if walletConsumedAt != "" {
				walletStatus = "consumed"
				walletConsumptions = 1
			} else {
				walletStatus = "pending"
			}
		}
	}

	var activeKeys, revokedKeys int
	_ = store.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE account_id = ? AND status = 'active'`, accountID).Scan(&activeKeys)
	_ = store.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE account_id = ? AND status = 'revoked'`, accountID).Scan(&revokedKeys)

	return map[string]any{
		"account_status":                acctStatus,
		"email_claim":                   "none",
		"instant_mints":                 0,
		"instant_slots":                 0,
		"handoff_status":                handoffStatus,
		"active_keys":                   activeKeys,
		"revoked_keys":                  revokedKeys,
		"handoff_consumptions":          consumptions,
		"wallet_challenge_status":       walletStatus,
		"wallet_challenge_consumptions": walletConsumptions,
		"quota_class":                   quotaClass,
		"device_status":                 "none",
		"device_collections":            0,
	}
}

// goldenDeviceTracker projects one device authorization onto the
// buyer-auth device_status/device_collections variables (SPEC-006-R040).
// A live row reports its status; once the row is gone the tracker reports
// how it left (collected, denied or expired), which the test sets.
type goldenDeviceTracker struct {
	hash    []byte
	handoff []byte
	gone    string
	keyIDs  []string
	started bool
}

func (d *goldenDeviceTracker) snapshot(t *testing.T, store *Store, accountID string) map[string]any {
	t.Helper()
	snap := snapshotBuyerAuthDB(t, store, accountID, d.handoff, nil)
	status := "none"
	if d.started {
		status = d.gone
		var live string
		if err := store.db.QueryRow(`SELECT status FROM device_authorizations WHERE device_code_hash = ?`, d.hash).Scan(&live); err == nil {
			status = live
		}
	}
	collections := 0
	for _, id := range d.keyIDs {
		var n int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE key_id = ? AND account_id = ?`, id, accountID).Scan(&n); err != nil {
			t.Fatalf("count device keys: %v", err)
		}
		collections += n
	}
	snap["device_status"] = status
	snap["device_collections"] = collections
	return snap
}

func (d *goldenDeviceTracker) start(t *testing.T, store *Store, userCode string, now time.Time) {
	t.Helper()
	if err := store.CreateDeviceAuthorization(context.Background(), storage.DeviceAuthorization{
		DeviceCodeHash: d.hash, UserCode: userCode, ClientName: "golden", IntervalSeconds: 5, ExpiresAt: now.Add(10 * time.Minute),
	}, storage.DeviceStartCaps{MaxLive: 100, MaxLivePerSubnet: 100}, now); err != nil {
		t.Fatalf("CreateDeviceAuthorization: %v", err)
	}
	d.started = true
}

// poll runs one PollDeviceAuthorization with a fresh candidate key and
// remembers the key ID so a mint shows up in device_collections.
func (d *goldenDeviceTracker) poll(t *testing.T, store *Store, id string, now time.Time) (storage.DevicePollResult, error) {
	t.Helper()
	key := oauthHandoffTestKey(id)
	d.keyIDs = append(d.keyIDs, key.KeyID)
	return store.PollDeviceAuthorization(context.Background(), d.hash, key, storage.DevicePollPolicy{MaxActiveKeys: 25}, now)
}

// TestGoldenDBTrace_BuyerAuth records real SQLite writes for the buyer-auth
// golden path and checks every transition against golden/specs/buyer-auth.spec.json.
func TestGoldenDBTrace_BuyerAuth(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := fixedTime()
	accountID := "acct_golden_trace"
	handoffHash := auth.StateHash("golden-handoff-token")

	var trace []goldenTraceStep

	// 1. CreateAccountAndHandoff
	before := snapshotBuyerAuthDB(t, store, accountID, handoffHash, nil)
	createAccount(t, store, accountID)
	if err := store.StoreOAuthHandoff(ctx, storage.OAuthHandoff{
		TokenHash: handoffHash,
		AccountID: accountID,
		Action:    "mint",
		CreatedAt: now,
		ExpiresAt: now.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StoreOAuthHandoff: %v", err)
	}
	after := snapshotBuyerAuthDB(t, store, accountID, handoffHash, nil)
	trace = append(trace, goldenTraceStep{Action: "CreateAccountAndHandoff", Before: before, After: after})

	// 2. ConsumeOAuthHandoff (and prove replay consumption is rejected by SQLite)
	before = after
	k1 := oauthHandoffTestKey("golden1")
	if _, err := store.ConsumeOAuthHandoff(ctx, handoffHash, k1, now.Add(time.Second)); err != nil {
		t.Fatalf("ConsumeOAuthHandoff: %v", err)
	}
	if _, err := store.ConsumeOAuthHandoff(ctx, handoffHash, oauthHandoffTestKey("golden1_replay"), now.Add(2*time.Second)); err == nil {
		t.Fatalf("expected replay ConsumeOAuthHandoff to fail, got nil")
	}
	after = snapshotBuyerAuthDB(t, store, accountID, handoffHash, nil)
	trace = append(trace, goldenTraceStep{Action: "ConsumeOAuthHandoff", Before: before, After: after})

	// 3. RotateAPIKey
	before = after
	k2 := oauthHandoffTestKey("golden2")
	k2.AccountID = accountID
	if err := store.RotateAPIKey(ctx, k1.KeyID, accountID, k2, "golden-test", "req-rotate-1"); err != nil {
		t.Fatalf("RotateAPIKey: %v", err)
	}
	after = snapshotBuyerAuthDB(t, store, accountID, handoffHash, nil)
	trace = append(trace, goldenTraceStep{Action: "RotateAPIKey", Before: before, After: after})

	// 4. RevokeAPIKey
	before = after
	if err := store.RevokeAPIKeyForAccount(ctx, accountID, k2.KeyID, "golden-test", "req-revoke-1"); err != nil {
		t.Fatalf("RevokeAPIKeyForAccount: %v", err)
	}
	after = snapshotBuyerAuthDB(t, store, accountID, handoffHash, nil)
	trace = append(trace, goldenTraceStep{Action: "RevokeAPIKey", Before: before, After: after})

	verifyGoldenTrace(t, "buyer-auth.spec.json", trace)

	// Trace 2: Wallet sign-in challenge -> prepaid-only account creation -> single-use consumption -> revoke.
	walletAcctID := "acct_golden_wallet_trace"
	nonceHash := auth.StateHash("wallet_auth:golden_nonce_1234")
	var walletTrace []goldenTraceStep

	// 1. IssueWalletChallenge
	wBefore := snapshotBuyerAuthDB(t, store, walletAcctID, nil, nonceHash)
	if err := store.StoreWalletAuthChallengeWithCap(ctx, storage.WalletAuthChallenge{
		NonceHash:     nonceHash,
		Chain:         "solana",
		WalletAddress: "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin",
		Domain:        "malibu.tech",
		Message:       "malibu.tech wants you to sign in",
		ClientIP:      "198.51.100.1",
		CreatedAt:     now,
		ExpiresAt:     now.Add(5 * time.Minute),
	}, 20, now); err != nil {
		t.Fatalf("StoreWalletAuthChallengeWithCap: %v", err)
	}
	wAfter := snapshotBuyerAuthDB(t, store, walletAcctID, nil, nonceHash)
	walletTrace = append(walletTrace, goldenTraceStep{Action: "IssueWalletChallenge", Before: wBefore, After: wAfter})

	// 2. WalletLoginCreateAccount (and prove replay is rejected by SQLite)
	wBefore = wAfter
	wk1 := oauthHandoffTestKey("golden_w1")
	res, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
		NonceHash:     nonceHash,
		Chain:         "solana",
		WalletAddress: "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin",
		AccountID:     walletAcctID,
		APIKey:        wk1,
		Now:           now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CompleteWalletAuthLogin: %v", err)
	}
	if res.Account.QuotaClass != "prepaid" {
		t.Fatalf("wallet login quota_class = %q, want prepaid", res.Account.QuotaClass)
	}
	if _, err := store.CompleteWalletAuthLogin(ctx, storage.WalletAuthLoginRequest{
		NonceHash:     nonceHash,
		Chain:         "solana",
		WalletAddress: "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin",
		AccountID:     "acct_replay_bad",
		APIKey:        oauthHandoffTestKey("golden_w_replay"),
		Now:           now.Add(2 * time.Second),
	}); err == nil {
		t.Fatalf("expected replay CompleteWalletAuthLogin to fail")
	}
	wAfter = snapshotBuyerAuthDB(t, store, walletAcctID, nil, nonceHash)
	walletTrace = append(walletTrace, goldenTraceStep{Action: "WalletLoginCreateAccount", Before: wBefore, After: wAfter})

	// 3. RevokeAPIKey
	wBefore = wAfter
	if err := store.RevokeAPIKeyForAccount(ctx, walletAcctID, wk1.KeyID, "golden-wallet-test", "req-w-revoke-1"); err != nil {
		t.Fatalf("RevokeAPIKeyForAccount wallet: %v", err)
	}
	wAfter = snapshotBuyerAuthDB(t, store, walletAcctID, nil, nonceHash)
	walletTrace = append(walletTrace, goldenTraceStep{Action: "RevokeAPIKey", Before: wBefore, After: wAfter})

	verifyGoldenTrace(t, "buyer-auth.spec.json", walletTrace)

	// Trace 3: SPEC-006-R031 instant signup -> refused second signup for the
	// same email (no key minted) -> revoke.
	instantAcctID := "acct_inst_golden_trace"
	var instantTrace []goldenTraceStep
	iBefore := snapshotInstantSignupDB(t, store, instantAcctID, "golden@mail-box.io", goldenInstantIP)
	ik := oauthHandoffTestKey("golden_instant1")
	ik.AccountID = instantAcctID
	if err := store.CreateInstantSignupAccountReserved(ctx, goldenInstantReservation(now, goldenInstantIP, "golden", 1000),
		storage.Account{AccountID: instantAcctID, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "instant_signup", CreatedAt: now},
		storage.AccountIdentity{AccountID: instantAcctID, Provider: "instant_email", ProviderUserID: "golden@mail-box.io", Email: "golden@mail-box.io", CreatedAt: now},
		storage.SignupEvent{EventID: "signup_golden_instant", AccountID: instantAcctID, ClientIP: goldenInstantIP, Provider: "instant_email", CreatedAt: now},
		ik,
	); err != nil {
		t.Fatalf("CreateInstantSignupAccountReserved: %v", err)
	}
	iAfter := snapshotInstantSignupDB(t, store, instantAcctID, "golden@mail-box.io", goldenInstantIP)
	instantTrace = append(instantTrace, goldenTraceStep{Action: "InstantSignupCreateAccount", Before: iBefore, After: iAfter})

	// A second signup for a canonical variant of the claimed email is refused:
	// no account, no key, and the claimed account's state is unchanged.
	iBefore = iAfter
	dup := oauthHandoffTestKey("golden_instant_dup")
	dup.AccountID = "acct_inst_golden_dup"
	if err := store.CreateInstantSignupAccountReserved(ctx, goldenInstantReservation(now, goldenInstantIP, "golden-dup", 1000),
		storage.Account{AccountID: dup.AccountID, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "instant_signup", CreatedAt: now},
		storage.AccountIdentity{AccountID: dup.AccountID, Provider: "instant_email", ProviderUserID: "golden+2@mail-box.io", Email: "golden+2@mail-box.io", CreatedAt: now},
		storage.SignupEvent{EventID: "signup_golden_instant_dup", AccountID: dup.AccountID, ClientIP: goldenInstantIP, Provider: "instant_email", CreatedAt: now},
		dup,
	); !errors.Is(err, storage.ErrEmailAccountExists) {
		t.Fatalf("second instant signup for one email: err=%v, want ErrEmailAccountExists", err)
	}
	if _, err := store.LookupAccount(ctx, dup.AccountID); err == nil {
		t.Fatalf("refused instant signup left an account behind")
	}
	iAfter = snapshotInstantSignupDB(t, store, instantAcctID, "golden@mail-box.io", goldenInstantIP)
	instantTrace = append(instantTrace, goldenTraceStep{Action: "InstantSignupRefuseClaimedEmail", Before: iBefore, After: iAfter})
	// A new email from the same address refused at a full global cap spends
	// no per-IP slot.
	iBefore = iAfter
	capped := oauthHandoffTestKey("golden_instant_cap")
	capped.AccountID = "acct_inst_golden_cap"
	var capErr *storage.SignupCapError
	if err := store.CreateInstantSignupAccountReserved(ctx, goldenInstantReservation(now, goldenInstantIP, "golden-cap", 1),
		storage.Account{AccountID: capped.AccountID, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "instant_signup", CreatedAt: now},
		storage.AccountIdentity{AccountID: capped.AccountID, Provider: "instant_email", ProviderUserID: "other@mail-box.io", Email: "other@mail-box.io", CreatedAt: now},
		storage.SignupEvent{EventID: "signup_golden_instant_cap", AccountID: capped.AccountID, ClientIP: goldenInstantIP, Provider: "instant_email", CreatedAt: now},
		capped,
	); !errors.As(err, &capErr) || capErr.Surface != storage.SignupSurfaceInstantGlobal {
		t.Fatalf("instant signup at full global cap: err=%v, want global cap", err)
	}
	iAfter = snapshotInstantSignupDB(t, store, instantAcctID, "golden@mail-box.io", goldenInstantIP)
	instantTrace = append(instantTrace, goldenTraceStep{Action: "InstantSignupRefuseAtCap", Before: iBefore, After: iAfter})
	iBefore = iAfter
	if err := store.RevokeAPIKeyForAccount(ctx, instantAcctID, ik.KeyID, "golden-instant-test", "req-i-revoke-1"); err != nil {
		t.Fatalf("RevokeAPIKeyForAccount instant: %v", err)
	}
	iAfter = snapshotInstantSignupDB(t, store, instantAcctID, "golden@mail-box.io", goldenInstantIP)
	instantTrace = append(instantTrace, goldenTraceStep{Action: "RevokeAPIKey", Before: iBefore, After: iAfter})
	verifyGoldenTrace(t, "buyer-auth.spec.json", instantTrace)

	// Trace 4: a GitHub identity holds the email first; an instant signup for
	// a canonical variant is refused and mints nothing, even when the caller
	// passes the raw address rather than its canonical form.
	claimAcctID := "acct_inst_golden_claim"
	var claimTrace []goldenTraceStep
	cBefore := snapshotInstantSignupDB(t, store, claimAcctID, "Claim.Me@gmail.com", goldenClaimIP)
	if err := store.CreateSignupAccount(ctx,
		storage.Account{AccountID: "acct_golden_gh_claim", Status: "active", QuotaClass: "default", CreatedAt: now},
		storage.AccountIdentity{AccountID: "acct_golden_gh_claim", Provider: "github", ProviderUserID: "gh-golden-claim", Email: "Claim.Me@gmail.com", CreatedAt: now},
		storage.SignupEvent{EventID: "signup_golden_gh_claim", AccountID: "acct_golden_gh_claim", ClientIP: "198.51.100.4", Provider: "github", CreatedAt: now},
	); err != nil {
		t.Fatalf("CreateSignupAccount github: %v", err)
	}
	cAfter := snapshotInstantSignupDB(t, store, claimAcctID, "Claim.Me@gmail.com", goldenClaimIP)
	claimTrace = append(claimTrace, goldenTraceStep{Action: "OtherProviderClaimsEmail", Before: cBefore, After: cAfter})
	cBefore = cAfter
	ck := oauthHandoffTestKey("golden_instant_claim")
	ck.AccountID = claimAcctID
	if err := store.CreateInstantSignupAccountReserved(ctx, goldenInstantReservation(now, goldenClaimIP, "claim", 1000),
		storage.Account{AccountID: claimAcctID, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "instant_signup", CreatedAt: now},
		storage.AccountIdentity{AccountID: claimAcctID, Provider: "instant_email", ProviderUserID: "claim.me+x@googlemail.com", Email: "claim.me+x@googlemail.com", CreatedAt: now},
		storage.SignupEvent{EventID: "signup_golden_instant_claim", AccountID: claimAcctID, ClientIP: goldenClaimIP, Provider: "instant_email", CreatedAt: now},
		ck,
	); !errors.Is(err, storage.ErrEmailAccountExists) {
		t.Fatalf("instant signup over a GitHub-held email: err=%v, want ErrEmailAccountExists", err)
	}
	cAfter = snapshotInstantSignupDB(t, store, claimAcctID, "Claim.Me@gmail.com", goldenClaimIP)
	claimTrace = append(claimTrace, goldenTraceStep{Action: "InstantSignupRefuseClaimedEmail", Before: cBefore, After: cAfter})
	verifyGoldenTrace(t, "buyer-auth.spec.json", claimTrace)

	// Traces 5-7: SPEC-006-R040 device authorization through the real store.
	runGoldenDeviceTrace(t, store, now, "acct_golden_device_ok", "BCDFGHJK", "collect")
	runGoldenDeviceTrace(t, store, now, "acct_golden_device_blocked", "BCDFGHJL", "blocked")
	runGoldenDeviceTrace(t, store, now, "acct_golden_device_expired", "BCDFGHJM", "expire")
	runGoldenDeviceTrace(t, store, now, "acct_golden_device_revoked", "BCDFGHJN", "revoked")
}

func runGoldenDeviceTrace(t *testing.T, store *Store, now time.Time, accountID, userCode, ending string) {
	t.Helper()
	ctx := context.Background()
	handoffHash := auth.StateHash("golden-device-handoff-" + accountID)
	dev := &goldenDeviceTracker{hash: auth.StateHash("golden-device-" + accountID), handoff: handoffHash}
	var trace []goldenTraceStep
	step := func(action string, fn func()) {
		t.Helper()
		before := dev.snapshot(t, store, accountID)
		fn()
		trace = append(trace, goldenTraceStep{Action: action, Before: before, After: dev.snapshot(t, store, accountID)})
	}
	step("CreateAccountAndHandoff", func() {
		createAccount(t, store, accountID)
		if err := store.StoreOAuthHandoff(ctx, storage.OAuthHandoff{TokenHash: handoffHash, AccountID: accountID, Action: "mint", CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute)}); err != nil {
			t.Fatalf("StoreOAuthHandoff: %v", err)
		}
	})
	// The buyer's Console key, which approves the device below.
	console := oauthHandoffTestKey(accountID + "_console")
	step("ConsumeOAuthHandoff", func() {
		if _, err := store.ConsumeOAuthHandoff(ctx, handoffHash, console, now.Add(time.Millisecond)); err != nil {
			t.Fatalf("ConsumeOAuthHandoff: %v", err)
		}
	})
	step("StartDevice", func() { dev.start(t, store, userCode, now) })
	if ending == "expire" {
		step("ExpireDevice", func() {
			res, err := dev.poll(t, store, accountID+"_late", now.Add(10*time.Minute))
			if err != nil || res.Outcome != storage.DevicePollExpired {
				t.Fatalf("expired poll = %+v, %v", res, err)
			}
			dev.gone = "expired"
		})
		verifyGoldenTrace(t, "buyer-auth.spec.json", trace)
		return
	}
	step("ApproveDevice", func() {
		if _, err := store.DecideDeviceAuthorization(ctx, userCode, accountID, console.KeyID, true, storage.DeviceKeyLimit{MaxActiveKeys: 25}, now.Add(time.Second)); err != nil {
			t.Fatalf("DecideDeviceAuthorization: %v", err)
		}
	})
	if ending == "revoked" {
		// Revoking the approving key withdraws the approval.
		step("RevokeAPIKey", func() {
			if err := store.RevokeAPIKeyForAccount(ctx, accountID, console.KeyID, "golden-device-test", "req-device-revoke"); err != nil {
				t.Fatalf("RevokeAPIKeyForAccount: %v", err)
			}
		})
		step("CollectDeviceWithdrawn", func() {
			res, err := dev.poll(t, store, accountID+"_revoked", now.Add(2*time.Second))
			if err != nil || res.Outcome != storage.DevicePollDenied {
				t.Fatalf("poll after approver revoke = %+v, %v", res, err)
			}
			dev.gone = "denied"
		})
		verifyGoldenTrace(t, "buyer-auth.spec.json", trace)
		return
	}
	if ending == "blocked" {
		step("BlockAccount", func() {
			if _, err := store.db.Exec(`UPDATE accounts SET status = 'blocked' WHERE account_id = ?`, accountID); err != nil {
				t.Fatal(err)
			}
		})
		step("CollectDeviceWithdrawn", func() {
			res, err := dev.poll(t, store, accountID+"_blocked", now.Add(2*time.Second))
			if err != nil || res.Outcome != storage.DevicePollDenied {
				t.Fatalf("blocked poll = %+v, %v", res, err)
			}
			dev.gone = "denied"
		})
		verifyGoldenTrace(t, "buyer-auth.spec.json", trace)
		return
	}
	step("CollectDevice", func() {
		res, err := dev.poll(t, store, accountID+"_mint", now.Add(2*time.Second))
		if err != nil || res.Outcome != storage.DevicePollApproved || res.AccountID != accountID {
			t.Fatalf("approved poll = %+v, %v", res, err)
		}
		// A replayed poll is refused and mints nothing.
		if _, err := dev.poll(t, store, accountID+"_replay", now.Add(3*time.Second)); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("replayed poll err = %v, want ErrNotFound", err)
		}
		dev.gone = "collected"
	})
	verifyGoldenTrace(t, "buyer-auth.spec.json", trace)
}

const (
	goldenInstantIP = "198.51.100.2"
	goldenClaimIP   = "198.51.100.5"
)

func goldenInstantReservation(now time.Time, ip, emailKey string, global int) *storage.InstantSignupReservation {
	return &storage.InstantSignupReservation{
		WindowStart: now.Add(-24 * time.Hour), GlobalLimit: global,
		IPKey: ip, IPLimit: 3, SubnetKey: "v4:198.51.100.0/24", SubnetLimit: 10,
		EmailKey: "email:" + emailKey, EmailLimit: 3, ProbeLimit: 3,
	}
}

func verifyGoldenTrace(t *testing.T, specName string, trace []goldenTraceStep) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	traceFile := filepath.Join(t.TempDir(), "trace.jsonl")
	f, err := os.Create(traceFile)
	if err != nil {
		t.Fatalf("create trace file: %v", err)
	}
	enc := json.NewEncoder(f)
	for _, step := range trace {
		if err := enc.Encode(step); err != nil {
			_ = f.Close()
			t.Fatalf("encode trace step: %v", err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close trace file: %v", err)
	}

	script := filepath.Join(repoRoot, "scripts", "golden", "verify_specs.py")
	spec := filepath.Join(repoRoot, "golden", "specs", specName)
	cmd := exec.Command("python3", script, "--verify-trace", spec, traceFile)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("DB trace failed formal spec verification (%s): %v\n%s", specName, err, string(out))
	}
}
