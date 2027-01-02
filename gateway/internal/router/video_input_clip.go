package router

import (
	"errors"
	"fmt"
	"io"
	"net/http"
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
)

// inputClipFormats are the containers a clip may use, as advertised.
var inputClipFormats = []string{videoprobe.ContainerMP4, videoprobe.ContainerMOV, videoprobe.ContainerWebM}

// inputClipReserve is what one clip reserves while it is read: the largest
// clip plus one byte, rounded up to whole chunks.
func inputClipReserve(maxBytes int64) int64 {
	return (maxBytes + 1 + inputRefChunk - 1) / inputRefChunk * inputRefChunk
}

// inputClipLimits are the store limits of one clip.
func (s *Server) inputClipLimits() inputRefLimits {
	r := inputClipReserve(s.routerBackend.cfg.VideoInputClipBytes())
	return inputRefLimits{reserve: r, perAcctItems: inputClipPerAccount, perAcctBytes: r * inputClipPerAccount, maxFetches: inputRefMaxFetches}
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
		return videoprobe.Info{}, badImageRequest("input_video must state its duration; export it as a regular (not fragmented) MP4 or MOV, or a WebM with a duration")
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
