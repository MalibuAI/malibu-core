// Package tdxdcap exposes the offline Intel TDX DCAP quote verifier in
// verify/internal/tee to other Malibu modules (the coordinator's attested
// provider admission, malibu-core#40) without duplicating it.
//
// It is a thin facade: every behaviour, including the pinned Intel SGX Root
// CA, the TD Quoting Enclave identity, the TD policy and the shared
// testdata/dcap vectors, lives in verify/internal/tee. Only the pinned-root
// entry point is exported; there is no way to verify against another root.
package tdxdcap

import (
	"time"

	"github.com/augstar/macprovider/verify/internal/tee"
)

// ReportDataSize is the Intel TDX 64-byte report_data length.
const ReportDataSize = tee.ReportDataSize

// IntelSGXRootCASHA256 is the SHA-256 fingerprint of the pinned Intel SGX Root CA.
const IntelSGXRootCASHA256 = tee.IntelSGXRootCASHA256

// MaxQuoteBytes bounds a raw quote callers should pass to VerifyQuote.
const MaxQuoteBytes = 64 << 10

// Result is a DCAP-verified quote's signed report_data and TD measurements.
type Result = tee.DCAPResult

// Measurements are the TD measurement registers (lowercase hex).
type Measurements = tee.TDXMeasurements

// Error is a DCAP verification failure with a stable Code.
type Error = tee.DCAPError

// VerifyQuote verifies a raw Intel TDX v4/v5 quote against Intel DCAP and the
// pinned Intel SGX Root CA at time now. TCB level, QE identity TCB beyond the
// ISVSVN floor and PCK CRL revocation are not evaluated (no Intel PCS
// collateral is fetched).
func VerifyQuote(raw []byte, now time.Time) (*Result, error) {
	return tee.VerifyDCAPQuote(raw, now)
}

// ErrorCode returns the stable DCAP error code of err ("" if not a DCAP error).
func ErrorCode(err error) string { return tee.DCAPErrorCode(err) }

// ValidMeasurementPin reports whether v is a well-formed 96-hex TD measurement.
func ValidMeasurementPin(v string) bool { return tee.ValidateMeasurementPin(v) }
