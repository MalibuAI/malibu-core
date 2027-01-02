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
	"time"
	"unicode/utf8"
)

// # IN-MEMORY INDEX
//
// Scan used to read and decode every segment on every call. The recovery
// loop calls it every 30 s (twice: once for recovery and once inside Prune),
// and every second while a routed offline backlog drains, so its cost grew
// with the retained journal, not with the work pending. The index removes
// that: it is built once from disk when the journal is opened and then
// updated in place by every record this handle appends (effects, seals,
// quarantines, and the records Prune carries forward) and by every segment
// Prune removes. Scan then answers from memory in time proportional to the
// pending (unsealed) effects plus the number of segments.
//
// PARITY. The index is the ONLY reducer: a full scan of a directory
// (ScanDir, the read-only -journal-status CLI, and every rebuild) builds a
// fresh index from the segment files and renders it the same way. So the
// incremental view and a full scan can differ only if the incremental
// updates are wrong, which TestJournalIndexParity* check against the
// pre-index scan kept in the tests.
//
// SELF-CHECK. Before every Scan the index lists the directory (names and
// sizes only; no file is read) and compares it with what it has indexed. A
// segment that appeared, vanished or changed size behind this handle (an
// operator draining the directory, a torn append after a failed write) makes
// the index rebuild itself from disk, as does any update it cannot apply
// exactly. Rebuilds are counted in
// gateway_settlement_journal_index_rebuilds_total; in normal operation the
// only build is the one at Open.
//
// MEMORY. The index keeps, per key in the retained journal, its identity,
// where its effect records are (segment, offset, length), and its seals and
// quarantines. The encoded effect record of an unsealed key (the re-drive
// payload) is also kept in memory while the payloads held stay under
// indexPayloadMemoryBytes, and dropped at the seal; past the budget (sealing
// stalled for long) Scan reads the payload from its segment by offset.

// indexPayloadMemoryBytes bounds the unsealed effect payloads the index
// keeps in memory. Normally only effects between their write and their seal
// (milliseconds) are held; a backlog past this is read from disk by Scan.
var indexPayloadMemoryBytes int64 = 64 << 20

// keyState is everything the index knows about one (account, request,
// effect) key.
type keyState struct {
	key Key
	// occ are the key's effect records in live segments, in write order.
	occ []occurrence
	// res are the key's seal and quarantine records in live segments.
	res   []resolution
	seals int
	quars int
	// Set membership flags, kept equal to the index's sets.
	pending bool
	special bool
	quarKey bool
}

// occurrence is one effect record of a key.
type occurrence struct {
	seg *segIndex
	// ord orders effect records inside one segment (write order).
	ord int
	// off and n locate the encoded record (no trailing newline) in the
	// segment file.
	off int64
	n   int
	// line is the encoded record kept in memory while the key is unsealed
	// and the payload budget allows; nil otherwise (read from off).
	line []byte
	// ambiguousBase is the base request id of an ambiguous-admit cancel
	// (EffectRoutedClose with RoutedSettleReasonAdmitRetryAmbiguous), else "".
	ambiguousBase string
}

// resolution is one seal or quarantine record of a key.
type resolution struct {
	seg        *segIndex
	quarantine bool
	result     string
	reason     string
	attempts   int
	writtenAt  int64
}

func (r resolution) kind() string {
	if r.quarantine {
		return KindQuarantine
	}
	return KindSeal
}

func (r resolution) record(key Key) Record {
	return Record{
		Kind:            r.kind(),
		AccountID:       key.AccountID,
		RequestID:       key.RequestID,
		Effect:          key.Effect,
		WrittenAtUnixMS: r.writtenAt,
		Result:          r.result,
		Reason:          r.reason,
		Attempts:        r.attempts,
	}
}

