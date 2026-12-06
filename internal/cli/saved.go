package cli

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
)

// Saved queries are files in a database's `queries` folder: `dbmap NAME k=v` runs NAME.sql
// with psql's :'name' parameters. The leading comment is the query's help; lines like
// `-- default: days=30`, `-- timeout: 180s` and `-- role: app_api` set how it runs.

var savedName = regexp.MustCompile(`^[\w-]+(/[\w-]+)*$`)

// savedPath is the file of a saved query of db, or "" when there is none.
func (s *session) savedPath(db, name string) string {
	if db == "" {
		db = s.p.DefaultDB
	}
	d := s.p.DBs[db]
	if d == nil || d.Queries == "" || !savedName.MatchString(name) {
		return ""
	}
	path := filepath.Join(abs(s.p, d.Queries), name+".sql")
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return ""
	}
	return path
}

var paramWord = regexp.MustCompile(`^[A-Za-z_]\w*=`)

// header is what the leading comment of a saved query says.
type header struct {
	title    string
	help     []string
	defaults map[string]string
	timeout  time.Duration
	role     string
}

var metaLine = regexp.MustCompile(`^--\s*([a-z]+):\s*(.*)$`)

func readHeader(text string) header {
	h := header{defaults: map[string]string{}}
	for _, line := range strings.Split(text, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		if !strings.HasPrefix(l, "--") {
			break
		}
		if m := metaLine.FindStringSubmatch(l); m != nil {
			switch m[1] {
			case "title":
				h.title = m[2]
			case "default":
				for _, kv := range words(m[2]) {
					if k, v, ok := strings.Cut(kv, "="); ok {
						h.defaults[k] = v
					}
				}
			case "timeout":
				h.timeout, _ = parseDuration(m[2])
			case "role":
				h.role = m[2]
			}
			continue // other keys (chart, open, ...) belong to other tools
		}
		h.help = append(h.help, strings.TrimSpace(strings.TrimPrefix(l, "--")))
	}
	return h
}

