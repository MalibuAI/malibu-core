package ehbp

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex decode %q: %v", s, err)
	}
	return b
}

type chunkedReader struct {
	data  []byte
	sizes []int
	off   int
	step  int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	maxRead := len(p)
	if r.step < len(r.sizes) {
		maxRead = min(maxRead, r.sizes[r.step])
		r.step++
	}
	n := copy(p[:maxRead], r.data[r.off:])
	r.off += n
	return n, nil
}

func TestConformanceDeriveAndDecryptVectors(t *testing.T) {
	exportedSecret := mustHex(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	requestEnc := mustHex(t, "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f")
	responseNonce := mustHex(t, "404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f")
	wantKey := mustHex(t, "40ec528847cd4e928449f2ed1a70a7d1e8ee317d5e900424fc1dd5b0475b97f7")
	wantNonceBase := mustHex(t, "f8b0ce9466f27aa6243c65f9")

	km, err := DeriveResponseKeys(exportedSecret, requestEnc, responseNonce)
	if err != nil {
		t.Fatalf("DeriveResponseKeys: %v", err)
	}
	if !bytes.Equal(km.Key, wantKey) {
		t.Fatalf("derived key mismatch: got %x want %x", km.Key, wantKey)
	}
	if !bytes.Equal(km.NonceBase, wantNonceBase) {
		t.Fatalf("derived nonceBase mismatch: got %x want %x", km.NonceBase, wantNonceBase)
	}

	if _, err := DeriveResponseKeys(make([]byte, 16), requestEnc, responseNonce); CodeOf(err) != InvalidInput {
		t.Fatalf("bad exportedSecret code = %q, want %q", CodeOf(err), InvalidInput)
	}

	tok := &SessionRecoveryToken{
		ExportedSecret: exportedSecret,
		RequestEnc:     requestEnc,
	}

	singleVector := mustHex(t, "0000002647e74d9a561b60ff42ac7ffbb4caf6b6d5ad0bb7621e41840d2ab7de7208ff7a59d0a2a482cc")
	wantSingle := mustHex(t, "68656c6c6f2066726f6d207465737420766563746f72")
	for _, sizes := range [][]int{nil, {3, 6, 20}} {
		var body io.Reader = bytes.NewReader(singleVector)
		if sizes != nil {
			body = &chunkedReader{data: singleVector, sizes: sizes}
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{ResponseNonceHeader: {hex.EncodeToString(responseNonce)}},
			Body:       io.NopCloser(body),
		}
		if err := DecryptResponseWithToken(resp, tok); err != nil {
			t.Fatalf("DecryptResponseWithToken: %v", err)
		}
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll single vector (sizes=%v): %v", sizes, err)
		}
		if !bytes.Equal(got, wantSingle) {
			t.Fatalf("plaintext mismatch (sizes=%v): got %q want %q", sizes, got, wantSingle)
		}
	}

	multiVector := mustHex(t, "0000001340ec44d12c444bc9dd4c9065bd70601249f60900000013d45408abbff98ad579cf340d35c575d02107a60000001525273c814b6670b2645cd60de697580e3a02597bb1")
	wantMulti := mustHex(t, "6f6e6574776f7468726565")
	for _, sizes := range [][]int{nil, {10, 30, 50}} {
		var body io.Reader = bytes.NewReader(multiVector)
		if sizes != nil {
			body = &chunkedReader{data: multiVector, sizes: sizes}
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{ResponseNonceHeader: {hex.EncodeToString(responseNonce)}},
			Body:       io.NopCloser(body),
		}
		if err := DecryptResponseWithToken(resp, tok); err != nil {
			t.Fatalf("DecryptResponseWithToken multiframe: %v", err)
		}
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll multiframe: %v", err)
		}
		if !bytes.Equal(got, wantMulti) {
			t.Fatalf("multiframe mismatch: got %q want %q", got, wantMulti)
		}
	}

	zeroMid := mustHex(t, "000000164de747994b5e42a3c41f9291aeb038109dc559e7941f0000000000000015c14513df240e6ffecea81fb7716b56f480908b890d")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{ResponseNonceHeader: {hex.EncodeToString(responseNonce)}},
		Body:       io.NopCloser(bytes.NewReader(zeroMid)),
	}
	if err := DecryptResponseWithToken(resp, tok); err != nil {
		t.Fatalf("zero-length frame setup: %v", err)
	}
	gotZeroMid, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("zero-length frame read: %v", err)
	}
	if !bytes.Equal(gotZeroMid, mustHex(t, "6265666f72656166746572")) {
		t.Fatalf("zero-length frame got %x", gotZeroMid)
	}

	floodZero := make([]byte, 4096*4)
	floodFinal := mustHex(t, "0000001b4ee455934b1660e142ae3b1a54ca367ef619930164d63fac5488a2")
	floodWire := append(floodZero, floodFinal...)
	respFlood := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{ResponseNonceHeader: {hex.EncodeToString(responseNonce)}},
		Body:       io.NopCloser(&chunkedReader{data: floodWire, sizes: []int{1, 3, 4, 4096, 8192, 16384}}),
	}
	if err := DecryptResponseWithToken(respFlood, tok); err != nil {
		t.Fatalf("zero flood setup: %v", err)
	}
	gotFlood, err := io.ReadAll(respFlood.Body)
	if err != nil {
		t.Fatalf("zero flood read: %v", err)
	}
	if !bytes.Equal(gotFlood, mustHex(t, "61667465722d666c6f6f64")) {
		t.Fatalf("zero flood got %x", gotFlood)
	}
}

