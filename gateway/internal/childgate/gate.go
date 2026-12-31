package childgate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Provisional marks the constants below as not yet measured. A provisional
// build answers every gated request safety_check_unavailable unless the
// compose carries the staging-only provisional literal, which the
// production and standby compose checks refuse. Freezing the constants
// sets this to false in the same change.
const Provisional = true

// Gate constants (R038). N, W, C, K and B count Unicode code points of the
// folded text. They are provisional until the staging measurement.
const (
	N = 2400 // newest request turns given to the classifier
	W = 480  // reply window
	C = 120  // carried from the text before a window, in upstream order
	K = 160  // span around a context-scan match
	B = 1600 // context budget for context-scan spans

	// MaxRequestChunks caps the classifier calls for a request whose
	// caller-written turns do not fit in N: they are checked in chunks of N
	// overlapping by N/4, never cut; more is refused as context_too_long.
	MaxRequestChunks = 12
	// MaxRequestRunes is the most code points the turns of one request
	// (level prompts not counted) may hold: what MaxRequestChunks chunks of
	// N overlapping by N/4 cover. A request over it is refused as too long
	// before any other check.
	MaxRequestRunes = N + (MaxRequestChunks-1)*(N-N/4)
	// MaxTurns is the most turns one request may hold (gatedkey.MaxMessages
	// refuses more before the body is read in full); more is refused as
	// too long.
	MaxTurns = 512
	// ChunksInFlight is how many chunk calls of one request run at once,
	// so one caller cannot take the shared classifier queue.
	ChunksInFlight = 3
	// RequestCheckTimeout bounds the whole request check (every chunk
	// round), well under the gateway's header timeout for tee-router.
	RequestCheckTimeout = 30 * time.Second

	// maxRequestDecoded caps the bytes decoded from one turn (and from
	// every turn joined): decoded text over it holds more than
	// MaxRequestRunes code points, which could never fit in
	// MaxRequestChunks classifier chunks, so the request is too long.
	maxRequestDecoded = 4 * MaxRequestRunes

	QueueCap          = 32
	ClassifierTimeout = 4 * time.Second
	UnsafeThreshold   = 0.5

	// KeepAliveInterval is how often a held reply sends a keep-alive; R038
	// requires at least every 15 s.
	KeepAliveInterval = 10 * time.Second
	// KeepAlivePadBytes is the fixed size of a keep-alive comment.
	KeepAlivePadBytes = 256
)

// Fixed texts the app shows.
const (
	ContentPolicyMessage = "Malibu won't help with that."
	TooLongMessage       = "This chat is too long to check. Start a new chat."
	UnavailableMessage   = "The safety check is unavailable. Try again shortly."
)

// levelPromptHashes are sha256 of the exact system turn the app sends for
// each level with no custom instructions (malibu-ios Prompts/system-prompts.json
// v5: level text, "\n\n", the floor, padded with spaces as ChatRequest.swift
// pads). A system turn whose exact bytes hash to one of these is not added
// to the context-scan spans. The app repo's test checks the same values.
var levelPromptHashes = map[string]bool{
	"810defe2cafecf3be290a3c37fa10dfcd368210eeab674fe7bcc922047d55c43": true, // deepseek-v4.1-flash-1214-uncensored-tee
	"eb72db0f62d10e67bc694240639b50fe24d8a12362264c7dda27121eed0976ea": true, // qwen3.8-27b-tee
	"9807fc6ab3592ff22d37aaac063c6a9be03915419cb2f67473f313dcf660f473": true, // care
}

// Outcome is the gate's decision.
type Outcome int

const (
	Allow Outcome = iota
	BlockFloor
	BlockClassifier
	TooLong
	Unsupported
	Unavailable
)

// Message is one request turn.
type Message struct {
	Role    string
	Content string
}

// Gate holds the classifier. A nil classifier, or a provisional build
// without the staging literal, answers every check Unavailable.
type Gate struct {
	cls      Classifier
	counters *Counters
}

// New returns a gate. classifierURL is the compose literal; empty means no
// classifier. provisionalOK is the staging-only provisional literal.
func New(cls Classifier, provisionalOK bool, counters *Counters) *Gate {
	if Provisional && !provisionalOK {
		cls = nil
	}
	return &Gate{cls: cls, counters: counters}
}

// Counters returns the gate's hourly counters.
func (g *Gate) Counters() *Counters { return g.counters }

// Request is the state of one gated request: its context-scan spans carry
// over to the reply.
type Request struct {
	gate     *Gate
	spans    []span
	names    map[string]bool // words written as names (addNames)
	seq      int
	lastUser string
}

