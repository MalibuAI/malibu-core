package router

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/videoprobe"
)

// Input video clips for video-to-video (SPEC-006-R033 item 2b).
//
// Like a start frame, the clip is held in memory only and served to the
// video upstream at an unguessable capability URL on the same route
// (inputRefPathPrefix), but in its own store (Server.inputClips) with its
// own budget (router_backend.video_input_max_total_bytes), so a large
// clip never starves start frames:
//
//   - an account holds at most inputClipPerAccount clip reservations;
//   - a clip reserves router_backend.video_input_max_bytes (rounded up to
//     whole chunks) while it is read, then shrinks to its chunks;
//   - the upstream fetches the clip at least twice per create (a price
//     quote of the real clip, then the job), so the fetch cap is
//     inputRefMaxFetches; the TTL is inputRefTTL;
//   - it is dropped on the same paths as a frame: a failed create, a
//     decided close, the TTL or the fetch cap.
//
// The gateway measures the clip's duration from its container metadata
// (package videoprobe) and bills ceil(duration) seconds. A client seconds
// field never lowers that: it must match or be omitted.

const (
	// inputClipPerAccount is the clips one account may reserve or hold.
	inputClipPerAccount = 1
	// inputClipReadTimeout bounds reading a create body that carries a
	// clip.
	inputClipReadTimeout = 120 * time.Second
	// inputClipProgressBytes must arrive within every
	// inputClipProgressWindow of a clip upload, so a slow upload cannot
	// hold its reservation for the whole read timeout.
	inputClipProgressBytes = 256 << 10
	// inputClipSlowCooldown is how long an account whose clip upload
	// timed out may not reserve another clip.
	inputClipSlowCooldown = 10 * time.Minute
	// inputClipServeRate is the slowest upstream fetch a served clip
	// allows, on top of inputRefWriteTimeout.
	inputClipServeRate = 1 << 20 // bytes per second
)

// inputClipProgressWindow is a variable for tests.
var inputClipProgressWindow = 10 * time.Second

// inputClipFormats are the containers a clip may use, as advertised.
var inputClipFormats = []string{videoprobe.ContainerMP4, videoprobe.ContainerMOV, videoprobe.ContainerWebM}

// inputClipReserve is what one clip reserves while it is read: the largest
// clip plus one byte, rounded up to whole chunks.
func inputClipReserve(maxBytes int64) int64 {
	return (maxBytes + 1 + inputRefChunk - 1) / inputRefChunk * inputRefChunk
}

// inputClipLimits are the store limits of one clip whose body declares
// declared bytes (or -1 when unknown): a clip reserves the smaller of the
// cap and the whole declared body, since the part cannot be larger.
func (s *Server) inputClipLimits(declared int64) inputRefLimits {
	capBytes := s.routerBackend.cfg.VideoInputClipBytes()
	full := inputClipReserve(capBytes)
	r := full
	if declared >= 0 && declared < capBytes {
		r = inputClipReserve(declared)
	}
	return inputRefLimits{reserve: r, perAcctItems: inputClipPerAccount, perAcctBytes: full * inputClipPerAccount, maxFetches: inputRefMaxFetches}
}

// clipProgressReader calls arm each time another inputClipProgressBytes
// of the clip has arrived.
type clipProgressReader struct {
	r       io.Reader
	n, next int64
	arm     func()
}

func (p *clipProgressReader) Read(b []byte) (int, error) {
	k, err := p.r.Read(b)
	p.n += int64(k)
	for p.n >= p.next {
		p.next += inputClipProgressBytes
		p.arm()
	}
	return k, err
}

// readInputClip reserves memory for the clip part, reads it within the
// byte cap and the progress deadline, and probes it. A returned handle
// is the caller's to release, also with an error.
func (s *Server) readInputClip(w http.ResponseWriter, r *http.Request, part io.Reader, body *createBodyLimit, accountID string) (*inputRefHandle, time.Duration, *imageRequestError) {
	maxBytes := s.routerBackend.cfg.VideoInputClipBytes()
	now := s.now().UTC()
	h := s.inputClips.reserveWith(accountID, s.routerBackend.cfg.VideoInputTotalBytes(), now, s.inputClipLimits(r.ContentLength))
	if h == nil {
		return nil, 0, &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Too many input videos are being processed; retry shortly"}
	}
	body.raiseBy(maxBytes + inputRefMultipartOverhead)
	// The upload must keep making progress: every
	// inputClipProgressBytes re-arms a short read deadline, within the
	// overall inputClipReadTimeout.
	rc := http.NewResponseController(w)
	end := time.Now().Add(inputClipReadTimeout)
	var deadline time.Time
	arm := func() {
		deadline = time.Now().Add(inputClipProgressWindow)
		if deadline.After(end) {
			deadline = end
		}
		_ = rc.SetReadDeadline(deadline)
	}
	arm()
	chunks, _, tooLarge, rerr := readChunksMax(&clipProgressReader{r: part, next: inputClipProgressBytes, arm: arm}, maxBytes)
	if c, ok := part.(io.Closer); ok {
		_ = c.Close()
	}
	if tooLarge {
		return h, 0, &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: fmt.Sprintf("input_video must be at most %d MB", maxBytes>>20)}
	}
	if rerr != nil {
		if errors.Is(rerr, os.ErrDeadlineExceeded) || !time.Now().Before(deadline) {
			// Too slow: the account may not reserve another clip for a
			// while, so slow uploads cannot keep the store full.
			s.inputClips.coolDown(accountID, s.now().UTC().Add(inputClipSlowCooldown))
			return h, 0, &imageRequestError{status: http.StatusRequestTimeout, typ: "invalid_request_error", code: "request_timeout", msg: "input_video upload was too slow"}
		}
		return h, 0, badImageRequest("request body must be multipart form fields model, prompt, and optional seconds, size and input_video")
	}
	_ = rc.SetReadDeadline(time.Now().Add(videoCreateReadTimeout))
	if len(chunks) == 0 {
		return h, 0, badImageRequest("input_video must not be empty")
	}
	info, perr := probeInputClip(chunks)
	if perr != nil {
		return h, 0, perr
	}
	s.inputClips.store(h, chunks, info.ContentType)
	return h, info.Duration, nil
}

