package router

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math/rand"
	"strings"
	"testing"
	"testing/iotest"
)

// referenceReadSlice is the previous behaviour: ReadSlice on a buffer of
// exactly maxLine bytes.
func referenceReadSlice(src io.Reader, maxLine int) func() ([]byte, error) {
	r := bufio.NewReaderSize(src, maxLine)
	return func() ([]byte, error) { return r.ReadSlice('\n') }
}

type lineResult struct {
	line string
	err  error
}

func collectLines(next func() ([]byte, error), limit int) []lineResult {
	var out []lineResult
	for i := 0; i < limit; i++ {
		line, err := next()
		out = append(out, lineResult{line: string(line), err: err})
		if err != nil {
			return out
		}
	}
	return out
}

func TestStreamLineReaderMatchesReadSliceAtTheCap(t *testing.T) {
	const maxLine = 64 << 10 // above the initial buffer, so the accumulator is exercised
	cases := map[string]string{
		"small lines":            "data: a\n\ndata: b\n\n",
		"exactly cap with lf":    strings.Repeat("x", maxLine-1) + "\nnext\n",
		"one over cap":           strings.Repeat("x", maxLine) + "\nnext\n",
		"far over cap":           strings.Repeat("x", 3*maxLine) + "\n",
		"initial buffer exactly": strings.Repeat("y", streamReaderInitialBytes-1) + "\n" + strings.Repeat("z", streamReaderInitialBytes) + "\n",
		"trailing partial line":  "data: a\n" + strings.Repeat("p", 20000),
		"big then small":         strings.Repeat("b", 40000) + "\n\ndata: tail\n",
		"empty":                  "",
	}
	for name, input := range cases {
		for _, chunked := range []bool{false, true} {
			src := func() io.Reader {
				if chunked {
					return iotest.OneByteReader(strings.NewReader(input))
				}
				return strings.NewReader(input)
			}
			want := collectLines(referenceReadSlice(src(), maxLine), 100)
			r := newStreamLineReader(src(), maxLine)
			got := collectLines(r.ReadLine, 100)
			if len(got) != len(want) {
				t.Fatalf("%s chunked=%v: %d results, want %d", name, chunked, len(got), len(want))
			}
			for i := range want {
				if got[i].line != want[i].line || !errors.Is(got[i].err, want[i].err) && got[i].err != want[i].err {
					t.Fatalf("%s chunked=%v result %d: got (%d bytes, %v) want (%d bytes, %v)", name, chunked, i, len(got[i].line), got[i].err, len(want[i].line), want[i].err)
				}
			}
		}
	}
}

func TestStreamLineReaderRandomisedAgainstReadSlice(t *testing.T) {
	const maxLine = 48 << 10
	rng := rand.New(rand.NewSource(1))
	for iter := 0; iter < 200; iter++ {
		var b bytes.Buffer
		for b.Len() < 300<<10 {
			n := rng.Intn(60 << 10)
			if rng.Intn(4) != 0 {
				n = rng.Intn(512)
			}
			b.WriteString(strings.Repeat("d", n))
			b.WriteByte('\n')
		}
		input := b.Bytes()
		want := collectLines(referenceReadSlice(bytes.NewReader(input), maxLine), 1<<20)
		got := collectLines(newStreamLineReader(iotest.HalfReader(bytes.NewReader(input)), maxLine).ReadLine, 1<<20)
		if len(got) != len(want) {
			t.Fatalf("iter %d: %d results, want %d", iter, len(got), len(want))
		}
		for i := range want {
			if got[i].line != want[i].line || got[i].err != want[i].err {
				t.Fatalf("iter %d result %d: got (%d, %v) want (%d, %v)", iter, i, len(got[i].line), got[i].err, len(want[i].line), want[i].err)
			}
		}
	}
}

func TestStreamLineReaderStartsSmallAndReleasesLargeAccumulator(t *testing.T) {
	input := strings.Repeat("x", 200<<10) + "\n" + "data: small\n"
	r := newStreamLineReader(strings.NewReader(input), maxStreamingLineBytes)
	if got := r.r.Size(); got != streamReaderInitialBytes {
		t.Fatalf("initial buffer %d, want %d", got, streamReaderInitialBytes)
	}
	line, err := r.ReadLine()
	if err != nil || len(line) != 200<<10+1 {
		t.Fatalf("large line: %d bytes, %v", len(line), err)
	}
	line, err = r.ReadLine()
	if err != nil || string(line) != "data: small\n" {
		t.Fatalf("small line: %q, %v", line, err)
	}
	if r.acc != nil {
		t.Fatalf("accumulator of cap %d kept after a small line", cap(r.acc))
	}
}

