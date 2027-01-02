package billing

import (
	"context"
	"database/sql"
)

// Operator-built ledger_request_credits indexes (#355 P1.5). The first build
// of an index on ledger_request_credits reads the whole table while it holds
// the write lock, longer than the daemon's busy timeout on a large ledger.
// The daemon never builds them, and neither does a plain `coordinator
// migrate-indexes`, which deploy tooling runs whenever --check is not
// indexed: the operator runs `coordinator migrate-indexes --ledger-indexes`
// in a quiet window, and --check reports them without moving the aggregate
// migration_state. Every query they serve is correct without them; it only
// walks more rows until they exist.
//
//   - idx_lrc_settlement_request bounds lookups of one payout's credits by
//     settlement_id: the payout source re-check that voids a payout, the
//     payout void itself, and the ledger rollup's per-payout request walk
//     (settlement_id = ? AND request_id > ? ORDER BY request_id). Partial on
//     settlement_id IS NOT NULL, which "settlement_id = ?" implies, so
//     unsettled credits cost nothing.
//
// The settlement run's quarantine UPDATEs are not served here: they walk the
// rowid range above the settlement quarantine watermark (#355 P1.5 follow-up).
var ledgerCreditIndexes = []operatorIndex{
	{
		key:     "ledger_credits_settlement_request",
		table:   "ledger_request_credits",
		columns: []string{"settlement_id", "request_id"},
		index:   "idx_lrc_settlement_request",
		ddl:     `CREATE INDEX IF NOT EXISTS idx_lrc_settlement_request ON ledger_request_credits(settlement_id, request_id) WHERE settlement_id IS NOT NULL`,
	},
}

// LedgerCreditIndexStates reports the operator-built ledger credit indexes
// without changing the database, in the `migrate-indexes --check` schema. A
// key whose schema read fails is reported as unknown; the error is always
// nil.
func LedgerCreditIndexStates(ctx context.Context, db *sql.DB) ([]OperatorIndexState, error) {
	return operatorIndexStates(ctx, db, "ledger credit indexes", ledgerCreditIndexes)
}

// EnsureLedgerCreditIndexes builds the operator-built ledger credit indexes.
// Only `coordinator migrate-indexes` calls it, never daemon startup.
func EnsureLedgerCreditIndexes(ctx context.Context, db *sql.DB) error {
	return ensureOperatorIndexes(ctx, db, "ledger credit indexes", ledgerCreditIndexes)
}
