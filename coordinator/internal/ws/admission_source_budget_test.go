package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

// SPEC-002 FR-P16: per-source hourly budget for new provisional IDs.

func sourceBudgetManager(perSource, global int, now *time.Time) *AdmissionManager {
	return NewAdmissionManager(config.AdmissionConfig{
		ProvisionalAdmissionRatePerHour:          global,
		ProvisionalAdmissionRatePerSourcePerHour: perSource,
		ProvisionalPoolMax:                       1000,
		ProvisionalQuotaPerHour:                  10,
		ProvisionalTierWeight:                    0.3,
	}, func() time.Time { return *now })
}

// admitFromSource runs one reserve, commit and release for a new session.
func admitFromSource(a *AdmissionManager, providerID, source string) (admitted bool, reason string) {
	hello := Hello{ProviderID: providerID, Hostname: "host", ModelID: "model", BinaryVersion: "1.2.0"}
	_, code, reason := a.ReserveAdmissionAsFromSource(hello, pool.TierProvisional, 0, source)
	if code != 0 {
		if code != CloseProvisionalRateLimited {
			return false, fmt.Sprintf("unexpected close code %d: %s", code, reason)
		}
		return false, reason
	}
	a.CommitReservedAdmissionAsFromSource(hello, pool.TierProvisional, source)
	a.ReleasePendingProvisionalFor(providerID, source)
	return true, ""
}

type captureAdmissionStore struct {
	saves int
	saved AdmissionState
}

func (c *captureAdmissionStore) LoadAdmissionState(context.Context) (AdmissionState, error) {
	return AdmissionState{}, nil
}

func (c *captureAdmissionStore) SaveAdmissionState(_ context.Context, state AdmissionState) error {
	c.saves++
	c.saved = state
	return nil
}

func (a *AdmissionManager) globalAdmissionsForTest() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.admissions)
}

