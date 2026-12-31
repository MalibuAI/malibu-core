package planwrites

// Inputs for TestPlanPackageWritesFixture (query_plan_inventory_test.go).

const tbl = "t"

var x string

var mixed = []string{
	"SELECT 1 WHERE 1 = " + x,
	"DELETE FROM t WHERE a = ?",
	`UPDATE t SET b = 1 WHERE a = ?`,
}

var folded = "UPDATE " + tbl + " SET b = 2 WHERE a = ?"

func extended(cond bool) {
	var q = "DELETE FROM t WHERE a = ?"
	if cond {
		q += " OR b = 1"
	}
	_ = q
}

type holder struct{ query string }

func field(h *holder) {
	h.query = "UPDATE t SET b = 3 WHERE a = ?"
	h.query += " OR b = 1"
}
