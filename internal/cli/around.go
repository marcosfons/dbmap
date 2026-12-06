package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/render"
)

var errNoAround = errors.New("no around")

// surroundings reads what acts on a relation; errNoAround when the engine cannot tell.
func (s *session) surroundings(ctx context.Context, t *config.Target, tb *catalog.Table) (*engine.Around, error) {
	c, err := s.conn(ctx, t)
	if err != nil {
		return nil, err
	}
	sr, ok := c.(engine.Surrounder)
	if !ok {
		return nil, errNoAround
	}
	return sr.Around(ctx, tb.Schema, tb.Name)
}

var (
	// bookName is a trigger or function named for bookkeeping: audit trails, history, change
	// logs, timestamps (moddatetime is the contrib function for updated_at).
	bookName = regexp.MustCompile(`(?i)(^|[_.])(audit|audits|auditing|history|hist|log|logs|changelog|journal|touch|timestamps?|stamp|modified|versioning|moddatetime|updated_at|update_timestamp|set_timestamp)($|[_(])`)
	// bookCol is a column a trigger stamps without the table's logic: ids, versions, who and when.
	bookCol = regexp.MustCompile(`(?i)^(id|uuid|guid|version|row_?version|.*_(at|on|ts|time|date|by|uuid))$|created|updated|modified|changed|timestamp`)
)

// bookkeeping says why a trigger is routine (it stamps when and who, writes an audit trail, or
// is one generic function on many tables), "" when it carries logic of its own. t folds these
// into one line; around shows each.
func bookkeeping(tr engine.Trigger) string {
	if len(tr.Sets) > 0 {
		for _, c := range tr.Sets {
			if !bookCol.MatchString(c) {
				return ""
			}
		}
		return "sets " + strings.Join(tr.Sets, ", ")
	}
	named := bookName.MatchString(tr.Name) || bookName.MatchString(bare(tr.Calls))
	switch {
	case named && tr.Shared > 1:
		return fmt.Sprintf("audit or stamp, on %d tables", tr.Shared)
	case named:
		return "named like audit or a timestamp"
	case tr.Shared >= 5:
		return fmt.Sprintf("one function on %d tables", tr.Shared)
	}
	return ""
}

// bare is a routine's name without schema and arguments.
func bare(name string) string {
	if i := strings.IndexByte(name, '('); i >= 0 {
		name = name[:i]
	}
	return name[strings.LastIndexByte(name, '.')+1:]
}

func triggerLine(tr engine.Trigger) string {
	line := tr.Name
	if tr.Event != "" {
		line += ": " + tr.Event
	}
	if tr.Row {
		line += ", each row"
	}
	if tr.Filter != "" {
		line += ", when " + render.Cut(oneLine(tr.Filter), 120)
	}
	if tr.Calls != "" {
		line += " → " + tr.Calls
	}
	if len(tr.Sets) > 0 {
		line += " (sets " + strings.Join(tr.Sets, ", ") + ")"
	}
	if tr.Disabled {
		line += " [disabled]"
	}
	return line
}

func policyLine(p engine.Policy, width int) string {
	head := p.Name
	var tags []string
	if p.Command != "" {
		tags = append(tags, p.Command)
	}
	if p.Roles != "" {
		tags = append(tags, "to "+p.Roles)
	}
	if p.Restrictive {
		tags = append(tags, "restrictive")
	}
	if p.Disabled {
		tags = append(tags, "disabled")
	}
	if len(tags) > 0 {
		head += " (" + strings.Join(tags, ", ") + ")"
	}
	if p.Using != "" {
		head += " using " + cutTo(oneLine(p.Using), width)
	}
	if p.Check != "" {
		head += " check " + cutTo(oneLine(p.Check), width)
	}
	return head
}

func cutTo(s string, width int) string {
	if width <= 0 {
		return s
	}
	return render.Cut(s, width)
}

func cascadeLine(k engine.Cascade) string {
	line := fmt.Sprintf("→ %s (%s)", k.Table, strings.Join(k.Cols, ", "))
	if k.OnDelete != "" {
		line += " on delete " + k.OnDelete
	}
	if k.OnUpdate != "" {
		line += " on update " + k.OnUpdate
	}
	return line
}

func rlsLine(a *engine.Around) string {
	if a.RLS == "" && len(a.Policies) > 0 {
		return "rls off: the policies below do not apply"
	}
	if a.RLS == "" {
		return ""
	}
	line := "rls " + a.RLS
	if len(a.Policies) == 0 {
		line += ", no policy: no rows for roles without BYPASSRLS"
	}
	return line
}

