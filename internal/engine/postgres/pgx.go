package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
)

// pgxTransport is a pool of up to four connections, so a call's items run side by side.
type pgxTransport struct{ pool *pgxpool.Pool }

func newPgx(ctx context.Context, t *config.Target, addr engine.Addr) (*pgxTransport, error) {
	kv := map[string]string{
		"host": addr.Host, "port": strconv.Itoa(addr.Port), "user": t.Conn.User,
		"password": t.Conn.Password, "dbname": t.Conn.Database, "connect_timeout": "5",
	}
	for k, v := range t.Conn.Params {
		kv[k] = v
	}
	keys := make([]string, 0, len(kv))
	for k, v := range kv {
		if v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var dsn strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&dsn, "%s='%s' ", k, strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(kv[k]))
	}
	cfg, err := pgxpool.ParseConfig(dsn.String())
	if err != nil {
		return nil, fmt.Errorf("connection settings: %s", strings.ReplaceAll(err.Error(), t.Conn.Password, "***"))
	}
	cfg.MaxConns = 4
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.ConnConfig.RuntimeParams["application_name"] = "dbmap"
	if t.ReadOnly {
		cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, mapErr(err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, mapErr(err)
	}
	return &pgxTransport{pool: pool}, nil
}

func (p *pgxTransport) close() { p.pool.Close() }

func (p *pgxTransport) begin(ctx context.Context, s session) (pgx.Tx, error) {
	mode := pgx.ReadWrite
	if s.readOnly {
		mode = pgx.ReadOnly
	}
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: mode})
	if err != nil {
		return nil, mapErr(err)
	}
	for _, q := range s.setup {
		if _, err := tx.Exec(ctx, q); err != nil {
			_ = tx.Rollback(context.Background())
			return nil, mapErr(err)
		}
	}
	return tx, nil
}

func (p *pgxTransport) query(ctx context.Context, s session, sql string, fetch int) (*table, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout+30*time.Second)
	defer cancel()
	tx, err := p.begin(ctx, s)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // a read is always rolled back
	run := sql
	if fetch > 0 {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return nil, mapErr(err)
		}
		run = fmt.Sprintf("FETCH %d FROM dbmap_c", fetch)
	}
	start := time.Now()
	rows, err := tx.Query(ctx, run)
	if err != nil {
		return nil, mapErr(err)
	}
	tb, err := collectText(rows)
	if err != nil {
		return nil, err
	}
	tb.took = time.Since(start)
	return tb, nil
}

// collectText reads rows as text: the simple protocol sends every value in text format.
func collectText(rows pgx.Rows) (*table, error) {
	defer rows.Close()
	tb := &table{}
	for _, f := range rows.FieldDescriptions() {
		tb.cols = append(tb.cols, f.Name)
	}
	for rows.Next() {
		raw := rows.RawValues()
		row := make([]*string, len(raw))
		for i, v := range raw {
			if v != nil {
				s := string(v)
				row[i] = &s
			}
		}
		tb.rows = append(tb.rows, row)
	}
	return tb, mapErr(rows.Err())
}

func (p *pgxTransport) exec(ctx context.Context, s session, stmts []string, commit bool) ([]*engine.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout+30*time.Second)
	defer cancel()
	tx, err := p.begin(ctx, s)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // no-op after a commit
	var out []*engine.Result
	for i, st := range stmts {
		start := time.Now()
		rows, err := tx.Query(ctx, st)
		if err != nil {
			return out, stmtErr(mapErr(err), i, len(stmts))
		}
		tb, err := collectText(rows)
		if err != nil {
			return out, stmtErr(err, i, len(stmts))
		}
		res := textResult(tb, 0)
		res.Tag = rows.CommandTag().String()
		res.Took = time.Since(start)
		out = append(out, res)
	}
	if commit {
		if err := tx.Commit(ctx); err != nil {
			return out, mapErr(err)
		}
	}
	return out, nil
}

// stmtErr says which statement of several failed.
func stmtErr(err error, i, n int) error {
	if n == 1 || err == nil {
		return err
	}
	if e, ok := err.(*engine.Error); ok {
		e.Msg = fmt.Sprintf("statement %d of %d: %s", i+1, n, e.Msg)
		return e
	}
	return fmt.Errorf("statement %d of %d: %w", i+1, n, err)
}

// mapErr turns pgx errors into engine errors with a kind.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		e := &engine.Error{Kind: kindOf(pe.Code), Code: pe.Code, Msg: pe.Message, Detail: pe.Detail, Hint: pe.Hint, Position: int(pe.Position)}
		var ce *pgconn.ConnectError
		if errors.As(err, &ce) && e.Kind == engine.KindQuery {
			e.Kind = engine.KindRoute
		}
		return e
	}
	var ce *pgconn.ConnectError
	var ne net.Error
	if errors.As(err, &ce) || errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) && strings.Contains(err.Error(), "connect") {
		return &engine.Error{Kind: engine.KindRoute, Msg: err.Error()}
	}
	return err
}

func kindOf(code string) engine.Kind {
	switch {
	case code == "28P01" || code == "28000":
		return engine.KindAuth
	case code == "3D000":
		return engine.KindNoDB
	case code == "57014" || code == "55P03":
		return engine.KindTimeout
	case code == "42501":
		return engine.KindDenied
	case strings.HasPrefix(code, "08") || code == "57P01" || code == "57P03":
		return engine.KindRoute
	}
	return engine.KindQuery
}
