package main

import (
	"errors"
	"io"
	"sync"
)

// zeroingUpstreamBody owns the prepared upstream request body once it is
// handed to net/http for the plain (non-attested) upstream.
//
// A transport may keep reading a request body after the response headers
// have arrived (HTTP/1.1 writes the body on its own goroutine; HTTP/2 can
// too), so the handler cannot zero the buffer the moment Do returns. Instead
// every reader the transport gets (Body, and any GetBody rewind) is counted,
// and the buffer is zeroed and dropped once release has been called and
// every reader has been closed. net/http closes a request body on every
// path, including errors. The handler calls release as soon as the upstream
// response is in hand, so a streamed answer no longer pins the prompt for the
// length of the stream, and again from a defer as the safety net.
type zeroingUpstreamBody struct {
	mu       sync.Mutex
	buf      []byte
	size     int64
	open     int
	released bool
}

var (
	errUpstreamBodyReleased        = errors.New("tee-router: upstream request body already released")
	errUpstreamBodyReadAfterClosed = errors.New("tee-router: read on closed upstream request body")
)

func newZeroingUpstreamBody(buf []byte) *zeroingUpstreamBody {
	return &zeroingUpstreamBody{buf: buf, size: int64(len(buf))}
}

// newReader returns a reader over the body for one transport attempt. It is
// also the request's GetBody, so a transport rewind reads the same bytes. It
// fails once release has been called: no new attempt may start after the
// response is in hand.
func (z *zeroingUpstreamBody) newReader() (io.ReadCloser, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.released || z.buf == nil {
		return nil, errUpstreamBodyReleased
	}
	z.open++
	return &zeroingUpstreamReader{z: z}, nil
}

// release marks the body as no longer needed by the handler. The buffer is
// zeroed and dropped now if no reader is open, else when the last one closes.
// Safe to call more than once.
func (z *zeroingUpstreamBody) release() {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.released = true
	z.zeroIfIdleLocked()
}

func (z *zeroingUpstreamBody) zeroIfIdleLocked() {
	if z.released && z.open == 0 && z.buf != nil {
		clear(z.buf)
		z.buf = nil
	}
}

type zeroingUpstreamReader struct {
	z      *zeroingUpstreamBody
	off    int
	closed bool
}

func (r *zeroingUpstreamReader) Read(p []byte) (int, error) {
	r.z.mu.Lock()
	defer r.z.mu.Unlock()
	if r.closed {
		return 0, errUpstreamBodyReadAfterClosed
	}
	// The buffer is never dropped while this reader is open.
	if r.off >= len(r.z.buf) {
		return 0, io.EOF
	}
	n := copy(p, r.z.buf[r.off:])
	r.off += n
	return n, nil
}

func (r *zeroingUpstreamReader) Close() error {
	r.z.mu.Lock()
	defer r.z.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.z.open--
	r.z.zeroIfIdleLocked()
	return nil
}

// testHookRequestBuffers, when a test sets it, is called with the request
// plaintext and the prepared upstream body right after preparation, before
// either is released. Always nil outside tests.
var testHookRequestBuffers func(plainBody, preparedBody []byte)
