package sqlite

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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
	// srcAlso are further source snippets (whitespace-normalised) that must
	// stay in src, e.g. the column list a srcText value loops over.
	srcAlso []string
	// appendSQL is a suffix the code adds at run time (query += ...); it is
	// planned with sql, and srcAlso must tie its text.
	appendSQL string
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
		if weak := planWeakSearch(step); weak != "" && !allowed[weak] {
			bad = append(bad, "weak index prefix: "+step)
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

var planSearchRE = regexp.MustCompile(`^SEARCH (\S+)(?: AS \S+)? USING (?:COVERING )?INDEX (\S+) \(([^)]*)\)`)

// planWeakSearch returns the table of a SEARCH whose index constraint uses
// only low-cardinality columns (planLowCardinalityColumns, e.g. a 0/1
// flag): such a search walks most of the table. A partial index over
// in-flight rows (planBoundedIndexes) is exempt; allowScan naming the
// table exempts one entry.
func planWeakSearch(step string) string {
	m := planSearchRE.FindStringSubmatch(step)
	if m == nil || planBoundedIndexes[m[2]] != "" {
		return ""
	}
	for _, term := range strings.Split(m[3], " AND ") {
		col := strings.TrimLeft(strings.TrimSpace(term), "+")
		if i := strings.IndexAny(col, "=<>"); i >= 0 {
			col = col[:i]
		}
		if !planLowCardinalityColumns[col] {
			return ""
		}
	}
	return m[1]
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func normaliseSQL(s string) string { return strings.Join(strings.Fields(s), " ") }

// planRawLiteralRE finds raw string literals.
var planRawLiteralRE = regexp.MustCompile("(?s)`([^`]*)`")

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
		for _, m := range planRawLiteralRE.FindAllStringSubmatch(string(raw), -1) {
			n := normaliseSQL(m[1])
			literals[name][n] = true
			all[n] = true
		}
	}
	for _, c := range cases {
		for _, also := range c.srcAlso {
			if !strings.Contains(bodies[c.src], normaliseSQL(also)) {
				t.Errorf("%s: %q no longer appears in %s; update the entry", c.name, also, c.src)
			}
		}
		want := normaliseSQL(strings.TrimSuffix(c.sql, c.appendSQL))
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
	if !strings.HasPrefix(expr, "`") || strings.Count(expr, "`")%2 != 0 {
		t.Errorf("%s: srcText must be the whole Go expression, from its first backtick, with every literal closed", c.name)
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
		if c.appendSQL != "" {
			c.sql += c.appendSQL
		}
		if c.srcText == "" || c.sql != c.appendSQL {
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
		c.sql = b.String() + c.appendSQL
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

// planWriteStartRE matches text that starts an UPDATE ... SET or DELETE
// FROM statement, optionally after a WITH clause.
var planWriteStartRE = regexp.MustCompile(`(?is)^\s*(?:WITH\b.*?\)\s*)?(?:UPDATE\s+(?:OR\s+\w+\s+)?\w+\s+(?:AS\s+\w+\s+)?SET\b|DELETE\s+FROM\b)`)

// planWrite is one UPDATE/DELETE statement expression of a package: a
// string literal, or literals and string consts joined with +, as written
// at one site.
type planWrite struct {
	file string
	key  string // allowlist key (planWriteKey)
	sql  string // folded statement; "" when dynamic
	src  string // the Go expression, whitespace-normalised
}

// planWriteKey names a statement in the allowlists: its file, the first 60
// characters of its normalised text, and a hash of all of it, so an entry
// stops matching as soon as any part of the statement changes.
func planWriteKey(file, text string) string {
	n := normaliseSQL(text)
	sum := sha256.Sum256([]byte(n))
	if len(n) > 60 {
		n = n[:60]
	}
	return fmt.Sprintf("%s: %s #%x", file, n, sum[:4])
}

// planPackageWrites returns every UPDATE/DELETE statement expression in the
// non-test files of dir. String consts are folded into the expressions that
// use them. An expression that cannot be folded (a function call, a
// variable, or a variable later extended with +=) is dynamic: its sql is
// empty.
func planPackageWrites(t *testing.T, dir string) []planWrite {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]ast.Expr{}
	var files []*ast.File
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			files = append(files, f)
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				for _, spec := range gd.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							consts[name.Name] = vs.Values[i]
						}
					}
				}
			}
		}
	}
	var fold func(e ast.Expr, depth int) (string, bool)
	fold = func(e ast.Expr, depth int) (string, bool) {
		if depth > 50 {
			return "", false
		}
		switch e := e.(type) {
		case *ast.BasicLit:
			if e.Kind != token.STRING {
				return "", false
			}
			s, err := strconv.Unquote(e.Value)
			return s, err == nil
		case *ast.ParenExpr:
			return fold(e.X, depth+1)
		case *ast.Ident:
			if v, ok := consts[e.Name]; ok {
				return fold(v, depth+1)
			}
		case *ast.BinaryExpr:
			if e.Op == token.ADD {
				l, lok := fold(e.X, depth+1)
				r, rok := fold(e.Y, depth+1)
				return l + r, lok && rok
			}
		}
		return "", false
	}
	// prefix folds the leftmost literal run, for recognising a statement
	// that is only partly known.
	var prefix func(e ast.Expr) string
	prefix = func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.BinaryExpr:
			if e.Op == token.ADD {
				return prefix(e.X)
			}
		case *ast.ParenExpr:
			return prefix(e.X)
		}
		s, _ := fold(e, 0)
		return s
	}
	var out []planWrite
	for _, f := range files {
		name := filepath.Base(fset.Position(f.Pos()).Filename)
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		// Variables extended with += anywhere in the file are dynamic.
		extended := map[string]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && as.Tok == token.ADD_ASSIGN {
				for _, l := range as.Lhs {
					if name := planTargetName(l); name != "" {
						extended[name] = true
					}
				}
			}
			return true
		})
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			parent := ast.Node(nil)
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			stack = append(stack, n)
			e, ok := n.(ast.Expr)
			if !ok {
				return true
			}
			switch x := e.(type) {
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					return true
				}
			case *ast.BinaryExpr:
				if x.Op != token.ADD {
					return true
				}
			default:
				return true
			}
			if pb, ok := parent.(*ast.BinaryExpr); ok && pb.Op == token.ADD {
				return true // part of a larger expression
			}
			if _, ok := parent.(*ast.ParenExpr); ok {
				return true
			}
			// Returning false skips the children and also the nil call
			// that pops this node, so pop it here.
			stack = stack[:len(stack)-1]
			full, ok := fold(e, 0)
			text := full
			if !ok {
				text = prefix(e)
			}
			if !planWriteStartRE.MatchString(text) {
				return false
			}
			src := normaliseSQL(string(raw[fset.Position(e.Pos()).Offset:fset.Position(e.End()).Offset]))
			w := planWrite{file: name, src: src}
			switch p := parent.(type) {
			case *ast.AssignStmt:
				for _, l := range p.Lhs {
					if extended[planTargetName(l)] {
						ok = false
					}
				}
			case *ast.ValueSpec:
				for _, n := range p.Names {
					if extended[n.Name] {
						ok = false
					}
				}
			case *ast.KeyValueExpr:
				if extended[planTargetName(p.Key)] {
					ok = false
				}
			}
			if ok {
				w.sql = full
				w.key = planWriteKey(name, full)
			} else {
				w.key = planWriteKey(name, src)
			}
			out = append(out, w)
			return false
		})
	}
	return out
}

