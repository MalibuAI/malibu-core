package prepaid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestRemoveRadarListItemPaginatesAndDeletes(t *testing.T) {
	var mu sync.Mutex
	var gotStartingAfter []string
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			sa := r.URL.Query().Get("starting_after")
			mu.Lock()
			gotStartingAfter = append(gotStartingAfter, sa)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if sa == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data":     []map[string]string{{"id": "rsli_1", "value": "other"}},
					"has_more": true,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{
					{"id": "rsli_2", "value": "fp_target"},
					{"id": "rsli_3", "value": "fp_target"},
				},
				"has_more": false,
			})
		case http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/v1/radar/value_list_items/")
			mu.Lock()
			deleted = append(deleted, id)
			mu.Unlock()
			if id == "rsli_3" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "missing"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true})
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer srv.Close()

	c := newStripeAPIClient(srv.URL, "test-key")
	if err := c.RemoveRadarListItem(context.Background(), "rsl_123", "fp_target"); err != nil {
		t.Fatalf("RemoveRadarListItem: %v", err)
	}
	if len(gotStartingAfter) != 2 || gotStartingAfter[0] != "" || gotStartingAfter[1] != "rsli_1" {
		t.Fatalf("unexpected pagination cursors: %v", gotStartingAfter)
	}
	if len(deleted) != 2 || deleted[0] != "rsli_2" || deleted[1] != "rsli_3" {
		t.Fatalf("unexpected deleted IDs: %v", deleted)
	}
}

func TestRefundPaymentIntentAmountValidation(t *testing.T) {
	var mu sync.Mutex
	var amounts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		mu.Lock()
		amounts = append(amounts, r.FormValue("amount"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "re_1"})
	}))
	defer srv.Close()

	c := newStripeAPIClient(srv.URL, "test-key")
	if err := c.RefundPaymentIntentAmount(context.Background(), "pi_1", -50, "pass", "test", "idem_neg"); err == nil {
		t.Fatal("expected error for negative refund amount")
	}
	if len(amounts) != 0 {
		t.Fatalf("negative amount must not call Stripe, got %v", amounts)
	}
	if err := c.RefundPaymentIntentAmount(context.Background(), "pi_1", 0, "pass", "test", "idem_zero"); err != nil {
		t.Fatalf("zero (full) refund failed: %v", err)
	}
	if err := c.RefundPaymentIntentAmount(context.Background(), "pi_1", 250, "pass", "test", "idem_pos"); err != nil {
		t.Fatalf("partial refund failed: %v", err)
	}
	if len(amounts) != 2 || amounts[0] != "" || amounts[1] != "250" {
		t.Fatalf("unexpected amount params: %v", amounts)
	}
}
