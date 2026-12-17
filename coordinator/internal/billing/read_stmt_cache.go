package billing

import (
	"context"
	"database/sql"
	"sync"
)

// readStmtCacheMax bounds the statements one Store prepares and remembers.
// Only fixed SQL text goes through the cache (the provider earnings read and
// rollup recompute statements, a few dozen variants), so the bound is a
// guard, not an eviction policy: past it, queries run unprepared as before.
const readStmtCacheMax = 64

type readStmtKey struct {
	db    *sql.DB
	query string
}

// readStmtCache keeps prepared statements for hot read queries. The payable
// view expands to a statement with several correlated subqueries, and
// compiling it again on every earnings read cost more than running it over a
// few live hours. database/sql prepares a cached *sql.Stmt at most once per
// pool connection and reuses it there, including inside a transaction via
// Tx.StmtContext (which prepares on the transaction's own connection), so
// each read connection compiles each statement once.
//
// Results do not change: a prepared statement runs the same SQL, binds the
// same arguments, reads the snapshot of the transaction it runs in, and
// evaluates 'now' per execution. SQLite recompiles it by itself after a
// schema change (sqlite3_prepare_v2), for example when migrate recreates the
// payable view.
//
// Nothing is prepared while a transaction is open. DB.PrepareContext takes a
// pool connection of its own, and without a separate read pool reads run on
// the store's single-connection pool, which the transaction already holds, so
// preparing there would wait forever.
// A query that misses inside a transaction runs unprepared, as before, and
// is recorded; the next cached read prepares the recorded queries before it
// begins its transaction.
//
// Call Store.SetReadDB before the first read: entries for a replaced pool
// keep their slots until the Store is dropped.
type readStmtCache struct {
	mu     sync.Mutex
	m      map[readStmtKey]*sql.Stmt
	wanted map[readStmtKey]struct{}
}

// lookup returns the prepared statement for query on db. On a miss it records
// the query for prepareWanted and returns ok=false.
func (c *readStmtCache) lookup(db *sql.DB, query string) (*sql.Stmt, bool) {
	key := readStmtKey{db: db, query: query}
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.m[key]; ok {
		return st, true
	}
	if _, ok := c.wanted[key]; !ok && len(c.m)+len(c.wanted) < readStmtCacheMax {
		if c.wanted == nil {
			c.wanted = map[readStmtKey]struct{}{}
		}
		c.wanted[key] = struct{}{}
	}
	return nil, false
}

// prepareWanted prepares the recorded queries for db. The caller must not
// hold a connection of db. A query that fails to prepare is dropped; its next
// miss records it again, and it keeps running unprepared meanwhile.
func (c *readStmtCache) prepareWanted(ctx context.Context, db *sql.DB) {
	c.mu.Lock()
	var todo []readStmtKey
	for key := range c.wanted {
		if key.db == db {
			todo = append(todo, key)
		}
	}
	c.mu.Unlock()
	for _, key := range todo {
		st, err := db.PrepareContext(ctx, key.query)
		c.mu.Lock()
		delete(c.wanted, key)
		if err == nil {
			if _, dup := c.m[key]; dup || len(c.m) >= readStmtCacheMax {
				_ = st.Close()
			} else {
				if c.m == nil {
					c.m = map[readStmtKey]*sql.Stmt{}
				}
				c.m[key] = st
			}
		}
		c.mu.Unlock()
	}
}

// cachedReadTx is a read transaction whose queries use the Store's prepared
// statement cache. It satisfies sqlQueryer.
//
// A cached statement is one compiled statement per connection: close the rows
// of a query before running the same query text again in the same
// transaction, or the second run resets the first's cursor. Every current
// caller reads its rows to the end and closes them before the next query.
type cachedReadTx struct {
	tx    *sql.Tx
	db    *sql.DB
	cache *readStmtCache
}

// beginCachedRead starts a read transaction on the read pool whose queries
// reuse prepared statements. It first prepares, outside any transaction, the
// queries earlier reads missed.
func (s *Store) beginCachedRead(ctx context.Context) (*cachedReadTx, error) {
	db := s.reader()
	s.readStmts.prepareWanted(ctx, db)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &cachedReadTx{tx: tx, db: db, cache: &s.readStmts}, nil
}

func (t *cachedReadTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if st, ok := t.cache.lookup(t.db, query); ok {
		return t.tx.StmtContext(ctx, st).QueryContext(ctx, args...)
	}
	return t.tx.QueryContext(ctx, query, args...)
}

func (t *cachedReadTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if st, ok := t.cache.lookup(t.db, query); ok {
		return t.tx.StmtContext(ctx, st).QueryRowContext(ctx, args...)
	}
	return t.tx.QueryRowContext(ctx, query, args...)
}

func (t *cachedReadTx) Rollback() error { return t.tx.Rollback() }