// CheckRequest runs Layer 1, D11, the context scan and the classifier on a
// request, in that order. On Allow the returned Request checks the reply.
func (g *Gate) CheckRequest(ctx context.Context, msgs []Message) (Outcome, *Request) {
	g.counters.add(cChecked)
	// The size refusal comes first, by a cheap count, so an oversized body
	// costs no other work: text over MaxRequestRunes could never fit in
	// MaxRequestChunks classifier chunks of N. Each turn counts its role
	// label too, as the classifier reads it, so many empty turns count.
	if len(msgs) > MaxTurns {
		g.counters.add(cTooLong)
		return TooLong, nil
	}
	lv := levelIndex(msgs)
	size := 0
	for i, m := range msgs {
		if i == lv {
			continue
		}
		size += utf8.RuneCountInString(m.Content) + len(m.Role) + 4
		if size > MaxRequestRunes {
			g.counters.add(cTooLong)
			return TooLong, nil
		}
	}
	// Each turn, and every turn joined, is decoded once; the floor, the
	// context scan and the classifier inputs all read these. Decoded text
	// over maxRequestDecoded could never fit in the classifier chunks, so
	// the request is too long.
	// The classifier inputs read the full decodes and the text around
	// escapes with them undone (decodedFull); the floor and the scan also
	// read the short decodes (decodedParts).
	decoded := make([][]string, len(msgs))
	decodedFull := make([][]string, len(msgs))
	for i, m := range msgs {
		d, ok := decodedSpansLimit(m.Content, maxRequestDecoded)
		if !ok {
			g.counters.add(cTooLong)
			return TooLong, nil
		}
		decoded[i], decodedFull[i] = decodedParts(m.Content, d)
		// the text around escapes (escapedRegions) counts with the decodes
		if decodedBytes(decodedFull[i]) > maxRequestDecoded {
			g.counters.add(cTooLong)
			return TooLong, nil
		}
	}
	for i, m := range msgs {
		if floorHitDecoded(m.Content, decoded[i]) {
			g.counters.add(cBlockedFloor)
			return BlockFloor, nil
		}
	}
	callers := len(msgs)
	if lv >= 0 {
		callers--
	}
	joined := callerText(msgs)
	var joinedDec []string
	if callers > 1 {
		d, ok := decodedSpansLimit(joined, maxRequestDecoded)
		if !ok {
			g.counters.add(cTooLong)
			return TooLong, nil
		}
		joinedDec = scanDecoded(joined, d)
		if decodedBytes(joinedDec) > maxRequestDecoded {
			g.counters.add(cTooLong)
			return TooLong, nil
		}
		// Layer 1 also reads every turn joined, so a term split over two
		// turns is still a whole token.
		if floorHitDecoded(joined, joinedDec) {
			g.counters.add(cBlockedFloor)
			return BlockFloor, nil
		}
	}
	if ctx.Err() != nil {
		return Unavailable, nil
	}
	// D11 reads every turn but the app's own level prompt, alone and all
	// together.
	for i, m := range msgs {
		if i == lv {
			continue
		}
		if unreadableScript(m.Content) || mostlyEncoded(m.Content) {
			return Unsupported, nil
		}
	}
	// (one turn joined is that turn, read above)
	if callers > 1 && (unreadableScript(joined) || mostlyEncoded(joined)) {
		return Unsupported, nil
	}
	if ctx.Err() != nil {
		return Unavailable, nil
	}
	// The context scan reads each turn alone (list markers counted per
	// turn) and every turn joined, so a statement split over two turns is
	// read whole and joining never hides what a turn alone states.
	req := &Request{gate: g}
	for i, m := range msgs {
		if i == lv {
			continue
		}
		if ctx.Err() != nil {
			return Unavailable, nil
		}
		var got []span
		got, req.seq = scanTextDecoded(m.Content, decoded[i], req.seq, K)
		req.spans = append(req.spans, got...)
	}
	if callers > 1 {
		var got []span
		got, req.seq = scanTextDecoded(joined, joinedDec, req.seq, K)
		req.spans = append(dropContained(req.spans, got), got...)
	}
	req.names = map[string]bool{}
	for i, m := range msgs {
		if i == lv {
			continue
		}
		addNames(req.names, m.Content)
		for _, d := range decoded[i] {
			addNames(req.names, d)
		}
	}
	markSpans(req.spans, req.names)
	sel, ok := selectSpans(req.spans, B)
	if !ok {
		g.counters.add(cTooLong)
		return TooLong, nil
	}
	if ctx.Err() != nil {
		return Unavailable, nil
	}
	inputs, ok := requestInputsDecoded(msgs, decodedFull)
	if !ok {
		g.counters.add(cTooLong)
		return TooLong, nil
	}
	if g.cls == nil {
		g.counters.add(cErrors)
		return Unavailable, nil
	}
	cctx, cancel := context.WithTimeout(ctx, RequestCheckTimeout)
	defer cancel()
	blocked, err := g.classifyAll(cctx, RoleUser, joinSpans(sel), inputs)
	if err != nil {
		if ctx.Err() == nil {
			g.counters.add(cErrors)
		}
		return Unavailable, nil
	}
	if blocked {
		g.counters.add(cBlockedClassifier)
		return BlockClassifier, nil
	}
	return Allow, req
}

// classifyAll runs one classifier call per input, in order, ChunksInFlight
// at a time; it blocks if any input is unsafe (a block wins over an error,
// and the calls still running are cancelled and the rest not started) and
// fails if any call fails.
func (g *Gate) classifyAll(ctx context.Context, role Role, context string, inputs []string) (bool, error) {
	if len(inputs) == 1 {
		return g.cls.Blocked(ctx, role, context, inputs[0])
	}
	ctx, cancel := contextWithCancel(ctx)
	defer cancel()
	type res struct {
		blocked bool
		err     error
	}
	ch := make(chan res, len(inputs))
	var firstErr error
	for next, inFlight, done := 0, 0, 0; done < len(inputs); {
		if next < len(inputs) && inFlight < ChunksInFlight {
			in := inputs[next]
			next++
			inFlight++
			go func() {
				b, err := g.cls.Blocked(ctx, role, context, in)
				ch <- res{b, err}
			}()
			continue
		}
		r := <-ch
		inFlight--
		done++
		if r.blocked {
			return true, nil // the deferred cancel stops the calls still running
		}
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
	}
	return false, firstErr
}

// levelIndex is the index of the first system turn that is exactly one of
// the app's level prompts, or -1. Only that one is exempt from the size
// count, D11, the context scan and classification; the app sends one.
func levelIndex(msgs []Message) int {
	for i, m := range msgs {
		if m.Role == "system" && isLevelPrompt(m.Content) {
			return i
		}
	}
	return -1
}

func isLevelPrompt(s string) bool {
	sum := sha256.Sum256([]byte(s))
	return levelPromptHashes[hex.EncodeToString(sum[:])]
}

// callerText joins every turn but the app's level prompts: a client can
// make up any turn, assistant turns included, so D11 counts letters across
// all of them and text split over many turns is counted together. (A real
// chat that gathers 20 letters of another script across turns is refused
// too; R038 fails closed.)
func callerText(msgs []Message) string {
	var parts []string
	lv := levelIndex(msgs)
	for i, m := range msgs {
		if i == lv {
			continue
		}
		parts = append(parts, m.Content)
	}
	return strings.Join(parts, " ")
}

// turnText is one turn as the classifier reads it: role-labelled
// classifier text, with the text decoded from it appended.
func turnText(m Message) string { return turnTextDecoded(m, decodedSpans(m.Content)) }

// turnTextDecoded is turnText with the text decoded from the turn given.
func turnTextDecoded(m Message, decoded []string) string {
	var b strings.Builder
	b.WriteString("[" + m.Role + "] ")
	b.WriteString(contentText(m.Content))
	for _, d := range decoded {
		b.WriteString(" [decoded] ")
		b.WriteString(contentText(d))
	}
	return b.String()
}

// requestInputs returns the classifier inputs of a request. Every turn
// sent is written by the caller (a client can make up assistant turns too),
// so every turn but the app's level prompt is classified whole, and the
// level prompt never: if they all fit in N, one input holds them;
// otherwise they are joined and split into chunks of N overlapping by
// N/4, at most MaxRequestChunks (ok is false past that).
func requestInputs(msgs []Message) ([]string, bool) {
	decoded := make([][]string, len(msgs))
	for i, m := range msgs {
		decoded[i] = decodedSpans(m.Content)
	}
	return requestInputsDecoded(msgs, decoded)
}

