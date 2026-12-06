package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/marcosfons/dbmap/internal/engine"
)

// aroundSQL reads what acts on one relation (%[1]s, a regclass literal; %[2]s its bare name as a
// literal) as one JSON value. Functions are candidates when their source holds the name or the
// server recorded a dependency (SQL-standard bodies); Go then reads each with the parser.
const aroundSQL = `WITH rel AS (SELECT %[1]s::oid AS oid)
SELECT json_build_object(
 'triggers', (SELECT coalesce(json_agg(json_build_object('name', t.tgname, 'type', t.tgtype,
     'cols', (SELECT coalesce(json_agg(a.attname ORDER BY a.attnum), '[]') FROM pg_attribute a WHERE a.attrelid = t.tgrelid AND a.attnum = ANY (t.tgattr::int2[])),
     'def', pg_get_triggerdef(t.oid, true), 'calls', (SELECT nspname FROM pg_namespace WHERE oid = p.pronamespace) || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')', 'disabled', t.tgenabled = 'D',
     'shared', (SELECT count(DISTINCT t2.tgrelid) FROM pg_trigger t2 WHERE t2.tgfoid = t.tgfoid AND NOT t2.tgisinternal),
     'lang', l.lanname, 'source', pg_get_functiondef(t.tgfoid)) ORDER BY t.tgname), '[]')
   FROM pg_trigger t JOIN pg_proc p ON p.oid = t.tgfoid JOIN pg_language l ON l.oid = p.prolang
   WHERE t.tgrelid = (SELECT oid FROM rel) AND NOT t.tgisinternal),
 'rules', (SELECT coalesce(json_agg(pg_get_ruledef(r.oid, true) ORDER BY r.rulename), '[]') FROM pg_rewrite r
   WHERE r.ev_class = (SELECT oid FROM rel) AND r.rulename <> '_RETURN'),
 'rls', (SELECT CASE WHEN c.relrowsecurity AND c.relforcerowsecurity THEN 'enabled, forced: the owner too' WHEN c.relrowsecurity THEN 'enabled, not forced: the owner bypasses it' ELSE '' END
   FROM pg_class c WHERE c.oid = (SELECT oid FROM rel)),
 'policies', (SELECT coalesce(json_agg(json_build_object('name', p.polname,
     'command', CASE p.polcmd WHEN 'r' THEN 'select' WHEN 'a' THEN 'insert' WHEN 'w' THEN 'update' WHEN 'd' THEN 'delete' ELSE 'all' END,
     'roles', CASE WHEN p.polroles = '{0}' THEN 'public' ELSE (SELECT string_agg(r.rolname, ', ' ORDER BY r.rolname) FROM pg_roles r WHERE r.oid = ANY (p.polroles)) END,
     'using', coalesce(pg_get_expr(p.polqual, p.polrelid), ''), 'check', coalesce(pg_get_expr(p.polwithcheck, p.polrelid), ''),
     'restrictive', NOT p.polpermissive) ORDER BY p.polname), '[]')
   FROM pg_policy p WHERE p.polrelid = (SELECT oid FROM rel)),
 'owner', (SELECT pg_get_userbyid(c.relowner) FROM pg_class c WHERE c.oid = (SELECT oid FROM rel)),
 'grants', (SELECT coalesce(json_agg(g ORDER BY g), '[]') FROM (
   SELECT coalesce(r.rolname, 'public') || ': ' || string_agg(DISTINCT a.privilege_type, ', ') AS g
   FROM pg_class c CROSS JOIN LATERAL aclexplode(c.relacl) a LEFT JOIN pg_roles r ON r.oid = a.grantee
   WHERE c.oid = (SELECT oid FROM rel) AND a.grantee <> c.relowner GROUP BY r.rolname) x),
 'cascades', (SELECT coalesce(json_agg(json_build_object('table', n.nspname || '.' || c.relname,
     'cols', (SELECT json_agg(a.attname ORDER BY x.i) FROM unnest(k.conkey) WITH ORDINALITY x(n, i) JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = x.n),
     'on_delete', CASE k.confdeltype WHEN 'c' THEN 'cascade' WHEN 'n' THEN 'set null' WHEN 'd' THEN 'set default' ELSE '' END,
     'on_update', CASE k.confupdtype WHEN 'c' THEN 'cascade' WHEN 'n' THEN 'set null' WHEN 'd' THEN 'set default' ELSE '' END)
     ORDER BY n.nspname, c.relname), '[]')
   FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE k.contype = 'f' AND k.confrelid = (SELECT oid FROM rel) AND k.conparentid = 0
     AND (k.confdeltype IN ('c', 'n', 'd') OR k.confupdtype IN ('c', 'n', 'd'))),
 'reads', (SELECT coalesce(json_agg(DISTINCT rn.nspname || '.' || rc.relname), '[]')
   FROM pg_rewrite r JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
   JOIN pg_class rc ON rc.oid = d.refobjid JOIN pg_namespace rn ON rn.oid = rc.relnamespace
   WHERE r.ev_class = (SELECT oid FROM rel) AND rc.oid <> r.ev_class AND rn.nspname NOT IN ('pg_catalog', 'information_schema')),
 'views', (SELECT coalesce(json_agg(DISTINCT jsonb_build_object('name', vn.nspname || '.' || v.relname, 'kind', CASE v.relkind WHEN 'm' THEN 'matview' ELSE 'view' END)), '[]')
   FROM pg_depend d JOIN pg_rewrite r ON r.oid = d.objid JOIN pg_class v ON v.oid = r.ev_class JOIN pg_namespace vn ON vn.oid = v.relnamespace
   WHERE d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = (SELECT oid FROM rel) AND v.oid <> d.refobjid),
 'functions', (SELECT coalesce(json_agg(f ORDER BY f.name), '[]') FROM (
   SELECT n.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')' AS name, CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END AS kind, l.lanname AS lang,
     p.prosrc AS src, CASE WHEN l.lanname IN ('plpgsql', 'sql') THEN pg_get_functiondef(p.oid) ELSE '' END AS def,
     (SELECT coalesce(json_agg(DISTINCT tn.nspname || '.' || tc.relname), '[]') FROM pg_trigger tg JOIN pg_class tc ON tc.oid = tg.tgrelid
       JOIN pg_namespace tn ON tn.oid = tc.relnamespace WHERE tg.tgfoid = p.oid AND NOT tg.tgisinternal) AS "on"
   FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace JOIN pg_language l ON l.oid = p.prolang
   WHERE p.prokind IN ('f', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
     AND n.nspname !~ '^(pg_toast|pg_temp|_timescaledb|timescaledb_)'
     AND (strpos(lower(p.prosrc), lower(%[2]s)) > 0
       OR EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.refobjid = (SELECT oid FROM rel)))
     AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = 'pg_proc'::regclass AND e.objid = p.oid AND e.deptype = 'e')
   LIMIT 300) f),
 'cron', to_regclass('cron.job') IS NOT NULL,
 'tsdb', to_regclass('timescaledb_information.jobs') IS NOT NULL,
 'super', (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)
)::text`

