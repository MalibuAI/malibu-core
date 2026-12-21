package notifications

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type fakeNudgeRow struct {
	template     string
	dayUTC       string
	createdAtDay string
	status       string
	msgID        string
}

type fakeNudgeStore struct {
	claimed    map[string]bool
	rows       map[string]fakeNudgeRow
	results    []string
	finishErr  error
	finishCtxC bool
}

func newFakeNudgeStore() *fakeNudgeStore {
	return &fakeNudgeStore{
		claimed: map[string]bool{},
		rows:    map[string]fakeNudgeRow{},
	}
}

func (f *fakeNudgeStore) ClaimEmailNotification(_ context.Context, accountID, template, dayUTC string, now time.Time) (bool, error) {
	key := accountID + "|" + template + "|" + dayUTC
	if f.claimed[key] {
		return false, nil
	}
	f.claimed[key] = true
	f.rows[key] = fakeNudgeRow{
		template:     template,
		dayUTC:       dayUTC,
		createdAtDay: now.UTC().Format("2006-01-02"),
		status:       storage.EmailStatusFailed,
	}
	return true, nil
}

func (f *fakeNudgeStore) FinishEmailNotification(ctx context.Context, accountID, template, dayUTC, status, msgID string, _ time.Time) error {
	if ctx.Err() != nil {
		f.finishCtxC = true
		return ctx.Err()
	}
	key := accountID + "|" + template + "|" + dayUTC
	if row, ok := f.rows[key]; ok {
		row.status = status
		row.msgID = msgID
		f.rows[key] = row
	}
	f.results = append(f.results, fmt.Sprintf("%s|%s|%s|%s|%s", accountID, template, dayUTC, status, msgID))
	return f.finishErr
}

func (f *fakeNudgeStore) ReleaseEmailNotificationClaim(_ context.Context, accountID, template, dayUTC string) error {
	key := accountID + "|" + template + "|" + dayUTC
	if row, ok := f.rows[key]; ok && row.status == storage.EmailStatusFailed && row.msgID == "" {
		delete(f.rows, key)
		delete(f.claimed, key)
	}
	return nil
}

func (f *fakeNudgeStore) CountEmailNotificationAttemptsCreatedOnDay(_ context.Context, template, sendDayUTC string) (int, error) {
	n := 0
	for _, row := range f.rows {
		if row.template == template && row.createdAtDay == sendDayUTC && (row.status == storage.EmailStatusSent || row.status == storage.EmailStatusFailed) {
			n++
		}
	}
	return n, nil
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

func TestUnlimitedTrialNudgeTemplateMatchesModelRegistry(t *testing.T) {
	path := filepath.Join("..", "..", "..", "catalog", "models", "deepseek", "deepseek-v4.1-flash-1214.toml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read model registry entry %s: %v", path, err)
	}
	tomlText := string(raw)
	for _, want := range []string{
		`id = "deepseek/deepseek-v4.1-flash-1214"`,
		`public_id = "deepseek-v4.1-flash-1214"`,
		`display_name = "DeepSeek V4.1 Flash 1214"`,
		`status = "active"`,
	} {
		if !strings.Contains(tomlText, want) {
			t.Fatalf("registry entry missing %s", want)
		}
	}
	_, htmlBody, textBody := RenderUnlimitedTrialNudge("https://api.malibu.tech/v1/notifications/unsubscribe?token=t")
	for _, body := range []string{htmlBody, textBody} {
		if !strings.Contains(body, "deepseek-v4.1-flash-1214") || !strings.Contains(body, "DeepSeek V4.1 Flash 1214") {
			t.Fatalf("template drifted from catalog/models/deepseek/deepseek-v4.1-flash-1214.toml")
		}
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
		{ID: 1, AccountID: "acct_1", StripeSubscriptionID: "sub_1", CreatedAtUTC: created, TrialEndMs: now.Add(22 * time.Hour).UnixMilli()},
	}
	runner, err := NewUnlimitedNudgeRunner(
		testNudgeConfig(false),
		store,
		sender,
		signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return trials, nil },
		func(_ context.Context, acct string) (TrialRecipient, error) {
			return TrialRecipient{Email: acct + "@example.com", Eligible: true}, nil
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	runner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })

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

	now = now.Add(1 * time.Hour)
	res2, err := runner.RunOnce(context.Background())
	if err != nil || res2.Sent != 0 || res2.AlreadyClaimed != 1 {
		t.Fatalf("pass2 res=%+v err=%v", res2, err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("expected 1 total send, got %d", len(sender.sent))
	}
}

