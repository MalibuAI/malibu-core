package trustpool

import (
	"strings"
	"testing"
)

// malibu-core#338 / SPEC-043 R001: the self-serve buyer-disclosure commitment
// already names the Malibu coordinator, and its hash is pinned so a wording
// change (which would change every new approval's commitment hash) is a
// deliberate, visible edit.
func TestSelfServeBuyerDisclosureNamesMalibuAndHashIsPinned(t *testing.T) {
	if !strings.Contains(selfServeBuyerDisclosureText, "visible to the Malibu coordinator") || strings.Contains(selfServeBuyerDisclosureText, "MacProvider") {
		t.Fatalf("selfServeBuyerDisclosureText=%q", selfServeBuyerDisclosureText)
	}
	const want = "a326333b5793c998a3a46d0abc42bb74e363fc48f6ca3ec2244eca360ad2515c"
	if got := sha256HexString(selfServeBuyerDisclosureText); got != want {
		t.Fatalf("buyer disclosure commitment hash=%s, want %s", got, want)
	}
}
