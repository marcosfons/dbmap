package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
)

var condition = regexp.MustCompile(`^\s*(>=|<=|!=|<>|=|>|<)\s*(.+?)\s*$`)

// wait reruns a query until its first value meets --until, changes (--change) or holds for
// --stable N checks, every --every, never longer than --timeout. Failures in a row up to
// --errors are retried (a dropped connection is not an answer). Only changes are printed.
func (s *session) wait(ctx context.Context, it item, w io.Writer) error {
	o := it.o
	conds := 0
	for _, set := range []bool{o.until != "", o.change, o.stable > 0} {
		if set {
			conds++
		}
	}
	if conds != 1 {
		return usagef(`wait needs one of --until "OP VALUE" (>= 10, = done), --change or --stable N`)
	}
	var op, want string
	if o.until != "" {
		m := condition.FindStringSubmatch(o.until)
		if m == nil {
			return usagef(`--until %q: write it as OP VALUE, like ">= 10" or "= done"`, o.until)
		}
		op, want = m[1], strings.Trim(m[2], `'"`)
	}
	timeout := o.timeout
	if timeout == 0 {
		timeout = 90 * time.Second // under the 2 minute default of an agent's tool call
	}
	t, err := s.target(it)
	if err != nil {
		return err
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	q := s.query(it, t, it.args[0])
	q.Limit, q.Timeout = 1, min(timeout, t.Timeout)
	start := time.Now()
	deadline := start.Add(timeout)
	var first, last string
	same, checks, failures := 0, 0, 0
	for {
		checks++
		res, err := c.Read(ctx, q)
		if err != nil {
			failures++
			if failures > o.errors || engine.KindOf(err) == engine.KindQuery {
				return fmt.Errorf("after %d checks: %w", checks, err)
			}
			fmt.Fprintf(w, "%s  check %d failed (%d of %d tolerated): %s\n", since(start), checks, failures, o.errors, oneLine(err.Error()))
		} else {
			failures = 0
			v := firstValue(res)
			if checks == 1 {
				first = v
			}
			if v != last || checks == 1 {
				fmt.Fprintf(w, "%s  %s\n", since(start), render.Cut(v, 200))
				same = 1
			} else {
				same++
			}
			last = v
			met := false
			switch {
			case o.until != "":
				met = compare(v, op, want)
			case o.change:
				met = v != first
			default:
				met = same >= o.stable
			}
			if met {
				fmt.Fprintf(w, "met after %s (%d checks)\n", since(start), checks)
				return nil
			}
		}
		if time.Now().Add(o.every).After(deadline) {
			return fmt.Errorf("not met within %s (%d checks); last value %s. --timeout longer (and the tool call's own timeout above it)", timeout, checks, render.Cut(last, 80))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(o.every):
		}
	}
}

func since(t time.Time) string { return "+" + time.Since(t).Truncate(time.Second).String() }

// firstValue is the first column of the first row, or the whole row when it has several columns.
func firstValue(res *engine.Result) string {
	if len(res.Rows) == 0 {
		return "(no rows)"
	}
	if len(res.Rows[0]) == 1 {
		return render.Text(res.Rows[0][0])
	}
	parts := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		parts[i] = c + "=" + render.Text(res.Rows[0][i])
	}
	return strings.Join(parts, " ")
}

// compare tests v OP want: numerically when both are numbers, as text otherwise.
func compare(v, op, want string) bool {
	a, errA := strconv.ParseFloat(v, 64)
	b, errB := strconv.ParseFloat(want, 64)
	if errA == nil && errB == nil {
		switch op {
		case ">=":
			return a >= b
		case "<=":
			return a <= b
		case ">":
			return a > b
		case "<":
			return a < b
		case "!=", "<>":
			return a != b
		}
		return a == b
	}
	switch op {
	case "!=", "<>":
		return v != want
	case "=":
		return v == want
	case ">=":
		return v >= want
	case "<=":
		return v <= want
	case ">":
		return v > want
	}
	return v < want
}

// delta runs a query, waits --after, runs it again and prints how each row's numbers moved,
// matching rows by their text columns. Rows that did not move are counted, not printed.
func (s *session) delta(ctx context.Context, it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		return err
	}
	q := s.query(it, t, it.args[0])
	q.Limit = 10000
	a, err := c.Read(ctx, q)
	if err != nil {
		return err
	}
	start := time.Now()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(it.o.after):
	}
	b, err := c.Read(ctx, q)
	if err != nil {
		return err
	}
	secs := time.Since(start).Seconds()
	isNum := make([]bool, len(b.Columns))
	for _, r := range b.Rows {
		for j, v := range r {
			if _, ok := v.(json.Number); ok {
				isNum[j] = true
			}
		}
	}
	key := func(r []any) string {
		var k []string
		for j, v := range r {
			if !isNum[j] {
				k = append(k, render.Text(v))
			}
		}
		return strings.Join(k, "\x00")
	}
	before := map[string][]any{}
	for _, r := range a.Rows {
		before[key(r)] = r
	}
	out := &engine.Result{}
	for j, col := range b.Columns {
		if isNum[j] {
			out.Columns = append(out.Columns, col, "+"+col, col+"/s")
		} else {
			out.Columns = append(out.Columns, col)
		}
	}
	type moved struct {
		row  []any
		size float64
	}
	var rows []moved
	still := 0
	for _, r := range b.Rows {
		prev := before[key(r)]
		var row []any
		size := 0.0
		for j, v := range r {
			if !isNum[j] {
				row = append(row, v)
				continue
			}
			now := num(v)
			d := now
			if prev != nil {
				d = now - num(prev[j])
			}
			if size == 0 {
				size = math.Abs(d)
			}
			row = append(row, v, json.Number(fmtNum(d)), json.Number(fmtNum(d/secs)))
		}
		if size == 0 && prev != nil {
			still++
			continue
		}
		rows = append(rows, moved{row, size})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].size > rows[j].size })
	for _, m := range rows {
		out.Rows = append(out.Rows, m.row)
	}
	fmt.Fprintf(w, "over %.0f s:\n", secs)
	render.Result(w, out, renderOpts(it.o))
	if still > 0 {
		fmt.Fprintf(w, "(%d %s did not move)\n", still, map[bool]string{true: "row", false: "rows"}[still == 1])
	}
	return nil
}

func num(v any) float64 {
	f, _ := strconv.ParseFloat(render.Text(v), 64)
	return f
}

func fmtNum(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', 2, 64)
}
