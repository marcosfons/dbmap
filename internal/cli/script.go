package cli

import (
	"regexp"
	"sort"
	"strings"

	"github.com/marcosfons/dbmap/internal/engine"
)

// Commands and how they take their words.
var (
	commands = map[string]bool{"t": true, "c": true, "around": true, "find": true, "fn": true, "plan": true, "wait": true, "delta": true,
		"try": true, "mig": true, "where": true, "ping": true, "notes": true, "mean": true, "refresh": true, "h": true, "queries": true,
		"health": true, "stats": true, "bench": true, "learn": true, "server": true}
	noArgs  = map[string]bool{"mig": true, "where": true, "ping": true, "refresh": true}
	takeSQL = map[string]bool{"plan": true, "wait": true, "delta": true}
	perArg  = map[string]bool{"t": true, "around": true, "find": true, "fn": true, "stats": true}
)

// cursor is where the next item goes: which database, env and user, as env words set them.
type cursor struct{ db, env, user string }

// itemsFromWords turns command-line words into items. An env word (dev, prod), @db or db.env
// switches the target for what follows; SQL becomes one item per read statement (a write stays
// whole: one argument, one transaction); a command takes the words after it.
func (s *session) itemsFromWords(words []string, o opts, db, env, user string) ([]item, error) {
	at := cursor{db, env, user}
	var items []item
	var cur *item
	flush := func() {
		if cur == nil {
			return
		}
		if perArg[cur.cmd] && len(cur.args) > 1 {
			for _, a := range cur.args {
				one := *cur
				one.args = []string{a}
				items = append(items, one)
			}
		} else {
			items = append(items, *cur)
		}
		cur = nil
	}
	start := func(cmd string) { cur = &item{cmd: cmd, o: o, db: at.db, env: at.env, user: at.user} }
	for _, w := range words {
		switch {
		case cur != nil && cur.cmd == "saved" && paramWord.MatchString(w):
			cur.args = append(cur.args, w) // before SQL: "table=x" starts like TABLE x
			continue
		case cur != nil && (cur.cmd == "try" || cur.cmd == "bench" || cur.cmd == "learn"):
			cur.args = append(cur.args, w)
			continue
		case cur != nil && takeSQL[cur.cmd] && len(cur.args) == 0:
			cur.args = append(cur.args, w)
			flush()
			continue
		case cur != nil && cur.cmd == "mean" && len(cur.args) < 2:
			cur.args = append(cur.args, w)
			if len(cur.args) == 2 {
				flush()
			}
			continue
		}
		if next, ok := s.envWord(w, at); ok {
			flush()
			at = next
			continue
		}
		if engine.LooksLikeSQL(w) {
			flush()
			items = append(items, s.sqlItems(w, o, at)...)
			continue
		}
		if commands[w] {
			flush()
			start(w)
			if noArgs[w] {
				flush()
			}
			continue
		}
		if cur != nil && cur.cmd == "saved" {
			flush()
		}
		if cur != nil {
			cur.args = append(cur.args, w)
			continue
		}
		if s.savedPath(at.db, w) != "" {
			start("saved")
			cur.args = []string{w}
			continue
		}
		return nil, usagef("%q is not SQL, a command or an env of %s%s (dbmap help)", w, s.p.Name, suggest(w))
	}
	flush()
	for _, it := range items {
		if len(it.args) == 0 && !noArgs[it.cmd] && it.cmd != "notes" && it.cmd != "h" && it.cmd != "queries" && it.cmd != "health" && it.cmd != "server" {
			return nil, usagef("%s needs %s (dbmap help %s)", it.cmd, argName[it.cmd], it.cmd)
		}
	}
	return items, nil
}

var argName = map[string]string{"t": "a table", "c": "a table", "around": "a table or view", "find": "a pattern", "fn": "a function, view or trigger",
	"plan": "a statement", "wait": "a statement", "delta": "a statement", "try": "files or SQL", "mean": `NAME "meaning"`,
	"stats": "a table or function", "bench": "statements to compare", "learn": `"what was found, and how it was confirmed"`}

// suggest offers the commands closest to a mistyped word.
func suggest(w string) string {
	if len(w) < 2 {
		return ""
	}
	var best []string
	dist := 3
	for c := range commands {
		switch d := levenshtein(c, w); {
		case d < dist:
			best, dist = []string{c}, d
		case d == dist:
			best = append(best, c)
		}
	}
	if len(best) == 0 {
		return ""
	}
	sort.Strings(best)
	return "; did you mean " + strings.Join(best, " or ") + "?"
}

func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// envWord reads an env word: an env of the current database, @db, or db.env.
func (s *session) envWord(w string, at cursor) (cursor, bool) {
	if name, ok := strings.CutPrefix(w, "@"); ok && s.p.DBs[name] != nil {
		return cursor{db: name, user: at.user}, true
	}
	db := at.db
	if db == "" {
		db = s.p.DefaultDB
	}
	if d := s.p.DBs[db]; d != nil && d.Envs[w] != nil {
		return cursor{db: at.db, env: w, user: at.user}, true
	}
	if dbName, env, ok := strings.Cut(w, "."); ok {
		if d := s.p.DBs[dbName]; d != nil && d.Envs[env] != nil {
			return cursor{db: dbName, env: env, user: at.user}, true
		}
	}
	return at, false
}

func (s *session) engineOf(db string) string {
	if db == "" {
		db = s.p.DefaultDB
	}
	if d := s.p.DBs[db]; d != nil {
		return d.Engine
	}
	return ""
}

