package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
)

// renderOpts sizes an item's output.
func renderOpts(o opts) render.Opts {
	r := render.Opts{Format: o.format, Rows: o.rows, Width: o.width, Budget: 20000}
	if r.Machine() {
		r.Rows, r.Width = 0, 0
	}
	return r
}

// query builds the engine query of an item: rows fetched and value width as the output needs.
func (s *session) query(it item, t *config.Target, sql string) engine.Query {
	q := engine.Query{SQL: sql, Limit: it.o.rows, Role: it.o.role, Settings: it.o.settings, Timeout: it.o.timeout}
	if a := t.Acting; a != nil { // the preset's role and settings; --role and --set win
		if q.Role == "" {
			q.Role = a.Role
		}
		q.Settings = make(map[string]string, len(a.Settings)+len(it.o.settings))
		for k, v := range a.Settings {
			q.Settings[k] = v
		}
		for k, v := range it.o.settings {
			q.Settings[k] = v
		}
	}
	machine := renderOpts(it.o).Machine() || it.o.out != ""
	switch {
	case machine && !it.o.rowsSet:
		q.Limit = 1000
	case q.Limit == 0:
		q.Limit = 100000
	}
	switch {
	case it.o.out != "" && !it.o.rowsSet:
		q.Limit, q.CellCap = 100000, 20000 // a file takes what a screen cannot
	case machine || it.o.width == 0:
		q.CellCap = 20000
	case it.o.format == render.Expanded:
		q.CellCap = max(it.o.width*4, 200)
	default:
		q.CellCap = max(it.o.width-12, 8) // room for the " …[2 MB]" the server adds
	}
	return q
}

func (s *session) sql(ctx context.Context, it item, r *result) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	text := it.args[0]
	sts, _ := engine.Parse(t.Engine, text)
	for _, st := range sts {
		if st.Kind != engine.Read && st.Kind != engine.Utility {
			return s.write(ctx, it, t, text, sts, &r.out, false)
		}
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	res, err := c.Read(ctx, s.query(it, t, text))
	if err != nil {
		fixed, notes, ferr := s.heal(ctx, it, t, c, text, err)
		if ferr != nil {
			return ferr
		}
		res = fixed
		for _, n := range notes {
			fmt.Fprintln(&r.out, "-- ran with "+n)
		}
	}
	if it.o.out != "" {
		return s.toFile(it, res, r)
	}
	render.Result(&r.out, res, renderOpts(it.o))
	r.meta.rows = len(res.Rows)
	for _, set := range res.Sets { // a batch's further result sets, in order
		r.out.WriteByte('\n')
		render.Result(&r.out, set, renderOpts(it.o))
		r.meta.rows += len(set.Rows)
	}
	if note := s.rlsNote(ctx, c, it, t, sts, res); note != "" {
		if renderOpts(it.o).Machine() {
			fmt.Fprintln(os.Stderr, note)
		} else {
			fmt.Fprintln(&r.out, note)
		}
	}
	if res.Took >= time.Second {
		note := fmt.Sprintf("-- %.1f s on %s; dbmap plan -a -s \"<it>\" shows where the time goes", res.Took.Seconds(), t.ID())
		if renderOpts(it.o).Machine() {
			fmt.Fprintln(os.Stderr, note)
		} else {
			fmt.Fprintln(&r.out, note)
		}
	}
	return nil
}

// rlsNote explains an empty answer that row-level security may have caused: on Postgres, when the
// query read nothing (no rows, or one row of zeros and nulls) from a table whose policies apply to
// the role it ran as. Without it an agent reads "0" as "there is none".
func (s *session) rlsNote(ctx context.Context, c engine.Conn, it item, t *config.Target, sts []engine.Statement, res *engine.Result) string {
	if t.Engine != "postgres" || len(sts) != 1 || len(res.Sets) > 0 || !emptyish(res) || len(sts[0].Tables) == 0 {
		return ""
	}
	var regs []string
	for _, n := range sts[0].Tables {
		name := n.Name
		if n.Qual != "" {
			name = n.Qual + "." + n.Name
		}
		regs = append(regs, "to_regclass("+sqlLit(name)+")")
	}
	q := s.query(it, t, `SELECT coalesce(string_agg(c.oid::regclass::text, ', '), '') || '|' || current_user FROM pg_class c
 WHERE c.oid IN (`+strings.Join(regs, ", ")+`) AND c.relrowsecurity
   AND NOT (SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user)`)
	q.Limit = 1
	got, err := c.Read(ctx, q)
	if err != nil || len(got.Rows) == 0 {
		return ""
	}
	tables, role, _ := strings.Cut(fmt.Sprint(got.Rows[0][0]), "|")
	if tables == "" {
		return ""
	}
	note := fmt.Sprintf("-- nothing found, and row-level security filters %s for %s: its policies may hide every row.", tables, role)
	if len(q.Settings) == 0 {
		note += " No session setting is set, which a policy that reads one treats as no access."
	}
	return note + " To tell \"none\" from \"hidden\": the same query as a login that bypasses RLS, or with what the policy reads (--set, or a preset with --as)."
}

