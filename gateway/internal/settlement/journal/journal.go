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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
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
	// SealRefused seals a media admit the coordinator refused finally: no
	// hold exists for its request id, so an adopter has nothing to
	// re-check (ScanOptions.Revalidate). Older binaries read it as any
	// seal; the record format is unchanged.
	SealRefused = "refused"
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
	// RoutedCacheWritePromptTokens is the close's cache_write_prompt_tokens
	// (only on a hold admitted with cache_write). A gateway that predates
	// the field ignores it and closes those tokens at the prompt rate.
	RoutedCacheWritePromptTokens int64  `json:"routed_cache_write_prompt_tokens,omitempty"`
	RoutedUseBound               bool   `json:"routed_use_bound,omitempty"`
	RoutedUseBoundObserved       bool   `json:"routed_use_bound_observed,omitempty"`
	RoutedSettleReason           string `json:"routed_settle_reason,omitempty"`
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

	// Seal payload (kind == KindSeal): SealSettled, SealUsageEvent or
	// SealRefused.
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
	// InheritedAdopterSegments names adopter-tagged segments that came with
	// the journal rather than from this adoption (a blue/green peer sweep
	// wrote them into the instance directory the journal was copied from).
	// Their seals count like the instance's own (ScanOptions.Revalidate) and
	// their bytes like the instance's (adopter headroom); a handle never
	// writes into one.
	InheritedAdopterSegments []string
}

// AdopterSegmentTag is the segment-name tag of segments written by an
// adopting peer (Options.Adopter).
const AdopterSegmentTag = "-adopt"

// IsAdopterSegment reports whether a file name is a segment written by an
// adopting peer rather than by the journal's own instance.
func IsAdopterSegment(name string) bool {
	return strings.HasPrefix(name, segmentPrefix) && strings.HasSuffix(name, AdopterSegmentTag+segmentSuffix)
}

