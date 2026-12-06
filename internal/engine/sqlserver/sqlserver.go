// Package sqlserver is the SQL Server engine. SQL Server has no read-only transaction, so a read
// runs in its own session, inside a transaction that is always rolled back, with a lock timeout
// and the server stopping at the row limit (SET ROWCOUNT); the login's rights are the real
// guard. One instance holds many databases: -d picks one for a call.
package sqlserver

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
)

func init() {
	engine.Register("sqlserver", engine.Driver{Open: open, Parse: parse, Checks: checks, Stats: stats})
}

// localWrite is a statement that changes only the batch's own table variables or temp tables.
var localWrite = regexp.MustCompile(`(?is)^\s*(insert\s+(into\s+)?|update\s+|delete\s+(from\s+)?)[@#]`)

// parse keeps a batch whole: SQL Server runs it as one, and its variables and temp tables live
// for the batch. The kind only routes the call (a read runs rolled back, and the login is the
// guard): SET, DECLARE, EXEC and changes to the batch's own table variables or temp tables do
// not make a batch a write.
func parse(text string) ([]engine.Statement, error) {
	parts, _ := engine.Parse("", text) // the fallback split: words only, never safety
	st := engine.Statement{SQL: strings.TrimSpace(text), Kind: engine.Read}
	for _, p := range parts {
		switch w := engine.FirstWord(p.SQL); {
		case w == "set" || w == "declare" || w == "use" || w == "exec" || w == "execute":
			continue
		case p.Kind == engine.Write && localWrite.MatchString(engine.StripComments(p.SQL)):
			continue
		case p.Kind > st.Kind:
			st.Kind = p.Kind
		}
		st.NoWhere = st.NoWhere || p.NoWhere
	}
	return []engine.Statement{st}, nil
}

type conn struct {
	t  *config.Target
	db *sql.DB
}

func open(ctx context.Context, t *config.Target, addr engine.Addr) (engine.Conn, error) {
	if len(addr.Exec) > 0 {
		return nil, fmt.Errorf("%s: SQL Server is reached by host and port (with ssh hops for a tunnel), not by a command", t.ID())
	}
	q := url.Values{}
	q.Set("app name", "dbmap")
	q.Set("dial timeout", "5")
	if t.Conn.Database != "" {
		q.Set("database", t.Conn.Database)
	}
	for k, v := range t.Conn.Params {
		q.Set(k, v)
	}
	u := &url.URL{Scheme: "sqlserver", User: url.UserPassword(t.Conn.User, t.Conn.Password),
		Host: net.JoinHostPort(addr.Host, strconv.Itoa(addr.Port)), RawQuery: q.Encode()}
	db, err := sql.Open("sqlserver", u.String())
	if err != nil {
		return nil, fmt.Errorf("connection settings: %s", strings.ReplaceAll(err.Error(), t.Conn.Password, "***"))
	}
	db.SetMaxOpenConns(4)
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		db.Close()
		return nil, mapErr(err)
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

// session opens a connection of the pool for one call, with its options set. The pool resets
// a connection before it is reused, so nothing set here leaks into the next call.
func (c *conn) session(ctx context.Context, q engine.Query, rowcount int) (*sql.Conn, error) {
	cn, err := c.db.Conn(ctx)
	if err != nil {
		return nil, mapErr(err)
	}
	setup := fmt.Sprintf("SET NOCOUNT ON; SET LOCK_TIMEOUT 2000; SET ROWCOUNT %d;", rowcount)
	for k, v := range q.Settings { // SQL Server's per-session values, read by RLS predicates
		setup += fmt.Sprintf(" EXEC sp_set_session_context %s, %s;", quote(k), quote(v))
	}
	if q.Role != "" {
		setup += " EXECUTE AS USER = " + quote(q.Role) + ";"
	}
	if _, err := cn.ExecContext(ctx, setup); err != nil {
		cn.Close()
		return nil, mapErr(err)
	}
	return cn, nil
}

func quote(s string) string { return "N'" + strings.ReplaceAll(s, "'", "''") + "'" }

func (c *conn) Read(ctx context.Context, q engine.Query) (*engine.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout(q))
	defer cancel()
	rowcount := 0
	if q.Limit > 0 {
		rowcount = q.Limit + 1 // one more tells there are more
	}
	cn, err := c.session(ctx, q, rowcount)
	if err != nil {
		return nil, err
	}
	defer cn.Close()
	tx, err := cn.BeginTx(ctx, nil)
	if err != nil {
		return nil, mapErr(err)
	}
	defer tx.Rollback() //nolint:errcheck // a read is always rolled back
	start := time.Now()
	rows, err := tx.QueryContext(ctx, q.SQL)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var res *engine.Result
	for {
		set, err := collectSet(rows, q.Limit, q.CellCap)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = set
		} else if len(set.Columns) > 0 {
			res.Sets = append(res.Sets, set)
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr(err)
	}
	res.Took = time.Since(start)
	return res, nil
}