// segIndex is the index's view of one segment file.
type segIndex struct {
	name  string
	stamp int64
	// pos is the segment's place in index.segs (scan order).
	pos int
	// size is the number of bytes of the file the index accounts for.
	size int64
	// effects / seals count records of that kind in the segment.
	effects int
	seals   int
	// nextOrd numbers effect records in the segment.
	nextOrd   int
	malformed int
	tornTails int
	// occ holds one entry per effect record and resolves one per seal or
	// quarantine record, in write order. A key appears once per record.
	occ      []*keyState
	resolves []*keyState
	// unsealed / quarantined count this segment's effect records whose key
	// has no seal or quarantine anywhere / carries a quarantine.
	unsealed    int
	quarantined int
}

// index is the reduced journal. Not safe for concurrent use: the Journal
// guards it with j.mu.
type index struct {
	segs   []*segIndex
	byName map[string]*segIndex
	keys   map[Key]*keyState
	// pending holds keys with an effect record and no seal or quarantine;
	// special holds keys that contribute to RoutedOfflineAdmitKeys.
	pending map[*keyState]struct{}
	special map[*keyState]struct{}
	// quarantinedKeys counts distinct keys with a quarantine record.
	quarantinedKeys int
	// payloadBytes is the size of the lines held in memory.
	payloadBytes int64
	// dirty means an update could not be applied exactly: the next Scan
	// rebuilds from disk.
	dirty bool
	// unlinking names segments Prune has removed from the index and is
	// about to unlink; the self-check ignores them while they still exist.
	unlinking map[string]bool
}

func newIndex() *index {
	return &index{
		byName:    map[string]*segIndex{},
		keys:      map[Key]*keyState{},
		pending:   map[*keyState]struct{}{},
		special:   map[*keyState]struct{}{},
		unlinking: map[string]bool{},
	}
}

// segmentStamp is the millisecond stamp a segment name sorts by. Names that
// do not parse sort last, as segmentNames always did.
func segmentStamp(name string) (int64, bool) {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, segmentPrefix), segmentSuffix)
	stampRaw, _, _ := strings.Cut(trimmed, "-")
	stamp, err := strconv.ParseInt(stampRaw, 10, 64)
	if err != nil {
		return 1<<62 - 1, false
	}
	return stamp, true
}

func segLess(aStamp int64, aName string, bStamp int64, bName string) bool {
	if aStamp != bStamp {
		return aStamp < bStamp
	}
	// A segment renamed because its name was taken ("-rN", journal.go)
	// sorts right after the one it collided with, in N order.
	aBase, aN := segmentRetry(aName)
	bBase, bN := segmentRetry(bName)
	if aBase != bBase {
		return aBase < bBase
	}
	if aN != bN {
		return aN < bN
	}
	return aName < bName
}

// segmentRetry splits a "-rN" rename off a segment name: the name it was
// derived from and N (0 for a name without one).
func segmentRetry(name string) (string, int) {
	trimmed := strings.TrimSuffix(name, segmentSuffix)
	tag := ""
	if strings.HasSuffix(trimmed, AdopterSegmentTag) {
		tag = AdopterSegmentTag
		trimmed = strings.TrimSuffix(trimmed, AdopterSegmentTag)
	}
	i := strings.LastIndex(trimmed, "-r")
	if i < 0 {
		return name, 0
	}
	n, err := strconv.Atoi(trimmed[i+2:])
	if err != nil || n <= 0 {
		return name, 0
	}
	return trimmed[:i] + tag + segmentSuffix, n
}

// segment returns the named segment, adding an empty one in scan order.
func (ix *index) segment(name string) *segIndex {
	if s, ok := ix.byName[name]; ok {
		return s
	}
	stamp, _ := segmentStamp(name)
	s := &segIndex{name: name, stamp: stamp}
	i := sort.Search(len(ix.segs), func(i int) bool {
		return segLess(stamp, name, ix.segs[i].stamp, ix.segs[i].name)
	})
	ix.segs = append(ix.segs, nil)
	copy(ix.segs[i+1:], ix.segs[i:])
	ix.segs[i] = s
	ix.byName[name] = s
	ix.renumber(i)
	return s
}

