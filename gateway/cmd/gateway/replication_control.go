package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
)

const (
	// Strict sequential budget: pause(30s) + sync(180s) + commit(60s) = 270s,
	// under SetWriteDeadline (300s) and gateway-roll.sh curl --max-time (330s).
	standbyPauseTimeout       = 30 * time.Second
	standbyPromoteTimeout     = 3 * time.Minute
	standbyCommitTimeout      = 1 * time.Minute
	maxStandbyControlBodySize = 4096
	sqliteHeaderSize          = 100
	sqliteMagicHeader         = "SQLite format 3\x00"
)

// ErrExistingDBRequired is returned when MACPROVIDER_GATEWAY_REQUIRE_EXISTING_DB=true
// and a configured database path does not already contain a valid non-empty
// regular SQLite file.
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
		return fmt.Errorf("%w: database path is empty", ErrExistingDBRequired)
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
	if fi.Size() < sqliteHeaderSize {
		return fmt.Errorf("%w: %s is empty or truncated (%d bytes)", ErrExistingDBRequired, dbPath, fi.Size())
	}
	f, err := os.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", dbPath, err)
	}
	var header [len(sqliteMagicHeader)]byte
	_, rerr := io.ReadFull(f, header[:])
	_ = f.Close()
	if rerr != nil {
		return fmt.Errorf("%w: read header of %s: %v", ErrExistingDBRequired, dbPath, rerr)
	}
	if string(header[:]) != sqliteMagicHeader {
		return fmt.Errorf("%w: %s does not have a valid SQLite header", ErrExistingDBRequired, dbPath)
	}
	return nil
}

