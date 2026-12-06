package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/engine"
)

// Plan explains a statement: compact (one line a node, partitions folded), a summary, or the
// server's full text. Analyzing a write runs it in a transaction that is rolled back.
func (c *conn) Plan(ctx context.Context, q engine.Query, o engine.PlanOpts) ([]string, error) {
	body := strings.TrimRight(strings.TrimSpace(q.SQL), "; \n\t")
	write := false
	if sts, err := parse(body); err == nil && len(sts) == 1 {
		write = sts[0].Kind == engine.Write || sts[0].Kind == engine.DDL
	}
	if write && o.Analyze && c.t.ReadOnly {
		return nil, fmt.Errorf("plan -a of a write runs it: %s is read only (the plan without -a does not run it)", c.t.ID())
	}
	opts := []string{"FORMAT JSON"}
	if o.Full {
		opts = []string{"VERBOSE", "SETTINGS", "FORMAT TEXT"}
	}
	if o.Analyze {
		opts = append([]string{"ANALYZE", "BUFFERS"}, opts...)
	}
	sql := "EXPLAIN (" + strings.Join(opts, ", ") + ") " + body
	var text []string
	if write {
		s, err := c.session(q, false)
		if err != nil {
			return nil, err
		}
		res, err := c.tr.exec(ctx, s, []string{sql}, false)
		if err != nil {
			return nil, err
		}
		for _, r := range res {
			for _, row := range r.Rows {
				text = append(text, fmt.Sprint(row[0]))
			}
			if len(r.Rows) == 0 && r.Tag != "" { // psql prints the plan as its output
				text = append(text, r.Tag)
			}
		}
	} else {
		s, err := c.session(q, true)
		if err != nil {
			return nil, err
		}
		tb, err := c.tr.query(ctx, s, sql, 0)
		if err != nil {
			return nil, err
		}
		for _, r := range tb.rows {
			if r[0] != nil {
				text = append(text, *r[0])
			}
		}
	}
	if o.Full {
		return text, nil
	}
	var plans []struct {
		Plan      node    `json:"Plan"`
		Planning  float64 `json:"Planning Time"`
		Execution float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal([]byte(strings.Join(text, "\n")), &plans); err != nil || len(plans) == 0 {
		return nil, fmt.Errorf("reading the plan: %v", err)
	}
	p := plans[0]
	if o.Summary {
		return summary(&p.Plan, p.Planning, p.Execution, o.Analyze), nil
	}
	var out []string
	tree(&p.Plan, 0, o.Analyze, total(&p.Plan), &out)
	if o.Analyze {
		out = append(out, fmt.Sprintf("planning %s, execution %s", ms(p.Planning), ms(p.Execution)))
	}
	return out, nil
}

type node struct {
	Type       string   `json:"Node Type"`
	Relation   string   `json:"Relation Name"`
	Schema     string   `json:"Schema"`
	Alias      string   `json:"Alias"`
	Index      string   `json:"Index Name"`
	Join       string   `json:"Join Type"`
	Strategy   string   `json:"Strategy"`
	Cost       float64  `json:"Total Cost"`
	PlanRows   float64  `json:"Plan Rows"`
	Rows       float64  `json:"Actual Rows"`
	Loops      float64  `json:"Actual Loops"`
	Time       float64  `json:"Actual Total Time"`
	Filter     string   `json:"Filter"`
	Removed    float64  `json:"Rows Removed by Filter"`
	IndexCond  string   `json:"Index Cond"`
	HashCond   string   `json:"Hash Cond"`
	JoinFilter string   `json:"Join Filter"`
	SortKey    []string `json:"Sort Key"`
	SortSpace  string   `json:"Sort Space Type"`
	HashBatch  float64  `json:"Hash Batches"`
	HeapFetch  float64  `json:"Heap Fetches"`
	Hit        float64  `json:"Shared Hit Blocks"`
	Read       float64  `json:"Shared Read Blocks"`
	TempWrite  float64  `json:"Temp Written Blocks"`
	Subplans   int      `json:"Subplans Removed"`
	Plans      []*node  `json:"Plans"`
}

func (n *node) totalMs() float64 { return n.Time * max(n.Loops, 1) }

// self is the time spent in the node itself, without its children.
func (n *node) self() float64 {
	t := n.totalMs()
	for _, k := range n.Plans {
		t -= k.totalMs()
	}
	return max(t, 0)
}

func total(n *node) float64 { return n.totalMs() }

func (n *node) label() string {
	s := n.Type
	if n.Join != "" && strings.Contains(n.Type, "Join") || n.Type == "Nested Loop" && n.Join != "" {
		s = n.Join + " " + s
	}
	if n.Strategy != "" && n.Type == "Aggregate" {
		s = n.Strategy + " " + s
	}
	if n.Index != "" {
		s += " using " + n.Index
	}
	if n.Relation != "" {
		s += " on " + n.Relation
		if n.Alias != "" && n.Alias != n.Relation {
			s += " " + n.Alias
		}
	}
	return s
}

func (n *node) line(analyze bool, all float64) string {
	parts := []string{n.label()}
	if analyze {
		rows := n.Rows * max(n.Loops, 1)
		r := "rows " + num(rows)
		if est := n.PlanRows * max(n.Loops, 1); misestimated(est, rows) {
			r += " (est " + num(est) + ")"
		}
		parts = append(parts, r)
		if all > 0 {
			parts = append(parts, fmt.Sprintf("%s %d%%", ms(n.self()), int(100*n.self()/all)))
		}
		if n.Loops > 1 {
			parts = append(parts, "loops "+num(n.Loops))
		}
	} else {
		parts = append(parts, "rows ~"+num(n.PlanRows), fmt.Sprintf("cost %.0f", n.Cost))
	}
	for _, c := range []struct{ k, v string }{{"cond", n.IndexCond}, {"hash", n.HashCond}, {"join", n.JoinFilter}, {"filter", n.Filter}} {
		if c.v != "" {
			parts = append(parts, c.k+": "+cut(c.v, 120))
		}
	}
	if n.Removed > 0 {
		parts = append(parts, "removed "+num(n.Removed*max(n.Loops, 1)))
	}
	if len(n.SortKey) > 0 {
		parts = append(parts, "by "+cut(strings.Join(n.SortKey, ", "), 80))
	}
	if n.SortSpace == "Disk" || n.HashBatch > 1 || n.TempWrite > 0 {
		parts = append(parts, "SPILLS TO DISK")
	}
	if n.Subplans > 0 {
		parts = append(parts, fmt.Sprintf("%d partitions pruned", n.Subplans))
	}
	return strings.Join(parts, "  ")
}

// tree writes one line a node. Many children of one Append (partitions) are folded into a
// count, with the two slowest shown.
func tree(n *node, depth int, analyze bool, all float64, out *[]string) {
	*out = append(*out, strings.Repeat("  ", depth)+n.line(analyze, all))
	kids := n.Plans
	if (n.Type == "Append" || n.Type == "Merge Append") && len(kids) > 4 {
		types := map[string]int{}
		for _, k := range kids {
			types[k.Type]++
		}
		var desc []string
		for t, c := range types {
			desc = append(desc, fmt.Sprintf("%s x%d", t, c))
		}
		sort.Strings(desc)
		*out = append(*out, strings.Repeat("  ", depth+1)+fmt.Sprintf("%d children (%s); the slowest:", len(kids), strings.Join(desc, ", ")))
		sorted := append([]*node(nil), kids...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].totalMs()+sorted[i].Cost > sorted[j].totalMs()+sorted[j].Cost })
		kids = sorted[:2]
	}
	for _, k := range kids {
		tree(k, depth+1, analyze, all, out)
	}
}

