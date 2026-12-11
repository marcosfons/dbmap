// Package cli turns a command line (or a script on stdin) into items, runs them side by side,
// and prints each result in order. Its output is written for a model to read whole: sized,
// without noise, ending with its own length so nobody pipes it through head.
package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
	"github.com/marcosfons/dbmap/internal/route"
)

// Version is printed by `dbmap version`.
const Version = "0.3.2"

// Exit codes: an item failed, the call was wrong, a route is down (the person must act).
const (
	exitFailed  = 1
	exitUsage   = 2
	exitBlocked = 3
)

// opts are the flags of one item. Flags apply to the whole call; a script line may add its own.
type opts struct {
	format              render.Format
	rows, width         int
	rowsSet, widthSet   bool
	quiet               bool
	role                string
	settings            map[string]string
	timeout             time.Duration
	write, ddl, allRows bool
	analyze, summary    bool
	full, comments      bool
	offline, noFix      bool
	grep                string
	until               string
	change              bool
	stable              int
	every, after        time.Duration
	errors              int
	project, user       string
	database            string // -d: another database on the same server
	as                  string // --as NAME[=V,...]: a preset of login, role and settings
	out                 string // -o FILE: every row to the file, a summary on the screen
	rounds              int    // -r N: rounds of bench
}

func defaults() opts {
	return opts{rows: 50, width: 80, rounds: 5, stable: 0, every: 5 * time.Second, after: 10 * time.Second, errors: 3}
}

// usageError is a mistake in the call itself (exit 2).
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// flag reads the flag at args[i] into o: how many words it took, 0 when args[i] is not a flag.
// Only exact flags count, because SQL often starts with "--".
func flag(o *opts, args []string, i int) (int, error) {
	a := args[i]
	val := func() (string, error) {
		if i+1 >= len(args) || args[i+1] == "" {
			return "", usagef("%s needs a value", a)
		}
		return args[i+1], nil
	}
	dur := func(dst *time.Duration) (int, error) {
		v, err := val()
		if err != nil {
			return 0, err
		}
		d, err := parseDuration(v)
		if err != nil {
			return 0, usagef("%s %s: a time like 500ms, 30s or 5m", a, v)
		}
		*dst = d
		return 2, nil
	}
	num := func(dst *int) (int, error) {
		v, err := val()
		if err != nil {
			return 0, err
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0, usagef("%s takes a number", a)
		}
		*dst = n
		return 2, nil
	}
	str := func(dst *string) (int, error) {
		v, err := val()
		*dst = v
		return 2, err
	}
	switch a {
	case "-x":
		o.format = render.Expanded
	case "-j", "--json":
		o.format = render.JSON
	case "-c", "--csv":
		o.format = render.CSV
	case "-t", "--tsv":
		o.format = render.TSV
	case "-q":
		o.quiet = true
	case "-a":
		o.analyze = true
	case "-s":
		o.summary = true
	case "--full":
		o.full = true
	case "--comments":
		o.comments = true
	case "--write":
		o.write = true
	case "--ddl":
		o.ddl = true
	case "--all-rows":
		o.allRows = true
	case "--offline":
		o.offline = true
	case "--no-fix":
		o.noFix = true
	case "--change":
		o.change = true
	case "-n":
		o.rowsSet = true
		return num(&o.rows)
	case "-w":
		o.widthSet = true
		return num(&o.width)
	case "--stable":
		return num(&o.stable)
	case "--errors":
		return num(&o.errors)
	case "--timeout":
		return dur(&o.timeout)
	case "--every":
		return dur(&o.every)
	case "--after":
		return dur(&o.after)
	case "--until":
		return str(&o.until)
	case "-g":
		return str(&o.grep)
	case "--role":
		return str(&o.role)
	case "-P":
		return str(&o.project)
	case "-u":
		return str(&o.user)
	case "-d":
		return str(&o.database)
	case "--as":
		return str(&o.as)
	case "-o":
		return str(&o.out)
	case "-r":
		return num(&o.rounds)
	case "--set":
		v, err := val()
		if err != nil {
			return 0, err
		}
		k, value, ok := strings.Cut(v, "=")
		if !ok {
			return 0, usagef("--set takes name=value")
		}
		m := make(map[string]string, len(o.settings)+1)
		for kk, vv := range o.settings {
			m[kk] = vv
		}
		m[k] = value
		o.settings = m
		return 2, nil
	default:
		return 0, nil
	}
	return 1, nil
}

func parseDuration(s string) (time.Duration, error) {
	if n, err := strconv.Atoi(s); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	return time.ParseDuration(s)
}

// item is one thing a call does, on one target.
type item struct {
	cmd           string
	args          []string
	o             opts
	db, env, user string
}

