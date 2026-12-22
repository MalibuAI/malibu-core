package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// countingReadStore is the production read-only handle with key lookups
// counted.
type countingReadStore struct {
	*sqlite.Store
	keyLookups atomic.Int64
}

func (c *countingReadStore) ValidateAPIKeyHash(ctx context.Context, keyHash []byte) (storage.KeyValidation, error) {
	c.keyLookups.Add(1)
	return c.Store.ValidateAPIKeyHash(ctx, keyHash)
}

// API key validation reads through the read-only handle, not the writer
// connection, and still sees a revocation on the very next request.
func TestKeyValidationUsesReadOnlyHandleAndSeesRevocation(t *testing.T) {
	var ro *countingReadStore
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {}, func(s *Server) {
		readOnly, err := sqlite.OpenReadOnly(context.Background(), s.cfg.Storage.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = readOnly.Close() })
		ro = &countingReadStore{Store: readOnly}
		s.readOnlyStore = ro
	})
	key := createAccountAndKey(t, store, cfg, "acct_key_ro")

	get := func() int {
		req := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := get(); code != http.StatusOK {
		t.Fatalf("usage status %d, want 200", code)
	}
	if ro.keyLookups.Load() == 0 {
		t.Fatal("key validation did not use the read-only handle")
	}

	keys, err := store.ListAPIKeys(context.Background(), "acct_key_ro")
	if err != nil || len(keys) == 0 {
		t.Fatalf("list keys: %v %v", keys, err)
	}
	if err := store.RevokeAPIKey(context.Background(), keys[0].KeyID, "test", "req-ro"); err != nil {
		t.Fatal(err)
	}
	if code := get(); code != http.StatusForbidden {
		t.Fatalf("status after revoke %d, want 403", code)
	}
}