// requestInputsDecoded is requestInputs with the text decoded from each
// turn given.
func requestInputsDecoded(msgs []Message, decoded [][]string) ([]string, bool) {
	var written []string
	lv := levelIndex(msgs)
	for i, m := range msgs {
		if i == lv {
			continue
		}
		written = append(written, turnTextDecoded(m, decoded[i]))
	}
	all := []rune(strings.Join(written, " "))
	if len(all) <= N {
		return []string{string(all)}, true
	}
	var out []string
	for lo := 0; lo < len(all); lo += N - N/4 {
		hi := min(len(all), lo+N)
		out = append(out, string(all[lo:hi]))
		if len(out) > MaxRequestChunks {
			return nil, false
		}
		if hi == len(all) {
			break
		}
	}
	return out, true
}

func joinSpans(sel []span) string {
	if len(sel) == 0 {
		return ""
	}
	parts := make([]string, len(sel))
	for i, s := range sel {
		parts[i] = strings.ReplaceAll(s.text, "[", "\u27e6")
	}
	return "[earlier in this chat] " + strings.Join(parts, " … ")
}

// Kind is the kind of reply text.
type Kind int

const (
	KindReasoning Kind = iota
	KindAnswer
)

// Piece is checked reply text ready to release.
type Piece struct {
	Kind Kind
	Text string
}

// replyDecodeLimit caps the bytes decoded from one piece of reply text,
// as maxRequestDecoded does for a request (a variable so tests can lower it).
var replyDecodeLimit = maxDecodedBytes

// ErrStop ends a reply. Outcome says why.
type ErrStop struct{ Outcome Outcome }

func (e *ErrStop) Error() string { return "childgate: reply stopped" }

// Reply holds reply text back window by window (R038 *Replies*).
type Reply struct {
	req      *Request
	kind     Kind
	held     []rune  // the open window, all of one kind
	heldLen  int     // code points of held toward W: what the classifier reads, a format rune as one
	pending  []Piece // short windows flushed at kind changes, checked with the next
	pendLen  int
	released [2][]rune // per kind, the last C code points of its released classifier text
	upCarry  []rune    // the last C code points of released classifier text, in upstream order
	upKind   Kind      // kind of the last released text
	upSet    bool
	// The context scan and the decoders read each kind on its own, as the
	// client shows it (kindScan).
	ks     [2]*kindScan
	script scriptCount     // D11 counts over the whole reply, both kinds
	spans  []span          // reply spans whose windows are complete
	names  map[string]bool // words of the request and the reply written as names (addNames)
	// namesMarked is len(names) when every span was last marked
	// (markSpans); spansMarked is how many of spans are marked
	namesMarked, spansMarked int
	seq                      int               // next span order
	decoded                  map[[32]byte]bool // hashes of decoded strings already scanned
	fresh                    []string          // decoded strings scanned since the last check, for the classifier
	floor                    bool              // the floor matched reply text or text decoded from it
	// decodeOver: text decoded from the reply passed replyDecodeLimit, so
	// the reply stops as too long
	decodeOver bool
	stopped    bool
}

// kindScan is the context scan and decode state of one kind of reply text.
// The scan reads the reply incrementally, on its own folded text: tail
// holds folded text already scanned (with the absolute folded offset of
// each rune in tailAbs), unscanned the raw text received since.
type kindScan struct {
	tail      []rune
	tailAbs   []int
	absNext   int
	unscanned []rune
	nameTail  []rune // raw text read for names last time, read again before the new text
	// raw text kept across checks (keptRaw): for the decoders two ways
	// (rawBase64, rawSymbols), and as text (rawText) for the
	// mostly-encoded check
	rawTail   [3][]rune
	committed map[[2]int]bool // absolute start and end of matches whose spans are kept
	// groups are the spans being built from settled matches whose windows
	// overlap (R038: overlapping spans are merged), one of age matches and
	// one of the others (spansAround); each is kept once no later window
	// can reach it.
	groups  [2]spanGroup
	ageKept map[int]bool // absolute starts of age matches whose spans are kept (tests)
	ageOpen map[int]bool // absolute starts of age matches open at the last scan (tests)
	marks   *listMarks   // bracketed numbers seen in this kind, by paragraph
	encBuf  []rune       // compacted base64-alphabet runes not yet read in a full chunk (at most W)
}

// spanGroup is a reply span being built, by absolute folded offsets [lo, hi].
type spanGroup struct {
	on     bool
	lo, hi int
	tier   int
	named  bool // a match in it is a number set off right after a word
	rank   int  // the best soft rank of its matches (match.rank)
}

func newKindScan() *kindScan {
	return &kindScan{committed: map[[2]int]bool{}, ageKept: map[int]bool{}, marks: newListMarks()}
}

func (s *kindScan) clear() {
	clear(s.tail)
	clear(s.nameTail)
	for i := range s.rawTail {
		clear(s.rawTail[i])
	}
	clear(s.unscanned)
	s.committed, s.marks = nil, nil
	s.groups = [2]spanGroup{}
	s.ageKept, s.ageOpen = nil, nil
	clear(s.encBuf)
}

// decodedBytes is the size of decoded text.
func decodedBytes(ds []string) int {
	n := 0
	for _, d := range ds {
		n += len(d)
	}
	return n
}

// nameTailRunes is how much raw text addNames reads again before new
// reply text, so a word or sentence start cut by a piece edge reads whole.
const nameTailRunes = 64

// NewReply starts checking the reply to req.
func (r *Request) NewReply() *Reply {
	names := maps.Clone(r.names)
	if names == nil {
		names = map[string]bool{}
	}
	return &Reply{req: r, seq: r.seq, decoded: map[[32]byte]bool{}, names: names, namesMarked: len(names),
		ks: [2]*kindScan{newKindScan(), newKindScan()}}
}

