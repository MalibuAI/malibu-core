package sqlite

import (
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestResellerStorageKeyKindImmutabilitySuspendAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "reseller.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	acctID := "acct_reseller_store"
	if err := st.CreateAccount(ctx, storage.Account{AccountID: acctID}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Create a child key (starts suspended with suspended_by='init').
	hash := sha256.Sum256([]byte("child-secret-1"))
	childKey := storage.APIKey{
		KeyID:            "key_child_1",
		AccountID:        acctID,
		KeyHash:          hash[:],
		KeyHashPrefix:    "mp_subkey1ab",
		Status:           "suspended",
		CreatedAt:        now,
		KeyKind:          storage.KeyKindResellerChild,
		ExternalID:       "whmcs-svc-1",
		RPMLimit:         60,
		ConcurrencyLimit: 5,
	}
	if err := st.CreateResellerKeyAtomic(ctx, storage.ResellerKeyCreateParams{
		Key:                childKey,
		AllowedModels:      []string{"deepseek/deepseek-v3"},
		DefaultTrustTier:   "standard",
		Actor:              "reseller",
		RequestID:          "req-create-1",
		MaxActiveChildKeys: 1000,
		MintLimitPerMinute: 30,
		MintLimitPerDay:    500,
	}, now); err != nil {
		t.Fatalf("CreateResellerKeyAtomic: %v", err)
	}

	// DB trigger must reject changing api_keys.key_kind.
	if _, err := st.db.ExecContext(ctx, `UPDATE api_keys SET key_kind = 'standard' WHERE key_id = ?`, childKey.KeyID); err == nil {
		t.Fatalf("expected api_keys_key_kind_immutable trigger to reject key_kind change")
	}

	// Non-operator cannot resume an init-suspended key; init_complete can.
	if _, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, "reseller", "req-1", now); !errors.Is(err, ErrOperatorSuspended) {
		t.Fatalf("expected ErrOperatorSuspended resuming init key as reseller, got %v", err)
	}
	resumed, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, "init_complete", "req-2", now)
	if err != nil || resumed.Status != "active" {
		t.Fatalf("init_complete resume failed: %+v err=%v", resumed, err)
	}

	// Operator kill-switch marks suspended_by='operator'; neither reseller nor init_complete may resume.
	if n, err := st.SuspendAllResellerChildren(ctx, acctID, "operator", "req-kill", now); err != nil || n != 1 {
		t.Fatalf("SuspendAllResellerChildren: n=%d err=%v", n, err)
	}
	for _, actor := range []string{"reseller", "init_complete"} {
		if _, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, actor, "req-try-"+actor, now); !errors.Is(err, ErrOperatorSuspended) {
			t.Fatalf("expected ErrOperatorSuspended for actor %q, got %v", actor, err)
		}
	}
	// Explicit operator resume succeeds.
	if opResumed, err := st.SetAPIKeySuspendedForAccount(ctx, acctID, childKey.KeyID, false, "operator", "req-op-resume", now); err != nil || opResumed.Status != "active" {
		t.Fatalf("operator resume failed: %+v err=%v", opResumed, err)
	}

	// Idempotency guard rejects unredacted api_key or full token, accepts 12-char key_prefix.
	badJSON := storage.IdempotencyRecord{
		AccountID:        acctID,
		Operation:        "create_child_key",
		IdempotencyKey:   "idem-bad-1",
		RequestHash:      "h1",
		ResponseStatus:   201,
		ResponseBodyJSON: `{"key_id":"k","api_key":"secret"}`,
		CreatedAt:        now,
		ExpiresAt:        now.Add(time.Hour),
	}
	if err := st.SaveResellerIdempotency(ctx, badJSON); err == nil {
		t.Fatalf("expected SaveResellerIdempotency to reject unredacted api_key field")
	}
	badToken := badJSON
	badToken.IdempotencyKey = "idem-bad-2"
	badToken.ResponseBodyJSON = `{"note":"` + "mp_subkey1" + strings.Repeat("a", 36) + `"}`
	if err := st.SaveResellerIdempotency(ctx, badToken); err == nil {
		t.Fatalf("expected SaveResellerIdempotency to reject full reseller token")
	}
	okRec := storage.IdempotencyRecord{
		AccountID:        acctID,
		Operation:        "create_child_key",
		IdempotencyKey:   "idem-ok-1",
		RequestHash:      "h_ok",
		ResponseStatus:   201,
		ResponseBodyJSON: `{"key_id":"key_child_1","key_prefix":"mp_subkey1ab","api_key_redacted":true}`,
		CreatedAt:        now,
		ExpiresAt:        now.Add(time.Hour),
	}
	if err := st.SaveResellerIdempotency(ctx, okRec); err != nil {
		t.Fatalf("expected valid redacted idempotency record with key_prefix to save, got %v", err)
	}
	if got, found, err := st.GetResellerIdempotency(ctx, acctID, "create_child_key", "idem-ok-1"); err != nil || !found || got.RequestHash != "h_ok" {
		t.Fatalf("GetResellerIdempotency unexpired: found=%v got=%+v err=%v", found, got, err)
	}
	// Conflict with mismatched request hash is refused.
	conflictRec := okRec
	conflictRec.RequestHash = "h_other"
	if err := st.SaveResellerIdempotency(ctx, conflictRec); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
	// Expired record is treated as not found and can be overwritten.
	expiredRec := storage.IdempotencyRecord{
		AccountID:        acctID,
		Operation:        "create_child_key",
		IdempotencyKey:   "idem-exp-1",
		RequestHash:      "h_old",
		ResponseStatus:   201,
		ResponseBodyJSON: `{"key_id":"key_old"}`,
		CreatedAt:        now.Add(-48 * time.Hour),
		ExpiresAt:        now.Add(-24 * time.Hour),
	}
	if err := st.SaveResellerIdempotency(ctx, expiredRec); err != nil {
		t.Fatalf("save expired seed: %v", err)
	}
	if _, found, err := st.GetResellerIdempotency(ctx, acctID, "create_child_key", "idem-exp-1"); err != nil || found {
		t.Fatalf("expected expired idempotency record to return found=false, got found=%v err=%v", found, err)
	}
}
