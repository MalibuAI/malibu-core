package main

import (
	"context"
	"fmt"
	"io"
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
// writing and never takes the instance lock.
func runJournalStatus(dir string, stdout, stderr io.Writer) int {
	status, err := dbimport.ReadJournalStatus(dir)
	if err != nil {
		fmt.Fprintf(stderr, "journal-status: %v\n", err)
		return exitFailed
	}
	dbimport.PrintJournalStatus(stdout, status)
	if !status.Clean() {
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
// in the TEE CVM. It loads the same config as the gateway for
// storage.db_path and reads the DB_IMPORT_* environment.
func runImportDB(ctx context.Context, configPath string, getenv func(string) string, maxBytes int64, timeout time.Duration, stdout, stderr io.Writer) int {
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "import-db: load config: %v\n", err)
		return exitFailed
	}
	outcome, err := dbimport.Import(ctx, dbimport.Options{
		DBPath:             cfg.Storage.DBPath,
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