func (ix *index) renumber(from int) {
	for i := from; i < len(ix.segs); i++ {
		ix.segs[i].pos = i
	}
}

func (ix *index) keyState(key Key) *keyState {
	ks, ok := ix.keys[key]
	if !ok {
		ks = &keyState{key: key}
		ix.keys[key] = ks
	}
	return ks
}

// detach removes ks's contribution to segment counters and index sets;
// attach adds it back. Every change to a key happens between the two, so the
// counters are always a pure function of the key states.
func (ix *index) detach(ks *keyState) {
	for _, o := range ks.occ {
		switch {
		case ks.quars > 0:
			o.seg.quarantined--
		case ks.seals == 0:
			o.seg.unsealed--
		}
	}
	if ks.pending {
		delete(ix.pending, ks)
		ks.pending = false
	}
	if ks.special {
		delete(ix.special, ks)
		ks.special = false
	}
	if ks.quarKey {
		ix.quarantinedKeys--
		ks.quarKey = false
	}
}

func (ix *index) attach(ks *keyState) {
	resolved := ks.quars > 0 || ks.seals > 0
	special := false
	for i := range ks.occ {
		o := &ks.occ[i]
		switch {
		case ks.quars > 0:
			o.seg.quarantined++
		case ks.seals == 0:
			o.seg.unsealed++
		}
		if resolved && o.line != nil {
			// The payload is only ever needed to re-drive an unsealed key.
			ix.payloadBytes -= int64(len(o.line))
			o.line = nil
		}
		if o.ambiguousBase != "" {
			special = true
		}
	}
	if len(ks.occ) > 0 && ks.key.Effect == EffectRoutedOfflineAdmit {
		special = true
	}
	if len(ks.occ) > 0 && !resolved {
		ix.pending[ks] = struct{}{}
		ks.pending = true
	}
	if special && len(ks.occ) > 0 {
		ix.special[ks] = struct{}{}
		ks.special = true
	}
	if ks.quars > 0 {
		ix.quarantinedKeys++
		ks.quarKey = true
	}
	if len(ks.occ) == 0 && len(ks.res) == 0 {
		delete(ix.keys, ks.key)
	}
}

// addEffect indexes one effect record of seg at byte offset off. line is
// the encoded record without its newline; the index keeps it in memory only
// while the key is unsealed and the payload budget allows. keepLine says
// line may be retained as is (it is not a reused buffer).
func (ix *index) addEffect(seg *segIndex, rec *Record, line []byte, off int64, keepLine bool) {
	key := rec.Key()
	ks := ix.keyState(key)
	ix.detach(ks)
	o := occurrence{seg: seg, ord: seg.nextOrd, off: off, n: len(line)}
	if ks.quars == 0 && ks.seals == 0 && ix.payloadBytes+int64(len(line)) <= indexPayloadMemoryBytes {
		if keepLine {
			o.line = line
		} else {
			o.line = append([]byte(nil), line...)
		}
		ix.payloadBytes += int64(len(line))
	}
	if rec.Effect == EffectRoutedClose && rec.RoutedSettleReason == RoutedSettleReasonAdmitRetryAmbiguous {
		if i := strings.LastIndex(rec.RequestID, RoutedHoldRequestIDInfix); i > 0 {
			o.ambiguousBase = rec.RequestID[:i]
		}
	}
	seg.nextOrd++
	seg.effects++
	seg.occ = append(seg.occ, ks)
	ks.occ = append(ks.occ, o)
	ix.attach(ks)
}

// addResolve indexes one seal or quarantine record of seg.
func (ix *index) addResolve(seg *segIndex, rec *Record) {
	ks := ix.keyState(rec.Key())
	ix.detach(ks)
	r := resolution{seg: seg, writtenAt: rec.WrittenAtUnixMS}
	if rec.Kind == KindQuarantine {
		r.quarantine = true
		r.reason = rec.Reason
		r.attempts = rec.Attempts
		ks.quars++
	} else {
		r.result = rec.Result
		ks.seals++
		seg.seals++
	}
	seg.resolves = append(seg.resolves, ks)
	ks.res = append(ks.res, r)
	ix.attach(ks)
}