// videoInputEnabled reports whether model m accepts an input video clip
// on this gateway: it needs the https public base the upstream fetches
// the clip from.
func (s *Server) videoInputEnabled(m config.RouterBackendVideoModelConfig) bool {
	return m.VideoInput && s.inputRefPublicBase() != ""
}

func (s *Server) anyVideoInputEnabledForAccount(accountID string) bool {
	for _, m := range s.videoModels() {
		if m.AllowsAccount(accountID) && s.videoInputEnabled(m) {
			return true
		}
	}
	return false
}

// videoClipBlocked reports a video_input model whose clips must not be
// sent: the same buyer reference guard as start frames.
func (s *Server) videoClipBlocked(m config.RouterBackendVideoModelConfig) bool {
	return m.VideoInput && s.videoBuyerRefMissing(m)
}

// videoClipRefused reports a clip that must not be sent for this caller:
// the model is blocked, or it is a relay target and the account id is
// empty.
func (s *Server) videoClipRefused(m config.RouterBackendVideoModelConfig, accountID string) bool {
	return s.videoClipBlocked(m) || (m.VideoInput && accountID == "" && s.videoRelayTarget(s.videoModelBase(m)))
}

// videoInputSecondsRange is the shortest and longest billed clip length
// the model takes (its seconds list).
func videoInputSecondsRange(m config.RouterBackendVideoModelConfig) (lo, hi int) {
	for i, n := range m.Seconds {
		if i == 0 || n < lo {
			lo = n
		}
		if i == 0 || n > hi {
			hi = n
		}
	}
	return lo, hi
}

// clipBilledSeconds is the whole seconds billed for a clip of duration d:
// d truncated to milliseconds, rounded up to whole seconds.
func clipBilledSeconds(d time.Duration) int64 {
	ms := int64(d / time.Millisecond)
	return (ms + 999) / 1000
}

// chunksReaderAt reads a chunked clip at random offsets.
type chunksReaderAt [][]byte

func (c chunksReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	n := 0
	for _, chunk := range c {
		if len(p) == 0 {
			break
		}
		if off >= int64(len(chunk)) {
			off -= int64(len(chunk))
			continue
		}
		k := copy(p, chunk[off:])
		n += k
		p = p[k:]
		off = 0
	}
	if len(p) > 0 {
		return n, io.EOF
	}
	return n, nil
}

// probeInputClip checks a chunked clip's container and returns its
// content type and duration, or the buyer error.
func probeInputClip(chunks [][]byte) (videoprobe.Info, *imageRequestError) {
	info, err := videoprobe.Probe(chunksReaderAt(chunks), chunksLen(chunks))
	switch {
	case err == nil:
		return info, nil
	case errors.Is(err, videoprobe.ErrNoDuration):
		return videoprobe.Info{}, badImageRequest("input_video must state its duration; export it as a regular MP4 or MOV, or a WebM with a duration")
	case errors.Is(err, videoprobe.ErrFragmented):
		return videoprobe.Info{}, badImageRequest("fragmented MP4 is not supported; re-export input_video as a standard MP4")
	case errors.Is(err, videoprobe.ErrDurationMismatch):
		return videoprobe.Info{}, badImageRequest("input_video's media runs longer than the duration it states; re-export the clip")
	case errors.Is(err, videoprobe.ErrUnknownContainer):
		return videoprobe.Info{}, badImageRequest("input_video must be an MP4, MOV or WebM video")
	}
	return videoprobe.Info{}, badImageRequest("input_video is not a valid MP4, MOV or WebM file")
}

// videoInputUnavailable refuses a clip for a model whose relay buyer
// reference is not configured.
func videoInputUnavailable() *imageRequestError {
	return &imageRequestError{status: http.StatusServiceUnavailable, typ: "server_error", code: "video_input_unavailable", msg: videoErrorMessages["video_input_unavailable"]}
}

// clipLengthRefusal is the buyer error for a clip whose billed length the
// model does not take.
func clipLengthRefusal(m config.RouterBackendVideoModelConfig, billed int64, d time.Duration) *imageRequestError {
	lo, hi := videoInputSecondsRange(m)
	return badImageRequest(fmt.Sprintf("input_video must be %d to %d seconds long for this model (this clip is %.3f s, billed as %d s)", lo, hi, d.Seconds(), billed))
}
