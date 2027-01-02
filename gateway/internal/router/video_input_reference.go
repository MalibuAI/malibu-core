package router

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"image"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Start and end frames for image-to-video (SPEC-006-R033 item 2a).
//
// The video upstream takes a start frame only as an https URL it downloads
// itself; it refuses file uploads and data URLs. The gateway therefore
// holds a validated upload in memory only (never on disk) and serves it at
// an unguessable capability URL on the buyer host until the upstream has
// fetched it:
//
//   - memory: every held frame counts against one global byte budget
//     (router_backend.video_input_reference_max_total_bytes), and an
//     account holds at most inputRefPerAccount frames at a time
//     (inputRefPerAccountEndFrames for a model that takes end frames) and
//     at most inputRefPerAccountBytes, so uploads cannot exhaust the
//     gateway's RAM and two accounts cannot fill the default budget. A
//     create with both a start and an end frame holds two frames, each
//     with its own reservation;
//   - lifetime: a frame is dropped when the upstream create fails, when the
//     job reaches a decided close, after inputRefTTL, or after
//     inputRefMaxFetches GETs, whichever comes first;
//   - serving: only the sniffed image type, with nosniff, no-store and a
//     sandbox CSP. The token is never logged; the map is keyed by its hash.

const (
	inputRefPathPrefix = "/v1/videos/input-reference/"
	inputRefTTL        = 15 * time.Minute
	// inputRefMaxFetches bounds the GETs (and HEADs) of one frame. Some
	// upstreams fetch a frame several times for one job (a probe, a worker
	// fetch, a retry), so the cap leaves room above the most seen.
	inputRefMaxFetches = 10
	// inputRefPerAccount is the frames one account may hold for models
	// that take start frames only.
	inputRefPerAccount = 2
	// inputRefPerAccountEndFrames is the frames one account may hold when
	// the create's model also takes end frames: a start and an end frame
	// for each of the default two active video jobs. inputRefPerAccountBytes
	// still applies, so the extra frames fit only once earlier frames have
	// shrunk to their real size.
	inputRefPerAccountEndFrames = 4
	// inputRefTokenBytes of randomness: 256 bits, base64url without padding.
	inputRefTokenBytes = 32
	// inputRefMultipartOverhead covers the text fields and part headers of
	// a multipart create that carries a start or end frame.
	inputRefMultipartOverhead = 64 << 10
	// inputRefChunk is the read and storage unit of a frame. A frame is
	// kept as the chunks it was read into, never copied, so it holds at
	// most one chunk of slack over its size.
	inputRefChunk = 256 << 10
	// inputRefReserve is what one frame reserves while it is read: the
	// largest frame, plus one byte to detect an oversized one, rounded up
	// to whole chunks.
	inputRefReserve = (config.MaxVideoInputReferenceBytes + 1 + inputRefChunk - 1) / inputRefChunk * inputRefChunk
	// inputRefPerAccountBytes caps what one account reserves or holds: two
	// frames being read at once, as before end frames. With the default
	// budget (64 MiB, six reservations) at least three accounts get room.
	inputRefPerAccountBytes = 2 * inputRefReserve
	// inputRefReadTimeout bounds reading a create body that carries a
	// start frame (a JSON or text-only create keeps videoCreateReadTimeout).
	inputRefReadTimeout = 30 * time.Second
	// inputRefWriteTimeout bounds serving one frame to the upstream.
	inputRefWriteTimeout = 30 * time.Second
)

var inputRefTokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

type inputRef struct {
	data        [][]byte // chunks, immutable once stored
	size        int64
	contentType string
	accountID   string
	jobID       string
	expiresAt   time.Time
	fetches     int
	maxFetches  int
	reserved    int64
}

// inputRefLimits is what one reservation may take from a store: reserve
// bytes, and the account's caps on items and bytes reserved or held.
// Each item keeps the fetch cap it was reserved with.
type inputRefLimits struct {
	reserve      int64
	perAcctItems int
	perAcctBytes int64
	maxFetches   int
}

// frameLimits are the limits of a start or end frame; maxFrames is the
// account's frame cap for the create's model.
func frameLimits(maxFrames int) inputRefLimits {
	return inputRefLimits{reserve: inputRefReserve, perAcctItems: maxFrames, perAcctBytes: inputRefPerAccountBytes, maxFetches: inputRefMaxFetches}
}

// inputRefStore holds start frames (Server.inputRefs) or input video
// clips (Server.inputClips) in memory. Each store has its own budget.
type inputRefStore struct {
	mu           sync.Mutex
	byKey        map[[32]byte]*inputRef
	reserved     int64            // bytes reserved or held, all accounts
	perAcct      map[string]int   // frames reserved or held, per account
	perAcctBytes map[string]int64 // bytes reserved or held, per account
	// cooldown bars an account from reserving until the given time.
	cooldown map[string]time.Time
}

