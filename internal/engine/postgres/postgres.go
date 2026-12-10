// Package postgres is the PostgreSQL engine. It reaches the server two ways with one behaviour:
// pgx over TCP (direct or through the ssh tunnel), or psql run by a command (docker compose
// exec over ssh) for servers with no port open to us. Both run the same SQL, so reads are a
// READ ONLY transaction that is rolled back, rows come through a cursor so the server stops at
// the limit, and long values are cut in the server with their real size.
package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
)

func init() {
	engine.Register("postgres", engine.Driver{Open: open, Parse: parse, Checks: checks, Stats: stats})
}

// table is text rows as a transport returns them; nil is NULL.
type table struct {
	cols []string
	rows [][]*string
	took time.Duration
}

// session is how a transaction is opened: read only or not, and its SET LOCAL lines.
type session struct {
	readOnly bool
	setup    []string
	timeout  time.Duration
}

// transport runs SQL on the server: pgx or psql.
type transport interface {
	// query runs sql in a transaction that is rolled back. fetch > 0 reads through a cursor
	// and stops after fetch rows.
	query(ctx context.Context, s session, sql string, fetch int) (*table, error)
	// exec runs statements in one transaction, committed when commit is set.
	exec(ctx context.Context, s session, stmts []string, commit bool) ([]*engine.Result, error)
	close()
}

type conn struct {
	t  *config.Target
	tr transport
}

func open(ctx context.Context, t *config.Target, addr engine.Addr) (engine.Conn, error) {
	var tr transport
	var err error
	if len(addr.Exec) > 0 {
		tr = newPsql(addr.Exec)
	} else {
		tr, err = newPgx(ctx, t, addr)
	}
	if err != nil {
		return nil, err
	}
	return &conn{t: t, tr: tr}, nil
}

func (c *conn) Close() { c.tr.close() }

func (c *conn) session(q engine.Query, readOnly bool) (session, error) {
	timeout := q.Timeout
	if timeout == 0 {
		timeout = c.t.Timeout
	}
	s := session{readOnly: readOnly, timeout: timeout, setup: []string{
		fmt.Sprintf("SET LOCAL statement_timeout = %d", timeout.Milliseconds()),
		"SET LOCAL lock_timeout = '2s'",
	}}
	if q.Role != "" {
		s.setup = append(s.setup, "SET LOCAL ROLE "+quoteIdent(q.Role))
	}
	for k, v := range q.Settings {
		if !gucName.MatchString(k) {
			return s, fmt.Errorf("setting %q is not a name like app.tenant", k)
		}
		s.setup = append(s.setup, "SET LOCAL "+k+" = "+quoteLit(v))
	}
	return s, nil
}

var gucName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// cursorHead is what precedes the statement in the cursor's SQL; server error positions are
// shifted back by its length so they point into the statement as written.
const cursorHead = "DECLARE dbmap_c NO SCROLL CURSOR FOR SELECT (SELECT json_agg(json_build_array(e.key, %s)) FROM json_each(row_to_json(q_)) e)::text FROM (\n"

// cellExpr cuts a value longer than cap characters in the server, adding its real size.
func cellExpr(cap int) string {
	return fmt.Sprintf(`CASE WHEN length(e.value::text) <= %d THEN e.value ELSE to_json(left(CASE WHEN json_typeof(e.value) = 'string' THEN e.value #>> '{}' ELSE e.value::text END, %d) || ' …[' || pg_size_pretty(octet_length(e.value::text)::bigint) || ']') END`, cap, cap)
}

func (c *conn) Read(ctx context.Context, q engine.Query) (*engine.Result, error) {
	s, err := c.session(q, true)
	if err != nil {
		return nil, err
	}
	body := strings.TrimRight(strings.TrimSpace(q.SQL), "; \n\t")
	kind := engine.Read
	if sts, err := parse(body); err == nil && len(sts) == 1 {
		kind = sts[0].Kind
	}
	if kind == engine.Utility { // SHOW and EXPLAIN cannot be a subquery
		tb, err := c.tr.query(ctx, s, body, 0)
		if err != nil {
			return nil, err
		}
		return textResult(tb, q.Limit), nil
	}
	if q.CellCap <= 0 {
		q.CellCap = 20000
	}
	head := fmt.Sprintf(cursorHead, cellExpr(q.CellCap))
	tb, err := c.tr.query(ctx, s, head+body+"\n) q_", q.Limit+1)
	if err != nil {
		return nil, shift(err, head)
	}
	return jsonResult(tb, q.Limit)
}

// shift moves a server error position from the cursor's SQL into the statement.
func shift(err error, head string) error {
	if e, ok := err.(*engine.Error); ok && e.Position > 0 {
		e.Position -= len([]rune(head))
		if e.Position < 1 {
			e.Position = 0
		}
	}
	return err
}