func TestConformanceDecryptFailureVectors(t *testing.T) {
	exportedSecret := mustHex(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	requestEnc := mustHex(t, "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f")
	responseNonce := mustHex(t, "404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f")

	cases := []struct {
		name      string
		sec       []byte
		enc       []byte
		nonce     []byte
		wireHex   string
		chunking  []int
		wantCode  Code
		wantBytes int
	}{
		{
			name:     "tampered-tag",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "0000002647e74d9a561b60ff42ac7ffbb4caf6b6d5ad0bb7621e41840d2ab7de7208ff7a59d0a2a482cd",
			wantCode: AEADDecryptFailed,
		},
		{
			name:     "truncated-frame",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "0000002647e74d9a561b60ff42ac7ffbb4caf6b6d5ad0bb7621e41840d2ab7de7208ff7a59d0a2a482",
			wantCode: FramingTruncated,
		},
		{
			name:     "oversized-chunk",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "ffffffff00000000000000000000000000000000",
			wantCode: ChunkTooLarge,
		},
		{
			name:      "partial-then-fail",
			sec:       exportedSecret,
			enc:       requestEnc,
			nonce:     responseNonce,
			wireHex:   "0000001549eb53854d723fe4c4924b02b86aee7221e019331200000016d34604d538661d5148b5095a3917e62b6c62a8391b32",
			chunking:  []int{25},
			wantCode:  AEADDecryptFailed,
			wantBytes: 5,
		},
		{
			name:     "partial-prefix-1",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "00",
			chunking: []int{1},
			wantCode: FramingTruncated,
		},
		{
			name:     "partial-prefix-3",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "000000",
			chunking: []int{1},
			wantCode: FramingTruncated,
		},
		{
			name:      "authenticated-then-partial-prefix",
			sec:       exportedSecret,
			enc:       requestEnc,
			nonce:     responseNonce,
			wireHex:   "0000001d4ef7559e5c5572e44ea02beab5a92f6be8a1007007aa37a4e55b74d4ea000000",
			chunking:  []int{33},
			wantCode:  FramingTruncated,
			wantBytes: 13,
		},
		{
			name:     "shorter-than-tag-1",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "0000000100",
			wantCode: AEADDecryptFailed,
		},
		{
			name:     "shorter-than-tag-15",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "0000000f000000000000000000000000000000",
			wantCode: AEADDecryptFailed,
		},
		{
			name:     "reordered-frames",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "00000013d45408abbff98ad579cf340d35c575d02107a60000001340ec44d12c444bc9dd4c9065bd70601249f609",
			wantCode: AEADDecryptFailed,
		},
		{
			name:      "replayed-frame",
			sec:       exportedSecret,
			enc:       requestEnc,
			nonce:     responseNonce,
			wireHex:   "0000001340ec44d12c444bc9dd4c9065bd70601249f6090000001340ec44d12c444bc9dd4c9065bd70601249f609",
			chunking:  []int{23},
			wantCode:  AEADDecryptFailed,
			wantBytes: 3,
		},
		{
			name:     "wrong-secret",
			sec:      mustHex(t, "010102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"),
			enc:      requestEnc,
			nonce:    responseNonce,
			wireHex:  "0000002647e74d9a561b60ff42ac7ffbb4caf6b6d5ad0bb7621e41840d2ab7de7208ff7a59d0a2a482cc",
			wantCode: AEADDecryptFailed,
		},
		{
			name:     "wrong-request-enc",
			sec:      exportedSecret,
			enc:      mustHex(t, "212122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"),
			nonce:    responseNonce,
			wireHex:  "0000002647e74d9a561b60ff42ac7ffbb4caf6b6d5ad0bb7621e41840d2ab7de7208ff7a59d0a2a482cc",
			wantCode: AEADDecryptFailed,
		},
		{
			name:     "wrong-nonce",
			sec:      exportedSecret,
			enc:      requestEnc,
			nonce:    mustHex(t, "414142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f"),
			wireHex:  "0000002647e74d9a561b60ff42ac7ffbb4caf6b6d5ad0bb7621e41840d2ab7de7208ff7a59d0a2a482cc",
			wantCode: AEADDecryptFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := &SessionRecoveryToken{ExportedSecret: tc.sec, RequestEnc: tc.enc}
			var r io.Reader = bytes.NewReader(mustHex(t, tc.wireHex))
			if tc.chunking != nil {
				r = &chunkedReader{data: mustHex(t, tc.wireHex), sizes: tc.chunking}
			}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{ResponseNonceHeader: {hex.EncodeToString(tc.nonce)}},
				Body:       io.NopCloser(r),
			}
			if err := DecryptResponseWithToken(resp, tok); err != nil {
				t.Fatalf("setup failed: %v", err)
			}
			got, err := io.ReadAll(resp.Body)
			if CodeOf(err) != tc.wantCode {
				t.Fatalf("error code = %q (%v), want %q", CodeOf(err), err, tc.wantCode)
			}
			if len(got) != tc.wantBytes {
				t.Fatalf("emitted bytes = %d, want %d", len(got), tc.wantBytes)
			}
		})
	}
}