// operatorBearerAuthorized compares the bearer in constant time, like the
// router's check: both sides are hashed with SHA-256 and compared with
// hmac.Equal. Unlike the router's, it also refuses a request that carries
// more than one Authorization header. An empty expected key never authorizes.
func operatorBearerAuthorized(h http.Header, expectedKey string) bool {
	expected := strings.TrimSpace(expectedKey)
	if expected == "" {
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
	gotSum := sha256.Sum256([]byte(token))
	wantSum := sha256.Sum256([]byte(expected))
	return hmac.Equal(gotSum[:], wantSum[:])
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
	// AutomaticRole: after a promotion this process goes on as the primary.
	AutomaticRole bool `json:"automatic_role"`
	// RetiredSellerFiles is left out when there is no retired seller database.
	RetiredSellerFiles *[]string `json:"retired_seller_files,omitempty"`
}

// standbyControlKeys are the bearer keys of the standby control routes.
type standbyControlKeys struct {
	// Replication authorizes promote and status (admin.replication_key).
	Replication string
	// Read authorizes status only (admin.read_key).
	Read string
	// Operator authorizes status only (admin.operator_key).
	Operator string
	// Legacy authorizes both routes: coordinator.operator_key while
	// admin.accept_legacy_operator_key is on, empty otherwise.
	Legacy string
}

func (k standbyControlKeys) any() bool {
	for _, v := range []string{k.Replication, k.Read, k.Operator, k.Legacy} {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// promoteAuthorized reports whether the bearer may promote. Every candidate
// is compared, with no early return.
func (k standbyControlKeys) promoteAuthorized(h http.Header) bool {
	replication := operatorBearerAuthorized(h, k.Replication)
	legacy := operatorBearerAuthorized(h, k.Legacy)
	return replication || legacy
}

// statusAuthorized reports whether the bearer may read the standby status.
func (k standbyControlKeys) statusAuthorized(h http.Header) bool {
	read := operatorBearerAuthorized(h, k.Read)
	operator := operatorBearerAuthorized(h, k.Operator)
	promote := k.promoteAuthorized(h)
	return read || operator || promote
}

// standbyControlKeysFromConfig maps the gateway's operator keys onto the
// standby control routes.
func standbyControlKeysFromConfig(cfg *config.Config) standbyControlKeys {
	keys := standbyControlKeys{
		Replication: cfg.Admin.ReplicationKey,
		Read:        cfg.Admin.ReadKey,
		Operator:    cfg.Admin.OperatorKey,
	}
	if cfg.Admin.LegacyOperatorKeyAccepted() {
		keys.Legacy = cfg.Coordinator.OperatorKey
	}
	return keys
}

type standbyController struct {
	repl   replicationOptions
	dbs    map[string]string
	keys   standbyControlKeys
	status *standbyStatus

	opMu    sync.Mutex
	passSem chan struct{}
	// followers are the standby loop's, by database. Set before the control
	// listener starts; used only while holding passSem.
	followers map[string]*replica.Follower
	// journal is the settlement journal mirror, nil when
	// envJournalReplication is off. Set before the control listener starts.
	journal *standbyJournal
	// adoptPeerGone and adoptArchives are what the first attempt of a
	// promotion found for the journal adoption (journal_adopt.go): whether
	// recordPromotion wrote PeerGone, and the mirror archives before the
	// final pull. adoptStaleDir: the mirror directory a promote attempt found
	// carrying an adoption marker before it committed. Under opMu.
	adoptPeerGone bool
	adoptArchives *int
	adoptStaleDir os.FileInfo
	cancelMu      sync.Mutex
	passCancel    context.CancelFunc

	pauseReq  atomic.Bool
	halted    atomic.Bool
	promoted  atomic.Bool
	unpauseCh chan struct{}
	// haltedCh closes when the follower halts for good, promotedCh once every
	// database is promoted. Both under opMu.
	haltedCh   chan struct{}
	promotedCh chan struct{}

	cachedMu       sync.Mutex
	cachedResp     *standbyPromoteResponse
	completedDBs   map[string]replica.PromoteResult
	dirSyncPending map[string]bool
}

// newStandbyController builds a controller whose single key authorizes both
// control routes.
func newStandbyController(repl replicationOptions, dbs map[string]string, operatorKey string, status *standbyStatus) *standbyController {
	return newStandbyControllerWithKeys(repl, dbs, standbyControlKeys{Legacy: operatorKey}, status)
}

func newStandbyControllerWithKeys(repl replicationOptions, dbs map[string]string, keys standbyControlKeys, status *standbyStatus) *standbyController {
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	return &standbyController{
		repl:           repl,
		dbs:            dbs,
		keys:           keys,
		status:         status,
		passSem:        sem,
		followers:      make(map[string]*replica.Follower),
		unpauseCh:      make(chan struct{}, 1),
		haltedCh:       make(chan struct{}),
		promotedCh:     make(chan struct{}),
		completedDBs:   make(map[string]replica.PromoteResult),
		dirSyncPending: make(map[string]bool),
	}
}

// halt stops the follower for good. The caller holds opMu, or is the only
// user of the controller.
func (c *standbyController) halt() {
	if !c.halted.Swap(true) {
		close(c.haltedCh)
	}
}

// resumePartialPromote loads a promotion that an earlier process of an
// automatic role left half done: the promoted databases are never followed
// again, and a promote with sync_final=false finishes the others.
func (c *standbyController) resumePartialPromote() error {
	partial := false
	for name, dbPath := range c.dbs {
		source, err := fileExists(dbPath + replica.IdentitySuffix)
		if err != nil {
			return err
		}
		if !source {
			continue
		}
		partial = true
		marker, err := fileExists(dbPath + replica.MarkerSuffix)
		if err != nil {
			return err
		}
		if marker {
			continue // the promotion itself completes this state
		}
		id, known, err := replica.ReadSourceIdentity(dbPath)
		if err != nil || !known {
			return fmt.Errorf("%s: unreadable source identity (%v)", name, err)
		}
		c.completedDBs[name] = replica.PromoteResult{
			DBPath: dbPath, Identity: id, IDHex: hex.EncodeToString(id.ID[:]), Recovered: true,
		}
	}
	if partial {
		slog.Error("replication standby: an earlier promotion is half done; not following. Retry promote with sync_final=false")
		c.halt()
	}
	return nil
}

func (c *standbyController) acquirePass(ctx context.Context) error {
	select {
	case <-c.passSem:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *standbyController) releasePass() {
	select {
	case c.passSem <- struct{}{}:
	default:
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

// signalUnpause wakes the database loop and the journal mirror loop after
// pauseReq was cleared.
func (c *standbyController) signalUnpause() {
	select {
	case c.unpauseCh <- struct{}{}:
	default:
	}
	if c.journal != nil {
		c.journal.signalUnpause()
	}
}

func (c *standbyController) handler() http.Handler {
	base := c.status.handler()
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/replication/status", c.handleStatus)
	mux.HandleFunc("/admin/replication/promote", c.handlePromote)
	mux.HandleFunc(router.FrontDoorPath, serveClosedFrontDoor)
	mux.Handle("/", base)
	return mux
}

func (c *standbyController) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !c.keys.statusAuthorized(r.Header) {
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
		AutomaticRole:         c.repl.Auto,
		RetiredSellerFiles:    retiredSellerFiles(c.repl.RetiredSellerPath),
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
	if !c.keys.promoteAuthorized(r.Header) {
		writeControlError(w, http.StatusUnauthorized, "invalid_operator_token", "Invalid operator token")
		return
	}
	if r.Method != http.MethodPost {
		writeControlError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	// Extend write deadline per-request only after bearer authorization passes.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(standbyPauseTimeout + standbyPromoteTimeout + standbyCommitTimeout + 30*time.Second))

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
	// One pause budget for the database passes and the journal mirror.
	pauseDeadline := time.Now().Add(standbyPauseTimeout)
	waitCtx, waitCancel := context.WithDeadline(r.Context(), pauseDeadline)
	err := c.acquirePass(waitCtx)
	waitCancel()
	if err != nil {
		if !c.halted.Load() {
			c.pauseReq.Store(false)
			c.signalUnpause()
		}
		writeControlError(w, http.StatusConflict, "follower_pause_timeout", "Timed out waiting for active standby sync pass to pause")
		return
	}
	// The journal mirror pauses with the database passes.
	jWaitCtx, jWaitCancel := context.WithDeadline(r.Context(), pauseDeadline)
	err = c.pauseJournal(jWaitCtx)
	jWaitCancel()
	if err != nil {
		if !c.halted.Load() {
			c.pauseReq.Store(false)
			c.signalUnpause()
		}
		c.releasePass()
		writeControlError(w, http.StatusConflict, "journal_pause_timeout", "Timed out waiting for the settlement journal mirror pass to pause")
		return
	}
	keepHalted := c.halted.Load()
	defer func() {
		if !keepHalted {
			c.pauseReq.Store(false)
			c.signalUnpause()
		} else {
			// Halted for good: the journal mirror never writes again.
			c.stopJournal()
		}
		c.resumeJournal()
		c.releasePass()
	}()

	// If a previous promote entered Phase 2 and committed partially (halted &&
	// !promoted), refuse sync-final (which would overwrite a promoted DB) and
	// only allow retry with sync_final=false to finish remaining DBs.
	if keepHalted && syncFinal {
		writeControlError(w, http.StatusConflict, "follower_halted_partial_promote",
			"Standby follower is halted after a partial promotion; retry promote with sync_final=false to complete cleanup")
		return
	}

	var errBuf bytes.Buffer
	var syncSummary *syncFinalSummary
	if syncFinal {
		syncCtx, syncCancel := context.WithTimeout(r.Context(), standbyPromoteTimeout)
		ss, err := runSyncFinalCore(syncCtx, c.repl, c.dbs, c.followers, &errBuf)
		syncCancel()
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

	// Build remaining targets (skipping DBs that already completed promotion in
	// an earlier partial attempt, retrying dir fsync when pending).
	c.cachedMu.Lock()
	remaining := make(map[string]string, len(c.dbs))
	alreadyDone := make(map[string]replica.PromoteResult, len(c.completedDBs))
	pendingDirs := make(map[string]string)
	for name, dbPath := range c.dbs {
		if prev, ok := c.completedDBs[name]; ok {
			if err := verifyPromotedSourcePresent(dbPath, req.MinGeneration, prev.Identity); err != nil {
				c.cachedMu.Unlock()
				writeControlError(w, http.StatusConflict, "partial_promote_state_invalid",
					fmt.Sprintf("Previously promoted database %s failed verification: %v", name, err))
				return
			}
			if c.dirSyncPending[name] {
				pendingDirs[name] = dbPath
			}
			alreadyDone[name] = prev
			continue
		}
		remaining[name] = dbPath
	}
	c.cachedMu.Unlock()
	for name, dbPath := range pendingDirs {
		if err := replica.SyncDBDir(dbPath); err != nil {
			writeControlError(w, http.StatusInternalServerError, "promote_dir_sync_failed",
				fmt.Sprintf("Failed to fsync database directory for %s: %v", name, err))
			return
		}
		c.cachedMu.Lock()
		delete(c.dirSyncPending, name)
		c.cachedMu.Unlock()
	}

	// Detach non-dry-run Phase 2 commit from client socket cancellation so a
	// dropped TCP connection cannot split a multi-DB promotion mid-flight.
	commitParent := r.Context()
	if !req.DryRun {
		commitParent = context.WithoutCancel(r.Context())
	}
	_ = rc.SetWriteDeadline(time.Now().Add(standbyCommitTimeout + 30*time.Second))
	promoteCtx, promoteCancel := context.WithTimeout(commitParent, standbyCommitTimeout)
	defer promoteCancel()

	errBuf.Reset()
	promSummary := promoteSummary{
		OK:        true,
		DryRun:    req.DryRun,
		Databases: make(map[string]replica.PromoteResult, len(c.dbs)),
	}
	for name, prev := range alreadyDone {
		promSummary.Databases[name] = prev
	}
	if !req.DryRun {
		// Before anything commits: the new primary would adopt a stale
		// adopt.pending on its own.
		if err := c.blockStaleJournalAdoption(); err != nil {
			slog.Error("CRITICAL standby HTTP promote refused: stale journal adoption marker", "error", err)
			writeControlError(w, http.StatusConflict, "journal_adoption_marker_stuck", "The settlement journal mirror carries a stale adoption marker that could be neither blocked nor removed; make the mirror directory writable, then promote again")
			return
		}
	}
	if !req.DryRun && !keepHalted {
		// One last best-effort copy of the primary's journal (bounded; the
		// new primary adopts it only after an unplanned promotion).
		c.noteJournalArchives()
		c.finalJournalPull(r.Context())
	}
	if !req.DryRun && !syncFinal {
		c.clearJournalPlannedPromote()
	}
	if !req.DryRun && !keepHalted && c.repl.Auto {
		gone, err := recordPromotion(promoteCtx, c.repl, c.dbs[mainDatabase], syncFinal)
		if err != nil {
			slog.Error("standby HTTP promote: the owner record could not be prepared", "error", err)
			writeControlError(w, http.StatusConflict, "promote_failed", "The owner record next to the main database could not be prepared")
			return
		}
		c.adoptPeerGone = gone
	}
	if len(remaining) > 0 {
		remSummary, err := runPromoteDBsCore(promoteCtx, remaining, c.repl.CaddyDataDir, req.DryRun, req.MinGeneration, &errBuf)
		for name, res := range remSummary.Databases {
			promSummary.Databases[name] = res
		}
		if err != nil {
			slog.Error("standby HTTP promote failed", "dry_run", req.DryRun, "error", err)
			mutated := !req.DryRun && remSummary.Report != nil && (remSummary.Report.CommitStarted || len(remSummary.Report.Promoted) > 0 || len(remSummary.Report.DirSyncPending) > 0)
			if mutated {
				// Record every DB that finished (or only needs dir fsync) and
				// halt permanently so follower can never overwrite a partially
				// promoted database and sync_final=false retry finishes cleanly.
				c.cachedMu.Lock()
				for _, name := range remSummary.Report.Promoted {
					if res, ok := remSummary.Databases[name]; ok {
						c.completedDBs[name] = res
					}
				}
				for _, name := range remSummary.Report.DirSyncPending {
					if res, ok := remSummary.Databases[name]; ok {
						c.completedDBs[name] = res
						c.dirSyncPending[name] = true
					}
				}
				c.cachedMu.Unlock()
				c.halt()
				keepHalted = true
				writeControlJSON(w, http.StatusInternalServerError, standbyPromoteResponse{
					OK:        false,
					DryRun:    false,
					Promoted:  false,
					SyncFinal: syncSummary,
					Databases: promSummary.Databases,
					Report:    remSummary.Report,
				})
				return
			}
			writeControlError(w, http.StatusConflict, "promote_failed", err.Error())
			return
		}
	}

	resp := standbyPromoteResponse{
		OK:        true,
		DryRun:    req.DryRun,
		Promoted:  !req.DryRun,
		SyncFinal: syncSummary,
		Databases: promSummary.Databases,
	}
	retried := keepHalted // a partial commit halted an earlier attempt
	if !req.DryRun {
		if syncFinal {
			c.markJournalPlannedPromote()
		} else {
			c.writeJournalAdoption(promSummary.Databases[mainDatabase], retried)
		}
		c.promoted.Store(true)
		c.halt()
		keepHalted = true
		c.cachedMu.Lock()
		for name, res := range promSummary.Databases {
			c.completedDBs[name] = res
		}
		copied := resp
		c.cachedResp = &copied
		c.cachedMu.Unlock()
		slog.Info("standby HTTP promote complete; follower permanently halted", "databases", len(promSummary.Databases))
		// After the answer is written: a standby with an automatic role
		// closes this listener and starts as the primary.
		defer close(c.promotedCh)
	}
	writeControlJSON(w, http.StatusOK, resp)
}

func verifyPromotedSourcePresent(dbPath string, minGen uint64, recorded replica.Identity) error {
	dbInfo, err := os.Lstat(dbPath)
	if err != nil {
		return err
	}
	if !dbInfo.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", dbPath)
	}
	srcPath := dbPath + replica.IdentitySuffix
	fi, err := os.Lstat(srcPath)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", srcPath)
	}
	if _, err := os.Lstat(dbPath + replica.MarkerSuffix); err == nil {
		return fmt.Errorf("%s still present", dbPath+replica.MarkerSuffix)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if srcID, known, err := replica.ReadSourceIdentity(dbPath); err == nil {
		if !known {
			return fmt.Errorf("source identity file %s has no identity", srcPath)
		}
		if srcID.ID != recorded.ID || srcID.Generation != recorded.Generation {
			return fmt.Errorf("source identity mismatch: got %s, want %s", srcID.String(), recorded.String())
		}
	} else {
		return fmt.Errorf("read source identity: %w", err)
	}
	if minGen > 0 && recorded.Generation < minGen {
		return fmt.Errorf("recorded generation %d < min_generation %d", recorded.Generation, minGen)
	}
	return nil
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			if len(t) > 512 {
				cut := 512
				for cut > 0 && cut > 509 && !utf8.RuneStart(t[cut]) {
					cut--
				}
				t = t[:cut]
			}
			return strings.ToValidUTF8(t, "")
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
		dir := filepath.Dir(clean)
		base := filepath.Base(clean)
		if clean == "/" || base == "" || base == "." || base == "/" {
			return removed, fmt.Errorf("refusing invalid database path: %s", dbPath)
		}
		dirInfo, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return removed, fmt.Errorf("stat dir %s: %w", dir, err)
		}
		if !dirInfo.Mode().IsDir() {
			return removed, fmt.Errorf("refusing non-directory database parent: %s", dir)
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		dirs[dir] = struct{}{}

		targets := []string{
			clean,
			clean + "-wal",
			clean + "-shm",
			clean + "-journal",
			clean + replica.IdentitySuffix,
			clean + replica.MarkerSuffix,
			clean + replica.UnverifiedSuffix,
			clean + replica.PairOwnerSuffix,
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
		markerTmp := base + replica.MarkerSuffix + ".tmp-"
		sourceTmp := base + replica.IdentitySuffix + ".tmp-"
		ownerTmp := base + replica.PairOwnerSuffix + ".tmp-"
		for _, ent := range entries {
			name := ent.Name()
			if strings.HasPrefix(name, markerTmp) || strings.HasPrefix(name, sourceTmp) || strings.HasPrefix(name, ownerTmp) {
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
