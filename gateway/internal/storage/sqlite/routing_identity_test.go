package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// The routing identity lookup runs on every chat attempt; on the read-only
// handle it must answer with committed links while a settlement write holds
// the single primary connection.
func TestRoutingGitHubIdentitiesReadOnlyDuringHeldWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	primary, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	createAccount(t, primary, "acct")
	if err := primary.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct", Provider: "github", ProviderUserID: "7", CreatedAt: fixedTime()}); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	conn, err := primary.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer conn.ExecContext(context.Background(), `ROLLBACK`)
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO account_identities (account_id, provider, provider_user_id, created_at) VALUES ('acct', 'github', '8', '2026-05-29T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	// The primary pool's only connection is held: a lookup on it stalls.
	stalled, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := primary.RoutingGitHubIdentities(stalled, "acct"); err == nil {
		t.Fatal("primary lookup answered while its single connection was held")
	}

	prompt, cancelPrompt := context.WithTimeout(ctx, time.Second)
	defer cancelPrompt()
	start := time.Now()
	ids, err := reader.RoutingGitHubIdentities(prompt, "acct")
	if err != nil || !reflect.DeepEqual(ids, []int64{7}) {
		t.Fatalf("committed identity through reader while writer held: ids=%v err=%v", ids, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("reader lookup took %v while writer held", elapsed)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	ids, err = reader.RoutingGitHubIdentities(prompt, "acct")
	if err != nil || !reflect.DeepEqual(ids, []int64{7, 8}) {
		t.Fatalf("fresh identity after commit: ids=%v err=%v", ids, err)
	}
}

func TestHasVerifiedIdentity(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	createAccount(t, store, "acct_none")
	createAccount(t, store, "acct_instant")
	createAccount(t, store, "acct_evm")
	createAccount(t, store, "acct_sol")
	createAccount(t, store, "acct_oauth")
	createAccount(t, store, "acct_upgraded")

	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_instant", Provider: "instant_email", ProviderUserID: "u@example.com", Email: "u@example.com", CreatedAt: fixedTime()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_evm", Provider: "evm", ProviderUserID: "0x1111111111111111111111111111111111111111", CreatedAt: fixedTime()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_sol", Provider: "solana", ProviderUserID: "So11111111111111111111111111111111111111112", CreatedAt: fixedTime()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_oauth", Provider: "github", ProviderUserID: "123", CreatedAt: fixedTime()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_upgraded", Provider: "instant_email", ProviderUserID: "u2@example.com", Email: "u2@example.com", CreatedAt: fixedTime()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_upgraded", Provider: "google", ProviderUserID: "g-999", CreatedAt: fixedTime()}); err != nil {
		t.Fatal(err)
	}

	for acct, want := range map[string]bool{
		"":              false,
		"acct_none":     false,
		"acct_instant":  false,
		"acct_evm":      false,
		"acct_sol":      false,
		"acct_oauth":    true,
		"acct_upgraded": true,
	} {
		got, err := store.HasVerifiedIdentity(ctx, acct)
		if err != nil || got != want {
			t.Fatalf("HasVerifiedIdentity(%q) = (%v, %v), want (%v, nil)", acct, got, err, want)
		}
	}
}
