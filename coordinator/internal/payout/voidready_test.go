package payout

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// fakeVoider stands in for the billing store, whose own tests cover the
// release: this database has no ledger tables besides the payout rows.
type fakeVoider struct{ err error }

func (v *fakeVoider) PayoutSourceSpan(context.Context, int64) (*billing.PayoutSourceSpan, error) {
	return nil, nil
}

func (v *fakeVoider) VoidPayoutReadyTx(ctx context.Context, conn *sql.Conn, id int64, _ *billing.PayoutSourceSpan) (billing.PayoutVoid, error) {
	if v.err != nil {
		return billing.PayoutVoid{}, v.err
	}
	res, err := conn.ExecContext(ctx, `UPDATE ledger_payout_ready SET status = 'voided' WHERE id = ? AND status = 'ready'`, id)
	if err != nil {
		return billing.PayoutVoid{}, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return billing.PayoutVoid{}, err
	}
	return billing.PayoutVoid{Voided: true, ReleasedCount: 3, ReleasedProviderCredits: 800_000, WithheldCount: 1, WithheldProviderCredits: 100_000}, nil
}

func voidBody(id int64, provider string, credits int64, reason string) string {
	return fmt.Sprintf(`{"payout_id":%d,"provider_id":%q,"provider_credits":%d,"confirm":true,"reason":%q}`, id, provider, credits, reason)
}

