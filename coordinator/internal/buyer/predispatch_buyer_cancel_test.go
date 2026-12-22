package buyer_test

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	providerws "github.com/augstar/macprovider-coordinator/internal/ws"
	"github.com/rs/zerolog"
)

// A buyer who leaves while dispatch waits on the provider, for example during
// an AEAD rekey (SPEC-008 §6.9.2), makes the relay return ErrRelayClosed or
// ErrRelayTimeout although the provider is still connected. The attempt is a
// buyer cancel: no 502, no failover, no dead-WebSocket log, no credit and no
// change to the seats other chats hold.
func TestBuyerCancelBeforeProviderAcceptsIsNotAProviderDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stream   string
		relayErr error
	}{
		{"non-streaming closed", "false", providerws.ErrRelayClosed},
		{"streaming closed", "true", providerws.ErrRelayClosed},
		{"non-streaming timeout", "false", providerws.ErrRelayTimeout},
		{"streaming timeout", "true", providerws.ErrRelayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqLog, dbPath := openBuyerRequestLog(t)
			defer reqLog.Close()
			store, err := billing.NewStore(reqLog.DB())
			if err != nil {
				t.Fatalf("billing.NewStore: %v", err)
			}
			cfg := config.Default().Rewards
			snapshotID, err := store.InsertConfigSnapshot(context.Background(), cfg, time.Unix(1716768000, 0).UTC())
			if err != nil {
				t.Fatalf("InsertConfigSnapshot: %v", err)
			}
			registry := pool.NewRegistry(nil)
			registerWithPath(registry, "p1", "s1", "model-a", pool.StateReady, 20000, 2, "", 30, pool.TierProvisional, pool.InferencePathWSTunneled)
			registerWithPath(registry, "p2", "s2", "model-a", pool.StateReady, 20000, 2, "", 20, pool.TierProvisional, pool.InferencePathWSTunneled)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var dispatched []string
			var logs bytes.Buffer
			server := buyer.NewServer(
				registry,
				zerolog.New(&logs),
				time.Unix(1716768000, 0),
				buyer.WithRequestLog(reqLog),
				buyer.WithBilling(store, cfg),
				buyer.WithBillingSnapshotID(snapshotID),
				buyer.WithFailoverConfig(true, 50*time.Millisecond),
				buyer.WithRoutingConfig(config.RoutingConfig{MaxRetries: 1, StickyTTLS: 1800, StickyMaxEntries: 10000}),
				buyer.WithRelay(func(_ context.Context, provider pool.Provider, _ string, _ []byte, _ bool) (*providerws.RelayStream, error) {
					dispatched = append(dispatched, provider.ProviderID)
					// A sibling chat takes a seat while this one waits.
					if !registry.ConsumeForwardedSlot("p1", "s1") {
						t.Error("sibling could not take a seat")
					}
					cancel()
					return nil, tc.relayErr
				}, time.Second),
			)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"model-a","stream":`+tc.stream+`,"messages":[{"role":"user","content":"hello"}]}`)).WithContext(ctx)
			server.Handler().ServeHTTP(httptest.NewRecorder(), req)

			if len(dispatched) != 1 || dispatched[0] != "p1" {
				t.Fatalf("dispatched to %v, want one attempt on p1 and no failover", dispatched)
			}
			rows := queryAllRequestLogRows(t, dbPath)
			if len(rows) != 1 {
				t.Fatalf("request_log rows = %d, want 1: %#v", len(rows), rows)
			}
			if rows[0].Status != 499 || rows[0].Error.String != "Buyer disconnected during request" || rows[0].PromptTokens.Valid || rows[0].CompletionTokens.Valid {
				t.Fatalf("row = %#v, want a 499 buyer cancel without tokens", rows[0])
			}
			for _, event := range []string{"ws_dead_mid_request", "buyer_ownership_refused"} {
				if strings.Contains(logs.String(), event) {
					t.Fatalf("logged %s for a buyer cancel: %s", event, logs.String())
				}
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			defer db.Close()
			var gross, credited int64
			if err := db.QueryRow(`SELECT COALESCE(SUM(gross_credits), 0), COALESCE(SUM(provider_credits), 0) FROM ledger_request_credits`).Scan(&gross, &credited); err != nil {
				t.Fatalf("query ledger: %v", err)
			}
			if gross != 0 || credited != 0 {
				t.Fatalf("ledger gross=%d provider=%d, want nothing billed or credited", gross, credited)
			}
			for _, p := range registry.Snapshot() {
				if p.State != pool.StateReady || p.LastBuyerSuccessAt != nil {
					t.Fatalf("provider %s state=%v last success=%v, want ready and no buyer success", p.ProviderID, p.State, p.LastBuyerSuccessAt)
				}
				if p.ProviderID == "p1" && p.SlotsFree != 1 {
					t.Fatalf("p1 slots_free = %d, want 1: the sibling still holds its seat", p.SlotsFree)
				}
			}
		})
	}
}