// result is an item's output, kept until every item is done so they print in order.
type result struct {
	out     bytes.Buffer
	ok      bool
	blocked *route.Blocked
	meta    meta
}

// meta is what history records of an item besides its output.
type meta struct {
	rows    int
	errKind string
	took    time.Duration
}

// Main runs dbmap with the given arguments and returns the exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	code, err := run(ctx, args, stdin, stdout)
	if err != nil {
		var b *route.Blocked
		switch {
		case errors.As(err, &b):
			fmt.Fprintln(stdout, b.Error())
			return exitBlocked
		case errors.As(err, new(usageError)):
			fmt.Fprintln(stdout, "dbmap: "+err.Error())
			return exitUsage
		}
		fmt.Fprintln(stdout, "dbmap: "+err.Error())
		return exitUsage
	}
	return code
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) (int, error) {
	o := defaults()
	var words []string
	for i := 0; i < len(args); i++ {
		n, err := flag(&o, args, i)
		if err != nil {
			return 0, err
		}
		if n == 0 {
			words = append(words, args[i])
			continue
		}
		i += n - 1
	}
	for _, w := range words {
		if w == "-h" || w == "--help" {
			words = []string{"help"}
			break
		}
	}
	if o.project == "" {
		o.project = os.Getenv("DBMAP_PROJECT")
	}
	// Commands that need no project answer before one is looked for.
	if len(words) > 0 {
		switch words[0] {
		case "help":
			fmt.Fprint(stdout, help(words[1:]))
			return 0, nil
		case "prompt":
			fmt.Fprint(stdout, prompt)
			return 0, nil
		case "version":
			fmt.Fprintln(stdout, "dbmap "+Version)
			if st := readUpdate(); newer(st.Latest, Version) {
				fmt.Fprintf(stdout, "dbmap %s is out: dbmap update\n", st.Latest)
			}
			return 0, nil
		case "update":
			return update(ctx, words[1:], stdout)
		}
	}
	script := ""
	if len(words) == 0 {
		script = readStdin(stdin)
		if strings.TrimSpace(script) == "" {
			fmt.Fprint(stdout, help(nil))
			return 0, nil
		}
	}
	cwd, _ := os.Getwd()
	p, err := config.Find(cwd, o.project)
	if err != nil {
		return 0, err
	}
	s := newSession(p)
	defer s.close()
	if f, ok := stdout.(*os.File); ok {
		if st, err := f.Stat(); err == nil {
			s.terminal = st.Mode()&os.ModeCharDevice != 0
		}
	}
	var items []item
	if script != "" {
		items, err = s.itemsFromScript(script, o)
	} else {
		items, err = s.itemsFromWords(words, o, "", "", o.user)
		if err == nil && len(items) == 0 {
			// Only envs on the command line (dbmap prod <<'Q'): they hold for the script on stdin.
			if in := readStdin(stdin); strings.TrimSpace(in) != "" {
				items, err = s.itemsFromScript(strings.Join(words, " ")+"\n"+in, o)
			}
		}
	}
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return 0, usagef("nothing to run (dbmap help)")
	}
	return s.runItems(ctx, items, stdout), nil
}

// readStdin reads a script piped in. An open pipe that never sends (some runners) must not hang
// dbmap, so it gives up after a moment of silence before the first byte.
func readStdin(r io.Reader) string {
	if f, ok := r.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			return ""
		}
	}
	got := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		got <- b
	}()
	select {
	case b := <-got:
		return string(b)
	case <-time.After(1500 * time.Millisecond):
		return ""
	}
}

