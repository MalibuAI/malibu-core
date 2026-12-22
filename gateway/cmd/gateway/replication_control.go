package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
)

const (
	standbyPromoteTimeout     = 5 * time.Minute
	maxStandbyControlBodySize = 4096
)

// ErrExistingDBRequired is returned when MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB=true
// and the configured primary database path does not already contain a non-empty
// regular file.
var ErrExistingDBRequired = errors.New("existing non-empty database file required")

func resolveRequireExistingDB(getenv func(string) string) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(getenv(envRequireExistingDB)))
	switch raw {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, fmt.Errorf("%s %q: must be true, false, 1, or 0", envRequireExistingDB, raw)
	}
}

func checkRequireExistingDB(dbPath string) error {
	if strings.TrimSpace(dbPath) == "" {
		return fmt.Errorf("%w: storage.db_path is empty", ErrExistingDBRequired)
	}
	fi, err := os.Lstat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s does not exist", ErrExistingDBRequired, dbPath)
		}
		return fmt.Errorf("stat %s: %w", dbPath, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrExistingDBRequired, dbPath)
	}
	if fi.Size() == 0 {
		return fmt.Errorf("%w: %s is empty", ErrExistingDBRequired, dbPath)
	}
	return nil
}

// operatorBearerAuthorized mirrors router's constant-time bearer verification
// without modifying router/auth_helpers.go (modeled by buyer-auth drift lock).
func operatorBearerAuthorized(h http.Header, expectedKey string) bool {
	if strings.TrimSpace(expectedKey) == "" {
		return false
	}
	values := h.Values("Authorization")
	if len(values) == 0 {
		return false
	}
	var nonEmpty []string
	for _, raw := range values {
		if strings.TrimSpace(raw) != "" {
			nonEmpty = append(nonEmpty, raw)
		}
	}
	if len(values) > 1 || len(nonEmpty) != 1 {
		return false
	}
	raw := strings.TrimSpace(nonEmpty[0])
	if len(raw) < len("Bearer ")+1 {
		return false
	}
	if !strings.EqualFold(raw[:7], "Bearer ") {
		return false
	}
	token := raw[7:]
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expectedKey)) == 1
}

func writeControlJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeControlError(w http.ResponseWriter, code int, errCode, message string) {
	writeControlJSON(w, code, map[string]any{
		"ok": false,
		"error": map[string]any{
			"type":    "replication_control_error",
			"code":    errCode,
			"message": message,
		},
	})
}

type standbyPromoteRequest struct {
	DryRun        bool   `json:"dry_run"`
	SyncFinal     *bool  `json:"sync_final,omitempty"`
	MinGeneration uint64 `json:"min_generation,omitempty"`
}

type standbyPromoteResponse struct {
	OK              bool                             `json:"ok"`
	DryRun          bool                             `json:"dry_run"`
	Promoted        bool                             `json:"promoted"`
	AlreadyPromoted bool                             `json:"already_promoted,omitempty"`
	SyncFinal       *syncFinalSummary                `json:"sync_final,omitempty"`
	Databases       map[string]replica.PromoteResult `json:"databases"`
	Report          *replica.PromoteBatchReport      `json:"report,omitempty"`
}

type standbyStatusResponse struct {
	standbyReadyzResponse
	OK             bool `json:"ok"`
	Promoted       bool `json:"promoted"`
	FollowerPaused bool `json:"follower_paused"`
	FollowerHalted bool `json:"follower_halted"`
}

type standbyController struct {
	repl        replicationOptions
	dbs         map[string]string
	operatorKey string
	status      *standbyStatus

	opMu       sync.Mutex
	passMu     sync.Mutex
	cancelMu   sync.Mutex
	passCancel context.CancelFunc

	pauseReq  atomic.Bool
	halted    atomic.Bool
	promoted  atomic.Bool
	unpauseCh chan struct{}

	cachedMu   sync.Mutex
	cachedResp *standbyPromoteResponse
}

func newStandbyController(repl replicationOptions, dbs map[string]string, operatorKey string, status *standbyStatus) *standbyController {
	return &standbyController{
		repl:        repl,
		dbs:         dbs,
		operatorKey: operatorKey,
		status:      status,
		unpauseCh:   make(chan struct{}, 1),
	}
}

func (c *standbyController) setPassCancel(fn context.CancelFunc) {
	c.cancelMu.Lock()
	c.passCancel = fn
	c.cancelMu.Unlock()
}

