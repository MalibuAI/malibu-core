package buyer

import "testing"

// The request inspector reports a recorded code only when it is registered
// buyer-visible, retryable or permanent.
func TestIsBuyerVisibleErrorCodeCoversPermanentCodes(t *testing.T) {
	for _, code := range []string{"no_provider_available", "model_not_found", "invalid_request"} {
		if !IsBuyerVisibleErrorCode(code) {
			t.Errorf("%s not buyer-visible", code)
		}
	}
	for _, code := range []string{"", "supplier_meltdown", "Model Not Found"} {
		if IsBuyerVisibleErrorCode(code) {
			t.Errorf("%q reported buyer-visible", code)
		}
	}
}