func TestConformanceNonceAndTokenJSONVectors(t *testing.T) {
	zeroKey := make([]byte, 32)
	km := &ResponseKeyMaterial{Key: zeroKey, NonceBase: make([]byte, 12)}
	aead, err := km.NewResponseAEAD()
	if err != nil {
		t.Fatalf("NewResponseAEAD: %v", err)
	}
	if got := aead.NonceForSeq(1); !bytes.Equal(got, mustHex(t, "000000000000000000000001")) {
		t.Fatalf("NonceForSeq(1) = %x", got)
	}
	if got := aead.NonceForSeq(0x0102030405060708); !bytes.Equal(got, mustHex(t, "000000000102030405060708")) {
		t.Fatalf("NonceForSeq(large) = %x", got)
	}

	var validTok SessionRecoveryToken
	validJSON := `{"exportedSecret":"a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b2","requestEnc":"1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"}`
	if err := json.Unmarshal([]byte(validJSON), &validTok); err != nil {
		t.Fatalf("valid token unmarshal: %v", err)
	}
	badTokens := []string{
		`{"exportedSecret":"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz","requestEnc":"1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"}`,
		`{"exportedSecret":"a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b2"}`,
		`{"exportedSecret":"00000000000000000000000000000000","requestEnc":"1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"}`,
		`{"exportedSecret":"a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b2","requestEnc":"00000000000000000000000000000000000000000000000000000000000000"}`,
		`{"exportedSecret":"a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0a1b20","requestEnc":"1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"}`,
		`null`,
		`[]`,
		`{"exportedSecret":7,"requestEnc":"1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"}`,
		`{}`,
	}
	for _, raw := range badTokens {
		var tok SessionRecoveryToken
		if err := json.Unmarshal([]byte(raw), &tok); CodeOf(err) != InvalidToken {
			t.Fatalf("token %s: code=%q err=%v, want %q", raw, CodeOf(err), err, InvalidToken)
		}
	}
}

