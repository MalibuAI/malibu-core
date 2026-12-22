package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	standbyTestReplicationKey = "standby-replication-key-0123456789abcdef0123"
	standbyTestReadKey        = "standby-read-key-0123456789abcdef0123456789ab"
	standbyTestOperatorKey    = "standby-operator-key-0123456789abcdef01234567"
	standbyTestLegacyKey      = "standby-coordinator-key"
)

func standbyKeyTestCall(h http.Handler, method, path, token, body string) int {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr.Code
}

// TestStandbyControlKeyScopes checks which key opens which standby control
// route. An authorized promote is sent with an unknown field, so it stops at
// 400 before any replication work.
func TestStandbyControlKeyScopes(t *testing.T) {
	off := false
	base := config.Config{}
	base.Coordinator.OperatorKey = standbyTestLegacyKey
	base.Admin.ReplicationKey = standbyTestReplicationKey
	base.Admin.ReadKey = standbyTestReadKey
	base.Admin.OperatorKey = standbyTestOperatorKey

	for _, mode := range []struct {
		name        string
		legacy      *bool
		legacyOpens bool
	}{
		{"legacy accepted", nil, true},
		{"legacy refused", &off, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			cfg := base
			cfg.Admin.AcceptLegacyOperatorKey = mode.legacy
			opts := replicationOptions{Role: roleStandby}
			ctrl := newStandbyControllerWithKeys(opts, map[string]string{}, standbyControlKeysFromConfig(&cfg),
				newStandbyStatus([]string{"gateway"}, false, "test"))
			h := ctrl.handler()
			for _, c := range []struct {
				name    string
				token   string
				status  bool
				promote bool
			}{
				{"replication key", standbyTestReplicationKey, true, true},
				{"read key", standbyTestReadKey, true, false},
				{"operator key", standbyTestOperatorKey, true, false},
				{"coordinator key", standbyTestLegacyKey, mode.legacyOpens, mode.legacyOpens},
				{"unknown key", "not-a-configured-key", false, false},
				{"no key", "", false, false},
			} {
				gotStatus := standbyKeyTestCall(h, http.MethodGet, "/admin/replication/status", c.token, "")
				if c.status && gotStatus != http.StatusOK {
					t.Errorf("%s status = %d, want 200", c.name, gotStatus)
				}
				if !c.status && gotStatus != http.StatusUnauthorized {
					t.Errorf("%s status = %d, want 401", c.name, gotStatus)
				}
				gotPromote := standbyKeyTestCall(h, http.MethodPost, "/admin/replication/promote", c.token, `{"unknown":true}`)
				if c.promote && gotPromote != http.StatusBadRequest {
					t.Errorf("%s promote = %d, want 400 (authorized, then refused for the unknown field)", c.name, gotPromote)
				}
				if !c.promote && gotPromote != http.StatusUnauthorized {
					t.Errorf("%s promote = %d, want 401", c.name, gotPromote)
				}
			}
			if ctrl.promoted.Load() {
				t.Fatal("no call may promote")
			}
		})
	}
}

func TestStandbyControlKeysUnsetNeverAuthorize(t *testing.T) {
	var keys standbyControlKeys
	if keys.any() {
		t.Fatal("zero keys must report control disabled")
	}
	for _, token := range []string{"", "anything"} {
		h := http.Header{}
		if token != "" {
			h.Set("Authorization", "Bearer "+token)
		}
		if keys.statusAuthorized(h) || keys.promoteAuthorized(h) {
			t.Fatalf("unset keys authorized %q", token)
		}
	}
	if !(standbyControlKeys{Read: standbyTestReadKey}).any() {
		t.Fatal("a set key must report control enabled")
	}
}
