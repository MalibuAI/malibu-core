package router

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"
)

const (
	routedStreamDrainBytes = 4 << 10
	routedStreamDrainTime  = 50 * time.Millisecond
)

// routedSendState follows one upstream attempt up to its last request byte.
type routedSendState struct {
	connected atomic.Bool
	wrote     atomic.Bool
}

// interrupted reports, for a failed attempt, that a connection was open but
// the request was not fully written, so the backend did not get all of it. A backend that answers 408 during the upload and closes at once shows up
// like this: over HTTP/1.1 the failed write often hides the response.
func (s *routedSendState) interrupted() bool {
	return s.connected.Load() && !s.wrote.Load()
}

// drainRoutedStream reads the little that follows "data: [DONE]". HTTP/1.1
// keeps a connection only when the response was read to its end. The buyer
// has the whole stream by now; a backend that does not end it in time loses
// the connection, as cancel ends the read.
func drainRoutedStream(body io.Reader, cancel context.CancelFunc) {
	t := time.AfterFunc(routedStreamDrainTime, cancel)
	defer t.Stop()
	_, _ = io.CopyN(io.Discard, body, routedStreamDrainBytes)
}

// routedUploadStats counts what happens to uploads to routed backends.
type routedUploadStats struct {
	timeouts    atomic.Int64
	retries     atomic.Int64
	gzipApplied atomic.Int64
	gzipBusy    atomic.Int64
	gzipNoGain  atomic.Int64
}

func (u *routedUploadStats) prometheus() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP gateway_routed_upload_timeouts_total Plaintext backend 408s and connections that broke before the request was fully sent.\n# TYPE gateway_routed_upload_timeouts_total counter\ngateway_routed_upload_timeouts_total %d\n", u.timeouts.Load())
	fmt.Fprintf(&b, "# HELP gateway_routed_upload_retries_total Extra attempts at the same upstream after an upload timeout.\n# TYPE gateway_routed_upload_retries_total counter\ngateway_routed_upload_retries_total %d\n", u.retries.Load())
	b.WriteString("# HELP gateway_routed_request_gzip_total Large relay request bodies by compression outcome.\n# TYPE gateway_routed_request_gzip_total counter\n")
	fmt.Fprintf(&b, "gateway_routed_request_gzip_total{outcome=\"applied\"} %d\n", u.gzipApplied.Load())
	fmt.Fprintf(&b, "gateway_routed_request_gzip_total{outcome=\"busy\"} %d\n", u.gzipBusy.Load())
	fmt.Fprintf(&b, "gateway_routed_request_gzip_total{outcome=\"no_gain\"} %d\n", u.gzipNoGain.Load())
	return b.String()
}
