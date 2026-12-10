package dbimport

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func encryptBytes(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := Encrypt(&out, bytes.NewReader(plain), key, uint64(len(plain)), sha256.Sum256(plain)); err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return out.Bytes()
}

func TestAEADRoundTrip(t *testing.T) {
	key := testKey(t)
	for _, size := range []int{0, 1, ChunkSize - 1, ChunkSize, ChunkSize + 1, 3*ChunkSize + 17, 5 << 20} {
		plain := make([]byte, size)
		if _, err := rand.Read(plain); err != nil {
			t.Fatal(err)
		}
		ct := encryptBytes(t, key, plain)
		if got, want := uint64(len(ct)), CiphertextSize(uint64(size)); got != want {
			t.Fatalf("size %d: ciphertext %d bytes, CiphertextSize says %d", size, got, want)
		}
		var out bytes.Buffer
		h, err := Decrypt(&out, bytes.NewReader(ct), key, DecryptOptions{})
		if err != nil {
			t.Fatalf("size %d: decrypt: %v", size, err)
		}
		if !bytes.Equal(out.Bytes(), plain) || h.PlaintextBytes != uint64(size) {
			t.Fatalf("size %d: round trip mismatch", size)
		}
	}
}

func TestAEADEncryptRejectsLyingHeader(t *testing.T) {
	key := testKey(t)
	plain := []byte("hello")
	if err := Encrypt(io.Discard, bytes.NewReader(plain), key, 6, sha256.Sum256(plain)); err == nil {
		t.Fatal("wrong length accepted")
	}
	if err := Encrypt(io.Discard, bytes.NewReader(plain), key, 5, sha256.Sum256([]byte("other"))); err == nil {
		t.Fatal("wrong sha accepted")
	}
}

func TestAEADTamper(t *testing.T) {
	key := testKey(t)
	plain := make([]byte, 3*ChunkSize+100) // 4 chunks, last short
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	ct := encryptBytes(t, key, plain)
	sealedChunk := ChunkSize + tagSize
	chunkAt := func(i int) (int, int) {
		start := HeaderSize + i*sealedChunk
		end := start + sealedChunk
		if end > len(ct) {
			end = len(ct)
		}
		return start, end
	}
	clone := func() []byte { return append([]byte(nil), ct...) }

	// A full-chunk-multiple plaintext, to truncate at the exact final boundary.
	evenPlain := make([]byte, 2*ChunkSize)
	evenCT := encryptBytes(t, key, evenPlain)

	cases := []struct {
		name string
		data func() []byte
		key  []byte
	}{
		{"flip bit in chunk", func() []byte { b := clone(); b[HeaderSize+10] ^= 1; return b }, nil},
		{"flip bit in tag", func() []byte { b := clone(); _, e := chunkAt(0); b[e-1] ^= 1; return b }, nil},
		{"swap chunks", func() []byte {
			b := clone()
			s0, e0 := chunkAt(0)
			s1, e1 := chunkAt(1)
			c0 := append([]byte(nil), b[s0:e0]...)
			copy(b[s0:e0], b[s1:e1])
			copy(b[s1:e1], c0)
			return b
		}, nil},
		{"duplicate chunk", func() []byte {
			b := clone()
			s0, e0 := chunkAt(0)
			s1, _ := chunkAt(1)
			copy(b[s1:], b[s0:e0])
			return b
		}, nil},
		{"truncate at chunk boundary", func() []byte { _, e := chunkAt(1); return clone()[:e] }, nil},
		{"truncate mid chunk", func() []byte { s, _ := chunkAt(2); return clone()[:s+100] }, nil},
		{"truncate to header", func() []byte { return clone()[:HeaderSize] }, nil},
		{"truncate mid header", func() []byte { return clone()[:HeaderSize-1] }, nil},
		{"drop final chunk", func() []byte { s, _ := chunkAt(3); return clone()[:s] }, nil},
		{"drop final chunk of even stream", func() []byte {
			return append([]byte(nil), evenCT[:HeaderSize+sealedChunk]...)
		}, nil},
		{"append bytes", func() []byte { return append(clone(), 0) }, nil},
		{"append a whole chunk", func() []byte { s, e := chunkAt(0); return append(clone(), ct[s:e]...) }, nil},
		{"bad magic", func() []byte { b := clone(); b[0] = 'X'; return b }, nil},
		{"bad version", func() []byte { b := clone(); b[8] = 2; return b }, nil},
		{"bad chunk size", func() []byte { b := clone(); binary.BigEndian.PutUint32(b[9:], 4096); return b }, nil},
		{"edit header length", func() []byte {
			b := clone()
			binary.BigEndian.PutUint64(b[13:], uint64(len(plain)-1))
			return b
		}, nil},
		{"edit header sha", func() []byte { b := clone(); b[HeaderSize-1] ^= 1; return b }, nil},
		{"wrong key", func() []byte { return clone() }, testKey(t)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k := key
			if tc.key != nil {
				k = tc.key
			}
			_, err := Decrypt(io.Discard, bytes.NewReader(tc.data()), k, DecryptOptions{})
			if err == nil {
				t.Fatal("tampered stream accepted")
			}
			if !errors.Is(err, ErrFormat) {
				t.Fatalf("error %v does not wrap ErrFormat", err)
			}
		})
	}
}

// A header whose length disagrees with an otherwise valid stream is caught
// even if an attacker could re-seal (simulated by encrypting with the lie
// via the raw primitives): the length check is independent of auth.
func TestAEADHeaderLengthMismatchWithValidChunks(t *testing.T) {
	key := testKey(t)
	plain := []byte("abc")
	gcm, err := newGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, claimed := range []uint64{2, 4} {
		header := Header{ChunkSize: ChunkSize, PlaintextBytes: claimed, SHA256: sha256.Sum256(plain)}.encode()
		stream := append([]byte(nil), header...)
		stream = gcm.Seal(stream, chunkNonce(0), plain, chunkAAD(header, 0, true))
		if _, err := Decrypt(io.Discard, bytes.NewReader(stream), key, DecryptOptions{}); !errors.Is(err, ErrFormat) {
			t.Fatalf("claimed %d: got %v, want ErrFormat", claimed, err)
		}
	}
	// Same for a sha that matches the header but not the plaintext.
	header := Header{ChunkSize: ChunkSize, PlaintextBytes: 3, SHA256: sha256.Sum256([]byte("xyz"))}.encode()
	stream := gcm.Seal(append([]byte(nil), header...), chunkNonce(0), plain, chunkAAD(header, 0, true))
	if _, err := Decrypt(io.Discard, bytes.NewReader(stream), key, DecryptOptions{}); !errors.Is(err, ErrFormat) {
		t.Fatalf("sha mismatch: got %v, want ErrFormat", err)
	}
}

func TestAEADOnHeaderRunsBeforePlaintext(t *testing.T) {
	key := testKey(t)
	ct := encryptBytes(t, key, []byte("payload"))
	var out bytes.Buffer
	stop := errors.New("no space")
	_, err := Decrypt(&out, bytes.NewReader(ct), key, DecryptOptions{OnHeader: func(h Header) error {
		if h.PlaintextBytes != 7 {
			t.Fatalf("header length %d", h.PlaintextBytes)
		}
		return stop
	}})
	if !errors.Is(err, stop) || out.Len() != 0 {
		t.Fatalf("err=%v wrote=%d", err, out.Len())
	}
}
