package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestCoordinatorOutageZeroInterruption stops the real coordinator while a
// real gateway keeps serving routed traffic for prepaid, member-discounted
// (wholesale), Unlimited, free-access and long-context requests, restarts
// it, and checks that every request was served, the offline cap held, and
// the coordinator ledger reconciles exactly: one hold and one charge per
// served request, offline charges priced exactly like online ones, balances
// debited by exactly the charges.
//
// The outage is deterministic: a fixed number of requests per class spread
// over MALIBU_OUTAGE_SECONDS (default 6 s in CI; set 180 for a wall-clock
// 3-minute stop). The backlog is small (about 160 records), so the replay
// rate is lowered to 4 per second to make the drain span several recovery
// passes (each stops at its deadline and the next starts a second later):
// the test checks the multi-pass drain, not production throughput. Not
// covered here: live admits competing with the replay for the coordinator
// writer, and the TEE (EHBP) lane, which shares the offline admit code and
// is covered in the gateway package (routed_offline_admit_ehbp_test.go,
// routed_offline_admit_v2_test.go).
func TestCoordinatorOutageZeroInterruption(t *testing.T) {
	outage := 6 * time.Second
	if v, err := strconv.Atoi(os.Getenv("MALIBU_OUTAGE_SECONDS")); err == nil && v > 0 {
		outage = time.Duration(v) * time.Second
	}
	const (
		model        = "deepseek/deepseek-v4.1-flash-1214"
		freeModel    = "deepseek-v4.1-flash-1214-free"
		perClass     = 30 // served during the outage, per class
		longMarker   = "LONGCONTEXT"
		shortPrompt  = 10
		longPrompt   = 1_500
		completion   = 12
		capBalance   = 100_000 // offline cap: 10% = 10_000 credits
		bigBalance   = 50_000_000
		memberCredit = 49_000_000 // "pro" member tier
	)

	var upMu sync.Mutex
	upstreamHits := map[string]int{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		upMu.Lock()
		upstreamHits[body.Model]++
		upMu.Unlock()
		prompt := shortPrompt
		if strings.Contains(string(raw), longMarker) {
			prompt = longPrompt
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chatcmpl-outage","object":"chat.completion","created":1700000000,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`,
			body.Model, prompt, completion, prompt+completion)
	}))
	defer upstream.Close()

	s := newScenario(t, scenarioOpts{
		seedAccount:               true,
		settlementReceiptProvider: true,
		settlementEnforceMode:     true,
		coordinatorConfig: func(_ *scenario, cfg map[string]any) {
			billing, _ := cfg["billing"].(map[string]any)
			if billing == nil {
				billing = map[string]any{}
				cfg["billing"] = billing
			}
			// Long context from 1_000 prompt tokens: a small body exercises
			// the tier path (gateway max_prompt_tokens_bound is set below).
			billing["long_context_prefill_tiers"] = []any{
				map[string]any{"min_prompt_tokens": 1_000, "prompt_multiplier_ppm": 2_000_000},
			}
			// The free model is admitted against its own (unused) rate row.
			card, _ := billing["routed_rate_card"].(map[string]any)
			if card == nil {
				card = map[string]any{}
				billing["routed_rate_card"] = card
			}
			card[freeModel] = map[string]any{"prompt_credits_per_mtok": 99_000, "completion_credits_per_mtok": 395_000}
			cfg["routed_billing"] = map[string]any{"late_admit": map[string]any{"enabled": true}}
			cfg["unlimited_plan"] = map[string]any{"sales_enabled": true, "model": model}
			cfg["free_access"] = map[string]any{
				"enabled": true, "model": freeModel,
				"per_account_daily_requests": 1_000, "global_daily_requests": 10_000,
			}
			cfg["member_tiers"] = map[string]any{
				"enabled":      true,
				"discount_bps": map[string]any{"starter": 500, "builder": 1000, "pro": 1500, "max": 2000},
				"models":       []any{model},
			}
		},
		gatewayConfig: func(_ *scenario, cfg map[string]any) {
			if q, ok := cfg["quotas"].(map[string]any); ok {
				q["account_concurrency"] = 16
				q["free_account_concurrency"] = 16
				q["account_daily_tokens"] = 100_000_000
				q["signup_accounts_per_ip_per_day"] = 20
			}
			if l, ok := cfg["limits"].(map[string]any); ok {
				l["max_tokens_per_request"] = 4096
			}
			cfg["settlement"] = map[string]any{
				"journal_recovery_interval_s": 1,
				"journal_recovery_grace_s":    1,
			}
			cfg["router_backend"] = map[string]any{
				"enabled":  true,
				"base_url": upstream.URL + "/_relay/v1",
				"api_key":  "routed-outage-key",
				// Offline records replay after the routed in-flight grace
				// (timeout_s + 30 s): a short timeout keeps the run short.
				"timeout_s":                 5,
				"max_concurrency":           64,
				"per_model_concurrency":     64,
				"cache_key_secret":          "integration-cache-secret",
				"breaker_failure_threshold": 1000,
				"breaker_cooldown_s":        30,
				"free_access":               map[string]any{"enabled": true, "model_id": freeModel, "paid_model_id": model},
				"offline_admit": map[string]any{
					"enabled":                  true,
					"max_credits_per_account":  1_000_000,
					"balance_percent":          10,
					"snapshot_max_age_seconds": 900,
					"max_open_holds_total":     50_000,
					"max_prompt_tokens_bound":  1_000,
					"recovery_max_per_second":  4,
				},
				"models": []any{map[string]any{
					"id":                model,
					"upstream_id":       model,
					"upstreams":         []any{map[string]any{"base_url": upstream.URL + "/_relay/v1", "upstream_id": model}},
					"owned_by":          "DeepSeek",
					"context_window":    131072,
					"max_output_tokens": 8192,
				}},
			}
		},
	})
	defer s.shutdown()

	db := s.openCoordDB()
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		for attempt := 0; ; attempt++ {
			_, err := db.Exec(q, args...)
			if err == nil {
				return
			}
			if attempt == 60 || !strings.Contains(err.Error(), "locked") {
				t.Fatalf("exec %q: %v", q, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	type account struct{ id, key string }
	newAccount := func() account {
		t.Helper()
		st, _, raw := s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
		var a struct {
			APIKey    string `json:"api_key"`
			AccountID string `json:"account_id"`
		}
		if st != http.StatusCreated || json.Unmarshal(raw, &a) != nil || a.AccountID == "" {
			t.Fatalf("create account status=%d body=%s", st, raw)
		}
		return account{a.AccountID, a.APIKey}
	}
	ts := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	payment := func(acct string, credits int64, n int) {
		exec(`INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc) VALUES (?, ?, ?, ?, ?, 1, 9999999999, 'credited', ?, ?, ?, ?)`,
			"0x"+strings.Repeat("b", 40), fmt.Sprintf("0xn%d-%s", n, acct), acct, "0x"+strings.Repeat("9", 40), credits,
			"0x"+fmt.Sprintf("%064x", n)+"", ts, ts, ts)
	}

	prepaid, member, capped, unlimited := newAccount(), newAccount(), newAccount(), newAccount()
	exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)`, prepaid.id, bigBalance)
	exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)`, capped.id, capBalance)
	exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)`, member.id, memberCredit)
	payment(member.id, memberCredit, 1)
	// Unlimited: one seat bought from a prepaid balance (the fee empties it).
	exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 29000000)`, unlimited.id)
	payment(unlimited.id, 29_000_000, 2)
	{
		req, _ := http.NewRequest(http.MethodPost, s.coordBuyerURL+"/internal/plans/subscribe", strings.NewReader(`{"tier":"unlimited"}`))
		req.Header.Set("Authorization", "Bearer "+s.serviceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MacProvider-Affiliate-Account-ID", unlimited.id)
		req.Header.Set("Idempotency-Key", "outage-unl-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unlimited subscribe %d %s", resp.StatusCode, raw)
		}
	}

	type class struct {
		name  string
		acct  account
		model string
		long  bool
	}
	classes := []class{
		{"prepaid", prepaid, model, false},
		{"member", member, model, false},
		{"long_context", prepaid, model, true},
		{"unlimited", unlimited, model, false},
		{"free", unlimited, freeModel, false},
	}
	longPad := strings.Repeat("lorem ipsum ", 500) // ~1.5k prompt tokens estimated
	chatMax := func(a account, m string, long bool, maxTokens int) (int, string, string) {
		content := "outage"
		if long {
			content = longMarker + " " + longPad
		}
		body := fmt.Sprintf(`{"model":%q,"max_tokens":%d,"stream":false,"messages":[{"role":"user","content":%q}]}`, m, maxTokens, content)
		req, _ := http.NewRequest(http.MethodPost, s.gatewayBaseURL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+a.key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err.Error()
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("X-Request-ID"), string(raw)
	}
	chat := func(a account, m string, long bool) (int, string, string) { return chatMax(a, m, long, 64) }

	// served[request id] = class name, for every 200.
	var servedMu sync.Mutex
	served := map[string]string{}
	record := func(c class, st int, rid, body string) {
		t.Helper()
		if st != http.StatusOK || rid == "" {
			t.Errorf("%s: status %d rid %q body %s", c.name, st, rid, body)
			return
		}
		servedMu.Lock()
		served[rid] = c.name
		servedMu.Unlock()
	}

	// Warm up online: every class is admitted once, which also seeds the
	// gateway's offline snapshots; the capped account too.
	for _, c := range classes {
		st, rid, body := chat(c.acct, c.model, c.long)
		record(c, st, rid, body)
	}
	if st, _, body := chat(capped, model, false); st != http.StatusOK {
		t.Fatalf("capped warm-up %d %s", st, body)
	}
	if t.Failed() {
		t.FailNow()
	}

	// Outage.
	s.stopCoordinator()
	start := time.Now()
	var wg sync.WaitGroup
	for _, c := range classes {
		wg.Add(1)
		go func(c class) {
			defer wg.Done()
			for i := 0; i < perClass; i++ {
				at := start.Add(outage * time.Duration(i) / perClass)
				time.Sleep(time.Until(at))
				st, rid, body := chat(c.acct, c.model, c.long)
				record(c, st, rid, body)
			}
		}(c)
	}
	// The capped account keeps asking until the offline cap refuses it.
	cappedServed, cappedRefused := 0, 0
	for i := 0; i < 40 && cappedRefused == 0; i++ {
		// 4096 output tokens: about 1_600 credits of bound each.
		switch st, _, _ := chatMax(capped, model, false, 4096); st {
		case http.StatusOK:
			cappedServed++
		case http.StatusServiceUnavailable:
			cappedRefused++
		default:
			t.Errorf("capped request status %d", st)
		}
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	if cappedServed == 0 || cappedRefused == 0 {
		t.Fatalf("capped account served %d refused %d: the offline cap did not bind", cappedServed, cappedRefused)
	}

	// Recovery.
	s.startCoordinator(s.rootCtx)
	s.waitForHealth(s.coordBuyerURL + "/healthz")
	s.waitForHealth(s.coordProvURL + "/healthz")
	ids := []string{prepaid.id, member.id, capped.id, unlimited.id}
	inList := "'" + strings.Join(ids, "','") + "'"
	wantHolds := len(served) + 1 + cappedServed // + capped warm-up
	deadline := time.Now().Add(3 * time.Minute)
	for {
		var closed, active int
		_ = db.QueryRow(`SELECT COALESCE(SUM(status = 'closed'), 0), COALESCE(SUM(status = 'active'), 0) FROM routed_holds WHERE account_id IN (`+inList+`)`).Scan(&closed, &active)
		if closed == wantHolds && active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ledger did not reconcile: closed %d active %d want %d closed", closed, active, wantHolds)
		}
		time.Sleep(250 * time.Millisecond)
	}

	// The drain spanned several passes: at least one pass stopped at its
	// deadline with records left, and the next one finished them.
	if stops := gatewayMetric(t, s.gatewayBaseURL, `gateway_routed_offline_replay_passes_stopped_total{reason="deadline"}`); stops < 1 {
		t.Fatalf("drain finished in one pass (deadline stops %v): the multi-pass drain was not exercised", stops)
	}
	// The gauge is written when a pass ends, which can trail the last close.
	for start := time.Now(); ; time.Sleep(250 * time.Millisecond) {
		pending := gatewayMetric(t, s.gatewayBaseURL, "gateway_routed_offline_replay_pending")
		if pending == 0 {
			break
		}
		if time.Since(start) > 15*time.Second {
			t.Fatalf("replay pending %v after the ledger reconciled", pending)
		}
	}

	// Exactly one hold and one charge per served request.
	for rid, name := range served {
		var holds, charges int
		if err := db.QueryRow(`SELECT COUNT(*) FROM routed_holds WHERE request_id = ?`, rid).Scan(&holds); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM routed_billing_charges WHERE request_id = ?`, rid).Scan(&charges); err != nil {
			t.Fatal(err)
		}
		if holds != 1 || charges != 1 {
			t.Fatalf("%s request %s: holds %d charges %d", name, rid, holds, charges)
		}
	}
	var dupes int
	_ = db.QueryRow(`SELECT COUNT(*) FROM (SELECT request_id FROM routed_billing_charges GROUP BY request_id HAVING COUNT(*) > 1)`).Scan(&dupes)
	if dupes != 0 {
		t.Fatalf("%d request ids charged more than once", dupes)
	}

	// Offline charges are priced exactly like the online warm-up of the
	// same class, and every class actually went through offline admit.
	type charge struct {
		gross              int64
		offline, unl, free int
		wholesale, prompt  int64
	}
	charges := map[string][]charge{}
	rows, err := db.Query(`SELECT c.request_id, c.gross_credits, h.offline, c.unlimited_applied, c.free_access_applied, c.wholesale_applied, c.prompt_tokens
FROM routed_billing_charges c JOIN routed_holds h ON h.hold_id = c.hold_id WHERE c.account_id IN (` + inList + `)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var rid string
		var c charge
		if err := rows.Scan(&rid, &c.gross, &c.offline, &c.unl, &c.free, &c.wholesale, &c.prompt); err != nil {
			t.Fatal(err)
		}
		if name, ok := served[rid]; ok {
			charges[name] = append(charges[name], c)
		}
	}
	rows.Close()
	for _, c := range classes {
		list := charges[c.name]
		if len(list) != perClass+1 {
			t.Fatalf("%s: %d charges want %d", c.name, len(list), perClass+1)
		}
		offline, online := 0, int64(-1)
		for _, ch := range list {
			if ch.offline == 0 {
				online = ch.gross
			}
		}
		for _, ch := range list {
			offline += ch.offline
			if ch.gross != online {
				t.Fatalf("%s: charge %+v differs from the online charge %d", c.name, ch, online)
			}
			switch c.name {
			case "unlimited":
				if ch.unl != 1 || ch.gross != 0 {
					t.Fatalf("unlimited charge %+v", ch)
				}
			case "free":
				if ch.free != 1 || ch.gross != 0 {
					t.Fatalf("free charge %+v", ch)
				}
			case "member":
				if ch.wholesale != 1 || ch.gross <= 0 {
					t.Fatalf("member charge %+v", ch)
				}
			case "long_context":
				if ch.prompt != longPrompt || ch.gross <= 0 {
					t.Fatalf("long-context charge %+v", ch)
				}
			default:
				if ch.gross <= 0 {
					t.Fatalf("%s charge %+v", c.name, ch)
				}
			}
		}
		if offline != perClass {
			t.Fatalf("%s: %d offline holds want %d", c.name, offline, perClass)
		}
	}

	// Balances are debited by exactly the charges (the ledger totals the
	// balance is computed from); Unlimited and free cost nothing past the
	// seat fee.
	for _, a := range []account{prepaid, member, capped, unlimited} {
		var debited, sum int64
		if err := db.QueryRow(`SELECT COALESCE((SELECT routed_prepaid_gross_credits FROM prepaid_ledger_totals WHERE account_id = ?), 0)`, a.id).Scan(&debited); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COALESCE(SUM(gross_credits), 0) FROM routed_billing_charges WHERE account_id = ? AND funding = 'prepaid'`, a.id).Scan(&sum); err != nil {
			t.Fatal(err)
		}
		if debited != sum {
			t.Fatalf("account %s debited %d != charges %d", a.id, debited, sum)
		}
		if a == unlimited && sum != 0 {
			t.Fatalf("Unlimited account charged %d", sum)
		}
	}
	// The capped account's offline holds stayed within its offline cap.
	var cappedBound int64
	_ = db.QueryRow(`SELECT COALESCE(SUM(bound_credits), 0) FROM routed_holds WHERE account_id = ? AND offline = 1`, capped.id).Scan(&cappedBound)
	if cappedBound <= 0 || cappedBound > capBalance/10 {
		t.Fatalf("capped offline bounds %d, cap %d", cappedBound, capBalance/10)
	}
	var freeUsed int64
	_ = db.QueryRow(`SELECT COALESCE(SUM(requests), 0) FROM free_access_usage WHERE account_id = ?`, unlimited.id).Scan(&freeUsed)
	if freeUsed != perClass+1 {
		t.Fatalf("free requests counted %d want %d", freeUsed, perClass+1)
	}
	upMu.Lock()
	hits := 0
	for _, n := range upstreamHits {
		hits += n
	}
	upMu.Unlock()
	if hits != wantHolds {
		t.Fatalf("upstream calls %d != holds %d", hits, wantHolds)
	}

	// Service is normal after recovery.
	for _, c := range classes {
		if st, _, body := chat(c.acct, c.model, c.long); st != http.StatusOK {
			t.Fatalf("%s after recovery: %d %s", c.name, st, body)
		}
	}
}

// gatewayMetric reads one sample from the gateway's /metrics (loopback sees
// the internal families); a missing series reads 0.
func gatewayMetric(t *testing.T, base, series string) float64 {
	t.Helper()
	resp, err := http.Get(base + "/metrics")
	if err != nil {
		t.Fatalf("gateway /metrics: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			if err != nil {
				t.Fatalf("metric %s: %q", series, line)
			}
			return v
		}
	}
	return 0
}