// internConst returns the package constant equal to v, if any, so the many
// decoded copies of a record's effect name or seal result share one string.
func internConst(v string) string {
	switch v {
	case EffectSettle:
		return EffectSettle
	case EffectRoutedDispatch:
		return EffectRoutedDispatch
	case EffectRoutedClose:
		return EffectRoutedClose
	case EffectMediaAdmit:
		return EffectMediaAdmit
	case EffectMediaClose:
		return EffectMediaClose
	case EffectRoutedOfflineAdmit:
		return EffectRoutedOfflineAdmit
	case SealSettled:
		return SealSettled
	case SealUsageEvent:
		return SealUsageEvent
	case SealRefused:
		return SealRefused
	}
	return v
}

// apply indexes one decoded record of seg, read from byte offset off, as a
// full scan does.
func (ix *index) apply(seg *segIndex, rec *Record, line []byte, off int64, keepLine bool) {
	rec.Effect = internConst(rec.Effect)
	rec.Result = internConst(rec.Result)
	switch rec.Kind {
	case KindEffect:
		ix.addEffect(seg, rec, line, off, keepLine)
	case KindSeal, KindQuarantine:
		ix.addResolve(seg, rec)
	default:
		seg.malformed++
	}
}

// removeSegment drops seg and every record in it from the index.
func (ix *index) removeSegment(seg *segIndex) {
	if ix.byName[seg.name] != seg {
		return
	}
	for _, ks := range seg.occ {
		ix.detach(ks)
		for i := range ks.occ {
			if ks.occ[i].seg == seg {
				ix.payloadBytes -= int64(len(ks.occ[i].line))
				ks.occ = append(ks.occ[:i], ks.occ[i+1:]...)
				break
			}
		}
		ix.attach(ks)
	}
	for _, ks := range seg.resolves {
		ix.detach(ks)
		for i := range ks.res {
			if ks.res[i].seg == seg {
				if ks.res[i].quarantine {
					ks.quars--
				} else {
					ks.seals--
				}
				ks.res = append(ks.res[:i], ks.res[i+1:]...)
				break
			}
		}
		ix.attach(ks)
	}
	delete(ix.byName, seg.name)
	ix.segs = append(ix.segs[:seg.pos], ix.segs[seg.pos+1:]...)
	ix.renumber(seg.pos)
	seg.occ, seg.resolves = nil, nil
}

// firstOccurrence is the key's effect record a full scan meets first.
func (ks *keyState) firstOccurrence() *occurrence {
	var first *occurrence
	for i := range ks.occ {
		o := &ks.occ[i]
		if first == nil || o.seg.pos < first.seg.pos || (o.seg.pos == first.seg.pos && o.ord < first.ord) {
			first = o
		}
	}
	return first
}

// hasOccurrenceIn reports whether the key has an effect record in a segment
// keep accepts.
func (ks *keyState) hasOccurrenceIn(keep func(*segIndex) bool) bool {
	for _, o := range ks.occ {
		if keep(o.seg) {
			return true
		}
	}
	return false
}

// hasResolutionIn reports whether the key has a resolution of the given kind
// in a segment keep accepts.
func (ks *keyState) hasResolutionIn(quarantine bool, keep func(*segIndex) bool) bool {
	for _, r := range ks.res {
		if r.quarantine == quarantine && keep(r.seg) {
			return true
		}
	}
	return false
}

// segmentFile is one segment as listed in the directory.
type segmentFile struct {
	name    string
	stamp   int64
	size    int64
	modTime time.Time
}