func TestStreamLineReaderSmallCap(t *testing.T) {
	r := newStreamLineReader(strings.NewReader("abcdef\n"), 4)
	if r.r.Size() > 16 { // bufio minimum is 16 bytes
		t.Fatalf("buffer %d for a 4-byte cap", r.r.Size())
	}
	if _, err := r.ReadLine(); !errors.Is(err, bufio.ErrBufferFull) {
		t.Fatalf("got %v, want ErrBufferFull for a line over a 4-byte cap", err)
	}
}

func TestStreamLineReaderOversizeLineStillFailsTheStream(t *testing.T) {
	// The proxy treats ErrBufferFull as stream_truncated; a line one byte over
	// the production cap must still produce it.
	input := strings.Repeat("x", maxStreamingLineBytes) + "\n"
	r := newStreamLineReader(strings.NewReader(input), maxStreamingLineBytes)
	line, err := r.ReadLine()
	if !errors.Is(err, bufio.ErrBufferFull) || len(line) != maxStreamingLineBytes {
		t.Fatalf("got (%d bytes, %v), want (%d, ErrBufferFull)", len(line), err, maxStreamingLineBytes)
	}
}

func TestStreamLineReaderAccumulatorNeverExceedsCapPlusOne(t *testing.T) {
	const maxLine = 200 << 10
	r := newStreamLineReader(strings.NewReader(strings.Repeat("x", 3*maxLine)+"\n"), maxLine)
	if _, err := r.ReadLine(); !errors.Is(err, bufio.ErrBufferFull) {
		t.Fatalf("got %v, want ErrBufferFull", err)
	}
	if cap(r.acc) > maxLine+1 {
		t.Fatalf("accumulator cap %d, want at most %d", cap(r.acc), maxLine+1)
	}
}

func TestStreamLineReaderProductionCapBoundary(t *testing.T) {
	// Line lengths counted with the '\n': cap-1 and cap pass, cap+1 does not,
	// exactly as ReadSlice on a maxStreamingLineBytes buffer.
	for _, n := range []int{maxStreamingLineBytes - 1, maxStreamingLineBytes, maxStreamingLineBytes + 1} {
		for _, chunked := range []bool{false, true} {
			input := strings.Repeat("x", n-1) + "\nnext\n"
			src := func() io.Reader {
				if chunked {
					return iotest.HalfReader(strings.NewReader(input))
				}
				return strings.NewReader(input)
			}
			want := collectLines(referenceReadSlice(src(), maxStreamingLineBytes), 4)
			got := collectLines(newStreamLineReader(src(), maxStreamingLineBytes).ReadLine, 4)
			if len(got) == 0 || len(got) > len(want) {
				t.Fatalf("n=%d chunked=%v: %d results, reference %d", n, chunked, len(got), len(want))
			}
			// Compare up to and including the first error; past ErrBufferFull
			// the new reader is terminal by design.
			for i := range got {
				if got[i].line != want[i].line || got[i].err != want[i].err {
					t.Fatalf("n=%d chunked=%v result %d: got (%d, %v) want (%d, %v)", n, chunked, i, len(got[i].line), got[i].err, len(want[i].line), want[i].err)
				}
			}
			wantOverflow := n > maxStreamingLineBytes
			if (got[0].err == bufio.ErrBufferFull) != wantOverflow {
				t.Fatalf("n=%d: first err %v, overflow expected %v", n, got[0].err, wantOverflow)
			}
		}
	}
}

func TestStreamLineReaderOverflowIsSticky(t *testing.T) {
	r := newStreamLineReader(strings.NewReader(strings.Repeat("x", 100)+"\nafter\n"), 32)
	if _, err := r.ReadLine(); err != bufio.ErrBufferFull {
		t.Fatalf("first read %v, want ErrBufferFull", err)
	}
	for i := 0; i < 3; i++ {
		if line, err := r.ReadLine(); err != bufio.ErrBufferFull || line != nil {
			t.Fatalf("read %d after overflow: (%q, %v), want sticky ErrBufferFull", i, line, err)
		}
	}
}