// planTargetName names an assignment target: a variable, or the field of
// a selector (s.q, cfg.query); "" otherwise.
func planTargetName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// assertWritesPlanned checks every UPDATE/DELETE statement of the
// non-test files of dirs (planPackageWrites), in addition to the curated
// inventory:
//   - a statement known at compile time is planned against dbs (the first
//     database that accepts it), without statistics and, when analyzed is
//     set, with them; a scan or whole-index walk fails unless scanAllow
//     (key -> reason) lists it;
//   - a dynamic statement must be a curated inventory entry's srcText (so
//     its assembled form is planned there) or be listed in dynamicAllow
//     (key -> reason);
//   - a statement the databases reject (TEMP tables, schema rewrites,
//     tables of another store) must be listed in dynamicAllow too.
//
// Allowlist entries that match nothing, or a statement that no longer
// scans, fail, so the lists cannot go stale.
func assertWritesPlanned(t *testing.T, dirs []string, dbs []*sql.DB, analyzed []*sql.DB, cases []planCase, scanAllow, dynamicAllow map[string]string) {
	t.Helper()
	tied := map[string]bool{}
	for _, c := range cases {
		if c.srcText != "" {
			tied[c.src+"\x00"+normaliseSQL(c.srcText)] = true
		}
	}
	usedScan, usedDynamic := map[string]bool{}, map[string]bool{}
	planned := 0
	for _, dir := range dirs {
		for _, w := range planPackageWrites(t, dir) {
			if w.sql == "" {
				if dir == "." && tied[w.file+"\x00"+w.src] {
					continue
				}
				if dynamicAllow[w.key] != "" {
					usedDynamic[w.key] = true
					continue
				}
				t.Errorf("dynamic write %q: add a curated inventory entry with srcText, or a dynamic allowlist reason\n  expr: %s", w.key, w.src)
				continue
			}
			plan, ok := planTry(dbs, w.sql)
			if !ok {
				if dynamicAllow[w.key] != "" {
					usedDynamic[w.key] = true
					continue
				}
				t.Errorf("write %q does not plan on the fixture; list it in the dynamic allowlist with a reason", w.key)
				continue
			}
			planned++
			v := planViolations(planCase{sql: w.sql}, plan)
			if len(v) == 0 && analyzed != nil {
				if aplan, ok := planTry(analyzed, w.sql); ok {
					v = planViolations(planCase{sql: w.sql}, aplan)
					plan = aplan
				}
			}
			switch {
			case len(v) > 0 && scanAllow[w.key] != "":
				usedScan[w.key] = true
			case len(v) > 0:
				t.Errorf("write %q: %v\n  plan: %s", w.key, v, strings.Join(plan, " | "))
			case scanAllow[w.key] != "":
				usedScan[w.key] = true
				t.Errorf("write %q is allowlisted but plans without a scan; remove the entry", w.key)
			}
		}
	}
	if planned == 0 {
		t.Fatal("no write statement planned: the sweep is not reading the package")
	}
	for key := range scanAllow {
		if !usedScan[key] {
			t.Errorf("scan allowlist entry %q matches no statement; remove or update it", key)
		}
	}
	for key := range dynamicAllow {
		if !usedDynamic[key] {
			t.Errorf("dynamic allowlist entry %q matches no statement; remove or update it", key)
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
