package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
)

func signTEESnapshotForTest(t *testing.T, priv ed25519.PrivateKey, keyID string, doc teeRouteSnapshotDoc) ([]byte, []byte) {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, raw)
	sidecar, err := json.Marshal(teeRouteSnapshotSidecar{
		KeyID:           keyID,
		SignatureBase64: base64.StdEncoding.EncodeToString(sig),
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw, sidecar
}

func TestTEERouterSignedSnapshotHotReloadPreservesIdentity(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	keyringJSON, _ := json.Marshal(map[string]string{"tee-ops-1": base64.StdEncoding.EncodeToString(pub)})

	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	origFP, _ := id.KeyFingerprint()

	tr, err := newTEERouter(id, config{
		UpstreamBaseURL:             "http://127.0.0.1:8000",
		InboundAuthToken:            "tok",
		Boundary:                    "proxy",
		RouteSnapshotPublicKeysJSON: string(keyringJSON),
	}, slog.Default())
	if err != nil {
		t.Fatalf("newTEERouter: %v", err)
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	v1Raw, v1Sig := signTEESnapshotForTest(t, priv, "tee-ops-1", teeRouteSnapshotDoc{
		SchemaVersion: teeRouteSnapshotSchemaV1,
		Version:       1,
		GeneratedAt:   now.Format(time.RFC3339),
		ExpiresAt:     now.Add(time.Hour).Format(time.RFC3339),
		UpstreamURL:   "http://127.0.0.1:8001",
		AllowedModels: []string{"openai/gpt-6.2-astra"},
		ModelUpstreams: map[string]string{
			"openai/gpt-6.2-astra": "http://127.0.0.1:8002",
		},
	})
	if err := tr.reloadRouteSnapshotBytes(v1Raw, v1Sig, now); err != nil {
		t.Fatalf("reload v1: %v", err)
	}

	// Identity fingerprint must remain untouched across route hot-reload.
	afterFP, _ := tr.currentIdentity().KeyFingerprint()
	if afterFP != origFP {
		t.Fatalf("identity changed across route reload: %s != %s", afterFP, origFP)
	}

	// /healthz exposes route_snapshot_version and sha256.
	rec := httptest.NewRecorder()
	tr.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"route_snapshot_version":1`) {
		t.Fatalf("/healthz=%d %s", rec.Code, rec.Body.String())
	}

	// Reject tampered signature, expired snapshot, and non-loopback http://.
	if err := tr.reloadRouteSnapshotBytes(append(v1Raw, ' '), v1Sig, now); err == nil {
		t.Fatal("expected tampered snapshot rejection")
	}
	expRaw, expSig := signTEESnapshotForTest(t, priv, "tee-ops-1", teeRouteSnapshotDoc{
		SchemaVersion: teeRouteSnapshotSchemaV1,
		Version:       2,
		GeneratedAt:   now.Add(-2 * time.Hour).Format(time.RFC3339),
		ExpiresAt:     now.Add(-time.Minute).Format(time.RFC3339),
	})
	if err := tr.reloadRouteSnapshotBytes(expRaw, expSig, now); err == nil {
		t.Fatal("expected expired snapshot rejection")
	}
	insecRaw, insecSig := signTEESnapshotForTest(t, priv, "tee-ops-1", teeRouteSnapshotDoc{
		SchemaVersion: teeRouteSnapshotSchemaV1,
		Version:       2,
		GeneratedAt:   now.Format(time.RFC3339),
		UpstreamURL:   "http://example.invalid:8000",
	})
	if err := tr.reloadRouteSnapshotBytes(insecRaw, insecSig, now); err == nil {
		t.Fatal("expected non-loopback http upstream rejection")
	}

	// Valid v2 succeeds; same-version equivocation and rollback to v1 fail.
	v2Raw, v2Sig := signTEESnapshotForTest(t, priv, "tee-ops-1", teeRouteSnapshotDoc{
		SchemaVersion: teeRouteSnapshotSchemaV1,
		Version:       2,
		GeneratedAt:   now.Format(time.RFC3339),
		UpstreamURL:   "http://127.0.0.1:8003",
	})
	if err := tr.reloadRouteSnapshotBytes(v2Raw, v2Sig, now); err != nil {
		t.Fatalf("reload v2: %v", err)
	}
	v2EquivRaw, v2EquivSig := signTEESnapshotForTest(t, priv, "tee-ops-1", teeRouteSnapshotDoc{
		SchemaVersion: teeRouteSnapshotSchemaV1,
		Version:       2,
		GeneratedAt:   now.Format(time.RFC3339),
		UpstreamURL:   "http://127.0.0.1:8004",
	})
	if err := tr.reloadRouteSnapshotBytes(v2EquivRaw, v2EquivSig, now); err == nil || !strings.Contains(err.Error(), "equivocation") {
		t.Fatalf("expected equivocation rejection, got %v", err)
	}
	if err := tr.reloadRouteSnapshotBytes(v1Raw, v1Sig, now); err == nil || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("expected rollback rejection, got %v", err)
	}
}
