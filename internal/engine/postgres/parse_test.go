package postgres

import (
	"testing"

	"github.com/marcosfons/dbmap/internal/engine"
)

func TestClassify(t *testing.T) {
	cases := map[string]engine.StmtKind{
		"SELECT 1":                             engine.Read,
		"WITH x AS (SELECT 1) SELECT * FROM x": engine.Read,
		"WITH d AS (DELETE FROM a RETURNING *) SELECT * FROM d": engine.Write,
		"SELECT * INTO b FROM a":                                engine.Write,
		"EXPLAIN SELECT 1":                                      engine.Utility,
		"EXPLAIN (ANALYZE) DELETE FROM a":                       engine.Write,
		"EXPLAIN ANALYZE SELECT 1":                              engine.Utility,
		"SHOW work_mem":                                         engine.Utility,
		"UPDATE a SET x = 1 WHERE id = 2":                       engine.Write,
		"CREATE INDEX ON a (x)":                                 engine.DDL,
		"GRANT SELECT ON a TO b":                                engine.DDL,
		"SET search_path = x":                                   engine.Tx,
		"TABLE a":                                               engine.Read,
		"VALUES (1), (2)":                                       engine.Read,
	}
	for sql, want := range cases {
		sts, err := parse(sql)
		if err != nil || len(sts) != 1 {
			t.Fatalf("%s: %v", sql, err)
		}
		if sts[0].Kind != want {
			t.Errorf("%s: kind %d, want %d", sql, sts[0].Kind, want)
		}
	}
	sts, _ := parse("DELETE FROM a; UPDATE b SET x = 1 FROM c WHERE b.id = c.id; DELETE FROM a WHERE x")
	if !sts[0].NoWhere || sts[1].NoWhere || sts[2].NoWhere {
		t.Errorf("NoWhere: %v %v %v", sts[0].NoWhere, sts[1].NoWhere, sts[2].NoWhere)
	}
}

func TestSplitKeepsStringsAndDollarQuotes(t *testing.T) {
	sts, err := parse("SELECT 'a;b'; SELECT $$x;y$$;\n-- c;\nSELECT 3")
	if err != nil || len(sts) != 3 || sts[1].SQL != "SELECT $$x;y$$" || sts[2].SQL != "-- c;\nSELECT 3" {
		t.Fatalf("got %+v %v", sts, err)
	}
}

func TestNamesAndSpans(t *testing.T) {
	sql := `WITH r AS (SELECT 1) SELECT l.memo, "L"."Kind", i.status FROM sales.invoice_line l JOIN "sales"."invoice" i ON i.id = l.invoice_id, r`
	sts, err := parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	st := sts[0]
	if len(st.Tables) != 2 {
		t.Fatalf("CTE must not count as a table: %+v", st.Tables)
	}
	for _, n := range st.Tables {
		written := st.SQL[n.Start : n.Start+n.Len]
		if (n.Alias == "l" && written != "sales.invoice_line") || (n.Alias == "i" && written != `"sales"."invoice"`) {
			t.Errorf("span of %s is %q", n.Name, written)
		}
	}
	found := map[string]string{}
	for _, c := range st.Columns {
		found[c.Qual+"."+c.Name] = st.SQL[c.Start : c.Start+c.Len]
	}
	if found["l.memo"] != "l.memo" || found["L.Kind"] != `"L"."Kind"` || found["l.invoice_id"] != "l.invoice_id" {
		t.Errorf("columns: %v", found)
	}
}

func TestSpansAreRelativeToEachStatement(t *testing.T) {
	sts, _ := parse("SELECT 1;\n  SELECT x FROM t")
	c := sts[1].Columns[0]
	if got := sts[1].SQL[c.Start : c.Start+c.Len]; got != "x" {
		t.Fatalf("got %q", got)
	}
}
