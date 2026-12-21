package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestValidateCertRelPath(t *testing.T) {
	good := []string{
		"caddy/certificates/acme-v02.api.letsencrypt.org-directory/api.malibu.tech/api.malibu.tech.crt",
		"caddy/certificates/acme-v02.api.letsencrypt.org-directory/api.malibu.tech/api.malibu.tech.key",
		"caddy/certificates/acme-v02.api.letsencrypt.org-directory/api.malibu.tech/api.malibu.tech.json",
		"caddy/certificates/local/example.crt",
	}
	for _, p := range good {
		if err := ValidateCertRelPath(p); err != nil {
			t.Errorf("valid path %q rejected: %v", p, err)
		}
	}
	bad := []string{
		"",
		"/etc/passwd",
		"caddy/certificates/../../etc/passwd",
		"caddy/certificates/a/../b/c.crt",
		"caddy/locks/a.crt",
		"caddy/certificates/a/b.sh",
		"caddy/certificates/a\\b.crt",
		"caddy/certificates/a/b.crt/",
		"caddy/certificates/a/b\x00.crt",
		"caddy/certificates/a/b c.crt",
		"caddy/certificates/a/b?x=1.crt",
		"caddy/certificates/a/b/c/d/e/f/g.crt",
	}
	for _, p := range bad {
		if err := ValidateCertRelPath(p); err == nil {
			t.Errorf("invalid path %q accepted", p)
		}
	}
}

func TestCertReplicationRoundTripAndSecurity(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	certDir := filepath.Join(srcDir, "caddy", "certificates", "acme", "api.example.com")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		t.Fatal(err)
	}
	crtBytes := []byte("-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----\n")
	keyBytes := []byte("-----BEGIN PRIVATE KEY-----\ntestkey\n-----END PRIVATE KEY-----\n")
	if err := os.WriteFile(filepath.Join(certDir, "api.example.com.crt"), crtBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "api.example.com.key"), keyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Non-cert sidecar should be ignored.
	if err := os.WriteFile(filepath.Join(certDir, "api.example.com.lock"), []byte("lock"), 0o600); err != nil {
		t.Fatal(err)
	}

	seed := bytes.Repeat([]byte{0x19}, SeedBytes)
	id, err := NewPeerIdentity(seed)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: Handler(map[string]*Source{}, HandlerOptions{Configured: []string{"gateway"}, CaddyDataDir: srcDir})}
	go func() { _ = srv.Serve(tls.NewListener(ln, id.ServerTLS())) }()
	defer srv.Close()

	client := id.Client(10 * time.Second)
	baseURL := "https://" + ln.Addr().String()

	st, err := SyncCertsOnce(context.Background(), client, baseURL, dstDir)
	if err != nil {
		t.Fatalf("SyncCertsOnce failed: %v", err)
	}
	if !st.Verified || st.Files != 2 || st.Updated != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	// Second pass is a no-op (0 updated).
	st2, err := SyncCertsOnce(context.Background(), client, baseURL, dstDir)
	if err != nil {
		t.Fatalf("second SyncCertsOnce failed: %v", err)
	}
	if !st2.Verified || st2.Files != 2 || st2.Updated != 0 {
		t.Fatalf("expected idempotent second pass, got %+v", st2)
	}
	for name, want := range map[string][]byte{
		"api.example.com.crt": crtBytes,
		"api.example.com.key": keyBytes,
	} {
		dstPath := filepath.Join(dstDir, "caddy", "certificates", "acme", "api.example.com", name)
		got, err := os.ReadFile(dstPath)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s mismatch: %v", name, err)
		}
		fi, err := os.Stat(dstPath)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %o, want 0600", name, fi.Mode().Perm())
		}
	}

	// Verify path traversal & hash mismatch rejected by InstallCertBundle.
	sum := sha256.Sum256(crtBytes)
	b64 := base64.StdEncoding.EncodeToString(crtBytes)
	if _, err := InstallCertBundle(t.TempDir(), CertBundle{
		Version: ProtocolVersion,
		Files:   []CertFile{{Path: "caddy/certificates/../../evil.crt", SHA256: hex.EncodeToString(sum[:]), ContentB64: b64}},
	}); err == nil {
		t.Fatal("path traversal accepted")
	}
	if _, err := InstallCertBundle(t.TempDir(), CertBundle{
		Version: ProtocolVersion,
		Files:   []CertFile{{Path: "caddy/certificates/acme/a.crt", SHA256: hex.EncodeToString(bytes.Repeat([]byte{0xaa}, 32)), ContentB64: b64}},
	}); err == nil {
		t.Fatal("hash mismatch accepted")
	}

	// Verify symlink refused on source and destination.
	symSrc := t.TempDir()
	symCertDir := filepath.Join(symSrc, "caddy", "certificates", "acme")
	_ = os.MkdirAll(symCertDir, 0o700)
	_ = os.Symlink("/etc/hosts", filepath.Join(symCertDir, "evil.crt"))
	if _, err := ReadCertBundle(symSrc); err == nil {
		t.Fatal("source symlink accepted")
	}

	symDst := t.TempDir()
	symDstDir := filepath.Join(symDst, "caddy", "certificates", "acme")
	_ = os.MkdirAll(symDstDir, 0o700)
	_ = os.Symlink(filepath.Join(symDst, "elsewhere"), filepath.Join(symDstDir, "a.crt"))
	if _, err := InstallCertBundle(symDst, CertBundle{
		Version: ProtocolVersion,
		Files:   []CertFile{{Path: "caddy/certificates/acme/a.crt", SHA256: hex.EncodeToString(sum[:]), ContentB64: b64}},
	}); err == nil {
		t.Fatal("destination symlink accepted")
	}

	// Empty certs returns ErrEmptyCerts.
	if _, err := ReadCertBundle(t.TempDir()); !errors.Is(err, ErrEmptyCerts) {
		t.Fatalf("empty dir err = %v, want ErrEmptyCerts", err)
	}
}
