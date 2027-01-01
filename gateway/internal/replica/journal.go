package replica

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// JournalSegmentsPath lists the primary's settlement journal segments;
// JournalSegmentsPath+"/{name}" serves one segment's durable bytes. Both
// exist only when HandlerOptions.Journal is set.
const JournalSegmentsPath = "/peer/v1/journal/segments"

// Journal chunk response headers.
const (
	// JournalStartHeader is the offset of the chunk's first byte (the
	// request's from).
	JournalStartHeader = "X-Journal-Start"
	// JournalEndHeader is the offset just after the chunk's last byte.
	JournalEndHeader = "X-Journal-End"
	// JournalDurableHeader is the segment's served end when the chunk was
	// read: a follower with JournalEndHeader below it has more to fetch.
	JournalDurableHeader = "X-Journal-Durable"
	// JournalSHA256Header is the hex SHA-256 of the chunk body, or with
	// verify_to of the prefix [0, verify_to).
	JournalSHA256Header = "X-Journal-SHA256"
	// JournalVerifyToHeader echoes verify_to.
	JournalVerifyToHeader = "X-Journal-Verify-To"
)

// JournalSegmentGone is the StatusHeader value of a 404 for a segment the
// journal does not serve (absent, or being pruned).
const JournalSegmentGone = "segment-gone"

// Journal serving limits.
const (
	// JournalMaxChunk bounds one chunk.
	JournalMaxChunk int64 = 1 << 20
	// JournalMaxWait bounds a chunk request's long-poll.
	JournalMaxWait = time.Second
)

// Errors a JournalSource returns, mapped to HTTP statuses.
var (
	ErrJournalName     = errors.New("replica: invalid journal segment name")         // 400
	ErrJournalNotFound = errors.New("replica: journal segment not served")           // 404
	ErrJournalRange    = errors.New("replica: offset past the journal's served end") // 416
	ErrJournalBusy     = errors.New("replica: journal busy, retry")                  // 503
)

// JournalSegment is one entry of the segment listing.
type JournalSegment struct {
	Name string `json:"name"`
	// Size is the segment's served end: only durable, complete records.
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
}

// JournalListing is the body of GET JournalSegmentsPath.
type JournalListing struct {
	Segments []JournalSegment `json:"segments"`
}

// JournalSource is the read-only journal view the primary serves. Every
// method must return only bytes that are durable and end in complete
// records, and must not block the journal's writers beyond copying offsets.
type JournalSource interface {
	// Segments lists the segments a peer may copy, oldest first.
	Segments() ([]JournalSegment, error)
	// ReadDurable returns up to max bytes of segment name from offset from,
	// never past its served end, and that served end.
	ReadDurable(name string, from, max int64) (data []byte, end int64, err error)
	// DurablePrefixSHA256 returns the SHA-256 of the first n bytes of
	// segment name and its served end.
	DurablePrefixSHA256(name string, n int64) (sum [32]byte, end int64, err error)
	// DurableChanged returns a channel closed the next time new bytes become
	// durable.
	DurableChanged() <-chan struct{}
}

// journalSegmentNameRe matches the journal's segment names only; the source
// checks again.
var journalSegmentNameRe = regexp.MustCompile(`^effects-[0-9]{1,19}-[0-9]{1,10}(-r[0-9]{1,4})?(-adopt)?\.jsonl$`)

func validJournalSegmentName(name string) bool {
	return len(name) <= 96 && journalSegmentNameRe.MatchString(name)
}

func journalError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrJournalName):
		http.Error(w, ErrJournalName.Error(), http.StatusBadRequest)
	case errors.Is(err, ErrJournalNotFound):
		// Tells a missing segment apart from a primary without the routes
		// (plain 404). A follower deletes only from a listing, never on this.
		w.Header().Set(StatusHeader, JournalSegmentGone)
		http.Error(w, ErrJournalNotFound.Error(), http.StatusNotFound)
	case errors.Is(err, ErrJournalBusy):
		w.Header().Set(StatusHeader, "busy")
		http.Error(w, ErrJournalBusy.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, ErrJournalRange):
		http.Error(w, ErrJournalRange.Error(), http.StatusRequestedRangeNotSatisfiable)
	default:
		slog.Warn("replica journal read failed", "error", err)
		http.Error(w, "journal unavailable", http.StatusInternalServerError)
	}
}

