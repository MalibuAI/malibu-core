package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/dbimport"
)

// Exit codes of the one-shot database-transfer modes
// (deploy/tee/DB-IMPORT.md).
const (
	exitOK = 0
	// exitFailed: the mode could not run or refused.
	exitFailed = 1
	// exitJournalPending: -journal-status found unsealed, quarantined or
	// unreadable settlement-journal records.
	exitJournalPending = 3
)

// runJournalStatus is -journal-status <dir>. It never opens the journal for
// writing and never takes the instance lock. It also reports the journal
// mirror beside dir: a mirror whose adoption has not finished fails too.
func runJournalStatus(dir string, stdout, stderr io.Writer) int {
	status, err := dbimport.ReadJournalStatus(dir)
	if err != nil {
		fmt.Fprintf(stderr, "journal-status: %v\n", err)
		return exitFailed
	}
	dbimport.PrintJournalStatus(stdout, status)
	mirror, err := dbimport.ReadJournalMirrorStatus(dir)
	if err != nil {
		fmt.Fprintf(stderr, "journal-status: mirror: %v\n", err)
		return exitFailed
	}
	dbimport.PrintJournalMirrorStatus(stdout, mirror)
	held, err := dbimport.ReadJournalHeldMirrorStatus(dir)
	if err != nil {
		fmt.Fprintf(stderr, "journal-status: held mirror: %v\n", err)
		return exitFailed
	}
	dbimport.PrintJournalMirrorStatus(stdout, held)
	if !status.Clean() || mirror.AdoptionPending() || held.AdoptionPending() {
		return exitJournalPending
	}
	return exitOK
}

// runExportDB is -export-db <src> -export-out <file>. The key goes to stdout
// only; errors go to stderr and never contain it.
func runExportDB(ctx context.Context, src, out, tmpDir string, stdout, stderr io.Writer) int {
	res, err := dbimport.Export(ctx, src, out, tmpDir)
	if err != nil {
		fmt.Fprintf(stderr, "export-db: %v\n", err)
		return exitFailed
	}
	dbimport.PrintExport(stdout, res, out)
	return exitOK
}

// runImportDB is -import-db: the one-shot step that runs before the gateway
// in the TEE CVM. It reads only storage.driver and storage.db_path from the gateway's config
// (config.LoadStoragePath, which resolves no env: secrets, so the step
// needs none of them) and the DB_IMPORT_* environment.
func runImportDB(ctx context.Context, configPath string, getenv func(string) string, maxBytes int64, timeout time.Duration, stdout, stderr io.Writer) int {
	role := strings.TrimSpace(getenv(envReplicationRole))
	if (role != "" && role != rolePrimary) || strings.TrimSpace(getenv(envPeerURL)) != "" || strings.TrimSpace(getenv(envStandbyListen)) != "" {
		fmt.Fprintln(stderr, "import-db: refused when standby/non-primary replication settings are present")
		return exitFailed
	}
	dbPath, err := config.LoadStoragePath(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "import-db: load config: %v\n", err)
		return exitFailed
	}
	outcome, err := dbimport.Import(ctx, dbimport.Options{
		DBPath:             dbPath,
		Env:                dbimport.EnvFrom(getenv),
		MaxCiphertextBytes: maxBytes,
		Timeout:            timeout,
		Log:                stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "import-db: FAILED: %v\n", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "import-db: %s\n", outcome)
	return exitOK
}
