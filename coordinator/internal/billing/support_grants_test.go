package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestGrantSupportCreditsCapsAndReplay(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedGoogleSignInForTest(t, store, "acct_sup_c", "2001")

	// Per-grant cap rejects $26.
	if _, err := store.GrantSupportCredits(ctx, GrantCreditsInput{
		AccountID: "acct_sup_c", AmountUSD: SupportMaxCreditGrantUSD + 1, Note: "over cap", IdempotencyKey: "over-1",
	}, grantTestNow); !errors.Is(err, ErrCreditGrantInvalid) {
		t.Fatalf("over single-grant cap = %v, want ErrCreditGrantInvalid", err)
	}

	// Direct operator grant does not consume the support daily budget.
	if _, err := store.GrantCredits(ctx, GrantCreditsInput{
		AccountID: "acct_sup_c", AmountUSD: 100, Note: "operator grant", IdempotencyKey: "op-1",
	}, grantTestNow); err != nil {
		t.Fatalf("operator grant: %v", err)
	}

	// Four $25 support grants consume the $100 rolling 24h cap.
	for i := 1; i <= 4; i++ {
		res, err := store.GrantSupportCredits(ctx, GrantCreditsInput{
			AccountID: "acct_sup_c", AmountUSD: 25, Note: "apology", IdempotencyKey: fmt.Sprintf("sup-%d", i),
		}, grantTestNow.Add(time.Duration(i)*time.Minute))
		if err != nil || res.Replayed {
			t.Fatalf("grant %d = %+v %v", i, res, err)
		}
	}

	// 5th grant is rejected with ErrSupportGrantDailyLimitExceeded.
	if _, err := store.GrantSupportCredits(ctx, GrantCreditsInput{
		AccountID: "acct_sup_c", AmountUSD: 1, Note: "over daily", IdempotencyKey: "sup-5",
	}, grantTestNow.Add(5*time.Minute)); !errors.Is(err, ErrSupportGrantDailyLimitExceeded) {
		t.Fatalf("5th grant = %v, want ErrSupportGrantDailyLimitExceeded", err)
	}

	// Replay of an already-committed key still succeeds at the cap.
	replay, err := store.GrantSupportCredits(ctx, GrantCreditsInput{
		AccountID: "acct_sup_c", AmountUSD: 25, Note: "apology", IdempotencyKey: "sup-1",
	}, grantTestNow.Add(6*time.Minute))
	if err != nil || !replay.Replayed {
		t.Fatalf("replay at cap = %+v %v", replay, err)
	}

	// Once the oldest grant ages past 24h, $25 of budget frees up.
	later := grantTestNow.Add(24*time.Hour + time.Minute + time.Second)
	res5, err := store.GrantSupportCredits(ctx, GrantCreditsInput{
		AccountID: "acct_sup_c", AmountUSD: 25, Note: "after window", IdempotencyKey: "sup-5",
	}, later)
	if err != nil || res5.Replayed {
		t.Fatalf("post-window grant = %+v %v", res5, err)
	}
}

func TestGrantSupportUnlimitedCapsAndReplay(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	store.SetUnlimitedPlanConfig(config.UnlimitedPlanConfig{
		MaxActiveSubscribers: 50,
		RevocationEnabled:    true,
	})

	// Seed 7 accounts (1 for direct operator grant + 6 for support grants).
	for i := 0; i < 7; i++ {
		seedGoogleSignInForTest(t, store, fmt.Sprintf("acct_sup_u_%d", i), fmt.Sprintf("300%d", i))
	}

	// Direct operator grant with "sup:" prefix neither collides with nor consumes the support daily cap.
	if _, err := store.GrantUnlimited(ctx, GrantUnlimitedInput{
		AccountID: "acct_sup_u_0", Note: "op comp", IdempotencyKey: "sup:op-u-1",
	}, grantTestNow); err != nil {
		t.Fatalf("operator unlimited grant: %v", err)
	}
	if _, err := store.GrantSupportUnlimited(ctx, GrantUnlimitedInput{
		AccountID: "acct_sup_u_0", Note: "different note", IdempotencyKey: "op-u-1",
	}, grantTestNow); !errors.Is(err, ErrUnlimitedGrantPlanLive) {
		t.Fatalf("support key matching operator sup: suffix should hit live-plan check, not key conflict: %v", err)
	}

	for i := 1; i <= SupportDailyUnlimitedGrantLimit; i++ {
		res, err := store.GrantSupportUnlimited(ctx, GrantUnlimitedInput{
			AccountID: fmt.Sprintf("acct_sup_u_%d", i), Note: "vip comp", IdempotencyKey: fmt.Sprintf("sup-u-%d", i),
		}, grantTestNow.Add(time.Duration(i)*time.Minute))
		if err != nil || res.Replayed {
			t.Fatalf("support unlimited grant %d = %+v %v", i, res, err)
		}
	}

	// 6th grant within 24h fails with ErrSupportGrantDailyLimitExceeded.
	if _, err := store.GrantSupportUnlimited(ctx, GrantUnlimitedInput{
		AccountID: "acct_sup_u_6", Note: "over cap", IdempotencyKey: "sup-u-6",
	}, grantTestNow.Add(10*time.Minute)); !errors.Is(err, ErrSupportGrantDailyLimitExceeded) {
		t.Fatalf("6th grant = %v, want ErrSupportGrantDailyLimitExceeded", err)
	}

	// Replay still succeeds at cap.
	replay, err := store.GrantSupportUnlimited(ctx, GrantUnlimitedInput{
		AccountID: "acct_sup_u_1", Note: "vip comp", IdempotencyKey: "sup-u-1",
	}, grantTestNow.Add(11*time.Minute))
	if err != nil || !replay.Replayed {
		t.Fatalf("replay = %+v %v", replay, err)
	}

	// After 24h+, oldest slot opens up.
	res6, err := store.GrantSupportUnlimited(ctx, GrantUnlimitedInput{
		AccountID: "acct_sup_u_6", Note: "after window", IdempotencyKey: "sup-u-6",
	}, grantTestNow.Add(24*time.Hour+time.Minute+time.Second))
	if err != nil || res6.Replayed {
		t.Fatalf("post-window grant = %+v %v", res6, err)
	}
}