func TestAdmissionPerSourceBudgetForNewIDs(t *testing.T) {
	const sourceA, sourceB = "198.51.100.7", "198.51.100.8"
	type step struct {
		providerID string
		source     string
		advance    time.Duration
		want       bool
	}
	cases := []struct {
		name       string
		perSource  int
		global     int
		steps      []step
		wantGlobal int
	}{
		{
			name: "budget_then_refusal_and_other_source", perSource: 3, global: 100,
			steps: []step{
				{providerID: "a-1", source: sourceA, want: true},
				{providerID: "a-2", source: sourceA, want: true},
				{providerID: "a-3", source: sourceA, want: true},
				{providerID: "a-4", source: sourceA, want: false},
				{providerID: "a-5", source: sourceA, want: false},
				{providerID: "b-1", source: sourceB, want: true},
			},
			wantGlobal: 4,
		},
		{
			name: "known_id_not_counted", perSource: 2, global: 100,
			steps: []step{
				{providerID: "a-1", source: sourceA, want: true},
				{providerID: "a-2", source: sourceA, want: true},
				{providerID: "a-3", source: sourceA, want: false},
				{providerID: "a-1", source: sourceA, want: true},
				{providerID: "a-2", source: sourceA, want: true},
				{providerID: "a-1", source: sourceB, want: true},
			},
			wantGlobal: 2,
		},
		{
			name: "zero_disables", perSource: 0, global: 100,
			steps: []step{
				{providerID: "a-1", source: sourceA, want: true},
				{providerID: "a-2", source: sourceA, want: true},
				{providerID: "a-3", source: sourceA, want: true},
				{providerID: "a-4", source: sourceA, want: true},
				{providerID: "a-5", source: sourceA, want: true},
			},
			wantGlobal: 5,
		},
		{
			name: "ipv6_addresses_in_one_64_share_a_budget", perSource: 2, global: 100,
			steps: []step{
				{providerID: "a-1", source: "2001:db8:1:2::1", want: true},
				{providerID: "a-2", source: "2001:db8:1:2:ffff:ffff:ffff:ffff", want: true},
				{providerID: "a-3", source: "2001:db8:1:2:abcd::9", want: false},
				{providerID: "b-1", source: "2001:db8:1:3::1", want: true},
				{providerID: "b-2", source: "2001:db8:1:3::2", want: true},
				{providerID: "b-3", source: "2001:db8:1:3::3", want: false},
			},
			wantGlobal: 4,
		},
		{
			name: "ipv4_mapped_ipv6_equals_its_ipv4", perSource: 2, global: 100,
			steps: []step{
				{providerID: "a-1", source: sourceA, want: true},
				{providerID: "a-2", source: "::ffff:" + sourceA, want: true},
				{providerID: "a-3", source: sourceA, want: false},
				{providerID: "a-4", source: "::ffff:" + sourceA, want: false},
				{providerID: "b-1", source: "::ffff:" + sourceB, want: true},
			},
			wantGlobal: 3,
		},
		{
			name: "empty_and_unparsable_sources_share_one_key", perSource: 2, global: 100,
			steps: []step{
				{providerID: "a-1", source: "", want: true},
				{providerID: "a-2", source: "not-an-address", want: true},
				{providerID: "a-3", source: "", want: false},
				{providerID: "a-4", source: "198.51.100.7, 198.51.100.8", want: false},
				{providerID: "a-5", source: "another-value", want: false},
				{providerID: "b-1", source: sourceB, want: true},
			},
			wantGlobal: 3,
		},
		{
			name: "loopback_exempt", perSource: 1, global: 100,
			steps: []step{
				{providerID: "a-1", source: "127.0.0.1", want: true},
				{providerID: "a-2", source: "127.0.0.1", want: true},
				{providerID: "a-3", source: "127.8.9.10", want: true},
				{providerID: "a-4", source: "::1", want: true},
				{providerID: "a-5", source: "::ffff:127.0.0.1", want: true},
			},
			wantGlobal: 5,
		},
		{
			name: "window_rolls", perSource: 1, global: 100,
			steps: []step{
				{providerID: "a-1", source: sourceA, want: true},
				{providerID: "a-2", source: sourceA, advance: 59 * time.Minute, want: false},
				{providerID: "a-2", source: sourceA, advance: 2 * time.Minute, want: true},
			},
			wantGlobal: 1,
		},
		{
			name: "global_budget_still_applies", perSource: 3, global: 2,
			steps: []step{
				{providerID: "a-1", source: sourceA, want: true},
				{providerID: "b-1", source: sourceB, want: true},
				{providerID: "a-2", source: sourceA, want: false},
			},
			wantGlobal: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			adm := sourceBudgetManager(tc.perSource, tc.global, &now)
			for i, st := range tc.steps {
				now = now.Add(st.advance)
				before := adm.globalAdmissionsForTest()
				got, reason := admitFromSource(adm, st.providerID, st.source)
				if got != st.want {
					t.Fatalf("step %d (%s from %q): admitted=%v reason=%q, want %v", i, st.providerID, st.source, got, reason, st.want)
				}
				if !got {
					if !strings.HasPrefix(reason, "provisional_rate_limited: ") {
						t.Fatalf("step %d: reason = %q, want provisional_rate_limited prefix", i, reason)
					}
					if after := adm.globalAdmissionsForTest(); after != before {
						t.Fatalf("step %d: refused admission changed global budget use %d -> %d", i, before, after)
					}
				}
			}
			if got := adm.globalAdmissionsForTest(); got != tc.wantGlobal {
				t.Fatalf("global budget use = %d, want %d", got, tc.wantGlobal)
			}
		})
	}
}

func TestAdmissionPerSourceBudgetRefusalReasonNamesSourceBudget(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	adm := sourceBudgetManager(1, 100, &now)
	if ok, reason := admitFromSource(adm, "a-1", "198.51.100.7"); !ok {
		t.Fatalf("first admission refused: %s", reason)
	}
	_, reason := admitFromSource(adm, "a-2", "198.51.100.7")
	if reason != "provisional_rate_limited: max 1 admissions per source per hour" {
		t.Fatalf("reason = %q", reason)
	}
	if records := adm.Records(nil); len(records) != 1 {
		t.Fatalf("records = %+v, want only the admitted ID", records)
	}
}

