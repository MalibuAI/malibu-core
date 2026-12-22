package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestResolveRequireExistingDB(t *testing.T) {
	cases := []struct {
		val     string
		want    bool
		wantErr bool
	}{
		{"", false, false},
		{"false", false, false},
		{"FALSE", false, false},
		{"0", false, false},
		{"true", true, false},
		{" TRUE ", true, false},
		{"1", true, false},
		{"yes", false, true},
		{"on", false, true},
	}
	for _, tc := range cases {
		got, err := resolveRequireExistingDB(func(k string) string {
			if k == envRequireExistingDB {
				return tc.val
			}
			return ""
		})
		if tc.wantErr {
			if err == nil {
				t.Fatalf("val=%q expected error, got nil", tc.val)
			}
			continue
		}
		if err != nil {
			t.Fatalf("val=%q unexpected error: %v", tc.val, err)
		}
		if got != tc.want {
			t.Fatalf("val=%q got %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestCheckRequireExistingDB(t *testing.T) {
	dir := t.TempDir()

	if err := checkRequireExistingDB(""); !errors.Is(err, ErrExistingDBRequired) {
		t.Fatalf("empty path: got %v, want ErrExistingDBRequired", err)
	}
	missing := filepath.Join(dir, "missing.db")
	if err := checkRequireExistingDB(missing); !errors.Is(err, ErrExistingDBRequired) {
		t.Fatalf("missing file: got %v, want ErrExistingDBRequired", err)
	}
	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkRequireExistingDB(empty); !errors.Is(err, ErrExistingDBRequired) {
		t.Fatalf("empty file: got %v, want ErrExistingDBRequired", err)
	}
	subDir := filepath.Join(dir, "dir.db")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkRequireExistingDB(subDir); !errors.Is(err, ErrExistingDBRequired) {
		t.Fatalf("directory: got %v, want ErrExistingDBRequired", err)
	}
	realDB := filepath.Join(dir, "real.db")
	validHeader := append([]byte(sqliteMagicHeader), make([]byte, sqliteHeaderSize-len(sqliteMagicHeader))...)
	if err := os.WriteFile(realDB, validHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	badMagic := filepath.Join(dir, "badmagic.db")
	if err := os.WriteFile(badMagic, make([]byte, sqliteHeaderSize), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkRequireExistingDB(badMagic); !errors.Is(err, ErrExistingDBRequired) {
		t.Fatalf("bad magic header: got %v, want ErrExistingDBRequired", err)
	}
	shortDB := filepath.Join(dir, "short.db")
	if err := os.WriteFile(shortDB, []byte(sqliteMagicHeader), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkRequireExistingDB(shortDB); !errors.Is(err, ErrExistingDBRequired) {
		t.Fatalf("truncated file: got %v, want ErrExistingDBRequired", err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(realDB, link); err != nil {
		t.Fatal(err)
	}
	if err := checkRequireExistingDB(link); !errors.Is(err, ErrExistingDBRequired) {
		t.Fatalf("symlink: got %v, want ErrExistingDBRequired", err)
	}
	if err := checkRequireExistingDB(realDB); err != nil {
		t.Fatalf("valid regular non-empty file: unexpected error %v", err)
	}
}

func TestOperatorBearerAuthorized(t *testing.T) {
	h := func(vals ...string) http.Header {
		hdr := http.Header{}
		for _, v := range vals {
			hdr.Add("Authorization", v)
		}
		return hdr
	}
	if operatorBearerAuthorized(h("Bearer secret"), "") {
		t.Fatal("empty expectedKey must fail closed")
	}
	if operatorBearerAuthorized(h(), "secret") {
		t.Fatal("missing Authorization header must fail")
	}
	if operatorBearerAuthorized(h("Basic secret"), "secret") {
		t.Fatal("non-Bearer scheme must fail")
	}
	if operatorBearerAuthorized(h("Bearer secret", "Bearer other"), "secret") {
		t.Fatal("duplicate Authorization headers must fail")
	}
	if operatorBearerAuthorized(h("Bearer secret extra"), "secret") {
		t.Fatal("extra whitespace token must fail")
	}
	if operatorBearerAuthorized(h("Bearer wrong"), "secret") {
		t.Fatal("wrong token must fail")
	}
	if !operatorBearerAuthorized(h("Bearer secret"), "secret") {
		t.Fatal("valid bearer token must pass")
	}
	if !operatorBearerAuthorized(h("bearer secret"), "secret") {
		t.Fatal("case-insensitive Bearer scheme must pass")
	}
}

func TestStandbyHTTPControlPromoteAndAuth(t *testing.T) {
	dir := t.TempDir()
	primaryDB := filepath.Join(dir, "primary.db")
	standbyDB := filepath.Join(dir, "standby.db")
	store, err := sqlite.Open(context.Background(), primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	src, err := startSource("gateway", primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetFenced(true)

	seed := make([]byte, replica.SeedBytes)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	id, err := replica.NewPeerIdentity(seed)
	if err != nil {
		t.Fatal(err)
	}
	peerSrv := httptest.NewUnstartedServer(replica.Handler(
		map[string]*replica.Source{"gateway": src},
		replica.HandlerOptions{
			Configured: []string{"gateway"},
			StatusFunc: func() replica.PeerStatus {
				return replica.PeerStatus{
					Fenced:         true,
					InFlight:       0,
					JournalPending: 0,
					Generations:    map[string]string{"gateway": src.Identity().String()},
				}
			},
		},
	))
	peerSrv.TLS = id.ServerTLS()
	peerSrv.StartTLS()
	t.Cleanup(peerSrv.Close)

	opts := replicationOptions{
		Role:     roleStandby,
		PeerURL:  peerSrv.URL,
		Seed:     seed,
		Interval: 30 * time.Second,
	}
	dbs := map[string]string{"gateway": standbyDB}
	status := newStandbyStatus([]string{"gateway"}, false, "test")
	ctrl := newStandbyController(opts, dbs, "op-token", status)
	h := ctrl.handler()

	// Auth failure on status and promote.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/admin/replication/status"},
		{http.MethodPost, "/admin/replication/promote"},
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth = %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	// Internal /readyz stays 503.
	rz := httptest.NewRecorder()
	h.ServeHTTP(rz, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rz.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d, want 503", rz.Code)
	}

	// Authenticated status returns 200.
	stReq := httptest.NewRequest(http.MethodGet, "/admin/replication/status", nil)
	stReq.Header.Set("Authorization", "Bearer op-token")
	stRR := httptest.NewRecorder()
	h.ServeHTTP(stRR, stReq)
	if stRR.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", stRR.Code, stRR.Body.String())
	}

	// Bad JSON / unknown field rejected with 400.
	badReq := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"unknown":true}`))
	badReq.Header.Set("Authorization", "Bearer op-token")
	badRR := httptest.NewRecorder()
	h.ServeHTTP(badRR, badReq)
	if badRR.Code != http.StatusBadRequest {
		t.Fatalf("unknown field promote = %d, want 400", badRR.Code)
	}

	// Dry-run promote syncs and checks without promoting or halting follower.
	dryReq := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":true,"sync_final":true}`))
	dryReq.Header.Set("Authorization", "Bearer op-token")
	dryRR := httptest.NewRecorder()
	h.ServeHTTP(dryRR, dryReq)
	if dryRR.Code != http.StatusOK {
		t.Fatalf("dry-run promote = %d (%s), want 200", dryRR.Code, dryRR.Body.String())
	}
	if ctrl.promoted.Load() || ctrl.halted.Load() {
		t.Fatal("dry-run promote must not mark promoted or halted")
	}

	// Real promote commits and halts follower permanently.
	liveReq := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false,"sync_final":true}`))
	liveReq.Header.Set("Authorization", "Bearer op-token")
	liveRR := httptest.NewRecorder()
	h.ServeHTTP(liveRR, liveReq)
	if liveRR.Code != http.StatusOK {
		t.Fatalf("live promote = %d (%s), want 200", liveRR.Code, liveRR.Body.String())
	}
	var promResp standbyPromoteResponse
	if err := json.Unmarshal(liveRR.Body.Bytes(), &promResp); err != nil {
		t.Fatal(err)
	}
	if !promResp.OK || !promResp.Promoted || promResp.Databases["gateway"].Identity.Generation <= src.Identity().Generation {
		t.Fatalf("unexpected promote response: %+v", promResp)
	}
	if !ctrl.promoted.Load() || !ctrl.halted.Load() {
		t.Fatal("live promote must mark promoted and halted")
	}

	// Idempotent retry succeeds with already_promoted=true.
	retryReq := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false}`))
	retryReq.Header.Set("Authorization", "Bearer op-token")
	retryRR := httptest.NewRecorder()
	h.ServeHTTP(retryRR, retryReq)
	if retryRR.Code != http.StatusOK {
		t.Fatalf("idempotent retry = %d (%s), want 200", retryRR.Code, retryRR.Body.String())
	}
	var retryResp standbyPromoteResponse
	if err := json.Unmarshal(retryRR.Body.Bytes(), &retryResp); err != nil {
		t.Fatal(err)
	}
	if !retryResp.AlreadyPromoted {
		t.Fatalf("expected already_promoted=true, got %+v", retryResp)
	}

	// Retry with min_generation higher than promoted fails with 409.
	hiReq := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false,"min_generation":999999}`))
	hiReq.Header.Set("Authorization", "Bearer op-token")
	hiRR := httptest.NewRecorder()
	h.ServeHTTP(hiRR, hiReq)
	if hiRR.Code != http.StatusConflict {
		t.Fatalf("high min_generation retry = %d, want 409", hiRR.Code)
	}

	// Dry-run after promotion fails with 409.
	dryAfterReq := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":true}`))
	dryAfterReq.Header.Set("Authorization", "Bearer op-token")
	dryAfterRR := httptest.NewRecorder()
	h.ServeHTTP(dryAfterRR, dryAfterReq)
	if dryAfterRR.Code != http.StatusConflict {
		t.Fatalf("dry-run after promote = %d, want 409", dryAfterRR.Code)
	}
}

