package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
	"github.com/marcosfons/dbmap/internal/route"
)

// lookupCatalog is the catalog for a lookup: verified against the database (a fingerprint), or
// the cache with its age when --offline or the database cannot be reached.
func (s *session) lookupCatalog(ctx context.Context, it item, t *config.Target) (*catalog.Catalog, string, error) {
	if it.o.offline {
		cat := catalog.Load(catalog.Path(config.CacheDir(), s.p.Name, t.DB+"."+t.Env))
		if cat == nil {
			return nil, "", fmt.Errorf("no cached catalog for %s yet (run once online)", t.ID())
		}
		return cat, "(offline: catalog cached " + cat.Age() + ")", nil
	}
	cat, err := s.catalog(ctx, t, true)
	if err != nil {
		return nil, "", err
	}
	if time.Since(cat.Fetched) > 2*time.Minute {
		return cat, "(database unreachable: catalog cached " + cat.Age() + ")", nil
	}
	return cat, "", nil
}

// describe answers t (a table whole, with what acts on it), c (columns, one line each) and
// around (everything that acts on it, whole). c takes several tables and, after a table, column
// names or patterns to show only those.
func (s *session) describe(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	cat, label, err := s.lookupCatalog(ctx, it, t)
	if err != nil {
		return err
	}
	meanings := s.meanings(t.DB)
	type want struct {
		t    *catalog.Table
		cols []string
	}
	var wants []want
	for _, a := range it.args {
		found := cat.Lookup(a)
		if len(found) == 0 && it.cmd == "c" && len(wants) > 0 {
			wants[len(wants)-1].cols = append(wants[len(wants)-1].cols, a)
			continue
		}
		if len(found) == 0 && it.cmd == "t" && !strings.Contains(a, ".") {
			if s.schemaTables(cat, a, meanings, w) {
				continue
			}
		}
		switch len(found) {
		case 0:
			like := cat.Like(a, 10)
			if len(like) == 1 {
				found = like
				fmt.Fprintf(w, "-- no %s; showing %s, the only table named like it\n", a, like[0].FullName())
			} else {
				names := make([]string, len(like))
				for i, tb := range like {
					names[i] = tb.FullName()
				}
				if len(names) == 0 {
					return fmt.Errorf("no table %s in %s (dbmap find %s)", a, t.ID(), lastPart(a))
				}
				return fmt.Errorf("no table %s in %s; named like it: %s", a, t.ID(), strings.Join(names, ", "))
			}
		case 1:
		default:
			names := make([]string, len(found))
			for i, tb := range found {
				names[i] = tb.FullName()
			}
			return fmt.Errorf("%s is in several schemas: %s", a, strings.Join(names, ", "))
		}
		wants = append(wants, want{t: found[0]})
	}
	for i, wt := range wants {
		if i > 0 {
			fmt.Fprintln(w)
		}
		switch it.cmd {
		case "around":
			if err := s.showAround(ctx, w, t, wt.t, meanings); err != nil {
				return err
			}
		case "t":
			showTable(w, wt.t, meanings, it.o.comments)
			if label == "" {
				s.showSurroundings(ctx, w, t, wt.t)
			}
		default:
			showColumns(w, wt.t, wt.cols, meanings, it.o.comments)
		}
	}
	if label != "" {
		fmt.Fprintln(w, label)
	}
	return nil
}

// schemaTables lists a schema's tables, one line each, when name is a schema.
func (s *session) schemaTables(cat *catalog.Catalog, schema string, meanings map[string]string, w io.Writer) bool {
	var tabs []*catalog.Table
	for _, tb := range cat.Tables {
		if strings.EqualFold(tb.Schema, schema) {
			tabs = append(tabs, tb)
		}
	}
	if len(tabs) == 0 {
		return false
	}
	for _, tb := range tabs {
		fmt.Fprintln(w, tableLine(tb, meanings))
	}
	fmt.Fprintf(w, "(%d relations in %s)\n", len(tabs), schema)
	return true
}

