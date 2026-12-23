// Package journal implements the durable, append-only settlement journal
// behind issue #763 (seam finding P1-2, "settlement not crash-durable").
//
// # WHY A SEPARATE FILE AND NOT A TABLE IN gateway.db
//
// The failure this closes is "the buyer received a committed 200 stream and
// nobody was billed": SettleReservation failed AND the SPEC-006 § 17.7
// EnsureUsageEvent fallback failed, so chat_proxy.settleAfterCommit refunded
// and dropped the audit row. Writing the recovery record into the SAME sqlite
// file that just failed would produce a green test and an unchanged risk —
// every failure class that takes out the settle write (single write
// connection contention, a DB-file pathology, a torn WAL after power loss)
// takes out the journal write with it. A second sqlite file is only
// marginally better: same driver, same page cache, same failure modes.
//
// So the journal is a plain append-only JSONL file with an fsync per EFFECT
// record. That is the only mechanism that survives the whole class: the
// effect is on stable storage before the settle attempt begins, so the
// recovery scan can re-drive it after a logical failure, a process crash, or
// a power loss.
//
// # RECORD MODEL
//
// Three kinds, all keyed by (account_id, request_id, effect):
//
//   - "effect"     — an after-commit money effect is ABOUT to be attempted.
//     Carries the complete billing payload, which must be
//     sufficient to rebuild storage.ReservationSettlement and
//     storage.UsageEvent byte-identically so a re-drive passes
//     EnsureUsageEvent's payload verify (created_at excluded).
//   - "seal"       — the effect reached a terminal, durable outcome
//     ("settled" via the reservation, or "usage_event" via the
//     § 17.7 fallback). A sealed key is never re-driven.
//   - "quarantine" — the re-drive hit an unresolvable conflict
//     (storage.ErrUsageEventConflict) repeatedly. Suppresses
//     further re-drive and pins the segment against pruning so an
//     operator can reconcile from the coordinator request_log.
//
// The journal NEVER contains prompt or response text. It holds account_id,
// request_id, token counts, window date, token source, outcome, and (for
// demo traffic) the demo identity and demo token hash — the same fields the
// gateway already persists in usage_events. Directory 0700, files 0600.
//
// DURABILITY CONTRACT
//
//   - WriteEffect performs a SINGLE write(2) of one line and then waits for a
//     group-commit fsync covering its bytes BEFORE returning. Concurrent
//     writers coalesce into one fsync without holding j.mu across Sync(),
//     while preserving strict durability: WriteEffect never returns nil
//     until its bytes are fsynced on disk, and any Sync() error is surfaced
//     to every waiter in that batch.
//   - WriteSeal does NOT fsync. A lost seal costs one idempotent re-drive
//     (EnsureUsageEvent matches the existing row and returns nil), never a
//     double bill.
//   - Segment create and unlink fsync the parent directory, so a segment
//     that exists after a crash is visible in the directory entry too.
package journal

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// RecordVersion is stamped into every record. Readers refuse versions they
// do not understand rather than guessing at a payload shape.
const RecordVersion = 1

// Record kinds.
const (
	KindEffect     = "effect"
	KindSeal       = "seal"
	KindQuarantine = "quarantine"
)

// EffectSettle is the only effect kind v1 journals: the after-commit
// settlement performed by chat_proxy.settleAfterCommit. The field is part of
// the record key so a later effect (e.g. the SPEC-022 hold marker) can be
// added without rewriting existing journals.
const (
	EffectSettle         = "settle"
	EffectRoutedDispatch = "routed_dispatch"
	EffectRoutedClose    = "routed_close"
	// EffectMediaAdmit is written (fsynced) BEFORE a media admit is sent and
	// carries the whole admit request. The coordinator answers an identical
	// admit with the stored active hold, so recovery can always find the
	// hold, even when the admit answer was lost, and close it failed.
	EffectMediaAdmit = "media_admit"
	// EffectMediaClose is a decided media close whose answer was never
	// confirmed; recovery re-sends it identically. It supersedes the job's
	// EffectMediaAdmit.
	EffectMediaClose = "media_close"
	// EffectRoutedOfflineAdmit is written (fsynced) BEFORE a routed request
	// the gateway admitted offline is dispatched (SPEC-006-R030 item 3). It
	// carries the whole late-admit body. Recovery replays the late admit
	// first and only then sends the request's close (its routed_close or
	// routed_dispatch record, same hold id); the three seal together. A
	// gateway that does not know this kind leaves it unsealed.
	EffectRoutedOfflineAdmit = "routed_offline_admit"
)

// Seal results.
const (
	SealSettled    = "settled"
	SealUsageEvent = "usage_event"
)

// Filesystem contract.
const (
	segmentPrefix = "effects-"
	segmentSuffix = ".jsonl"
	dirMode       = os.FileMode(0o700)
	fileMode      = os.FileMode(0o600)

	// DefaultSegmentMaxBytes bounds one segment file. Small enough that a
	// scan reads it into memory without thought, large enough that rotation
	// is rare on the money path.
	DefaultSegmentMaxBytes int64 = 16 << 20
	// DefaultMaxTotalBytes is the HARD cap across all segments. Past it the
	// journal refuses new records (see ErrFull) instead of filling the disk
	// out from under sqlite. That is a deliberate lesser-harm choice: a
	// refused journal write is fail-open (settlement still runs, the metric
	// and the CRITICAL log fire), whereas a full disk takes the gateway's
	// database with it.
	DefaultMaxTotalBytes int64 = 512 << 20
)

