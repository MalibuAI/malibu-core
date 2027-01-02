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
	// inputClipProgressBytes must arrive within every
	// inputClipProgressWindow of a clip upload, so a slow upload cannot
	// hold its reservation for the whole read timeout.
	inputClipProgressBytes = 256 << 10
	// inputClipSlowCooldown is how long an account whose clip upload
	// broke off (timed out, aborted, ended early or ran past its rate
	// floor) may not reserve another clip.
	inputClipSlowCooldown = 10 * time.Minute
	// A clip that was read but refused (too large, not a video, the wrong
	// length, a bad field after it, a refused admit) cools its account
	// down for inputClipRefusedFactor times the reservation was held,
	// within [inputClipRefusedCooldown, inputClipSlowCooldown]: a
	// reservation can be held at most 1/(1+factor) of the time by
	// uploads that never become jobs.
	inputClipRefusedCooldown = time.Minute
	inputClipRefusedFactor   = 4
	// inputClipServeRate is the slowest upstream fetch a served clip
	// allows, on top of inputRefWriteTimeout.
	inputClipServeRate = 1 << 20 // bytes per second
)

// The whole clip upload must finish within inputClipMinReadTime or at
// inputClipMinRate for its size (the declared body, else the clip cap),
// whichever is longer, plus inputClipReadSlack: a slow upload that keeps
// just above the progress floor cannot hold its reservation for long.
// Variables for tests, like inputClipProgressWindow.
var (
	inputClipProgressWindow = 10 * time.Second
	inputClipMinReadTime    = 20 * time.Second
	inputClipMinRate        = int64(1 << 20) // bytes per second
	inputClipReadSlack      = 10 * time.Second
)

// inputClipReadBudget is the time a clip upload of size bytes may take.
func inputClipReadBudget(size int64) time.Duration {
	d := time.Duration(float64(size) / float64(inputClipMinRate) * float64(time.Second))
	return max(inputClipMinReadTime, d) + inputClipReadSlack
}

// inputClipRefusedCooldownFor is the cooldown after a clip reservation
// held for held ended without a job.
func inputClipRefusedCooldownFor(held time.Duration) time.Duration {
	return min(inputClipSlowCooldown, max(inputClipRefusedCooldown, inputClipRefusedFactor*held))
}

// inputClipFormats are the containers a clip may use, as advertised.
var inputClipFormats = []string{videoprobe.ContainerMP4, videoprobe.ContainerMOV}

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
// of the clip has arrived. err keeps the first error other than io.EOF
// (a part that ends cleanly): readChunksMax takes io.ErrUnexpectedEOF,
// which a cut-off body also gives, for a short last chunk.
type clipProgressReader struct {
	r       io.Reader
	n, next int64
	arm     func()
	err     error
}

func (p *clipProgressReader) Read(b []byte) (int, error) {
	k, err := p.r.Read(b)
	if err != nil && err != io.EOF && p.err == nil {
		p.err = err
	}
	p.n += int64(k)
	for p.n >= p.next {
		p.next += inputClipProgressBytes
		p.arm()
	}
	return k, err
}

