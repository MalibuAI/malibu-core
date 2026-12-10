package ehbp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	// ReportDataSize is the Intel TDX 64-byte report_data commitment length.
	ReportDataSize = 64
	// HeaderKeysSHA256 carries the lowercase hex SHA-256 of the RFC 9458 ohttp-keys config.
	HeaderKeysSHA256 = "X-Malibu-EHBP-Keys-SHA256"
	// maxTDXQuoteResponseBytes caps dstack/tappd socket response reads.
	maxTDXQuoteResponseBytes = 1 << 20
)

// ConfigSHA256 returns the full 32-byte SHA-256 digest of RFC 9458 ohttp-keys bytes.
func ConfigSHA256(configBytes []byte) [32]byte {
	return sha256.Sum256(configBytes)
}

// ReportData builds the 64-byte Intel TDX report_data committing to SHA256(ohttp-keys)
// in bytes [0:32] and zeros in bytes [32:64].
func ReportData(id *Identity) ([ReportDataSize]byte, error) {
	var zero [32]byte
	return ReportDataWithConfinement(id, zero)
}

// ReportDataWithConfinement builds the 64-byte Intel TDX report_data committing to:
//   - bytes [0:32]:  SHA256(ohttp-keys)
//   - bytes [32:64]: confinementProfileHash (all zeros if unset)
func ReportDataWithConfinement(id *Identity, confinementProfileHash [32]byte) ([ReportDataSize]byte, error) {
	var out [ReportDataSize]byte
	if id == nil {
		return out, Errorf(InvalidInput, "identity is required")
	}
	cfgBytes, err := id.MarshalConfig()
	if err != nil {
		return out, err
	}
	sum := ConfigSHA256(cfgBytes)
	copy(out[:32], sum[:])
	copy(out[32:], confinementProfileHash[:])
	return out, nil
}

// VerifyReportDataBinding checks in constant time that reportData[0:32] == SHA256(ohttpKeys).
func VerifyReportDataBinding(ohttpKeys []byte, reportData [ReportDataSize]byte) error {
	if len(ohttpKeys) == 0 {
		return Errorf(InvalidKeyConfig, "ohttp-keys payload is empty")
	}
	expected := ConfigSHA256(ohttpKeys)
	if subtle.ConstantTimeCompare(expected[:], reportData[:32]) != 1 {
		return NewKeyConfigError(Errorf(InvalidKeyConfig, "TDX report_data does not match SHA256(ohttp-keys)"))
	}
	return nil
}

// VerifyReportDataWithConfinement checks in constant time that reportData[0:32] == SHA256(ohttpKeys)
// and reportData[32:64] == confinementProfileHash.
func VerifyReportDataWithConfinement(ohttpKeys []byte, confinementProfileHash [32]byte, reportData [ReportDataSize]byte) error {
	if err := VerifyReportDataBinding(ohttpKeys, reportData); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(confinementProfileHash[:], reportData[32:]) != 1 {
		return NewKeyConfigError(Errorf(InvalidKeyConfig, "TDX report_data confinement hash mismatch"))
	}
	return nil
}

// TDXQuoteResponse holds the raw quote and event log returned by a TDX attestation socket.
// TDX quote layout (Intel TDX DCAP Quote Generation Library spec): a 48-byte
// header whose first two bytes are the little-endian quote version, then the TD
// quote body. v4 places the body directly after the header; v5 inserts a 2-byte
// body type and 4-byte body size first. report_data is the last 64 bytes of the
// TD 1.0 report body (offset 520) in both versions.
const (
	tdxQuoteHeaderSize       = 48
	tdxBodyReportDataOffset  = 520
	tdxQuoteV5BodyDescriptor = 6
)

// TDXQuoteReportData extracts report_data from a hex-encoded TDX v4/v5 quote so
// a server never claims attestation for a quote that does not commit to the
// report_data it requested.
func TDXQuoteReportData(quoteHex string) ([ReportDataSize]byte, error) {
	var out [ReportDataSize]byte
	raw, err := hex.DecodeString(strings.TrimSpace(quoteHex))
	if err != nil {
		return out, Errorf(InvalidInput, "tdx quote is not hex")
	}
	if len(raw) < 2 {
		return out, Errorf(InvalidInput, "tdx quote too short")
	}
	var off int
	switch version := int(raw[0]) | int(raw[1])<<8; version {
	case 4:
		off = tdxQuoteHeaderSize + tdxBodyReportDataOffset
	case 5:
		off = tdxQuoteHeaderSize + tdxQuoteV5BodyDescriptor + tdxBodyReportDataOffset
	default:
		return out, Errorf(InvalidInput, "unsupported tdx quote version %d", version)
	}
	if len(raw) < off+ReportDataSize {
		return out, Errorf(InvalidInput, "tdx quote too short for report_data")
	}
	copy(out[:], raw[off:off+ReportDataSize])
	return out, nil
}