func TestUnlimitedNudgeRunnerPaginationNoStarvation(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	created := now.Add(-3 * time.Hour).Format(time.RFC3339Nano)
	signer, err := NewTokenSigner(strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	// 101 zero-usage trials: the first 100 are already claimed, #101 is new.
	all := make([]ZeroUsageTrial, 101)
	store := newFakeNudgeStore()
	for i := 0; i < 101; i++ {
		id := int64(i + 1)
		acct := fmt.Sprintf("acct_%d", id)
		all[i] = ZeroUsageTrial{ID: id, AccountID: acct, StripeSubscriptionID: fmt.Sprintf("sub_%d", id), CreatedAtUTC: created}
		if i < 100 {
			store.claimed[acct+"|"+storage.EmailTemplateUnlimitedTrialNudge+"|2026-12-21"] = true
		}
	}
	var seenAfter []int64
	fetcher := func(_ context.Context, _, _ int, afterID int64, limit int) ([]ZeroUsageTrial, error) {
		seenAfter = append(seenAfter, afterID)
		var page []ZeroUsageTrial
		for _, tr := range all {
			if tr.ID > afterID {
				page = append(page, tr)
				if len(page) == limit {
					break
				}
			}
		}
		return page, nil
	}
	sender := &fakeNudgeSender{}
	runner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), store, sender, signer, fetcher,
		func(_ context.Context, acct string) (TrialRecipient, error) {
			return TrialRecipient{Email: acct + "@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })

	res, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.Trials != 101 || res.AlreadyClaimed != 100 || res.Sent != 1 {
		t.Fatalf("res = %+v, want 101 trials, 100 already claimed, 1 sent", res)
	}
	if len(seenAfter) != 2 || seenAfter[0] != 0 || seenAfter[1] != 100 {
		t.Fatalf("seenAfter = %v, want [0 100]", seenAfter)
	}
	if len(sender.sent) != 1 || sender.sent[0].To != "acct_101@example.com" {
		t.Fatalf("sent = %+v, want acct_101", sender.sent)
	}
}

func TestUnlimitedNudgeRunnerFiltersDryRunPausedCapRecheckAndStop(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	created := now.Add(-3 * time.Hour).Format(time.RFC3339Nano)
	signer, err := NewTokenSigner(strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	trials := []ZeroUsageTrial{
		{ID: 1, AccountID: "acct_unsub", StripeSubscriptionID: "sub_u", CreatedAtUTC: created},
		{ID: 2, AccountID: "acct_noreply", StripeSubscriptionID: "sub_n", CreatedAtUTC: created},
		{ID: 3, AccountID: "acct_ok", StripeSubscriptionID: "sub_o", CreatedAtUTC: created},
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
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return trials, nil }, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	dryRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	res, err := dryRunner.RunOnce(context.Background())
	if err != nil || res.DryRun != 1 || res.SkippedIneligible != 2 || len(drySender.sent) != 0 || len(dryStore.claimed) != 0 {
		t.Fatalf("dry run res=%+v err=%v sent=%d claimed=%d", res, err, len(drySender.sent), len(dryStore.claimed))
	}

	// Cross-midnight MaxSendsPerRun: trials created on 2026-12-21, nudged on
	// 2026-12-22 with MaxSendsPerRun=1 must stop after 1 send across both passes.
	capCfg := testNudgeConfig(false)
	capCfg.MaxSendsPerRun = 1
	capStore := newFakeNudgeStore()
	capSender := &fakeNudgeSender{}
	prevCreated := time.Date(2026, 12, 21, 22, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	sendNow := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	twoTrials := []ZeroUsageTrial{
		{ID: 1, AccountID: "acct_1", StripeSubscriptionID: "sub_1", CreatedAtUTC: prevCreated},
		{ID: 2, AccountID: "acct_2", StripeSubscriptionID: "sub_2", CreatedAtUTC: prevCreated},
	}
	capRunner, err := NewUnlimitedNudgeRunner(capCfg, capStore, capSender, signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return twoTrials, nil },
		func(context.Context, string) (TrialRecipient, error) {
			return TrialRecipient{Email: "ok@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	capRunner.SetClock(func() time.Time { return sendNow }, func(context.Context, time.Duration) error { return nil })
	capRes, err := capRunner.RunOnce(context.Background())
	if err != nil || !capRes.CapReached || capRes.Sent != 1 || len(capSender.sent) != 1 {
		t.Fatalf("cap pass1 res=%+v err=%v sent=%d", capRes, err, len(capSender.sent))
	}
	capRes2, err := capRunner.RunOnce(context.Background())
	if err != nil || !capRes2.CapReached || capRes2.Sent != 0 || len(capSender.sent) != 1 {
		t.Fatalf("cap pass2 res=%+v err=%v sent=%d", capRes2, err, len(capSender.sent))
	}

	// Primary re-check error halts the batch, releases the pre-send claim, and
	// allows a later pass to claim and send cleanly once the DB recovers.
	errRecheckStore := newFakeNudgeStore()
	errRecheckSender := &fakeNudgeSender{}
	failPrimary := true
	errRecheckRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), errRecheckStore, errRecheckSender, signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return twoTrials, nil },
		func(context.Context, string) (TrialRecipient, error) {
			return TrialRecipient{Email: "ok@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	errRecheckRunner.SetPrimaryLookup(func(context.Context, string) (TrialRecipient, error) {
		if failPrimary {
			return TrialRecipient{}, errors.New("db busy")
		}
		return TrialRecipient{Email: "ok@example.com", Eligible: true}, nil
	})
	errRecheckRunner.SetClock(func() time.Time { return sendNow }, func(context.Context, time.Duration) error { return nil })
	ercRes, err := errRecheckRunner.RunOnce(context.Background())
	if err == nil || ercRes.NoLongerEligible != 0 || len(errRecheckStore.claimed) != 0 || len(errRecheckSender.sent) != 0 {
		t.Fatalf("recheck err res=%+v err=%v claimed=%d", ercRes, err, len(errRecheckStore.claimed))
	}
	// After transient error clears, both trials send normally.
	failPrimary = false
	ercRes2, err := errRecheckRunner.RunOnce(context.Background())
	if err != nil || ercRes2.Sent != 2 || len(errRecheckSender.sent) != 2 {
		t.Fatalf("recheck recovery res=%+v err=%v sent=%d", ercRes2, err, len(errRecheckSender.sent))
	}

	// Primary re-check skips if account became ineligible before send.
	recheckStore := newFakeNudgeStore()
	recheckSender := &fakeNudgeSender{}
	recheckRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), recheckStore, recheckSender, signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return twoTrials[:1], nil },
		func(context.Context, string) (TrialRecipient, error) {
			return TrialRecipient{Email: "ok@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	recheckRunner.SetPrimaryLookup(func(context.Context, string) (TrialRecipient, error) {
		return TrialRecipient{Eligible: false}, nil
	})
	recheckRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	rcRes, err := recheckRunner.RunOnce(context.Background())
	if err != nil || rcRes.NoLongerEligible != 1 || rcRes.Sent != 0 || len(recheckSender.sent) != 0 {
		t.Fatalf("recheck res=%+v err=%v", rcRes, err)
	}
	if len(recheckStore.results) != 1 || !strings.Contains(recheckStore.results[0], "|skipped|") {
		t.Fatalf("recheck results=%+v, want skipped", recheckStore.results)
	}

	// finish() uses WithoutCancel(ctx) even when caller ctx is canceled.
	finStore := newFakeNudgeStore()
	finRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), finStore, &fakeNudgeSender{}, signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return nil, nil }, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	finRunner.finish(canceledCtx, "acct_1", "2026-12-21", storage.EmailStatusSent, "msg_1")
	if finStore.finishCtxC || len(finStore.results) != 1 {
		t.Fatalf("finish did not detach cancel: canceled=%v results=%+v", finStore.finishCtxC, finStore.results)
	}

	// ErrProviderStop pauses tick() until next UTC day (does not burn acct_2).
	stopStore := newFakeNudgeStore()
	stopSender := &fakeNudgeSender{err: fmt.Errorf("403: %w", ErrProviderStop)}
	stopRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), stopStore, stopSender, signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return twoTrials, nil },
		func(context.Context, string) (TrialRecipient, error) {
			return TrialRecipient{Email: "ok@example.com", Eligible: true}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopRunner.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
	stopRunner.tick(context.Background())
	if len(stopStore.claimed) != 1 {
		t.Fatalf("first tick claimed %d, want 1", len(stopStore.claimed))
	}
	// Same UTC day: tick() must skip without claiming acct_2.
	now = now.Add(30 * time.Minute)
	stopRunner.tick(context.Background())
	if len(stopStore.claimed) != 1 {
		t.Fatalf("second tick on same UTC day claimed %d, want still 1", len(stopStore.claimed))
	}
	// Next UTC day: tick() retries.
	stopSender.err = nil
	now = time.Date(2026, 12, 22, 0, 5, 0, 0, time.UTC)
	stopRunner.tick(context.Background())
	if len(stopSender.sent) != 1 {
		t.Fatalf("next day tick sent %d, want 1", len(stopSender.sent))
	}

	// Paused skips fetch entirely.
	fetched := false
	pausedRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), newFakeNudgeStore(), &fakeNudgeSender{}, signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) {
			fetched = true
			return trials, nil
		}, lookup, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pausedRunner.RunOnce(context.Background()); err != nil || fetched {
		t.Fatalf("paused err=%v fetched=%v", err, fetched)
	}

	// Fetch error is returned cleanly.
	errRunner, err := NewUnlimitedNudgeRunner(testNudgeConfig(false), newFakeNudgeStore(), &fakeNudgeSender{}, signer,
		func(context.Context, int, int, int64, int) ([]ZeroUsageTrial, error) { return nil, errors.New("boom") }, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := errRunner.RunOnce(context.Background()); err == nil {
		t.Fatal("expected fetch error")
	}
}