// Sentinel errors.
var (
	// ErrFull is returned once the journal has reached its hard size cap.
	ErrFull = fmt.Errorf("settlement journal is full")
	// ErrClosed is returned by writes issued after Close.
	ErrClosed = fmt.Errorf("settlement journal is closed")
)

// Key identifies one money effect. Every record carries it; seals and
// quarantines refer back to the effect they resolve.
type Key struct {
	AccountID string
	RequestID string
	Effect    string
}

// Record is one JSONL line.
//
// Field-shape rule: everything needed to rebuild storage.ReservationSettlement
// AND storage.UsageEvent must be here, because the recovery ladder writes
// both. created_at is deliberately NOT journaled — EnsureUsageEvent excludes
// it from the payload verify, and re-deriving it at re-drive time keeps the
// record free of a value that would otherwise look authoritative.
type Record struct {
	Version         int    `json:"v"`
	Kind            string `json:"kind"`
	AccountID       string `json:"account_id"`
	RequestID       string `json:"request_id"`
	Effect          string `json:"effect"`
	WrittenAtUnixMS int64  `json:"written_at_unix_ms"`

	// Effect payload (kind == KindEffect).
	WindowDate       string                      `json:"window_date,omitempty"`
	PromptTokens     int64                       `json:"prompt_tokens,omitempty"`
	CompletionTokens int64                       `json:"completion_tokens,omitempty"`
	TotalTokens      int64                       `json:"total_tokens,omitempty"`
	MaxTotalTokens   int64                       `json:"max_total_tokens,omitempty"`
	TokenSource      string                      `json:"token_source,omitempty"`
	Outcome          string                      `json:"outcome,omitempty"`
	DemoIdentity     string                      `json:"demo_identity,omitempty"`
	DemoTokenHash    string                      `json:"demo_token_hash,omitempty"`
	WalletSessionID  string                      `json:"wallet_session_id,omitempty"`
	RelayBlind       *storage.RelayBlindMetadata `json:"relay_blind,omitempty"`
	// FundingSource is the SPEC-050 funding the coordinator confirmed
	// ("allowance", or "quota" for an unfunded allowance-only request); the
	// re-driven settlement writes it onto the reservation. Empty keeps the
	// reservation's own.
	FundingSource string `json:"funding_source,omitempty"`

	// Routed backend hold metadata (SPEC-006-R030).
	RoutedHoldID             string `json:"routed_hold_id,omitempty"`
	RoutedBoundCredits       int64  `json:"routed_bound_credits,omitempty"`
	RoutedModel              string `json:"routed_model,omitempty"`
	RoutedFunding            string `json:"routed_funding,omitempty"`
	RoutedDay                string `json:"routed_day,omitempty"`
	RoutedCachedPromptTokens int64  `json:"routed_cached_prompt_tokens,omitempty"`
	// RoutedPromptCacheHitRatePerMtok is the admit response's cache-hit rate.
	// New routed_close records always set it, also to 0. nil means the
	// record predates the field: the redriven close then sends the recorded
	// cached count as before. 0 means the coordinator returned no rate (a
	// build from before prompt-cache-hit billing): the count is omitted and
	// those tokens are billed at the prompt rate. >0: the count is sent.
	// Older gateways reading a new record decode the number as before.
	RoutedPromptCacheHitRatePerMtok *int64 `json:"routed_prompt_cache_hit_rate_per_mtok,omitempty"`
	RoutedUseBound                  bool   `json:"routed_use_bound,omitempty"`
	RoutedUseBoundObserved          bool   `json:"routed_use_bound_observed,omitempty"`
	RoutedSettleReason              string `json:"routed_settle_reason,omitempty"`
	// Optional video input close fields for EffectRoutedClose (#64).
	RoutedVideoDurationSeconds int64 `json:"routed_video_duration_seconds,omitempty"`
	RoutedVideoFrames          int64 `json:"routed_video_frames,omitempty"`
	RoutedVideoVisualTokens    int64 `json:"routed_video_visual_tokens,omitempty"`
	RoutedVideoVisualIncluded  *bool `json:"routed_video_visual_included,omitempty"`
	// Seller marketplace attribution for EffectRoutedClose redrive; empty
	// when no seller offer served the request.
	RoutedSupplierOfferID     string `json:"routed_supplier_offer_id,omitempty"`
	RoutedSellerAccountID     string `json:"routed_seller_account_id,omitempty"`
	RoutedSellerPayoutAddress string `json:"routed_seller_payout_address,omitempty"`
	RoutedSellerEarnedCredits int64  `json:"routed_seller_earned_credits,omitempty"`
	// RoutedLateAdmitBody is the exact POST /internal/routed-billing/late-admit
	// body of an EffectRoutedOfflineAdmit record (admit fields plus hold_id,
	// offline_bound_credits and offline_admitted_at); recovery sends it as is.
	RoutedLateAdmitBody json.RawMessage `json:"routed_late_admit_body,omitempty"`
	// RoutedOfflineClass and RoutedOfflineUnits describe an
	// EffectRoutedOfflineAdmit record of a zero-bound class (offline admit
	// v2): "unlimited" with the request's worst-case fair-use units, or
	// "free_access" with 1. Empty / 0 for a prepaid record, whose exposure is
	// RoutedBoundCredits. Older builds ignore both.
	RoutedOfflineClass string `json:"routed_offline_class,omitempty"`
	RoutedOfflineUnits int64  `json:"routed_offline_units,omitempty"`

	// Media job metadata (SPEC-005 §2.1e, SPEC-006-R032). A media_admit
	// record carries the admit request; a media_close record carries the
	// hold id, outcome and delivered units of the close.
	MediaModel          string `json:"media_model,omitempty"`
	MediaKind           string `json:"media_kind,omitempty"`
	MediaSize           string `json:"media_size,omitempty"`
	MediaQuality        string `json:"media_quality,omitempty"`
	MediaUnits          int64  `json:"media_units,omitempty"`
	MediaFunding        string `json:"media_funding,omitempty"`
	MediaKeyID          string `json:"media_key_id,omitempty"`
	MediaHoldID         string `json:"media_hold_id,omitempty"`
	MediaOutcome        string `json:"media_outcome,omitempty"`
	MediaDeliveredUnits int64  `json:"media_delivered_units,omitempty"`

	// Seal payload (kind == KindSeal): SealSettled or SealUsageEvent.
	Result string `json:"result,omitempty"`

	// Quarantine payload (kind == KindQuarantine).
	Reason   string `json:"reason,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
}

// Key returns the record's (account, request, effect) identity.
func (r Record) Key() Key {
	return Key{AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect}
}

// WrittenAt is the record's write time in UTC.
func (r Record) WrittenAt() time.Time {
	return time.UnixMilli(r.WrittenAtUnixMS).UTC()
}

// TokensConsistent reports whether the journaled totals agree. A record that
// fails this can never settle (the store rejects total != prompt+completion),
// so the recovery ladder quarantines it instead of retrying forever.
func (r Record) TokensConsistent() bool {
	if r.PromptTokens < 0 || r.CompletionTokens < 0 || r.TotalTokens < 0 {
		return false
	}
	return r.TotalTokens == r.PromptTokens+r.CompletionTokens
}

// Options configures Open.
type Options struct {
	// Dir is the journal directory. Created 0700 if missing.
	Dir string
	// Fsync enables the per-effect fsync. It defaults to ON via config;
	// the escape hatch exists only for throwaway environments and is
	// rejected by config.Validate in the production posture.
	Fsync bool
	// SegmentMaxBytes bounds one segment file (0 → DefaultSegmentMaxBytes).
	SegmentMaxBytes int64
	// MaxTotalBytes is the hard cap across all segments
	// (0 → DefaultMaxTotalBytes).
	MaxTotalBytes int64
	// Now overrides the clock (tests).
	Now func() time.Time
	// Adopter marks a handle opened on ANOTHER (dead) gateway instance's
	// journal to re-drive it. Segments it creates carry AdopterSegmentTag in
	// their name, so they can be told apart from segments the journal's own
	// instance wrote (IsAdopterSegment).
	Adopter bool
}

// AdopterSegmentTag is the segment-name tag of segments written by an
// adopting peer (Options.Adopter).
const AdopterSegmentTag = "-adopt"

// IsAdopterSegment reports whether a file name is a segment written by an
// adopting peer rather than by the journal's own instance.
func IsAdopterSegment(name string) bool {
	return strings.HasPrefix(name, segmentPrefix) && strings.HasSuffix(name, AdopterSegmentTag+segmentSuffix)
}

// fileHandle is the narrow view of a segment file the journal writes
// through. It exists so TestSettlementJournal_EffectWriteFsyncs can wrap the
// REAL file and observe that WriteEffect issued Sync before returning —
// without that seam, "we fsync effects" is an unverifiable claim, and it is
// the single property this whole package exists to provide.
type fileHandle interface {
	Write(p []byte) (int, error)
	Sync() error
	Close() error
}

// syncBatch groups concurrent durable writers onto a single fsync of file.
type syncBatch struct {
	file fileHandle
	done chan struct{}
	err  error
}

// Journal is a single-writer append-only settlement journal. All methods are
// safe for concurrent use.
type Journal struct {
	dir             string
	fsync           bool
	segmentMaxBytes int64
	maxTotalBytes   int64
	now             func() time.Time
	adopter         bool

	mu           sync.Mutex
	file         fileHandle
	segmentName  string
	segmentBytes int64
	totalBytes   int64
	closed       bool

	// Group-commit fsync state (guarded by mu). syncInFlight is true while a
	// leader is executing Sync() without holding mu; pendingSync collects
	// writers that appended while the previous Sync() was in flight (or
	// before any leader started). Rotation and Close wait for !syncInFlight
	// before closing file, and flush pendingSync so no waiter hangs.
	syncInFlight  bool
	rotateWaiting int
	syncCond      *sync.Cond
	pendingSync   *syncBatch

	// wrapFile decorates a freshly opened segment file. Identity in
	// production; tests substitute a recorder.
	wrapFile func(fileHandle) fileHandle

	metrics metrics
}

// Open prepares the journal directory and returns a ready journal. It does
// NOT create a segment: segments appear on the first write, so a gateway that
// never bills never litters the directory.
//
// Open fails closed. cmd/gateway exits on error rather than serving with
// settlement durability silently disabled.
func Open(opts Options) (*Journal, error) {
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return nil, fmt.Errorf("settlement journal: dir must be set")
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("settlement journal: create dir %s: %w", dir, err)
	}
	// An inherited directory may be group/world readable; the journal holds
	// account ids and token counts, so tighten it every boot.
	if err := os.Chmod(dir, dirMode); err != nil {
		return nil, fmt.Errorf("settlement journal: chmod dir %s: %w", dir, err)
	}
	probe, err := os.CreateTemp(dir, ".writable-*")
	if err != nil {
		return nil, fmt.Errorf("settlement journal: dir %s is not writable: %w", dir, err)
	}
	probeName := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probeName)

	j := &Journal{
		dir:             dir,
		fsync:           opts.Fsync,
		segmentMaxBytes: opts.SegmentMaxBytes,
		maxTotalBytes:   opts.MaxTotalBytes,
		now:             opts.Now,
		adopter:         opts.Adopter,
		wrapFile:        func(f fileHandle) fileHandle { return f },
	}
	j.syncCond = sync.NewCond(&j.mu)
	if j.segmentMaxBytes <= 0 {
		j.segmentMaxBytes = DefaultSegmentMaxBytes
	}
	if j.maxTotalBytes <= 0 {
		j.maxTotalBytes = DefaultMaxTotalBytes
	}
	if j.now == nil {
		j.now = func() time.Time { return time.Now().UTC() }
	}
	j.metrics.init()
	bytes, err := dirBytes(dir)
	if err != nil {
		return nil, err
	}
	j.totalBytes = bytes
	j.metrics.setBytes(bytes)
	return j, nil
}

// Dir returns the journal directory.
func (j *Journal) Dir() string { return j.dir }

// WriteEffect durably records an effect that is about to be attempted: one
// write(2), then fsync, before returning.
func (j *Journal) WriteEffect(rec Record) error {
	rec.Kind = KindEffect
	if rec.Effect == "" {
		rec.Effect = EffectSettle
	}
	if err := j.append(rec, j.fsync); err != nil {
		return err
	}
	j.metrics.incEffects()
	return nil
}

// WriteSeal records that an effect reached a durable terminal. Deliberately
// NOT fsynced: a lost seal costs one idempotent re-drive, never a bill.
func (j *Journal) WriteSeal(key Key, result string) error {
	if err := j.append(Record{
		Kind:      KindSeal,
		AccountID: key.AccountID,
		RequestID: key.RequestID,
		Effect:    key.Effect,
		Result:    result,
	}, false); err != nil {
		return err
	}
	j.metrics.incSeals()
	return nil
}

// WriteQuarantine records that an effect cannot be re-driven. Like a seal it
// suppresses further re-drive, but unlike a seal it pins its segment against
// pruning and raises a gauge, because the money outcome is UNRESOLVED and an
// operator has to reconcile it from the coordinator request_log.
func (j *Journal) WriteQuarantine(key Key, reason string, attempts int) error {
	if err := j.append(Record{
		Kind:      KindQuarantine,
		AccountID: key.AccountID,
		RequestID: key.RequestID,
		Effect:    key.Effect,
		Reason:    reason,
		Attempts:  attempts,
	}, j.fsync); err != nil {
		return err
	}
	j.metrics.incQuarantines()
	return nil
}

func (j *Journal) append(rec Record, sync bool) error {
	return j.appendRecord(rec, sync, true)
}

// syncActive fsyncs the active segment using the group-commit barrier.
func (j *Journal) syncActive() error {
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return ErrClosed
	}
	if j.file == nil {
		j.mu.Unlock()
		return nil
	}
	batch := j.pendingSync
	if batch == nil {
		batch = &syncBatch{file: j.file, done: make(chan struct{})}
		j.pendingSync = batch
	}
	j.mu.Unlock()
	if err := j.waitForSyncBatch(batch); err != nil {
		return fmt.Errorf("settlement journal: fsync carried records: %w", err)
	}
	return nil
}

// waitForSyncBatch ensures batch.file has completed an fsync that started
// after the caller's bytes were written, coalescing concurrent writers into
// one Sync() call without holding j.mu during the syscall.
func (j *Journal) waitForSyncBatch(batch *syncBatch) error {
	j.mu.Lock()
	for {
		select {
		case <-batch.done:
			err := batch.err
			j.mu.Unlock()
			return err
		default:
		}
		if !j.syncInFlight {
			lead := j.pendingSync
			if lead == nil {
				// Defensive fail-closed: batch.done must already be closed when pendingSync is nil.
				j.mu.Unlock()
				return errors.New("settlement journal: missing pending sync batch")
			}
			j.pendingSync = nil
			j.syncInFlight = true
			f := lead.file
			j.mu.Unlock()

			err := f.Sync()
			if err != nil {
				j.metrics.incWriteFailures()
				err = fmt.Errorf("settlement journal: fsync record: %w", err)
			}

			j.mu.Lock()
			lead.err = err
			close(lead.done)
			j.syncInFlight = false
			j.syncCond.Broadcast()
			j.mu.Unlock()

			if lead == batch {
				return err
			}
			j.mu.Lock()
			continue
		}
		j.syncCond.Wait()
	}
}

// appendRecord writes one record. capped=false skips the size cap; only
// Prune uses it, for records it carries out of a segment it then unlinks.
func (j *Journal) appendRecord(rec Record, sync, capped bool) error {
	rec.Version = RecordVersion
	if rec.WrittenAtUnixMS == 0 {
		rec.WrittenAtUnixMS = j.now().UTC().UnixMilli()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		j.metrics.incWriteFailures()
		return fmt.Errorf("settlement journal: marshal record: %w", err)
	}
	line = append(line, '\n')

	j.mu.Lock()
	// Wait for any in-flight Sync() before rotating the segment file so we
	// never close a file descriptor underneath an active fsync. Track
	// rotateWaiting so smaller appends cannot indefinitely starve rotation.
	for {
		if j.closed {
			j.mu.Unlock()
			j.metrics.incWriteFailures()
			return ErrClosed
		}
		needRotate := j.file != nil && j.segmentBytes+int64(len(line)) > j.segmentMaxBytes
		if needRotate && j.syncInFlight {
			j.rotateWaiting++
			j.syncCond.Wait()
			j.rotateWaiting--
			if j.rotateWaiting == 0 {
				j.syncCond.Broadcast()
			}
			continue
		}
		if !needRotate && j.rotateWaiting > 0 {
			j.syncCond.Wait()
			continue
		}
		break
	}
	if capped && j.totalBytes+int64(len(line)) > j.maxTotalBytes {
		j.mu.Unlock()
		j.metrics.incWriteFailures()
		// CRITICAL, not Warn: durability is off until an operator drains the
		// directory. Refusing the write is the lesser harm — see
		// DefaultMaxTotalBytes.
		slog.Error("CRITICAL gateway settlement journal is full; refusing new records",
			"dir", j.dir,
			"total_bytes", j.totalBytes,
			"max_total_bytes", j.maxTotalBytes,
			"account_id", rec.AccountID,
			"request_id", rec.RequestID,
			"kind", rec.Kind,
		)
		return ErrFull
	}
	if err := j.ensureSegmentLocked(int64(len(line))); err != nil {
		j.mu.Unlock()
		j.metrics.incWriteFailures()
		return err
	}
	n, err := j.file.Write(line)
	j.segmentBytes += int64(n)
	j.totalBytes += int64(n)
	j.metrics.setBytes(j.totalBytes)
	if err != nil {
		j.mu.Unlock()
		j.metrics.incWriteFailures()
		return fmt.Errorf("settlement journal: write record: %w", err)
	}
	if !sync {
		j.mu.Unlock()
		return nil
	}
	batch := j.pendingSync
	if batch == nil {
		batch = &syncBatch{file: j.file, done: make(chan struct{})}
		j.pendingSync = batch
	}
	j.mu.Unlock()
	return j.waitForSyncBatch(batch)
}

func (j *Journal) ensureSegmentLocked(need int64) error {
	if j.file != nil && j.segmentBytes+need <= j.segmentMaxBytes {
		return nil
	}
	if j.file != nil {
		// Records written without fsync (seals, records Prune carried
		// forward) must be durable before Prune can unlink their source.
		pending := j.pendingSync
		j.pendingSync = nil
		if err := j.file.Sync(); err != nil {
			wrapped := fmt.Errorf("settlement journal: fsync segment %s: %w", j.segmentName, err)
			if pending != nil {
				pending.err = wrapped
				close(pending.done)
				j.syncCond.Broadcast()
			}
			return wrapped
		}
		if pending != nil {
			close(pending.done)
			j.syncCond.Broadcast()
		}
		if err := j.file.Close(); err != nil {
			return fmt.Errorf("settlement journal: close segment %s: %w", j.segmentName, err)
		}
		j.file = nil
	}
	name := segmentName(j.now(), os.Getpid())
	if j.adopter {
		name = strings.TrimSuffix(name, segmentSuffix) + AdopterSegmentTag + segmentSuffix
	}
	path := filepath.Join(j.dir, name)
	// O_EXCL: two segments minted inside the same millisecond by the same
	// pid would otherwise silently share a file.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, fileMode)
	if err != nil {
		if !os.IsExist(err) {
			return fmt.Errorf("settlement journal: create segment %s: %w", path, err)
		}
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileMode)
		if err != nil {
			return fmt.Errorf("settlement journal: open segment %s: %w", path, err)
		}
	}
	// A segment that exists but whose directory entry is not durable is a
	// segment a crash can lose whole.
	if err := fsyncDir(j.dir); err != nil {
		_ = f.Close()
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("settlement journal: stat segment %s: %w", path, err)
	}
	j.file = j.wrapFile(f)
	j.segmentName = name
	j.segmentBytes = info.Size()
	return nil
}

// Close drains any in-flight or pending fsync and closes the active segment.
// Subsequent writes return ErrClosed; Scan still works (it reads the
// directory, not the handle).
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.closed = true
	for j.syncInFlight {
		j.syncCond.Wait()
	}
	if j.file == nil {
		return nil
	}
	var syncErr error
	if pending := j.pendingSync; pending != nil {
		j.pendingSync = nil
		if err := j.file.Sync(); err != nil {
			j.metrics.incWriteFailures()
			syncErr = fmt.Errorf("settlement journal: fsync record: %w", err)
			pending.err = syncErr
		}
		close(pending.done)
		j.syncCond.Broadcast()
	}
	err := j.file.Close()
	j.file = nil
	j.segmentName = ""
	j.segmentBytes = 0
	return errors.Join(syncErr, err)
}

// SegmentState is one segment's recovery-relevant shape.
type SegmentState struct {
	Name string
	// Effects is how many effect records the segment holds.
	Effects int
	// Unsealed counts this segment's effects that have no seal ANYWHERE in
	// the journal (a seal commonly lands in a later segment).
	Unsealed int
	// Quarantined counts this segment's effects that carry a quarantine.
	Quarantined int
	ModTime     time.Time

	// effectKeys are the keys of this segment's effect records; resolves are
	// its seal and quarantine records (often for effects in an earlier
	// segment). Prune uses both to carry forward the seal or quarantine of
	// an effect whose own segment it keeps before it drops this segment.
	effectKeys []Key
	resolves   []resolveRecord
}

// resolveRecord is the part of a seal or quarantine record Prune needs to
// write it again.
type resolveRecord struct {
	key       Key
	kind      string
	result    string
	reason    string
	attempts  int
	writtenAt int64
}

func (r resolveRecord) record() Record {
	return Record{
		Kind:            r.kind,
		AccountID:       r.key.AccountID,
		RequestID:       r.key.RequestID,
		Effect:          r.key.Effect,
		WrittenAtUnixMS: r.writtenAt,
		Result:          r.result,
		Reason:          r.reason,
		Attempts:        r.attempts,
	}
}

// ScanResult is the whole-journal view the recovery pass works from.
type ScanResult struct {
	// Unsealed holds every effect with no seal and no quarantine, in append
	// order (oldest first) — the re-drive queue.
	Unsealed []Record
	Effects  int
	Seals    int
	// Quarantined counts distinct quarantined effect keys.
	Quarantined int
	// Malformed counts lines that failed to parse or carried an unknown
	// version, ANYWHERE except a torn final line.
	Malformed int
	// TornTails counts segments whose last line lacked a terminating
	// newline — the expected shape of a crash mid-append.
	TornTails int
	Segments  []SegmentState
	// RoutedOfflineAdmitKeys lists every EffectRoutedOfflineAdmit key in the
	// journal, sealed, quarantined or not, so a request id is never admitted
	// offline twice. It also lists, under the base request id, every request
	// whose admit was cancelled as ambiguous (an EffectRoutedClose with
	// settle reason admit_retry_ambiguous and request id
	// "<request_id>:hold:<hold_id>"): such a request is never admitted
	// offline either, or its late admit would find it settled by the cancel.
	RoutedOfflineAdmitKeys []Key
}

// RoutedSettleReasonAdmitRetryAmbiguous and RoutedHoldRequestIDInfix name the
// zero-credit cancel of an ambiguous routed admit, written by the router
// (first admits and clamp retries alike): request id
// "<request_id>:hold:<hold_id>", settle reason admit_retry_ambiguous. Scan
// lists the base request id of every such cancel in RoutedOfflineAdmitKeys.
const (
	RoutedSettleReasonAdmitRetryAmbiguous = "admit_retry_ambiguous"
	RoutedHoldRequestIDInfix              = ":hold:"
)

// Scan reads every segment oldest→newest and reduces it to the unsealed set.
//
// Corruption policy: a torn FINAL line in a segment is the normal crash
// signature (the fsync'd prefix is intact, the tail is not) — warn and skip.
// A parse failure anywhere ELSE means real corruption; log loudly and skip
// the line rather than aborting the pass, so one bad byte cannot strand every
// other recoverable bill.
const scanReadBufferBytes = 64 << 10

func readJournalLine(br *bufio.Reader, scratch []byte) ([]byte, []byte, bool, error) {
	chunk, err := br.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return chunk, scratch, err == nil, err
	}
	scratch = append(scratch[:0], chunk...)
	for {
		chunk, err = br.ReadSlice('\n')
		scratch = append(scratch, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return scratch, scratch, err == nil, err
	}
}

func (j *Journal) Scan() (ScanResult, error) {
	names, err := segmentNames(j.dir)
	if err != nil {
		return ScanResult{}, err
	}
	var result ScanResult
	sealed := map[Key]bool{}
	quarantined := map[Key]bool{}
	effects := map[Key]Record{}
	seenEffect := map[Key]bool{}
	ambiguousCancelBase := map[Key]string{}
	var order []Key
	segmentKeys := map[string][]Key{}
	var lineScratch []byte

	for _, name := range names {
		path := filepath.Join(j.dir, name)
		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue // pruned by a concurrent pass
			}
			return ScanResult{}, fmt.Errorf("settlement journal: open segment %s: %w", path, err)
		}
		state := SegmentState{Name: name}
		if info, statErr := f.Stat(); statErr == nil {
			state.ModTime = info.ModTime()
		}
		br := bufio.NewReaderSize(f, scanReadBufferBytes)
		lineNum := 0
		for {
			var line []byte
			var terminated bool
			var readErr error
			line, lineScratch, terminated, readErr = readJournalLine(br, lineScratch)
			if readErr != nil && readErr != io.EOF {
				_ = f.Close()
				return ScanResult{}, fmt.Errorf("settlement journal: read segment %s: %w", path, readErr)
			}
			if !terminated {
				// A non-empty final line lacking a trailing newline is a torn append (crash signature).
				if len(line) > 0 {
					result.TornTails++
					slog.Warn("gateway settlement journal segment has a torn final line (crash signature); skipping it",
						"segment", name, "bytes", len(line))
				}
				break
			}
			lineNum++
			if len(line) > 0 && line[len(line)-1] == '\n' {
				line = line[:len(line)-1]
			}
			if len(bytes.TrimSpace(line)) == 0 {
				if readErr == io.EOF {
					break
				}
				continue
			}
			var rec Record
			if err := json.Unmarshal(line, &rec); err != nil || rec.Version != RecordVersion {
				result.Malformed++
				slog.Error("gateway settlement journal record is unreadable; skipping it (money effect may be unrecoverable)",
					"segment", name, "line", lineNum, "version", rec.Version, "error", err)
				if readErr == io.EOF {
					break
				}
				continue
			}
			key := rec.Key()
			switch rec.Kind {
			case KindEffect:
				result.Effects++
				state.Effects++
				if !seenEffect[key] {
					seenEffect[key] = true
					order = append(order, key)
					if rec.Effect == EffectRoutedClose && rec.RoutedSettleReason == RoutedSettleReasonAdmitRetryAmbiguous {
						if i := strings.LastIndex(rec.RequestID, RoutedHoldRequestIDInfix); i > 0 {
							ambiguousCancelBase[key] = rec.RequestID[:i]
						}
					}
					if !sealed[key] && !quarantined[key] {
						effects[key] = rec
					}
				}
				segmentKeys[name] = append(segmentKeys[name], key)
			case KindSeal:
				result.Seals++
				sealed[key] = true
				delete(effects, key)
				state.resolves = append(state.resolves, resolveRecord{key: key, kind: KindSeal, result: rec.Result, writtenAt: rec.WrittenAtUnixMS})
			case KindQuarantine:
				quarantined[key] = true
				delete(effects, key)
				state.resolves = append(state.resolves, resolveRecord{key: key, kind: KindQuarantine, reason: rec.Reason, attempts: rec.Attempts, writtenAt: rec.WrittenAtUnixMS})
			default:
				result.Malformed++
				slog.Error("gateway settlement journal record has an unknown kind; skipping it",
					"segment", name, "line", lineNum, "kind", rec.Kind)
			}
			if readErr == io.EOF {
				break
			}
		}
		_ = f.Close()
		result.Segments = append(result.Segments, state)
	}

	for _, key := range order {
		if key.Effect == EffectRoutedOfflineAdmit {
			result.RoutedOfflineAdmitKeys = append(result.RoutedOfflineAdmitKeys, key)
		}
		if base, ok := ambiguousCancelBase[key]; ok {
			result.RoutedOfflineAdmitKeys = append(result.RoutedOfflineAdmitKeys,
				Key{AccountID: key.AccountID, RequestID: base, Effect: EffectRoutedOfflineAdmit})
		}
		if sealed[key] || quarantined[key] {
			continue
		}
		result.Unsealed = append(result.Unsealed, effects[key])
	}
	for i := range result.Segments {
		result.Segments[i].effectKeys = segmentKeys[result.Segments[i].Name]
		for _, key := range segmentKeys[result.Segments[i].Name] {
			if quarantined[key] {
				result.Segments[i].Quarantined++
				continue
			}
			if !sealed[key] {
				result.Segments[i].Unsealed++
			}
		}
	}
	result.Quarantined = len(quarantined)
	j.metrics.setOldestSegmentAge(oldestSegmentAgeSeconds(result.Segments, j.activeSegment(), nil, j.clock()))
	return result, nil
}

// clock is j.now, or the wall clock for a journal ScanDir built without Open.
func (j *Journal) clock() time.Time {
	if j.now != nil {
		return j.now()
	}
	return time.Now().UTC()
}

func (j *Journal) activeSegment() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.segmentName
}

// oldestSegmentAgeSeconds is the age of the least recently written segment
// other than the active one and those in skip (by modification time, the
// clock Prune uses), 0 with none. The active segment is excluded because it
// is never pruned: an idle journal must not look pinned.
func oldestSegmentAgeSeconds(segments []SegmentState, active string, skip map[string]bool, now time.Time) int64 {
	var oldest time.Time
	for _, seg := range segments {
		if seg.ModTime.IsZero() || seg.Name == active || skip[seg.Name] {
			continue
		}
		if oldest.IsZero() || seg.ModTime.Before(oldest) {
			oldest = seg.ModTime
		}
	}
	if oldest.IsZero() || !now.After(oldest) {
		return 0
	}
	return int64(now.Sub(oldest) / time.Second)
}

// Prune unlinks segments that are fully sealed, hold no quarantined effect,
// and were last written before `before`. The ACTIVE segment is never pruned.
// Seal and quarantine records usually land in a later segment than their
// effect. Before a segment is unlinked, every seal or quarantine record in it
// for an effect in a kept segment (one no other kept segment already
// resolves) is written again to the active segment and fsynced, so pruning
// never makes a settled effect look unsealed or drops a quarantine marker,
// and a pinned segment never pins the segments after it.
func (j *Journal) Prune(before time.Time) (int, error) {
	scan, err := j.Scan()
	if err != nil {
		return 0, err
	}
	active := j.activeSegment()

	keep := make(map[string]bool, len(scan.Segments))
	for _, seg := range scan.Segments {
		if seg.Name == active || seg.Unsealed > 0 || seg.Quarantined > 0 ||
			seg.ModTime.IsZero() || !seg.ModTime.Before(before) {
			keep[seg.Name] = true
		}
	}
	// needed: effects in kept segments. held: (kind, key) resolutions a kept
	// segment already holds, or that were carried forward below.
	type held struct {
		kind string
		key  Key
	}
	needed := map[Key]bool{}
	have := map[held]bool{}
	for _, seg := range scan.Segments {
		if !keep[seg.Name] {
			continue
		}
		for _, k := range seg.effectKeys {
			needed[k] = true
		}
		for _, r := range seg.resolves {
			have[held{r.kind, r.key}] = true
		}
	}

	pruned := 0
	removed := map[string]bool{}
	defer func() {
		j.metrics.setOldestSegmentAge(oldestSegmentAgeSeconds(scan.Segments, active, removed, j.clock()))
	}()
	for _, seg := range scan.Segments {
		if keep[seg.Name] {
			continue
		}
		carried := false
		for _, r := range seg.resolves {
			h := held{r.kind, r.key}
			if !needed[r.key] || have[h] {
				continue
			}
			// Not capped: the segment about to be unlinked is larger than
			// what is carried out of it, so a full journal can still prune.
			if err := j.appendRecord(r.record(), false, false); err != nil {
				return pruned, fmt.Errorf("settlement journal: carry %s forward from %s: %w", r.kind, seg.Name, err)
			}
			have[h] = true
			carried = true
		}
		if carried {
			if err := j.syncActive(); err != nil {
				return pruned, err
			}
		}
		path := filepath.Join(j.dir, seg.Name)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		// Written since the scan (it became the active segment for a
		// moment): it may hold an effect the scan did not see.
		if !info.ModTime().Before(before) || seg.Name == j.activeSegment() {
			continue
		}
		if err := os.Remove(path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			// Keep going: a segment that cannot be unlinked must not stop
			// every later one from being pruned.
			slog.Warn("gateway settlement journal prune could not remove a segment", "segment", path, "error", err)
			continue
		}
		removed[seg.Name] = true
		if err := fsyncDir(j.dir); err != nil {
			return pruned, err
		}
		pruned++
		j.mu.Lock()
		j.totalBytes -= info.Size()
		if j.totalBytes < 0 {
			j.totalBytes = 0
		}
		j.metrics.setBytes(j.totalBytes)
		j.mu.Unlock()
	}
	return pruned, nil
}

// RecordRecovered counts one re-drive outcome for /metrics.
func (j *Journal) RecordRecovered(result string) { j.metrics.incRecovered(result) }

// SetPending publishes the current unsealed / quarantined gauges.
func (j *Journal) SetPending(unsealed, quarantined int64) {
	j.metrics.setPending(unsealed, quarantined)
}

// MetricsSnapshot returns a consistent copy of the journal counters.
func (j *Journal) MetricsSnapshot() Snapshot { return j.metrics.snapshot() }

func segmentName(now time.Time, pid int) string {
	return fmt.Sprintf("%s%d-%d%s", segmentPrefix, now.UTC().UnixMilli(), pid, segmentSuffix)
}

// segmentNames returns the segment file names sorted oldest→newest by the
// millisecond stamp in the name (NOT lexicographically, and NOT by mtime:
// mtime moves when a seal lands in an older segment... which it cannot, but
// relying on the name keeps the ordering a pure function of the writer).
func segmentNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("settlement journal: read dir %s: %w", dir, err)
	}
	type seg struct {
		name  string
		stamp int64
	}
	segs := make([]seg, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, segmentPrefix) || !strings.HasSuffix(name, segmentSuffix) {
			continue
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(name, segmentPrefix), segmentSuffix)
		stampRaw, _, _ := strings.Cut(trimmed, "-")
		stamp, err := strconv.ParseInt(stampRaw, 10, 64)
		if err != nil {
			slog.Warn("gateway settlement journal segment has an unparseable name; scanning it last", "segment", name)
			stamp = 1<<62 - 1
		}
		segs = append(segs, seg{name: name, stamp: stamp})
	}
	sort.Slice(segs, func(a, b int) bool {
		if segs[a].stamp != segs[b].stamp {
			return segs[a].stamp < segs[b].stamp
		}
		return segs[a].name < segs[b].name
	})
	names := make([]string, 0, len(segs))
	for _, s := range segs {
		names = append(names, s.name)
	}
	return names, nil
}

func dirBytes(dir string) (int64, error) {
	names, err := segmentNames(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, name := range names {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		total += info.Size()
	}
	return total, nil
}

// fsyncDir makes a create/unlink of a segment durable. On platforms where a
// directory cannot be opened for sync this is a no-op rather than a failure —
// the record write itself is still fsynced.
func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("settlement journal: open dir %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		// Some filesystems reject directory fsync outright (EINVAL/ENOTSUP);
		// that is a platform quirk, not a durability failure, and is safe to
		// ignore. Any OTHER error means the new segment's directory entry may
		// not survive power loss — propagate it so WriteEffect reports the
		// failure instead of returning a false durability promise (audit R1,
		// code MEDIUM).
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
			slog.Warn("gateway settlement journal directory fsync unsupported on this filesystem", "dir", dir, "error", err)
			return nil
		}
		return fmt.Errorf("settlement journal: fsync dir %s: %w", dir, err)
	}
	return nil
}