func TestConformanceConfigVectors(t *testing.T) {
	pubBytes := mustHex(t, "0707070707070707070707070707070707070707070707070707070707070707")
	wantWire := mustHex(t, "0000200707070707070707070707070707070707070707070707070707070707070707000400010002")

	id, err := FromPublicKeyBytes(pubBytes)
	if err != nil {
		t.Fatalf("FromPublicKeyBytes: %v", err)
	}
	wire, err := id.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	if !bytes.Equal(wire, wantWire) {
		t.Fatalf("MarshalConfig mismatch: got %x want %x", wire, wantWire)
	}

	parsed, err := UnmarshalPublicConfig(wantWire)
	if err != nil {
		t.Fatalf("UnmarshalPublicConfig valid: %v", err)
	}
	if !bytes.Equal(parsed.MarshalPublicKey(), pubBytes) {
		t.Fatalf("parsed pubkey mismatch")
	}

	multiWire := mustHex(t, "00002007070707070707070707070707070707070707070707070707070707070707070004000100020000200808080808080808080808080808080808080808080808080808080808080808000400010002")
	parsedMulti, err := UnmarshalPublicConfig(multiWire)
	if err != nil {
		t.Fatalf("UnmarshalPublicConfig multi: %v", err)
	}
	if !bytes.Equal(parsedMulti.MarshalPublicKey(), pubBytes) {
		t.Fatalf("multi config did not select first key")
	}

	badConfigs := []struct {
		name     string
		hexCfg   string
		wantCode Code
	}{
		{"truncated-pubkey", "00002007070707070707070707070707070707", InvalidKeyConfig},
		{"empty", "", InvalidKeyConfig},
		{"truncated-kem-id", "0000", InvalidKeyConfig},
		{"truncated-suites-len", "000020070707070707070707070707070707070707070707070707070707070707070700", InvalidKeyConfig},
		{"declared-suites-truncated", "0000200707070707070707070707070707070707070707070707070707070707070707000800010002", InvalidKeyConfig},
		{"no-suites", "00002007070707070707070707070707070707070707070707070707070707070707070000", InvalidKeyConfig},
		{"suites-len-3", "00002007070707070707070707070707070707070707070707070707070707070707070003000100", InvalidKeyConfig},
		{"unsupported-kem", "000010046b17d1f2e12c4247f8bce6e563a440f277037d812deb33a0f4a13945d898c2964fe342e2fe1a7f9b8ee7eb4a7c0f9e162bce33576b315ececbb6406837bf51f5000400010002", UnsupportedSuite},
		{"unsupported-aead", "0000200707070707070707070707070707070707070707070707070707070707070707000400010003", UnsupportedSuite},
		{"unsupported-kdf", "0000200707070707070707070707070707070707070707070707070707070707070707000400020002", UnsupportedSuite},
		{"two-suites", "000020070707070707070707070707070707070707070707070707070707070707070700080001000200010002", UnsupportedSuite},
	}
	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := UnmarshalPublicConfig(mustHex(t, tc.hexCfg)); CodeOf(err) != tc.wantCode {
				t.Fatalf("got code %q (%v), want %q", CodeOf(err), err, tc.wantCode)
			}
		})
	}
}