// sqlItems splits SQL with the engine's parser: each read is its own item; any write keeps the
// text whole, so it runs as one transaction.
func (s *session) sqlItems(text string, o opts, at cursor) []item {
	sts, _ := engine.Parse(s.engineOf(at.db), text)
	one := func(sql string) item {
		return item{cmd: "sql", args: []string{sql}, o: o, db: at.db, env: at.env, user: at.user}
	}
	for _, st := range sts {
		if st.Kind != engine.Read && st.Kind != engine.Utility {
			return []item{one(text)}
		}
	}
	items := make([]item, 0, len(sts))
	for _, st := range sts {
		items = append(items, one(st.SQL))
	}
	return items
}

var shellWords = regexp.MustCompile(`'([^']*)'|"([^"]*)"|(\S+)`)

// words splits one script line like a shell would for plain quoting.
func words(line string) []string {
	var out []string
	for _, m := range shellWords.FindAllStringSubmatch(line, -1) {
		switch {
		case m[1] != "" || strings.HasPrefix(m[0], "'"):
			out = append(out, m[1])
		case m[2] != "" || strings.HasPrefix(m[0], `"`):
			out = append(out, m[2])
		default:
			out = append(out, m[3])
		}
	}
	return out
}

// itemsFromScript reads a script: one command per line, SQL until a top-level ";". A line may
// start with env words and flags for itself; a line with only an env sets it for later lines.
func (s *session) itemsFromScript(text string, base opts) ([]item, error) {
	var items []item
	at := cursor{user: base.user}
	var buf strings.Builder
	var bufOpts opts
	var bufAt cursor
	bufCmd := "" // "", or plan/wait/delta whose SQL is being read
	emit := func() {
		sql := strings.TrimSpace(buf.String())
		buf.Reset()
		if sql == "" {
			return
		}
		if bufCmd == "" {
			items = append(items, s.sqlItems(sql, bufOpts, bufAt)...)
		} else {
			items = append(items, item{cmd: bufCmd, args: []string{strings.TrimRight(sql, "; \n")}, o: bufOpts, db: bufAt.db, env: bufAt.env, user: bufAt.user})
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if buf.Len() == 0 {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "--") && !isFlagLine(t) {
				continue
			}
			o, lineAt, rest, err := s.linePrefix(t, base, at)
			if err != nil {
				return nil, err
			}
			if rest == "" {
				at = lineAt // a line with only an env: it holds for the lines after
				continue
			}
			first := strings.Fields(rest)[0]
			quoted := false // plan/wait/delta with the statement in quotes: the line is whole, like a command line
			if takeSQL[first] {
				_, _, after, err := s.linePrefix(strings.TrimSpace(rest[len(first):]), o, lineAt)
				if err != nil {
					return nil, err
				}
				quoted = strings.HasPrefix(after, `"`) || strings.HasPrefix(after, "'")
			}
			switch {
			case takeSQL[first] && !quoted:
				o2, at2, sql, err := s.linePrefix(strings.TrimSpace(rest[len(first):]), o, lineAt)
				if err != nil {
					return nil, err
				}
				bufCmd, bufOpts, bufAt = first, o2, at2
				buf.WriteString(sql)
			case commands[first] || !engine.LooksLikeSQL(rest) && s.savedPath(lineAt.db, first) != "":
				if first == "try" {
					return nil, usagef("try takes files or one SQL argument, not a script line")
				}
				o2, ws, err := lineFlags(words(rest), o)
				if err != nil {
					return nil, err
				}
				more, err := s.itemsFromWords(ws, o2, lineAt.db, lineAt.env, lineAt.user)
				if err != nil {
					return nil, err
				}
				items = append(items, more...)
				continue
			default:
				bufCmd, bufOpts, bufAt = "", o, lineAt
				buf.WriteString(rest)
			}
		} else {
			buf.WriteString("\n" + line)
		}
		if _, rest := engine.SplitRest(buf.String()); strings.TrimSpace(engine.StripComments(rest)) == "" {
			emit()
		}
	}
	emit()
	return items, nil
}

// lineFlags takes the flags out of a command line's words wherever they stand, as the command
// line does: "fn NAME -g PATTERN", "wait \"SELECT ...\" --until \">= 10\"".
func lineFlags(ws []string, o opts) (opts, []string, error) {
	var rest []string
	for i := 0; i < len(ws); i++ {
		n, err := flag(&o, ws, i)
		if err != nil {
			return o, nil, err
		}
		if n == 0 {
			rest = append(rest, ws[i])
			continue
		}
		i += n - 1
	}
	return o, rest, nil
}

func isFlagLine(t string) bool {
	f := strings.Fields(t)[0]
	n, _ := flag(&opts{}, []string{f, "x"}, 0)
	return n > 0
}

// linePrefix reads the env words and flags at the start of a script line.
func (s *session) linePrefix(line string, base opts, at cursor) (opts, cursor, string, error) {
	o := base
	rest := line
	for rest != "" {
		ws := strings.Fields(rest)
		w := ws[0]
		if next, ok := s.envWord(w, at); ok {
			at = next
			rest = strings.TrimSpace(rest[len(w):])
			continue
		}
		pair := []string{w, ""}
		if len(ws) > 1 {
			pair[1] = strings.Trim(ws[1], `'"`)
		}
		n, err := flag(&o, pair, 0)
		if err != nil {
			return o, at, "", err
		}
		if n == 0 {
			break
		}
		rest = strings.TrimSpace(rest[len(w):])
		if n == 2 {
			rest = strings.TrimSpace(rest[len(ws[1]):])
		}
	}
	return o, at, rest, nil
}