// In-flight reservations for new IDs count against their source until the
// session that made them releases them.
func TestAdmissionPerSourceBudgetCountsPendingReservations(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	adm := sourceBudgetManager(2, 100, &now)
	const source = "198.51.100.7"
	reserve := func(id string) bool {
		_, code, _ := adm.ReserveAdmissionAsFromSource(Hello{ProviderID: id}, pool.TierProvisional, 0, source)
		return code == 0
	}
	if !reserve("a-1") || !reserve("a-2") {
		t.Fatal("first two reservations refused")
	}
	if reserve("a-3") {
		t.Fatal("third concurrent reservation admitted, want refused")
	}
	// The same ID reserving again does not take a second share.
	if !reserve("a-1") {
		t.Fatal("repeat reservation for a pending ID refused")
	}
	// One of the two a-1 sessions ends: the other session's hold remains.
	adm.ReleasePendingProvisionalFor("a-1", source)
	if reserve("a-3") {
		t.Fatal("reservation admitted while another session still holds a-1")
	}
	// A release for the same ID from another source drops no hold here.
	adm.ReleasePendingProvisionalFor("a-1", "198.51.100.99")
	if reserve("a-3") {
		t.Fatal("release from another source dropped this source's hold")
	}
	adm.ReleasePendingProvisionalFor("a-1", source)
	if !reserve("a-3") {
		t.Fatal("reservation after the last a-1 release refused")
	}
	adm.CommitReservedAdmissionAsFromSource(Hello{ProviderID: "a-2"}, pool.TierProvisional, source)
	adm.ReleasePendingProvisionalFor("a-2", source)
	adm.CommitReservedAdmissionAsFromSource(Hello{ProviderID: "a-3"}, pool.TierProvisional, source)
	adm.ReleasePendingProvisionalFor("a-3", source)
	if reserve("a-4") {
		t.Fatal("reservation over the committed budget admitted")
	}
	if got := adm.globalAdmissionsForTest(); got != 2 {
		t.Fatalf("global budget use = %d, want 2", got)
	}
	adm.mu.Lock()
	holds := len(adm.sourcePending)
	adm.mu.Unlock()
	if holds != 0 {
		t.Fatalf("holds left after every release = %d, want 0", holds)
	}
}

func TestAdmissionSourceKey(t *testing.T) {
	cases := []struct {
		source     string
		wantKey    string
		wantExempt bool
	}{
		{source: "198.51.100.7", wantKey: "198.51.100.7"},
		{source: " 198.51.100.7 ", wantKey: "198.51.100.7"},
		{source: "::ffff:198.51.100.7", wantKey: "198.51.100.7"},
		{source: "2001:db8:1:2:3:4:5:6", wantKey: "2001:db8:1:2::/64"},
		{source: "2001:db8:1:2::1", wantKey: "2001:db8:1:2::/64"},
		{source: "fe80::1%en0", wantKey: "fe80::/64"},
		{source: "", wantKey: admissionSourceUnparsedKey},
		{source: "not-an-address", wantKey: admissionSourceUnparsedKey},
		{source: "198.51.100.7:443", wantKey: admissionSourceUnparsedKey},
		{source: "127.0.0.1", wantExempt: true},
		{source: "127.200.1.1", wantExempt: true},
		{source: "::1", wantExempt: true},
		{source: "::ffff:127.0.0.1", wantExempt: true},
	}
	for _, tc := range cases {
		key, exempt := admissionSourceKey(tc.source)
		if key != tc.wantKey || exempt != tc.wantExempt {
			t.Errorf("admissionSourceKey(%q) = (%q, %v), want (%q, %v)", tc.source, key, exempt, tc.wantKey, tc.wantExempt)
		}
	}
}

func TestAdmissionPerSourceWindowIsBoundedAndInMemory(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	adm := sourceBudgetManager(1, admissionSourceTrackMax+10, &now)
	for i := 0; i < admissionSourceTrackMax; i++ {
		if ok, reason := admitFromSource(adm, fmt.Sprintf("id-%d", i), fmt.Sprintf("198.18.%d.%d", i/256, i%256)); !ok {
			t.Fatalf("admission %d refused: %s", i, reason)
		}
	}
	if ok, _ := admitFromSource(adm, "over-cap", "198.19.0.1"); ok {
		t.Fatal("untracked source admitted at the tracking cap")
	}
	adm.mu.Lock()
	tracked := len(adm.sourceAdmissions)
	adm.mu.Unlock()
	if tracked != admissionSourceTrackMax {
		t.Fatalf("tracked sources = %d, want %d", tracked, admissionSourceTrackMax)
	}
	// A known ID re-admitted from its source writes the admission state; the
	// written state has no per-source data.
	store := &captureAdmissionStore{}
	adm.SetPersistence(store, nil)
	if ok, reason := admitFromSource(adm, "id-0", "198.18.0.0"); !ok {
		t.Fatalf("known ID refused: %s", reason)
	}
	raw, err := json.Marshal(store.saved)
	if err != nil || store.saves == 0 {
		t.Fatalf("admission state not saved: saves=%d err=%v", store.saves, err)
	}
	if strings.Contains(string(raw), "198.18.") {
		t.Fatal("persisted admission state carries per-source windows")
	}

	// Once the window has passed the entries are dropped and a new source is
	// tracked again.
	now = now.Add(61 * time.Minute)
	if ok, reason := admitFromSource(adm, "after-window", "198.19.0.2"); !ok {
		t.Fatalf("admission after window refused: %s", reason)
	}
	adm.mu.Lock()
	tracked = len(adm.sourceAdmissions)
	adm.mu.Unlock()
	if tracked != 1 {
		t.Fatalf("tracked sources after window = %d, want 1", tracked)
	}
}