// userName is "function sales.close(integer)", a trigger function with the tables it fires
// on; short drops the argument lists, which t has no room for.
func userName(u engine.User, short bool) string {
	name := u.Name
	if short {
		name = fnName(name)
	}
	s := u.Kind + " " + name
	if u.Kind == "trigger" && u.On != "" {
		if on := strings.Split(u.On, ", "); len(on) > 3 {
			s += fmt.Sprintf(" on %d tables", len(on))
		} else {
			s += " on " + u.On
		}
	}
	return s
}

func jobLine(u engine.User, width int) string {
	line := u.Name
	if u.On != "" {
		line += " (" + u.On + ")"
	}
	line += " " + u.How
	if u.Via != "" {
		line += " via " + fnName(u.Via)
	}
	if u.Text != "" {
		line += ": " + cutTo(oneLine(u.Text), width)
	}
	return line
}

var usesOrder = []struct{ how, label string }{{"writes", "written by"}, {"reads", "read by"}, {"mentions", "named in"}}

// aroundLines are what t adds under a relation: what a write sets off, who sees which rows, and
// what uses it, one line each, bookkeeping triggers folded into one.
func aroundLines(a *engine.Around, rel string) []string {
	var out, folded []string
	for _, tr := range a.Triggers {
		if why := bookkeeping(tr); why != "" {
			if len(tr.Sets) == 0 && tr.Calls != "" {
				why = bare(tr.Calls) + ", " + why
			}
			folded = append(folded, tr.Name+" ("+why+")")
			continue
		}
		out = append(out, "trigger "+triggerLine(tr))
	}
	if len(folded) > 0 {
		out = append(out, "trigger bookkeeping: "+strings.Join(folded, "; "))
	}
	for _, r := range a.Rules {
		out = append(out, "rule "+render.Cut(oneLine(r), 200))
	}
	if l := rlsLine(a); l != "" {
		out = append(out, l)
	}
	for _, p := range a.Policies {
		out = append(out, "policy "+policyLine(p, 150))
	}
	for _, k := range a.Cascades {
		out = append(out, "cascade "+cascadeLine(k))
	}
	if len(a.Reads) > 0 {
		out = append(out, "reads "+strings.Join(a.Reads, ", "))
	}
	var jobs int
	for _, g := range usesOrder {
		var names []string
		for _, u := range a.Users {
			if u.How == g.how && u.Kind != "job" {
				names = append(names, userName(u, true))
			}
		}
		if len(names) > 0 {
			line := g.label + " " + strings.Join(names, "; ")
			if len(line) > 400 {
				line = render.Cut(line, 400) + fmt.Sprintf(" (%d in all)", len(names))
			}
			out = append(out, line)
		}
	}
	for _, u := range a.Users {
		if u.Kind == "job" {
			if jobs++; jobs <= 5 {
				out = append(out, "job "+jobLine(u, 100))
			}
		}
	}
	if jobs > 5 {
		out = append(out, fmt.Sprintf("job ... %d more", jobs-5))
	}
	switch {
	case len(a.Notes) > 0:
		out = append(out, fmt.Sprintf("(dbmap around %s: each one whole, and %d parts not read)", rel, len(a.Notes)))
	case len(out) > 0:
		out = append(out, "(dbmap around "+rel+": each one whole)")
	}
	return out
}