func flatten(n *node, out *[]*node) {
	*out = append(*out, n)
	for _, k := range n.Plans {
		flatten(k, out)
	}
}

// summary is the plan in a few lines: time, rows, buffers, the hottest nodes and what looks wrong.
func summary(root *node, planning, execution float64, analyze bool) []string {
	var all []*node
	flatten(root, &all)
	var out []string
	if analyze {
		out = append(out, fmt.Sprintf("execution %s, planning %s, rows %s, buffers hit %s read %s",
			ms(execution), ms(planning), num(root.Rows), blocks(root.Hit), blocks(root.Read)))
		hot := append([]*node(nil), all...)
		sort.Slice(hot, func(i, j int) bool { return hot[i].self() > hot[j].self() })
		for _, n := range hot[:min(3, len(hot))] {
			if n.self() > 0 {
				out = append(out, "hot: "+n.line(true, root.totalMs()))
			}
		}
	} else {
		out = append(out, fmt.Sprintf("estimated cost %.0f, rows ~%s (not run; -a runs it)", root.Cost, num(root.PlanRows)))
	}
	for _, n := range all {
		rows := n.Rows * max(n.Loops, 1)
		removed := n.Removed * max(n.Loops, 1)
		switch {
		case n.Type == "Seq Scan" && analyze && removed > 10000 && removed > 9*rows:
			out = append(out, fmt.Sprintf("warn: %s reads %s rows to keep %s: an index on the filter?", n.label(), num(rows+removed), num(rows)))
		case n.Type == "Seq Scan" && !analyze && n.PlanRows > 100000:
			out = append(out, fmt.Sprintf("warn: %s scans ~%s rows", n.label(), num(n.PlanRows)))
		}
		if analyze && misestimated(n.PlanRows*max(n.Loops, 1), rows) && rows+n.PlanRows > 1000 {
			out = append(out, fmt.Sprintf("warn: %s estimated %s rows, got %s: stale statistics (ANALYZE) or correlated filters", n.label(), num(n.PlanRows*max(n.Loops, 1)), num(rows)))
		}
		if n.SortSpace == "Disk" || n.HashBatch > 1 || n.TempWrite > 0 {
			out = append(out, fmt.Sprintf("warn: %s spills to disk (%s temp): work_mem or fewer rows", n.label(), blocks(n.TempWrite)))
		}
		if n.HeapFetch > 1000 && strings.HasPrefix(n.Type, "Index Only") {
			out = append(out, fmt.Sprintf("warn: %s fetched %s heap pages: the visibility map is stale (VACUUM)", n.label(), num(n.HeapFetch)))
		}
		if (n.Type == "Append" || n.Type == "Merge Append") && len(n.Plans) > 4 && n.Subplans == 0 {
			out = append(out, fmt.Sprintf("warn: %s reads all %d partitions: no pruning", n.label(), len(n.Plans)))
		}
	}
	return out
}