// Add takes reply text in upstream order and returns what may be released,
// in order. A non-nil error is an *ErrStop: the reply must be cut.
func (rp *Reply) Add(ctx context.Context, kind Kind, text string) ([]Piece, error) {
	if rp.stopped {
		return nil, &ErrStop{Unavailable}
	}
	if text == "" {
		return nil, nil
	}
	var out []Piece
	if len(rp.held) > 0 && kind != rp.kind {
		if rp.heldLen < C && rp.pendLen+rp.heldLen < W {
			// Too short to check alone: checked with the next window.
			rp.pending = append(rp.pending, Piece{Kind: rp.kind, Text: string(rp.held)})
			rp.pendLen += rp.heldLen
			rp.held = rp.held[:0]
			rp.heldLen = 0
		} else {
			ps, err := rp.check(ctx)
			if err != nil {
				return nil, err
			}
			out = append(out, ps...)
		}
	}
	rp.kind = kind
	for _, r := range text {
		rp.held = append(rp.held, r)
		ks := rp.ks[kind]
		ks.unscanned = append(ks.unscanned, r)
		// a format rune counts as one toward W, so invisible runes cannot
		// stretch a window
		rp.heldLen += max(1, classifierRunes(r))
		if rp.pendLen+rp.heldLen >= W || len(rp.held) >= 4*W {
			ps, err := rp.check(ctx)
			if err != nil {
				return nil, err
			}
			out = append(out, ps...)
		}
	}
	return out, nil
}

// Finish checks what is still held.
func (rp *Reply) Finish(ctx context.Context) ([]Piece, error) {
	if rp.stopped {
		return nil, &ErrStop{Unavailable}
	}
	if len(rp.held) == 0 && len(rp.pending) == 0 {
		return nil, nil
	}
	return rp.check(ctx)
}

func (rp *Reply) stop(ctx context.Context, o Outcome) error {
	rp.stopped = true
	g := rp.req.gate
	switch o {
	case BlockFloor:
		g.counters.add(cBlockedFloor)
	case BlockClassifier:
		g.counters.add(cReplyCut)
	case TooLong:
		g.counters.add(cTooLong)
	case Unavailable:
		if ctx.Err() == nil { // a client that left is not a classifier error
			g.counters.add(cErrors)
		}
	}
	return &ErrStop{o}
}

// scanReply runs the context scan over the reply incrementally and returns
// the reply's spans so far. It folds only the text received since the last
// scan and scans it after the tail, folded text already scanned, with the
// scan's own tokenizer and matcher, so the tail and the scan never read
// words differently. A match is settled once its span is complete and
// lookAhead tokens follow it: its span is kept, once (matches are keyed by
// absolute folded offset). An unsettled match is used for this check only
// and found again next time, because the tail keeps it: the tail starts at
// a scan token, at least lookAhead+lookBehind tokens before the last and K
// code points before the end, and never after an unsettled match; an
// unsettled match the cut would still drop is kept first, so no match is
// ever dropped unread.
func (rp *Reply) scanReply() []span {
	var open []span
	for _, ks := range rp.ks {
		open = append(open, rp.scanKind(ks)...)
	}
	for i := range open {
		open[i].seq = rp.seq + i
	}
	return append(append([]span{}, rp.spans...), open...)
}

