package sqlite

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestSupportAccountDiagnostics(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	today := now.Format("2006-01-02")
	yesterday := now.Add(-24 * time.Hour).Format("2006-01-02")
	twoDaysAgo := now.Add(-48 * time.Hour).Format("2006-01-02")

	acctCreated := now.Add(-30 * 24 * time.Hour)
	for _, acct := range []storage.Account{
		{AccountID: "acct_busy", Status: "active", QuotaClass: "pro", ConcurrencyClass: "standard", CreatedAt: acctCreated},
		{AccountID: "acct_other", Status: "active", QuotaClass: "standard", ConcurrencyClass: "standard", CreatedAt: acctCreated},
		{AccountID: "acct_empty", Status: "active", QuotaClass: "standard", ConcurrencyClass: "standard", CreatedAt: acctCreated},
		{AccountID: "acct_keys", Status: "active", QuotaClass: "reseller", ConcurrencyClass: "standard", CreatedAt: acctCreated},
	} {
		if err := store.CreateAccount(ctx, acct); err != nil {
			t.Fatalf("CreateAccount(%s): %v", acct.AccountID, err)
		}
	}

	makeHash := func(seed string) []byte {
		sum := sha256.Sum256([]byte(seed))
		return sum[:]
	}
	if err := store.CreateAPIKey(ctx, storage.APIKey{
		KeyID: "key_busy_1", AccountID: "acct_busy", KeyHash: makeHash("busy1"),
		KeyHashPrefix: "deadbeef", Status: "active", CreatedAt: acctCreated.Add(time.Minute),
	}); err != nil {
		t.Fatalf("CreateAPIKey busy 1: %v", err)
	}
	if err := store.CreateAPIKey(ctx, storage.APIKey{
		KeyID: "key_busy_2", AccountID: "acct_busy", KeyHash: makeHash("busy2"),
		KeyHashPrefix: "cafebabe", Status: "revoked", CreatedAt: acctCreated.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateAPIKey busy 2: %v", err)
	}
	if err := store.CreateAPIKey(ctx, storage.APIKey{
		KeyID: "key_other_1", AccountID: "acct_other", KeyHash: makeHash("other1"),
		KeyHashPrefix: "feedface", Status: "active", CreatedAt: acctCreated.Add(3 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateAPIKey other 1: %v", err)
	}

	var wantToday, want24h int64
	// 6 usage events yesterday within the rolling 24h window.
	for i := 0; i < 6; i++ {
		toks := int64(100 + i*10)
		ts := now.Add(-time.Duration(18-i) * time.Hour)
		if ts.Format("2006-01-02") != yesterday {
			t.Fatalf("fixture timestamp %v not on yesterday %s", ts, yesterday)
		}
		if err := store.EnsureUsageEvent(ctx, storage.UsageEvent{
			RequestID: fmt.Sprintf("req_yday_%02d", i), AccountID: "acct_busy", WindowDate: yesterday,
			PromptTokens: toks / 2, CompletionTokens: toks - toks/2, TotalTokens: toks,
			TokenSource: "provider_reported", Outcome: "ok", CreatedAt: ts,
		}); err != nil {
			t.Fatalf("EnsureUsageEvent yday %d: %v", i, err)
		}
		want24h += toks
	}

	// 9 usage events today UTC within the rolling 24h window (15+ total > 10 limit).
	for i := 0; i < 9; i++ {
		toks := int64(200 + i*5)
		ts := now.Add(-time.Duration(9-i) * 15 * time.Minute)
		if ts.Format("2006-01-02") != today {
			t.Fatalf("fixture timestamp %v not on today %s", ts, today)
		}
		if err := store.EnsureUsageEvent(ctx, storage.UsageEvent{
			RequestID: fmt.Sprintf("req_today_%02d", i), AccountID: "acct_busy", WindowDate: today,
			PromptTokens: toks / 2, CompletionTokens: toks - toks/2, TotalTokens: toks,
			TokenSource: "provider_reported", Outcome: "ok", CreatedAt: ts,
		}); err != nil {
			t.Fatalf("EnsureUsageEvent today %d: %v", i, err)
		}
		wantToday += toks
		want24h += toks
	}

	// Exact lower bound (created_at == from, whole second) and fractional-second
	// timestamp in that same boundary second (from + 500ms) MUST both be included.
	from := now.Add(-24 * time.Hour)
	for _, spec := range []struct {
		id     string
		window string
		ts     time.Time
		toks   int64
		in24h  bool
		inDay  bool
	}{
		{"req_bound_from_eq", yesterday, from, 11, true, false},
		{"req_bound_from_half", yesterday, from.Add(500 * time.Millisecond), 13, true, false},
		// Midnight-crossing settlement: reserved on twoDaysAgo, settled within [from, now).
		{"req_midnight_cross", twoDaysAgo, from.Add(time.Minute), 17, true, false},
		// Exact upper bound (created_at == now): excluded from 24h/recent, counted in today's window_date.
		{"req_bound_now_eq", today, now, 19, false, true},
		// Fractional vs whole second ordering inside the newest second.
		{"req_frac_900", today, now.Add(-100 * time.Millisecond), 23, true, true},
		{"req_whole_000", today, now.Add(-time.Second), 29, true, true},
		// Stale events older than 24h (excluded from both totals and recent slice).
		{"req_old_yday", yesterday, now.Add(-25 * time.Hour), 9000, false, false},
		{"req_old_2d", twoDaysAgo, now.Add(-48 * time.Hour), 8000, false, false},
	} {
		if err := store.EnsureUsageEvent(ctx, storage.UsageEvent{
			RequestID: spec.id, AccountID: "acct_busy", WindowDate: spec.window,
			PromptTokens: spec.toks, CompletionTokens: 0, TotalTokens: spec.toks,
			TokenSource: "provider_reported", Outcome: "ok", CreatedAt: spec.ts,
		}); err != nil {
			t.Fatalf("EnsureUsageEvent %s: %v", spec.id, err)
		}
		if spec.in24h {
			want24h += spec.toks
		}
		if spec.inDay {
			wantToday += spec.toks
		}
	}

	// Event in another account to verify cross-account isolation.
	if err := store.EnsureUsageEvent(ctx, storage.UsageEvent{
		RequestID: "req_other_today", AccountID: "acct_other", WindowDate: today,
		PromptTokens: 50000, CompletionTokens: 0, TotalTokens: 50000,
		TokenSource: "provider_reported", Outcome: "ok", CreatedAt: now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("EnsureUsageEvent other: %v", err)
	}

	// 12 active non-expired quota reservations (> 10) for acct_busy.
	var wantReserved int64
	insertRes := func(acct, reqID, window, status string, hold int, reserved int64, expiresAt time.Time) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `
			INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, settlement_hold, expires_at, created_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			acct, reqID, window, reserved, status, hold, encodeTime(expiresAt), encodeTime(now.Add(-time.Minute))); err != nil {
			t.Fatalf("insert reservation %s/%s: %v", acct, reqID, err)
		}
	}
	for i := 0; i < 12; i++ {
		toks := int64(50 + i*10)
		insertRes("acct_busy", fmt.Sprintf("res_active_%02d", i), today, "active", 0, toks, now.Add(5*time.Minute))
		wantReserved += toks
	}
	// Fractional-second expiry at whole-second `now` + 500ms MUST be included.
	insertRes("acct_busy", "res_exp_half_future", today, "active", 0, 123, now.Add(500*time.Millisecond))
	wantReserved += 123
	// Active settlement hold past expires_at MUST be included (expiry sweep skips settlement_hold = 1).
	insertRes("acct_busy", "res_held_expired", today, "active", 1, 321, now.Add(-10*time.Minute))
	wantReserved += 321
	// Excluded reservations on acct_busy: expired-at-now, expired-past, settled, refunded.
	insertRes("acct_busy", "res_exp_eq", today, "active", 0, 7777, now)
	insertRes("acct_busy", "res_exp_past", today, "active", 0, 6666, now.Add(-time.Second))
	insertRes("acct_busy", "res_settled", today, "settled", 0, 5555, now.Add(5*time.Minute))
	insertRes("acct_busy", "res_refunded", today, "refunded", 0, 4444, now.Add(5*time.Minute))
	// Active reservation on acct_other (must not leak).
	insertRes("acct_other", "res_other_active", today, "active", 0, 99999, now.Add(5*time.Minute))

	snap, err := store.SupportAccountDiagnostics(ctx, "acct_busy", now, 10)
	if err != nil {
		t.Fatalf("SupportAccountDiagnostics: %v", err)
	}
	if snap.Account.Status != "active" || snap.Account.QuotaClass != "pro" || !snap.Account.CreatedAt.Equal(acctCreated) {
		t.Fatalf("unexpected account metadata: %+v", snap.Account)
	}
	if snap.TokensToday == snap.Tokens24h {
		t.Fatalf("expected TokensToday != Tokens24h, both=%d", snap.TokensToday)
	}
	if snap.TokensToday != wantToday {
		t.Fatalf("TokensToday=%d, want %d", snap.TokensToday, wantToday)
	}
	if snap.Tokens24h != want24h {
		t.Fatalf("Tokens24h=%d, want %d", snap.Tokens24h, want24h)
	}
	if snap.ActiveReservedTokens != wantReserved {
		t.Fatalf("ActiveReservedTokens=%d, want %d", snap.ActiveReservedTokens, wantReserved)
	}
	if snap.ActiveKeyCount != 1 {
		t.Fatalf("ActiveKeyCount=%d, want 1", snap.ActiveKeyCount)
	}
	if len(snap.APIKeys) != 2 {
		t.Fatalf("len(APIKeys)=%d, want 2: %+v", len(snap.APIKeys), snap.APIKeys)
	}
	for _, k := range snap.APIKeys {
		if k.KeyID == "key_other_1" {
			t.Fatalf("cross-account API key leaked: %+v", snap.APIKeys)
		}
	}
	if len(snap.RecentRequests) != 10 {
		t.Fatalf("len(RecentRequests)=%d, want 10", len(snap.RecentRequests))
	}
	// Fractional-second timestamp (now-100ms) sorts ahead of whole-second (now-1s),
	// and exact-now row (req_bound_now_eq) is excluded.
	if snap.RecentRequests[0].RequestID != "req_frac_900" || snap.RecentRequests[1].RequestID != "req_whole_000" {
		t.Fatalf("unexpected fractional/whole ordering: [0]=%s [1]=%s", snap.RecentRequests[0].RequestID, snap.RecentRequests[1].RequestID)
	}
	for _, ev := range snap.RecentRequests {
		if ev.AccountID != "acct_busy" {
			t.Fatalf("cross-account usage event leaked: %+v", ev)
		}
		if ev.RequestID == "req_bound_now_eq" {
			t.Fatalf("event at exact now leaked into recent requests: %+v", ev)
		}
	}

	// Verify recentLimit defaulting, explicit value, and max cap (50).
	defSnap, err := store.SupportAccountDiagnostics(ctx, "acct_busy", now, 0)
	if err != nil {
		t.Fatalf("SupportAccountDiagnostics default limit: %v", err)
	}
	if len(defSnap.RecentRequests) != 10 {
		t.Fatalf("default limit len(RecentRequests)=%d, want 10", len(defSnap.RecentRequests))
	}
	smallSnap, err := store.SupportAccountDiagnostics(ctx, "acct_busy", now, 3)
	if err != nil {
		t.Fatalf("SupportAccountDiagnostics limit=3: %v", err)
	}
	if len(smallSnap.RecentRequests) != 3 {
		t.Fatalf("limit=3 len(RecentRequests)=%d, want 3", len(smallSnap.RecentRequests))
	}
	// Check max cap (>50) with 55 events on acct_keys.
	for i := 0; i < 55; i++ {
		if err := store.EnsureUsageEvent(ctx, storage.UsageEvent{
			RequestID: fmt.Sprintf("req_cap_%02d", i), AccountID: "acct_keys", WindowDate: today,
			PromptTokens: 1, CompletionTokens: 0, TotalTokens: 1,
			TokenSource: "provider_reported", Outcome: "ok", CreatedAt: now.Add(-time.Duration(i+1) * time.Second),
		}); err != nil {
			t.Fatalf("EnsureUsageEvent cap %d: %v", i, err)
		}
	}
	// Seed 55 API keys (52 active, 3 revoked) to verify bounded APIKeys slice + exact ActiveKeyCount.
	for i := 0; i < 55; i++ {
		status := "active"
		if i < 3 {
			status = "revoked"
		}
		if err := store.CreateAPIKey(ctx, storage.APIKey{
			KeyID: fmt.Sprintf("key_cap_%02d", i), AccountID: "acct_keys", KeyHash: makeHash(fmt.Sprintf("cap%d", i)),
			KeyHashPrefix: fmt.Sprintf("%08x", i), Status: status, CreatedAt: acctCreated.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("CreateAPIKey cap %d: %v", i, err)
		}
	}
	capSnap, err := store.SupportAccountDiagnostics(ctx, "acct_keys", now, 999)
	if err != nil {
		t.Fatalf("SupportAccountDiagnostics cap: %v", err)
	}
	if len(capSnap.RecentRequests) != 50 {
		t.Fatalf("cap len(RecentRequests)=%d, want 50", len(capSnap.RecentRequests))
	}
	if capSnap.ActiveKeyCount != 52 {
		t.Fatalf("cap ActiveKeyCount=%d, want 52", capSnap.ActiveKeyCount)
	}
	if len(capSnap.APIKeys) != 50 {
		t.Fatalf("cap len(APIKeys)=%d, want 50", len(capSnap.APIKeys))
	}

	// Empty account returns zero aggregates and non-nil empty slices.
	emptySnap, err := store.SupportAccountDiagnostics(ctx, "acct_empty", now, 10)
	if err != nil {
		t.Fatalf("SupportAccountDiagnostics empty: %v", err)
	}
	if emptySnap.TokensToday != 0 || emptySnap.Tokens24h != 0 || emptySnap.ActiveReservedTokens != 0 || emptySnap.ActiveKeyCount != 0 {
		t.Fatalf("expected zero counts for empty account, got %+v", emptySnap)
	}
	if emptySnap.APIKeys == nil || len(emptySnap.APIKeys) != 0 || emptySnap.RecentRequests == nil || len(emptySnap.RecentRequests) != 0 {
		t.Fatalf("expected non-nil empty slices for empty account, got %+v", emptySnap)
	}

	// Missing and empty account return ErrNotFound.
	for _, missing := range []string{"", "acct_does_not_exist"} {
		if _, err := store.SupportAccountDiagnostics(ctx, missing, now, 10); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("account %q err=%v, want storage.ErrNotFound", missing, err)
		}
	}
}
