package prepaid

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
// invalid key id are refused; a rotated key's replacement inherits it.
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
	inherit := func(to, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, Prefix+"key-budgets/"+to+"/inherit", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set(AccountIDHeader, "acct")
		rec := httptest.NewRecorder()
		h.service.ServeHTTP(rec, req)
		return rec
	}
	if rec := inherit("key_2", `{"from_key_id":"key_1"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"budget_credits":2500000`) {
		t.Fatalf("inherit: %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{`{"from_key_id":"key_2"}`, `{"from_key_id":"bad key"}`, `{"from":"key_1"}`, `not json`} {
		if rec := inherit("key_2", bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("inherit body %s: %d %s", bad, rec.Code, rec.Body)
		}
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
