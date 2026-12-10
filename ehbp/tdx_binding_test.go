package ehbp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestReportDataBindingAndVerification(t *testing.T) {
	id, err := NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	cfgBytes, err := id.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	rd, err := ReportData(id)
	if err != nil {
		t.Fatalf("ReportData: %v", err)
	}
	if err := VerifyReportDataBinding(cfgBytes, rd); err != nil {
		t.Fatalf("VerifyReportDataBinding failed for valid config: %v", err)
	}
	for i := 32; i < ReportDataSize; i++ {
		if rd[i] != 0 {
			t.Fatalf("expected zero padding at report_data[%d], got %d", i, rd[i])
		}
	}

	var confinementHash [32]byte
	for i := range confinementHash {
		confinementHash[i] = byte(i + 1)
	}
	rdWithConf, err := ReportDataWithConfinement(id, confinementHash)
	if err != nil {
		t.Fatalf("ReportDataWithConfinement: %v", err)
	}
	if err := VerifyReportDataBinding(cfgBytes, rdWithConf); err != nil {
		t.Fatalf("VerifyReportDataBinding failed with confinement hash: %v", err)
	}
	if string(rdWithConf[32:]) != string(confinementHash[:]) {
		t.Fatalf("confinement hash mismatch in report_data[32:64]")
	}

	// Mutating a single byte of ohttp-keys must fail binding verification with KeyConfigError.
	mutated := append([]byte(nil), cfgBytes...)
	mutated[len(mutated)-1] ^= 0x01
	err = VerifyReportDataBinding(mutated, rd)
	if err == nil || !IsKeyConfigError(err) {
		t.Fatalf("expected KeyConfigError on mutated config, got %v", err)
	}
}

func TestDstackSocketQuoteProvider(t *testing.T) {
	// Each case serves the quote at one path only, as that agent version does.
	// dstack OS 0.6.x serves dstack.sock at "/", "/v0" and "/v1" only, so the
	// /prpc/ paths return 404 there.
	cases := []struct {
		name      string
		servePath string
		wantPaths []string
	}{
		{"dstack 0.5.11+ socket", "/GetQuote", []string{"/GetQuote"}},
		{"legacy prpc path", "/prpc/Dstack.GetQuote", []string{"/GetQuote", "/prpc/Dstack.GetQuote"}},
		{"legacy tappd socket", "/prpc/Tappd.TdxQuote", []string{"/GetQuote", "/prpc/Dstack.GetQuote", "/prpc/Tappd.TdxQuote"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A short directory under /tmp stays under macOS's 104-byte sun_path limit.
			sockDir, err := os.MkdirTemp("/tmp", "ehbp-tdx-*")
			if err != nil {
				t.Fatalf("MkdirTemp: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
			sockPath := filepath.Join(sockDir, "dstack.sock")
			ln, err := net.Listen("unix", sockPath)
			if err != nil {
				t.Fatalf("listen unix: %v", err)
			}
			defer ln.Close()

			var mu sync.Mutex
			var gotPaths []string
			var gotReportData string
			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					gotPaths = append(gotPaths, r.URL.Path)
					mu.Unlock()
					if r.Method != http.MethodPost || r.URL.Path != tc.servePath {
						http.NotFound(w, r)
						return
					}
					var req struct {
						ReportData string `json:"report_data"`
					}
					if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
						http.Error(w, "bad json", http.StatusBadRequest)
						return
					}
					mu.Lock()
					gotReportData = req.ReportData
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					// Shape of the dstack GetQuote response (extra fields ignored).
					_, _ = io.WriteString(w, `{"quote":"deadbeef01020304","event_log":"[{\"imr\":3}]","report_data":"00","vm_config":"{}"}`)
				}),
			}
			go func() { _ = srv.Serve(ln) }()
			defer srv.Close()

			id, err := NewIdentity()
			if err != nil {
				t.Fatalf("NewIdentity: %v", err)
			}
			rd, err := ReportData(id)
			if err != nil {
				t.Fatalf("ReportData: %v", err)
			}
			provider := &DstackSocketQuoteProvider{SocketPath: sockPath}
			q, err := provider.Quote(context.Background(), rd)
			if err != nil {
				t.Fatalf("Quote: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if gotReportData != hex.EncodeToString(rd[:]) {
				t.Fatalf("socket received wrong report_data: got %q want %q", gotReportData, hex.EncodeToString(rd[:]))
			}
			if q.QuoteHex != "deadbeef01020304" || q.EventLog != `[{"imr":3}]` {
				t.Fatalf("unexpected quote response %+v", q)
			}
			if strings.Join(gotPaths, ",") != strings.Join(tc.wantPaths, ",") {
				t.Fatalf("request paths %v, want %v", gotPaths, tc.wantPaths)
			}
		})
	}
}

func TestDstackSocketQuoteProviderAllPathsMissing(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "ehbp-tdx-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "dstack.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.NotFoundHandler()}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	var rd [ReportDataSize]byte
	if _, err := (&DstackSocketQuoteProvider{SocketPath: sockPath}).Quote(context.Background(), rd); err == nil {
		t.Fatal("expected an error when no quote path answers")
	}
}

func TestDstackSocketQuoteProviderKeepsFirstRealError(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "ehbp-tdx-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "dstack.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/GetQuote" {
			http.Error(w, "quote failed", http.StatusInternalServerError)
			return
		}
		http.NotFound(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	var rd [ReportDataSize]byte
	_, err = (&DstackSocketQuoteProvider{SocketPath: sockPath}).Quote(context.Background(), rd)
	if err == nil || !strings.Contains(err.Error(), "/GetQuote returned HTTP 500") {
		t.Fatalf("want the /GetQuote 500 reported, got %v", err)
	}
}

func TestDstackSocketQuoteProviderRejectsEmptyQuote(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "ehbp-tdx-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "dstack.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"quote":"","event_log":""}`)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	var rd [ReportDataSize]byte
	if _, err := (&DstackSocketQuoteProvider{SocketPath: sockPath}).Quote(context.Background(), rd); err == nil {
		t.Fatal("expected an error for an empty quote")
	}
}
