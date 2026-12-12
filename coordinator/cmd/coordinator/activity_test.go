package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/activityapi"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

// The inspector's internal read is mounted only when the coordinator
// requires gateway context (request_log account ids are then the gateway's)
// and a gateway service token exists.
func TestWithActivityMountsOnlyWithGatewayContext(t *testing.T) {
	store, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	base := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	mounted := func(requireGateway bool, token string) bool {
		var cfg config.Config
		cfg.Coordinator.RequireGatewayContext = requireGateway
		cfg.Auth.GatewayServiceToken = token
		h := withActivity(base, &cfg, store.DB(), zerolog.Nop())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, activityapi.Prefix+"requests", nil))
		return rec.Code != http.StatusTeapot
	}
	if !mounted(true, "token") {
		t.Fatal("not mounted with gateway context and a token")
	}
	if mounted(false, "token") {
		t.Fatal("mounted without gateway context")
	}
	if mounted(true, "") {
		t.Fatal("mounted without a gateway token")
	}
}
