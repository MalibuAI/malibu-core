package ehbp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
	// Use a short directory under /tmp to stay under macOS's 104-byte Unix socket sun_path limit.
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

	var gotReportData string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/prpc/Dstack.GetQuote" {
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
			gotReportData = req.ReportData
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(TDXQuoteResponse{
				QuoteHex: "deadbeef01020304",
				EventLog: `[{"imr":3,"event":"ehbp"}]`,
			})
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
	if gotReportData != hex.EncodeToString(rd[:]) {
		t.Fatalf("socket received wrong report_data: got %q want %q", gotReportData, hex.EncodeToString(rd[:]))
	}
	if q.QuoteHex != "deadbeef01020304" {
		t.Fatalf("unexpected quote hex %q", q.QuoteHex)
	}
}
