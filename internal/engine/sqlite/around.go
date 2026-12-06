package sqlite

import (
	"context"
	"regexp"
	"strings"

	"github.com/marcosfons/dbmap/internal/engine"
)

// Routine gives the definition of the views and triggers with that name.
func (c *conn) Routine(ctx context.Context, name string) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT sql FROM sqlite_schema WHERE type IN ('view', 'trigger') AND name = ? COLLATE NOCASE AND sql IS NOT NULL ORDER BY name`, name)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var def string
		if err := rows.Scan(&def); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, strings.TrimSpace(def))
	}
	return out, mapErr(rows.Err())
}

// Around reads what acts on a table: its triggers, the foreign keys of other tables that
// cascade from it, and the views and triggers elsewhere that name it. SQLite keeps no
// dependencies and dbmap has no SQLite parser, so uses are read from the stored SQL text:
// "writes" when a statement inserts into, updates or deletes from it, else "reads" (a view) or
// "mentions" (a trigger).
func (c *conn) Around(ctx context.Context, _, name string) (*engine.Around, error) {
	type object struct{ kind, name, table, sql string }
	var objs []object
	rows, err := c.db.QueryContext(ctx, `SELECT type, name, tbl_name, sql FROM sqlite_schema WHERE type IN ('view', 'trigger') AND sql IS NOT NULL ORDER BY type, name`)
	if err != nil {
		return nil, mapErr(err)
	}
	for rows.Next() {
		var o object
		if err := rows.Scan(&o.kind, &o.name, &o.table, &o.sql); err != nil {
			rows.Close()
			return nil, mapErr(err)
		}
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, mapErr(err)
	}
	a := &engine.Around{}
	word := wordOf(name)
	writes := regexp.MustCompile(`(?is)\b(insert(\s+or\s+\w+)?\s+into|replace\s+into|update(\s+or\s+\w+)?|delete\s+from)\s+["` + "`" + `\[]?` + regexp.QuoteMeta(name) + `\b`)
	var self string
	for _, o := range objs {
		switch {
		case o.kind == "trigger" && strings.EqualFold(o.table, name):
			a.Triggers = append(a.Triggers, sqliteTrigger(o.name, o.table, o.sql))
		case o.kind == "view" && strings.EqualFold(o.name, name):
			self = o.sql
		case !word.MatchString(body(o.sql)):
		case o.kind == "view":
			a.Users = append(a.Users, engine.User{Kind: "view", Name: o.name, How: "reads"})
		default:
			u := engine.User{Kind: "trigger", Name: o.name, On: o.table, How: "mentions"}
			if writes.MatchString(o.sql) {
				u.How = "writes"
			}
			a.Users = append(a.Users, u)
		}
	}
	if self != "" { // a view: the tables and views its SQL names
		for _, rel := range c.relations(ctx) {
			if !strings.EqualFold(rel, name) && wordOf(rel).MatchString(body(self)) {
				a.Reads = append(a.Reads, rel)
			}
		}
	}
	kr, err := c.db.QueryContext(ctx, `SELECT m.name, f."from", f.on_delete, f.on_update FROM sqlite_schema m, pragma_foreign_key_list(m.name) f
WHERE m.type = 'table' AND f."table" = ? COLLATE NOCASE ORDER BY m.name, f.id, f.seq`, name)
	if err != nil {
		return nil, mapErr(err)
	}
	defer kr.Close()
	for kr.Next() {
		var table, col, del, upd string
		if err := kr.Scan(&table, &col, &del, &upd); err != nil {
			return nil, mapErr(err)
		}
		del, upd = action(del), action(upd)
		if del == "" && upd == "" {
			continue
		}
		if n := len(a.Cascades); n > 0 && a.Cascades[n-1].Table == table && a.Cascades[n-1].OnDelete == del && a.Cascades[n-1].OnUpdate == upd {
			a.Cascades[n-1].Cols = append(a.Cascades[n-1].Cols, col)
			continue
		}
		a.Cascades = append(a.Cascades, engine.Cascade{Table: table, Cols: []string{col}, OnDelete: del, OnUpdate: upd})
	}
	return a, mapErr(kr.Err())
}

func (c *conn) relations(ctx context.Context) []string {
	rows, err := c.db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	return out
}

func wordOf(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^a-z0-9_$])` + regexp.QuoteMeta(name) + `($|[^a-z0-9_$])`)
}

// body is the SQL after the object's own name, so a view or trigger is not taken to use itself.
func body(sql string) string {
	if i := strings.Index(strings.ToUpper(sql), " AS"); i >= 0 && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sql)), "CREATE VIEW") {
		return sql[i:]
	}
	if i := strings.Index(strings.ToUpper(sql), " ON "); i >= 0 {
		return sql[i:]
	}
	return sql
}

// action is a referential action that changes rows: cascade, set null, set default.
func action(a string) string {
	switch a = strings.ToLower(a); a {
	case "cascade", "set null", "set default":
		return a
	}
	return ""
}

var (
	triggerHead = regexp.MustCompile(`(?is)^\s*create\s+(temp\w*\s+)?trigger\s+(if\s+not\s+exists\s+)?\S+\s+(.*?)\s+on\s+\S+\s*(for\s+each\s+row\s*)?(when\s+(.*?))?\s*begin\b(.*)end\s*;?\s*$`)
	ownUpdate   = regexp.MustCompile(`(?is)^\s*update\s+["` + "`" + `\[]?(\w+)["` + "`" + `\]]?\s+set\s+(.*?)\s+where\s+[^;]*;?\s*$`)
)

// sqliteTrigger reads a trigger's event, condition and body from its stored SQL. A body that is
// one UPDATE of its own table setting columns without a subquery (updated_at on change) gives
// those columns in Sets.
func sqliteTrigger(name, table, def string) engine.Trigger {
	t := engine.Trigger{Name: name, Row: true, Def: strings.TrimSpace(def), Shared: 1}
	m := triggerHead.FindStringSubmatch(def)
	if m == nil {
		return t
	}
	t.Event = strings.ToLower(strings.Join(strings.Fields(m[3]), " "))
	if !strings.HasPrefix(t.Event, "before") && !strings.HasPrefix(t.Event, "after") && !strings.HasPrefix(t.Event, "instead") {
		t.Event = "before " + t.Event // SQLite's default
	}
	t.Filter = strings.TrimSpace(m[6])
	u := ownUpdate.FindStringSubmatch(m[7])
	if u == nil || !strings.EqualFold(u[1], table) || regexp.MustCompile(`(?i)\bselect\b`).MatchString(u[2]) {
		return t
	}
	for _, set := range splitTop(u[2]) {
		col, _, ok := strings.Cut(set, "=")
		if !ok {
			return t
		}
		t.Sets = append(t.Sets, strings.Trim(strings.TrimSpace(col), "\"`[]"))
	}
	return t
}

// splitTop splits on commas outside parentheses.
func splitTop(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}
