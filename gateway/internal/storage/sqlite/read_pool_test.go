package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenReadOnlyPoolSize(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	w, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if got := ro.db.Stats().MaxOpenConnections; got != 8 {
		t.Fatalf("read-only MaxOpenConnections = %d, want 8", got)
	}
}
