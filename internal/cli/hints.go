package cli

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
)

// The names a failed statement got wrong, as the server reports them (Postgres, SQLite).
var (
	// Postgres, SQLite and SQL Server word these differently; each alternative has its groups.
	missingTable  = regexp.MustCompile(`relation "([^"]+)" does not exist|no such table: (\S+)|Invalid object name '([^']+)'`)
	missingColumn = regexp.MustCompile(`column "?(?:([\w$]+)\.)?([\w$]+)"? does not exist|no such column: (?:([\w$]+)\.)?([\w$]+)|Invalid column name '([^']+)'`)
	ambiguous     = regexp.MustCompile(`column reference "([^"]+)" is ambiguous|ambiguous column name: (\S+)|Ambiguous column name '([^']+)'`)
	missingFrom   = regexp.MustCompile(`missing FROM-clause entry for table "([^"]+)"`)
)

// heal reruns a failed read when exactly one fix exists for the name it got wrong: a table
// that only one schema has, or the one column of the right table a small edit away. The rerun
// is the proof; the notes say what changed. Otherwise it returns the error with its hints.
func (s *session) heal(ctx context.Context, it item, t *config.Target, c engine.Conn, sql string, failure error) (*engine.Result, []string, error) {
	var notes []string
	cur, err := sql, failure
	for round := 0; round < 3; round++ {
		var e *engine.Error
		if !errors.As(err, &e) || e.Kind != engine.KindQuery {
			break
		}
		if it.o.noFix {
			break
		}
		cat, cerr := s.catalog(ctx, t, false)
		if cerr != nil {
			break
		}
		fixed, note := s.fix(ctx, t, cat, cur, e)
		if fixed == "" {
			break
		}
		res, rerr := c.Read(ctx, s.query(it, t, fixed))
		notes = append(notes, note)
		if rerr == nil {
			return res, notes, nil
		}
		cur, err = fixed, rerr
	}
	var e *engine.Error
	if !errors.As(failure, &e) {
		return nil, nil, failure
	}
	cat, _ := s.catalog(ctx, t, false)
	return nil, nil, errors.New(errorText(e, sql) + joinLines(hintsFor(t, s.query(it, t, sql).Role, cat, sql, e)))
}

// fix returns sql with the one certain correction, or "" when there is none or several.
func (s *session) fix(ctx context.Context, t *config.Target, cat *catalog.Catalog, sql string, e *engine.Error) (string, string) {
	sts, err := engine.Parse(t.Engine, sql)
	if err != nil || len(sts) != 1 {
		return "", ""
	}
	st := sts[0]
	if m := missingTable.FindStringSubmatch(e.Msg); m != nil && !missingFrom.MatchString(e.Msg) {
		wrong := firstNonEmpty(m[1], m[2], m[3])
		ref := findTable(st, wrong)
		if ref == nil || ref.Start < 0 {
			return "", ""
		}
		cands := cat.Lookup(ref.Name)
		if len(cands) == 0 { // maybe created since the cache was written
			if fresh, err := s.catalog(ctx, t, true); err == nil {
				cat, cands = fresh, fresh.Lookup(ref.Name)
			}
		}
		why := "the only table named " + ref.Name
		if len(cands) == 0 { // misspelled: the one table a small edit away
			cands, why = cat.NearTables(ref.Qual, ref.Name), "the only table like it"
		}
		if len(cands) != 1 || strings.EqualFold(cands[0].FullName(), wrong) {
			return "", ""
		}
		right := cands[0].FullName()
		return splice(st.SQL, []engine.Name{*ref}, func(string) string { return right }),
			fmt.Sprintf("%s → %s (%s)", wrong, right, why)
	}
	if m := missingColumn.FindStringSubmatch(e.Msg); m != nil {
		qual, name := firstNonEmpty(m[1], m[3]), firstNonEmpty(m[2], m[4], m[5])
		refs := columnRefs(st, qual, name, e.Position)
		if len(refs) == 0 {
			return "", ""
		}
		var hits []string
		var owner string
		for _, tb := range scope(st, cat, qual) {
			for _, n := range catalog.Near(tb, name) {
				hits = append(hits, n)
				owner = tb.FullName()
			}
		}
		if len(dedupe(hits)) != 1 {
			return "", ""
		}
		right := hits[0]
		return splice(st.SQL, refs, func(written string) string {
				if i := strings.LastIndex(written, "."); i >= 0 {
					return written[:i+1] + right
				}
				return right
			}),
			fmt.Sprintf("%s → %s (the only column of %s like it)", name, right, owner)
	}
	return "", ""
}

