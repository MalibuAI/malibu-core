package router

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"runtime"
)

const (
	// Bodies outside this range are sent as they are: small ones gain
	// nothing, and the upper limit bounds the time of one compression.
	routedGzipMinBytes = 64 << 10
	routedGzipMaxBytes = 32 << 20
)

var errRoutedGzipNoGain = errors.New("compressed request body is not small enough")

// routedGzipConcurrency bounds the CPU that request compression takes from
// the rest of the gateway.
func routedGzipConcurrency() int {
	return min(max(runtime.GOMAXPROCS(0)/2, 1), 4)
}

// gzipRelayRequest compresses the body of a plaintext chat request to a relay
// target when router_backend.relay_request_gzip is on. A body that does not
// shrink by an eighth, or that finds all compression slots busy, keeps its
// identity encoding. That is decided before the request is sent: a relay's
// refusal of a compressed body is an ordinary rejection and is never answered
// with an uncompressed retry.
//
// The compressor is not pooled, because its window keeps prompt text.
func (m *routerBackendManager) gzipRelayRequest(req *http.Request, target routedUpstreamTarget, body []byte) {
	if !m.cfg.RelayRequestGzip || !isRelayBaseURL(target.baseURL) ||
		len(body) < routedGzipMinBytes || len(body) > routedGzipMaxBytes {
		return
	}
	select {
	case m.requestGzipSlots <- struct{}{}:
		defer func() { <-m.requestGzipSlots }()
	default:
		return
	}
	out := &cappedBuffer{limit: len(body) - len(body)/8}
	zw, err := gzip.NewWriterLevel(out, gzip.BestSpeed)
	if err != nil {
		return
	}
	if _, err := zw.Write(body); err != nil {
		return
	}
	if err := zw.Close(); err != nil {
		return
	}
	compressed := out.buf.Bytes()
	req.Body = io.NopCloser(bytes.NewReader(compressed))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(compressed)), nil
	}
	req.ContentLength = int64(len(compressed))
	req.Header.Set("Content-Encoding", "gzip")
}

// cappedBuffer fails the write that would grow it past limit.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		return 0, errRoutedGzipNoGain
	}
	return b.buf.Write(p)
}
