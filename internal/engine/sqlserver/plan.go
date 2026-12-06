package sqlserver

import (
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/engine"
)

// Plan explains a statement from SQL Server's XML plan: the estimated one (SHOWPLAN_XML, the
// statement does not run) or, with Analyze, the actual one (STATISTICS XML: the statement runs
// in a transaction that is rolled back). Both need the SHOWPLAN permission in the database.
func (c *conn) Plan(ctx context.Context, q engine.Query, o engine.PlanOpts) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout(q))
	defer cancel()
	cn, err := c.session(ctx, q, 0)
	if err != nil {
		return nil, err
	}
	defer cn.Close()
	var plans []string
	if o.Analyze {
		plans, err = actualPlans(ctx, cn, q.SQL)
	} else {
		plans, err = estimatedPlans(ctx, cn, q.SQL)
	}
	if err != nil {
		return nil, err
	}
	if o.Full {
		return plans, nil
	}
	var out []string
	for _, p := range plans {
		lines, err := readPlan(p, o.Analyze, o.Summary)
		if err != nil {
			return nil, err
		}
		out = append(out, lines...)
	}
	return out, nil
}

func estimatedPlans(ctx context.Context, cn *sql.Conn, stmt string) ([]string, error) {
	if _, err := cn.ExecContext(ctx, "SET SHOWPLAN_XML ON"); err != nil {
		return nil, mapErr(err)
	}
	defer cn.ExecContext(context.WithoutCancel(ctx), "SET SHOWPLAN_XML OFF") //nolint:errcheck // the pool resets the session anyway
	rows, err := cn.QueryContext(ctx, stmt)
	if err != nil {
		return nil, mapErr(err)
	}
	return planColumns(rows)
}

func actualPlans(ctx context.Context, cn *sql.Conn, stmt string) ([]string, error) {
	tx, err := cn.BeginTx(ctx, nil)
	if err != nil {
		return nil, mapErr(err)
	}
	defer tx.Rollback() //nolint:errcheck // analyzing never keeps what the statement did
	if _, err := tx.ExecContext(ctx, "SET STATISTICS XML ON"); err != nil {
		return nil, mapErr(err)
	}
	rows, err := tx.QueryContext(ctx, stmt)
	if err != nil {
		return nil, mapErr(err)
	}
	return planColumns(rows)
}

// planColumns reads every result set and keeps the ones that are a showplan: the statement's
// own rows are read and dropped.
func planColumns(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var plans []string
	for {
		cols, err := rows.Columns()
		if err != nil {
			return nil, mapErr(err)
		}
		isPlan := len(cols) == 1 && strings.Contains(cols[0], "Showplan")
		for rows.Next() {
			if !isPlan {
				continue
			}
			var p string
			if err := rows.Scan(&p); err != nil {
				return nil, mapErr(err)
			}
			plans = append(plans, p)
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, mapErr(err)
	}
	if len(plans) == 0 {
		return nil, fmt.Errorf("the server gave no plan for this statement")
	}
	return plans, nil
}

// xnode is any XML element: showplans are deep and varied, so they are walked generically.
type xnode struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Nodes   []xnode    `xml:",any"`
}

