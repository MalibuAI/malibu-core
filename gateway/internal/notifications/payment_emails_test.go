package notifications

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestFormatPaymentAmountUSD(t *testing.T) {
	for _, tc := range []struct {
		c    int64
		want string
	}{{9e6, "9"}, {19e6, "19"}, {19_500_000, "19.50"}, {1_010_000, "1.01"}, {1_234_500, "1.2345"}, {0, "0"}, {-5, "0"}} {
		if got := FormatPaymentAmountUSD(tc.c); got != tc.want {
			t.Fatalf("(%d)=%q want %q", tc.c, got, tc.want)
		}
	}
}

func TestRenderPaymentEmailTemplatesAndBrandRules(t *testing.T) {
	banned := []string{"—", "&mdash;", "delve", "foster", "leverage", "utilize", "facilitate", "empower", "streamline", "robust", "cutting-edge", "game changer", "tapestry", "realm", "beacon", "paramount", "transformative", "supercharge", "harness", "Wholesale Pass"}
	const at = "2026-12-26T03:15:00Z"
	ev := func(id, kind, rail, tier, et, ref string, cr int64) PaymentEvent {
		return PaymentEvent{EventID: id, Kind: kind, Rail: rail, Tier: tier, EventType: et, Reference: ref, AmountCredits: cr, OccurredAtUTC: at}
	}
	cases := []struct {
		ev      PaymentEvent
		tmpl    string
		subj    string
		hasUses bool
		want    []string
	}{
		{ev("p:c", "prepaid_topup", "card", "", "", "pi_1<script>", 19e6), storage.EmailTemplatePaymentTopUpConfirmed, "Your $19 Malibu balance is ready", true, []string{"Prepaid balance top-up", "Card", "console/images", "console/videos", "console/keys", "console/chat", "console/balance", "logo-mark-white.png", "#143A45", "#F76B57", "#4BBBD0"}},
		{ev("p:b", "prepaid_topup", "base_usdc", "", "", "0x1", 9e6), storage.EmailTemplatePaymentTopUpConfirmed, "Your $9 Malibu balance is ready", true, []string{"USDC on Base"}},
		{ev("p:t", "prepaid_topup", "tron_usdt", "", "", "tr", 15e6), storage.EmailTemplatePaymentTopUpConfirmed, "Your $15 Malibu balance is ready", true, []string{"USDT on Tron"}},
		{ev("p:x", "prepaid_topup", "x402", "", "", "xr", 5e6), storage.EmailTemplatePaymentTopUpConfirmed, "Your $5 Malibu balance is ready", true, []string{"x402"}},
		{ev("p:a", "auto_recharge", "auto_recharge", "", "", "pi_ar", 25e6), storage.EmailTemplatePaymentAutoRechargeConfirmed, "Auto-recharge complete: $25 added to Malibu", false, []string{"Auto-recharge", "View Balance", "console/balance"}},
		{ev("plan:42", "malibu_plan", "plan_balance", "pro", "subscribe", "PLAN-42", 49e6), storage.EmailTemplatePaymentPlanConfirmed, "Your Malibu Pro Plan is active", true, []string{"Your Pro Plan is active.", "Malibu Pro Plan", "credited as non-expiring balance"}},
		{ev("u:1", "unlimited_invoice", "unlimited_card", "unlimited", "monthly", "in_1", 29e6), storage.EmailTemplatePaymentUnlimitedConfirmed, "Your Malibu Unlimited subscription is active", false, []string{"Malibu Unlimited (monthly)", "unlimited/#setup", "console/keys"}},
		{ev("p:w", "unlimited_invoice", "wallet", "unlimited", "period", "pi_w", 58e6), storage.EmailTemplatePaymentUnlimitedConfirmed, "Your 30 days of Malibu Unlimited are paid", false, []string{"Malibu Unlimited (30 days, no automatic renewal)", "$58", "Alipay or WeChat Pay", "does not renew by itself"}},
		{ev("u:s", "unlimited_invoice", "unlimited_card", "unlimited", "seat", "in_s", 14_500_000), storage.EmailTemplatePaymentUnlimitedConfirmed, "Malibu Unlimited seat added", false, []string{"Malibu Unlimited (seat)", "$14.50", "additional seat is ready"}},
	}
	for _, tc := range cases {
		tmpl, subj, h, txt, ok := RenderPaymentEmail(tc.ev)
		if !ok || tmpl != tc.tmpl || subj != tc.subj || strings.Contains(h, "<script>") || strings.Contains(h, "Three good first uses") != tc.hasUses {
			t.Fatalf("%s mismatch: ok=%v tmpl=%q subj=%q", tc.ev.Kind, ok, tmpl, subj)
		}
		for _, w := range tc.want {
			if !strings.Contains(h, w) {
				t.Fatalf("%s HTML missing %q", tc.ev.Kind, w)
			}
		}
		all := strings.ToLower(subj + h + txt)
		for _, b := range banned {
			if strings.Contains(all, strings.ToLower(b)) {
				t.Fatalf("%s contains banned %q", tc.ev.Kind, b)
			}
		}
	}
}