// substitute fills psql's variables: :'name' a quoted literal, :"name" a quoted identifier,
// :name the value as written. Strings, quoted names, dollar quotes, comments and :: casts are
// left alone, as psql does. A quoted reference without a value is missing; a bare :name
// without one stays as written (it may be something else).
func substitute(text string, vals map[string]string) (out string, refs, missing []string) {
	var b strings.Builder
	seen := map[string]bool{}
	ref := func(name string) {
		if !seen[name] {
			seen[name] = true
			refs = append(refs, name)
		}
	}
	isIdent := func(c byte) bool {
		return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	upto := func(i int, end string) int {
		if j := strings.Index(text[i:], end); j >= 0 {
			return i + j + len(end)
		}
		return len(text)
	}
	for i := 0; i < len(text); {
		c := text[i]
		next := byte(0)
		if i+1 < len(text) {
			next = text[i+1]
		}
		switch {
		case c == '-' && next == '-':
			j := upto(i, "\n")
			b.WriteString(text[i:j])
			i = j
		case c == '/' && next == '*':
			j := upto(i+2, "*/")
			b.WriteString(text[i:j])
			i = j
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(text) {
				if text[j] == c {
					if j+1 < len(text) && text[j+1] == c {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteString(text[i:j])
			i = j
		case c == '$':
			if m := dollarTag.FindString(text[i:]); m != "" {
				j := upto(i+len(m), m)
				b.WriteString(text[i:j])
				i = j
				continue
			}
			b.WriteByte(c)
			i++
		case c == ':' && next == ':':
			b.WriteString("::")
			i += 2
		case c == ':' && (next == '\'' || next == '"'):
			j := i + 2
			for j < len(text) && isIdent(text[j]) {
				j++
			}
			if j < len(text) && text[j] == next && j > i+2 {
				name := text[i+2 : j]
				ref(name)
				v, ok := vals[name]
				switch {
				case !ok:
					missing = append(missing, name)
					b.WriteString(text[i : j+1])
				case next == '\'':
					b.WriteString("'" + strings.ReplaceAll(v, "'", "''") + "'")
				default:
					b.WriteString(`"` + strings.ReplaceAll(v, `"`, `""`) + `"`)
				}
				i = j + 1
				continue
			}
			b.WriteByte(c)
			i++
		case c == ':' && (next == '_' || next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z'):
			j := i + 1
			for j < len(text) && isIdent(text[j]) {
				j++
			}
			name := text[i+1 : j]
			if v, ok := vals[name]; ok {
				ref(name)
				b.WriteString(v)
			} else {
				b.WriteString(text[i:j])
			}
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), refs, missing
}

var dollarTag = regexp.MustCompile(`^\$[A-Za-z_]*\$`)

// saved runs a saved query: its params filled, its header's timeout and role applied, each of
// its statements as a query of the call.
func (s *session) saved(ctx context.Context, it item, r *result) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	name := it.args[0]
	path := s.savedPath(t.DB, name)
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("saved query %s: %w", name, err)
	}
	text := string(b)
	h := readHeader(text)
	vals := map[string]string{}
	for k, v := range h.defaults {
		vals[k] = v
	}
	for _, a := range it.args[1:] {
		k, v, ok := strings.Cut(a, "=")
		if !ok || !paramWord.MatchString(a) {
			return usagef("%s takes name=value words, not %q", name, a)
		}
		vals[k] = v
	}
	sql, refs, missing := substitute(text, vals)
	if len(missing) > 0 {
		return usagef("%s needs %s (dbmap queries %s)", name, strings.Join(dedupe(missing), "=... "), name)
	}
	for _, a := range it.args[1:] {
		k, _, _ := strings.Cut(a, "=")
		if !contains(refs, k) {
			return usagef("%s has no parameter %s (it takes: %s)", name, k, strings.Join(refs, ", "))
		}
	}
	run := it
	run.cmd = "sql"
	if run.o.timeout == 0 {
		run.o.timeout = h.timeout
	}
	if run.o.role == "" {
		run.o.role = h.role
	}
	sts, _ := engine.Parse(t.Engine, sql)
	if len(sts) <= 1 {
		run.args = []string{sql}
		return s.sql(ctx, run, r)
	}
	for k, st := range sts {
		if st.Kind != engine.Read && st.Kind != engine.Utility {
			run.args = []string{sql} // a write keeps its statements together, under the write rules
			return s.sql(ctx, run, r)
		}
		if k > 0 {
			r.out.WriteByte('\n')
		}
		run.args = []string{st.SQL}
		if err := s.sql(ctx, run, r); err != nil {
			return err
		}
	}
	return nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// queries lists the saved queries of every database (or of the one named), filtered by a
// pattern; a pattern that picks one query prints its whole help.
func (s *session) queries(it item, w io.Writer) error {
	pattern := strings.ToLower(strings.Join(it.args, " "))
	type entry struct{ db, name, line string }
	var found []entry
	var helpOf header
	dirs := 0
	for _, db := range s.p.DBNames() {
		d := s.p.DBs[db]
		if d.Queries == "" || (it.db != "" && it.db != db) {
			continue
		}
		dirs++
		root := abs(s.p, d.Queries)
		_ = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(path, ".sql") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			name := strings.TrimSuffix(filepath.ToSlash(rel), ".sql")
			b, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			h := readHeader(string(b))
			_, refs, _ := substitute(string(b), h.defaults)
			_, quoted, _ := substitute(string(b), nil)
			for _, q := range quoted {
				if !contains(refs, q) {
					refs = append(refs, q)
				}
			}
			var params []string
			for _, p := range refs {
				if v, ok := h.defaults[p]; ok {
					params = append(params, p+"="+v)
				} else {
					params = append(params, p+"=?")
				}
			}
			about := h.title
			if about == "" && len(h.help) > 0 {
				about = h.help[0]
			}
			line := strings.TrimSpace(name + " " + strings.Join(params, " "))
			if about != "" {
				line += " - " + cutText(about, 90)
			}
			if pattern == "" || strings.Contains(strings.ToLower(name+" "+about), pattern) {
				found = append(found, entry{db, name, line})
				helpOf = h
			}
			return nil
		})
	}
	if dirs == 0 {
		return fmt.Errorf("no saved queries: give a database queries = \"folder\" in dbmap.toml")
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].db < found[j].db })
	last := ""
	for _, e := range found {
		if e.db != last && len(s.p.DBs) > 1 {
			fmt.Fprintf(w, "@%s:\n", e.db)
			last = e.db
		}
		fmt.Fprintln(w, "  "+e.line)
	}
	switch {
	case len(found) == 0:
		fmt.Fprintf(w, "no saved query matches %q\n", pattern)
	case len(found) == 1 && pattern != "":
		help := helpOf.help
		if helpOf.title == "" && len(help) > 0 {
			help = help[1:] // its first line is already the summary
		}
		for _, l := range help {
			fmt.Fprintln(w, "  "+l)
		}
	default:
		fmt.Fprintf(w, "(%d saved queries; dbmap NAME k=v runs one, dbmap queries WORD filters)\n", len(found))
	}
	return nil
}

func cutText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// toFile writes every row of a result (and of a batch's further result sets) to the -o file,
// in the format its extension names (or -j/-c/-t), and leaves one line on the screen.
func (s *session) toFile(it item, res *engine.Result, r *result) error {
	path := s.outPath(it.o.out)
	o := render.Opts{Format: it.o.format, Budget: math.MaxInt} // a file has no screen to fit
	if o.Format == render.Table || o.Format == render.Expanded {
		switch strings.ToLower(filepath.Ext(path)) {
		case ".csv":
			o.Format = render.CSV
		case ".json":
			o.Format = render.JSON
		case ".tsv":
			o.Format = render.TSV
		}
	}
	var b strings.Builder
	rows := 0
	for i, set := range append([]*engine.Result{res}, res.Sets...) {
		if i > 0 {
			b.WriteString("\n")
		}
		render.Result(&b, set, o)
		rows += len(set.Rows)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return err
	}
	r.meta.rows = rows
	line := fmt.Sprintf("-- %d rows, %d columns (%s) → %s (%s)", rows, len(res.Columns), cutText(strings.Join(res.Columns, ", "), 80), path, render.Size(b.Len()))
	if res.More {
		line += "; stopped at the row cap: -n 0 for every row"
	}
	fmt.Fprintln(&r.out, line)
	return nil
}

// outPath gives each item of a call its own file: the second one writing to x.csv gets x-2.csv.
func (s *session) outPath(path string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outs == nil {
		s.outs = map[string]int{}
	}
	s.outs[path]++
	if n := s.outs[path]; n > 1 {
		ext := filepath.Ext(path)
		return fmt.Sprintf("%s-%d%s", strings.TrimSuffix(path, ext), n, ext)
	}
	return path
}
