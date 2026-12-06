package engine

import "testing"

func TestSplit(t *testing.T) {
	got := Split("select 'a;b', E'\\';'; select $t$;$t$; -- x;\n/* ; */ select \"a;\"")
	if len(got) != 3 {
		t.Fatalf("got %d: %q", len(got), got)
	}
	if _, rest := SplitRest("select 1;\nselect 2 -- no end"); rest == "" {
		t.Fatal("an unfinished statement must stay in rest")
	}
}

func TestLooksLikeSQL(t *testing.T) {
	for w, want := range map[string]bool{"SELECT 1": true, "select": true, "-- note\nwith x as (select 1) select 1": true,
		"sales.invoice": false, "update": false, "UPDATE t SET x = 1": true, "find": false} {
		if LooksLikeSQL(w) != want {
			t.Errorf("%q: want %v", w, want)
		}
	}
}

func TestFallbackNoWhere(t *testing.T) {
	for sql, want := range map[string]bool{
		"UPDATE t SET note = 'where'":     true,
		"DELETE FROM t -- where x":        true,
		"UPDATE t SET x = 1 WHERE id = 2": false,
		`DELETE FROM "where"`:             true,
	} {
		sts, _ := Parse("none", sql)
		if sts[0].NoWhere != want {
			t.Errorf("%q: NoWhere %v", sql, sts[0].NoWhere)
		}
	}
}