type TDXQuoteResponse struct {
	QuoteHex string `json:"quote"`
	EventLog string `json:"event_log,omitempty"`
}

// TDXAttestationBundle is the public JSON document binding an enclave's RAM-only
// EHBP HPKE key config to its Intel TDX hardware quote.
type TDXAttestationBundle struct {
	KeyID                string `json:"key_id"`
	OHTTPKeysSHA256      string `json:"ohttp_keys_sha256"`
	ReportDataHex        string `json:"report_data_hex"`
	ConfinementHash      string `json:"confinement_hash,omitempty"`
	ModelWeightRootHash  string `json:"model_weight_root_hash,omitempty"`
	BinaryZDRProofSHA256 string `json:"binary_zdr_proof_sha256,omitempty"`
	Boundary             string `json:"boundary"`
	RAMOnlyKey           bool   `json:"ram_only_key"`
	Attested             bool   `json:"attested"`
	QuoteHex             string `json:"quote,omitempty"`
	EventLog             string `json:"event_log,omitempty"`
}

// TDXQuoteProvider requests a hardware TDX quote over a 64-byte report_data commitment.
type TDXQuoteProvider interface {
	Quote(ctx context.Context, reportData [ReportDataSize]byte) (*TDXQuoteResponse, error)
}

// DstackSocketQuoteProvider fetches Intel TDX quotes from a local dstack/tappd Unix socket.
type DstackSocketQuoteProvider struct {
	SocketPath string
	Timeout    time.Duration
}

// Quote posts report_data to the dstack guest agent. dstack OS 0.5.11 and later
// serve GetQuote at /GetQuote on dstack.sock (0.6 also at /v0/GetQuote); the
// /prpc/ paths are only tried as fallbacks for older agents and for a mounted
// legacy tappd.sock.
func (p *DstackSocketQuoteProvider) Quote(ctx context.Context, reportData [ReportDataSize]byte) (*TDXQuoteResponse, error) {
	if p == nil || strings.TrimSpace(p.SocketPath) == "" {
		return nil, Errorf(InvalidInput, "tdx quote socket path is required")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dialCtx, "unix", p.SocketPath)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}

	payload, err := json.Marshal(map[string]string{
		"report_data": hex.EncodeToString(reportData[:]),
	})
	if err != nil {
		return nil, err
	}

	endpoints := []string{
		"http://dstack/GetQuote",
		"http://dstack/prpc/Dstack.GetQuote",
		"http://tappd/prpc/Tappd.TdxQuote",
	}
	// A 404 only means "not this path"; any other failure is kept so that a
	// later 404 from a fallback path does not hide it.
	var firstErr, lastErr error
	fail := func(err error) {
		lastErr = err
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, ep := range endpoints {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewReader(payload))
		if reqErr != nil {
			fail(reqErr)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := client.Do(req)
		if doErr != nil {
			fail(doErr)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTDXQuoteResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			fail(readErr)
			continue
		}
		if resp.StatusCode == http.StatusNotFound {
			lastErr = fmt.Errorf("%s returned 404", ep)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			fail(fmt.Errorf("%s returned HTTP %d", ep, resp.StatusCode))
			continue
		}
		var out TDXQuoteResponse
		if unmarshalErr := json.Unmarshal(body, &out); unmarshalErr != nil {
			return nil, fmt.Errorf("decode tdx quote response: %w", unmarshalErr)
		}
		if strings.TrimSpace(out.QuoteHex) == "" {
			return nil, fmt.Errorf("tdx quote response missing quote field")
		}
		return &out, nil
	}
	if firstErr != nil {
		return nil, fmt.Errorf("tdx quote request failed: %w", firstErr)
	}
	return nil, fmt.Errorf("tdx quote request failed: %w", lastErr)
}
