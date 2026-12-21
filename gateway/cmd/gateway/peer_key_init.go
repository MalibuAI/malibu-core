package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/replica"
)

const (
	envDstackSocket    = "MACPROVIDER_DSTACK_SOCKET"
	envPeerKeyPath     = "MACPROVIDER_PEER_KEY_PATH"
	envPeerKeyOut      = "MACPROVIDER_PEER_KEY_OUT"
	defaultDstackSock  = "/var/run/dstack.sock"
	defaultPeerKeyPath = "malibu-gateway-peer/v1"
	defaultPeerKeyOut  = "/run/malibu-peer/seed"
	peerKeyPurpose     = "peer-mtls"
	peerKeyAlgorithm   = "ed25519"
)

type dstackKeyGetter interface {
	GetKey(ctx context.Context, path, purpose, algorithm string) ([]byte, error)
}

// runPeerKeyInit is -peer-key-init: a one-shot init step in TEE deployments
// that derives the shared 32-byte peer seed from the dstack guest agent socket
// and writes it owner-only (0400, 64 lowercase hex chars) to a tmpfs volume.
// The seed is never printed or passed via process environment variables.
func runPeerKeyInit(ctx context.Context, getenv func(string) string, getter dstackKeyGetter, stdout, stderr io.Writer) int {
	get := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	sock := get(envDstackSocket, defaultDstackSock)
	keyPath := get(envPeerKeyPath, defaultPeerKeyPath)
	outPath := get(envPeerKeyOut, defaultPeerKeyOut)
	if !filepath.IsAbs(outPath) {
		fmt.Fprintf(stderr, "peer-key-init: %s must be an absolute path\n", envPeerKeyOut)
		return exitFailed
	}
	if getter == nil {
		getter = &ehbp.DstackSocketKeyProvider{SocketPath: sock, Timeout: 10 * time.Second}
	}
	seed, err := getter.GetKey(ctx, keyPath, peerKeyPurpose, peerKeyAlgorithm)
	if err != nil {
		fmt.Fprintf(stderr, "peer-key-init: derive key failed: %v\n", err)
		return exitFailed
	}
	if len(seed) != replica.SeedBytes {
		fmt.Fprintf(stderr, "peer-key-init: derived key length %d, want %d\n", len(seed), replica.SeedBytes)
		return exitFailed
	}
	id, err := replica.NewPeerIdentity(seed)
	if err != nil {
		fmt.Fprintf(stderr, "peer-key-init: invalid derived key: %v\n", err)
		return exitFailed
	}
	seedHex := hex.EncodeToString(seed) + "\n"
	if err := writeSeedFileAtomic(outPath, []byte(seedHex)); err != nil {
		fmt.Fprintf(stderr, "peer-key-init: write seed file failed: %v\n", err)
		return exitFailed
	}
	// Print only the public-key fingerprint, never the seed.
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	pubSum := sha256.Sum256(pub)
	fmt.Fprintf(stdout, "peer-key-init: wrote seed to %s (peer_key=%s, pub_sha256_prefix=%x)\n", outPath, id.Fingerprint(), pubSum[:8])
	return exitOK
}

// writeSeedFileAtomic writes data to outPath atomically with mode 0400,
// refusing symlinks on outPath and its parent directory.
func writeSeedFileAtomic(outPath string, data []byte) error {
	dir := filepath.Dir(outPath)
	dfi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if dfi.Mode()&os.ModeSymlink != 0 || !dfi.IsDir() {
		return fmt.Errorf("output directory %s must be a real directory", dir)
	}
	if fi, err := os.Lstat(outPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("output path %s must not be a symlink or special file", outPath)
		}
		// Replace an existing 0400 file cleanly (rename atomically replaces).
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".seed.tmp-*")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	defer os.Remove(tmp)
	if err := tmpFile.Chmod(0o400); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, outPath); err != nil {
		return err
	}
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