func (c *standbyController) cancelActivePass() {
	c.cancelMu.Lock()
	fn := c.passCancel
	c.cancelMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *standbyController) signalUnpause() {
	select {
	case c.unpauseCh <- struct{}{}:
	default:
	}
}

func (c *standbyController) handler() http.Handler {
	base := c.status.handler()
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/replication/status", c.handleStatus)
	mux.HandleFunc("/admin/replication/promote", c.handlePromote)
	mux.Handle("/", base)
	return mux
}

func (c *standbyController) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !operatorBearerAuthorized(r.Header, c.operatorKey) {
		writeControlError(w, http.StatusUnauthorized, "invalid_operator_token", "Invalid operator token")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeControlError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	resp := standbyStatusResponse{
		standbyReadyzResponse: c.status.readyzPayload(time.Now().UTC()),
		OK:                    true,
		Promoted:              c.promoted.Load(),
		FollowerPaused:        c.pauseReq.Load(),
		FollowerHalted:        c.halted.Load(),
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (c *standbyController) handlePromote(w http.ResponseWriter, r *http.Request) {
	if !operatorBearerAuthorized(r.Header, c.operatorKey) {
		writeControlError(w, http.StatusUnauthorized, "invalid_operator_token", "Invalid operator token")
		return
	}
	if r.Method != http.MethodPost {
		writeControlError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	var req standbyPromoteRequest
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStandbyControlBodySize))
		dec.DisallowUnknownFields()
		err := dec.Decode(&req)
		if err != nil && !errors.Is(err, io.EOF) {
			writeControlError(w, http.StatusBadRequest, "invalid_json", "Invalid promote request body")
			return
		}
		if err == nil {
			if extraErr := dec.Decode(&struct{}{}); !errors.Is(extraErr, io.EOF) {
				writeControlError(w, http.StatusBadRequest, "invalid_json", "Invalid promote request body")
				return
			}
		}
	}
	if req.MinGeneration >= math.MaxUint64 {
		writeControlError(w, http.StatusBadRequest, "invalid_min_generation", "min_generation must be less than math.MaxUint64")
		return
	}
	syncFinal := true
	if req.SyncFinal != nil {
		syncFinal = *req.SyncFinal
	}

	if !c.opMu.TryLock() {
		writeControlError(w, http.StatusConflict, "promote_in_progress", "Another standby promote operation is already running")
		return
	}
	defer c.opMu.Unlock()

	if c.promoted.Load() {
		if req.DryRun {
			writeControlError(w, http.StatusConflict, "already_promoted", "Standby has already been promoted")
			return
		}
		c.cachedMu.Lock()
		cached := c.cachedResp
		c.cachedMu.Unlock()
		if cached == nil {
			writeControlError(w, http.StatusConflict, "already_promoted", "Standby has already been promoted")
			return
		}
		for name, dbRes := range cached.Databases {
			if req.MinGeneration > 0 && dbRes.Identity.Generation < req.MinGeneration {
				writeControlError(w, http.StatusConflict, "already_promoted_generation_mismatch",
					fmt.Sprintf("Promoted database %s generation %d is below requested min_generation %d", name, dbRes.Identity.Generation, req.MinGeneration))
				return
			}
		}
		out := *cached
		out.AlreadyPromoted = true
		writeControlJSON(w, http.StatusOK, out)
		return
	}

	// Pause the follower loop cleanly between passes so sync-final and promote
	// hold exclusive access without racing an automatic background pass.
	c.pauseReq.Store(true)
	c.cancelActivePass()
	c.passMu.Lock()
	keepHalted := c.halted.Load()
	defer func() {
		if !keepHalted {
			c.pauseReq.Store(false)
			c.signalUnpause()
		}
		c.passMu.Unlock()
	}()

	// If a previous promote committed partially (halted && !promoted), refuse
	// sync-final (which would overwrite a partially promoted DB) and only allow
	// dry-run or promote retry with sync_final=false to finish cleanup.
	if keepHalted && syncFinal {
		writeControlError(w, http.StatusConflict, "follower_halted_partial_promote",
			"Standby follower is halted after a partial promotion; retry promote with sync_final=false to complete cleanup")
		return
	}

	promoteCtx, cancel := context.WithTimeout(r.Context(), standbyPromoteTimeout)
	defer cancel()

	var errBuf bytes.Buffer
	var syncSummary *syncFinalSummary
	if syncFinal {
		ss, err := runSyncFinalCore(promoteCtx, c.repl, c.dbs, &errBuf)
		if err != nil {
			msg := strings.TrimSpace(err.Error())
			if tail := lastNonEmptyLine(errBuf.String()); tail != "" {
				msg = tail
			}
			slog.Warn("standby HTTP promote: sync-final failed", "dry_run", req.DryRun, "error", msg)
			writeControlError(w, http.StatusConflict, "sync_final_failed", msg)
			return
		}
		syncSummary = &ss
	}

	errBuf.Reset()
	promSummary, err := runPromoteDBsCore(promoteCtx, c.dbs, c.repl.CaddyDataDir, req.DryRun, req.MinGeneration, &errBuf)
	if err != nil {
		slog.Error("standby HTTP promote failed", "dry_run", req.DryRun, "error", err)
		if !req.DryRun && promSummary.Report != nil && len(promSummary.Report.Promoted) > 0 {
			// Keep follower permanently halted so it can never write over a
			// partially promoted database.
			c.halted.Store(true)
			keepHalted = true
			writeControlJSON(w, http.StatusInternalServerError, standbyPromoteResponse{
				OK:        false,
				DryRun:    false,
				Promoted:  false,
				SyncFinal: syncSummary,
				Databases: promSummary.Databases,
				Report:    promSummary.Report,
			})
			return
		}
		writeControlError(w, http.StatusConflict, "promote_failed", err.Error())
		return
	}

	resp := standbyPromoteResponse{
		OK:        true,
		DryRun:    req.DryRun,
		Promoted:  !req.DryRun,
		SyncFinal: syncSummary,
		Databases: promSummary.Databases,
	}
	if !req.DryRun {
		c.promoted.Store(true)
		c.halted.Store(true)
		keepHalted = true
		c.cachedMu.Lock()
		copied := resp
		c.cachedResp = &copied
		c.cachedMu.Unlock()
		slog.Info("standby HTTP promote complete; follower permanently halted", "databases", len(promSummary.Databases))
	}
	writeControlJSON(w, http.StatusOK, resp)
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			if len(t) > 512 {
				return t[:512]
			}
			return t
		}
	}
	return ""
}

