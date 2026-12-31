package prepaid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func (h *harness) putBudget(account, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, Prefix+"key-budgets/"+key, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(AccountIDHeader, account)
	rec := httptest.NewRecorder()
	h.service.ServeHTTP(rec, req)
	return rec
}

// SPEC-052-R006: the gateway sets, reads, resets and clears a key budget; a
// body without budget_credits, a negative or fractional budget, and an
// invalid key id are refused.
func TestKeyBudgetEndpoints(t *testing.T) {
	h := newHarness(t)
	if rec := h.putBudget("acct", "key_1", `{"budget_credits":2500000}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"budget_credits":2500000`) || !strings.Contains(rec.Body.String(), `"spent_credits":0`) {
		t.Fatalf("set: %d %s", rec.Code, rec.Body)
	}
	if rec := h.putBudget("acct", "key_1", `{"budget_credits":2500000,"reset_spent":true}`); rec.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body)
	}
	if rec := h.putBudget("acct", "key_1", `{"reset_spent":true}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"budget_credits":2500000`) {
		t.Fatalf("reset keeping the budget: %d %s", rec.Code, rec.Body)
	}
	rec := h.call(http.MethodGet, "key-budgets", "acct", "")
	var list struct {
		Data []struct {
			KeyID         string `json:"key_id"`
			BudgetCredits *int64 `json:"budget_credits"`
			SpentCredits  int64  `json:"spent_credits"`
		} `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Data) != 1 ||
		list.Data[0].KeyID != "key_1" || list.Data[0].BudgetCredits == nil || *list.Data[0].BudgetCredits != 2_500_000 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if other := h.call(http.MethodGet, "key-budgets", "acct_other", ""); !strings.Contains(other.Body.String(), `"data":[]`) {
		t.Fatalf("another account sees the budget: %s", other.Body)
	}
	for _, bad := range []string{`{}`, `{"reset_spent":false}`, `{"budget_credits":-1}`, `{"budget_credits":1.5}`, `{"budget_credits":"5"}`, `{"budget_credits":1,"extra":1}`, `not json`} {
		if rec := h.putBudget("acct", "key_1", bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s: %d %s", bad, rec.Code, rec.Body)
		}
	}
	if rec := h.putBudget("acct", "bad%20key", `{"budget_credits":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid key id: %d %s", rec.Code, rec.Body)
	}
	if rec := h.putBudget("acct", "key_1", `{"budget_credits":null}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"budget_credits":null`) {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body)
	}
	req := httptest.NewRequest(http.MethodPut, Prefix+"key-budgets/key_1", strings.NewReader(`{"budget_credits":1}`))
	req.Header.Set(AccountIDHeader, "acct")
	unauth := httptest.NewRecorder()
	h.service.ServeHTTP(unauth, req)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("no service bearer: %d", unauth.Code)
	}
}

func TestResellerChildFlagRequiresAllowlist(t *testing.T) {
	h := newHarness(t)
	if rec := h.putBudget("acct_non_reseller", "key_c1", `{"budget_credits":1000,"is_reseller_child":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-allowlisted account setting is_reseller_child, got %d %s", rec.Code, rec.Body)
	}
	bs, ok := h.service.store.(*billing.Store)
	if !ok {
		t.Fatalf("expected *billing.Store, got %T", h.service.store)
	}
	if _, err := bs.UpsertResellerAccount(context.Background(), billing.ResellerAccountInput{
		AccountID: "acct_approved_reseller",
		Note:      "test",
	}, time.Now().UTC()); err != nil {
		t.Fatalf("UpsertResellerAccount: %v", err)
	}
	if rec := h.putBudget("acct_approved_reseller", "key_c2", `{"budget_credits":1000,"is_reseller_child":true}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"is_reseller_child":true`) {
		t.Fatalf("expected 200 for allowlisted reseller setting is_reseller_child, got %d %s", rec.Code, rec.Body)
	}
	req := httptest.NewRequest(http.MethodPost, Prefix+"key-budgets/key_c2/topup", strings.NewReader(`{"delta_credits":500,"idempotency_key":"idem-1"}`))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(AccountIDHeader, "acct_approved_reseller")
	rec := httptest.NewRecorder()
	h.service.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"budget_credits":1500`) {
		t.Fatalf("expected 200 topup raising spend cap to 1500, got %d %s", rec.Code, rec.Body)
	}
	// Non-child key top-up must remain forbidden.
	reqBad := httptest.NewRequest(http.MethodPost, Prefix+"key-budgets/key_plain/topup", strings.NewReader(`{"delta_credits":500}`))
	reqBad.Header.Set("Authorization", "Bearer "+testToken)
	reqBad.Header.Set(AccountIDHeader, "acct_approved_reseller")
	recBad := httptest.NewRecorder()
	h.service.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403 topup on non-child key, got %d %s", recBad.Code, recBad.Body)
	}
}