// parseJournalInt reads a non-negative integer query parameter; missing is
// def.
func parseJournalInt(r *http.Request, key string, def int64) (int64, bool) {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return def, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func registerJournalRoutes(mux *http.ServeMux, src JournalSource) {
	// One prefix hash at a time: it reads up to a whole segment.
	var verifyMu sync.Mutex
	mux.HandleFunc("GET "+JournalSegmentsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "peer certificate required", http.StatusForbidden)
			return
		}
		segs, err := src.Segments()
		if err != nil {
			journalError(w, err)
			return
		}
		if segs == nil {
			segs = []JournalSegment{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(JournalListing{Segments: segs})
	})
	mux.HandleFunc("GET "+JournalSegmentsPath+"/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "peer certificate required", http.StatusForbidden)
			return
		}
		name := r.PathValue("name")
		if !validJournalSegmentName(name) {
			journalError(w, ErrJournalName)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Query().Has("verify_to") {
			n, ok := parseJournalInt(r, "verify_to", 0)
			if !ok {
				http.Error(w, "verify_to must be a non-negative integer", http.StatusBadRequest)
				return
			}
			if !verifyMu.TryLock() {
				w.Header().Set(StatusHeader, "busy")
				http.Error(w, ErrSourceBusy.Error(), http.StatusServiceUnavailable)
				return
			}
			sum, end, err := src.DurablePrefixSHA256(name, n)
			verifyMu.Unlock()
			if err != nil {
				journalError(w, err)
				return
			}
			w.Header().Set(JournalVerifyToHeader, strconv.FormatInt(n, 10))
			w.Header().Set(JournalDurableHeader, strconv.FormatInt(end, 10))
			w.Header().Set(JournalSHA256Header, hex.EncodeToString(sum[:]))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		from, ok := parseJournalInt(r, "from", 0)
		if !ok {
			http.Error(w, "from must be a non-negative integer", http.StatusBadRequest)
			return
		}
		maxBytes, ok := parseJournalInt(r, "max", JournalMaxChunk)
		if !ok {
			http.Error(w, "max must be a non-negative integer", http.StatusBadRequest)
			return
		}
		if maxBytes == 0 || maxBytes > JournalMaxChunk {
			maxBytes = JournalMaxChunk
		}
		waitMS, ok := parseJournalInt(r, "wait", 0)
		if !ok {
			http.Error(w, "wait must be a non-negative integer (milliseconds)", http.StatusBadRequest)
			return
		}
		wait := min(time.Duration(waitMS)*time.Millisecond, JournalMaxWait)

		var timer <-chan time.Time
		if wait > 0 {
			t := time.NewTimer(wait)
			defer t.Stop()
			timer = t.C
		}
		var (
			data []byte
			end  int64
			err  error
		)
		for {
			// Take the channel before reading, so bytes made durable after
			// the read always wake the wait.
			changed := src.DurableChanged()
			data, end, err = src.ReadDurable(name, from, maxBytes)
			if err != nil || len(data) > 0 || timer == nil {
				break
			}
			select {
			case <-changed:
				continue
			case <-timer:
				timer = nil // read once more, then answer
				continue
			case <-r.Context().Done():
				return
			}
		}
		if err != nil {
			journalError(w, err)
			return
		}
		sum := sha256.Sum256(data)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set(JournalStartHeader, strconv.FormatInt(from, 10))
		w.Header().Set(JournalEndHeader, strconv.FormatInt(from+int64(len(data)), 10))
		w.Header().Set(JournalDurableHeader, strconv.FormatInt(end, 10))
		w.Header().Set(JournalSHA256Header, hex.EncodeToString(sum[:]))
		w.WriteHeader(http.StatusOK)
		sw := &stallWriter{w: w, rc: http.NewResponseController(w)}
		_, _ = sw.Write(data)
	})
}