// showAround prints everything that acts on a relation: each trigger with its definition and
// the source it runs, rules, row-level security and its policies whole, owner and grants, keys
// that cascade, what a view reads and its definition, every object that uses it, and one fn
// command for all their sources.
func (s *session) showAround(ctx context.Context, w io.Writer, t *config.Target, tb *catalog.Table, meanings map[string]string) error {
	a, err := s.surroundings(ctx, t, tb)
	if errors.Is(err, errNoAround) {
		return engine.Unsupported("around", t.Engine)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(w, tableLine(tb, meanings))
	section := func(title string) { fmt.Fprintln(w, "-- "+title) }
	if len(a.Triggers) > 0 {
		section(fmt.Sprintf("triggers (%d)", len(a.Triggers)))
		for i, tr := range a.Triggers {
			if i > 0 {
				fmt.Fprintln(w)
			}
			// The definition below says when it fires and what it runs; the head says what kind.
			line := tr.Name
			why := bookkeeping(tr)
			if why != "" {
				line += " [bookkeeping: " + why + "]"
			}
			if tr.Shared > 1 && !strings.Contains(why, "tables") {
				line += fmt.Sprintf(" (its function runs on %d tables)", tr.Shared)
			}
			if tr.Disabled {
				line += " [disabled]"
			}
			fmt.Fprintln(w, line)
			fmt.Fprintln(w, strings.TrimRight(tr.Def, "\n"))
			switch {
			case tr.Source == "":
			case why != "":
				fmt.Fprintf(w, "(source: dbmap fn %s)\n", fnName(tr.Calls))
			default:
				fmt.Fprintln(w, firstLines(tr.Source, 80, tr.Calls))
			}
		}
	}
	if len(a.Rules) > 0 {
		section("rules")
		for _, r := range a.Rules {
			fmt.Fprintln(w, strings.TrimSpace(r))
		}
	}
	if l := rlsLine(a); l != "" || len(a.Policies) > 0 {
		section("row level security")
		if l != "" {
			fmt.Fprintln(w, l)
		}
		for _, p := range a.Policies {
			fmt.Fprintln(w, "policy "+policyLine(p, 0))
		}
	}
	if a.Owner != "" || len(a.Grants) > 0 {
		section("grants")
		if a.Owner != "" {
			fmt.Fprintln(w, "owner "+a.Owner)
		}
		for _, g := range a.Grants {
			fmt.Fprintln(w, g)
		}
	}
	if len(a.Cascades) > 0 {
		section("keys that cascade from it")
		for _, k := range a.Cascades {
			fmt.Fprintln(w, cascadeLine(k))
		}
	}
	if tb.Kind == "view" || tb.Kind == "matview" {
		section("definition")
		if len(a.Reads) > 0 {
			fmt.Fprintln(w, "reads "+strings.Join(a.Reads, ", "))
		}
		if c, err := s.conn(ctx, t); err == nil {
			if r, ok := c.(engine.Routines); ok {
				if defs, err := r.Routine(ctx, tb.FullName()); err == nil && len(defs) > 0 {
					fmt.Fprintln(w, firstLines(defs[0], 120, tb.FullName()))
				}
			}
		}
	}
	if len(a.Users) > 0 {
		section(fmt.Sprintf("used by (%d)", len(a.Users)))
		var names []string
		seen := map[string]bool{}
		for _, g := range usesOrder {
			for _, u := range a.Users {
				if u.How != g.how {
					continue
				}
				if u.Kind == "job" {
					fmt.Fprintln(w, "job "+jobLine(u, 0))
					continue
				}
				fmt.Fprintln(w, g.label+" "+userName(u, false))
				if n := fnName(u.Name); !seen[n] {
					seen[n] = true
					names = append(names, n)
				}
			}
		}
		switch {
		case len(names) > 20:
			fmt.Fprintf(w, "sources in one call (the first 20 of %d): dbmap fn %s\n", len(names), strings.Join(names[:20], " "))
		case len(names) > 0:
			fmt.Fprintln(w, "sources in one call: dbmap fn "+strings.Join(names, " "))
		}
	}
	for _, n := range a.Notes {
		fmt.Fprintln(w, "("+n+")")
	}
	if len(a.Triggers)+len(a.Rules)+len(a.Policies)+len(a.Grants)+len(a.Cascades)+len(a.Users) == 0 && a.RLS == "" {
		fmt.Fprintf(w, "no triggers, rules, policies, cascading keys, views, routines or jobs act on or use %s\n", tb.FullName())
	}
	return nil
}

// fnName is how fn takes a routine: schema.name, without the argument list.
func fnName(name string) string {
	if i := strings.IndexByte(name, '('); i >= 0 {
		return name[:i]
	}
	return name
}

// firstLines keeps the first n lines of a definition and says how to see the rest.
func firstLines(def string, n int, name string) string {
	lines := strings.Split(strings.TrimRight(def, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n(%d more lines: dbmap fn %s)", len(lines)-n, fnName(name))
}

// showSurroundings adds to t what acts on the relation. It never fails the lookup: what could
// not be read is said in one line.
func (s *session) showSurroundings(ctx context.Context, w io.Writer, t *config.Target, tb *catalog.Table) {
	a, err := s.surroundings(ctx, t, tb)
	switch {
	case errors.Is(err, errNoAround):
		return
	case err != nil:
		fmt.Fprintf(w, "  (triggers, policies and what uses it not read: %s)\n", oneLine(err.Error()))
		return
	}
	for _, l := range aroundLines(a, tb.FullName()) {
		fmt.Fprintln(w, "  "+l)
	}
}
