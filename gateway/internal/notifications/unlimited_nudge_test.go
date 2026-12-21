package notifications

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type fakeNudgeStore struct {
	claimed map[string]bool
	results []string
}

func newFakeNudgeStore() *fakeNudgeStore {
	return &fakeNudgeStore{claimed: map[string]bool{}}
}

func (f *fakeNudgeStore) ClaimEmailNotification(_ context.Context, accountID, template, dayUTC string, _ time.Time) (bool, error) {
	key := accountID + "|" + template + "|" + dayUTC
	if f.claimed[key] {
		return false, nil
	}
	f.claimed[key] = true
	return true, nil
}

func (f *fakeNudgeStore) FinishEmailNotification(_ context.Context, accountID, template, dayUTC, status, msgID string, _ time.Time) error {
	f.results = append(f.results, fmt.Sprintf("%s|%s|%s|%s|%s", accountID, template, dayUTC, status, msgID))
	return nil
}

type fakeNudgeSender struct {
	sent []Message
	err  error
}

func (f *fakeNudgeSender) Send(_ context.Context, msg Message) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.sent = append(f.sent, msg)
	return fmt.Sprintf("msg_%d", len(f.sent)), nil
}

func testNudgeConfig(dryRun bool) config.NotificationsConfig {
	cfg := config.DefaultNotificationsConfig()
	cfg.Enabled = true
	cfg.DryRun = dryRun
	cfg.APIKey = "re_test"
	cfg.UnsubscribeHMACSecret = strings.Repeat("s", 32)
	cfg.RateLimitPerSec = 10
	return cfg
}

func TestRenderUnlimitedTrialNudge(t *testing.T) {
	unsub := "https://api.malibu.tech/v1/notifications/unsubscribe?token=a&b=1"
	subj, htmlBody, textBody := RenderUnlimitedTrialNudge(unsub)
	if subj != UnlimitedTrialNudgeSubject {
		t.Fatalf("subject = %q", subj)
	}
	for name, body := range map[string]string{"html": htmlBody, "text": textBody} {
		if strings.Contains(body, "{{UnsubscribeURL}}") {
			t.Fatalf("%s left placeholder unreplaced", name)
		}
		if !strings.Contains(body, "https://malibu.tech/unlimited/#setup") {
			t.Fatalf("%s missing setup link", name)
		}
		if !strings.Contains(body, "deepseek-v4.1-flash-1214") {
			t.Fatalf("%s missing model id", name)
		}
		if !strings.Contains(body, "DeepSeek V4.1 Flash 1214") {
			t.Fatalf("%s missing human model name", name)
		}
		if !strings.Contains(body, "https://malibu.tech/console/keys") {
			t.Fatalf("%s missing console keys link", name)
		}
	}
	if !strings.Contains(htmlBody, "token=a&amp;b=1") {
		t.Fatalf("html unsubscribe url was not escaped")
	}
	if !strings.Contains(htmlBody, "https://malibu.tech/logo-mark-white.png") {
		t.Fatalf("html missing official logo mark")
	}
}