func (n *xnode) attr(name string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func (n *xnode) num(name string) float64 {
	v, _ := strconv.ParseFloat(n.attr(name), 64)
	return v
}

// find gives the descendants named name, not looking inside another RelOp: what belongs to
// this operator, not to the operators under it.
func (n *xnode) find(name string, out *[]*xnode) {
	for i := range n.Nodes {
		c := &n.Nodes[i]
		if c.XMLName.Local == name {
			*out = append(*out, c)
			continue
		}
		if c.XMLName.Local != "RelOp" {
			c.find(name, out)
		}
	}
}

func (n *xnode) all(name string, out *[]*xnode) {
	for i := range n.Nodes {
		c := &n.Nodes[i]
		if c.XMLName.Local == name {
			*out = append(*out, c)
		}
		c.all(name, out)
	}
}

// op is one operator of the plan, ready to print.
type op struct {
	label             string
	estRows, cost     float64
	self              float64
	actRows, actMs    float64
	hasActual         bool
	depth             int
	warnings          []string
	estExec, actExecs float64
}

func readPlan(text string, analyze, summary bool) ([]string, error) {
	var root xnode
	if err := xml.Unmarshal([]byte(text), &root); err != nil {
		return nil, fmt.Errorf("reading the plan: %w", err)
	}
	var stmts []*xnode
	root.all("StmtSimple", &stmts)
	var out []string
	for i, st := range stmts {
		head := fmt.Sprintf("statement %d: %s, estimated cost %s, %s rows", i+1, strings.ToLower(st.attr("StatementType")), num(st.num("StatementSubTreeCost")), num(st.num("StatementEstRows")))
		var qps []*xnode
		st.find("QueryPlan", &qps)
		if len(qps) == 0 {
			out = append(out, head)
			continue
		}
		qp := qps[0]
		if dop := qp.attr("DegreeOfParallelism"); dop != "" && dop != "0" && dop != "1" {
			head += ", parallel DOP " + dop
		}
		var stats []*xnode
		qp.find("QueryTimeStats", &stats)
		if len(stats) > 0 {
			head += fmt.Sprintf("; ran %s (cpu %s)", ms(stats[0].num("ElapsedTime")), ms(stats[0].num("CpuTime")))
		}
		out = append(out, head)
		var ops []*op
		var tops []*xnode
		qp.find("RelOp", &tops)
		for _, r := range tops {
			walk(r, 0, &ops)
		}
		if summary {
			out = append(out, summarize(ops, analyze)...)
		} else {
			for _, o := range ops {
				out = append(out, o.line(analyze))
			}
		}
		out = append(out, planWarnings(qp)...)
		out = append(out, missingIndexes(qp)...)
	}
	return out, nil
}

func walk(r *xnode, depth int, out *[]*op) {
	o := &op{depth: depth, estRows: r.num("EstimateRows"), cost: r.num("EstimatedTotalSubtreeCost"),
		estExec: r.num("EstimateRebinds") + r.num("EstimateRewinds") + 1}
	o.label = r.attr("PhysicalOp")
	if l := r.attr("LogicalOp"); l != "" && l != o.label {
		o.label += " (" + l + ")"
	}
	var objs []*xnode
	r.find("Object", &objs)
	if len(objs) > 0 {
		obj := objs[0]
		name := strings.Trim(obj.attr("Schema"), "[]") + "." + strings.Trim(obj.attr("Table"), "[]")
		if ix := strings.Trim(obj.attr("Index"), "[]"); ix != "" {
			name += " using " + ix
		}
		o.label += " on " + strings.TrimPrefix(name, ".")
	}
	var counters []*xnode
	r.find("RunTimeCountersPerThread", &counters)
	for _, c := range counters {
		o.hasActual = true
		o.actRows += c.num("ActualRows")
		o.actExecs += c.num("ActualExecutions")
		o.actMs = math.Max(o.actMs, c.num("ActualElapsedms"))
	}
	var warns []*xnode
	r.find("Warnings", &warns)
	for _, w := range warns {
		for _, k := range w.Nodes {
			o.warnings = append(o.warnings, warningText(&k))
		}
	}
	*out = append(*out, o)
	var kids []*xnode
	r.find("RelOp", &kids)
	childCost := 0.0
	for _, k := range kids {
		childCost += k.num("EstimatedTotalSubtreeCost")
		walk(k, depth+1, out)
	}
	o.self = math.Max(o.cost-childCost, 0)
}

func (o *op) line(analyze bool) string {
	s := fmt.Sprintf("%s-> %s  est %s rows, cost %s", strings.Repeat("  ", o.depth), o.label, num(o.estRows*o.estExec), num(o.self))
	if analyze && o.hasActual {
		s += fmt.Sprintf("  actual %s rows, %s", num(o.actRows), ms(o.actMs))
		if est := o.estRows * o.estExec; misestimated(est, o.actRows) {
			s += "  [estimate off " + ratio(est, o.actRows) + "]"
		}
	}
	if len(o.warnings) > 0 {
		s += "  WARNING: " + strings.Join(o.warnings, "; ")
	}
	return s
}

// summarize keeps the operators that cost most, misestimates and warnings.
func summarize(ops []*op, analyze bool) []string {
	sorted := append([]*op(nil), ops...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].self > sorted[j].self })
	var out []string
	for i, o := range sorted {
		if i == 5 {
			break
		}
		c := *o
		c.depth = 0
		out = append(out, "hot: "+strings.TrimPrefix(c.line(analyze), "-> "))
	}
	for _, o := range ops {
		if analyze && o.hasActual && misestimated(o.estRows*o.estExec, o.actRows) {
			out = append(out, fmt.Sprintf("misestimate: %s est %s rows, actual %s", o.label, num(o.estRows*o.estExec), num(o.actRows)))
		}
	}
	return out
}