// readInputClip reserves memory for the clip part, reads it within the
// byte cap, the progress deadline and the rate floor, and probes it. A
// returned handle is the caller's to release, also with an error; the
// caller also cools the account down when the clip does not become a
// job (coolDownRefusedClip). A read that breaks off cools it down here
// for inputClipSlowCooldown.
func (s *Server) readInputClip(w http.ResponseWriter, r *http.Request, part io.Reader, body *createBodyLimit, accountID string) (*inputRefHandle, time.Duration, *imageRequestError) {
	maxBytes := s.routerBackend.cfg.VideoInputClipBytes()
	now := s.now().UTC()
	if until, ok := s.inputClips.cooledUntil(accountID, now); ok {
		return nil, 0, &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "rate_limited",
			msg: fmt.Sprintf("input_video uploads from this account are paused after a recent input_video request was refused or its upload broke off; retry in %d s", int64(until.Sub(now)/time.Second)+1)}
	}
	h := s.inputClips.reserveWith(accountID, s.routerBackend.cfg.VideoInputTotalBytes(), now, s.inputClipLimits(r.ContentLength))
	if h == nil {
		return nil, 0, &imageRequestError{status: http.StatusTooManyRequests, typ: "rate_limit_error", code: "routed_backend_busy", msg: "Too many input videos are being processed; retry shortly"}
	}
	body.raiseBy(maxBytes + inputRefMultipartOverhead)
	// The upload must keep making progress: every
	// inputClipProgressBytes re-arms a short read deadline, within the
	// overall rate floor for the declared size.
	size := maxBytes + inputRefMultipartOverhead
	if r.ContentLength >= 0 && r.ContentLength < size {
		size = r.ContentLength
	}
	rc := http.NewResponseController(w)
	budget := inputClipReadBudget(size)
	end := time.Now().Add(budget)
	var deadline time.Time
	arm := func() {
		deadline = time.Now().Add(inputClipProgressWindow)
		if deadline.After(end) {
			deadline = end
		}
		_ = rc.SetReadDeadline(deadline)
	}
	arm()
	pr := &clipProgressReader{r: part, next: inputClipProgressBytes, arm: arm}
	chunks, _, tooLarge, rerr := readChunksMax(pr, maxBytes)
	if rerr == nil && !tooLarge {
		rerr = pr.err
	}
	if c, ok := part.(io.Closer); ok {
		_ = c.Close()
	}
	if tooLarge {
		return h, 0, &imageRequestError{status: http.StatusRequestEntityTooLarge, typ: "invalid_request_error", code: "request_too_large", msg: fmt.Sprintf("input_video must be at most %d MB", maxBytes>>20)}
	}
	if rerr != nil {
		// The upload broke off: too slow, aborted or cut short. The
		// account may not reserve another clip for a while, so uploads
		// that never finish cannot keep the store full.
		s.inputClips.coolDown(accountID, s.now().UTC().Add(inputClipSlowCooldown))
		if errors.Is(rerr, os.ErrDeadlineExceeded) || !time.Now().Before(deadline) {
			return h, 0, &imageRequestError{status: http.StatusRequestTimeout, typ: "invalid_request_error", code: "request_timeout",
				msg: fmt.Sprintf("input_video upload was too slow: keep sending at least %d KiB every %s and finish the %.1f MB upload within %s (at least %d KiB/s)",
					inputClipProgressBytes>>10, inputClipProgressWindow, float64(size)/(1<<20), budget.Round(time.Millisecond), inputClipMinRate>>10)}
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

// coolDownRefusedClip cools accountID down after a clip reservation made
// at reservedAt ended without a job.
func (s *Server) coolDownRefusedClip(accountID string, reservedAt time.Time) {
	now := s.now().UTC()
	s.inputClips.coolDown(accountID, now.Add(inputClipRefusedCooldownFor(now.Sub(reservedAt))))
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
		return videoprobe.Info{}, badImageRequest("input_video must state its duration; export it as a regular MP4 or MOV")
	case errors.Is(err, videoprobe.ErrFragmented):
		return videoprobe.Info{}, badImageRequest("fragmented MP4 is not supported; re-export input_video as a standard MP4")
	case errors.Is(err, videoprobe.ErrUnsupportedTiming):
		return videoprobe.Info{}, badImageRequest("input_video has an edit list the gateway cannot measure; re-export the clip without edits")
	case errors.Is(err, videoprobe.ErrMetadataBoxName):
		return videoprobe.Info{}, badImageRequest("input_video's metadata (a title, tag or track name) contains an MP4 box name the gateway cannot tell from a hidden box; remove the metadata or re-export the clip")
	case errors.Is(err, videoprobe.ErrUnsupportedStructure):
		return videoprobe.Info{}, badImageRequest("input_video has MP4 boxes outside the standard layout (an extra or hidden track, fragment or compressed header); re-export the clip as a standard MP4")
	case errors.Is(err, videoprobe.ErrPreRoll):
		return videoprobe.Info{}, badImageRequest("input_video hides more than 10 s of media before its edit; trim it by re-encoding, or use a clip with less hidden lead-in")
	case errors.Is(err, videoprobe.ErrAudioTrack):
		return videoprobe.Info{}, badImageRequest("input_video must not contain an audio track; remove the audio (e.g. ffmpeg -i in.mp4 -an -c:v copy out.mp4, or out.mov for ProRes) and upload again")
	case errors.Is(err, videoprobe.ErrNoVideoTrack):
		return videoprobe.Info{}, badImageRequest("input_video has no video track; upload an MP4 or MOV with a video track")
	case errors.Is(err, videoprobe.ErrNonVideoTrack):
		return videoprobe.Info{}, badImageRequest("input_video must contain only video; remove subtitle, text and data tracks (e.g. ffmpeg -i in.mp4 -map 0:v -c copy out.mp4) and upload again")
	case errors.Is(err, videoprobe.ErrUnsupportedCodec):
		return videoprobe.Info{}, badImageRequest("input_video uses a video format the gateway does not accept; re-encode it as H.264, HEVC, AV1, VP9 or ProRes")
	case errors.Is(err, videoprobe.ErrDurationMismatch):
		return videoprobe.Info{}, badImageRequest("input_video's media runs longer than the duration it states; re-export the clip")
	case errors.Is(err, videoprobe.ErrUnknownContainer):
		if isWebM(chunks) {
			return videoprobe.Info{}, badImageRequest("input_video must be an MP4 or MOV file; re-export WebM as MP4")
		}
		return videoprobe.Info{}, badImageRequest("input_video must be an MP4 or MOV file")
	}
	return videoprobe.Info{}, badImageRequest("input_video is not a valid MP4 or MOV file")
}

// isWebM reports whether a clip opens with the EBML magic of WebM and
// Matroska, which the gateway does not accept.
func isWebM(chunks [][]byte) bool {
	var head [4]byte
	n, _ := chunksReaderAt(chunks).ReadAt(head[:], 0)
	return n == 4 && head == [4]byte{0x1A, 0x45, 0xDF, 0xA3}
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
