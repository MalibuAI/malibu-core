package main

import (
	"context"
	"time"

	"github.com/augstar/macprovider-gateway/internal/dbimport"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// importRecordLookupDelays are the pauses between the import record
// lookups of the boot gate: 3 attempts over about 2 s, so a transient error
// right after a successful migrate does not crash-loop the gateway.
var importRecordLookupDelays = []time.Duration{700 * time.Millisecond, 1300 * time.Millisecond}

// retryingImportRecordReader retries a failed import record lookup; the
// last error is returned if every attempt fails.
type retryingImportRecordReader struct {
	inner  dbimport.ImportRecordReader
	delays []time.Duration
	sleep  func(context.Context, time.Duration) error
}

func (r retryingImportRecordReader) ImportRecord(ctx context.Context) (sqlite.ImportRecord, bool, error) {
	rec, found, err := r.inner.ImportRecord(ctx)
	for _, d := range r.delays {
		if err == nil {
			break
		}
		if serr := r.sleep(ctx, d); serr != nil {
			return sqlite.ImportRecord{}, false, err
		}
		rec, found, err = r.inner.ImportRecord(ctx)
	}
	return rec, found, err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// importBootGate is the gateway's per-boot proof gate (deploy/tee/
// DB-IMPORT.md, "Per-boot proof"). main runs it on the primary store right
// after Open (so after Migrate) and before the settlement journal, the
// router and the listener, in normal and -check runs alike. A non-nil
// error means exit with exitImportBootUnproven: dbimport.ErrBootUnproven
// for an imported database without this boot's proof (or an unreadable
// boot id), dbimport.ErrImportUndetermined when the record lookup still
// fails after the retries.
func importBootGate(ctx context.Context, store dbimport.ImportRecordReader, dbPath string, bootID dbimport.BootIDFunc) error {
	return dbimport.CheckBootProof(ctx, retryingImportRecordReader{inner: store, delays: importRecordLookupDelays, sleep: sleepCtx}, dbPath, bootID)
}
