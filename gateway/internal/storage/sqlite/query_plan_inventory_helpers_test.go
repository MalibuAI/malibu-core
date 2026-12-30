package sqlite

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Query-plan inventory harness (Epic #355, AGENTS.md "SQLite Hygiene").
// Production gateway.db has no sqlite_stat1, so every inventory query is
// planned twice: on the freshly migrated schema without statistics, and after
// ANALYZE over synthetic rows (planQueryAnalyze). A plan fails when it scans a
// table (or walks a whole index: "SCAN t USING INDEX") that is not on the
// small-table allowlist, or builds an AUTOMATIC index.

// planCase is one inventory entry.
type planCase struct {
	name  string
	class string // "hot" (request path / money write) or "periodic" (retention, rollup, sweep)
	db    string // "" = gateway.db
	sql   string
	// args binds the placeholders; nil binds 1 to each (planArgs). Values
	// do not change a plan without statistics on value distribution.
	args []any
	// src, when set, is the non-test file that must contain sql verbatim
	// (whitespace-normalised), so the inventory cannot drift from production.
	// Empty when sql is the production const itself. srcText, when set, is
	// checked in place of sql (for statements assembled from fragments).
	src     string
	srcText string
	// srcValues gives the SQL of Go values joined into srcText for this
	// entry only (e.g. a loop variable); planSrcValues holds shared ones.
	srcValues map[string]string
	// want are substrings the plan must contain (e.g. the intended index).
	want []string
	// allowScan lists tables this query may SCAN, with the reason in a
	// comment at the entry. Bounded tables only.
	allowScan []string
}

// planSmallTables (table -> reason) and planBoundedIndexes (partial index ->
// reason) are declared next to each service's inventory: tables whose size
// does not grow with traffic, and partial indexes that only hold in-flight
// rows, so walking them is bounded.

func planDetails(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN %q: %v", firstLine(query), err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var (
	planScanRE      = regexp.MustCompile(`^SCAN (\S+)`)
	planScanIndexRE = regexp.MustCompile(`USING (?:COVERING )?INDEX (\S+)`)
)

// planViolations lists the plan steps that break the inventory rules.
func planViolations(c planCase, plan []string) []string {
	allowed := map[string]bool{}
	for _, tbl := range c.allowScan {
		allowed[tbl] = true
	}
	var bad []string
	for _, step := range plan {
		if strings.Contains(step, "AUTOMATIC") {
			bad = append(bad, step)
			continue
		}
		m := planScanRE.FindStringSubmatch(step)
		if m == nil || strings.HasPrefix(step, "SCAN CONSTANT ROW") || strings.HasPrefix(m[1], "(subquery-") {
			continue // a constant row, or the rows a bounded subquery produced
		}
		if idx := planScanIndexRE.FindStringSubmatch(step); idx != nil && planBoundedIndexes[idx[1]] != "" {
			continue // a partial index over in-flight rows only
		}
		// SQLite prints the alias when the query gives one, so allowScan
		// entries name the alias as written in the query.
		tbl := m[1]
		if allowed[tbl] || planSmallTables[tbl] != "" || strings.HasPrefix(tbl, "json_each") {
			continue
		}
		bad = append(bad, step)
	}
	for _, w := range c.want {
		if !strings.Contains(strings.Join(plan, "\n"), w) {
			bad = append(bad, "missing "+w)
		}
	}
	return bad
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func normaliseSQL(s string) string { return strings.Join(strings.Fields(s), " ") }

// assertPlanSources ties every entry to the production SQL, so the gate
// cannot keep planning an old copy after the real statement changes:
//   - src "" : sql must equal (whitespace-normalised) one whole raw string
//     literal in a non-test file of this package; a production const used
//     directly as sql passes this way.
//   - src "code": sql is built by calling production code (a const
//     concatenation or a SQL-building function), so there is no copy.
//   - src file, no srcText: sql must equal a whole raw string literal of
//     that file.
//   - src file and srcText: srcText is the statement's whole Go expression
//     as it appears in the file, from its first backtick to its last (raw
//     literals joined with + to Go values). It must appear in the file with
//     no further + on either side, and its literal pieces must appear in sql
//     in the same order.
func assertPlanSources(t *testing.T, cases []planCase) {
	t.Helper()
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string]string{}
	literals := map[string]map[string]bool{}
	all := map[string]bool{}
	for _, f := range files {
		name := f.Name()
		if f.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		bodies[name] = normaliseSQL(string(raw))
		literals[name] = map[string]bool{}
		for _, m := range planWriteLiteralRE.FindAllStringSubmatch(string(raw), -1) {
			n := normaliseSQL(m[1])
			literals[name][n] = true
			all[n] = true
		}
	}
	for _, c := range cases {
		want := normaliseSQL(c.sql)
		switch {
		case c.src == "code":
		case c.src == "":
			if !all[want] {
				t.Errorf("%s: sql is not a whole literal of this package; set src (or src \"code\" when sql calls production code)", c.name)
			}
		case c.srcText == "":
			lits, ok := literals[c.src]
			if !ok {
				t.Errorf("%s: src %s is not a non-test file of this package", c.name, c.src)
			} else if !lits[want] {
				t.Errorf("%s: sql is no longer a whole literal of %s; update the entry to the production query", c.name, c.src)
			}
		default:
			assertPlanSourceExpr(t, c, bodies[c.src], want)
		}
	}
}

func assertPlanSourceExpr(t *testing.T, c planCase, body, want string) {
	t.Helper()
	expr := normaliseSQL(c.srcText)
	if !strings.HasPrefix(expr, "`") {
		t.Errorf("%s: srcText must be the whole Go expression, from its first backtick", c.name)
		return
	}
	i := strings.Index(body, expr)
	if i < 0 {
		t.Errorf("%s: srcText no longer appears in %s; update the entry to the production query", c.name, c.src)
		return
	}
	before := strings.TrimRight(body[:i], " ")
	after := strings.TrimLeft(body[i+len(expr):], " ")
	if strings.HasSuffix(before, "+") || strings.HasPrefix(after, "+") {
		t.Errorf("%s: srcText in %s is part of a longer expression; include all of it", c.name, c.src)
	}
	rest := want
	for k, piece := range strings.Split(expr, "`") {
		piece = strings.TrimSpace(piece)
		if k%2 == 0 || piece == "" {
			continue // Go between literals, or an empty literal
		}
		j := strings.Index(rest, piece)
		if j < 0 {
			t.Errorf("%s: literal %q of srcText is missing from sql (or out of order)", c.name, piece)
			return
		}
		rest = rest[j+len(piece):]
	}
}

// planResolve fills sql for entries that give only srcText: the statement
// is assembled from srcText's literals and the SQL of the Go values between
// them (srcValues, then planSrcValues), so the planned text is the
// production expression itself.
func planResolve(t *testing.T, cases []planCase) []planCase {
	t.Helper()
	for i := range cases {
		c := &cases[i]
		if c.srcText == "" || c.sql != "" {
			continue
		}
		var b strings.Builder
		for k, part := range strings.Split(c.srcText, "`") {
			if k%2 == 1 {
				b.WriteString(part)
				continue
			}
			code := strings.TrimSpace(strings.Trim(strings.TrimSpace(part), "+"))
			if code == "" {
				continue
			}
			v, ok := c.srcValues[code]
			if !ok {
				v, ok = planSrcValues[code]
			}
			if !ok {
				t.Fatalf("%s: no SQL for Go value %q in srcText; add it to srcValues or planSrcValues", c.name, code)
			}
			b.WriteString(v)
		}
		c.sql = b.String()
	}
	return cases
}

// planFillAndAnalyze inserts rows synthetic rows into every table of db and
// runs ANALYZE. Triggers are dropped first (this is a throwaway database), and
// CHECK/foreign-key constraints are off: only the statistics matter. Columns
// of a unique index or primary key get one distinct value per row; time-like
// columns increase with the row; status-like columns take 4 values and every
// other column 50, so non-unique indexes look as selective as they are in
// production rather than perfectly selective.
//
// finished maps table -> column -> the value rows take once their lifecycle
// ends (a charged hold, a settled reservation). In production almost every
// row is finished and the partial indexes over in-flight rows are small, so
// 19 of every 20 synthetic rows take that value before ANALYZE.
func planFillAndAnalyze(t *testing.T, db *sql.DB, rows int, finished map[string]map[string]any) {
	t.Helper()
	mustExec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`PRAGMA foreign_keys = OFF`)
	mustExec(`PRAGMA ignore_check_constraints = ON`)
	triggers := planStrings(t, db, `SELECT name FROM sqlite_master WHERE type = 'trigger'`)
	for _, name := range triggers {
		mustExec(`DROP TRIGGER IF EXISTS "` + name + `"`)
	}
	tables := planStrings(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND sql NOT LIKE 'CREATE VIRTUAL%' ORDER BY name`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range tables {
		cols, unique := planColumns(t, tx, tbl)
		if len(cols) == 0 {
			continue
		}
		names := make([]string, len(cols))
		marks := make([]string, len(cols))
		for i, c := range cols {
			names[i] = `"` + c.name + `"`
			marks[i] = "?"
		}
		stmt, err := tx.Prepare(fmt.Sprintf(`INSERT OR IGNORE INTO "%s" (%s) VALUES (%s)`, tbl, strings.Join(names, ","), strings.Join(marks, ",")))
		if err != nil {
			t.Fatalf("prepare %s: %v", tbl, err)
		}
		for r := 1; r <= rows; r++ {
			vals := make([]any, len(cols))
			for i, c := range cols {
				vals[i] = planValue(c, unique[c.name], r)
			}
			if _, err := stmt.Exec(vals...); err != nil {
				t.Fatalf("fill %s: %v", tbl, err)
			}
		}
		_ = stmt.Close()
	}
	present := map[string]bool{}
	for _, tbl := range tables {
		present[tbl] = true
	}
	for tbl, cols := range finished {
		if !present[tbl] {
			continue // another database of the service
		}
		for col, v := range cols {
			if _, err := tx.Exec(fmt.Sprintf(`UPDATE "%s" SET "%s" = ? WHERE rowid %% 20 <> 0`, tbl, col), v); err != nil {
				t.Fatalf("finish %s.%s: %v", tbl, col, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustExec(`ANALYZE`)
	// Keep the per-index row estimates (sqlite_stat1) but not the STAT4
	// samples: synthetic values never equal the literals in the queries
	// ('metadata_only', 'prepaid', ...), so samples would tell the planner
	// those predicates match nothing and reward whatever index tests them.
	var stat4 int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_stat4'`).Scan(&stat4); err != nil {
		t.Fatal(err)
	}
	if stat4 > 0 {
		mustExec(`DELETE FROM sqlite_stat4`)
	}
	mustExec(`ANALYZE sqlite_schema`) // reload the statistics
	var stats int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_stat1`).Scan(&stats); err != nil {
		t.Fatal(err)
	}
	if n := stats; n == 0 {
		t.Fatal("ANALYZE wrote no statistics")
	}
}

type planColumn struct {
	name     string
	affinity string // "int", "real", "text", "blob"
	pk       bool
}

func planColumns(t *testing.T, tx *sql.Tx, table string) ([]planColumn, map[string]bool) {
	t.Helper()
	rows, err := tx.Query(`SELECT name, type, pk, hidden FROM pragma_table_xinfo(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	var cols []planColumn
	unique := map[string]bool{}
	for rows.Next() {
		var name, typ string
		var pk, hidden int
		if err := rows.Scan(&name, &typ, &pk, &hidden); err != nil {
			t.Fatal(err)
		}
		if hidden != 0 { // generated or hidden columns take no value
			continue
		}
		cols = append(cols, planColumn{name: name, affinity: planAffinity(typ), pk: pk > 0})
		if pk > 0 {
			unique[name] = true
		}
	}
	rows.Close()
	idx, err := tx.Query(`SELECT il.name FROM pragma_index_list(?) il WHERE il."unique" = 1`, table)
	if err != nil {
		t.Fatal(err)
	}
	var uniqueIdx []string
	for idx.Next() {
		var n string
		if err := idx.Scan(&n); err != nil {
			t.Fatal(err)
		}
		uniqueIdx = append(uniqueIdx, n)
	}
	idx.Close()
	for _, n := range uniqueIdx {
		ic, err := tx.Query(`SELECT name FROM pragma_index_info(?) WHERE name IS NOT NULL`, n)
		if err != nil {
			t.Fatal(err)
		}
		for ic.Next() {
			var c string
			if err := ic.Scan(&c); err != nil {
				t.Fatal(err)
			}
			unique[c] = true
		}
		ic.Close()
	}
	return cols, unique
}

func planAffinity(typ string) string {
	u := strings.ToUpper(typ)
	switch {
	case strings.Contains(u, "INT"):
		return "int"
	case strings.Contains(u, "CHAR"), strings.Contains(u, "CLOB"), strings.Contains(u, "TEXT"):
		return "text"
	case strings.Contains(u, "BLOB"):
		return "blob"
	case strings.Contains(u, "REAL"), strings.Contains(u, "FLOA"), strings.Contains(u, "DOUB"):
		return "real"
	case u == "":
		return "blob"
	default:
		return "int"
	}
}

var (
	planTimeCol   = regexp.MustCompile(`(_at|_utc|_unix|_ms|_ns|_ts|time|date|day|hour|deadline|expires|created|updated|_until|cutoff)`)
	planStatusCol = regexp.MustCompile(`(status|state|kind|closed|outcome|mode|type|class|flag|is_|enabled|active|revoked|source|reason|paid|stage)`)
)

func planValue(c planColumn, unique bool, r int) any {
	n := strings.ToLower(c.name)
	v := r % 50
	switch {
	case unique || c.pk:
		v = r
	case planTimeCol.MatchString(n):
		v = 1_700_000_000 + r
	case planStatusCol.MatchString(n):
		v = r % 4
	}
	switch c.affinity {
	case "text":
		if planTimeCol.MatchString(n) && !unique {
			return fmt.Sprintf("2026-01-01T00:00:%06dZ", v%1_000_000)
		}
		return fmt.Sprintf("%s-%d", c.name, v)
	case "blob":
		return []byte(fmt.Sprintf("%s-%d", c.name, v))
	case "real":
		return float64(v)
	default:
		return int64(v)
	}
}

func planStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// runPlanInventory plans every case on dbs (keyed by planCase.db) and reports
// violations with the full plan.
func runPlanInventory(t *testing.T, mode string, dbs map[string]*sql.DB, cases []planCase) {
	t.Helper()
	for _, c := range cases {
		db := dbs[c.db]
		if db == nil {
			t.Fatalf("%s: no database %q", c.name, c.db)
		}
		args := c.args
		if args == nil {
			args = planArgs(c.sql)
		}
		plan := planDetails(t, db, c.sql, args...)
		if bad := planViolations(c, plan); len(bad) > 0 {
			t.Errorf("[%s] %s (%s): %v\n  plan: %s", mode, c.name, c.class, bad, strings.Join(plan, " | "))
		}
	}
}

var planNumberedArgRE = regexp.MustCompile(`\?([0-9]+)`)

// planArgs binds 1 to every placeholder of query: the highest ?N when the
// query numbers them, else one per '?' outside string literals.
func planArgs(query string) []any {
	n := 0
	if m := planNumberedArgRE.FindAllStringSubmatch(query, -1); len(m) > 0 {
		for _, x := range m {
			var v int
			fmt.Sscanf(x[1], "%d", &v)
			n = max(n, v)
		}
	} else {
		quoted := false
		for _, r := range query {
			switch {
			case r == '\'':
				quoted = !quoted
			case r == '?' && !quoted:
				n++
			}
		}
	}
	args := make([]any, n)
	for i := range args {
		args[i] = int64(1)
	}
	return args
}

var planDeleteRE = regexp.MustCompile(`(?i)DELETE\s+FROM\s+"?([a-z_][a-z0-9_]*)`)

// assertDeleteTargetsCovered fails when a non-test file of this package
// deletes from a table that no inventory entry deletes from and that is not
// on the allowlist: a new prune or retention job must add its plan here.
func assertDeleteTargetsCovered(t *testing.T, cases []planCase, allow map[string]string) {
	t.Helper()
	covered := map[string]bool{}
	for _, c := range cases {
		for _, m := range planDeleteRE.FindAllStringSubmatch(c.sql, -1) {
			covered[strings.ToLower(m[1])] = true
		}
	}
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, f := range files {
		name := f.Name()
		if f.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range planDeleteRE.FindAllStringSubmatch(string(raw), -1) {
			tbl := strings.ToLower(m[1])
			if _, ok := seen[tbl]; !ok {
				seen[tbl] = name
			}
		}
	}
	var missing []string
	for tbl, file := range seen {
		if covered[tbl] || allow[tbl] != "" {
			continue
		}
		missing = append(missing, tbl+" ("+file+")")
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("DELETE targets without a query-plan inventory entry or allowlist reason: %v", missing)
	}
	for tbl := range allow {
		if _, ok := seen[tbl]; !ok {
			t.Errorf("delete allowlist entry %q matches no DELETE in this package; remove it", tbl)
		}
	}
}

// planWriteLiteralRE finds raw string literals; planWriteStartRE keeps those
// that are a complete UPDATE ... SET or DELETE FROM statement.
var (
	planWriteLiteralRE = regexp.MustCompile("(?s)`([^`]*)`")
	planWriteStartRE   = regexp.MustCompile(`(?is)^\s*(?:UPDATE\s+(?:OR\s+\w+\s+)?\w+\s+(?:AS\s+\w+\s+)?SET\b|DELETE\s+FROM\b)`)
)

// planWriteKey names one write literal in the allowlist: its file and the
// first 100 characters of its whitespace-normalised text.
func planWriteKey(file, query string) string {
	n := normaliseSQL(query)
	if len(n) > 100 {
		n = n[:100]
	}
	return file + ": " + n
}

// assertWriteLiteralsPlanned plans every complete UPDATE/DELETE raw string
// literal in the non-test .go files of dirs against dbs (first database
// that accepts it), without statistics, and fails on a table scan or
// whole-index walk unless the literal is on allow (key -> reason). This
// covers writes the curated inventory does not list. Literals that do not
// parse alone (fragments joined at run time, trigger bodies) are skipped:
// the curated inventory and the DELETE-target guard cover those.
func assertWriteLiteralsPlanned(t *testing.T, dirs []string, dbs []*sql.DB, allow map[string]string) {
	t.Helper()
	used := map[string]bool{}
	planned := 0
	for _, dir := range dirs {
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			name := f.Name()
			if f.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			for _, m := range planWriteLiteralRE.FindAllStringSubmatchIndex(text, -1) {
				query := text[m[2]:m[3]]
				if !planWriteStartRE.MatchString(query) {
					continue
				}
				// A literal joined to another expression is a fragment: its
				// statement is only known at run time.
				if strings.HasPrefix(strings.TrimLeft(text[m[1]:], " \t\n"), "+") ||
					strings.HasSuffix(strings.TrimRight(text[:m[0]], " \t\n"), "+") {
					continue
				}
				plan, ok := planTry(dbs, query)
				if !ok {
					continue
				}
				planned++
				key := planWriteKey(name, query)
				if v := planViolations(planCase{sql: query}, plan); len(v) > 0 {
					if allow[key] != "" {
						used[key] = true
						continue
					}
					t.Errorf("write literal %q: %v\n  plan: %s", key, v, strings.Join(plan, " | "))
				} else if allow[key] != "" {
					used[key] = true
					t.Errorf("write literal %q is allowlisted but plans without a scan; remove the entry", key)
				}
			}
		}
	}
	if planned == 0 {
		t.Fatal("no write literal planned: the sweep is not reading the package")
	}
	for key := range allow {
		if !used[key] {
			t.Errorf("write allowlist entry %q matches no literal; remove or update it", key)
		}
	}
}

// planTry returns the plan of query on the first database that accepts it.
func planTry(dbs []*sql.DB, query string) ([]string, bool) {
	for _, db := range dbs {
		rows, err := db.Query("EXPLAIN QUERY PLAN "+query, planArgs(query)...)
		if err != nil {
			continue
		}
		var plan []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				rows.Close()
				return nil, false
			}
			plan = append(plan, detail)
		}
		err = rows.Err()
		rows.Close()
		if err == nil {
			return plan, true
		}
	}
	return nil, false
}