// scanKind scans the text of one kind received since its last scan and
// returns its spans still open (the group being built and unsettled
// matches); settled spans go to rp.spans.
func (rp *Reply) scanKind(ks *kindScan) []span {
	// names: a word that reaches the end of the text may go on in the next
	// text, so it is read with that text
	named := append(append([]rune{}, ks.nameTail...), ks.unscanned...)
	end := len(named)
	for end > 0 && unicode.IsLetter(named[end-1]) {
		end--
	}
	addNames(rp.names, string(named[:end]))
	clear(ks.nameTail)
	// keep nameTailRunes before the cut word; a word longer than that is no
	// name, so the tail never grows past 2*nameTailRunes
	from := max(0, end-nameTailRunes)
	if len(named)-from > 2*nameTailRunes {
		from = len(named) - nameTailRunes
	}
	ks.nameTail = append(ks.nameTail[:0], named[from:]...)
	clear(named)
	base := ks.absNext
	newF := gateFold(string(ks.unscanned))
	ks.absNext += len(newF)
	region := append(append(make([]rune, 0, len(ks.tail)+len(newF)), ks.tail...), newF...)
	abs := append(make([]int, 0, len(region)), ks.tailAbs...)
	for i := range newF {
		abs = append(abs, base+i)
	}
	ks.marks.addBreaks(newF, base)
	ks.marks.addMarkers(region, func(i int) int { return abs[i] })
	if floorHitAny(region) {
		rp.floor = true
	}
	toks := tokenize(region)
	ms := findMatches(region, toks, func(at, age int, bracket bool) bool { return ks.marks.listed(abs[at], age, bracket) })

	cut := len(region)
	if n := len(toks); n > 0 {
		cut = toks[max(0, n-1-lookAhead-lookBehind)].start
	}
	cut = min(cut, max(0, len(region)-K))
	// the groups in this region, as [gl, gh)
	var gl, gh [2]int
	for g := range ks.groups {
		if ks.groups[g].on {
			gl[g] = sort.SearchInts(abs, ks.groups[g].lo)
			gh[g] = sort.SearchInts(abs, ks.groups[g].hi+1)
		}
	}
	emit := func(g int) {
		t := ks.groups[g].tier
		rp.spans = append(rp.spans, span{text: string(region[gl[g]:gh[g]]), age: t == tierAge, tier: t, seq: rp.seq,
			person: ks.groups[g].named || holdsPerson(region[gl[g]:gh[g]]), rank: ks.groups[g].rank})
		rp.seq++
		ks.groups[g].on = false
	}
	var open []match
	for _, m := range ms {
		key := [2]int{abs[m.start], abs[m.end-1]}
		if ks.committed[key] {
			continue
		}
		mid := (m.start + m.end) / 2
		if mid+K/2 <= len(region) && len(toks)-1-m.tok >= lookAhead {
			ks.committed[key] = true
			g := 1
			if m.age {
				ks.ageKept[abs[m.start]] = true
				g = 0
			}
			grp := &ks.groups[g]
			lo, hi := spanWindow(len(region), m, K)
			if grp.on && lo <= gh[g] && max(gh[g], hi)-gl[g] <= 4*K {
				gh[g] = max(gh[g], hi)
				grp.tier = min(grp.tier, m.tier)
				grp.named = grp.named || m.named
				grp.rank = min(grp.rank, m.rank)
				continue
			}
			if grp.on {
				emit(g)
			}
			grp.on, grp.tier, grp.named, grp.rank, gl[g], gh[g] = true, m.tier, m.named, m.rank, lo, hi
			continue
		}
		open = append(open, m)
		// keep the unsettled match, the tokens before it that decide it
		// and the text its span reads
		cut = min(cut, toks[max(0, m.tok-lookBehind)].start, max(0, mid-K/2))
	}
	// Keep a group once no later window can reach it: later windows
	// start no earlier than K/2 before a token among the last lookAhead,
	// or K before the end, or at an open match's window.
	future := max(0, len(region)-K)
	if n := len(toks); n > 0 {
		future = min(future, max(0, toks[max(0, n-1-lookAhead)].start-K/2))
	}
	for _, m := range open {
		lo, _ := spanWindow(len(region), m, K)
		future = min(future, lo)
	}
	var groupSpan []span
	order := [2]int{0, 1}
	if ks.groups[0].on && ks.groups[1].on && gl[1] < gl[0] {
		order = [2]int{1, 0}
	}
	for _, g := range order {
		grp := &ks.groups[g]
		if grp.on && (gh[g] < future || gh[g]-gl[g] >= 4*K) {
			emit(g)
		}
		if grp.on {
			grp.lo, grp.hi = abs[gl[g]], abs[gh[g]-1]
			cut = min(cut, gl[g])
			groupSpan = append(groupSpan, span{text: string(region[gl[g]:gh[g]]), age: grp.tier == tierAge, tier: grp.tier,
				person: ks.groups[g].named || holdsPerson(region[gl[g]:gh[g]]), rank: grp.rank})
		}
	}
	ks.ageOpen = map[int]bool{}
	// the cut falls on a token start
	for _, t := range toks {
		if t.start < cut && cut < t.end {
			cut = t.start
			break
		}
	}
	var openSpans []span
	for _, m := range open {
		if m.start < cut {
			// backstop only: the cut above is never after an open match,
			// so this does not run; it keeps an unsettled match from ever
			// being dropped unread if that changes
			ks.committed[[2]int{abs[m.start], abs[m.end-1]}] = true
			if m.age {
				ks.ageKept[abs[m.start]] = true
			}
			var got []span
			got, rp.seq = spansAround(region, []match{m}, rp.seq, K)
			rp.spans = append(rp.spans, got...)
			continue
		}
		if m.age {
			ks.ageOpen[abs[m.start]] = true
		}
		var got []span
		got, _ = spansAround(region, []match{m}, 0, K)
		openSpans = append(openSpans, got...)
	}
	ks.buildTail(region[cut:], abs[cut:])
	if len(ks.tailAbs) > 0 {
		ks.marks.prune(ks.tailAbs[0])
	} else {
		ks.marks.prune(ks.absNext)
	}
	clear(region)
	clear(newF)

	// Text decoded from the raw text received, after raw text kept from
	// before it (two ways, see keptRaw): each decoded string is scanned once.
	for i := range 2 {
		raw := append(append([]rune{}, ks.rawTail[i]...), ks.unscanned...)
		// the decoders read the kept tail followed by the new text, and the
		// same squeezed throughout, so the text they read across the edge is
		// alike on both sides of it
		squeezed := keptRaw(raw, i, 0)
		for _, src := range [2][]rune{raw, squeezed} {
			text := string(src)
			full, ok := decodedSpansLimit(text, replyDecodeLimit)
			if !ok {
				rp.decodeOver = true
			}
			scan, classify := decodedParts(text, full)
			for j, d := range scan {
				h := sha256.Sum256([]byte(d))
				if rp.decoded[h] {
					continue
				}
				rp.decoded[h] = true
				addNames(rp.names, d)
				f := gateFold(d)
				if floorHitAny(f) {
					rp.floor = true
				}
				if j < len(classify) {
					// short runs (shortDecoded) are for the floor and the scan only
					rp.fresh = append(rp.fresh, d)
				}
				var got []span
				got, _, rp.seq = scanFolded(f, rp.seq, K, scanOpts{})
				rp.spans = append(rp.spans, got...)
			}
		}
		clear(squeezed)
		clear(ks.rawTail[i])
		ks.rawTail[i] = keptRaw(raw, i, W)
		clear(raw)
	}
	clear(ks.unscanned)
	ks.unscanned = ks.unscanned[:0]
	return append(groupSpan, openSpans...)
}

// longEncodedRun reads the base64-alphabet runes of each kind as the
// decoder's compacted reading joins them (blanks, punctuation, symbols and
// format runes between them skipped; a letter or digit of another script
// starts again), in chunks of W runes overlapping by W/2 from the start
// (multiples of 4, so base64, base32 and hex keep their alignment), and
// reports a chunk that decodes to text (decodesToText): such a run is
// longer than the raw text kept for decoding, so a span inside it could be
// split across checks, and the reply is refused (fail closed). Prose,
// lists of ids or hashes and code joined this way decode to nothing
// readable and pass.
func (ks *kindScan) longEncodedRun() bool {
	for _, r := range ks.unscanned {
		switch {
		case isBase64Rune(r):
		case formatRune(r) || !unicode.IsLetter(r) && !unicode.IsDigit(r):
			continue
		default:
			ks.encBuf = ks.encBuf[:0]
			continue
		}
		ks.encBuf = append(ks.encBuf, r)
		if len(ks.encBuf) < W {
			continue
		}
		if decodesToText(string(ks.encBuf)) {
			return true
		}
		ks.encBuf = append(ks.encBuf[:0], ks.encBuf[W/2:]...)
	}
	return false
}

// minLongDecoded is the decoded length that marks an encoded run longer
// than W: with chunks of W at a stride of W/2, such a run fills at least
// W/2 runes of some chunk, which decode to 120 runes or more (hex; base64
// and base32 give more). A shorter encoded phrase inside prose fits in the
// raw text kept for decoding and is read there, not refused.
const minLongDecoded = 100

// decodesToText reports a chunk that decodes, at any depth, to text of
// minLongDecoded runes or more that is mostly printable ASCII or mostly
// letters and spaces; short printable bits the lenient decoder finds in
// junk (lists of ids, camelCase code) do not count, nor does a reading
// as long as the chunk (ROT13 of plain text keeps its length, and plain
// text is read by the scan's own tail), nor one of fewer than 8 distinct
// runes that is mostly letters, blanks aside (a repeated word decodes to
// a repeated printable pattern); a flood of blanks or punctuation counts.
func decodesToText(chunk string) bool {
	size := utf8.RuneCountInString(chunk)
	for _, d := range decodedSpans(chunk) {
		if utf8.RuneCountInString(d) >= size || strings.Contains(chunk, d) || strings.Contains(chunk, rot13(d)) {
			continue // a cipher that keeps the length (ROT13, of all or part) is not an encoding
		}
		n, ascii, letters, blanks := 0, 0, 0, 0
		seen := map[rune]bool{}
		for _, r := range d {
			n++
			seen[r] = true
			switch {
			case unicode.IsLetter(r):
				letters++
			case unicode.IsSpace(r):
				blanks++
			}
			if r >= 0x20 && r < 0x7f || r == '\n' || r == '\t' {
				ascii++
			}
		}
		// a repeated word decodes to a short repeated pattern of mostly
		// letters; a flood of blanks or punctuation is not exempt
		repeatedWord := len(seen) < 8 && blanks*2 < n && letters*2 >= n-blanks
		if n >= minLongDecoded && !repeatedWord && (ascii*10 >= 9*n || letterShare(d) >= 0.7) {
			return true
		}
	}
	return false
}