func TestServerSecurityAndEndToEndStreaming(t *testing.T) {
	serverID, err := NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}

	// Persistence Export / Import / FromFile round-trip.
	keyPath := filepath.Join(t.TempDir(), "identity.json")
	exported, err := serverID.Export()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	restored, err := Import(exported)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if restored.MarshalPublicKeyHex() != serverID.MarshalPublicKeyHex() {
		t.Fatalf("Import pubkey mismatch")
	}
	createdID, err := FromFile(keyPath)
	if err != nil {
		t.Fatalf("FromFile create: %v", err)
	}
	loadedID, err := FromFile(keyPath)
	if err != nil {
		t.Fatalf("FromFile reload: %v", err)
	}
	if createdID.MarshalPublicKeyHex() != loadedID.MarshalPublicKeyHex() {
		t.Fatalf("FromFile pubkey mismatch")
	}

	// Server security: duplicate encapsulated key, oversized frame before allocation, zero frame burst.
	dupReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte("x")))
	dupReq.Header.Add(EncapsulatedKeyHeader, strings.Repeat("00", 32))
	dupReq.Header.Add(EncapsulatedKeyHeader, strings.Repeat("11", 32))
	if _, err := serverID.DecryptRequestWithContext(dupReq); CodeOf(err) != InvalidEncapsulatedKey {
		t.Fatalf("duplicate encap key code=%q want=%q", CodeOf(err), InvalidEncapsulatedKey)
	}

	var oversizedLen [4]byte
	binary.BigEndian.PutUint32(oversizedLen[:], MaxChunkBytes+1)
	overReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(oversizedLen[:]))
	encHex, _, _, err := serverID.SealBody([]byte("seed"))
	if err != nil {
		t.Fatalf("SealBody: %v", err)
	}
	overReq.Header.Set(EncapsulatedKeyHeader, encHex)
	overCtx, err := serverID.DecryptRequestWithContext(overReq)
	if err != nil {
		t.Fatalf("DecryptRequestWithContext oversized: %v", err)
	}
	if _, err := io.ReadAll(overCtx.decryptor); CodeOf(err) != ChunkTooLarge {
		t.Fatalf("oversized frame code=%q want=%q", CodeOf(err), ChunkTooLarge)
	}

	// Zero frame burst (10,000 empty frames before valid payload).
	var zeroBurst bytes.Buffer
	zeroBurst.Write(make([]byte, 10000*4))
	_, validWire, _, err := serverID.SealBody([]byte("after-zero-frames"))
	if err != nil {
		t.Fatalf("SealBody zero burst: %v", err)
	}
	encapZero, senderZero, _, err := func() (string, []byte, *SessionRecoveryToken, error) {
		return serverID.SealBody([]byte("after-zero-frames"))
	}()
	_ = validWire
	zeroReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.MultiReader(&zeroBurst, bytes.NewReader(senderZero)))
	zeroReq.Header.Set(EncapsulatedKeyHeader, encapZero)
	plainZero, _, err := serverID.DecryptFullRequestBody(zeroReq, 1<<20)
	if err != nil {
		t.Fatalf("DecryptFullRequestBody zero burst: %v", err)
	}
	if string(plainZero) != "after-zero-frames" {
		t.Fatalf("zero burst plaintext = %q", plainZero)
	}

	// HTTP middleware SSE streaming + GET discovery + 422 rotation test.
	mux := http.NewServeMux()
	mux.HandleFunc(KeysPath, serverID.ConfigHandler)
	mux.Handle("/v1/chat/completions", serverID.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := range 3 {
			fmt.Fprintf(w, "data: {\"chunk\":%d,\"echo\":%q}\n\n", i, string(body))
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})))

	srv := httptest.NewServer(mux)
	defer srv.Close()

	tr, err := NewTransport(srv.URL)
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	client := &http.Client{Transport: tr}

	// Client boundary checks.
	for _, tc := range []struct {
		name string
		req  *http.Request
	}{
		{
			name: "reserved-header",
			req: func() *http.Request {
				r, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{}`))
				r.Header.Set(EncapsulatedKeyHeader, strings.Repeat("aa", 32))
				return r
			}(),
		},
		{
			name: "cross-origin",
			req: func() *http.Request {
				r, _ := http.NewRequest(http.MethodPost, "http://other.invalid/v1/chat/completions", strings.NewReader(`{}`))
				return r
			}(),
		},
		{
			name: "url-credentials",
			req: func() *http.Request {
				r, _ := http.NewRequest(http.MethodPost, strings.Replace(srv.URL, "http://", "http://user:pass@", 1)+"/v1/chat/completions", strings.NewReader(`{}`))
				return r
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tr.RoundTrip(tc.req); CodeOf(err) != InvalidInput {
				t.Fatalf("expected INVALID_INPUT, got %q (%v)", CodeOf(err), err)
			}
		})
	}

	// Real encrypted SSE request/response.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("encrypted SSE request: %v", err)
	}
	defer resp.Body.Close()

	var lines []string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if line := scanner.Text(); line != "" {
			lines = append(lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("SSE scan: %v", err)
	}
	if len(lines) != 4 || lines[3] != "data: [DONE]" {
		t.Fatalf("unexpected SSE lines: %#v", lines)
	}
	if tr.GetSessionRecoveryToken() != nil {
		t.Fatalf("expected session recovery token cleared after stream completion")
	}

	// Simulate key rotation -> server emits 422 problem+json -> client sees KeyConfigError & refreshes.
	rotatedID, err := NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity rotated: %v", err)
	}
	staleTr, err := NewTransportWithIdentity(rotatedID)
	if err != nil {
		t.Fatalf("NewTransportWithIdentity: %v", err)
	}
	staleClient := &http.Client{Transport: staleTr}
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	_, err = staleClient.Do(req2)
	if err == nil || !IsKeyConfigError(err) || !errors.Is(err, &Error{Code: KeyConfigMismatch}) {
		t.Fatalf("expected 422 KeyConfigError(KEY_CONFIG_MISMATCH), got %v", err)
	}
}

func TestDerivedResponseWriterTruncationDetected(t *testing.T) {
	serverID, err := NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	pubCfg, err := serverID.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalPublicConfig: %v", err)
	}
	clientID, err := UnmarshalPublicConfig(pubCfg)
	if err != nil {
		t.Fatalf("UnmarshalPublicConfig: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://example.invalid/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	reqCtx, err := clientID.EncryptRequestWithContext(req)
	if err != nil {
		t.Fatalf("EncryptRequestWithContext: %v", err)
	}
	respCtx, err := serverID.DecryptRequestWithContext(req)
	if err != nil {
		t.Fatalf("DecryptRequestWithContext: %v", err)
	}
	_, _ = io.ReadAll(req.Body)

	rec := httptest.NewRecorder()
	ew, err := serverID.SetupDerivedResponseEncryption(rec, respCtx)
	if err != nil {
		t.Fatalf("SetupDerivedResponseEncryption: %v", err)
	}
	_, _ = ew.Write([]byte("chunk-1\n"))
	truncatedLen := rec.Body.Len()
	_, _ = ew.Write([]byte("chunk-2\n"))
	if err := ew.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	tok, err := ExtractSessionRecoveryToken(reqCtx)
	if err != nil {
		t.Fatalf("ExtractSessionRecoveryToken: %v", err)
	}

	// Complete response (including Finish EOF frame) succeeds with requireFinalFrame=true.
	fullResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     rec.Header().Clone(),
		Body:       io.NopCloser(bytes.NewReader(rec.Body.Bytes())),
	}
	if err := DecryptResponseWithToken(fullResp, tok); err != nil {
		t.Fatalf("DecryptResponseWithToken full: %v", err)
	}
	fullResp.Body.(*DerivedStreamingDecryptReader).SetRequireFinalFrame(true)
	got, err := io.ReadAll(fullResp.Body)
	if err != nil {
		t.Fatalf("ReadAll full: %v", err)
	}
	if string(got) != "chunk-1\nchunk-2\n" {
		t.Fatalf("full plaintext=%q want %q", string(got), "chunk-1\nchunk-2\n")
	}

	// Relay-truncated response (cut after chunk-1, before Finish EOF frame) fails with FramingTruncated.
	truncResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     rec.Header().Clone(),
		Body:       io.NopCloser(bytes.NewReader(rec.Body.Bytes()[:truncatedLen])),
	}
	if err := DecryptResponseWithToken(truncResp, tok); err != nil {
		t.Fatalf("DecryptResponseWithToken truncated: %v", err)
	}
	truncResp.Body.(*DerivedStreamingDecryptReader).SetRequireFinalFrame(true)
	if _, err := io.ReadAll(truncResp.Body); CodeOf(err) != FramingTruncated {
		t.Fatalf("expected FramingTruncated on relay-truncated stream, got %v", err)
	}
}
