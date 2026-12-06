// Package sqlite is the SQLite engine: a file opened read-only (mode=ro and query_only) unless
// its env allows writes, so SQLite itself refuses any change.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
)

func init() { engine.Register("sqlite", engine.Driver{Open: open}) }

type conn struct {
	t  *config.Target
	db *sql.DB
}

func open(ctx context.Context, t *config.Target, addr engine.Addr) (engine.Conn, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	if t.ReadOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "query_only(1)")
	}
	db, err := sql.Open("sqlite", "file:"+addr.Path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, &engine.Error{Kind: engine.KindNoDB, Msg: fmt.Sprintf("%s: %v", addr.Path, err)}
	}
	if _, err := db.ExecContext(ctx, "SELECT 1 FROM sqlite_schema LIMIT 1"); err != nil {
		db.Close()
		return nil, &engine.Error{Kind: engine.KindNoDB, Msg: fmt.Sprintf("%s is not a SQLite database: %v", addr.Path, err)}
	}
	return &conn{t: t, db: db}, nil
}

func (c *conn) Close() { c.db.Close() }

func (c *conn) timeout(q engine.Query) time.Duration {
	if q.Timeout > 0 {
		return q.Timeout
	}
	return c.t.Timeout
}

func (c *conn) Read(ctx context.Context, q engine.Query) (*engine.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout(q))
	defer cancel()
	body := strings.TrimRight(strings.TrimSpace(q.SQL), "; \n\t")
	run := body
	if w := engine.FirstWord(body); w == "select" || w == "with" || w == "values" {
		run = fmt.Sprintf("SELECT * FROM (\n%s\n) LIMIT %d", body, q.Limit+1) // the engine stops at the limit
	}
	start := time.Now()
	rows, err := c.db.QueryContext(ctx, run)
	if err != nil {
		return nil, mapErr(err)
	}
	res, err := collect(rows, q.Limit, q.CellCap)
	if err != nil {
		return nil, err
	}
	res.Took = time.Since(start)
	return res, nil
}

func collect(rows *sql.Rows, limit, cellCap int) (*engine.Result, error) {
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, mapErr(err)
	}
	res := &engine.Result{Columns: cols}
	for rows.Next() {
		if limit > 0 && len(res.Rows) == limit {
			res.More = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, mapErr(err)
		}
		for i, v := range vals {
			vals[i] = display(v, cellCap)
		}
		res.Rows = append(res.Rows, vals)
	}
	return res, mapErr(rows.Err())
}

// display turns a value into what the renderer prints: numbers as json.Number, blobs by size.
func display(v any, cellCap int) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		return json.Number(fmt.Sprint(x))
	case float64:
		return json.Number(fmt.Sprint(x))
	case []byte:
		if !utf8.Valid(x) {
			return fmt.Sprintf("<blob %d bytes>", len(x))
		}
		return capped(string(x), cellCap)
	case string:
		return capped(x, cellCap)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	}
	return v
}

func capped(s string, n int) string {
	if r := []rune(s); n > 0 && len(r) > n {
		return string(r[:n]) + fmt.Sprintf(" …[%d bytes]", len(s))
	}
	return s
}

func (c *conn) Write(ctx context.Context, q engine.Query, rollback bool) ([]*engine.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout(q))
	defer cancel()
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, mapErr(err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a commit
	var out []*engine.Result
	for _, st := range engine.Split(q.SQL) {
		res := &engine.Result{}
		if w := engine.FirstWord(st); w == "select" || w == "with" || strings.Contains(strings.ToLower(st), "returning") {
			rows, err := tx.QueryContext(ctx, st)
			if err != nil {
				return out, mapErr(err)
			}
			if res, err = collect(rows, 0, q.CellCap); err != nil {
				return out, err
			}
		} else {
			r, err := tx.ExecContext(ctx, st)
			if err != nil {
				return out, mapErr(err)
			}
			n, _ := r.RowsAffected()
			res.Tag = fmt.Sprintf("%s %d", strings.ToUpper(engine.FirstWord(st)), n)
		}
		out = append(out, res)
	}
	if !rollback {
		return out, mapErr(tx.Commit())
	}
	return out, nil
}

func (c *conn) Fingerprint(ctx context.Context) (string, error) {
	var v int64
	err := c.db.QueryRowContext(ctx, "SELECT schema_version FROM pragma_schema_version").Scan(&v)
	return fmt.Sprint(v), mapErr(err)
}

func (c *conn) Catalog(ctx context.Context) (*catalog.Catalog, error) {
	fp, err := c.Fingerprint(ctx)
	if err != nil {
		return nil, err
	}
	var js string
	if err := c.db.QueryRowContext(ctx, catalogSQL).Scan(&js); err != nil {
		return nil, mapErr(err)
	}
	cat := &catalog.Catalog{Fingerprint: fp, Fetched: time.Now()}
	return cat, json.Unmarshal([]byte(js), &cat.Tables)
}

const catalogSQL = `SELECT json_group_array(json(t)) FROM (SELECT json_object(
  'schema', '', 'name', m.name, 'kind', m.type, 'rows', -1, 'bytes', 0,
  'columns', json((SELECT json_group_array(json_object('name', p.name, 'type', p.type,
      'not_null', json(CASE WHEN p."notnull" THEN 'true' ELSE 'false' END), 'default', coalesce(p.dflt_value, '')))
     FROM pragma_table_info(m.name) p)),
  'fks', json((SELECT json_group_array(json_object('name', 'fk' || f.id, 'cols', json_array(f."from"), 'ref', f."table", 'ref_cols', json_array(f."to")))
     FROM pragma_foreign_key_list(m.name) f)),
  'indexes', json((SELECT json_group_array(json_object('name', i.name, 'def', coalesce((SELECT s.sql FROM sqlite_schema s WHERE s.name = i.name), ''),
      'unique', json(CASE WHEN i."unique" THEN 'true' ELSE 'false' END), 'primary', json(CASE WHEN i.origin = 'pk' THEN 'true' ELSE 'false' END)))
     FROM pragma_index_list(m.name) i))) AS t
FROM sqlite_schema m WHERE m.type IN ('table', 'view') AND m.name NOT LIKE 'sqlite_%' ORDER BY m.name)`

var sqliteNoise = regexp.MustCompile(`^(SQL logic error|constraint failed|interrupted|attempt to write a readonly database|database is locked): |\s*\(\d+\)$`)

// mapErr strips the driver's wrapping ("SQL logic error: ... (1)") down to SQLite's message.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	msg := strings.TrimSpace(sqliteNoise.ReplaceAllString(raw, ""))
	kind := engine.KindQuery
	switch {
	case strings.Contains(raw, "interrupted"), strings.Contains(raw, "deadline"):
		kind = engine.KindTimeout
	case strings.Contains(raw, "readonly"), strings.Contains(raw, "read-only"), strings.Contains(raw, "query_only"):
		kind = engine.KindDenied
	}
	return &engine.Error{Kind: kind, Msg: msg}
}