func TestRenderPaymentEmailSkipsZeroAmount(t *testing.T) {
	for _, credits := range []int64{0, -5} {
		for _, kind := range []string{"prepaid_topup", "auto_recharge", "malibu_plan", "unlimited_invoice"} {
			if _, _, _, _, ok := RenderPaymentEmail(PaymentEvent{Kind: kind, AmountCredits: credits, EventType: "monthly", OccurredAtUTC: "2026-12-26T03:15:00Z"}); ok {
				t.Fatalf("receipt for %s of %d credits", kind, credits)
			}
		}
	}
}

type memPaymentEmailStore struct {
	rows      map[string]string
	finishErr error
}

func (m *memPaymentEmailStore) ClaimPaymentEmail(_ context.Context, id, tmpl, _, _ string, _ time.Time) (bool, error) {
	k := id + "|" + tmpl
	if _, ok := m.rows[k]; ok {
		return false, nil
	}
	m.rows[k] = storage.EmailStatusClaimed
	return true, nil
}
func (m *memPaymentEmailStore) FinishPaymentEmail(_ context.Context, id, tmpl, st, _ string, _ time.Time) error {
	if m.finishErr != nil {
		return m.finishErr
	}
	m.rows[id+"|"+tmpl] = st
	return nil
}
func (m *memPaymentEmailStore) ReleasePaymentEmailClaim(_ context.Context, id, tmpl string) error {
	delete(m.rows, id+"|"+tmpl)
	return nil
}

type paymentRecordingSender struct {
	msgs []Message
	err  error
}

func (r *paymentRecordingSender) Send(_ context.Context, m Message) (string, error) {
	r.msgs = append(r.msgs, m)
	if r.err != nil {
		return "", r.err
	}
	return "resend_id_1", nil
}

func TestPaymentEmailRunnerLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
	events := []PaymentEvent{
		{EventID: "prepaid:stripe:tx:stripe:pi_1", Kind: "prepaid_topup", AccountID: "acct_ok", Rail: "card", AmountCredits: 19e6, Reference: "pi_1", OccurredAtUTC: now.Add(-5 * time.Minute).Format(time.RFC3339)},
		{EventID: "prepaid:stripe:tx:stripe:pi_2", Kind: "prepaid_topup", AccountID: "acct_blocked", Rail: "card", AmountCredits: 19e6, Reference: "pi_2", OccurredAtUTC: now.Add(-4 * time.Minute).Format(time.RFC3339)},
	}
	cfg := config.DefaultNotificationsConfig()
	cfg.Enabled = true
	newRunner := func(c config.NotificationsConfig, st *memPaymentEmailStore, snd *paymentRecordingSender, f PaymentEventFetcher, l PaymentRecipientLookup) *PaymentEmailRunner {
		r, err := NewPaymentEmailRunner(c, st, snd, f, l, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.SetClock(func() time.Time { return now }, func(context.Context, time.Duration) error { return nil })
		return r
	}
	okLookup := func(_ context.Context, a string) (PaymentRecipient, error) {
		return PaymentRecipient{Email: "buyer@example.com", Eligible: a == "acct_ok"}, nil
	}

	st, snd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	lookups := 0
	r := newRunner(cfg, st, snd, func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events, nil }, func(ctx context.Context, a string) (PaymentRecipient, error) { lookups++; return okLookup(ctx, a) })
	r.SetClaimReader(func(_ context.Context, id, tmpl string, _ time.Time) (bool, error) {
		_, ok := st.rows[id+"|"+tmpl]
		return ok, nil
	})
	if res, err := r.RunOnce(context.Background()); err != nil || res.Sent != 1 || res.SkippedIneligible != 1 || len(snd.msgs) != 1 || !snd.msgs[0].Transactional || snd.msgs[0].UnsubscribeURL != "" || snd.msgs[0].IdempotencyKey != "payment:prepaid:stripe:tx:stripe:pi_1:payment_topup_confirmed" {
		t.Fatalf("first run: res=%+v msgs=%d err=%v", res, len(snd.msgs), err)
	}
	before := lookups
	if res, err := r.RunOnce(context.Background()); err != nil || res.Sent != 0 || res.AlreadyClaimed != 1 || lookups != before+1 {
		t.Fatalf("second run: res=%+v lookups=%d err=%v", res, lookups-before, err)
	}
	if lk := paymentIdempotencyKey("prepaid:x402:"+strings.Repeat("x", 300), storage.EmailTemplatePaymentTopUpConfirmed); len(lk) > 256 || !strings.HasPrefix(lk, "payment:sha256:") {
		t.Fatalf("long key invalid: %s", lk)
	}

	dryCfg := cfg
	dryCfg.DryRun = true
	dSt, dSnd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	dr := newRunner(dryCfg, dSt, dSnd, func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil }, okLookup)
	if res, err := dr.RunOnce(context.Background()); err != nil || res.DryRun != 1 || len(dSnd.msgs) != 0 || len(dSt.rows) != 0 {
		t.Fatalf("dry run: %+v err=%v", res, err)
	}

	sSt, sSnd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{err: ErrProviderStop}
	sr := newRunner(cfg, sSt, sSnd, func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil }, okLookup)
	sr.tick(context.Background())
	if !sr.stoppedUntil.After(now) || len(sSt.rows) != 0 {
		t.Fatalf("ErrProviderStop: until=%v rows=%v", sr.stoppedUntil, sSt.rows)
	}

	tSt, tSnd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{err: ErrTransientSend}
	tr := newRunner(cfg, tSt, tSnd, func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil }, okLookup)
	if res, err := tr.RunOnce(context.Background()); err != nil || res.Failed != 1 || len(tSt.rows) != 0 {
		t.Fatalf("transient fail: res=%+v rows=%v err=%v", res, tSt.rows, err)
	}
	tSnd.err = nil
	if res, err := tr.RunOnce(context.Background()); err != nil || res.Sent != 1 {
		t.Fatalf("transient retry: res=%+v err=%v", res, err)
	}

	var all []PaymentEvent
	for i := 0; i < 105; i++ {
		all = append(all, PaymentEvent{EventID: "plan:" + time.Duration(i).String(), Kind: "malibu_plan", AccountID: "acct_ok", Rail: "plan_balance", AmountCredits: 9e6, Tier: "starter", Reference: "P", OccurredAtUTC: now.Add(-50*time.Minute + time.Duration(i)*time.Second).Format(time.RFC3339Nano)})
	}
	pSt, pSnd, fetches := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}, 0
	pr := newRunner(cfg, pSt, pSnd, func(_ context.Context, _, lim int, a, _ string) ([]PaymentEvent, error) {
		fetches++
		if a == "" {
			return all[:lim], nil
		}
		return all[lim:], nil
	}, okLookup)
	if res, err := pr.RunOnce(context.Background()); err != nil || fetches != 2 || res.Sent != 105 {
		t.Fatalf("pagination: %+v %d %v", res, fetches, err)
	}
	pmSt, pmSnd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{}
	pmr := newRunner(cfg, pmSt, pmSnd, func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil }, okLookup)
	pmr.SetPrimaryLookup(func(context.Context, string) (PaymentRecipient, error) { return PaymentRecipient{}, errors.New("busy") })
	if _, err := pmr.RunOnce(context.Background()); err != nil || len(pmSt.rows) != 0 {
		t.Fatalf("primary err should release and continue: %v %v", err, pmSt.rows)
	}
	pmr.SetPrimaryLookup(func(context.Context, string) (PaymentRecipient, error) { return PaymentRecipient{Eligible: false}, nil })
	if res, err := pmr.RunOnce(context.Background()); err != nil || res.NoLongerEligible != 1 || len(pmSnd.msgs) != 0 {
		t.Fatalf("primary skip: %+v %v", res, err)
	}
	// Context cancellation/deadline keeps row 'claimed' (never released immediately).
	cSt, cSnd := &memPaymentEmailStore{rows: map[string]string{}}, &paymentRecordingSender{err: context.DeadlineExceeded}
	cr := newRunner(cfg, cSt, cSnd, func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil }, okLookup)
	if _, err := cr.RunOnce(context.Background()); !errors.Is(err, context.DeadlineExceeded) || cSt.rows[events[0].EventID+"|"+storage.EmailTemplatePaymentTopUpConfirmed] != storage.EmailStatusClaimed {
		t.Fatalf("deadline must keep claimed row: err=%v rows=%v", err, cSt.rows)
	}
	// FinishPaymentEmail failure after send leaves 'claimed' row without double-sending on immediate rerun;
	// after stale expiry, reclaim retries with the exact same Idempotency-Key and completes when storage recovers.
	fSt, fSnd := &memPaymentEmailStore{rows: map[string]string{}, finishErr: errors.New("db err")}, &paymentRecordingSender{}
	fNow := now
	fr, err := NewPaymentEmailRunner(cfg, fSt, fSnd, func(context.Context, int, int, string, string) ([]PaymentEvent, error) { return events[:1], nil }, okLookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	fr.SetClock(func() time.Time { return fNow }, func(context.Context, time.Duration) error { return nil })
	if res, err := fr.RunOnce(context.Background()); err != nil || res.Sent != 1 || fSt.rows[events[0].EventID+"|"+storage.EmailTemplatePaymentTopUpConfirmed] != storage.EmailStatusClaimed {
		t.Fatalf("finish fail: res=%+v err=%v rows=%v", res, err, fSt.rows)
	}
	if res, err := fr.RunOnce(context.Background()); err != nil || res.AlreadyClaimed != 1 || len(fSnd.msgs) != 1 {
		t.Fatalf("rerun after finish fail must not double-send: res=%+v msgs=%d", res, len(fSnd.msgs))
	}
	fNow = now.Add(11 * time.Minute)
	fSt.finishErr = nil
	delete(fSt.rows, events[0].EventID+"|"+storage.EmailTemplatePaymentTopUpConfirmed) // simulate SQLite stale reclaim
	if res, err := fr.RunOnce(context.Background()); err != nil || res.Sent != 1 || len(fSnd.msgs) != 2 || fSnd.msgs[0].IdempotencyKey != fSnd.msgs[1].IdempotencyKey {
		t.Fatalf("stale reclaim must reuse exact Idempotency-Key: res=%+v msgs=%d err=%v", res, len(fSnd.msgs), err)
	}
}

func TestResendClientSendsIdempotencyKeyOnRetry(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if len(keys) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_ok_1"}`))
	}))
	defer srv.Close()
	msg := Message{To: "buyer@example.com", Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hi", Transactional: true, IdempotencyKey: "payment:prepaid:stripe:pi_1:payment_topup_confirmed"}
	c := ResendClient{APIURL: srv.URL, APIKey: "re_test", From: "Malibu <hello@mail.malibu.tech>", Client: srv.Client()}
	if id, err := c.Send(context.Background(), msg); err != nil || id != "re_ok_1" || len(keys) != 2 || keys[0] != msg.IdempotencyKey || keys[1] != msg.IdempotencyKey {
		t.Fatalf("retry idempotency mismatch: id=%q keys=%v err=%v", id, keys, err)
	}
	c.DryRun = true
	if id, err := c.Send(context.Background(), msg); err != nil || id != DryRunMessageID || len(keys) != 2 {
		t.Fatalf("dry-run hit network: id=%q keys=%v err=%v", id, keys, err)
	}
}
