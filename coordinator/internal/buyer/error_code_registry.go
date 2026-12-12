package buyer

// IsBuyerVisibleErrorCode reports whether code is a registered buyer-visible
// error code (spec018RetryableByCode, SPEC-006 §5.2): one the buyer API
// already emits. The SPEC-006 §5.5.2 request inspector reports any other
// recorded code as a generic failure, so a free-form or upstream-supplied
// code never reaches a buyer through it.
func IsBuyerVisibleErrorCode(code string) bool {
	_, ok := spec018RetryableByCode[code]
	return ok
}