// coolDown bars accountID from reserving until until, or a later
// cooldown it already has.
func (st *inputRefStore) coolDown(accountID string, until time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.cooldown == nil {
		st.cooldown = map[string]time.Time{}
	}
	if until.After(st.cooldown[accountID]) {
		st.cooldown[accountID] = until
	}
}

// cooledUntil reports accountID's cooldown end, if one is running at now.
func (st *inputRefStore) cooledUntil(accountID string, now time.Time) (time.Time, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	until, ok := st.cooldown[accountID]
	return until, ok && now.Before(until)
}

// inputRefHandle is a reservation, and after store a held frame. Its
// owner must call release unless the frame was handed to a job.
type inputRefHandle struct {
	token string
	key   [32]byte
	ref   *inputRef
}

func inputRefKey(token string) [32]byte { return sha256.Sum256([]byte(token)) }

func newInputRefToken() (string, error) {
	b := make([]byte, inputRefTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// reserve claims room for one frame of up to config.MaxVideoInputReferenceBytes
// for accountID, holding the account to inputRefPerAccount frames.
func (st *inputRefStore) reserve(accountID string, budget int64, now time.Time) *inputRefHandle {
	return st.reserveFor(accountID, budget, now, inputRefPerAccount)
}

// reserveFor is reserve with the account's frame limit maxFrames. It
// returns nil when the account already holds maxFrames frames or
// inputRefPerAccountBytes, or the global budget is spent.
func (st *inputRefStore) reserveFor(accountID string, budget int64, now time.Time, maxFrames int) *inputRefHandle {
	return st.reserveWith(accountID, budget, now, frameLimits(maxFrames))
}

// reserveWith claims lim.reserve bytes for accountID. It returns nil when
// the account is at lim.perAcctItems items or lim.perAcctBytes bytes, or
// the store's budget is spent.
func (st *inputRefStore) reserveWith(accountID string, budget int64, now time.Time, lim inputRefLimits) *inputRefHandle {
	if lim.reserve <= 0 || lim.perAcctItems <= 0 || lim.maxFetches <= 0 {
		return nil
	}
	token, err := newInputRefToken()
	if err != nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(now)
	if st.byKey == nil {
		st.byKey = map[[32]byte]*inputRef{}
		st.perAcct = map[string]int{}
		st.perAcctBytes = map[string]int64{}
	}
	if until, ok := st.cooldown[accountID]; ok && now.Before(until) {
		return nil
	}
	want := lim.reserve
	if st.perAcct[accountID] >= lim.perAcctItems || st.perAcctBytes[accountID]+want > lim.perAcctBytes || st.reserved+want > budget {
		return nil
	}
	ref := &inputRef{accountID: accountID, reserved: want, maxFetches: lim.maxFetches, expiresAt: now.Add(inputRefTTL)}
	h := &inputRefHandle{token: token, key: inputRefKey(token), ref: ref}
	st.byKey[h.key] = ref
	st.reserved += want
	st.perAcct[accountID]++
	st.perAcctBytes[accountID] += want
	return h
}

// store records a validated frame. Its reservation shrinks to the memory
// the chunks hold (the sum of their capacities).
func (st *inputRefStore) store(h *inputRefHandle, chunks [][]byte, contentType string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if cur, ok := st.byKey[h.key]; !ok || cur != h.ref {
		return
	}
	var size, held int64
	for _, c := range chunks {
		size += int64(len(c))
		held += int64(cap(c))
	}
	if held > h.ref.reserved {
		held = h.ref.reserved
	}
	st.reserved -= h.ref.reserved - held
	st.perAcctBytes[h.ref.accountID] -= h.ref.reserved - held
	h.ref.reserved = held
	h.ref.data = chunks
	h.ref.size = size
	h.ref.contentType = contentType
}

// bind ties a held frame to its video job so a decided close drops it.
func (st *inputRefStore) bind(h *inputRefHandle, jobID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if cur, ok := st.byKey[h.key]; ok && cur == h.ref {
		h.ref.jobID = jobID
	}
}

func (st *inputRefStore) release(h *inputRefHandle) {
	if h == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if cur, ok := st.byKey[h.key]; ok && cur == h.ref {
		st.dropLocked(h.key, cur)
	}
}

// evictJob drops the frame held for jobID, if any.
func (st *inputRefStore) evictJob(jobID string) {
	if jobID == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, ref := range st.byKey {
		if ref.jobID == jobID {
			st.dropLocked(k, ref)
		}
	}
}

func (st *inputRefStore) sweep(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(now)
}

func (st *inputRefStore) sweepLocked(now time.Time) {
	for k, ref := range st.byKey {
		if !now.Before(ref.expiresAt) {
			st.dropLocked(k, ref)
		}
	}
	for acct, until := range st.cooldown {
		if !now.Before(until) {
			delete(st.cooldown, acct)
		}
	}
}

// dropLocked requires st.mu.
func (st *inputRefStore) dropLocked(k [32]byte, ref *inputRef) {
	delete(st.byKey, k)
	st.reserved -= ref.reserved
	if st.perAcct[ref.accountID] <= 1 {
		delete(st.perAcct, ref.accountID)
		delete(st.perAcctBytes, ref.accountID)
	} else {
		st.perAcct[ref.accountID]--
		st.perAcctBytes[ref.accountID] -= ref.reserved
	}
	ref.data = nil
}

// fetch counts one GET of token and returns the frame. The frame is
// dropped once it has been fetched its maxFetches times.
func (st *inputRefStore) fetch(token string, now time.Time) ([][]byte, int64, string, bool) {
	k := inputRefKey(token)
	st.mu.Lock()
	defer st.mu.Unlock()
	ref, ok := st.byKey[k]
	if !ok || ref.data == nil {
		return nil, 0, "", false
	}
	if !now.Before(ref.expiresAt) {
		st.dropLocked(k, ref)
		return nil, 0, "", false
	}
	ref.fetches++
	data, size, ct := ref.data, ref.size, ref.contentType
	if ref.fetches >= ref.maxFetches {
		st.dropLocked(k, ref)
	}
	return data, size, ct, true
}

// stats reports held bytes and frames, for /metrics and tests.
func (st *inputRefStore) stats() (bytes int64, frames int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.reserved, len(st.byKey)
}

// inputRefPublicBase is the https origin the upstream fetches frames
// from, or "" when none is configured (start frames are then refused).
func (s *Server) inputRefPublicBase() string {
	raw := strings.TrimRight(strings.TrimSpace(s.cfg.Public.BaseURL), "/")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return raw
}

// videoInputReferenceEnabled reports whether model m accepts a start frame
// on this gateway.
func (s *Server) videoInputReferenceEnabled(m config.RouterBackendVideoModelConfig) bool {
	return m.InputReference && s.inputRefPublicBase() != ""
}

// videoEndReferenceEnabled reports whether model m accepts an end frame on
// this gateway. End frames ride on the start-frame machinery, so they need
// it enabled too (config validation also requires input_reference).
func (s *Server) videoEndReferenceEnabled(m config.RouterBackendVideoModelConfig) bool {
	return m.EndReference && s.videoInputReferenceEnabled(m)
}

func (s *Server) inputRefURL(h *inputRefHandle) string {
	return s.inputRefPublicBase() + inputRefPathPrefix + h.token
}

// isInputRefPath reports a capability-URL path, which must never be logged.
func isInputRefPath(p string) bool { return strings.HasPrefix(p, inputRefPathPrefix) }

// logSafePath returns p unless it carries a start-frame token.
func logSafePath(p string) string {
	if isInputRefPath(p) {
		return inputRefPathPrefix + "<redacted>"
	}
	return p
}

// handleVideoInputReference serves GET/HEAD /v1/videos/input-reference/{token}
// to the video upstream. Every miss answers the same 404.
// inputRefServeTimeout is the write deadline for serving a frame, or a
// clip of size bytes.
func inputRefServeTimeout(size int64, isClip bool) time.Duration {
	if !isClip {
		return inputRefWriteTimeout
	}
	return inputRefWriteTimeout + time.Duration(size/inputClipServeRate+1)*time.Second
}

func (s *Server) handleVideoInputReference(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := strings.TrimPrefix(r.URL.Path, inputRefPathPrefix)
	var (
		data   [][]byte
		size   int64
		ct     string
		ok     bool
		isClip bool
	)
	if inputRefTokenRE.MatchString(token) && r.URL.RawQuery == "" {
		// Frames and input clips share the route (the relay allowlists
		// one path prefix); a token lives in exactly one store.
		now := s.now().UTC()
		data, size, ct, ok = s.inputRefs.fetch(token, now)
		if !ok {
			data, size, ct, ok = s.inputClips.fetch(token, now)
			isClip = ok
		}
	}
	// A dropped frame's budget is free again at once, so a slow reader
	// must not keep its chunks alive for long. A clip (up to 50 MiB) also
	// gets time for its size.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(inputRefServeTimeout(size, isClip)))
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	for _, c := range data {
		if _, err := w.Write(c); err != nil {
			return
		}
	}
}

// anyVideoInputReferenceEnabled reports whether some routed video model
// takes start frames on this gateway. Without one, creates keep the plain
// 64 KiB body limit and refuse a frame part before reading it.
func (s *Server) anyVideoInputReferenceEnabled() bool {
	for _, m := range s.videoModels() {
		if s.videoInputReferenceEnabled(m) {
			return true
		}
	}
	return false
}

func (s *Server) anyVideoInputReferenceEnabledForAccount(accountID string) bool {
	for _, m := range s.videoModels() {
		if m.AllowsAccount(accountID) && s.videoInputReferenceEnabled(m) {
			return true
		}
	}
	return false
}

// anyVideoEndReferenceEnabledForAccount reports whether some video model
// the account may use takes end frames, so a create may declare room for
// two frames.
func (s *Server) anyVideoEndReferenceEnabledForAccount(accountID string) bool {
	for _, m := range s.videoModels() {
		if m.AllowsAccount(accountID) && s.videoEndReferenceEnabled(m) {
			return true
		}
	}
	return false
}

// errCreateBodyTooLarge is returned by createBodyLimit past its limit.
var errCreateBodyTooLarge = errors.New("request body too large")

// createBodyLimit caps a create body. Its limit starts small and is
// raised only once a start frame has reserved memory, so nothing a
// request sends before its reservation (text fields, part headers) can
// exceed the small limit.
type createBodyLimit struct {
	r     io.ReadCloser
	limit int64
	read  int64
}

// Read never takes a byte past the limit from the connection, so a
// reader that buffers ahead (the multipart reader reads 4 KiB at a time)
// cannot lose bytes or fail early when the limit is later raised. A body
// may be at most limit bytes; the read after the last byte fails even
// when the body has ended, so the effective limit is one byte lower.
func (l *createBodyLimit) Read(p []byte) (int, error) {
	room := l.limit - l.read
	if room <= 0 {
		return 0, errCreateBodyTooLarge
	}
	if int64(len(p)) > room {
		p = p[:room]
	}
	n, err := l.r.Read(p)
	l.read += int64(n)
	return n, err
}

func (l *createBodyLimit) Close() error { return l.r.Close() }

// raiseBy lets the body grow by n more bytes from here.
func (l *createBodyLimit) raiseBy(n int64) { l.limit = l.read + n }

// readInputRefChunks reads one frame part into chunks of inputRefChunk,
// at most config.MaxVideoInputReferenceBytes in total. tooLarge reports a
// larger frame (or a body past its limit).
func readInputRefChunks(r io.Reader) (chunks [][]byte, size int64, tooLarge bool, err error) {
	return readChunksMax(r, config.MaxVideoInputReferenceBytes)
}

// readChunksMax reads a part into chunks of inputRefChunk, at most maxBytes
// in total; tooLarge reports a larger part (or a body past its limit).
func readChunksMax(r io.Reader, maxBytes int64) (chunks [][]byte, size int64, tooLarge bool, err error) {
	for {
		c := make([]byte, inputRefChunk)
		n, rerr := io.ReadFull(r, c)
		if n > 0 {
			chunks = append(chunks, c[:n])
			size += int64(n)
		}
		if size > maxBytes {
			return nil, 0, true, nil
		}
		switch {
		case rerr == nil:
			continue
		case errors.Is(rerr, io.EOF), errors.Is(rerr, io.ErrUnexpectedEOF):
			return chunks, size, false, nil
		case errors.Is(rerr, errCreateBodyTooLarge):
			return nil, 0, true, nil
		default:
			return nil, 0, false, rerr
		}
	}
}

// sniffImageChunks is sniffImage over a chunked frame (see sniffStartFrame).
func sniffImageChunks(chunks [][]byte) (ct string, width, height int, ok bool) {
	ct, width, height, _, err := sniffStartFrame(chunks)
	return ct, width, height, err == nil
}

// sniffStartFrame sniffs a chunked start frame and walks its structure
// (frameDimensions), so the size it reports is the one every decoder sees.
// It returns the frame cut to its validated image (see frameDimensions),
// which is what must be stored and served. It returns errFrameAnimated for
// an animated image and errFrameInvalid for anything else it refuses.
func sniffStartFrame(chunks [][]byte) (ct string, width, height int, frame [][]byte, err error) {
	if len(chunks) == 0 {
		return "", 0, 0, nil, errFrameInvalid
	}
	head := chunks[0]
	ct = http.DetectContentType(head)
	switch ct {
	case "image/png", "image/jpeg":
	case "image/webp":
		if _, ok := sniffImage(head); !ok {
			return "", 0, 0, nil, errFrameInvalid
		}
	default:
		return "", 0, 0, nil, errFrameInvalid
	}
	w, h, n, err := frameDimensions(ct, chunks)
	if err != nil {
		return "", 0, 0, nil, err
	}
	frame = truncateChunks(chunks, n)
	if ct != "image/webp" {
		cfg, _, derr := image.DecodeConfig(chunksReader(frame))
		if derr != nil || cfg.Width != w || cfg.Height != h {
			return "", 0, 0, nil, errFrameInvalid
		}
	}
	return ct, w, h, frame, nil
}
