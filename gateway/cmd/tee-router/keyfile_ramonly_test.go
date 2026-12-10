//go:build zdr_ramonly

package main

import (
	"errors"
	"testing"
)

func TestZDRRAMOnlyBuildRejectsKeyFile(t *testing.T) {
	if !zdrRAMOnlyBuild {
		t.Fatal("zdr_ramonly build must report zdrRAMOnlyBuild=true")
	}
	id, err := loadPersistedIdentity("/tmp/must-not-persist.json")
	if id != nil || !errors.Is(err, errKeyFileUnsupported) {
		t.Fatalf("expected errKeyFileUnsupported, got id=%v err=%v", id, err)
	}
}
