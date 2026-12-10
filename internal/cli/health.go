package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
)

// health runs the engine's checks (or those of the areas named) side by side and prints the
// findings, worst first, each with the number that tripped it and the next command.
func (s *session) health(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	checks, _ := engine.Health(t.Engine)
	if len(checks) == 0 {
		return engine.Unsupported("health", t.Engine)
	}
	if len(it.args) > 0 {
		var picked []engine.Check
		for _, c := range checks {
			for _, a := range it.args {
				if a == c.Area || a == c.ID || a == c.Area+"/"+c.ID {
					picked = append(picked, c)
				}
			}
		}
		if len(picked) == 0 {
			return usagef("no health area or check %s (areas: %s)", strings.Join(it.args, ", "), strings.Join(areas(checks), ", "))
		}
		checks = picked
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	type outcome struct {
		rows [][]any
		err  error
	}
	got := make([]outcome, len(checks))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, ch := range checks {
		wg.Add(1)
		slots <- struct{}{}
		go func(i int, ch engine.Check) {
			defer func() { <-slots; wg.Done() }()
			res, err := c.Read(ctx, engine.Query{SQL: ch.SQL, Limit: 50, CellCap: 160, Timeout: 20 * time.Second})
			if err == nil {
				got[i].rows = res.Rows
			}
			got[i].err = err
		}(i, ch)
	}
	wg.Wait()

	var lines, clean, skipped, cannot, perDB []string
	for _, sev := range []string{"high", "warn", "info"} {
		for i, ch := range checks {
			for _, r := range got[i].rows {
				if len(r) < 4 || render.Text(r[0]) != sev {
					continue
				}
				obj := render.Text(r[1])
				line := fmt.Sprintf("%-4s %s/%s  %s  %s - %s", strings.ToUpper(sev), ch.Area, ch.ID, obj, render.Text(r[2]), render.Text(r[3]))
				if ch.Next != "" {
					next := strings.ReplaceAll(ch.Next, "{object}", obj)
					if t.Sub != "" { // the closer look runs where the finding is
						next = strings.Replace(next, "dbmap ", "dbmap -d "+t.Sub+" ", 1)
					}
					line += "  → " + next
				}
				lines = append(lines, line)
			}
		}
	}
	for i, ch := range checks {
		if ch.PerDB && got[i].err == nil {
			perDB = append(perDB, ch.ID)
		}
		switch {
		case got[i].err != nil:
			why := oneLine(got[i].err.Error())
			if ch.Needs != "" {
				why = "needs " + ch.Needs + ": " + why
			}
			skipped = append(skipped, ch.Area+"/"+ch.ID+" ("+render.Cut(why, 90)+")")
		case len(got[i].rows) == 0:
			clean = append(clean, ch.Area+"/"+ch.ID)
		case ch.Cannot != "":
			cannot = append(cannot, ch.ID+": "+ch.Cannot)
		}
	}
	fmt.Fprintf(w, "health of %s: %d checks, %d findings\n", t.ID(), len(checks), len(lines))
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	if len(clean) > 0 {
		fmt.Fprintf(w, "nothing found: %s\n", strings.Join(clean, ", "))
	}
	if len(skipped) > 0 {
		fmt.Fprintf(w, "not run: %s\n", strings.Join(skipped, "; "))
	}
	for _, c := range dedupe(cannot) {
		fmt.Fprintln(w, "cannot know: "+c)
	}
	if len(perDB) > 0 && t.Conn.Database != "" {
		fmt.Fprintf(w, "database %s only: %s (-d NAME for another)\n", t.Conn.Database, strings.Join(perDB, ", "))
	}
	return nil
}

func areas(checks []engine.Check) []string {
	var out []string
	for _, c := range checks {
		out = append(out, c.Area)
	}
	out = dedupe(out)
	sort.Strings(out)
	return out
}

// stats prints what the server counts about a table (partitions folded) or a function.
func (s *session) stats(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	_, sections := engine.Health(t.Engine)
	if sections == nil {
		return engine.Unsupported("stats", t.Engine)
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	name := it.args[0]
	shown := 0
	for _, sec := range sections(name) {
		res, err := c.Read(ctx, engine.Query{SQL: sec.SQL, Limit: 100, CellCap: 120, Timeout: 30 * time.Second})
		if err != nil {
			return err
		}
		if len(res.Rows) == 0 {
			continue
		}
		o := renderOpts(it.o)
		if len(res.Rows) == 1 && !o.Machine() {
			o.Format = render.Expanded
		}
		if shown > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "-- %s\n", sec.Title)
		render.Result(w, res, o)
		shown++
	}
	if shown == 0 {
		return fmt.Errorf("no table or function named %s on %s (dbmap find %s)", name, t.ID(), lastPart(name))
	}
	return nil
}

// bench runs variants of a read in turns, a round at a time, alternating which goes first,
// and compares what the server measured, and whether they return the same rows.
func (s *session) bench(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	for _, v := range it.args {
		sts, _ := engine.Parse(t.Engine, v)
		for _, st := range sts {
			if st.Kind != engine.Read && st.Kind != engine.Utility {
				return usagef("bench compares reads; %q writes", render.Cut(v, 60))
			}
		}
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	m, measured := c.(engine.Measurer)
	rounds := max(it.o.rounds, 1)
	runs := make([][]engine.Measure, len(it.args))
	for r := 0; r < rounds; r++ {
		for k := range it.args {
			i := k
			if r%2 == 1 {
				i = len(it.args) - 1 - k // the other order every second round: caches favour no one
			}
			q := s.query(it, t, it.args[i])
			var one engine.Measure
			if measured {
				if one, err = m.Measure(ctx, q); err != nil {
					return fmt.Errorf("variant %c: %w", 'A'+i, err)
				}
			} else {
				start := time.Now()
				res, err := c.Read(ctx, q)
				if err != nil {
					return fmt.Errorf("variant %c: %w", 'A'+i, err)
				}
				one = engine.Measure{Server: time.Since(start), Rows: float64(len(res.Rows))}
			}
			runs[i] = append(runs[i], one)
		}
	}
	fmt.Fprintf(w, "%d rounds on %s, alternating order; times as the server measured them%s\n", rounds, t.ID(), map[bool]string{true: "", false: " (wall time: this engine has no server measure)"}[measured])
	res := &engine.Result{Columns: []string{"variant", "median", "min", "max", "cpu", "reads", "rows"}}
	medians := make([]time.Duration, len(runs))
	for i, rs := range runs {
		ts := make([]time.Duration, len(rs))
		var cpu time.Duration
		for k, r := range rs {
			ts[k] = r.Server
			cpu += r.CPU
		}
		sort.Slice(ts, func(a, b int) bool { return ts[a] < ts[b] })
		medians[i] = ts[len(ts)/2]
		cpuText := "-"
		if cpu > 0 {
			cpuText = dur(cpu / time.Duration(len(rs)))
		}
		res.Rows = append(res.Rows, []any{string(rune('A' + i)), dur(medians[i]), dur(ts[0]), dur(ts[len(ts)-1]), cpuText, fmt.Sprintf("%.0f", rs[0].Reads), fmt.Sprintf("%.0f", rs[0].Rows)})
	}
	render.Result(w, res, render.Opts{Format: render.Table, Budget: 20000})
	best := 0
	for i := range medians {
		if medians[i] < medians[best] {
			best = i
		}
	}
	for i := range medians {
		if i != best && medians[best] > 0 {
			fmt.Fprintf(w, "%c is %.1fx faster than %c (median)\n", 'A'+best, float64(medians[i])/float64(medians[best]), 'A'+i)
		}
	}
	same, err := s.sameRows(ctx, c, it, it.args)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, same)
	for i, v := range it.args {
		fmt.Fprintf(w, "%c: %s\n", 'A'+i, render.Cut(strings.Join(strings.Fields(v), " "), 100))
	}
	return nil
}

// sameRows reads each variant once (up to 10k rows) and compares them as sets of rows.
func (s *session) sameRows(ctx context.Context, c engine.Conn, it item, variants []string) (string, error) {
	var sums []string
	var counts []int
	for _, v := range variants {
		res, err := c.Read(ctx, engine.Query{SQL: v, Limit: 10000, CellCap: 20000, Role: it.o.role, Settings: it.o.settings})
		if err != nil {
			return "", err
		}
		if res.More {
			return "rows not compared: a variant returns more than 10k rows", nil
		}
		lines := make([]string, len(res.Rows))
		for i, r := range res.Rows {
			cells := make([]string, len(r))
			for j, x := range r {
				cells[j] = render.Text(x)
			}
			lines[i] = strings.Join(cells, "\x1f")
		}
		sort.Strings(lines)
		h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
		sums = append(sums, fmt.Sprintf("%x", h[:8]))
		counts = append(counts, len(lines))
	}
	for i := 1; i < len(sums); i++ {
		if sums[i] != sums[0] {
			var c []string
			for k, n := range counts {
				c = append(c, fmt.Sprintf("%c %d", 'A'+k, n))
			}
			return "DIFFERENT rows (" + strings.Join(c, ", ") + "): the variants do not answer the same question", nil
		}
	}
	return fmt.Sprintf("same rows (%d, order ignored)", counts[0]), nil
}

func dur(d time.Duration) string {
	switch {
	case d >= time.Second:
		return fmt.Sprintf("%.2f s", d.Seconds())
	case d >= time.Millisecond:
		return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000)
	}
	return fmt.Sprintf("%d µs", d.Microseconds())
}