type pgAround struct {
	Triggers []struct {
		Name, Def, Calls, Lang, Source string
		Type                           int
		Cols                           []string
		Disabled                       bool
		Shared                         int
	}
	Rules    []string
	RLS      string
	Policies []engine.Policy
	Owner    string
	Grants   []string
	Cascades []struct {
		Table string
		Cols  []string
		Del   string `json:"on_delete"`
		Upd   string `json:"on_update"`
	}
	Reads []string
	Views []struct{ Name, Kind string }
	Funcs []struct {
		Name, Kind, Lang, Src, Def string
		On                         []string
	} `json:"functions"`
	Cron, Tsdb, Super bool
}

// Around reads what acts on schema.name: its triggers (with the source of the function each
// runs), rules, row-level security, grants, keys that cascade into it, the views over it, the
// routines whose statements read or write it (found by PostgreSQL's parser, PL/pgSQL included),
// and the pg_cron and TimescaleDB jobs that run them.
func (c *conn) Around(ctx context.Context, schema, name string) (*engine.Around, error) {
	rel := quoteLit(quoteIdent(schema)+"."+quoteIdent(name)) + "::regclass"
	js, err := c.value(ctx, fmt.Sprintf(aroundSQL, rel, quoteLit(name)))
	if err != nil {
		return nil, err
	}
	var r pgAround
	if err := json.Unmarshal([]byte(js), &r); err != nil {
		return nil, fmt.Errorf("reading what acts on %s.%s: %w", schema, name, err)
	}
	a := &engine.Around{Rules: r.Rules, RLS: r.RLS, Policies: r.Policies, Owner: r.Owner, Grants: r.Grants, Reads: r.Reads}
	own := map[string]bool{}
	for _, t := range r.Triggers {
		own[t.Calls] = true
		tr := engine.Trigger{Name: t.Name, Event: triggerEvent(t.Type, t.Cols), Row: t.Type&1 != 0, Calls: t.Calls,
			Disabled: t.Disabled, Shared: t.Shared, Def: t.Def, Source: t.Source, Filter: triggerFilter(t.Def)}
		if t.Lang == "plpgsql" {
			tr.Sets = stamps(t.Source)
		}
		a.Triggers = append(a.Triggers, tr)
	}
	for _, k := range r.Cascades {
		a.Cascades = append(a.Cascades, engine.Cascade{Table: k.Table, Cols: k.Cols, OnDelete: k.Del, OnUpdate: k.Upd})
	}
	for _, v := range r.Views {
		a.Users = append(a.Users, engine.User{Kind: v.Kind, Name: v.Name, How: "reads"})
	}
	for _, f := range r.Funcs {
		if own[f.Name] && len(f.On) == 1 {
			continue // shown as a trigger of this relation
		}
		how := uses(f.Lang, f.Src, f.Def, schema, name)
		if how == "" {
			continue
		}
		u := engine.User{Kind: f.Kind, Name: f.Name, How: how}
		if len(f.On) > 0 {
			u.Kind, u.On = "trigger", strings.Join(f.On, ", ")
		}
		a.Users = append(a.Users, u)
	}
	if r.Cron {
		jobs, err := c.cronJobs(ctx, schema, name, a.Users)
		if err != nil {
			a.Notes = append(a.Notes, "pg_cron jobs not read: "+err.Error())
		} else if a.Users = append(a.Users, jobs...); !r.Super {
			a.Notes = append(a.Notes, "pg_cron shows a login only its own jobs")
		}
	}
	if r.Tsdb {
		jobs, err := c.tsdbJobs(ctx, schema, name, a.Users)
		if err != nil {
			a.Notes = append(a.Notes, "TimescaleDB jobs not read: "+err.Error())
		}
		a.Users = append(a.Users, jobs...)
	}
	return a, nil
}

