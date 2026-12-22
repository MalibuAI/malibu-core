package router

import (
	"bufio"
	"bytes"
	"io"
)

const (
	// streamReaderInitialBytes is the per-stream read buffer. Almost every
	// SSE line fits; longer lines spill into a growable accumulator, so a
	// stream pays for maxStreamingLineBytes only while it carries such a line.
	streamReaderInitialBytes = 16 << 10
	// streamLineAccumulatorKeepBytes bounds the accumulator a stream keeps
	// between lines; a larger one is released before the next read.
	streamLineAccumulatorKeepBytes = 64 << 10
)

// streamLineReader reads newline-terminated lines with a hard length cap,
// like bufio.Reader.ReadSlice on a buffer of maxLine bytes, but without
// allocating maxLine bytes up front.
//
// ReadLine returns a line including its trailing '\n' (or the final partial
// line with io.EOF). A line longer than maxLine (counting the '\n') returns
// bufio.ErrBufferFull, exactly where a maxLine-sized ReadSlice would. The
// returned slice is valid only until the next ReadLine call.
//
// ErrBufferFull is terminal and sticky: the reader may have consumed up to
// one buffer past the cap, so unlike ReadSlice it cannot resume the
// oversize line, and every later call returns ErrBufferFull again.
type streamLineReader struct {
	r       *bufio.Reader
	maxLine int
	acc     []byte
	// overflowed makes ErrBufferFull sticky: the reader may have consumed
	// bytes past the cap, so it must not resume mid-line.
	overflowed bool
}

func newStreamLineReader(src io.Reader, maxLine int) *streamLineReader {
	size := streamReaderInitialBytes
	if maxLine < size {
		size = maxLine
	}
	return &streamLineReader{r: bufio.NewReaderSize(src, size), maxLine: maxLine}
}

// hasBufferedLine reports whether a complete line is already buffered, so
// ReadLine cannot block.
func (s *streamLineReader) hasBufferedLine() bool {
	n := s.r.Buffered()
	if n == 0 {
		return false
	}
	peek, _ := s.r.Peek(n)
	return bytes.IndexByte(peek, '\n') >= 0
}

func (s *streamLineReader) ReadLine() ([]byte, error) {
	if s.overflowed {
		return nil, bufio.ErrBufferFull
	}
	line, err := s.readLine()
	if err == bufio.ErrBufferFull {
		s.overflowed = true
	}
	return line, err
}

func (s *streamLineReader) readLine() ([]byte, error) {
	if cap(s.acc) > streamLineAccumulatorKeepBytes {
		s.acc = nil
	}
	line, err := s.r.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		if len(line) > s.maxLine {
			return line[:s.maxLine], bufio.ErrBufferFull
		}
		return line, err
	}
	s.acc = appendCapped(s.acc[:0], line, s.maxLine)
	for {
		if len(s.acc) >= s.maxLine {
			// maxLine bytes and still no '\n': the line is over the cap.
			return s.acc[:s.maxLine], bufio.ErrBufferFull
		}
		line, err = s.r.ReadSlice('\n')
		s.acc = appendCapped(s.acc, line, s.maxLine)
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(s.acc) > s.maxLine {
			return s.acc[:s.maxLine], bufio.ErrBufferFull
		}
		return s.acc, err
	}
}

// appendCapped appends src to dst, growing dst at most to limit+1 bytes of
// capacity (enough to tell "over the cap" apart) instead of append's usual
// growth slack, and drops whatever lies past that.
func appendCapped(dst, src []byte, limit int) []byte {
	room := limit + 1 - len(dst)
	if room <= 0 {
		return dst
	}
	if len(src) > room {
		src = src[:room]
	}
	if need := len(dst) + len(src); need > cap(dst) {
		newCap := 2 * cap(dst)
		if newCap < need {
			newCap = need
		}
		if newCap > limit+1 {
			newCap = limit + 1
		}
		grown := make([]byte, len(dst), newCap)
		copy(grown, dst)
		dst = grown
	}
	return append(dst, src...)
}
