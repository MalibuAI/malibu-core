package main

import (
	"testing"
	"time"
)

func TestResolvePreDrain(t *testing.T) {
	opts, err := resolveRuntimeOptions("", "", "", "", envMap(nil))
	if err != nil || opts.PreDrain != 0 {
		t.Fatalf("default pre-drain=%s err=%v; must be 0 (listener closes at once, as before)", opts.PreDrain, err)
	}
	env := envMap(map[string]string{envPreDrain: "20"})
	if opts, err = resolveRuntimeOptions("", "", "", "", env); err != nil || opts.PreDrain != 20*time.Second {
		t.Fatalf("env pre-drain=%s err=%v", opts.PreDrain, err)
	}
	// The flag wins over the environment, and 0 is a valid explicit value.
	if opts, err = resolveRuntimeOptions("", "", "", "0", env); err != nil || opts.PreDrain != 0 {
		t.Fatalf("flag pre-drain=%s err=%v", opts.PreDrain, err)
	}
	if opts, err = resolveRuntimeOptions("", "", "", "60", envMap(nil)); err != nil || opts.PreDrain != maxPreDrain {
		t.Fatalf("max pre-drain=%s err=%v", opts.PreDrain, err)
	}
	for _, bad := range []string{"-1", "61", "abc", "1.5", "99999999999999999999"} {
		if _, err := resolveRuntimeOptions("", "", "", bad, envMap(nil)); err == nil {
			t.Fatalf("accepted pre-drain %q", bad)
		}
	}
}

func TestPreDrainWaitSleepsOnlyWhenSet(t *testing.T) {
	var slept []time.Duration
	sleep := func(d time.Duration) { slept = append(slept, d) }
	preDrainWait(0, sleep)
	preDrainWait(-time.Second, sleep)
	if len(slept) != 0 {
		t.Fatalf("slept %v for a zero pre-drain", slept)
	}
	preDrainWait(15*time.Second, sleep)
	if len(slept) != 1 || slept[0] != 15*time.Second {
		t.Fatalf("slept %v, want [15s]", slept)
	}
}

// Background loops stop with the signal context, before the pre-drain, so
// the delay must stay short.
func TestPreDrainCapIsShort(t *testing.T) {
	if maxPreDrain > time.Minute {
		t.Fatalf("maxPreDrain %s: background loops are stopped during pre-drain, keep it short", maxPreDrain)
	}
}
