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

	// 9 usage events today UTC within the rolling 24h window (15 total > 10 limit).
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

	// 2 stale events older than 24h (excluded from both totals and recent slice).
	for i, spec := range []struct {
		id     string
		window string
		ts     time.Time
		toks   int64
	}{
		{"req_old_yday", yesterday, now.Add(-25 * time.Hour), 9000},
		{"req_old_2d", twoDaysAgo, now.Add(-48 * time.Hour), 8000},
	} {
		if err := store.EnsureUsageEvent(ctx, storage.UsageEvent{
			RequestID: spec.id, AccountID: "acct_busy", WindowDate: spec.window,
			PromptTokens: spec.toks, CompletionTokens: 0, TotalTokens: spec.toks,
			TokenSource: "provider_reported", Outcome: "ok", CreatedAt: spec.ts,
		}); err != nil {
			t.Fatalf("EnsureUsageEvent old %d: %v", i, err)
		}
	}

	// Event exactly at `now` is excluded by created_at < now from 24h/recent,
	// while still on today's window_date. Use an event in another account to check isolation.
	if err := store.EnsureUsageEvent(ctx, storage.UsageEvent{
		RequestID: "req_other_today", AccountID: "acct_other", WindowDate: today,
		PromptTokens: 50000, CompletionTokens: 0, TotalTokens: 50000,
		TokenSource: "provider_reported", Outcome: "ok", CreatedAt: now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("EnsureUsageEvent other: %v", err)
	}

	// 12 active non-expired quota reservations (> 10) for acct_busy.
	var wantReserved int64
	insertRes := func(acct, reqID, window, status string, reserved int64, expiresAt time.Time) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `
			INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, expires_at, created_at)
			VALUES(?, ?, ?, ?, ?, ?, ?)`,
			acct, reqID, window, reserved, status, encodeTime(expiresAt), encodeTime(now.Add(-time.Minute))); err != nil {
			t.Fatalf("insert reservation %s/%s: %v", acct, reqID, err)
		}
	}
	for i := 0; i < 12; i++ {
		toks := int64(50 + i*10)
		insertRes("acct_busy", fmt.Sprintf("res_active_%02d", i), today, "active", toks, now.Add(5*time.Minute))
		wantReserved += toks
	}
	// Excluded reservations on acct_busy: expired-at-now, expired-past, settled, refunded.
	insertRes("acct_busy", "res_exp_eq", today, "active", 7777, now)
	insertRes("acct_busy", "res_exp_past", today, "active", 6666, now.Add(-time.Second))
	insertRes("acct_busy", "res_settled", today, "settled", 5555, now.Add(5*time.Minute))
	insertRes("acct_busy", "res_refunded", today, "refunded", 4444, now.Add(5*time.Minute))
	// Active reservation on acct_other (must not leak).
	insertRes("acct_other", "res_other_active", today, "active", 99999, now.Add(5*time.Minute))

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
	if snap.RecentRequests[0].RequestID != "req_today_08" || snap.RecentRequests[9].RequestID != "req_yday_05" {
		t.Fatalf("unexpected recent ordering: first=%s last=%s", snap.RecentRequests[0].RequestID, snap.RecentRequests[9].RequestID)
	}
	for _, ev := range snap.RecentRequests {
		if ev.AccountID != "acct_busy" {
			t.Fatalf("cross-account usage event leaked: %+v", ev)
		}
	}

	// Default limit when <= 0 returns 10.
	defSnap, err := store.SupportAccountDiagnostics(ctx, "acct_busy", now, 0)
	if err != nil {
		t.Fatalf("SupportAccountDiagnostics default limit: %v", err)
	}
	if len(defSnap.RecentRequests) != 10 {
		t.Fatalf("default limit len(RecentRequests)=%d, want 10", len(defSnap.RecentRequests))
	}

	// Missing and empty account return ErrNotFound.
	for _, missing := range []string{"", "acct_does_not_exist"} {
		if _, err := store.SupportAccountDiagnostics(ctx, missing, now, 10); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("account %q err=%v, want storage.ErrNotFound", missing, err)
		}
	}
}
