package genesis

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

func setupProfilesTestDB(t *testing.T) (*sql.DB, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "profiles_test.db")
	writeDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open write db: %v", err)
	}
	t.Cleanup(func() { _ = writeDB.Close() })
	if err := InitProfilesTable(context.Background(), writeDB); err != nil {
		t.Fatalf("InitProfilesTable: %v", err)
	}
	readDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open read db: %v", err)
	}
	t.Cleanup(func() { _ = readDB.Close() })
	return readDB, writeDB
}

func TestProfileValidationUniquenessAndClearing(t *testing.T) {
	ctx := context.Background()
	readDB, writeDB := setupProfilesTestDB(t)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	// Invalid display handles.
	invalidDisplays := []string{
		"ab",                        // too short (<3)
		"abcdefghijklmnopqrstuvwxy", // too long (>24)
		".leadingdot",               // starts with non-alnum
		"-leadingdash",
		"_leadingunder",
		"has space",
		"bad$char",
		"node-1234", // disallowed node-* prefix
		"NODE-abcd", // case-insensitive node-* prefix
		"admin",     // reserved
		"Admin",     // reserved case-insensitive
		"Malibu",    // reserved
		"official",  // reserved
		"system",    // reserved
		"root",      // reserved
		"support",   // reserved
		"moderator", // reserved
		"operator",  // reserved
	}
	for _, dh := range invalidDisplays {
		if _, err := UpsertProfile(ctx, writeDB, "prov-1", dh, "valid_x", now); !errors.Is(err, ErrInvalidProfile) {
			t.Fatalf("UpsertProfile(%q) err=%v, want ErrInvalidProfile", dh, err)
		}
	}

	// Invalid x_handles.
	invalidXs := []string{
		"too_long_handle1", // 16 chars (>15)
		"bad-dash",         // dash not allowed in X handle
		"bad.dot",
		"@@doubleat",
		"with space",
	}
	for _, xh := range invalidXs {
		if _, err := UpsertProfile(ctx, writeDB, "prov-1", "ValidRig", xh, now); !errors.Is(err, ErrInvalidProfile) {
			t.Fatalf("UpsertProfile x=%q err=%v, want ErrInvalidProfile", xh, err)
		}
	}

	// Valid upsert trims display_handle and strips leading @ from x_handle.
	p1, err := UpsertProfile(ctx, writeDB, "prov-1", "  Alpha.Rig_01  ", " @alpha_x ", now)
	if err != nil {
		t.Fatalf("UpsertProfile prov-1: %v", err)
	}
	if p1.DisplayHandle != "Alpha.Rig_01" || p1.XHandle != "alpha_x" {
		t.Fatalf("unexpected normalized profile: %+v", p1)
	}

	// Case-insensitive uniqueness across providers.
	if _, err := UpsertProfile(ctx, writeDB, "prov-2", "alpha.rig_01", "beta_x", now); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("duplicate case-insensitive handle err=%v, want ErrHandleTaken", err)
	}

	// Updating own handle (even changing case) succeeds.
	p1Updated, err := UpsertProfile(ctx, writeDB, "prov-1", "alpha.rig_01", "", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("own update err=%v", err)
	}
	if p1Updated.DisplayHandle != "alpha.rig_01" || p1Updated.XHandle != "" {
		t.Fatalf("unexpected own update result: %+v", p1Updated)
	}

	// Clearing display_handle frees it for another provider and allows multiple empty handles.
	if _, err := UpsertProfile(ctx, writeDB, "prov-1", "", "", now.Add(2*time.Minute)); err != nil {
		t.Fatalf("clear prov-1 err=%v", err)
	}
	if _, err := UpsertProfile(ctx, writeDB, "prov-3", "", "", now.Add(2*time.Minute)); err != nil {
		t.Fatalf("empty prov-3 err=%v (partial index must allow multiple empty handles)", err)
	}
	if _, err := UpsertProfile(ctx, writeDB, "prov-2", "alpha.rig_01", "beta_x", now.Add(3*time.Minute)); err != nil {
		t.Fatalf("prov-2 claim after prov-1 cleared err=%v", err)
	}

	all, err := LoadProfiles(ctx, readDB)
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if all["prov-2"].DisplayHandle != "alpha.rig_01" || all["prov-1"].DisplayHandle != "" {
		t.Fatalf("unexpected LoadProfiles result: %+v", all)
	}
}