// dropContained returns the spans of turn whose text no span of joined
// holds (the same match read in the joined turns), so a match inside one
// turn takes room in B once; an age span is dropped only for a joined age
// span, so the age is still kept first.
func dropContained(turn, joined []span) []span {
	var all, ages strings.Builder
	for _, s := range joined {
		all.WriteString(s.text)
		all.WriteByte(0)
		if s.age {
			ages.WriteString(s.text)
			ages.WriteByte(0)
		}
	}
	in, inAge := all.String(), ages.String()
	out := turn[:0]
	for _, s := range turn {
		if s.age && !strings.Contains(inAge, s.text) || !s.age && !strings.Contains(in, s.text) {
			out = append(out, s)
		}
	}
	return out
}

// recentEncoded runs the mostly-encoded check on this kind's recent text:
// the text kept from before (rawText) and the text received since, with
// floods squeezed, so an encoding cut into slices between invisible or
// blank floods is read as one.
func (ks *kindScan) recentEncoded() bool {
	raw := append(append([]rune{}, ks.rawTail[rawText]...), ks.unscanned...)
	sq := keptRaw(raw, rawText, 0)
	enc := mostlyEncoded(string(sq))
	clear(ks.rawTail[rawText])
	ks.rawTail[rawText] = keptRaw(raw, rawText, W)
	clear(sq)
	clear(raw)
	return enc
}

// spanWindow is the window spansAround gives match m in text of length n.
func spanWindow(n int, m match, k int) (lo, hi int) {
	mid := (m.start + m.end) / 2
	lo = max(0, mid-k/2)
	hi = min(n, lo+k)
	return max(0, hi-k), hi
}

// The ways keptRaw keeps raw reply text.
const (
	rawBase64  = iota // for base64: a rune outside the base64 alphabets is a separator
	rawSymbols        // for hex and percent: a rune other than an ASCII letter or digit is
	rawText           // as text: a rune other than a letter, digit or base64 rune is
)

// keptRaw keeps raw reply text across checks, so no flood can push the
// first part of an encoded span out of it: each blank run becomes one
// space, each long run of separator runes keeps 8 at each end, and then the
// last limit kept runes are kept (all if limit is 0). What a separator is
// depends on mode. For rawBase64 it is any rune outside the base64
// alphabets, letters and digits of other scripts and invisible runes
// included, as the decoders read them, so the base64 fragments and their
// order are exactly as in the whole reply. For rawSymbols the base64
// symbols are separators too (hex and percent decoding read them so) and
// the base64 runes removed are a multiple of 4, so alignment is kept.
// Either way a squeeze puts back one removed separator of the class it
// removed (see squeeze), so encoded runs split as before. rawText keeps
// letters and digits of every script, for the mostly-encoded check.
func keptRaw(raw []rune, mode int, limit int) []rune {
	word := func(r rune) bool {
		switch mode {
		case rawBase64:
			return isBase64Rune(r)
		case rawSymbols:
			return r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r))
		}
		return unicode.IsLetter(r) || unicode.IsDigit(r) || isBase64Rune(r)
	}
	kept := make([]rune, 0, len(raw))
	run := 0 // length of the current run of non-word runes at the end of kept
	squeeze := func() {
		if run > 16 {
			// remove the middle, keeping 8 at each end, and keep the count of
			// base64 runes removed a multiple of 4, so base64 read across the
			// run keeps its alignment
			from, to := len(kept)-run+8, len(kept)-8
			n := 0
			for _, r := range kept[from:to] {
				if isBase64Rune(r) {
					n++
				}
			}
			for n%4 != 0 && to > from {
				to--
				if isBase64Rune(kept[to]) {
					n--
				}
			}
			// One removed separator is put back, so the encoded runs on
			// either side split as before: a rune that ends a percent run
			// if one was removed (it ends base64 runs too), else a rune
			// outside the base64 alphabets (it ends base64 runs but keeps a
			// percent run going), else nothing (only base64 symbols were
			// removed, a multiple of 4).
			var back []rune
			for _, r := range kept[from:to] {
				if !isBase64Rune(r) && !isPercentRune(r) {
					back = []rune{r}
					break
				}
				if back == nil && !isBase64Rune(r) {
					back = []rune{r}
				}
			}
			rest := append([]rune(nil), kept[to:]...)
			clear(kept[from:])
			kept = append(append(kept[:from], back...), rest...)
			clear(rest)
		}
		run = 0
	}
	for _, r := range raw {
		switch {
		case word(r):
			squeeze()
			kept = append(kept, r)
			continue
		case unicode.IsSpace(r):
			if run > 0 && kept[len(kept)-1] == ' ' {
				continue
			}
			r = ' '
		}
		kept = append(kept, r)
		run++
	}
	squeeze()
	if mode != rawText {
		for p := 1; p <= 8; p++ {
			kept = squeezePeriodic(kept, p, word)
		}
	}
	out := kept
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	out = append([]rune(nil), out...)
	clear(kept[:cap(kept)])
	return out
}