// wipeDemotedPrimaryDBs removes primary SQLite files and replica sidecars for
// the given absolute database paths after a fenced, drained primary has closed
// its handles. It never follows symlinks, never removes directories, and leaves
// caddy-data and settlement-journal untouched.
func wipeDemotedPrimaryDBs(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, errors.New("no database paths configured for demote-reset")
	}
	seen := make(map[string]struct{}, len(paths))
	dirs := make(map[string]struct{}, len(paths))
	var removed []string

	removeRegular := func(target string) error {
		fi, err := os.Lstat(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("stat %s: %w", target, err)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing to remove non-regular path %s", target)
		}
		if err := os.Remove(target); err != nil {
			return fmt.Errorf("remove %s: %w", target, err)
		}
		removed = append(removed, target)
		return nil
	}

	for _, dbPath := range paths {
		if !filepath.IsAbs(dbPath) {
			return removed, fmt.Errorf("database path must be absolute: %s", dbPath)
		}
		clean := filepath.Clean(dbPath)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		dir := filepath.Dir(clean)
		base := filepath.Base(clean)
		dirs[dir] = struct{}{}

		targets := []string{
			clean,
			clean + "-wal",
			clean + "-shm",
			clean + "-journal",
			clean + replica.IdentitySuffix,
			clean + replica.MarkerSuffix,
			clean + replica.UnverifiedSuffix,
			clean + replica.MarkerSuffix + ".lock",
		}
		for _, target := range targets {
			if err := removeRegular(target); err != nil {
				return removed, err
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return removed, fmt.Errorf("read dir %s: %w", dir, err)
		}
		tmpPrefix := base + ".replica"
		for _, ent := range entries {
			name := ent.Name()
			if strings.HasPrefix(name, tmpPrefix) && strings.Contains(name, ".tmp-") {
				if err := removeRegular(filepath.Join(dir, name)); err != nil {
					return removed, err
				}
			}
		}
	}
	for dir := range dirs {
		d, err := os.Open(dir)
		if err != nil {
			return removed, fmt.Errorf("open dir %s for sync: %w", dir, err)
		}
		syncErr := d.Sync()
		_ = d.Close()
		if syncErr != nil {
			return removed, fmt.Errorf("fsync dir %s: %w", dir, syncErr)
		}
	}
	return removed, nil
}