// triggerEvent writes pg_trigger.tgtype as words: "before update of status or delete".
func triggerEvent(typ int, cols []string) string {
	when := "after"
	switch {
	case typ&2 != 0:
		when = "before"
	case typ&64 != 0:
		when = "instead of"
	}
	var ev []string
	if typ&4 != 0 {
		ev = append(ev, "insert")
	}
	if typ&16 != 0 {
		u := "update"
		if len(cols) > 0 {
			u += " of " + strings.Join(cols, ", ")
		}
		ev = append(ev, u)
	}
	if typ&8 != 0 {
		ev = append(ev, "delete")
	}
	if typ&32 != 0 {
		ev = append(ev, "truncate")
	}
	return when + " " + strings.Join(ev, " or ")
}

// triggerFilter is the WHEN condition of pg_get_triggerdef's output, whose shape the server
// fixes: "... FOR EACH ROW WHEN (cond) EXECUTE FUNCTION f()".
func triggerFilter(def string) string {
	i := strings.Index(def, " WHEN (")
	j := strings.LastIndex(def, ") EXECUTE ")
	if i < 0 || j <= i {
		return ""
	}
	return def[i+7 : j]
}

// stamps gives the columns a PL/pgSQL trigger function sets on the new row when that is all it
// does (NEW.updated_at := now(), an id when it is null, then RETURN NEW): bookkeeping a reader
// of the table rarely needs. Anything else, or a body the parser cannot read, gives nil.
func stamps(def string) []string {
	js, err := pg.ParsePlPgSqlToJSON(def)
	if err != nil {
		return nil
	}
	var fns []struct {
		F struct {
			New    int               `json:"new_varno"`
			Datums []json.RawMessage `json:"datums"`
			Action struct {
				Block struct {
					Body []json.RawMessage `json:"body"`
				} `json:"PLpgSQL_stmt_block"`
			} `json:"action"`
		} `json:"PLpgSQL_function"`
	}
	if json.Unmarshal([]byte(js), &fns) != nil || len(fns) != 1 {
		return nil
	}
	f := fns[0].F
	field := map[int]string{} // datum number → column of NEW
	for i, d := range f.Datums {
		var rf struct {
			R *struct {
				Field  string `json:"fieldname"`
				Parent int    `json:"recparentno"`
			} `json:"PLpgSQL_recfield"`
		}
		if json.Unmarshal(d, &rf) == nil && rf.R != nil && rf.R.Parent == f.New {
			field[i] = rf.R.Field
		}
	}
	var cols []string
	if !onlyStamps(f.Action.Block.Body, field, &cols) || len(cols) == 0 {
		return nil
	}
	sort.Strings(cols)
	return compactStrings(cols)
}