// listSegments lists segment files in scan order, with their size and
// modification time. It reads no file. A segment removed while it is being
// listed is left out.
func listSegments(dir string) ([]segmentFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("settlement journal: read dir %s: %w", dir, err)
	}
	files := make([]segmentFile, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, segmentPrefix) || !strings.HasSuffix(name, segmentSuffix) {
			continue
		}
		// Stat, not the entry's lstat: a symlinked segment is measured by
		// what reading it returns, as buildIndex reads it.
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("settlement journal: stat segment %s: %w", filepath.Join(dir, name), err)
		}
		stamp, ok := segmentStamp(name)
		if !ok {
			slog.Warn("gateway settlement journal segment has an unparseable name; scanning it last", "segment", name)
		}
		files = append(files, segmentFile{name: name, stamp: stamp, size: info.Size(), modTime: info.ModTime()})
	}
	sort.Slice(files, func(a, b int) bool {
		return segLess(files[a].stamp, files[a].name, files[b].stamp, files[b].name)
	})
	return files, nil
}

// matches reports whether the index accounts for exactly the listed
// segments, byte for byte.
func (ix *index) matches(files []segmentFile) bool {
	n := 0
	for _, f := range files {
		if ix.unlinking[f.name] {
			continue
		}
		s, ok := ix.byName[f.name]
		if !ok || s.size != f.size {
			return false
		}
		n++
	}
	return n == len(ix.segs)
}

// buildIndex reads every segment of dir into a fresh index: the full scan.
//
// Corruption policy: a torn FINAL line in a segment is the normal crash
// signature (the fsync'd prefix is intact, the tail is not) — warn and skip.
// A parse failure anywhere ELSE means real corruption; log loudly and skip
// the line rather than aborting the pass, so one bad byte cannot strand every
// other recoverable bill.
func buildIndex(dir string) (*index, []segmentFile, error) {
	files, err := listSegments(dir)
	if err != nil {
		return nil, nil, err
	}
	ix := newIndex()
	kept := files[:0]
	var lineScratch []byte
	for _, file := range files {
		path := filepath.Join(dir, file.name)
		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue // pruned by a concurrent pass
			}
			return nil, nil, fmt.Errorf("settlement journal: open segment %s: %w", path, err)
		}
		if info, statErr := f.Stat(); statErr == nil {
			file.modTime = info.ModTime()
		} else {
			file.modTime = time.Time{}
		}
		seg := ix.segment(file.name)
		br := bufio.NewReaderSize(f, scanReadBufferBytes)
		lineNum := 0
		var read int64
		for {
			var line []byte
			var terminated bool
			var readErr error
			lineOff := read
			line, lineScratch, terminated, readErr = readJournalLine(br, lineScratch)
			read += int64(len(line))
			if readErr != nil && readErr != io.EOF {
				_ = f.Close()
				return nil, nil, fmt.Errorf("settlement journal: read segment %s: %w", path, readErr)
			}
			if !terminated {
				// A non-empty final line lacking a trailing newline is a torn append (crash signature).
				if len(line) > 0 {
					seg.tornTails++
					slog.Warn("gateway settlement journal segment has a torn final line (crash signature); skipping it",
						"segment", file.name, "bytes", len(line))
				}
				break
			}
			lineNum++
			if len(line) > 0 && line[len(line)-1] == '\n' {
				line = line[:len(line)-1]
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var rec Record
			if err := json.Unmarshal(line, &rec); err != nil || rec.Version != RecordVersion {
				seg.malformed++
				slog.Error("gateway settlement journal record is unreadable; skipping it (money effect may be unrecoverable)",
					"segment", file.name, "line", lineNum, "version", rec.Version, "error", err)
				continue
			}
			if rec.Kind != KindEffect && rec.Kind != KindSeal && rec.Kind != KindQuarantine {
				slog.Error("gateway settlement journal record has an unknown kind; skipping it",
					"segment", file.name, "line", lineNum, "kind", rec.Kind)
			}
			ix.apply(seg, &rec, line, lineOff, false)
		}
		_ = f.Close()
		seg.size = read
		file.size = read
		kept = append(kept, file)
	}
	return ix, kept, nil
}