// jsonResult decodes rows written as [[column, value], ...]: names repeat as they do in the
// statement (a.uuid, b.uuid), which an object would lose.
func jsonResult(tb *table, limit int) (*engine.Result, error) {
	res := &engine.Result{Took: tb.took}
	for i, r := range tb.rows {
		if i == limit {
			res.More = true
			break
		}
		if r[0] == nil {
			res.Rows = append(res.Rows, nil)
			continue
		}
		dec := json.NewDecoder(strings.NewReader(*r[0]))
		dec.UseNumber()
		var pairs [][]any
		if err := dec.Decode(&pairs); err != nil {
			return nil, fmt.Errorf("decoding a row: %w", err)
		}
		if i == 0 {
			seen := map[string]int{}
			for _, p := range pairs {
				name := fmt.Sprint(p[0])
				if seen[name]++; seen[name] > 1 {
					name += "_" + strconv.Itoa(seen[name])
				}
				res.Columns = append(res.Columns, name)
			}
		}
		row := make([]any, len(pairs))
		for j, p := range pairs {
			row[j] = p[1]
		}
		res.Rows = append(res.Rows, row)
	}
	return res, nil
}

func textResult(tb *table, limit int) *engine.Result {
	res := &engine.Result{Columns: tb.cols, Took: tb.took}
	for i, r := range tb.rows {
		if limit > 0 && i == limit {
			res.More = true
			break
		}
		row := make([]any, len(r))
		for j, v := range r {
			if v != nil {
				row[j] = *v
			}
		}
		res.Rows = append(res.Rows, row)
	}
	return res
}

func (c *conn) Write(ctx context.Context, q engine.Query, rollback bool) ([]*engine.Result, error) {
	s, err := c.session(q, false)
	if err != nil {
		return nil, err
	}
	sts, perr := parse(q.SQL)
	var stmts []string
	if perr != nil {
		stmts = engine.Split(q.SQL) // the server will say what is wrong
	} else {
		for _, st := range sts {
			stmts = append(stmts, st.SQL)
		}
	}
	return c.tr.exec(ctx, s, stmts, !rollback)
}

// value runs a catalog query that returns one text value.
func (c *conn) value(ctx context.Context, sql string) (string, error) {
	tb, err := c.tr.query(ctx, session{readOnly: true, timeout: c.t.Timeout, setup: []string{fmt.Sprintf("SET LOCAL statement_timeout = %d", c.t.Timeout.Milliseconds())}}, sql, 0)
	if err != nil {
		return "", err
	}
	if len(tb.rows) == 0 || len(tb.rows[0]) == 0 || tb.rows[0][0] == nil {
		return "", nil
	}
	return *tb.rows[0][0], nil
}

func (c *conn) Catalog(ctx context.Context) (*catalog.Catalog, error) {
	fp, err := c.Fingerprint(ctx)
	if err != nil {
		return nil, err
	}
	js, err := c.value(ctx, catalogSQL)
	if err != nil {
		return nil, err
	}
	cat := &catalog.Catalog{Fingerprint: fp, Fetched: time.Now()}
	if err := json.Unmarshal([]byte(js), &cat.Tables); err != nil {
		return nil, fmt.Errorf("reading the catalog: %w", err)
	}
	return cat, nil
}

func (c *conn) Fingerprint(ctx context.Context) (string, error) { return c.value(ctx, fingerprintSQL) }

// Routine returns the definition of each function, procedure, view or trigger with that name
// (a trigger with the function it runs; its schema is its table's).
func (c *conn) Routine(ctx context.Context, name string) ([]string, error) {
	schema, rel, ok := strings.Cut(name, ".")
	if !ok {
		schema, rel = "", name
	}
	if i := strings.IndexByte(rel, '('); i > 0 { // sales.close(integer), as around lists it
		rel = rel[:i]
	}
	where := "%s = " + quoteLit(rel)
	if schema != "" {
		where += " AND n.nspname = " + quoteLit(schema)
	}
	sql := fmt.Sprintf(`SELECT json_agg(d ORDER BY d)::text FROM (
SELECT pg_get_functiondef(p.oid) AS d FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
 WHERE p.prokind IN ('f', 'p') AND %s
UNION ALL
SELECT format('CREATE %%s %%I.%%I AS%%s', CASE c.relkind WHEN 'm' THEN 'MATERIALIZED VIEW' ELSE 'VIEW' END, n.nspname, c.relname, E'\n' || pg_get_viewdef(c.oid, true))
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('v', 'm') AND %s
UNION ALL
SELECT pg_get_triggerdef(t.oid, true) || E';\n\n' || pg_get_functiondef(t.tgfoid)
  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE NOT t.tgisinternal AND %s) x`,
		fmt.Sprintf(where, "p.proname"), fmt.Sprintf(where, "c.relname"), fmt.Sprintf(where, "t.tgname"))
	js, err := c.value(ctx, sql)
	if err != nil || js == "" {
		return nil, err
	}
	var defs []string
	return defs, json.Unmarshal([]byte(js), &defs)
}