func TestWipeDemotedPrimaryDBs(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gateway.db")
	for _, p := range []string{
		dbPath,
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
		dbPath + replica.IdentitySuffix,
		dbPath + replica.MarkerSuffix,
		dbPath + replica.UnverifiedSuffix,
		dbPath + replica.MarkerSuffix + ".lock",
		dbPath + ".replica-source.tmp-1234",
	} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Unrelated files (e.g. journal dir) must remain untouched.
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	removed, err := wipeDemotedPrimaryDBs([]string{dbPath})
	if err != nil {
		t.Fatalf("wipeDemotedPrimaryDBs: %v", err)
	}
	if len(removed) != 9 {
		t.Fatalf("removed %d files (%v), want 9", len(removed), removed)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("unrelated file should remain: %v", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dbPath should be removed, stat err=%v", err)
	}

	// Refuse symlink target.
	symTarget := filepath.Join(dir, "real.db")
	if err := os.WriteFile(symTarget, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symTarget, dbPath); err != nil {
		t.Fatal(err)
	}
	if _, err := wipeDemotedPrimaryDBs([]string{dbPath}); err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
}

func TestReplicaCheckCopyRefusesSourceIdentity(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gateway.db")
	if err := os.WriteFile(dbPath+replica.IdentitySuffix, []byte("id"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replica.CheckCopy(dbPath); !errors.Is(err, replica.ErrNotReplica) {
		t.Fatalf("CheckCopy with .replica-source = %v, want ErrNotReplica", err)
	}
}

func TestStandbyHTTPPromoteHaltsOnFirstDBCommitFailureAndRetriesCleanly(t *testing.T) {
	dir := t.TempDir()
	// Verify partial-promote tracking via completedDBs + sync_final=false retry.
	db1 := filepath.Join(dir, "gateway.db")
	db2 := filepath.Join(dir, "seller.db")
	for _, p := range []string{db1, db2} {
		s, err := sqlite.Open(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		src, err := startSource(filepath.Base(p), p)
		if err != nil {
			t.Fatal(err)
		}
		_ = src.Close()
		// Move .replica-source -> .replica (simulating verified standby copy).
		srcRaw, err := os.ReadFile(p + replica.IdentitySuffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(p + replica.IdentitySuffix); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p+replica.MarkerSuffix, srcRaw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Mark db1 as already promoted (as if DB1 succeeded before DB2 failed).
	if err := os.Rename(db1+replica.MarkerSuffix, db1+replica.IdentitySuffix); err != nil {
		t.Fatal(err)
	}
	db1ID, known, err := replica.ReadSourceIdentity(db1)
	if err != nil || !known {
		t.Fatalf("ReadSourceIdentity(db1) = (%v, %v), want known identity", known, err)
	}
	opts := replicationOptions{Role: roleStandby, PeerURL: "https://127.0.0.1:1"}
	dbs := map[string]string{"gateway": db1, "seller": db2}
	ctrl := newStandbyController(opts, dbs, "op-token", newStandbyStatus([]string{"gateway", "seller"}, false, "test"))
	ctrl.halted.Store(true)
	ctrl.completedDBs["gateway"] = replica.PromoteResult{
		DBPath:   db1,
		Identity: db1ID,
	}

	h := ctrl.handler()
	// sync_final=true must be refused while halted.
	r1 := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false,"sync_final":true}`))
	r1.Header.Set("Authorization", "Bearer op-token")
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, r1)
	if rr1.Code != http.StatusConflict {
		t.Fatalf("halted sync_final=true = %d (%s), want 409", rr1.Code, rr1.Body.String())
	}
	// sync_final=false skips already-promoted db1 and finishes db2 cleanly.
	r2 := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false,"sync_final":false}`))
	r2.Header.Set("Authorization", "Bearer op-token")
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, r2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("halted sync_final=false retry = %d (%s), want 200", rr2.Code, rr2.Body.String())
	}
	if !ctrl.promoted.Load() {
		t.Fatal("expected promoted=true after retry")
	}
}
