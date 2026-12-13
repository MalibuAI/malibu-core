package sellermarket

import (
	"crypto/rand"
	"io"
	"net/http"
	"testing"
	"time"
)

// NewTestVault generates an in-memory 32-byte KEK exclusively for unit tests.
func NewTestVault(t testing.TB) *Vault {
	t.Helper()
	kek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, kek); err != nil {
		t.Fatalf("generate test KEK: %v", err)
	}
	v, err := NewVault(kek)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	return v
}

// NewTestHTTPClient builds a seller HTTP client permitting loopback httptest.Server
// targets exclusively in unit tests.
func NewTestHTTPClient(t testing.TB, timeout time.Duration) *http.Client {
	t.Helper()
	c, err := newIsolatedSellerHTTPClient(TransportOptions{Timeout: timeout}, true)
	if err != nil {
		t.Fatalf("NewTestHTTPClient: %v", err)
	}
	return c
}

// NewTestProber creates a Prober permitting httptest.Server URLs in unit tests only.
func NewTestProber(t testing.TB, client *http.Client) *Prober {
	t.Helper()
	return &Prober{client: client, allowTestOverride: true}
}