func misestimated(est, got float64) bool {
	lo, hi := min(est, got), max(est, got)
	return hi > 100 && hi > 10*max(lo, 1)
}

func ms(v float64) string {
	switch {
	case v < 1:
		return fmt.Sprintf("%.2f ms", v)
	case v < 1000:
		return fmt.Sprintf("%.0f ms", v)
	}
	return fmt.Sprintf("%.1f s", v/1000)
}

func num(v float64) string {
	switch {
	case v < 1000:
		return fmt.Sprintf("%.0f", v)
	case v < 1e6:
		return fmt.Sprintf("%.1fk", v/1e3)
	case v < 1e9:
		return fmt.Sprintf("%.1fM", v/1e6)
	}
	return fmt.Sprintf("%.1fG", v/1e9)
}

func blocks(b float64) string {
	bytes := b * 8192
	switch {
	case bytes < 1<<20:
		return fmt.Sprintf("%.0f kB", bytes/1024)
	case bytes < 1<<30:
		return fmt.Sprintf("%.1f MB", bytes/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", bytes/(1<<30))
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// Measure runs a read once under EXPLAIN ANALYZE (in a read-only transaction, rolled back) and
// gives the server's execution time, the buffers it touched and the rows it returned.
func (c *conn) Measure(ctx context.Context, q engine.Query) (engine.Measure, error) {
	body := strings.TrimRight(strings.TrimSpace(q.SQL), "; \n\t")
	s, err := c.session(q, true)
	if err != nil {
		return engine.Measure{}, err
	}
	tb, err := c.tr.query(ctx, s, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+body, 0)
	if err != nil {
		return engine.Measure{}, err
	}
	var text []string
	for _, r := range tb.rows {
		if r[0] != nil {
			text = append(text, *r[0])
		}
	}
	var plans []struct {
		Plan      node    `json:"Plan"`
		Planning  float64 `json:"Planning Time"`
		Execution float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal([]byte(strings.Join(text, "\n")), &plans); err != nil || len(plans) == 0 {
		return engine.Measure{}, fmt.Errorf("reading the plan: %v", err)
	}
	p := plans[0]
	return engine.Measure{
		Server: time.Duration((p.Planning + p.Execution) * float64(time.Millisecond)),
		Reads:  p.Plan.Hit + p.Plan.Read,
		Rows:   p.Plan.Rows * max(p.Plan.Loops, 1),
	}, nil
}
