package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// The planning loads the journal defaults are sized for (SPEC-006 change log
// v0.9.186, was 300,000 requests/day in v0.9.149): 300,000 routed requests an
// hour in the common case (dispatch effect and its seal), and 100,000 an hour
// if every request journals the worst case.
const (
	journalSizingRequestsPerHour          = 300_000
	journalSizingWorstCaseRequestsPerHour = 100_000
)

// worstCaseRoutedJournalBytesPerRequest writes the records one routed
// request can leave in the journal in the worst case (dispatch effect,
// measured close effect with seller attribution and video fields, and a seal
// for each), with identifiers at or above their real lengths, and returns
// the measured segment growth per request.
func worstCaseRoutedJournalBytesPerRequest(t *testing.T) int64 {
	t.Helper()
	const n = 2000
	j, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: false, MaxTotalBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	account := "acct_" + strings.Repeat("a", 59) // 64 chars
	model := strings.Repeat("m", 64)
	rate := int64(1_250_000)
	visual := true
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC).UnixMilli()
	for i := 0; i < n; i++ {
		// Gateway request ids are UUIDs; a fallback attempt appends ":fb:N".
		req := fmt.Sprintf("%08x-0000-4000-8000-%012x:fb:2", i, i)
		hold := fmt.Sprintf("rh_%032x", i)
		dispatch := journal.Record{
			Version: journal.RecordVersion, Kind: journal.KindEffect,
			AccountID: account, RequestID: req, Effect: journal.EffectRoutedDispatch,
			WrittenAtUnixMS: now, RoutedHoldID: hold, RoutedBoundCredits: 9_999_999_999,
			RoutedModel: model, RoutedFunding: "allowance", RoutedDay: "2026-12-18",
		}
		closeRec := journal.Record{
			Version: journal.RecordVersion, Kind: journal.KindEffect,
			AccountID: account, RequestID: req, Effect: journal.EffectRoutedClose,
			WrittenAtUnixMS: now, RoutedHoldID: hold,
			PromptTokens: 999_999_999, CompletionTokens: 999_999_999, RoutedCachedPromptTokens: 999_999_999,
			RoutedPromptCacheHitRatePerMtok: &rate, RoutedUseBound: true,
			RoutedSettleReason: "client_disconnect_mid_stream", RoutedModel: model,
			RoutedFunding: "allowance", RoutedDay: "2026-12-18",
			RoutedVideoDurationSeconds: 3600, RoutedVideoFrames: 999_999, RoutedVideoVisualTokens: 999_999_999,
			RoutedVideoVisualIncluded: &visual,
			RoutedSupplierOfferID:     strings.Repeat("o", 64),
			RoutedSellerAccountID:     strings.Repeat("s", 64),
			RoutedSellerPayoutAddress: "0x" + strings.Repeat("ab", 20),
			RoutedSellerEarnedCredits: 9_999_999_999,
		}
		if err := j.WriteEffect(dispatch); err != nil {
			t.Fatal(err)
		}
		if err := j.WriteEffect(closeRec); err != nil {
			t.Fatal(err)
		}
		if err := j.WriteSeal(dispatch.Key(), journal.SealSettled); err != nil {
			t.Fatal(err)
		}
		if err := j.WriteSeal(closeRec.Key(), journal.SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	return (j.MetricsSnapshot().Bytes + n - 1) / n
}

// commonCaseRoutedJournalBytesPerRequest measures the records a routed
// request that closes inline leaves: its dispatch effect and that effect's
// seal, with identifiers at or above their real lengths.
func commonCaseRoutedJournalBytesPerRequest(t *testing.T) int64 {
	t.Helper()
	const n = 2000
	j, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: false, MaxTotalBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	account := "acct_" + strings.Repeat("a", 59)
	model := strings.Repeat("m", 64)
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).UnixMilli()
	for i := 0; i < n; i++ {
		dispatch := journal.Record{
			Version: journal.RecordVersion, Kind: journal.KindEffect,
			AccountID: account, RequestID: fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i), Effect: journal.EffectRoutedDispatch,
			WrittenAtUnixMS: now, RoutedHoldID: fmt.Sprintf("rh_%032x", i), RoutedBoundCredits: 9_999_999_999,
			RoutedModel: model, RoutedFunding: "allowance", RoutedDay: "2026-12-24",
		}
		if err := j.WriteEffect(dispatch); err != nil {
			t.Fatal(err)
		}
		if err := j.WriteSeal(dispatch.Key(), journal.SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	return (j.MetricsSnapshot().Bytes + n - 1) / n
}

// The default journal cap cannot be reached at the planning loads within the
// retention window: retained bytes (the retention window and the prune
// margin, plus the two
// segments the age check and the active segment can keep) stay under half the
// cap. The cap itself stays at 512 MiB: the in-memory journal index holds
// every effect key of the retained journal.
func TestJournalDefaultsHoldPlanningLoadWithinRetention(t *testing.T) {
	worst := worstCaseRoutedJournalBytesPerRequest(t)
	common := commonCaseRoutedJournalBytesPerRequest(t)
	t.Logf("routed journal bytes per request: worst case %d, common case %d", worst, common)
	// With identifiers at or above their real lengths: 2,007 and 679 bytes
	// (SPEC-006 v0.9.186); the ceilings leave room for a few more record
	// fields before the sizing has to be redone.
	if worst > 2304 {
		t.Fatalf("worst-case routed attempt writes %d journal bytes; the sizing in SPEC-006 assumes at most 2304", worst)
	}
	if common > 720 {
		t.Fatalf("common-case routed request writes %d journal bytes; the sizing in SPEC-006 assumes at most 720", common)
	}
	s := Default().Settlement
	// Recovery prunes 5 minutes past the retention (settlementJournalPruneMargin).
	retention := time.Duration(s.JournalRetentionHours)*time.Hour + 5*time.Minute
	retained := func(perReq, perHour int64) int64 {
		return int64(float64(perReq*perHour)*retention.Hours()) + 2*s.JournalSegmentMaxBytes
	}
	for _, load := range []struct {
		name            string
		perReq, perHour int64
	}{
		{"common case at 300k/h", common, journalSizingRequestsPerHour},
		{"worst case at 100k/h", worst, journalSizingWorstCaseRequestsPerHour},
	} {
		r := retained(load.perReq, load.perHour)
		t.Logf("%s: %d MiB/h, retained %d MiB, cap %d MiB", load.name, (load.perReq*load.perHour)>>20, r>>20, s.JournalMaxTotalBytes>>20)
		if r*2 > s.JournalMaxTotalBytes {
			t.Fatalf("%s: retained %d bytes leaves less than 2x headroom under cap %d", load.name, r, s.JournalMaxTotalBytes)
		}
	}
	// Even if nothing could be pruned, the cap holds at least 2.4 hours of
	// common-case records at 300k/h before the journal refuses records.
	if hours := float64(s.JournalMaxTotalBytes) / float64(common*journalSizingRequestsPerHour); hours < 2.4 {
		t.Fatalf("cap fills in %.1f h of unprunable common-case records at 300k/h, want >= 2.4 h", hours)
	}
	if s.JournalMaxTotalBytes > 512<<20 {
		t.Fatalf("cap %d: the journal index of a full journal would not fit the gateway VM memory", s.JournalMaxTotalBytes)
	}
}
