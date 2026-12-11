package poolmanifest

import "testing"

func TestIsPoolModelIDReservesPoolSegment(t *testing.T) {
	for _, in := range []string{"pool/x", "POOL/x", " pool/x ", "qwen/pool/x", "openai/pool/x", "malibu/pool/x", "malibu/qwen/pool/x", "acme/pool/x", "qwen/ pool /x"} {
		if !IsPoolModelID(in) {
			t.Errorf("IsPoolModelID(%q) = false, want true", in)
		}
	}
	for _, in := range []string{"", "qwen/qwen3-8b", "pool-party/model", "acme/pooled-x", "mlx-community/Qwen3-8B-4bit", "poolside"} {
		if IsPoolModelID(in) {
			t.Errorf("IsPoolModelID(%q) = true, want false", in)
		}
	}
}
