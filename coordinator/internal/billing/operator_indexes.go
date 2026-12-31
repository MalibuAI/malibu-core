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
	State          string   `json:"state"`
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

func operatorIndexStates(ctx context.Context, db *sql.DB, what string, items []operatorIndex) ([]OperatorIndexState, error) {
	var out []OperatorIndexState
	for _, item := range items {
		var tblExists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, item.table).Scan(&tblExists); err != nil {
			return nil, fmt.Errorf("%s: check table %s: %w", what, item.table, err)
		}
		if tblExists == 0 {
			continue
		}
		rows, err := db.QueryContext(ctx, `PRAGMA table_info("`+item.table+`")`)
		if err != nil {
			return nil, fmt.Errorf("%s: table_info %s: %w", what, item.table, err)
		}
		cols := map[string]bool{}
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				_ = rows.Close()
				return nil, err
			}
			cols[name] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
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
			return nil, fmt.Errorf("%s: check index %s: %w", what, item.index, err)
		}
		state := "indexed"
		if !colsPresent {
			state = "legacy"
		} else if idxExists == 0 {
			state = "unindexed"
		}
		out = append(out, OperatorIndexState{
			Key:            item.key,
			ColumnNames:    append([]string{}, item.columns...),
			ColumnsPresent: colsPresent,
			IndexName:      item.index,
			IndexPresent:   idxExists > 0,
			State:          state,
		})
	}
	return out, nil
}

func ensureOperatorIndexes(ctx context.Context, db *sql.DB, what string, items []operatorIndex) error {
	for _, item := range items {
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, item.table).Scan(&exists); err != nil {
			return fmt.Errorf("%s: check table %s: %w", what, item.table, err)
		}
		if exists == 0 {
			continue
		}
		if _, err := db.ExecContext(ctx, item.ddl); err != nil {
			return fmt.Errorf("%s: create index on %s: %w", what, item.table, err)
		}
	}
	return nil
}