// splice replaces each name's span, last first so earlier offsets stay valid.
func splice(sql string, names []engine.Name, with func(written string) string) string {
	sort.Slice(names, func(i, j int) bool { return names[i].Start > names[j].Start })
	for _, n := range names {
		if n.Start < 0 || n.Start+n.Len > len(sql) {
			continue
		}
		sql = sql[:n.Start] + with(sql[n.Start:n.Start+n.Len]) + sql[n.Start+n.Len:]
	}
	return sql
}

func findTable(st engine.Statement, wrong string) *engine.Name {
	for i, r := range st.Tables {
		full := r.Name
		if r.Qual != "" {
			full = r.Qual + "." + r.Name
		}
		if strings.EqualFold(full, wrong) || strings.EqualFold(r.Name, wrong) {
			return &st.Tables[i]
		}
	}
	return nil
}

// columnRefs finds the references to the missing column: the one at the error position when the
// server gave it, and every other with the same qualifier and name.
func columnRefs(st engine.Statement, qual, name string, pos int) []engine.Name {
	byte0 := -1
	if pos > 0 {
		r := []rune(st.SQL)
		if pos <= len(r) {
			byte0 = len(string(r[:pos-1]))
		}
	}
	var out []engine.Name
	for _, c := range st.Columns {
		if !strings.EqualFold(c.Name, name) {
			continue
		}
		if byte0 >= 0 && byte0 >= c.Start && byte0 < c.Start+c.Len {
			qual = c.Qual
		}
		if qual == "" || strings.EqualFold(c.Qual, qual) {
			out = append(out, c)
		}
	}
	if qual == "" {
		for _, c := range out {
			if c.Qual != "" {
				return nil // the same name under several qualifiers: not one certain fix
			}
		}
	}
	return out
}

// scope is the tables a column with that qualifier may belong to: the aliased table, or every
// table the statement names when unqualified.
func scope(st engine.Statement, cat *catalog.Catalog, qual string) []*catalog.Table {
	var out []*catalog.Table
	for _, r := range st.Tables {
		if qual != "" && !strings.EqualFold(r.Alias, qual) && !strings.EqualFold(r.Name, qual) {
			continue
		}
		name := r.Name
		if r.Qual != "" {
			name = r.Qual + "." + r.Name
		}
		if found := cat.Lookup(name); len(found) == 1 {
			out = append(out, found[0])
		}
	}
	return out
}

