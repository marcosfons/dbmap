package postgres

import (
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/marcosfons/dbmap/internal/engine"
)

// parse splits and classifies SQL with PostgreSQL's own parser (libpg_query), and lists the
// relations and column references each statement names, with where they are written.
func parse(sql string) ([]engine.Statement, error) {
	res, err := pg.Parse(sql)
	if err != nil {
		return nil, err
	}
	out := make([]engine.Statement, 0, len(res.Stmts))
	for _, raw := range res.Stmts {
		start, end := int(raw.StmtLocation), len(sql)
		if raw.StmtLen > 0 {
			end = start + int(raw.StmtLen)
		}
		text := sql[start:end]
		lead := len(text) - len(strings.TrimLeft(text, " \t\r\n"))
		st := engine.Statement{SQL: strings.TrimSpace(text)}
		base := start + lead
		classify(raw.Stmt, &st)
		collect(raw.Stmt, sql, base, &st)
		out = append(out, st)
	}
	return out, nil
}

// classify sets Kind and NoWhere from the statement's node type. A SELECT with a data-modifying
// CTE or INTO writes; EXPLAIN ANALYZE of a write writes.
func classify(n *pg.Node, st *engine.Statement) {
	switch {
	case n.GetSelectStmt() != nil:
		st.Kind = engine.Read
		if n.GetSelectStmt().IntoClause != nil {
			st.Kind = engine.Write
		}
	case n.GetInsertStmt() != nil, n.GetMergeStmt() != nil, n.GetCopyStmt() != nil, n.GetCallStmt() != nil,
		n.GetDoStmt() != nil, n.GetLockStmt() != nil, n.GetRefreshMatViewStmt() != nil, n.GetVacuumStmt() != nil,
		n.GetExecuteStmt() != nil, n.GetDeclareCursorStmt() != nil, n.GetNotifyStmt() != nil:
		st.Kind = engine.Write
	case n.GetUpdateStmt() != nil:
		st.Kind = engine.Write
		st.NoWhere = n.GetUpdateStmt().WhereClause == nil && n.GetUpdateStmt().FromClause == nil
	case n.GetDeleteStmt() != nil:
		st.Kind = engine.Write
		st.NoWhere = n.GetDeleteStmt().WhereClause == nil && n.GetDeleteStmt().UsingClause == nil
	case n.GetExplainStmt() != nil:
		st.Kind = engine.Utility
		e := n.GetExplainStmt()
		if analyzes(e) {
			var inner engine.Statement
			classify(e.Query, &inner)
			if inner.Kind == engine.Write {
				st.Kind = engine.Write
			}
		}
	case n.GetVariableShowStmt() != nil:
		st.Kind = engine.Utility
	case n.GetTransactionStmt() != nil, n.GetVariableSetStmt() != nil, n.GetDiscardStmt() != nil,
		n.GetListenStmt() != nil, n.GetUnlistenStmt() != nil:
		st.Kind = engine.Tx
	default:
		st.Kind = engine.DDL
	}
	if st.Kind == engine.Read && writesInCTE(n) {
		st.Kind = engine.Write
	}
}

func analyzes(e *pg.ExplainStmt) bool {
	for _, o := range e.Options {
		if d := o.GetDefElem(); d != nil && d.Defname == "analyze" {
			if d.Arg == nil {
				return true
			}
			if b := d.Arg.GetBoolean(); b != nil {
				return b.Boolval
			}
			if s := d.Arg.GetString_(); s != nil {
				return s.Sval != "false" && s.Sval != "off"
			}
			return true
		}
	}
	return false
}

func writesInCTE(n *pg.Node) bool {
	found := false
	walk(n.ProtoReflect(), func(m protoreflect.Message) {
		if c, ok := m.Interface().(*pg.CommonTableExpr); ok && c.Ctequery != nil {
			q := c.Ctequery
			if q.GetInsertStmt() != nil || q.GetUpdateStmt() != nil || q.GetDeleteStmt() != nil || q.GetMergeStmt() != nil {
				found = true
			}
		}
	})
	return found
}

// collect lists relations (CTE names excluded) and column references with their spans.
func collect(n *pg.Node, sql string, base int, st *engine.Statement) {
	ctes := map[string]bool{}
	var rels []*pg.RangeVar
	var cols []*pg.ColumnRef
	walk(n.ProtoReflect(), func(m protoreflect.Message) {
		switch x := m.Interface().(type) {
		case *pg.CommonTableExpr:
			ctes[x.Ctename] = true
		case *pg.RangeVar:
			rels = append(rels, x)
		case *pg.ColumnRef:
			cols = append(cols, x)
		}
	})
	for _, r := range rels {
		if r.Schemaname == "" && ctes[r.Relname] {
			continue
		}
		name := engine.Name{Qual: r.Schemaname, Name: r.Relname, Start: -1}
		if r.Alias != nil {
			name.Alias = r.Alias.Aliasname
		}
		if r.Location >= 0 {
			name.Start = int(r.Location) - base
			name.Len = identSpan(sql, int(r.Location))
		}
		st.Tables = append(st.Tables, name)
	}
	for _, c := range cols {
		var parts []string
		for _, f := range c.Fields {
			if s := f.GetString_(); s != nil {
				parts = append(parts, s.Sval)
			}
		}
		if len(parts) == 0 || len(parts) < len(c.Fields) { // a.* or *
			continue
		}
		name := engine.Name{Name: parts[len(parts)-1], Qual: strings.Join(parts[:len(parts)-1], "."), Start: -1}
		if c.Location >= 0 {
			name.Start = int(c.Location) - base
			name.Len = identSpan(sql, int(c.Location))
		}
		st.Columns = append(st.Columns, name)
	}
}

// identSpan is the length of the dotted identifier the parser located at pos ("i"."id", sales.x).
// The parser gives where a name starts, not where it ends; names are lexically simple.
func identSpan(sql string, pos int) int {
	i := pos
	for i < len(sql) {
		if sql[i] == '"' {
			j := i + 1
			for j < len(sql) {
				if sql[j] == '"' {
					if j+1 < len(sql) && sql[j+1] == '"' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			i = j + 1
		} else {
			j := i
			for j < len(sql) && (isIdent(sql[j]) || sql[j] >= 0x80) {
				j++
			}
			if j == i {
				break
			}
			i = j
		}
		if i < len(sql) && sql[i] == '.' && i+1 < len(sql) && (sql[i+1] == '"' || isIdent(sql[i+1])) {
			i++
			continue
		}
		break
	}
	return i - pos
}

func isIdent(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// walk visits m and every message under it.
func walk(m protoreflect.Message, visit func(protoreflect.Message)) {
	if !m.IsValid() {
		return
	}
	visit(m)
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
		case fd.IsList() && fd.Message() != nil:
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				walk(l.Get(i).Message(), visit)
			}
		case fd.Message() != nil:
			walk(v.Message(), visit)
		}
		return true
	})
}