func planWarnings(qp *xnode) []string {
	var warns []*xnode
	qp.find("Warnings", &warns)
	var out []string
	for _, w := range warns {
		for _, k := range w.Nodes {
			out = append(out, "warning: "+warningText(&k))
		}
	}
	return out
}

func warningText(w *xnode) string {
	switch w.XMLName.Local {
	case "PlanAffectingConvert":
		return "an implicit conversion (" + w.attr("Expression") + ") affects " + strings.ToLower(w.attr("ConvertIssue"))
	case "SpillToTempDb":
		return "spills to tempdb"
	case "NoJoinPredicate":
		return "a join without a predicate"
	case "MemoryGrantWarning":
		return "memory grant: " + w.attr("GrantWarningKind")
	case "ColumnsWithNoStatistics":
		return "columns without statistics"
	}
	return w.XMLName.Local
}

// missingIndexes are SQL Server's own suggestions, written as a statement to review.
func missingIndexes(qp *xnode) []string {
	var groups []*xnode
	qp.all("MissingIndexGroup", &groups)
	var out []string
	for _, g := range groups {
		var ixs []*xnode
		g.all("MissingIndex", &ixs)
		for _, ix := range ixs {
			var eq, ineq, incl []string
			var cgs []*xnode
			ix.all("ColumnGroup", &cgs)
			for _, cg := range cgs {
				var cols []*xnode
				cg.all("Column", &cols)
				for _, c := range cols {
					name := c.attr("Name")
					switch cg.attr("Usage") {
					case "EQUALITY":
						eq = append(eq, name)
					case "INEQUALITY":
						ineq = append(ineq, name)
					default:
						incl = append(incl, name)
					}
				}
			}
			stmt := fmt.Sprintf("ON %s.%s (%s)", ix.attr("Schema"), ix.attr("Table"), strings.Join(append(eq, ineq...), ", "))
			if len(incl) > 0 {
				stmt += " INCLUDE (" + strings.Join(incl, ", ") + ")"
			}
			out = append(out, fmt.Sprintf("missing index (the server's estimate: %.0f%% less cost): CREATE INDEX ... %s", g.num("Impact"), stmt))
		}
	}
	return out
}

func misestimated(est, got float64) bool {
	lo, hi := math.Min(est, got), math.Max(est, got)
	return hi >= 100 && hi > 10*math.Max(lo, 1)
}

func ratio(est, got float64) string {
	if got > est {
		return fmt.Sprintf("%.0fx under", got/math.Max(est, 1))
	}
	return fmt.Sprintf("%.0fx over", est/math.Max(got, 1))
}

func num(v float64) string {
	switch {
	case v >= 1e6:
		return fmt.Sprintf("%.1fM", v/1e6)
	case v >= 1e4:
		return fmt.Sprintf("%.0fk", v/1e3)
	case v >= 1e3:
		return fmt.Sprintf("%.1fk", v/1e3)
	case v == math.Trunc(v):
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

func ms(v float64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.1f s", v/1000)
	}
	return fmt.Sprintf("%.0f ms", v)
}

// Measure runs a read once with STATISTICS XML (rolled back) and gives the server's elapsed and
// CPU time, the logical reads of every operator and the rows of the plan's root.
func (c *conn) Measure(ctx context.Context, q engine.Query) (engine.Measure, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout(q))
	defer cancel()
	cn, err := c.session(ctx, q, 0)
	if err != nil {
		return engine.Measure{}, err
	}
	defer cn.Close()
	plans, err := actualPlans(ctx, cn, q.SQL)
	if err != nil {
		return engine.Measure{}, err
	}
	var m engine.Measure
	for _, p := range plans {
		var root xnode
		if err := xml.Unmarshal([]byte(p), &root); err != nil {
			return m, fmt.Errorf("reading the plan: %w", err)
		}
		var stats, counters, qps []*xnode
		root.all("QueryTimeStats", &stats)
		for _, s := range stats {
			m.Server += time.Duration(s.num("ElapsedTime") * float64(time.Millisecond))
			m.CPU += time.Duration(s.num("CpuTime") * float64(time.Millisecond))
		}
		root.all("RunTimeCountersPerThread", &counters)
		for _, c := range counters {
			m.Reads += c.num("ActualLogicalReads")
		}
		root.all("QueryPlan", &qps)
		for _, qp := range qps {
			var tops []*xnode
			qp.find("RelOp", &tops)
			for _, r := range tops {
				var rc []*xnode
				r.find("RunTimeCountersPerThread", &rc)
				for _, c := range rc {
					m.Rows += c.num("ActualRows")
				}
			}
		}
	}
	return m, nil
}