// hintsFor is what fixes a failed statement, from the catalog: names close to the wrong one,
// the columns of every table the statement names and the keys that join them.
func hintsFor(t *config.Target, role string, cat *catalog.Catalog, sql string, e *engine.Error) []string {
	var out []string
	var st engine.Statement
	if sts, err := engine.Parse(t.Engine, sql); err == nil && len(sts) == 1 {
		st = sts[0]
	}
	if cat == nil {
		cat = &catalog.Catalog{}
	} else if age := cat.Age(); age != "just now" && !strings.HasSuffix(age, "m ago") {
		defer func() { out = append(out, "(names from the catalog cached "+age+"; dbmap refresh rereads it)") }()
	}
	named := scope(st, cat, "")
	if len(st.Tables) == 0 {
		// No parser for this engine: show the tables whose names the statement mentions. This
		// only adds context to a message; nothing is rewritten from it.
		named = mentioned(cat, sql)
	}
	if m := missingTable.FindStringSubmatch(e.Msg); m != nil && !missingFrom.MatchString(e.Msg) {
		wrong := firstNonEmpty(m[1], m[2], m[3])
		var like []string
		for _, tb := range cat.Like(wrong, 10) {
			like = append(like, tb.FullName())
		}
		if len(like) > 0 {
			out = append(out, "tables named like it: "+strings.Join(like, ", "))
		} else {
			out = append(out, fmt.Sprintf("no table named like %q (dbmap find %s)", wrong, lastPart(wrong)))
		}
	}
	if m := missingColumn.FindStringSubmatch(e.Msg); m != nil {
		qual, name := firstNonEmpty(m[1], m[3]), firstNonEmpty(m[2], m[4], m[5])
		var near []string
		inScope := scope(st, cat, qual)
		if len(st.Tables) == 0 {
			inScope = named
		}
		for _, tb := range inScope {
			for _, n := range catalog.Near(tb, name) {
				near = append(near, tb.Name+"."+n)
			}
		}
		if len(near) > 0 {
			out = append(out, "did you mean: "+strings.Join(dedupe(near), ", "))
		}
		var elsewhere []string
		for _, tb := range cat.Tables {
			if tb.Column(name) != nil {
				elsewhere = append(elsewhere, tb.FullName()+joinVia(named, tb))
			}
		}
		if len(elsewhere) > 0 {
			out = append(out, name+" is a column of: "+strings.Join(first(elsewhere, 8), ", "))
		}
	}
	if m := ambiguous.FindStringSubmatch(e.Msg); m != nil {
		col := firstNonEmpty(m[1], m[2], m[3])
		var opts []string
		for _, r := range st.Tables {
			for _, tb := range cat.Lookup(qualified(r)) {
				if tb.Column(col) != nil {
					opts = append(opts, firstNonEmpty(r.Alias, r.Name)+"."+col)
				}
			}
		}
		if len(opts) > 0 {
			out = append(out, "qualify it: "+strings.Join(opts, " or "))
		}
	}
	if missingFrom.MatchString(e.Msg) {
		var names []string
		for _, r := range st.Tables {
			if r.Alias != "" {
				names = append(names, r.Alias+" ("+qualified(r)+")")
			} else {
				names = append(names, qualified(r))
			}
		}
		out = append(out, "names in this FROM: "+strings.Join(names, ", "))
	}
	switch {
	case e.Code == "57014":
		out = append(out, `it ran past the timeout: dbmap plan -s "<it>" shows its shape without running it; --timeout 5m if it must run`)
	case e.Code == "55P03":
		out = append(out, "it waited on a lock someone holds: SELECT pid, state, query FROM pg_stat_activity WHERE wait_event_type = 'Lock' shows who waits")
	case strings.Contains(e.Msg, "operator does not exist") && strings.Contains(e.Msg, "[]"):
		out = append(out, "comparing a value with an array: use = ANY(array)")
	case strings.Contains(e.Msg, "operator does not exist"):
		out = append(out, "cast one side so both have the same type")
	case e.Code == "42883":
		out = append(out, "dbmap fn NAME shows the function's real signatures")
	case e.Kind == engine.KindDenied:
		who := "the env's login"
		if t.User != "" {
			who = "user " + t.User
		}
		if role != "" { // --role or a preset's: the privilege checked was the role's
			who += " under role " + role
		}
		out = append(out, "ran as "+who+"; it lacks this privilege")
	}
	// Every table the statement names, with its columns: enough to rewrite it without a lookup.
	if e.Kind == engine.KindQuery && e.Code != "57014" {
		for _, tb := range first(named, 5) {
			out = append(out, render.Cut("columns of "+tb.FullName()+": "+columnsShort(tb), 1200))
		}
		var joins []string
		for _, a := range named {
			for _, fk := range a.FKs {
				for _, b := range named {
					if strings.EqualFold(fk.Ref, b.FullName()) && a != b {
						joins = append(joins, fmt.Sprintf("%s (%s) → %s (%s)", a.FullName(), strings.Join(fk.Cols, ", "), b.FullName(), strings.Join(fk.RefCols, ", ")))
					}
				}
			}
		}
		if len(joins) > 0 {
			out = append(out, "joins by: "+strings.Join(first(dedupe(joins), 6), "; "))
		}
	}
	return out
}

// joinVia says how a table holding a column joins one of the statement's tables, when a key does.
func joinVia(named []*catalog.Table, tb *catalog.Table) string {
	for _, n := range named {
		for _, fk := range tb.FKs {
			if strings.EqualFold(fk.Ref, n.FullName()) {
				return " (joins by " + strings.Join(fk.Cols, ", ") + ")"
			}
		}
		for _, fk := range n.FKs {
			if strings.EqualFold(fk.Ref, tb.FullName()) {
				return " (" + n.Name + "." + strings.Join(fk.Cols, ", ") + " points at it)"
			}
		}
	}
	return ""
}

// columnsShort is "name type, name type → ref, ..." on one line.
func columnsShort(t *catalog.Table) string {
	parts := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		parts[i] = c.Name + " " + c.Type
		if fk := t.FKOf(c.Name); fk != nil {
			parts[i] += " → " + fk.Ref
		}
	}
	return strings.Join(parts, ", ")
}

func qualified(r engine.Name) string {
	if r.Qual != "" {
		return r.Qual + "." + r.Name
	}
	return r.Name
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

func lastPart(s string) string { return s[strings.LastIndex(s, ".")+1:] }

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func first[T any](xs []T, n int) []T {
	if len(xs) > n {
		return xs[:n]
	}
	return xs
}

// mentioned lists catalog tables whose name appears as a word in sql.
func mentioned(cat *catalog.Catalog, sql string) []*catalog.Table {
	words := map[string]bool{}
	for _, w := range regexp.MustCompile(`[\w$]+`).FindAllString(strings.ToLower(sql), -1) {
		words[w] = true
	}
	var out []*catalog.Table
	for _, tb := range cat.Tables {
		if words[strings.ToLower(tb.Name)] {
			out = append(out, tb)
		}
	}
	return out
}
