package main

import (
	"context"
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
	peerKeyInitTimeout = 15 * time.Second
)

type dstackKeyGetter interface {
	GetKey(ctx context.Context, path, purpose, algorithm string) ([]byte, error)
}

// runPeerKeyInit is -peer-key-init: a one-shot init step in TEE deployments
// that derives the shared 32-byte peer seed from the dstack guest agent socket
// (pinned to v0 KDF family) and writes it owner-only (0400, 64 lowercase hex
// chars) to a tmpfs volume. The seed is never printed or placed in env vars.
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
	if !filepath.IsAbs(outPath) || filepath.Clean(outPath) != outPath || strings.HasSuffix(outPath, "/") {
		fmt.Fprintf(stderr, "peer-key-init: %s must be a clean absolute file path\n", envPeerKeyOut)
		return exitFailed
	}
	if getter == nil {
		getter = &ehbp.DstackSocketKeyProvider{SocketPath: sock, Timeout: 10 * time.Second}
	}
	keyCtx, cancel := context.WithTimeout(ctx, peerKeyInitTimeout)
	defer cancel()
	seed, err := getter.GetKey(keyCtx, keyPath, peerKeyPurpose, peerKeyAlgorithm)
	if err != nil {
		fmt.Fprintf(stderr, "peer-key-init: derive key failed: %v\n", err)
		return exitFailed
	}
	defer clear(seed)
	if len(seed) != replica.SeedBytes {
		fmt.Fprintf(stderr, "peer-key-init: derived key length %d, want %d\n", len(seed), replica.SeedBytes)
		return exitFailed
	}
	id, err := replica.NewPeerIdentity(seed)
	if err != nil {
		fmt.Fprintf(stderr, "peer-key-init: invalid derived key: %v\n", err)
		return exitFailed
	}
	seedHex := []byte(hex.EncodeToString(seed) + "\n")
	defer clear(seedHex)
	if err := writeSeedFileAtomic(outPath, seedHex); err != nil {
		fmt.Fprintf(stderr, "peer-key-init: write seed file failed: %v\n", err)
		return exitFailed
	}
	// Print only the public-key fingerprint and KDF API version, never the seed.
	fmt.Fprintf(stdout, "peer-key-init: wrote seed to %s (kdf=%s, peer_key=%s)\n", outPath, ehbp.DstackKeyAPIVersion, id.Fingerprint())
	return exitOK
}

// writeSeedFileAtomic writes data to outPath atomically with mode 0400,
// refusing symlinks on outPath and its parent directory, and requiring the
// parent directory to have owner-only permissions (no group/other access).
func writeSeedFileAtomic(outPath string, data []byte) error {
	dir := filepath.Dir(outPath)
	dfi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if dfi.Mode()&os.ModeSymlink != 0 || !dfi.IsDir() {
		return fmt.Errorf("output directory %s must be a real directory", dir)
	}
	if dfi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("output directory %s mode %04o must be owner-only (no group/other permissions)", dir, dfi.Mode().Perm())
	}
	if fi, err := os.Lstat(outPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("output path %s must not be a symlink or special file", outPath)
		}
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
