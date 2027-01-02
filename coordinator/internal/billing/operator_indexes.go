package billing

import (
	"context"
	"database/sql"
	"fmt"
)

// Additive indexes that only `coordinator migrate-indexes` builds, never
// daemon startup (SPEC-002 R-2 / ISS-188): the routed charge rollup read
// indexes and the opt-in ledger credit indexes.

// OperatorIndexState mirrors requestlog.MigrationKeyState so `coordinator
// migrate-indexes --check` reports these indexes in the same schema without
// a package dependency cycle.
type OperatorIndexState struct {
	Key            string   `json:"key"`
	ColumnNames    []string `json:"column_names"`
	ColumnsPresent bool     `json:"columns_present"`
	IndexName      string   `json:"index_name"`
	IndexPresent   bool     `json:"index_present"`
	// State is legacy, unindexed or indexed, or unknown when reading the
	// schema failed (Error says why). One failing key never hides the
	// others (#355 P1.5 follow-up).
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// operatorIndex is one additive index that only `coordinator migrate-indexes`
// builds.
type operatorIndex struct {
	key     string
	table   string
	columns []string
	index   string
	ddl     string
}

// operatorIndexState reads one index's state. tableExists is false, with a
// zero state, when its table does not exist yet.
func operatorIndexState(ctx context.Context, db *sql.DB, what string, item operatorIndex) (state OperatorIndexState, tableExists bool, err error) {
	var tblExists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, item.table).Scan(&tblExists); err != nil {
		return OperatorIndexState{}, false, fmt.Errorf("%s: check table %s: %w", what, item.table, err)
	}
	if tblExists == 0 {
		return OperatorIndexState{}, false, nil
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info("`+item.table+`")`)
	if err != nil {
		return OperatorIndexState{}, true, fmt.Errorf("%s: table_info %s: %w", what, item.table, err)
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return OperatorIndexState{}, true, fmt.Errorf("%s: table_info %s: %w", what, item.table, err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return OperatorIndexState{}, true, fmt.Errorf("%s: table_info %s: %w", what, item.table, err)
	}
	_ = rows.Close()
	colsPresent := true
	for _, c := range item.columns {
		if !cols[c] {
			colsPresent = false
			break
		}
	}
	var idxExists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, item.index).Scan(&idxExists); err != nil {
		return OperatorIndexState{}, true, fmt.Errorf("%s: check index %s: %w", what, item.index, err)
	}
	st := "indexed"
	if !colsPresent {
		st = "legacy"
	} else if idxExists == 0 {
		st = "unindexed"
	}
	return OperatorIndexState{
		Key:            item.key,
		ColumnNames:    append([]string{}, item.columns...),
		ColumnsPresent: colsPresent,
		IndexName:      item.index,
		IndexPresent:   idxExists > 0,
		State:          st,
	}, true, nil
}

// operatorIndexStates reports every index whose table exists. A key whose
// schema read fails is reported as unknown, with its error, and the rest are
// still read, so the returned error is always nil (kept for the callers'
// signatures).
func operatorIndexStates(ctx context.Context, db *sql.DB, what string, items []operatorIndex) ([]OperatorIndexState, error) {
	var out []OperatorIndexState
	for _, item := range items {
		st, exists, err := operatorIndexState(ctx, db, what, item)
		if err != nil {
			out = append(out, OperatorIndexState{
				Key:         item.key,
				ColumnNames: append([]string{}, item.columns...),
				IndexName:   item.index,
				State:       "unknown",
				Error:       err.Error(),
			})
			continue
		}
		if exists {
			out = append(out, st)
		}
	}
	return out, nil
}

// ensureOperatorIndexes builds every index whose table exists with all of
// the index's columns. A legacy table (a column missing) is skipped, as
// --check reports it legacy, instead of failing the CREATE INDEX (#355 P1.5
// follow-up); the daemon's migration adds the column, and the next run
// builds it.
func ensureOperatorIndexes(ctx context.Context, db *sql.DB, what string, items []operatorIndex) error {
	for _, item := range items {
		st, exists, err := operatorIndexState(ctx, db, what, item)
		if err != nil {
			return err
		}
		if !exists || !st.ColumnsPresent {
			continue
		}
		if _, err := db.ExecContext(ctx, item.ddl); err != nil {
			return fmt.Errorf("%s: create index on %s: %w", what, item.table, err)
		}
	}
	return nil
}