func (c *conn) Write(ctx context.Context, q engine.Query, rollback bool) ([]*engine.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout(q))
	defer cancel()
	cn, err := c.session(ctx, q, 0)
	if err != nil {
		return nil, err
	}
	defer cn.Close()
	tx, err := cn.BeginTx(ctx, nil)
	if err != nil {
		return nil, mapErr(err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after a commit
	var out []*engine.Result
	for _, st := range engine.Split(q.SQL) {
		res := &engine.Result{}
		if w := engine.FirstWord(st); w == "select" || w == "with" || strings.Contains(strings.ToLower(st), "output") {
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
	if rollback {
		return out, nil
	}
	return out, mapErr(tx.Commit())
}

// collect reads the first result set of a write's statement.
func collect(rows *sql.Rows, limit, cellCap int) (*engine.Result, error) {
	defer rows.Close()
	res, err := collectSet(rows, limit, cellCap)
	if err != nil {
		return nil, err
	}
	return res, mapErr(rows.Err())
}

// collectSet reads the current result set. Values are cut after reading: SQL Server sends
// them whole.
func collectSet(rows *sql.Rows, limit, cellCap int) (*engine.Result, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, mapErr(err)
	}
	types, _ := rows.ColumnTypes()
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
			typ := ""
			if i < len(types) {
				typ = types[i].DatabaseTypeName()
			}
			vals[i] = display(v, typ, cellCap)
		}
		res.Rows = append(res.Rows, vals)
	}
	return res, nil
}

// display turns a driver value into what the renderer prints: numbers as json.Number,
// uniqueidentifiers as text, times without the parts that are zero, binary by size.
func display(v any, typ string, cellCap int) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		return json.Number(strconv.FormatInt(x, 10))
	case float64:
		return json.Number(strconv.FormatFloat(x, 'g', -1, 64))
	case bool:
		return x
	case time.Time:
		return formatTime(x, typ)
	case string:
		return capped(x, cellCap)
	case []byte:
		switch typ {
		case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY":
			return json.Number(string(x))
		case "UNIQUEIDENTIFIER":
			var u mssql.UniqueIdentifier
			if u.Scan(x) == nil {
				return u.String()
			}
		}
		if typ != "BINARY" && typ != "VARBINARY" && typ != "IMAGE" && utf8.Valid(x) {
			return capped(string(x), cellCap)
		}
		if len(x) <= 16 {
			return "0x" + strings.ToUpper(hex.EncodeToString(x))
		}
		return fmt.Sprintf("<binary %d bytes>", len(x))
	}
	return capped(fmt.Sprint(v), cellCap)
}

func formatTime(t time.Time, typ string) string {
	switch typ {
	case "DATE":
		return t.Format("2006-01-02")
	case "TIME":
		return strings.TrimSuffix(t.Format("15:04:05.999999"), ".")
	case "DATETIMEOFFSET":
		return t.Format("2006-01-02 15:04:05.999999 -07:00")
	}
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04:05.999999")
}

func capped(s string, n int) string {
	if r := []rune(s); n > 0 && len(r) > n {
		return string(r[:n]) + fmt.Sprintf(" …[%d bytes]", len(s))
	}
	return s
}

// mapErr keeps SQL Server's message and number, and says who must act on it.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var me mssql.Error
	if errors.As(err, &me) {
		e := &engine.Error{Kind: kindOf(me.Number), Code: strconv.Itoa(int(me.Number)), Msg: me.Message}
		if me.LineNo > 1 { // line 1 of a one-line statement says nothing
			e.Detail = fmt.Sprintf("line %d", me.LineNo)
		}
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &engine.Error{Kind: engine.KindTimeout, Msg: "canceled: the statement ran past its timeout"}
	}
	var ne net.Error
	msg := err.Error()
	if errors.As(err, &ne) || strings.Contains(msg, "unable to open tcp connection") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "i/o timeout") {
		return &engine.Error{Kind: engine.KindRoute, Msg: msg}
	}
	if strings.Contains(msg, "TLS Handshake failed") {
		return &engine.Error{Kind: engine.KindSetup, Msg: msg, Hint: `the server's certificate is not trusted here (self-signed?): install a trusted one, or, if you accept the risk, params = { TrustServerCertificate = "true" } in the env`}
	}
	if strings.Contains(msg, "Login error") || strings.Contains(msg, "login failed") {
		return &engine.Error{Kind: engine.KindAuth, Msg: msg}
	}
	return err
}

func kindOf(n int32) engine.Kind {
	switch n {
	case 18456, 18452, 18486, 18487, 18488:
		return engine.KindAuth
	case 4060, 911:
		return engine.KindNoDB
	case 1222:
		return engine.KindTimeout
	case 229, 230, 262, 297, 300, 916:
		return engine.KindDenied
	}
	return engine.KindQuery
}
