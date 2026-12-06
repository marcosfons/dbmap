// Package render prints results for a model to read: aligned columns, values cut to a width,
// a character budget per table, and a line saying what was left out and how to get it.
package render

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/marcosfons/dbmap/internal/engine"
)

// Format is how rows are printed.
type Format int

const (
	Table Format = iota
	Expanded
	JSON
	CSV
	TSV
)

// Opts sizes the output.
type Opts struct {
	Format Format
	Rows   int // rows shown; 0 all
	Width  int // characters of one cell; 0 never cut
	Budget int // characters of one table
}

// Machine is true for formats meant for pipes, which get every row and no notes on stdout.
func (o Opts) Machine() bool { return o.Format == JSON || o.Format == CSV || o.Format == TSV }

// Text is a value as one line of text.
func Text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "t"
		}
		return "f"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

// Cut shortens s to n characters with an ellipsis.
func Cut(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func isNum(v any) bool { _, ok := v.(json.Number); return ok }

// Result prints res to w.
func Result(w io.Writer, res *engine.Result, o Opts) {
	switch o.Format {
	case JSON:
		objs := make([]map[string]any, len(res.Rows))
		for i, r := range res.Rows {
			objs[i] = map[string]any{}
			for j, c := range res.Columns {
				objs[i][c] = r[j]
			}
		}
		b, _ := json.Marshal(objs)
		fmt.Fprintln(w, string(b))
		return
	case CSV:
		cw := csv.NewWriter(w)
		_ = cw.Write(res.Columns)
		for _, r := range res.Rows {
			rec := make([]string, len(r))
			for j, v := range r {
				rec[j] = Text(v)
			}
			_ = cw.Write(rec)
		}
		cw.Flush()
		return
	case TSV:
		for _, r := range res.Rows {
			rec := make([]string, len(r))
			for j, v := range r {
				rec[j] = strings.NewReplacer("\t", " ", "\n", " ").Replace(Text(v))
			}
			fmt.Fprintln(w, strings.Join(rec, "\t"))
		}
		return
	}
	if len(res.Rows) == 0 {
		if res.Tag != "" {
			fmt.Fprintln(w, res.Tag)
		} else {
			fmt.Fprintln(w, "(no rows)")
		}
		return
	}
	rows := res.Rows
	if o.Rows > 0 && len(rows) > o.Rows {
		rows = rows[:o.Rows]
	}
	used, printed := 0, 0
	out := func(s string) { used += len(s) + 1; fmt.Fprintln(w, s) }
	cell := func(v any) string { return Cut(flat(Text(v)), o.Width) }
	// One wide row reads better down than across.
	if o.Format == Expanded || (len(res.Rows) == 1 && len(res.Columns) > 6) {
		cw := 0
		for _, c := range res.Columns {
			cw = max(cw, utf8.RuneCountInString(c))
		}
		for i, r := range rows {
			if used > o.Budget {
				break
			}
			if len(rows) > 1 {
				out(fmt.Sprintf("-[ %d ]", i+1))
			}
			for j, c := range res.Columns {
				out(pad(c, cw) + " | " + cell(r[j]))
			}
			printed++
		}
	} else {
		cw := make([]int, len(res.Columns))
		for j, c := range res.Columns {
			cw[j] = utf8.RuneCountInString(c)
			for _, r := range rows {
				if j < len(r) {
					cw[j] = max(cw[j], utf8.RuneCountInString(cell(r[j])))
				}
			}
		}
		head := make([]string, len(cw))
		rule := make([]string, len(cw))
		for j, c := range res.Columns {
			head[j] = pad(c, cw[j])
			rule[j] = strings.Repeat("-", cw[j])
		}
		out(strings.TrimRight(strings.Join(head, " | "), " "))
		out(strings.Join(rule, "-+-"))
		for _, r := range rows {
			if used > o.Budget {
				break
			}
			line := make([]string, len(cw))
			for j := range cw {
				var v any
				if j < len(r) {
					v = r[j]
				}
				if isNum(v) {
					line[j] = lpad(cell(v), cw[j])
				} else {
					line[j] = pad(cell(v), cw[j])
				}
			}
			out(strings.TrimRight(strings.Join(line, " | "), " "))
			printed++
		}
	}
	switch {
	case printed < len(rows):
		fmt.Fprintf(w, "(%d of %d rows: the table reached %dk characters; fewer columns, -w 40 or -n)\n", printed, len(res.Rows), o.Budget/1000)
	case res.More || len(rows) < len(res.Rows):
		fmt.Fprintf(w, "(first %d rows; there are more: -n 500, a WHERE, or count(*) for the total)\n", len(rows))
	default:
		fmt.Fprintf(w, "(%d row%s)\n", len(rows), plural(len(rows)))
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func pad(s string, n int) string { return s + strings.Repeat(" ", max(0, n-utf8.RuneCountInString(s))) }
func lpad(s string, n int) string {
	return strings.Repeat(" ", max(0, n-utf8.RuneCountInString(s))) + s
}

// Size is a character count for the closing line: 840 chars, 3.1k chars.
func Size(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d chars", n)
	}
	return fmt.Sprintf("%.1fk chars", float64(n)/1000)
}

// Bytes formats a size.
func Bytes(b int64) string {
	switch {
	case b < 0:
		return "?"
	case b < 1024:
		return fmt.Sprintf("%d B", b)
	case b < 1<<20:
		return fmt.Sprintf("%d kB", b/1024)
	case b < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
}

// Count formats a row count: 950, 12k, 3.4M.
func Count(n int64) string {
	switch {
	case n < 0:
		return "?"
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1e6:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n < 1e9:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1fG", float64(n)/1e9)
}