// payloadRef is an unsealed record to decode: in memory, or at off/n in the
// named segment. revalidate marks a sealed record for ScanResult.Revalidate.
type payloadRef struct {
	line       []byte
	segment    string
	off        int64
	n          int
	revalidate bool
}

// revalidate returns the keys ScanOptions.Revalidate selects: EffectSettle
// or EffectMediaAdmit,
// an effect record, seals only, none in an adopter segment outside inherited,
// the newest at or after since (zero: any). A media admit whose every seal is
// SealRefused is left out: the coordinator refused it, so no hold exists to
// check.
func (ix *index) revalidate(since time.Time, inherited map[string]bool) map[*keyState]struct{} {
	out := map[*keyState]struct{}{}
	for _, ks := range ix.keys {
		if (ks.key.Effect != EffectSettle && ks.key.Effect != EffectMediaAdmit) || ks.quars > 0 || ks.seals == 0 || len(ks.occ) == 0 {
			continue
		}
		if ks.key.Effect == EffectMediaAdmit {
			// The job's close record, in any state, decides its hold (a
			// seal-only close key is not a close record).
			if c, ok := ix.keys[Key{AccountID: ks.key.AccountID, RequestID: ks.key.RequestID, Effect: EffectMediaClose}]; ok && len(c.occ) > 0 {
				continue
			}
		}
		adopted, refused, newest := false, true, int64(0)
		for _, r := range ks.res {
			if isOwnAdopterSegment(r.seg.name, inherited) {
				adopted = true
				break
			}
			refused = refused && r.result == SealRefused
			newest = max(newest, r.writtenAt)
		}
		if adopted || (ks.key.Effect == EffectMediaAdmit && refused) || (!since.IsZero() && newest < since.UnixMilli()) {
			continue
		}
		out[ks] = struct{}{}
	}
	return out
}

// render reduces the index to a ScanResult. modTimes come from the directory
// listing the caller just validated the index against. The Unsealed records
// are returned as references (decode them with decodeUnsealed) so the caller
// can decode them without holding the journal lock: held bytes are never
// mutated, and a pending effect's segment is never pruned.
func (ix *index) render(files []segmentFile, opts ScanOptions, inherited map[string]bool) (ScanResult, []payloadRef) {
	var result ScanResult
	modTimes := make(map[string]time.Time, len(files))
	for _, f := range files {
		modTimes[f.name] = f.modTime
	}
	for _, s := range ix.segs {
		result.Effects += s.effects
		result.Seals += s.seals
		result.Malformed += s.malformed
		result.TornTails += s.tornTails
		result.Segments = append(result.Segments, SegmentState{
			Name:        s.name,
			Effects:     s.effects,
			Unsealed:    s.unsealed,
			Quarantined: s.quarantined,
			ModTime:     modTimes[s.name],
		})
	}
	result.Quarantined = ix.quarantinedKeys

	type ordered struct {
		ks    *keyState
		first *occurrence
	}
	sortByFirst := func(set map[*keyState]struct{}) []ordered {
		out := make([]ordered, 0, len(set))
		for ks := range set {
			out = append(out, ordered{ks: ks, first: ks.firstOccurrence()})
		}
		sort.Slice(out, func(a, b int) bool {
			fa, fb := out[a].first, out[b].first
			if fa.seg.pos != fb.seg.pos {
				return fa.seg.pos < fb.seg.pos
			}
			return fa.ord < fb.ord
		})
		return out
	}
	pending := sortByFirst(ix.pending)
	lines := make([]payloadRef, 0, len(pending))
	for _, p := range pending {
		lines = append(lines, payloadRef{line: p.first.line, segment: p.first.seg.name, off: p.first.off, n: p.first.n})
	}
	if opts.Revalidate {
		sel := sortByFirst(ix.revalidate(opts.SealedSince, inherited))
		// Settle effects first: a media admit may wait a long grace and
		// must not hold a settle re-check behind the cap.
		sort.SliceStable(sel, func(a, b int) bool {
			return sel[a].ks.key.Effect == EffectSettle && sel[b].ks.key.Effect != EffectSettle
		})
		result.RevalidateTotal = len(sel)
		if opts.RevalidateLimit > 0 && len(sel) > opts.RevalidateLimit {
			sel = sel[:opts.RevalidateLimit]
		}
		for _, r := range sel {
			lines = append(lines, payloadRef{line: r.first.line, segment: r.first.seg.name, off: r.first.off, n: r.first.n, revalidate: true})
		}
	}
	for _, sp := range sortByFirst(ix.special) {
		if sp.ks.key.Effect == EffectRoutedOfflineAdmit {
			result.RoutedOfflineAdmitKeys = append(result.RoutedOfflineAdmitKeys, sp.ks.key)
		}
		if base := sp.first.ambiguousBase; base != "" {
			result.RoutedOfflineAdmitKeys = append(result.RoutedOfflineAdmitKeys,
				Key{AccountID: sp.ks.key.AccountID, RequestID: base, Effect: EffectRoutedOfflineAdmit})
		}
	}
	return result, lines
}

