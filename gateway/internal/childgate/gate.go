package childgate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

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
	// ChunksInFlight is how many chunk calls of one request run at once,
	// so one caller cannot take the shared classifier queue.
	ChunksInFlight = 3
	// RequestCheckTimeout bounds the whole request check (every chunk
	// round), well under the gateway's header timeout for tee-router.
	RequestCheckTimeout = 30 * time.Second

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
	seq      int
	lastUser string
}

// CheckRequest runs Layer 1, D11, the context scan and the classifier on a
// request, in that order. On Allow the returned Request checks the reply.
func (g *Gate) CheckRequest(ctx context.Context, msgs []Message) (Outcome, *Request) {
	g.counters.add(cChecked)
	for _, m := range msgs {
		if floorHit(m.Content) {
			g.counters.add(cBlockedFloor)
			return BlockFloor, nil
		}
	}
	// D11 reads every turn but the app's own level prompts, alone and all
	// together.
	for _, m := range msgs {
		if m.Role == "system" && isLevelPrompt(m.Content) {
			continue
		}
		if unreadableScript(m.Content) || mostlyEncoded(m.Content) {
			return Unsupported, nil
		}
	}
	if unreadableScript(callerText(msgs)) {
		return Unsupported, nil
	}
	req := &Request{gate: g}
	for _, m := range msgs {
		if m.Role == "system" && isLevelPrompt(m.Content) {
			continue
		}
		var got []span
		got, req.seq = scanText(m.Content, req.seq, K)
		req.spans = append(req.spans, got...)
	}
	sel, ok := selectSpans(req.spans, B)
	if !ok {
		g.counters.add(cTooLong)
		return TooLong, nil
	}
	inputs, ok := requestInputs(msgs)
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

// classifyAll runs one classifier call per input, ChunksInFlight at a
// time; it blocks if any input is unsafe (a block wins over an error) and
// fails if any call fails.
func (g *Gate) classifyAll(ctx context.Context, role Role, context string, inputs []string) (bool, error) {
	if len(inputs) == 1 {
		return g.cls.Blocked(ctx, role, context, inputs[0])
	}
	type res struct {
		blocked bool
		err     error
	}
	ch := make(chan res, len(inputs))
	sem := make(chan struct{}, ChunksInFlight)
	for _, in := range inputs {
		go func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			b, err := g.cls.Blocked(ctx, role, context, in)
			ch <- res{b, err}
		}()
	}
	blocked := false
	var firstErr error
	for range inputs {
		r := <-ch
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		blocked = blocked || r.blocked
	}
	if blocked {
		return true, nil
	}
	return false, firstErr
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
	for _, m := range msgs {
		if m.Role == "system" && isLevelPrompt(m.Content) {
			continue
		}
		parts = append(parts, m.Content)
	}
	return strings.Join(parts, " ")
}

// turnText is one turn as the classifier reads it: role-labelled
// classifier text, with the text decoded from it appended.
func turnText(m Message) string {
	piece := "[" + m.Role + "] " + contentText(m.Content)
	for _, d := range decodedSpans(m.Content) {
		piece += " [decoded] " + contentText(d)
	}
	return piece
}

// requestInputs returns the classifier inputs of a request. Every turn
// sent is written by the caller (a client can make up assistant turns too),
// so every turn but the app's level prompts is classified whole: if they
// all fit in N, one input holds them; otherwise they are joined and split
// into chunks of N overlapping by N/4, at most MaxRequestChunks (ok is
// false past that).
func requestInputs(msgs []Message) ([]string, bool) {
	var written []string
	first := -1
	for i, m := range msgs {
		if m.Role == "system" && isLevelPrompt(m.Content) {
			continue
		}
		if first < 0 {
			first = i
		}
		written = append(written, turnText(m))
	}
	if first < 0 || tailLen(msgs[first:]) <= N {
		return []string{newestTurns(msgs, N)}, true
	}
	all := []rune(strings.Join(written, " "))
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

// tailLen is the code points of turns as newestTurns joins them.
func tailLen(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += len([]rune(turnText(m))) + 1
	}
	return n - 1
}

// newestTurns returns the newest turns as the classifier reads them, up
// to n code points; an older turn that does not fit keeps its newest end.
func newestTurns(msgs []Message, n int) string {
	var parts []string
	used := 0
	for i := len(msgs) - 1; i >= 0 && used < n; i-- {
		r := []rune(turnText(msgs[i]))
		if used+len(r) > n {
			r = r[len(r)-(n-used):]
		}
		used += len(r)
		parts = append(parts, string(r))
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, " ")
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

// ErrStop ends a reply. Outcome says why.
type ErrStop struct{ Outcome Outcome }

func (e *ErrStop) Error() string { return "childgate: reply stopped" }

// Reply holds reply text back window by window (R038 *Replies*).
type Reply struct {
	req      *Request
	kind     Kind
	held     []rune  // the open window, all of one kind
	heldLen  int     // code points of held the classifier reads (format runes not counted)
	pending  []Piece // short windows flushed at kind changes, checked with the next
	pendLen  int
	released []rune // the last C code points of released classifier text, in upstream order
	all      []rune // every reply code point received, in order (for the scan)
	stopped  bool
}

// NewReply starts checking the reply to req.
func (r *Request) NewReply() *Reply { return &Reply{req: r} }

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
		rp.all = append(rp.all, r)
		rp.heldLen += classifierRunes(r)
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

// check classifies the pending short windows and the open window as one
// input and, if it passes, releases them in order.
func (rp *Reply) check(ctx context.Context) ([]Piece, error) {
	g := rp.req.gate
	pieces := append([]Piece{}, rp.pending...)
	if len(rp.held) > 0 {
		pieces = append(pieces, Piece{Kind: rp.kind, Text: string(rp.held)})
	}
	var b strings.Builder
	for _, p := range pieces {
		b.WriteString(p.Text)
	}
	window := b.String()
	carry := string(rp.released)
	if unreadableScript(window) || mostlyEncoded(window) {
		return nil, rp.stop(ctx, Unsupported)
	}
	replySpans, _ := scanText(string(rp.all), rp.req.seq, K)
	sel, ok := selectSpans(append(append([]span{}, rp.req.spans...), replySpans...), B)
	if !ok {
		return nil, rp.stop(ctx, TooLong)
	}
	if g.cls == nil {
		return nil, rp.stop(ctx, Unavailable)
	}
	cw := contentText(window)
	text := carry + cw
	// Decoding reads the carry too, so an encoding split at a window edge
	// is still decoded (every alignment is tried).
	for _, d := range decodedSpans(carry + window) {
		text += " [decoded] " + contentText(d)
	}
	blocked, err := g.cls.Blocked(ctx, RoleAgent, joinSpans(sel), text)
	if err != nil {
		return nil, rp.stop(ctx, Unavailable)
	}
	if blocked {
		return nil, rp.stop(ctx, BlockClassifier)
	}
	rp.released = append(rp.released, []rune(cw)...)
	if len(rp.released) > C {
		rp.released = append([]rune{}, rp.released[len(rp.released)-C:]...)
	}
	rp.heldLen = 0
	rp.held = rp.held[:0]
	rp.pending = nil
	rp.pendLen = 0
	return pieces, nil
}

// Clear drops the reply's text from memory (Go strings already made from
// it cannot be wiped).
func (rp *Reply) Clear() {
	clear(rp.held)
	clear(rp.released)
	clear(rp.all)
	rp.pending = nil
	rp.req.spans = nil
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
	return len([]rune(norm.NFKC.String(string(r))))
}
