//go:build !zdr_ramonly

package main

import (
	"path/filepath"
	"testing"
)

func TestNonEnclaveBuildLoadsPersistedIdentity(t *testing.T) {
	if zdrRAMOnlyBuild {
		t.Fatal("default build must report zdrRAMOnlyBuild=false")
	}
	path := filepath.Join(t.TempDir(), "id.json")
	first, err := loadPersistedIdentity(path)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	second, err := loadPersistedIdentity(path)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	a, _ := first.KeyFingerprint()
	b, _ := second.KeyFingerprint()
	if a != b {
		t.Fatalf("persisted identity changed across loads: %s != %s", a, b)
	}
}