func newVoidReadyForTest(t *testing.T, db *sql.DB) *VoidReadyService {
	t.Helper()
	logger, _ := quietLogger()
	svc, err := NewVoidReadyService(VoidReadyOptions{DB: db, Voider: &fakeVoider{}, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func postVoidReady(svc *VoidReadyService, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/admin/payout/void-ready", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	svc.ServeVoidReady(rec, req, "operator_key:test")
	return rec
}

func requireVoidReply(t *testing.T, rec *httptest.ResponseRecorder, status int, contains string) {
	t.Helper()
	if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
		t.Fatalf("status=%d body=%s, want %d %q", rec.Code, rec.Body.String(), status, contains)
	}
}

func payoutStatus(t *testing.T, db *sql.DB, id int64) string {
	t.Helper()
	var status string
	if err := db.QueryRow(`SELECT status FROM ledger_payout_ready WHERE id = ?`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// SPEC-016 §4.6a: a ready row without an attempt is voided once, with an
// append-only record of who did it and why.
func TestVoidReady(t *testing.T) {
	db := openTestDB(t)
	svc := newVoidReadyForTest(t, db)
	first, second := insertReadyRow(t, db, "p1", "k1"), insertReadyRow(t, db, "p2", "k2")
	body := voidBody(first, "p1", 900_000, " wrong window ")

	requireVoidReply(t, postVoidReady(svc, "void-1", body), http.StatusOK, `"released_credit_count":3,"released_provider_credits":800000,"withheld_credit_count":1,"withheld_provider_credits":100000`)
	if got := payoutStatus(t, db, first); got != "voided" {
		t.Fatalf("status %s", got)
	}
	var reason, actor, provider string
	if err := db.QueryRow(`SELECT reason, actor, provider_id FROM payout_ready_voids WHERE payout_id = ?`, first).Scan(&reason, &actor, &provider); err != nil {
		t.Fatal(err)
	}
	if reason != "wrong window" || actor != "operator_key:test" || provider != "p1" {
		t.Fatalf("record reason=%q actor=%q provider=%q", reason, actor, provider)
	}

	requireVoidReply(t, postVoidReady(svc, "void-1", body), http.StatusOK, `"released_credit_count":3,"released_provider_credits":800000,"withheld_credit_count":1,"withheld_provider_credits":100000`)
	requireVoidReply(t, postVoidReady(svc, "void-2", body), http.StatusConflict, "not_ready")
	requireVoidReply(t, postVoidReady(svc, "void-1", voidBody(second, "p2", 900_000, "wrong window")), http.StatusConflict, "idempotency_key_reused")
	requireVoidReply(t, postVoidReady(svc, "void-1", voidBody(first, "p1", 900_000, "another reason")), http.StatusConflict, "idempotency_key_reused")
	if got := payoutStatus(t, db, second); got != "ready" {
		t.Fatalf("second row %s", got)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM payout_ready_voids`); n != 1 {
		t.Fatalf("%d records", n)
	}
	for _, stmt := range []string{`UPDATE payout_ready_voids SET reason = 'y'`, `DELETE FROM payout_ready_voids`} {
		if _, err := db.Exec(stmt); err == nil {
			t.Fatalf("%s was allowed", stmt)
		}
	}
}

func TestVoidReadyRefusals(t *testing.T) {
	db := openTestDB(t)
	svc := newVoidReadyForTest(t, db)
	id := insertReadyRow(t, db, "p1", "k1")
	pid := intString(id)
	ok := voidBody(id, "p1", 900_000, "x")
	for _, tc := range []struct {
		name, key, body string
		status          int
		code            string
	}{
		{"no key", "", ok, http.StatusBadRequest, "missing_field"},
		{"no provider", "k", voidBody(id, "", 900_000, "x"), http.StatusBadRequest, "missing_field"},
		{"no amount", "k", `{"payout_id":` + pid + `,"provider_id":"p1","confirm":true,"reason":"x"}`, http.StatusBadRequest, "missing_field"},
		{"other provider", "k", voidBody(id, "p2", 900_000, "x"), http.StatusConflict, "row_mismatch"},
		{"other amount", "k", voidBody(id, "p1", 900_001, "x"), http.StatusConflict, "row_mismatch"},
		{"not confirmed", "k", `{"payout_id":` + pid + `,"provider_id":"p1","provider_credits":900000,"reason":"x"}`, http.StatusBadRequest, "missing_field"},
		{"no reason", "k", voidBody(id, "p1", 900_000, "  "), http.StatusBadRequest, "missing_field"},
		{"long reason", "k", voidBody(id, "p1", 900_000, strings.Repeat("x", 501)), http.StatusBadRequest, "bad_format"},
		{"control character", "k", voidBody(id, "p1", 900_000, "x\ny"), http.StatusBadRequest, "bad_format"},
		{"runner key", "auto_release:1", ok, http.StatusBadRequest, "bad_format"},
		{"not JSON", "k", `payout`, http.StatusBadRequest, "bad_format"},
		{"unknown row", "k", voidBody(9999, "p1", 900_000, "x"), http.StatusNotFound, "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireVoidReply(t, postVoidReady(svc, tc.key, tc.body), tc.status, tc.code)
		})
	}

	// Any recorded attempt refuses the void, an abandoned one too.
	if _, err := db.Exec(`
INSERT INTO payout_attempts
  (payout_id, attempt_seq, chain, from_address, to_address,
   amount_base_units, nonce, is_cancel_self_transfer, updated_at_utc)
VALUES (?, 1, 'base-mainnet', '0xfrom', '0xto', 100, 1, 0, ?)`, id, NowUTC()); err != nil {
		t.Fatal(err)
	}
	requireVoidReply(t, postVoidReady(svc, "k", ok), http.StatusConflict, "attempt_exists")
	if _, err := db.Exec(`UPDATE payout_attempts SET abandoned_at_utc = ?`, NowUTC()); err != nil {
		t.Fatal(err)
	}
	requireVoidReply(t, postVoidReady(svc, "k", ok), http.StatusConflict, "attempt_exists")
	if got := payoutStatus(t, db, id); got != "ready" {
		t.Fatalf("status %s", got)
	}

	rolledUp := insertReadyRow(t, db, "p3", "k3")
	svc.voider = &fakeVoider{err: billing.ErrPayoutSourcesRolledUp}
	requireVoidReply(t, postVoidReady(svc, "k", voidBody(rolledUp, "p3", 900_000, "x")), http.StatusConflict, "sources_rolled_up")
	svc.voider = &fakeVoider{err: billing.ErrPayoutIsCompensation}
	requireVoidReply(t, postVoidReady(svc, "k", voidBody(rolledUp, "p3", 900_000, "x")), http.StatusConflict, "compensation_row")
	svc.voider = &fakeVoider{}

	consumed := insertReadyRow(t, db, "p2", "k2")
	if _, err := db.Exec(`UPDATE ledger_payout_ready SET status = 'consumed' WHERE id = ?`, consumed); err != nil {
		t.Fatal(err)
	}
	requireVoidReply(t, postVoidReady(svc, "k", voidBody(consumed, "p2", 900_000, "x")), http.StatusConflict, "not_ready")
	if n := countRows(t, db, `SELECT COUNT(*) FROM payout_ready_voids`); n != 0 {
		t.Fatalf("a refusal wrote %d records", n)
	}
}

// The route sits behind the operator key on the full admin mux.
func TestVoidReadyRouteNeedsTheOperatorKey(t *testing.T) {
	db := openTestDB(t)
	id := insertReadyRow(t, db, "p1", "k1")
	mux, err := NewMuxStep4(Step4MuxOptions{
		Step3MuxOptions: Step3MuxOptions{
			Step2MuxOptions: Step2MuxOptions{
				Addresses: &AddressesService{}, Abandon: &AbandonService{}, Runner: &Runner{},
				RunNow: &RunNowController{}, OperatorKey: "op-key", Fallback: http.NotFoundHandler(),
			},
			Pause: &PauseResumeService{}, Funding: &FundingService{}, Orphans: &OrphansService{}, Actor: "operator_key:test",
		},
		Payouts: &PayoutsHandler{}, VoidReady: newVoidReadyForTest(t, db),
	})
	if err != nil {
		t.Fatal(err)
	}
	post := func(token string) int {
		req := httptest.NewRequest(http.MethodPost, "/admin/payout/void-ready", strings.NewReader(voidBody(id, "p1", 900_000, "x")))
		req.Header.Set("Idempotency-Key", "k")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post("provider-token"); code == http.StatusOK || payoutStatus(t, db, id) != "ready" {
		t.Fatalf("voided without the operator key: %d", code)
	}
	if code := post("op-key"); code != http.StatusOK || payoutStatus(t, db, id) != "voided" {
		t.Fatalf("status %d", code)
	}
}

// §4.3 step 5a: a row whose source credits no longer match, or that is no
// longer ready, is never signed or sent and spends no nonce.
func TestRunnerRevalidatesSourcesBeforeTheTransfer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check billing.PayoutReadyCheck
	}{
		{"sources changed", billing.PayoutReadyCheck{Ready: true, Detail: "sources=2 payable=1"}},
		{"on a payment hold", billing.PayoutReadyCheck{Ready: true, SourcesValid: true, OnHold: true}},
		{"voided meanwhile", billing.PayoutReadyCheck{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setupRunnerForTest(t)
			canonicalHot, _ := CanonicalizeEIP55(s.hotAddr)
			insertPayoutAddress(t, s.db, "p1", canonicalHot)
			id := insertReadyRow(t, s.db, "p1", "settle:p1:w1")
			sent := 0
			s.primary.sendFn = func(_ context.Context, raw []byte) (string, error) { sent++; return TxHash(raw), nil }
			s.secondary.sendFn = s.primary.sendFn
			s.claimer.check = &tc.check
			if _, err := s.runner.RunOnce(boundedContext(t)); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if sent != 0 || len(s.claimer.calls) != 0 {
				t.Fatalf("sent %d transfers, %d claims", sent, len(s.claimer.calls))
			}
			if n := countRows(t, s.db, `SELECT COUNT(*) FROM payout_attempts`); n != 0 {
				t.Fatalf("%d attempts recorded", n)
			}
			if got := payoutStatus(t, s.db, id); got != "ready" {
				t.Fatalf("status %s", got)
			}
			// Nothing about the row stops it once its sources match again.
			s.claimer.check = nil
			if _, err := s.db.Exec(`DELETE FROM payout_source_checks`); err != nil {
				t.Fatal(err)
			}
			_, _ = s.runner.RunOnce(boundedContext(t))
			if sent == 0 {
				t.Fatal("the row was not sent after its sources matched")
			}
		})
	}
}