// Mentions searches the source of user functions, procedures and views (not those of extensions),
// trigger definitions and row-level policies, with the pattern as a case-insensitive regex; a
// function or view whose name matches is listed too.
func (c *conn) Mentions(ctx context.Context, pattern string) ([]engine.Mention, error) {
	pat := quoteLit(pattern)
	sql := fmt.Sprintf(`SELECT coalesce(json_agg(m ORDER BY m.name), '[]')::text FROM (
SELECT n.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')' AS name,
       CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END AS kind, p.prosrc AS source
  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
 WHERE p.prokind IN ('f', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
   AND (p.prosrc ~* %[1]s OR p.proname ~* %[1]s)
UNION ALL
SELECT n.nspname || '.' || c.relname, CASE c.relkind WHEN 'm' THEN 'materialized view' ELSE 'view' END, pg_get_viewdef(c.oid, true)
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind IN ('v', 'm') AND n.nspname NOT IN ('pg_catalog', 'information_schema')
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
   AND (pg_get_viewdef(c.oid, true) ~* %[1]s OR c.relname ~* %[1]s)
UNION ALL
SELECT n.nspname || '.' || c.relname || ' ' || t.tgname, 'trigger', pg_get_triggerdef(t.oid, true)
  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE NOT t.tgisinternal AND pg_get_triggerdef(t.oid, true) ~* %[1]s
UNION ALL
SELECT n.nspname || '.' || c.relname || ' ' || p.polname, 'policy',
       concat_ws(E'\n', 'USING ' || pg_get_expr(p.polqual, p.polrelid), 'WITH CHECK ' || pg_get_expr(p.polwithcheck, p.polrelid))
  FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE concat_ws(E'\n', pg_get_expr(p.polqual, p.polrelid), pg_get_expr(p.polwithcheck, p.polrelid)) ~* %[1]s) m`, pat)
	js, err := c.value(ctx, sql)
	if err != nil || js == "" {
		return nil, err
	}
	var ms []engine.Mention
	return ms, json.Unmarshal([]byte(js), &ms)
}

// keySettings are shown even at their default: the ones a question about memory, connections,
// writes, timeouts or plans starts from.
var keySettings = []string{"max_connections", "shared_buffers", "effective_cache_size", "work_mem", "maintenance_work_mem",
	"max_worker_processes", "max_parallel_workers", "max_parallel_workers_per_gather", "random_page_cost",
	"effective_io_concurrency", "wal_level", "max_wal_size", "checkpoint_timeout", "synchronous_commit", "autovacuum",
	"statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout", "TimeZone", "shared_preload_libraries", "jit",
	"default_transaction_read_only", "track_io_timing", "log_min_duration_statement", "max_locks_per_transaction"}

// Server reads pg_settings (which shows a login without pg_read_all_settings only what it may
// read), the extensions and the login's attributes in one statement.
func (c *conn) Server(ctx context.Context, pattern string) (*engine.Server, error) {
	filter := "source NOT IN ('default', 'override', 'client', 'session') OR name IN ("
	for i, k := range keySettings {
		if i > 0 {
			filter += ", "
		}
		filter += quoteLit(k)
	}
	filter += ")"
	if pattern != "" {
		filter = "name ~* " + quoteLit(pattern)
	}
	sql := fmt.Sprintf(`SELECT json_build_object(
 'version', version(),
 'login', (SELECT format('%%s: superuser %%s, bypasses RLS %%s, reads all data %%s, reads all settings %%s', current_user,
     CASE WHEN rolsuper THEN 'yes' ELSE 'no' END, CASE WHEN rolbypassrls THEN 'yes' ELSE 'no' END,
     CASE WHEN pg_has_role(current_user, 'pg_read_all_data', 'MEMBER') THEN 'yes' ELSE 'no' END,
     CASE WHEN rolsuper OR pg_has_role(current_user, 'pg_read_all_settings', 'MEMBER') THEN 'yes' ELSE 'no' END)
   FROM pg_roles WHERE rolname = current_user),
 'hidden', (SELECT CASE WHEN rolsuper OR pg_has_role(current_user, 'pg_read_all_settings', 'MEMBER') THEN ''
     ELSE 'settings only a superuser or pg_read_all_settings may read (data_directory, config_file, ...) are left out' END
   FROM pg_roles WHERE rolname = current_user),
 'settings', coalesce((SELECT json_agg(json_build_object('name', name, 'value', current_setting(name), 'source', source,
     'restart', pending_restart) ORDER BY name) FROM pg_settings WHERE %s), '[]'),
 'extensions', coalesce((SELECT json_agg(json_build_object('name', e.extname, 'version', e.extversion, 'schema', n.nspname,
     'latest', coalesce(a.default_version, '')) ORDER BY e.extname)
   FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace LEFT JOIN pg_available_extensions a ON a.name = e.extname), '[]')
)::text`, filter)
	js, err := c.value(ctx, sql)
	if err != nil {
		return nil, err
	}
	var s engine.Server
	return &s, json.Unmarshal([]byte(js), &s)
}

func quoteLit(s string) string   { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// tags of the transaction wrapper, dropped from what a write prints.
var wrapperTag = regexp.MustCompile(`^(BEGIN|COMMIT|ROLLBACK|SET)$`)

func trimTags(out []byte) string {
	var keep []string
	for _, l := range strings.Split(string(bytes.TrimSpace(out)), "\n") {
		if !wrapperTag.MatchString(strings.TrimSpace(l)) {
			keep = append(keep, l)
		}
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}
