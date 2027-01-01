package flop

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type recordedExec struct {
	query string
	args  []any
}

type fakeExecer struct {
	calls  []recordedExec
	failAt int // 1-based call index to fail; 0 = never
}

func (f *fakeExecer) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	f.calls = append(f.calls, recordedExec{query: query, args: args})
	if f.failAt > 0 && len(f.calls) == f.failAt {
		return nil, errors.New("boom")
	}
	return nil, nil
}

func TestBuildBatchValues(t *testing.T) {
	if got := buildBatchValues([]string{"", "::date", "::jsonb"}, 2); got != "($1,$2::date,$3::jsonb),($4,$5::date,$6::jsonb)" {
		t.Fatalf("got %q", got)
	}
	if got := buildBatchValues([]string{""}, 0); got != "" {
		t.Fatalf("zero rows: got %q", got)
	}
}

func TestExecBatchedInsertChunking(t *testing.T) {
	casts := []string{"", "::date"}
	for _, tc := range []struct {
		total     int
		wantSizes []int
	}{
		{0, nil},
		{1, []int{1}},
		{persistBatchSize - 1, []int{persistBatchSize - 1}},
		{persistBatchSize, []int{persistBatchSize}},
		{persistBatchSize + 1, []int{persistBatchSize, 1}},
		{2*persistBatchSize + 37, []int{persistBatchSize, persistBatchSize, 37}},
		{1234, []int{200, 200, 200, 200, 200, 200, 34}},
	} {
		t.Run(fmt.Sprint(tc.total), func(t *testing.T) {
			f := &fakeExecer{}
			err := execBatchedInsert(context.Background(), f, "INSERT INTO t (a,b) VALUES ", casts, " ON CONFLICT DO NOTHING", tc.total, func(i int) []any {
				return []any{i, fmt.Sprintf("d%d", i)}
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(f.calls) != len(tc.wantSizes) {
				t.Fatalf("calls=%d want %d", len(f.calls), len(tc.wantSizes))
			}
			next := 0
			for ci, c := range f.calls {
				n := tc.wantSizes[ci]
				if len(c.args) != n*len(casts) {
					t.Fatalf("call %d args=%d want %d", ci, len(c.args), n*len(casts))
				}
				if want := "INSERT INTO t (a,b) VALUES " + buildBatchValues(casts, n) + " ON CONFLICT DO NOTHING"; c.query != want {
					t.Fatalf("call %d query mismatch", ci)
				}
				if strings.Contains(c.query, fmt.Sprintf("$%d", n*len(casts)+1)) {
					t.Fatalf("call %d has placeholder beyond arg count", ci)
				}
				// Rows stay in order and every row is sent exactly once.
				for r := 0; r < n; r++ {
					if c.args[r*2] != next {
						t.Fatalf("call %d row %d = %v want %d", ci, r, c.args[r*2], next)
					}
					next++
				}
			}
			if next != tc.total {
				t.Fatalf("sent %d rows want %d", next, tc.total)
			}
		})
	}
}

func TestExecBatchedInsertStopsOnErrorAndChecksArity(t *testing.T) {
	f := &fakeExecer{failAt: 2}
	err := execBatchedInsert(context.Background(), f, "I ", []string{""}, "", 3*persistBatchSize, func(i int) []any { return []any{i} })
	if err == nil || len(f.calls) != 2 {
		t.Fatalf("err=%v calls=%d, want error after 2 calls", err, len(f.calls))
	}
	f = &fakeExecer{}
	if err := execBatchedInsert(context.Background(), f, "I ", []string{"", ""}, "", 1, func(int) []any { return []any{1} }); err == nil || len(f.calls) != 0 {
		t.Fatalf("arity mismatch not rejected: err=%v calls=%d", err, len(f.calls))
	}
}

func TestParamCountUnderPostgresLimit(t *testing.T) {
	for name, casts := range map[string][]string{"miners": minerInsertCasts, "daily": dailyInsertCasts, "ledger": ledgerInsertCasts} {
		if n := persistBatchSize * len(casts); n > 65535 {
			t.Fatalf("%s: %d params per batch exceeds 65535", name, n)
		}
	}
	if len(minerInsertCasts) != 20 || len(dailyInsertCasts) != 11 || len(ledgerInsertCasts) != 8 {
		t.Fatalf("column counts changed: %d/%d/%d", len(minerInsertCasts), len(dailyInsertCasts), len(ledgerInsertCasts))
	}
}

func TestDedupeKeepLastAndFirst(t *testing.T) {
	type kv struct{ k, v string }
	key := func(x kv) string { return x.k }
	in := []kv{{"a", "1"}, {"b", "1"}, {"a", "2"}, {"c", "1"}, {"b", "2"}, {"a", "3"}}
	last := dedupeKeepLast(in, key)
	if fmt.Sprint(last) != "[{a 3} {b 2} {c 1}]" {
		t.Fatalf("keepLast=%v", last)
	}
	first := dedupeKeepFirst(in, key)
	if fmt.Sprint(first) != "[{a 1} {b 1} {c 1}]" {
		t.Fatalf("keepFirst=%v", first)
	}
	if fmt.Sprint(in) != "[{a 1} {b 1} {a 2} {c 1} {b 2} {a 3}]" {
		t.Fatalf("input mutated: %v", in)
	}
	if got := dedupeKeepLast([]kv(nil), key); len(got) != 0 {
		t.Fatalf("nil: %v", got)
	}
	if got := dedupeKeepFirst([]kv{{"x", "1"}}, key); len(got) != 1 {
		t.Fatalf("single: %v", got)
	}
}