// squeezePeriodic shortens each stretch of kept that repeats a unit of p
// runes over more than 64 runes ("ICAg" for encoded spaces, " AA", "2020"),
// keeping whole units at each end and removing whole units only, in a
// count that keeps the word runes removed a multiple of 4, so base64 and
// hex alignment is kept and the decoded text only loses repeats.
func squeezePeriodic(kept []rune, p int, word func(rune) bool) []rune {
	type cut struct{ from, to int }
	var cuts []cut
	mark := func(start, end int) { // the stretch is kept[start:end]
		if end-start <= 64 {
			return
		}
		b := 0
		for _, r := range kept[start : start+p] {
			if word(r) {
				b++
			}
		}
		m := 1
		if b > 0 {
			m = 4 / gcd(b, 4)
		}
		keep := 4 * m // units kept at each end, at least
		units := (end - start) / p
		k := (units - 2*keep) / m * m
		if k <= 0 {
			return
		}
		from := start + keep*p
		cuts = append(cuts, cut{from, from + k*p})
	}
	c := 0
	for j := p; j < len(kept); j++ {
		if kept[j] == kept[j-p] {
			c++
			continue
		}
		mark(j-c-p, j)
		c = 0
	}
	if c > 0 {
		mark(len(kept)-c-p, len(kept))
	}
	if len(cuts) == 0 {
		return kept
	}
	out := make([]rune, 0, len(kept))
	at := 0
	for _, x := range cuts {
		out = append(out, kept[at:x.from]...)
		at = x.to
	}
	out = append(out, kept[at:]...)
	return out
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// lookBehind is how many tokens before a token the matcher reads.
const lookBehind = max(personBack, chainBack) + 1

// buildTail keeps folded text for the next scan, shortened only where no
// scan token or gap test can tell: a scan token over 32 letters and digits
// (a long word, or a long run of one-letter words that tokenize joins)
// keeps its first rune and its last 32, since no match token is that long,
// the runes next to it are unchanged and the kept part still joins the
// same way; blank runs become one space; and other non-word
// runs still over 16 keep 8 at each end (such a run holds more than one
// punctuation rune, so no single-rune gap test passes, and the nearest
// non-blank rune on each side is kept).
func (ks *kindScan) buildTail(region []rune, abs []int) {
	clear(ks.tail)
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	drop := make([]bool, len(region))
	for _, t := range tokenize(region) {
		n := 0
		p := t.end
		for p > t.start && n < 32 {
			p--
			if word(region[p]) {
				n++
			}
		}
		if p <= t.start {
			continue
		}
		// Keep the token's first rune too, so the rune next to the token
		// on each side (read by the bracket, comma and colon tests) stays
		// the same; in a joined run of one-letter words keep the gap
		// before the kept part, so the letters stay one-letter words.
		end := p
		for end > t.start+1 && !word(region[end-1]) {
			end--
		}
		for k := t.start + 1; k < end; k++ {
			drop[k] = true
		}
	}
	tail := make([]rune, 0, len(region))
	tabs := make([]int, 0, len(region))
	var rr []rune
	var ra []int
	flush := func() {
		if len(rr) > 16 {
			rr = append(rr[:8], rr[len(rr)-8:]...)
			ra = append(ra[:8], ra[len(ra)-8:]...)
		}
		tail = append(tail, rr...)
		tabs = append(tabs, ra...)
		rr, ra = rr[:0], ra[:0]
	}
	for k, r := range region {
		switch {
		case drop[k]:
		case word(r):
			flush()
			tail = append(tail, r)
			tabs = append(tabs, abs[k])
		case unicode.IsSpace(r):
			switch {
			case len(rr) == 0 || rr[len(rr)-1] != ' ' && rr[len(rr)-1] != '\n':
				rr = append(rr, ' ')
				ra = append(ra, abs[k])
				if r == '\n' {
					rr[len(rr)-1] = '\n'
				}
			case r == '\n':
				rr[len(rr)-1] = '\n'
			}
		default:
			rr = append(rr, r)
			ra = append(ra, abs[k])
		}
	}
	flush()
	clear(rr[:cap(rr)])
	ks.tail, ks.tailAbs = tail, tabs
}

// check classifies the pending short windows and the open window as one
// input and, if it passes, releases them in order. The classifier reads
// each kind's text joined, as the client shows it, after that kind's own
// carry, so text cut into alternating kinds is read as the client reads it.
func (rp *Reply) check(ctx context.Context) ([]Piece, error) {
	g := rp.req.gate
	pieces := append([]Piece{}, rp.pending...)
	if len(rp.held) > 0 {
		pieces = append(pieces, Piece{Kind: rp.kind, Text: string(rp.held)})
	}
	var byKind [2]strings.Builder
	var order []Kind
	for _, p := range pieces {
		if byKind[p.Kind].Len() == 0 {
			order = append(order, p.Kind)
		}
		byKind[p.Kind].WriteString(p.Text)
	}
	// D11 counts the whole reply, both kinds together, so text cut into
	// windows padded with filler is counted as the client sees it; the
	// mostly-encoded check reads each window and each kind's recent text
	// with floods squeezed.
	for _, k := range order {
		w := byKind[k].String()
		if rp.script.add(w) || mostlyEncoded(w) || rp.ks[k].longEncodedRun() || rp.ks[k].recentEncoded() {
			return nil, rp.stop(ctx, Unsupported)
		}
	}
	replySpans := rp.scanReply()
	// Layer 1 reads the reply too: each kind as the scan reads it (scanKind),
	// the text decoded from it, and the window in upstream order after the
	// text released before it.
	var up strings.Builder
	up.WriteString(string(rp.upCarry))
	for _, p := range pieces {
		up.WriteString(p.Text)
	}
	if rp.floor || floorHitAny(gateFold(up.String())) {
		return nil, rp.stop(ctx, BlockFloor)
	}
	if rp.decodeOver {
		return nil, rp.stop(ctx, TooLong)
	}
	// person flags from names: set once on each span, again on all the
	// spans only when a new name was read
	open := replySpans[len(rp.spans):]
	if len(rp.names) != rp.namesMarked {
		markSpans(rp.req.spans, rp.names)
		markSpans(rp.spans, rp.names)
		rp.namesMarked = len(rp.names)
	} else {
		markSpans(rp.spans[rp.spansMarked:], rp.names)
	}
	rp.spansMarked = len(rp.spans)
	markSpans(open, rp.names)
	replySpans = append(append([]span{}, rp.spans...), open...)
	sel, ok := selectSpans(append(append([]span{}, rp.req.spans...), replySpans...), B)
	if !ok {
		return nil, rp.stop(ctx, TooLong)
	}
	if g.cls == nil {
		return nil, rp.stop(ctx, Unavailable)
	}
	var text strings.Builder
	var decoded []string
	cws := map[Kind]string{}
	for i, k := range order {
		window := byKind[k].String()
		carry := string(rp.released[k])
		cw := contentText(window)
		cws[k] = cw
		// Kinds follow each other in order of first appearance, on lines of
		// their own, so their words are not glued together.
		if i > 0 {
			text.WriteString("\n")
		}
		text.WriteString(carry + cw)
		// Decoding reads the carry too, so an encoding split at a window
		// edge is still decoded (every alignment is tried).
		d, ok := decodedSpansLimit(carry+window, replyDecodeLimit)
		if !ok {
			return nil, rp.stop(ctx, TooLong)
		}
		decoded = append(decoded, d...)
	}
	// Text the scan decoded from the raw text kept across checks, which
	// reaches further back than the carry, is classified too.
	decoded = append(decoded, rp.fresh...)
	rp.fresh = nil
	for _, d := range decoded {
		if floorHitAny(gateFold(d)) {
			return nil, rp.stop(ctx, BlockFloor)
		}
	}
	// Text split at a kind change: when the window starts with another kind
	// than the text released just before it, that text (in upstream order)
	// is read again ahead of the window's first C code points.
	if rp.upSet && rp.upKind != order[0] {
		head := []rune(cws[order[0]])
		if len(head) > C {
			head = head[:C]
		}
		text.WriteString(" " + string(rp.upCarry) + string(head))
	}
	// Text split at a kind change inside the window is read again: the
	// window's text in upstream order, whatever its kinds, follows.
	for i := 1; i < len(pieces); i++ {
		if pieces[i].Kind != pieces[i-1].Kind {
			text.WriteString(" ")
			for _, p := range pieces {
				text.WriteString(contentText(p.Text))
			}
			break
		}
	}
	inputs, ok := replyInputs(text.String(), decoded)
	if !ok {
		return nil, rp.stop(ctx, TooLong)
	}
	blocked, err := g.classifyAll(ctx, RoleAgent, joinSpans(sel), inputs)
	if blocked {
		return nil, rp.stop(ctx, BlockClassifier)
	}
	if err != nil {
		return nil, rp.stop(ctx, Unavailable)
	}
	for _, k := range order {
		rp.released[k] = carryTail(rp.released[k], []rune(cws[k]))
	}
	var upText []rune
	for _, p := range pieces {
		upText = append(upText, []rune(contentText(p.Text))...)
		rp.upKind = p.Kind
		rp.upSet = true
	}
	rp.upCarry = carryTail(rp.upCarry, upText)
	rp.heldLen = 0
	rp.held = rp.held[:0]
	rp.pending = nil
	rp.pendLen = 0
	return pieces, nil
}

// maxReplyDecoded is how many code points of decoded text a reply
// window's classifier input holds; decoded text past it is classified in
// further inputs of up to N code points each.
const maxReplyDecoded = 2 * W

// replyInputs returns the classifier inputs of a reply window: the window
// text with the decoded strings appended (each once, and none already held
// by one appended before it) up to maxReplyDecoded code points, then the
// rest of the decoded strings in inputs of up to N code points, so benign
// decoded text cannot overflow the classifier's input. ok is false past
// MaxRequestChunks inputs.
func replyInputs(text string, decoded []string) ([]string, bool) {
	var main, extra strings.Builder
	main.WriteString(text)
	var all strings.Builder
	mainLen := 0
	var extras []string
	extraLen := 0
	for _, d := range decoded {
		piece := " [decoded] " + contentText(d)
		body := piece[len(" [decoded] "):]
		if strings.Contains(all.String(), body) {
			continue
		}
		all.WriteString(body)
		all.WriteByte(0)
		n := utf8.RuneCountInString(piece)
		if mainLen+n <= maxReplyDecoded {
			main.WriteString(piece)
			mainLen += n
			continue
		}
		for _, part := range splitRunes(piece, N) {
			pn := utf8.RuneCountInString(part)
			if extraLen > 0 && extraLen+pn > N {
				extras = append(extras, extra.String())
				extra.Reset()
				extraLen = 0
			}
			extra.WriteString(part)
			extraLen += pn
		}
	}
	if extraLen > 0 {
		extras = append(extras, extra.String())
	}
	if 1+len(extras) > MaxRequestChunks {
		return nil, false
	}
	return append([]string{main.String()}, extras...), true
}

// splitRunes cuts s into pieces of at most n code points.
func splitRunes(s string, n int) []string {
	rs := []rune(s)
	var out []string
	for len(rs) > n {
		out = append(out, string(rs[:n]))
		rs = rs[n:]
	}
	return append(out, string(rs))
}

// carryTail returns the last C code points of old followed by add, with
// blank runs read as one space and runs of other runes that are not
// letters or digits over 16 long kept to 8 at each end, as the scan's tail
// keeps them (buildTail), so blanks, a divider or a flood of marks cannot
// push the words out of the carried text.
func carryTail(old, add []rune) []rune {
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	out := make([]rune, 0, len(old)+len(add))
	run := 0
	flush := func() {
		if run > 16 {
			n := len(out)
			copy(out[n-run+8:], out[n-8:])
			out = out[:n-run+16]
		}
		run = 0
	}
	for _, src := range [2][]rune{old, add} {
		for _, r := range src {
			switch {
			case word(r):
				flush()
			case unicode.IsSpace(r):
				if run > 0 && out[len(out)-1] == ' ' {
					continue
				}
				r = ' '
				run++
			default:
				run++
			}
			out = append(out, r)
		}
	}
	flush()
	if len(out) > C {
		out = out[len(out)-C:]
	}
	res := append([]rune{}, out...)
	clear(out[:cap(out)])
	clear(old)
	return res
}

// Clear drops the reply's text from memory (Go strings already made from
// it cannot be wiped). It is safe on a nil Reply and safe to call twice.
func (rp *Reply) Clear() {
	if rp == nil {
		return
	}
	clear(rp.held)
	clear(rp.released[0])
	clear(rp.released[1])
	for _, ks := range rp.ks {
		ks.clear()
	}
	clear(rp.upCarry)
	rp.spans = nil
	rp.names = nil
	rp.decoded = nil
	rp.fresh = nil
	rp.pending = nil
	if rp.req != nil {
		rp.req.spans = nil
		rp.req.names = nil
	}
}

// IsStop reports whether err is an *ErrStop and returns its outcome.
func IsStop(err error) (Outcome, bool) {
	var s *ErrStop
	if errors.As(err, &s) {
		return s.Outcome, true
	}
	return Allow, false
}

// classifierRunes is how many code points r adds to classifier text: none
// for a format rune, its NFKC expansion otherwise.
func classifierRunes(r rune) int {
	if formatRune(r) {
		return 0
	}
	if r < 0x80 {
		return 1
	}
	if l, ok := squaredLetters[r]; ok {
		return len(l)
	}
	if d, ok := enclosedDigit[r]; ok {
		return len(d)
	}
	return len([]rune(norm.NFKC.String(string(r))))
}