// ListAdopterSegments names the segments in dir that IsAdopterSegment
// names, sorted.
func ListAdopterSegments(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if IsAdopterSegment(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// isOwnAdopterSegment reports whether name is an adopter segment that is not
// in inherited: one the adoption reading the journal wrote.
func isOwnAdopterSegment(name string, inherited map[string]bool) bool {
	return IsAdopterSegment(name) && !inherited[name]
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
	// name is the segment file belongs to; a successful Sync() advances its
	// durable offset (replication.go).
	name string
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
	// adopterLimit caps an adopter's seals and quarantines (see append).
	adopterLimit int64
	// inherited is Options.InheritedAdopterSegments; never changes.
	inherited map[string]bool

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

	// ix is the in-memory index Scan and Prune answer from (index.go),
	// guarded by mu. nil only for a journal ScanDir builds without Open,
	// which reads the segment files on every Scan.
	ix *index
	// indexed is set by Open and never changes: an opened journal answers
	// from ix. Read without mu (ix itself may be swapped by a rebuild).
	indexed bool
	// forceRotate makes the next append start a new segment: a failed or
	// short write left a torn line in the active one, and a record appended
	// after it would merge with it on disk.
	forceRotate bool

	// durable tracks, per segment, the prefix a successful Sync() covered and
	// the cap a failed one left (replication.go). Guarded by mu.
	durable map[string]*durableSeg
	// durableCh is closed and replaced whenever a durable offset advances, so
	// a replication long-poll can wait for new durable bytes. Guarded by mu.
	durableCh chan struct{}
	// listingHook, when set (tests only, before any listing), runs between
	// ReplicationListing's opens and its offsets snapshot.
	listingHook func()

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
	if len(opts.InheritedAdopterSegments) > 0 {
		j.inherited = make(map[string]bool, len(opts.InheritedAdopterSegments))
		for _, name := range opts.InheritedAdopterSegments {
			j.inherited[name] = true
		}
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
	// The one full read of the journal: every later Scan answers from the
	// index this builds.
	ix, files, err := buildIndex(dir)
	if err != nil {
		return nil, err
	}
	j.ix = ix
	j.indexed = true
	j.initDurable(files)
	var total, adopted int64
	for _, f := range files {
		total += f.size
		if !isOwnAdopterSegment(f.name, j.inherited) {
			adopted += f.size
		}
	}
	j.totalBytes = total
	// Based on the bytes that came with the adopted journal (inherited
	// adopter segments included), so a reopen does not grant another cap
	// over this adoption's earlier writes.
	j.adopterLimit = adopterHeadroom(j.maxTotalBytes, adopted)
	j.metrics.setBytes(total)
	j.metrics.setIndexKeys(int64(len(ix.keys)))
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

// IsAdopter reports whether the handle was opened with Options.Adopter.
func (j *Journal) IsAdopter() bool { return j.adopter }

func (j *Journal) append(rec Record, sync bool) error {
	// An adopter resolves a journal another instance filled, possibly to its
	// cap or past it (held segments): its seals and quarantines (about one
	// per existing key) may use one more cap of headroom above what came
	// with the journal (this adoption's own segments not counted, so
	// reopening does not grow it), so the journal can drain; past that they
	// are refused like
	// anything else. New effects stay under the normal cap.
	if j.adopter && rec.Kind != KindEffect {
		return j.appendRecordLimit(rec, sync, true, j.adopterLimit)
	}
	return j.appendRecord(rec, sync, true)
}

// adopterHeadroom is max(2*capBytes, adopted+capBytes), saturated at
// math.MaxInt64 (the cap has no configured upper bound); adopted is the
// size at open of every segment but this adoption's own.
func adopterHeadroom(capBytes, adopted int64) int64 {
	if capBytes > math.MaxInt64/2 || adopted > math.MaxInt64-capBytes {
		return math.MaxInt64
	}
	return max(2*capBytes, adopted+capBytes)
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
		batch = &syncBatch{file: j.file, name: j.segmentName, done: make(chan struct{})}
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
			// Every byte appended to the segment so far is in the file
			// before this Sync() starts, so a success makes all of it
			// durable. A pending batch always belongs to the active segment
			// (rotation and Close flush pendingSync first).
			covered := int64(-1)
			if lead.name == j.segmentName {
				covered = j.segmentBytes
			}
			j.mu.Unlock()

			err := f.Sync()
			if err != nil {
				j.metrics.incWriteFailures()
				err = fmt.Errorf("settlement journal: fsync record: %w", err)
			}

			j.mu.Lock()
			if cerr := j.syncDoneLocked(lead.name, covered, err); err == nil && cerr != nil {
				j.metrics.incWriteFailures()
				err = cerr
			}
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
// An adopter's seals and quarantines use the adopter headroom (see append).
func (j *Journal) appendRecord(rec Record, sync, capped bool) error {
	return j.appendRecordLimit(rec, sync, capped, j.maxTotalBytes)
}

func (j *Journal) appendRecordLimit(rec Record, sync, capped bool, limit int64) error {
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
		needRotate := j.file != nil && (j.forceRotate || j.segmentBytes+int64(len(line)) > j.segmentMaxBytes)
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
	if capped && j.totalBytes+int64(len(line)) > limit {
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
	if n > 0 && (err != nil || n != len(line)) {
		// Part of the line reached the file. Cut it off, so the next record
		// never merges with it on disk; if that fails, start a new segment.
		if j.truncateTornLocked(int64(n)) {
			n = 0
		} else {
			j.forceRotate = true
			// The torn bytes stay in the file: never serve past where
			// this write began.
			j.capDurableLocked(j.segmentName, j.segmentBytes-int64(n))
		}
	}
	j.indexWriteLocked(rec, line, n, err)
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
		batch = &syncBatch{file: j.file, name: j.segmentName, done: make(chan struct{})}
		j.pendingSync = batch
	}
	j.mu.Unlock()
	return j.waitForSyncBatch(batch)
}

func (j *Journal) ensureSegmentLocked(need int64) error {
	if j.file != nil && !j.forceRotate && j.segmentBytes+need <= j.segmentMaxBytes {
		return nil
	}
	if j.file != nil {
		// Records written without fsync (seals, records Prune carried
		// forward) must be durable before Prune can unlink their source.
		pending := j.pendingSync
		j.pendingSync = nil
		err := j.file.Sync()
		cerr := j.syncDoneLocked(j.segmentName, j.segmentBytes, err)
		if err != nil {
			wrapped := fmt.Errorf("settlement journal: fsync segment %s: %w", j.segmentName, err)
			if pending != nil {
				pending.err = wrapped
				close(pending.done)
				j.syncCond.Broadcast()
			}
			return wrapped
		}
		if pending != nil {
			// After an earlier failed fsync of this segment, a success
			// proves nothing for the pending writers; the rotation itself
			// goes on, into a new segment.
			pending.err = cerr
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
	// pid would otherwise silently share a file. A taken name gets a
	// numbered "-rN" suffix, which scans right after the name it collided
	// with (segLess); only if every suffix is taken is the existing file
	// reopened.
	// A name Prune is unlinking is never used, even if it is still on disk:
	// a record appended to it would be unlinked with it. Nor is an inherited
	// adopter segment's: a seal appended there would not count as this
	// adoption's.
	unlinking := func(n string) bool { return j.inherited[n] || (j.ix != nil && j.ix.unlinking[n]) }
	var f *os.File
	var err error = os.ErrExist
	if !unlinking(name) {
		f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, fileMode)
	}
	for i := 1; err != nil && os.IsExist(err) && i <= segmentNameRetries; i++ {
		tag := ""
		base := strings.TrimSuffix(name, segmentSuffix)
		if j.adopter {
			tag = AdopterSegmentTag
			base = strings.TrimSuffix(base, AdopterSegmentTag)
		}
		alt := fmt.Sprintf("%s-r%d%s%s", base, i, tag, segmentSuffix)
		if unlinking(alt) {
			continue
		}
		f, err = os.OpenFile(filepath.Join(j.dir, alt), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, fileMode)
		if err == nil {
			name, path = alt, filepath.Join(j.dir, alt)
		}
	}
	reopened := false
	if err != nil {
		if !os.IsExist(err) || unlinking(name) {
			return fmt.Errorf("settlement journal: create segment %s: %w", path, err)
		}
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileMode)
		if err != nil {
			return fmt.Errorf("settlement journal: open segment %s: %w", path, err)
		}
		reopened = true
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
	j.forceRotate = false
	j.trackSegmentLocked(name, reopened)
	if j.ix != nil {
		seg := j.ix.segment(name)
		if reopened {
			// Appending to a file that already existed (same millisecond,
			// same pid): whatever it holds, possibly a torn tail our next
			// line would merge with, only a full read can say.
			j.ix.dirty = true
		} else {
			seg.size = info.Size()
		}
	}
	return nil
}

// segmentNameRetries bounds the numbered names tried for a segment whose
// name is taken.
const segmentNameRetries = 100

// truncateTornLocked cuts the last n bytes, a partial line a failed write
// left, off the active segment. It reports whether the file is back to its
// size before the write. Caller holds j.mu.
func (j *Journal) truncateTornLocked(n int64) bool {
	t, ok := j.file.(interface{ Truncate(int64) error })
	if !ok {
		return false
	}
	size := j.segmentBytes - n
	if size < 0 || t.Truncate(size) != nil {
		return false
	}
	j.segmentBytes = size
	j.totalBytes -= n
	j.metrics.setBytes(j.totalBytes)
	return true
}

// indexWriteLocked records one appended line in the index. n and werr are
// the write's result. A short or failed write leaves bytes on disk the index
// cannot interpret (a torn line a later append may merge with), so it marks
// the index for a rebuild from disk.
func (j *Journal) indexWriteLocked(rec Record, line []byte, n int, werr error) {
	if j.ix == nil {
		return
	}
	seg := j.ix.segment(j.segmentName)
	off := seg.size
	seg.size += int64(n)
	if n == 0 && werr != nil {
		return // nothing reached the file (or it was cut off again)
	}
	if werr != nil || n != len(line) {
		j.ix.dirty = true
		return
	}
	encoded := line[:len(line)-1]
	canon, err := canonicalRecord(rec, encoded)
	if err != nil {
		j.ix.dirty = true
		return
	}
	j.ix.apply(seg, &canon, encoded, off, true)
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
		err := j.file.Sync()
		if cerr := j.syncDoneLocked(j.segmentName, j.segmentBytes, err); err == nil && cerr != nil {
			err = cerr
		}
		if err != nil {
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
	// offline twice, and the base request id of every ambiguous-admit
	// cancel (see RoutedSettleReasonAdmitRetryAmbiguous).
	RoutedOfflineAdmitKeys []Key
	// Revalidate holds the sealed effects ScanOptions.Revalidate
	// selects, in append order, at most ScanOptions.RevalidateLimit of
	// them; RevalidateTotal counts them all. Scan leaves both empty.
	Revalidate      []Record
	RevalidateTotal int
}

// The zero-credit cancel of an ambiguous routed admit: request id
// "<request_id>:hold:<hold_id>", settle reason admit_retry_ambiguous.
const (
	RoutedSettleReasonAdmitRetryAmbiguous = "admit_retry_ambiguous"
	RoutedHoldRequestIDInfix              = ":hold:"
)

// scanReadBufferBytes sizes the reader a full scan reads each segment with.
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

// Scan reduces the journal to its unsealed set. An opened journal answers
// from its in-memory index after checking it against a directory listing
// (index.go); a journal ScanDir built reads every segment.
func (j *Journal) Scan() (ScanResult, error) {
	return j.ScanWith(ScanOptions{})
}

// ScanOptions adds read-side output to ScanWith. The zero value is Scan.
type ScanOptions struct {
	// Revalidate also lists, in ScanResult.Revalidate, every EffectSettle
	// and EffectMediaAdmit effect that has no quarantine and whose seals
	// were all written by the journal's own instance, the newest at or
	// after SealedSince (zero: any time). A seal written in an adopter
	// segment (IsAdopterSegment) takes the effect out of the list, unless
	// the segment is one of Options.InheritedAdopterSegments, and so
	// does, for a media admit, an EffectMediaClose record in any state (the
	// close decides the hold), and a media admit whose every seal is
	// SealRefused (no hold exists). A seal only proves that the effect reached
	// the database of the gateway that wrote it; an adopting gateway whose
	// database copy may lag re-drives these once, idempotently, and its own
	// seal then lands in an adopter segment. A seal is written after its
	// effect, so the list also holds every sealed settle effect written at
	// or after SealedSince. No record format changes.
	Revalidate  bool
	SealedSince time.Time
	// RevalidateLimit caps how many of them are decoded (0: all).
	RevalidateLimit int
}

// ScanWith is Scan with options.
func (j *Journal) ScanWith(opts ScanOptions) (ScanResult, error) {
	var (
		result ScanResult
		err    error
	)
	if !j.indexed {
		var ix *index
		var files []segmentFile
		ix, files, err = buildIndex(j.dir)
		if err != nil {
			return ScanResult{}, err
		}
		var refs []payloadRef
		result, refs = ix.render(files, opts, nil)
		if err = decodeUnsealed(j.dir, &result, refs); err != nil {
			return ScanResult{}, err
		}
	} else {
		// A payload that no longer reads back as indexed means the files
		// changed under the index: mark it, and the retry rebuilds.
		for attempt := 0; attempt < 2; attempt++ {
			var refs []payloadRef
			result, refs, err = j.scanIndex(opts)
			if err == nil {
				err = decodeUnsealed(j.dir, &result, refs)
			}
			if !errors.Is(err, errIndexPayloadUnreadable) {
				break
			}
			j.mu.Lock()
			j.ix.dirty = true
			j.mu.Unlock()
		}
		if err != nil {
			return ScanResult{}, err
		}
	}
	j.metrics.setOldestSegmentAge(oldestSegmentAgeSeconds(result.Segments, j.activeSegment(), nil, j.clock()))
	return result, nil
}

// indexRebuildAttempts is how many times a rebuild reads the directory
// without the journal lock before it reads it once holding the lock.
const indexRebuildAttempts = 3

// scanIndex checks the index against the directory and renders it. When
// they disagree it rebuilds from disk WITHOUT holding j.mu (so appends on
// the request path never wait for a full read) and swaps the new index in
// only if the directory still matches it exactly; a journal written
// throughout falls back to one read under the lock.
func (j *Journal) scanIndex(opts ScanOptions) (ScanResult, []payloadRef, error) {
	for attempt := 0; ; attempt++ {
		j.mu.Lock()
		files, err := listSegments(j.dir)
		if err != nil {
			j.mu.Unlock()
			return ScanResult{}, nil, err
		}
		if !j.ix.dirty && j.ix.matches(files) {
			result, refs := j.renderLocked(files, opts)
			j.mu.Unlock()
			return result, refs, nil
		}
		reason := "listing"
		if j.ix.dirty {
			reason = "update"
		}
		if attempt >= indexRebuildAttempts {
			// Last resort: read holding the lock, so nothing can change.
			err := j.rebuildIndexLocked(reason)
			if err == nil {
				files, err = listSegments(j.dir)
			}
			if err != nil {
				j.mu.Unlock()
				return ScanResult{}, nil, err
			}
			result, refs := j.renderLocked(files, opts)
			j.mu.Unlock()
			return result, refs, nil
		}
		j.mu.Unlock()

		start := time.Now()
		ix, _, err := buildIndex(j.dir)
		if err != nil {
			return ScanResult{}, nil, err
		}
		j.mu.Lock()
		j.excludeUnlinkingLocked(ix)
		files, err = listSegments(j.dir)
		if err != nil {
			j.mu.Unlock()
			return ScanResult{}, nil, err
		}
		if ix.matches(files) {
			// Every byte on disk is what ix read, so no append happened
			// during the read that ix lacks.
			j.swapIndexLocked(ix, reason, start)
			result, refs := j.renderLocked(files, opts)
			j.mu.Unlock()
			return result, refs, nil
		}
		j.mu.Unlock()
	}
}

func (j *Journal) renderLocked(files []segmentFile, opts ScanOptions) (ScanResult, []payloadRef) {
	j.metrics.setIndexKeys(int64(len(j.ix.keys)))
	return j.ix.render(files, opts, j.inherited)
}

// excludeUnlinkingLocked removes from ix the segments Prune already took
// out of the current index and is unlinking. Caller holds j.mu.
func (j *Journal) excludeUnlinkingLocked(ix *index) {
	for name := range j.ix.unlinking {
		if seg, ok := ix.byName[name]; ok {
			ix.removeSegment(seg)
		}
		ix.unlinking[name] = true
	}
}

func (j *Journal) swapIndexLocked(ix *index, reason string, start time.Time) {
	j.ix = ix
	j.metrics.incIndexRebuilds()
	slog.Warn("gateway settlement journal index rebuilt from disk",
		"dir", j.dir, "reason", reason, "segments", len(ix.segs), "keys", len(ix.keys),
		"duration_ms", time.Since(start).Milliseconds())
}

// rebuildIndexLocked replaces the index with a full read of the directory
// while holding j.mu, so no record can be appended that the new index would
// miss. Caller holds j.mu.
func (j *Journal) rebuildIndexLocked(reason string) error {
	start := time.Now()
	ix, _, err := buildIndex(j.dir)
	if err != nil {
		return err
	}
	j.excludeUnlinkingLocked(ix)
	j.swapIndexLocked(ix, reason, start)
	return nil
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
//
// It works from the index: no segment is read. Each segment's eligibility is
// checked again under the journal lock just before it leaves the index, so a
// quarantine written during the pass still pins its segment.
func (j *Journal) Prune(before time.Time) (int, error) {
	scan, err := j.Scan()
	if err != nil {
		return 0, err
	}
	if !j.indexed {
		return 0, nil
	}
	active := j.activeSegment()
	// A segment missing from modTimes is never pruned: the segment active
	// at the scan (it may be written until a rotation) and any created since.
	modTimes := make(map[string]time.Time, len(scan.Segments))
	for _, seg := range scan.Segments {
		if seg.Name != active {
			modTimes[seg.Name] = seg.ModTime
		}
	}
	pruned := 0
	removed := map[string]bool{}
	defer func() {
		j.metrics.setOldestSegmentAge(oldestSegmentAgeSeconds(scan.Segments, active, removed, j.clock()))
	}()
	for _, seg := range scan.Segments {
		if seg.Name == active || seg.Unsealed > 0 || seg.Quarantined > 0 ||
			seg.ModTime.IsZero() || !seg.ModTime.Before(before) {
			continue
		}
		ok, err := j.pruneSegment(seg.Name, before, modTimes)
		if ok {
			pruned++
			removed[seg.Name] = true
		}
		if err != nil {
			return pruned, err
		}
	}
	return pruned, nil
}

// prunableLocked reports whether seg may leave the journal now. modTimes are
// the modification times of the scan Prune started from; a segment it did
// not list (created since) is kept. Caller holds j.mu.
func (j *Journal) prunableLocked(seg *segIndex, before time.Time, modTimes map[string]time.Time) bool {
	mt, ok := modTimes[seg.name]
	return ok && seg.name != j.segmentName && seg.unsealed == 0 && seg.quarantined == 0 &&
		!mt.IsZero() && mt.Before(before)
}

// pruneSegment carries forward what the named segment resolves for kept
// effects and then unlinks it. It reports whether the segment was removed.
func (j *Journal) pruneSegment(name string, before time.Time, modTimes map[string]time.Time) (bool, error) {
	type held struct {
		quarantine bool
		ks         *keyState
	}
	path := filepath.Join(j.dir, name)
	for attempt := 0; ; attempt++ {
		info, err := os.Stat(path)
		if err != nil {
			return false, nil
		}
		// Written since the scan: it may hold an effect the scan did not see.
		if !info.ModTime().Before(before) {
			return false, nil
		}
		j.mu.Lock()
		seg, ok := j.ix.byName[name]
		if !ok || j.ix.dirty || seg.size != info.Size() || !j.prunableLocked(seg, before, modTimes) {
			j.mu.Unlock()
			return false, nil
		}
		// Kept: every other segment still in the journal, including ones this
		// pass may prune next. Prune runs oldest first and a seal follows its
		// effect, so this only carries more than needed when a key's records
		// are out of that order (a duplicate effect record, a clock that went
		// back); a later segment this pass then keeps never loses the seal
		// of its effect.
		keep := func(s *segIndex) bool { return s != seg }
		var carry []Record
		seen := map[held]bool{}
		for _, ks := range seg.resolves {
			for _, r := range ks.res {
				h := held{r.quarantine, ks}
				if r.seg != seg || seen[h] {
					continue
				}
				seen[h] = true
				if !ks.hasOccurrenceIn(keep) || ks.hasResolutionIn(r.quarantine, keep) {
					continue
				}
				carry = append(carry, r.record(ks.key))
			}
		}
		if len(carry) == 0 {
			// Out of the index first, so records appended from here on are
			// reduced without it, exactly as a scan after the unlink would.
			j.ix.removeSegment(seg)
			j.ix.unlinking[name] = true
			j.mu.Unlock()
			break
		}
		j.mu.Unlock()
		if attempt >= 2 {
			// Still finding records to carry: the journal is changing under
			// this segment. Leave it for the next pass.
			return false, nil
		}
		for _, rec := range carry {
			// Not capped: the segment about to be unlinked is larger than
			// what is carried out of it, so a full journal can still prune.
			if err := j.appendRecord(rec, false, false); err != nil {
				return false, fmt.Errorf("settlement journal: carry %s forward from %s: %w", rec.Kind, name, err)
			}
		}
		if err := j.syncActive(); err != nil {
			return false, err
		}
	}

	// abandon ends an unlink that did not happen here. A segment still on
	// disk but out of the index makes the next Scan rebuild from disk.
	abandon := func(stillOnDisk bool) {
		j.mu.Lock()
		delete(j.ix.unlinking, name)
		if stillOnDisk {
			j.ix.dirty = true
		} else {
			delete(j.durable, name)
		}
		j.mu.Unlock()
	}
	info, err := os.Stat(path)
	if err != nil {
		abandon(!os.IsNotExist(err))
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			abandon(false)
			return false, nil
		}
		// Keep going: a segment that cannot be unlinked must not stop
		// every later one from being pruned.
		slog.Warn("gateway settlement journal prune could not remove a segment", "segment", path, "error", err)
		abandon(true)
		return false, nil
	}
	j.mu.Lock()
	delete(j.ix.unlinking, name)
	delete(j.durable, name)
	j.totalBytes -= info.Size()
	if j.totalBytes < 0 {
		j.totalBytes = 0
	}
	j.metrics.setBytes(j.totalBytes)
	j.mu.Unlock()
	if err := fsyncDir(j.dir); err != nil {
		return true, err
	}
	return true, nil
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