// decodeUnsealed decodes the rendered payloads into result.Unsealed,
// reading from dir those not held in memory.
func decodeUnsealed(dir string, result *ScanResult, refs []payloadRef) error {
	if len(refs) == 0 {
		return nil
	}
	n := 0
	for _, ref := range refs {
		if !ref.revalidate {
			n++
		}
	}
	decoded := make([]Record, len(refs))
	defer func() {
		result.Unsealed = decoded[:n]
		if n == 0 {
			result.Unsealed = nil
		}
		if n < len(refs) {
			result.Revalidate = decoded[n:]
		}
	}()
	files := map[string]*os.File{}
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	var buf []byte
	for i, ref := range refs {
		line := ref.line
		if line == nil {
			f, ok := files[ref.segment]
			if !ok {
				var err error
				if f, err = os.Open(filepath.Join(dir, ref.segment)); err != nil {
					return fmt.Errorf("%w: open segment %s: %v", errIndexPayloadUnreadable, ref.segment, err)
				}
				files[ref.segment] = f
			}
			if cap(buf) < ref.n {
				buf = make([]byte, ref.n)
			}
			buf = buf[:ref.n]
			if _, err := f.ReadAt(buf, ref.off); err != nil {
				return fmt.Errorf("%w: read segment %s: %v", errIndexPayloadUnreadable, ref.segment, err)
			}
			line = buf
		}
		if err := json.Unmarshal(line, &decoded[i]); err != nil {
			return fmt.Errorf("%w: decode record in %s: %v", errIndexPayloadUnreadable, ref.segment, err)
		}
	}
	return nil
}

// errIndexPayloadUnreadable means an indexed payload could not be read back
// as indexed: the index no longer matches the files and must be rebuilt.
var errIndexPayloadUnreadable = errors.New("settlement journal: indexed record unreadable")

// canonicalRecord returns rec as a reader of line decodes it. json.Marshal
// replaces invalid UTF-8 with U+FFFD, so for such strings the in-memory
// record and the journaled one name different keys; the index must use the
// journaled one, which is what a full scan sees.
func canonicalRecord(rec Record, line []byte) (Record, error) {
	if utf8.ValidString(rec.AccountID) && utf8.ValidString(rec.RequestID) && utf8.ValidString(rec.Effect) &&
		utf8.ValidString(rec.RoutedSettleReason) && utf8.ValidString(rec.Result) && utf8.ValidString(rec.Reason) {
		return rec, nil
	}
	var canon Record
	if err := json.Unmarshal(line, &canon); err != nil {
		return Record{}, err
	}
	return canon, nil
}

// segmentNames returns the segment file names in scan order.
func segmentNames(dir string) ([]string, error) {
	files, err := listSegments(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.name)
	}
	return names, nil
}
