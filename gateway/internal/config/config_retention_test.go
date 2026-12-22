package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestStorageRetentionValidation(t *testing.T) {
	base := Default().Storage.Retention
	if err := base.validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
	cases := map[string]func(*StorageRetentionConfig){
		"bad usage mode":        func(r *StorageRetentionConfig) { r.UsageEvents = "on" },
		"empty mode":            func(r *StorageRetentionConfig) { r.ConcurrencyReservations = "" },
		"interval too short":    func(r *StorageRetentionConfig) { r.IntervalMinutes = 1 },
		"batch zero":            func(r *StorageRetentionConfig) { r.BatchSize = 0 },
		"batch too big":         func(r *StorageRetentionConfig) { r.BatchSize = 5000 },
		"negative pause":        func(r *StorageRetentionConfig) { r.BatchPauseMillis = -1 },
		"cap below batch":       func(r *StorageRetentionConfig) { r.MaxRowsPerPass = 10 },
		"cap above upper bound": func(r *StorageRetentionConfig) { r.MaxRowsPerPass = 20_000_000 },
	}
	for name, mutate := range cases {
		r := base
		mutate(&r)
		if err := r.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBackgroundWALCheckpointSwitch(t *testing.T) {
	for text, want := range map[string]bool{
		"storage: {driver: sqlite}":                   true,
		"storage: {background_wal_checkpoint: false}": false,
	} {
		cfg := Default()
		if err := yaml.Unmarshal([]byte(text), &cfg); err != nil {
			t.Fatal(err)
		}
		if got := cfg.Storage.BackgroundWALCheckpoint; got != want {
			t.Errorf("%s: %v, want %v", text, got, want)
		}
	}
}