// emptyish is no rows, or one row whose values are all zero, false or null (a count of nothing).
func emptyish(r *engine.Result) bool {
	if len(r.Rows) == 0 {
		return true
	}
	if len(r.Rows) > 1 {
		return false
	}
	for _, v := range r.Rows[0] {
		switch x := v.(type) {
		case nil:
		case bool:
			if x {
				return false
			}
		default:
			if s := fmt.Sprint(x); s != "0" && s != "0.0" && s != "" {
				return false
			}
		}
	}
	return true
}

func sqlLit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// write checks a write against the env and the flags, then runs it in one transaction:
// committed, or rolled back for try.
func (s *session) write(ctx context.Context, it item, t *config.Target, text string, sts []engine.Statement, w io.Writer, rollback bool) error {
	ddl := false
	for _, st := range sts {
		ddl = ddl || st.Kind == engine.DDL
	}
	if ddl && t.NoDDL {
		return fmt.Errorf("%s is a vendor-owned schema (no_ddl): schema changes are refused, even rolled back", t.DB)
	}
	if t.Prod && !t.AllowProdWrite {
		return fmt.Errorf("%s is production: writes are refused there (try it on another env; allow_prod_write in dbmap.toml lifts this)", t.ID())
	}
	if !rollback {
		if !it.o.write {
			return fmt.Errorf("a write: dbmap reads unless told otherwise. --write commits it (env with access = \"write\"); dbmap try \"<it>\" runs it and rolls back")
		}
		if t.ReadOnly {
			return fmt.Errorf("%s is read only (access = \"read\"); dbmap try runs a write there and rolls it back if the login may write", t.ID())
		}
		if ddl && !it.o.ddl {
			return fmt.Errorf("a schema change: --write --ddl to commit it (a migration is the lasting path)")
		}
		for _, st := range sts {
			if st.NoWhere && !it.o.allRows {
				return fmt.Errorf("no WHERE in %q: add one, or --all-rows if every row is meant", render.Cut(strings.Join(strings.Fields(st.SQL), " "), 80))
			}
		}
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	results, err := c.Write(ctx, s.query(it, t, text), rollback)
	for _, res := range results {
		if len(res.Rows) > 0 {
			render.Result(w, res, renderOpts(it.o))
		} else if res.Tag != "" {
			fmt.Fprintln(w, res.Tag)
		}
	}
	if err != nil {
		return err
	}
	if rollback {
		fmt.Fprintln(w, "(rolled back)")
	}
	return nil
}

// try runs files and SQL in one transaction that always rolls back. An error names the file and
// line of the statement that failed.
func (s *session) try(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	type origin struct {
		file string
		line int
	}
	var all []string
	var where []origin
	var sts []engine.Statement
	for _, a := range it.args {
		text, file := a, ""
		if b, err := os.ReadFile(a); err == nil {
			text, file = string(b), a
		}
		parsed, err := engine.Parse(t.Engine, text)
		if err != nil {
			return err
		}
		pos := 0
		for _, st := range parsed {
			i := strings.Index(text[pos:], st.SQL)
			line := 1 + strings.Count(text[:pos+max(i, 0)], "\n")
			if i >= 0 {
				pos += i + len(st.SQL)
			}
			all = append(all, st.SQL)
			where = append(where, origin{file, line})
			sts = append(sts, st)
		}
	}
	err = s.write(ctx, it, t, strings.Join(all, ";\n"), sts, w, true)
	var e *engine.Error
	if errors.As(err, &e) {
		if m := regexp.MustCompile(`^statement (\d+) of \d+: `).FindStringSubmatch(e.Msg); m != nil {
			n, _ := strconv.Atoi(m[1])
			if o := where[n-1]; o.file != "" {
				e.Msg = fmt.Sprintf("%s:%d: %s", o.file, o.line, strings.TrimPrefix(e.Msg, m[0]))
			}
		}
		return errors.New(errorText(e, ""))
	}
	return err
}

func (s *session) plan(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	p, ok := c.(engine.Planner)
	if !ok {
		return engine.Unsupported("plan", t.Engine)
	}
	lines, err := p.Plan(ctx, s.query(it, t, it.args[0]), engine.PlanOpts{Analyze: it.o.analyze, Summary: it.o.summary, Full: it.o.full})
	if err != nil {
		var e *engine.Error
		if errors.As(err, &e) {
			cat, _ := s.catalog(ctx, t, false)
			return errors.New(errorText(e, it.args[0]) + joinLines(hintsFor(t, s.query(it, t, it.args[0]).Role, cat, it.args[0], e)))
		}
		return err
	}
	fmt.Fprintln(w, strings.Join(lines, "\n"))
	return nil
}

// errorText is the engine's error as the server wrote it, with detail, hint and the line.
func errorText(e *engine.Error, sql string) string {
	var b bytes.Buffer
	b.WriteString("ERROR: " + e.Msg)
	if e.Detail != "" {
		b.WriteString("\nDETAIL: " + render.Cut(e.Detail, 300))
	}
	if e.Hint != "" {
		b.WriteString("\nHINT: " + e.Hint)
	}
	if e.Position > 0 && sql != "" {
		r := []rune(sql)
		if e.Position <= len(r) {
			before := string(r[:e.Position-1])
			line := strings.Count(before, "\n") + 1
			text := strings.Split(sql, "\n")[line-1]
			b.WriteString(fmt.Sprintf("\nLINE %d: %s", line, render.Cut(strings.TrimSpace(text), 160)))
		}
	}
	return b.String()
}

func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}