func TestProviderProfileHTTPHandlerAuthAndErrors(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "profile_http.db")
	store, err := auth.OpenStore(dbPath)
	if err != nil {
		t.Fatalf("auth.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	_, tokenA, err := store.IssueToken(ctx, "prov-a", "node-a")
	if err != nil {
		t.Fatalf("IssueToken A: %v", err)
	}
	_, tokenB, err := store.IssueToken(ctx, "prov-b", "node-b")
	if err != nil {
		t.Fatalf("IssueToken B: %v", err)
	}
	portalMint, err := store.MintPortalReadSession(ctx, "prov-a", "https://portal.malibu.tech", time.Now().UTC())
	if err != nil {
		t.Fatalf("MintPortalReadSession: %v", err)
	}

	writeDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open writeDB: %v", err)
	}
	t.Cleanup(func() { _ = writeDB.Close() })
	if err := InitProfilesTable(ctx, writeDB); err != nil {
		t.Fatalf("InitProfilesTable: %v", err)
	}
	readDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open readDB: %v", err)
	}
	t.Cleanup(func() { _ = readDB.Close() })

	h := NewProviderProfileHandler(readDB, writeDB, store)

	// Unauthenticated -> 401.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/provider/profile", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET status=%d, want 401", rec.Code)
	}

	// Unsupported method -> 405.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/provider/profile", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d, want 405", rec.Code)
	}

	// Initial GET with portal session -> 200 empty profile.
	reqGet := httptest.NewRequest(http.MethodGet, "/v1/provider/profile", nil)
	reqGet.Header.Set("Authorization", "Bearer "+portalMint.Token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqGet)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("initial GET status=%d cc=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	var got ProviderProfile
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	if got.ProviderID != "prov-a" || got.DisplayHandle != "" || got.XHandle != "" {
		t.Fatalf("unexpected initial GET profile: %+v", got)
	}

	// PUT via provider token -> 200.
	reqPut := httptest.NewRequest(http.MethodPut, "/v1/provider/profile", bytes.NewBufferString(`{"display_handle":"M4Studio","x_handle":"@m4studio_ai"}`))
	reqPut.Header.Set("Authorization", "Bearer "+tokenA)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqPut)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET via portal session sees persisted update.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqGet)
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode GET after PUT: %v", err)
	}
	if got.DisplayHandle != "M4Studio" || got.XHandle != "m4studio_ai" {
		t.Fatalf("expected updated profile, got %+v", got)
	}

	// Duplicate handle by provider B -> 409 Conflict.
	reqConflict := httptest.NewRequest(http.MethodPut, "/v1/provider/profile", bytes.NewBufferString(`{"display_handle":"m4studio","x_handle":""}`))
	reqConflict.Header.Set("Authorization", "Bearer "+tokenB)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqConflict)
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict PUT status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}

	// Reserved name -> 400 Bad Request.
	reqInvalid := httptest.NewRequest(http.MethodPut, "/v1/provider/profile", bytes.NewBufferString(`{"display_handle":"admin","x_handle":""}`))
	reqInvalid.Header.Set("Authorization", "Bearer "+tokenB)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqInvalid)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid PUT status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Trailing JSON -> 400 Bad Request.
	reqTrailing := httptest.NewRequest(http.MethodPut, "/v1/provider/profile", bytes.NewBufferString(`{"display_handle":"ValidOne","x_handle":""}{"extra":1}`))
	reqTrailing.Header.Set("Authorization", "Bearer "+tokenB)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqTrailing)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON PUT status=%d, want 400", rec.Code)
	}
}

func TestLeaderboardOptInPrivacyDefault(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	readDB, writeDB := setupTestDB(t)

	if _, err := writeDB.Exec(`
INSERT INTO provider_tokens (id, token_hash, token_prefix, provider_id, provider_name, created_at) VALUES
  ('t1', 'h1', 'p1', 'prov_opted', 'SecretHostName1', '2026-12-01T00:00:00Z'),
  ('t2', 'h2', 'p2', 'prov_unopted', 'SecretHostName2', '2026-12-01T01:00:00Z')`); err != nil {
		t.Fatalf("seed tokens: %v", err)
	}
	if _, err := UpsertProfile(context.Background(), writeDB, "prov_opted", "OptedNode", "@opted_x", now); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	payload, err := Compute(context.Background(), Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		LivePool: &stubPool{providers: []pool.Provider{
			{
				ProviderID:              "prov_opted",
				Hostname:                "SecretHostName1",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 64,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 max",
				ThroughputTPSSinceLast:  50,
			},
			{
				ProviderID:              "prov_unopted",
				Hostname:                "SecretHostName2",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 64,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 max",
				ThroughputTPSSinceLast:  40,
			},
		}},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}

	byHandle := map[string]LeaderboardNode{}
	for _, n := range payload.Nodes {
		byHandle[n.Handle] = n
	}
	opted := byHandle[PseudonymizeNodeHandle("prov_opted")]
	if opted.DisplayHandle != "OptedNode" || opted.XHandle != "opted_x" {
		t.Fatalf("expected opted handles, got %+v", opted)
	}
	unopted := byHandle[PseudonymizeNodeHandle("prov_unopted")]
	if unopted.DisplayHandle != "" || unopted.XHandle != "" {
		t.Fatalf("expected unopted node to have empty display/x handle, got %+v", unopted)
	}
	raw, _ := json.Marshal(payload)
	if bytes.Contains(raw, []byte("SecretHostName")) || bytes.Contains(raw, []byte("prov_unopted")) || bytes.Contains(raw, []byte("prov_opted")) {
		t.Fatalf("public payload leaked unopted identity: %s", string(raw))
	}
}