// runItems runs reads four at a time and each write alone, then prints every result in order.
func (s *session) runItems(ctx context.Context, items []item, stdout io.Writer) int {
	results := make([]*result, len(items))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for k, it := range items {
		results[k] = &result{ok: true}
		if s.alone(it) {
			wg.Wait()
			s.runOne(ctx, it, results[k])
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func(it item, r *result) {
			defer func() { <-slots; wg.Done() }()
			s.runOne(ctx, it, r)
		}(it, results[k])
	}
	wg.Wait()

	var out bytes.Buffer
	failed, blocked := 0, map[string]bool{}
	single := len(items) == 1
	machine := single && render.Opts{Format: items[0].o.format}.Machine()
	for k, it := range items {
		r := results[k]
		if !r.ok {
			failed++
		}
		if r.blocked != nil {
			if !blocked[r.blocked.Target] {
				blocked[r.blocked.Target] = true
				if !single {
					fmt.Fprintf(&out, "\n")
				}
				fmt.Fprintln(&out, r.blocked.Error())
			}
			continue
		}
		if !single && !it.o.quiet {
			if k > 0 {
				out.WriteByte('\n')
			}
			fmt.Fprintln(&out, "== "+s.label(it))
		}
		out.Write(r.out.Bytes())
	}
	if failed > 0 && !single && len(blocked) == 0 {
		fmt.Fprintf(&out, "(%d of %d items failed)\n", failed, len(items))
	}
	if notes := s.pendingNotes(); notes != "" && !machine {
		out.WriteString(notes)
	}
	if note := updateNote() + promptNote(s.p); note != "" && !machine {
		out.WriteString(note)
	}
	if !machine {
		fmt.Fprintf(&out, "(dbmap: %s, read it whole)\n", render.Size(out.Len()+30))
	}
	_, _ = stdout.Write(out.Bytes())
	s.saveHistory(items, results)
	switch {
	case len(blocked) > 0:
		return exitBlocked
	case failed > 0:
		return exitFailed
	}
	return 0
}

// alone is true for items that change data or measure time, which must not overlap others.
func (s *session) alone(it item) bool {
	switch it.cmd {
	case "try", "wait", "delta", "bench":
		return true
	case "sql":
		return it.o.write
	}
	return false
}

// label is the "== ..." header of an item in a call with several.
func (s *session) label(it item) string {
	what := it.cmd + " " + strings.Join(it.args, " ")
	if it.cmd == "saved" {
		what = strings.Join(it.args, " ")
	}
	if it.cmd == "sql" {
		what = it.args[0]
	}
	prefix := ""
	if dbCommands[it.cmd] && (it.env != "" || it.db != "" || it.o.database != "" || it.o.as != "") {
		t, err := s.target(it)
		if err == nil {
			prefix = t.ID() + ": "
		}
	}
	return render.Cut(strings.Join(strings.Fields(prefix+what), " "), 110)
}

// runOne runs an item, catching a blocked route and any error into its result.
func (s *session) runOne(ctx context.Context, it item, r *result) {
	start := time.Now()
	err := s.dispatch(ctx, it, r)
	r.meta.took = time.Since(start)
	if err == nil {
		return
	}
	r.ok = false
	var b *route.Blocked
	if !errors.As(err, &b) && engine.KindOf(err) == engine.KindRoute && dbCommands[it.cmd] {
		if t, terr := s.target(it); terr == nil {
			if down, _ := route.Preconditions(ctx, t, false); down != nil {
				b = down
			} else {
				b = route.Diagnose(ctx, t, err)
			}
		}
	}
	if b != nil {
		r.blocked = b
		r.meta.errKind = "route"
		return
	}
	r.meta.errKind = kindName(engine.KindOf(err))
	msg := strings.TrimSpace(err.Error())
	if !strings.HasPrefix(msg, "ERROR") {
		msg = "ERROR: " + msg
	}
	fmt.Fprintln(&r.out, msg)
}

func kindName(k engine.Kind) string {
	return [...]string{"query", "route", "auth", "nodb", "timeout", "denied", "setup"}[k]
}

// dbCommands reach a database; the others answer from the project and cache.
var dbCommands = map[string]bool{"sql": true, "saved": true, "health": true, "stats": true, "bench": true, "t": true, "c": true, "around": true, "find": true, "fn": true, "plan": true, "try": true,
	"wait": true, "delta": true, "mig": true, "ping": true, "refresh": true, "server": true}

func (s *session) dispatch(ctx context.Context, it item, r *result) error {
	w := &r.out
	switch it.cmd {
	case "sql":
		return s.sql(ctx, it, r)
	case "plan":
		return s.plan(ctx, it, w)
	case "try":
		return s.try(ctx, it, w)
	case "t", "c", "around":
		return s.describe(ctx, it, w)
	case "find":
		return s.find(ctx, it, w)
	case "fn":
		return s.routine(ctx, it, w)
	case "wait":
		return s.wait(ctx, it, w)
	case "delta":
		return s.delta(ctx, it, w)
	case "mig":
		return s.migrations(ctx, it, w)
	case "where":
		return s.where(w)
	case "ping":
		return s.ping(ctx, it, w)
	case "notes":
		return s.notes(it, w)
	case "mean":
		return s.mean(it, w)
	case "refresh":
		return s.refresh(ctx, it, w)
	case "h":
		return s.history(it, w)
	case "saved":
		return s.saved(ctx, it, r)
	case "learn":
		return s.learn(it, w)
	case "health":
		return s.health(ctx, it, w)
	case "server":
		return s.server(ctx, it, w)
	case "stats":
		return s.stats(ctx, it, w)
	case "bench":
		return s.bench(ctx, it, w)
	case "queries":
		return s.queries(it, w)
	}
	return usagef("unknown command %s", it.cmd)
}