func tableLine(tb *catalog.Table, meanings map[string]string) string {
	about := firstNonEmpty(meanings[strings.ToLower(tb.FullName())], tb.Comment)
	parts := []string{tb.FullName()}
	if tb.Kind != "table" {
		parts = append(parts, tb.Kind)
	}
	if tb.Rows >= 0 && tb.Kind != "view" {
		parts = append(parts, "~"+render.Count(tb.Rows)+" rows")
	}
	if tb.Bytes > 0 {
		parts = append(parts, render.Bytes(tb.Bytes))
	}
	parts = append(parts, fmt.Sprintf("%d cols", len(tb.Columns)))
	line := strings.Join(parts, "  ")
	if about != "" {
		line += "  - " + render.Cut(oneLine(about), 100)
	}
	return line
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func comment(s string, whole bool) string {
	if whole {
		return oneLine(s)
	}
	return render.Cut(oneLine(s), 100)
}

func columnLine(tb *catalog.Table, c catalog.Column, meanings map[string]string, whole bool) string {
	line := c.Name + " " + c.Type
	if c.NotNull {
		line += " NOT NULL"
	}
	if c.Default != "" {
		line += " = " + render.Cut(c.Default, 40)
	}
	if fk := tb.FKOf(c.Name); fk != nil {
		line += " → " + fk.Ref
	}
	if m := meanings[strings.ToLower(tb.FullName()+"."+c.Name)]; m != "" {
		line += "  - " + comment(m, whole) + " [checked]"
	} else if c.Comment != "" {
		line += "  - " + comment(c.Comment, whole)
	}
	return line
}

func showColumns(w io.Writer, tb *catalog.Table, only []string, meanings map[string]string, whole bool) {
	fmt.Fprintln(w, tableLine(tb, meanings))
	shown := 0
	for _, c := range tb.Columns {
		if len(only) > 0 && !matchesAny(c.Name, only) {
			continue
		}
		fmt.Fprintln(w, "  "+columnLine(tb, c, meanings, whole))
		shown++
	}
	if len(only) > 0 && shown == 0 {
		fmt.Fprintf(w, "  (no column like %s; there are %d: dbmap c %s)\n", strings.Join(only, ", "), len(tb.Columns), tb.FullName())
	}
}

// matchesAny is true when name equals or contains one of the wanted words (case-insensitive).
func matchesAny(name string, wanted []string) bool {
	n := strings.ToLower(name)
	for _, w := range wanted {
		if strings.Contains(n, strings.ToLower(w)) {
			return true
		}
	}
	return false
}

func showTable(w io.Writer, tb *catalog.Table, meanings map[string]string, whole bool) {
	fmt.Fprintln(w, tableLine(tb, meanings))
	if tb.Comment != "" && whole {
		fmt.Fprintln(w, "  "+oneLine(tb.Comment))
	}
	for _, c := range tb.Columns {
		fmt.Fprintln(w, "  "+columnLine(tb, c, meanings, whole))
	}
	for _, ix := range tb.Indexes {
		fmt.Fprintln(w, "  index "+indexShort(ix))
	}
	for _, fk := range tb.FKs {
		if len(fk.Cols) > 1 {
			fmt.Fprintf(w, "  fk (%s) → %s (%s)\n", strings.Join(fk.Cols, ", "), fk.Ref, strings.Join(fk.RefCols, ", "))
		}
	}
	for _, ck := range tb.Checks {
		fmt.Fprintln(w, "  check "+render.Cut(ck, 200))
	}
}

var indexOn = regexp.MustCompile(`(?i) ON (?:ONLY )?\S+ (USING \w+ )?`)

// indexShort is "name btree (a, b) WHERE ..." without the CREATE INDEX ... ON table noise.
func indexShort(ix catalog.Index) string {
	def := ix.Def
	if loc := indexOn.FindStringIndex(def); loc != nil {
		def = strings.TrimSpace(strings.TrimPrefix(def[loc[0]:loc[1]], " ON ")) + " " + def[loc[1]:]
		def = def[strings.Index(def, " ")+1:]
	}
	tag := ""
	switch {
	case ix.Primary:
		tag = "PK "
	case ix.Unique:
		tag = "UNIQUE "
	}
	return ix.Name + " " + tag + render.Cut(def, 200)
}

// find lists tables and columns whose name matches a pattern (a regex, case-insensitive), from
// the catalog: verified first, so a fresh table is not missed.
func (s *session) find(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	cat, label, err := s.lookupCatalog(ctx, it, t)
	if err != nil {
		return err
	}
	re, err := regexp.Compile("(?i)" + it.args[0])
	if err != nil {
		return usagef("find %s: %v", it.args[0], err)
	}
	meanings := s.meanings(t.DB)
	var tables, cols []string
	for _, tb := range cat.Tables {
		if re.MatchString(tb.Name) || re.MatchString(tb.FullName()) {
			tables = append(tables, tableLine(tb, meanings))
		}
		for _, c := range tb.Columns {
			if re.MatchString(c.Name) {
				cols = append(cols, tb.FullName()+"."+columnLine(tb, c, meanings, false))
			}
		}
	}
	used := s.mentions(ctx, t, it.args[0], re)
	if len(tables)+len(cols)+len(used) == 0 {
		fmt.Fprintf(w, "nothing in %s named like %s (%d relations and the source of every function and view searched)\n", t.ID(), it.args[0], len(cat.Tables))
	}
	if len(tables) > 0 {
		fmt.Fprintf(w, "tables (%d):\n  %s\n", len(tables), strings.Join(first(tables, 40), "\n  "))
	}
	if len(cols) > 0 {
		fmt.Fprintf(w, "columns (%d):\n  %s\n", len(cols), strings.Join(first(cols, 60), "\n  "))
	}
	if len(used) > 0 {
		fmt.Fprintf(w, "functions, views, triggers and policies named like it or using it (%d):\n  %s\n", len(used), strings.Join(first(used, 30), "\n  "))
	}
	if len(tables) > 40 || len(cols) > 60 || len(used) > 30 {
		fmt.Fprintln(w, "(cut: a narrower pattern, like ^name$ or schema\\.name)")
	}
	if label != "" {
		fmt.Fprintln(w, label)
	}
	return nil
}

// mentions lists the functions, views, triggers and policies whose source matches, each with its first matching lines
// and their numbers, so a column's users are found without reading every body. An engine without
// the ability, or a failed search, adds nothing: find still answers from the catalog.
func (s *session) mentions(ctx context.Context, t *config.Target, pattern string, re *regexp.Regexp) []string {
	c, err := s.conn(ctx, t)
	if err != nil {
		return nil
	}
	m, ok := c.(engine.Mentioner)
	if !ok {
		return nil
	}
	found, err := m.Mentions(ctx, pattern)
	if err != nil {
		return nil
	}
	var out []string
	for _, f := range found {
		var hits []string
		for n, l := range strings.Split(f.Source, "\n") {
			if re.MatchString(l) {
				hits = append(hits, fmt.Sprintf("%d: %s", n+1, render.Cut(strings.TrimSpace(l), 120)))
			}
		}
		if len(hits) == 0 {
			hits = []string{"(named like it)"}
		}
		more := ""
		if len(hits) > 2 {
			more = fmt.Sprintf(" (+%d lines)", len(hits)-2)
		}
		out = append(out, fmt.Sprintf("%s %s  %s%s", f.Kind, f.Name, strings.Join(first(hits, 2), " | "), more))
	}
	if len(out) > 0 {
		out = append(out, "(dbmap fn NAME -g PATTERN shows every matching line of one)")
	}
	return out
}

// routine prints functions and views by name; -g keeps only the lines matching a pattern, with
// their line numbers.
func (s *session) routine(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	r, ok := c.(engine.Routines)
	if !ok {
		return engine.Unsupported("fn", t.Engine)
	}
	defs, err := r.Routine(ctx, it.args[0])
	if err != nil {
		return err
	}
	if len(defs) == 0 {
		return fmt.Errorf("no function, view or trigger %s in %s (dbmap find %s)", it.args[0], t.ID(), lastPart(it.args[0]))
	}
	var re *regexp.Regexp
	if it.o.grep != "" {
		if re, err = regexp.Compile("(?i)" + it.o.grep); err != nil {
			return usagef("-g %s: %v", it.o.grep, err)
		}
	}
	for i, d := range defs {
		if i > 0 {
			fmt.Fprintln(w)
		}
		if re == nil {
			fmt.Fprintln(w, strings.TrimRight(d, "\n"))
			continue
		}
		lines := strings.Split(d, "\n")
		fmt.Fprintln(w, "-- "+strings.TrimSpace(lines[0]))
		hits := 0
		for n, l := range lines {
			if re.MatchString(l) {
				fmt.Fprintf(w, "%4d  %s\n", n+1, strings.TrimRight(l, " "))
				hits++
			}
		}
		if hits == 0 {
			fmt.Fprintf(w, "  (no line matches %s)\n", it.o.grep)
		}
	}
	return nil
}

// where prints what dbmap resolved here: project, databases, envs and how each is reached.
func (s *session) where(w io.Writer) error {
	p := s.p
	fmt.Fprintf(w, "project %s  %s\n", p.Name, p.Root)
	fmt.Fprintf(w, "scope: %s\n", strings.Join(p.Scope, ", "))
	for _, name := range p.DBNames() {
		d := p.DBs[name]
		mark := ""
		if name == p.DefaultDB {
			mark = " (default)"
		}
		fmt.Fprintf(w, "db %s%s: %s", name, mark, d.Engine)
		if d.Notes != "" {
			fmt.Fprintf(w, ", notes %s", d.Notes)
		}
		if d.Migrations != "" {
			fmt.Fprintf(w, ", migrations %s", d.Migrations)
		}
		if d.NoDDL {
			fmt.Fprint(w, ", no DDL")
		}
		fmt.Fprintln(w)
		for _, en := range d.EnvNames() {
			e := d.Envs[en]
			var parts []string
			if en == d.DefaultEnv {
				parts = append(parts, "default")
			}
			if e.Prod {
				parts = append(parts, "PROD")
			}
			access := firstNonEmpty(e.Access, "read")
			parts = append(parts, access)
			switch {
			case e.Path != "":
				parts = append(parts, "file "+e.Path)
			case e.Exec != "" && len(e.SSH) > 0:
				parts = append(parts, "psql via ssh "+strings.Join(e.SSH, " -> "))
			case e.Exec != "":
				parts = append(parts, "local command")
			case len(e.SSH) > 0:
				parts = append(parts, "tunnel via "+strings.Join(e.SSH, " -> "))
			default:
				parts = append(parts, "direct")
			}
			if len(e.Needs) > 0 {
				parts = append(parts, "needs "+strings.Join(e.Needs, ", "))
			}
			if len(e.Users) > 0 {
				var us []string
				for u := range e.Users {
					us = append(us, u)
				}
				sort.Strings(us)
				parts = append(parts, "users "+strings.Join(us, ", "))
			}
			fmt.Fprintf(w, "  %s: %s\n", en, strings.Join(parts, ", "))
		}
		names := make([]string, 0, len(d.As))
		for n := range d.As {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			pr := d.As[n]
			call := n
			if len(pr.Params) > 0 {
				call += "=" + strings.ToUpper(strings.Join(pr.Params, ","))
			}
			var what []string
			if pr.User != "" {
				what = append(what, "user "+pr.User)
			}
			if pr.Role != "" {
				what = append(what, "role "+pr.Role)
			}
			if len(pr.Set) > 0 {
				keys := make([]string, 0, len(pr.Set))
				for k := range pr.Set {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				what = append(what, "sets "+strings.Join(keys, ", "))
			}
			if pr.About != "" {
				what = append([]string{pr.About}, what...)
			}
			fmt.Fprintf(w, "  --as %s: %s\n", call, strings.Join(what, "; "))
		}
	}
	return nil
}

// ping checks every env of the database (or the one named) at once: preconditions, route, login.
func (s *session) ping(ctx context.Context, it item, w io.Writer) error {
	db := it.db
	if db == "" {
		db = s.p.DefaultDB
	}
	d := s.p.DBs[db]
	if d == nil {
		return fmt.Errorf("name a database: %s", strings.Join(s.p.DBNames(), ", "))
	}
	envs := d.EnvNames()
	if it.env != "" {
		envs = []string{it.env}
	}
	lines := make([]string, len(envs))
	var wg sync.WaitGroup
	for i, en := range envs {
		wg.Add(1)
		go func(i int, en string) {
			defer wg.Done()
			t, err := s.p.Target(db, en, it.user)
			if err != nil {
				lines[i] = en + ": config: " + err.Error()
				return
			}
			start := time.Now()
			c, err := s.probe(ctx, t)
			if err == nil {
				_, err = c.Read(ctx, engine.Query{SQL: "SELECT 1", Limit: 1, CellCap: 10, Timeout: 10 * time.Second})
			}
			status := fmt.Sprintf("ok (%d ms)", time.Since(start).Milliseconds())
			if err != nil {
				if b, ok := err.(*route.Blocked); ok {
					status = "DOWN - " + b.What + " (fix: " + b.Fix + ")"
				} else {
					status = "ERROR - " + oneLine(err.Error())
				}
			}
			needs := route.Needs(ctx, t)
			if len(needs) > 0 {
				status += "; " + strings.Join(needs, "; ")
			}
			lines[i] = t.ID() + ": " + status
		}(i, en)
	}
	wg.Wait()
	fmt.Fprintln(w, strings.Join(lines, "\n"))
	return nil
}

// notes prints a database's notes file whole.
func (s *session) notes(it item, w io.Writer) error {
	db := firstNonEmpty(strings.Join(it.args, ""), it.db, s.p.DefaultDB)
	d := s.p.DBs[db]
	if d == nil {
		return fmt.Errorf("no database %q (%s)", db, strings.Join(s.p.DBNames(), ", "))
	}
	learned := s.findingsText(db, 0)
	if d.Notes == "" {
		if learned != "" {
			fmt.Fprint(w, learned)
			return nil
		}
		return fmt.Errorf("%s has no notes file (notes = \"notes/%s.md\" in its [db.%s]) and nothing learned (dbmap learn)", db, db, db)
	}
	b, err := os.ReadFile(abs(s.p, d.Notes))
	if err != nil {
		return err
	}
	fmt.Fprintln(w, strings.TrimSpace(string(b)))
	if learned != "" {
		fmt.Fprint(w, "\n"+learned)
	}
	return nil
}

// meaningsPath is the project's file of confirmed meanings.
func (s *session) meaningsPath() string {
	return abs(s.p, firstNonEmpty(s.p.Meanings, "meanings.tsv"))
}

// meanings maps "schema.table" and "schema.table.column" (lowercase) to what they mean, for db.
// File columns: db, name, meaning, checked date.
func (s *session) meanings(db string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(s.meaningsPath())
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		cols := strings.Split(sc.Text(), "\t")
		if len(cols) >= 3 && cols[0] == db {
			out[strings.ToLower(cols[1])] = cols[2]
		}
	}
	return out
}

// mean records what a table or column means, confirmed against real rows, with today's date.
func (s *session) mean(it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	name, text := it.args[0], oneLine(it.args[1])
	if strings.ContainsAny(text, "\t") {
		return usagef("a meaning cannot hold a tab")
	}
	line := strings.Join([]string{t.DB, name, text, time.Now().Format("2006-01-02")}, "\t")
	if err := config.AppendLine(s.meaningsPath(), []byte(line)); err != nil {
		return err
	}
	fmt.Fprintf(w, "recorded for %s: %s - %s\n", t.DB, name, text)
	return nil
}

// refresh rereads the catalog now.
func (s *session) refresh(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	cat, err := c.Catalog(ctx)
	if err != nil {
		return err
	}
	path := catalog.Path(config.CacheDir(), s.p.Name, t.DB+"."+t.Env)
	unlock, err := config.Lock(path)
	if err != nil {
		return err
	}
	defer unlock()
	s.save(path, cat)
	cols := 0
	for _, tb := range cat.Tables {
		cols += len(tb.Columns)
	}
	fmt.Fprintf(w, "%s: %d relations, %d columns\n", t.ID(), len(cat.Tables), cols)
	return nil
}

// migrations compares the migration table of the env with the project's migration files.
func (s *session) migrations(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	d := s.p.DBs[t.DB]
	if d.Migrations == "" || d.MigrationsTable == "" {
		return fmt.Errorf("%s declares no migrations (migrations = \"dir\" and migrations_table = \"schema.table\" in [db.%s])", t.DB, t.DB)
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	col := firstNonEmpty(d.MigrationsCol, "version")
	res, err := c.Read(ctx, engine.Query{SQL: fmt.Sprintf("SELECT %s FROM %s ORDER BY 1", col, d.MigrationsTable), Limit: 100000, CellCap: 200})
	if err != nil {
		return err
	}
	dir := abs(s.p, d.Migrations)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	applied := map[string]bool{}
	var versions []string
	for _, r := range res.Rows {
		v := render.Text(r[0])
		applied[v] = true
		versions = append(versions, v)
	}
	var pending []string
	matched := map[string]bool{}
	for _, f := range files {
		hit := false
		for v := range applied {
			if strings.HasPrefix(f, v) {
				hit, matched[v] = true, true
				break
			}
		}
		if !hit {
			pending = append(pending, f)
		}
	}
	fmt.Fprintf(w, "%s: %d applied, newest %s\n", t.ID(), len(versions), strings.Join(lastN(versions, 3), ", "))
	if len(pending) == 0 {
		fmt.Fprintf(w, "every file in %s is applied\n", d.Migrations)
	} else {
		fmt.Fprintf(w, "not applied (%d):\n  %s\n", len(pending), strings.Join(pending, "\n  "))
	}
	var orphan []string
	for _, v := range versions {
		if !matched[v] {
			orphan = append(orphan, v)
		}
	}
	if len(orphan) > 0 {
		fmt.Fprintf(w, "applied with no file here (%d): %s\n", len(orphan), strings.Join(lastN(orphan, 10), " "))
	}
	if note := gitBehind(dir); note != "" {
		fmt.Fprintln(w, note)
	}
	return nil
}

func lastN[T any](xs []T, n int) []T {
	if len(xs) > n {
		return xs[len(xs)-n:]
	}
	return xs
}

// gitBehind warns when the migrations folder's checkout is behind its upstream as of the last
// fetch: then "not applied" or "no file" may only mean "not pulled".
func gitBehind(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-list", "--count", "HEAD..@{u}").Output()
	if err != nil {
		return ""
	}
	n := strings.TrimSpace(string(out))
	if n == "0" {
		return ""
	}
	age := ""
	if top, err := exec.Command("git", "-C", dir, "rev-parse", "--git-dir").Output(); err == nil {
		gitDir := strings.TrimSpace(string(top))
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(dir, gitDir)
		}
		if st, err := os.Stat(filepath.Join(gitDir, "FETCH_HEAD")); err == nil {
			age = fmt.Sprintf(" (as of the fetch %s ago)", time.Since(st.ModTime()).Truncate(time.Minute))
		}
	}
	return fmt.Sprintf("warning: this checkout is %s commits behind its upstream%s: git pull before trusting the lists above", n, age)
}