// onlyStamps is true when every statement assigns a column of NEW, returns NEW, or is an IF
// whose branches do only that.
func onlyStamps(body []json.RawMessage, field map[int]string, cols *[]string) bool {
	for _, raw := range body {
		var st struct {
			Assign *struct {
				Varno int `json:"varno"`
				Expr  struct {
					E struct {
						Query string `json:"query"`
					} `json:"PLpgSQL_expr"`
				} `json:"expr"`
			} `json:"PLpgSQL_stmt_assign"`
			Return *struct {
				Expr struct {
					E struct {
						Query string `json:"query"`
					} `json:"PLpgSQL_expr"`
				} `json:"expr"`
			} `json:"PLpgSQL_stmt_return"`
			If *struct {
				Then  []json.RawMessage `json:"then_body"`
				Else  []json.RawMessage `json:"else_body"`
				Elsif []struct {
					E struct {
						Stmts []json.RawMessage `json:"stmts"`
					} `json:"PLpgSQL_if_elsif"`
				} `json:"elsif_list"`
			} `json:"PLpgSQL_stmt_if"`
		}
		if json.Unmarshal(raw, &st) != nil {
			return false
		}
		switch {
		case st.Assign != nil:
			col, ok := field[st.Assign.Varno]
			if !ok || !plainValue(st.Assign.Expr.E.Query) {
				return false
			}
			*cols = append(*cols, col)
		case st.Return != nil:
			if !strings.EqualFold(strings.TrimSpace(st.Return.Expr.E.Query), "new") {
				return false
			}
		case st.If != nil:
			if !onlyStamps(st.If.Then, field, cols) || !onlyStamps(st.If.Else, field, cols) {
				return false
			}
			for _, e := range st.If.Elsif {
				if !onlyStamps(e.E.Stmts, field, cols) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// plainValue is true when the right side of "NEW.col := value" reads no table: a subquery
// there (a total summed from the lines) is the table's logic, not bookkeeping.
func plainValue(assign string) bool {
	_, rhs, ok := strings.Cut(assign, ":=")
	if !ok {
		_, rhs, ok = strings.Cut(assign, "=")
	}
	if !ok {
		return false
	}
	res, err := pg.Parse("SELECT " + rhs)
	if err != nil || len(res.Stmts) != 1 {
		return false
	}
	plain := true
	walk(res.Stmts[0].Stmt.ProtoReflect(), func(m protoreflect.Message) {
		switch m.Interface().(type) {
		case *pg.RangeVar, *pg.SubLink:
			plain = false
		}
	})
	return plain
}

func compactStrings(xs []string) []string {
	out := xs[:0]
	for i, x := range xs {
		if i == 0 || x != xs[i-1] {
			out = append(out, x)
		}
	}
	return out
}

// uses says how a routine treats schema.name: "writes" when a statement inserts, updates,
// deletes, merges, truncates or copies into it, "reads" when a statement names it otherwise,
// "mentions" when only its source text holds the name, "" when it does not use it. Statements
// come from PostgreSQL's own parser: the SQL of a SQL function, each statement and expression of
// a PL/pgSQL body. In those, only the qualified name counts as a mention (dynamic SQL): the bare
// word is mostly a string or a column; in other languages the bare word does.
func uses(lang, src, def, schema, name string) string {
	var stmts []string
	switch {
	case lang == "plpgsql":
		stmts = plpgsqlStatements(def)
	case lang == "sql" && strings.TrimSpace(src) != "":
		stmts = []string{src}
	case lang == "sql":
		stmts = []string{def} // BEGIN ATOMIC: the body is part of CREATE FUNCTION's tree
	}
	how := useIn(stmts, schema, name)
	text := src + "\n" + def
	switch {
	case how != "":
	case len(stmts) > 0 && mentionsQualified(text, schema, name):
		how = "mentions"
	case len(stmts) == 0 && mentions(text, name):
		how = "mentions"
	}
	return how
}

// useIn is "writes" when one of the statements changes rows of schema.name, "reads" when one
// names it otherwise, "" when none does or none parses.
func useIn(stmts []string, schema, name string) string {
	how := ""
	for _, s := range stmts {
		res, err := pg.Parse(s)
		if err != nil {
			continue
		}
		for _, raw := range res.Stmts {
			walk(raw.Stmt.ProtoReflect(), func(m protoreflect.Message) {
				var targets []*pg.RangeVar
				switch x := m.Interface().(type) {
				case *pg.InsertStmt:
					targets = []*pg.RangeVar{x.Relation}
				case *pg.UpdateStmt:
					targets = []*pg.RangeVar{x.Relation}
				case *pg.DeleteStmt:
					targets = []*pg.RangeVar{x.Relation}
				case *pg.MergeStmt:
					targets = []*pg.RangeVar{x.Relation}
				case *pg.CopyStmt:
					if x.IsFrom {
						targets = []*pg.RangeVar{x.Relation}
					}
				case *pg.TruncateStmt:
					for _, n := range x.Relations {
						targets = append(targets, n.GetRangeVar())
					}
				case *pg.RangeVar:
					if sameRel(x, schema, name) && how == "" {
						how = "reads"
					}
				}
				for _, t := range targets {
					if sameRel(t, schema, name) {
						how = "writes"
					}
				}
			})
		}
	}
	return how
}

// mentionsQualified is true when text holds schema.name, quoted or not.
func mentionsQualified(text, schema, name string) bool {
	re, err := regexp.Compile(`(?i)(^|[^a-z0-9_$])"?` + regexp.QuoteMeta(schema) + `"?\s*\.\s*"?` + regexp.QuoteMeta(name) + `($|[^a-z0-9_$])`)
	return err == nil && re.MatchString(text)
}

func sameRel(r *pg.RangeVar, schema, name string) bool {
	return r != nil && strings.EqualFold(r.Relname, name) && (r.Schemaname == "" || strings.EqualFold(r.Schemaname, schema))
}

// mentions is true when text holds name as a whole word (not inside sales_invoice_line).
func mentions(text, name string) bool {
	re, err := regexp.Compile(`(?i)(^|[^a-z0-9_$])` + regexp.QuoteMeta(name) + `($|[^a-z0-9_$])`)
	return err == nil && re.MatchString(text)
}

// plpgsqlStatements lists the SQL of a PL/pgSQL function as its parser gives it: statements
// whole, and expressions (IF conditions, assignments, RETURN QUERY) as a SELECT of their value,
// so a subquery in them counts. EXECUTE strings are only text: left to the mention check.
func plpgsqlStatements(def string) []string {
	js, err := pg.ParsePlPgSqlToJSON(def)
	if err != nil {
		return nil
	}
	var tree any
	if json.Unmarshal([]byte(js), &tree) != nil {
		return nil
	}
	var out []string
	var visit func(v any)
	visit = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if e, ok := x["PLpgSQL_expr"].(map[string]any); ok {
				if q, ok := e["query"].(string); ok {
					switch mode, _ := e["parseMode"].(float64); mode {
					case 0: // a statement
						out = append(out, q)
					case 2: // an expression
						out = append(out, "SELECT "+q)
					case 3, 4, 5: // target := value
						if _, v, ok := strings.Cut(q, ":="); ok {
							out = append(out, "SELECT "+v)
						} else if _, v, ok := strings.Cut(q, "="); ok {
							out = append(out, "SELECT "+v)
						}
					}
				}
			}
			for _, c := range x {
				visit(c)
			}
		case []any:
			for _, c := range x {
				visit(c)
			}
		}
	}
	visit(tree)
	return out
}

// cronJobs are the pg_cron jobs of this database whose command names the relation or a routine
// that uses it.
func (c *conn) cronJobs(ctx context.Context, schema, name string, users []engine.User) ([]engine.User, error) {
	js, err := c.value(ctx, `SELECT coalesce(json_agg(json_build_object('name', coalesce(j.jobname, j.jobid::text), 'schedule', j.schedule,
  'command', j.command, 'active', j.active) ORDER BY j.jobid), '[]')::text FROM cron.job j WHERE j.database = current_database()`)
	if err != nil {
		return nil, err
	}
	var jobs []struct {
		Name, Schedule, Command string
		Active                  bool
	}
	if err := json.Unmarshal([]byte(js), &jobs); err != nil {
		return nil, err
	}
	var out []engine.User
	for _, j := range jobs {
		u := engine.User{Kind: "job", Name: j.Name, On: j.Schedule, Text: j.Command}
		if !j.Active {
			u.On += ", inactive"
		}
		if !jobUses(&u, j.Command, schema, name, users) {
			continue
		}
		out = append(out, u)
	}
	return out, nil
}

// jobUses fills how a job's command reaches the relation: by name, or through a routine that
// uses it (the strongest use wins).
func jobUses(u *engine.User, command, schema, name string, users []engine.User) bool {
	if u.How = useIn([]string{command}, schema, name); u.How == "" && mentionsQualified(command, schema, name) {
		u.How = "mentions"
	}
	for _, f := range users {
		if f.Kind != "function" && f.Kind != "procedure" {
			continue
		}
		bare := f.Name
		if i := strings.IndexByte(bare, '('); i >= 0 {
			bare = bare[:i]
		}
		if i := strings.LastIndexByte(bare, '.'); i >= 0 {
			bare = bare[i+1:]
		}
		if mentions(command, bare) && (u.How == "" || f.How == "writes") {
			u.How, u.Via = f.How, f.Name
		}
	}
	return u.How != ""
}

// tsdbJobs are TimescaleDB's jobs on the relation (compression, retention, refresh policies)
// and the custom jobs that run a routine using it.
func (c *conn) tsdbJobs(ctx context.Context, schema, name string, users []engine.User) ([]engine.User, error) {
	js, err := c.value(ctx, `SELECT coalesce(json_agg(json_build_object('name', j.application_name, 'every', j.schedule_interval::text,
  'proc', j.proc_schema || '.' || j.proc_name, 'schema', coalesce(j.hypertable_schema, ''), 'table', coalesce(j.hypertable_name, ''),
  'active', j.scheduled) ORDER BY j.job_id), '[]')::text FROM timescaledb_information.jobs j`)
	if err != nil {
		return nil, err
	}
	var jobs []struct {
		Name, Every, Proc, Schema, Table string
		Active                           bool
	}
	if err := json.Unmarshal([]byte(js), &jobs); err != nil {
		return nil, err
	}
	var out []engine.User
	for _, j := range jobs {
		u := engine.User{Kind: "job", Name: j.Name, On: "every " + j.Every, Text: j.Proc}
		if !j.Active {
			u.On += ", unscheduled"
		}
		if strings.EqualFold(j.Schema, schema) && strings.EqualFold(j.Table, name) {
			u.How = "writes" // its policies compress, drop or refresh the relation's chunks
		}
		for _, f := range users {
			if strings.HasPrefix(f.Name, j.Proc+"(") {
				u.How, u.Via = f.How, f.Name
			}
		}
		if u.How != "" {
			out = append(out, u)
		}
	}
	return out, nil
}
