package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/plansapi"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

func TestWithPlansMountsSupportGrants(t *testing.T) {
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reqStore.Close()
	store, err := billing.NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}

	const tok = "gw-svc-token-0123456789abcdef0123456789"
	var cfg config.Config
	cfg.Auth.GatewayServiceToken = tok
	h := withPlans(http.NotFoundHandler(), &cfg, store, nil, zerolog.Nop())

	for _, path := range []string{
		plansapi.InternalSupportCreditGrantPath,
		plansapi.InternalSupportUnlimitedGrantPath,
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{"))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_json") {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
}