func TestUnlimitedNudgeRunnerSendAndMidnightRollover(t *testing.T) {
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	created := time.Date(2026, 12, 21, 23, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	store := newFakeNudgeStore()
	sender := &fakeNudgeSender{}
	signer, err := NewTokenSigner(strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	trials := []ZeroUsageTrial{
		{AccountID: "acct_1", StripeSubscriptionID: "sub_1", CreatedAtUTC: created, TrialEndMs: now.Add(22 * time.Hour).UnixMilli()},
	}
	runner, err := NewUnlimitedNudgeRunner(
		testNudgeConfig(false),
		store,
		sender,
		signer,
		func(context.Context, int, int, int) ([]ZeroUsageTrial, error) { return trials, nil },
		func(_ context.Context, acct string) (TrialRecipient, error) {
			return TrialRecipient{Email: acct + "@example.com", Eligible: true}, nil
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	runner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })

	// First pass sends and logs under the trial creation UTC day (2026-12-21).
	res1, err := runner.RunOnce(context.Background())
	if err != nil || res1.Sent != 1 || res1.AlreadyClaimed != 0 {
		t.Fatalf("pass1 res=%+v err=%v", res1, err)
	}
	if len(sender.sent) != 1 || sender.sent[0].IdempotencyKey != "unlimited-trial-nudge:acct_1:sub_1" {
		t.Fatalf("sent = %+v", sender.sent)
	}
	if len(store.results) != 1 || !strings.Contains(store.results[0], "|"+storage.EmailTemplateUnlimitedTrialNudge+"|2026-12-21|sent|msg_1") {
		t.Fatalf("results = %+v", store.results)
	}

	// Second pass after advancing clock keeps the same dayUTC (2026-12-21) -> no duplicate.
	now = now.Add(1 * time.Hour)
	res2, err := runner.RunOnce(context.Background())
	if err != nil || res2.Sent != 0 || res2.AlreadyClaimed != 1 {
		t.Fatalf("pass2 res=%+v err=%v", res2, err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("expected 1 total send, got %d", len(sender.sent))
	}
}

func TestUnlimitedNudgeRunnerFiltersDryRunPausedAndStop(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	created := now.Add(-3 * time.Hour).Format(time.RFC3339Nano)
	signer, err := NewTokenSigner(strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	trials := []ZeroUsageTrial{
		{AccountID: "acct_unsub", StripeSubscriptionID: "sub_u", CreatedAtUTC: created},
		{AccountID: "acct_noreply", StripeSubscriptionID: "sub_n", CreatedAtUTC: created},
		{AccountID: "acct_ok", StripeSubscriptionID: "sub_o", CreatedAtUTC: created},
	}
	lookup := func(_ context.Context, acct string) (TrialRecipient, error) {
		switch acct {
		case "acct_unsub":
			return TrialRecipient{Email: "u@example.com", Eligible: false}, nil
		case "acct_noreply":
			return TrialRecipient{Email: "123+user@users.noreply.github.com", Eligible: true}, nil
		default:
			return TrialRecipient{Email: "ok@example.com", Eligible: true}, nil
		}
	}

	// Dry run claims nothing and sends nothing.
	dryStore := newFakeNudgeStore()
	drySender := &fakeNudgeSender{}
	dryRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(true), dryStore, drySender, signer,
		func(context.Context, int, int, int) ([]ZeroUsageTrial, error) { return trials, nil }, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	dryRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	res, err := dryRunner.RunOnce(context.Background())
	if err != nil || res.DryRun != 1 || res.SkippedIneligible != 2 || len(drySender.sent) != 0 || len(dryStore.claimed) != 0 {
		t.Fatalf("dry run res=%+v err=%v sent=%d claimed=%d", res, err, len(drySender.sent), len(dryStore.claimed))
	}

	// Paused skips fetch entirely.
	fetched := false
	pausedRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), newFakeNudgeStore(), &fakeNudgeSender{}, signer,
		func(context.Context, int, int, int) ([]ZeroUsageTrial, error) {
			fetched = true
			return trials, nil
		}, lookup, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pausedRunner.RunOnce(context.Background()); err != nil || fetched {
		t.Fatalf("paused err=%v fetched=%v", err, fetched)
	}

	// ErrProviderStop halts the pass immediately.
	stopStore := newFakeNudgeStore()
	stopSender := &fakeNudgeSender{err: fmt.Errorf("403: %w", ErrProviderStop)}
	twoTrials := []ZeroUsageTrial{
		{AccountID: "acct_1", StripeSubscriptionID: "sub_1", CreatedAtUTC: created},
		{AccountID: "acct_2", StripeSubscriptionID: "sub_2", CreatedAtUTC: created},
	}
	stopRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), stopStore, stopSender, signer,
		func(context.Context, int, int, int) ([]ZeroUsageTrial, error) { return twoTrials, nil },
		func(context.Context, string) (TrialRecipient, error) {
			return TrialRecipient{Email: "ok@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	resStop, err := stopRunner.RunOnce(context.Background())
	if !errors.Is(err, ErrProviderStop) || resStop.Failed != 1 || len(stopStore.claimed) != 1 {
		t.Fatalf("stop res=%+v err=%v claimed=%d", resStop, err, len(stopStore.claimed))
	}

	// Fetch error is returned cleanly.
	errRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), newFakeNudgeStore(), &fakeNudgeSender{}, signer,
		func(context.Context, int, int, int) ([]ZeroUsageTrial, error) { return nil, errors.New("boom") }, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := errRunner.RunOnce(context.Background()); err == nil {
		t.Fatal("expected fetch error")
	}
}
