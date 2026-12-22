package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSetWALAutoCheckpointBounds(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for pages, ok := range map[int]bool{99: false, 100: true, 4000: true, 12288: true, 12289: false} {
		if err := st.SetWALAutoCheckpoint(ctx, pages); (err == nil) != ok {
			t.Errorf("%d pages: err = %v, want ok=%v", pages, err, ok)
		}
	}
}
