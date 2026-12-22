package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// journalSizingRequestsPerDay is the planning load the journal defaults are
// sized for (SPEC-006 change log v0.9.149).
const journalSizingRequestsPerDay = 300_000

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

// The default journal cap cannot be reached at the planning load within the
// retention window: retained bytes (the retention window plus the two
// segments the age check and the active segment can keep) stay under half the
// cap. The cap itself stays small, because a recovery scan reads the whole
// journal into memory (about 2.5x its size).
func TestJournalDefaultsHoldPlanningLoadWithinRetention(t *testing.T) {
	perReq := worstCaseRoutedJournalBytesPerRequest(t)
	t.Logf("worst-case routed journal bytes per request: %d", perReq)
	// SPEC-006 v0.9.149 quotes 2,007 bytes; the ceiling leaves room for a
	// few more record fields before the sizing has to be redone.
	if perReq > 2304 {
		t.Fatalf("worst-case routed attempt writes %d journal bytes; the sizing in SPEC-006 v0.9.149 assumes at most 2304", perReq)
	}
	s := Default().Settlement
	retention := time.Duration(s.JournalRetentionHours) * time.Hour
	perDay := perReq * journalSizingRequestsPerDay
	retained := int64(float64(perDay)*retention.Hours()/24) + 2*s.JournalSegmentMaxBytes
	t.Logf("per day %d MiB, retained %d MiB, cap %d MiB", perDay>>20, retained>>20, s.JournalMaxTotalBytes>>20)
	if retained*2 > s.JournalMaxTotalBytes {
		t.Fatalf("retained %d bytes leaves less than 2x headroom under cap %d", retained, s.JournalMaxTotalBytes)
	}
	// Even if nothing could be pruned, the cap holds at least 18 hours of
	// worst-case records.
	if hours := float64(s.JournalMaxTotalBytes) / float64(perDay) * 24; hours < 18 {
		t.Fatalf("cap fills in %.1f h of unprunable worst-case records, want >= 18 h", hours)
	}
	if s.JournalMaxTotalBytes > 512<<20 {
		t.Fatalf("cap %d: a full-journal recovery scan would not fit the gateway VM memory", s.JournalMaxTotalBytes)
	}
}
