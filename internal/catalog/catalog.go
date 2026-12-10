// Package catalog holds what dbmap knows about a database's names: tables, columns, keys. It is
// read live by an engine and cached on disk, and every use of the cache is either verified
// against the database or labeled with its age, so a stale copy never steers a reader wrong.
package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Catalog is the names of one database in one env.
type Catalog struct {
	Fingerprint string    `json:"fingerprint"`
	Fetched     time.Time `json:"fetched"`
	Tables      []*Table  `json:"tables"`
}

// Table is a table, view or other relation with its columns, keys and indexes.
type Table struct {
	Schema  string   `json:"schema"`
	Name    string   `json:"name"`
	Kind    string   `json:"kind"` // table, view, matview, partitioned, foreign
	Comment string   `json:"comment,omitempty"`
	Rows    int64    `json:"rows"` // planner estimate; -1 when unknown
	Bytes   int64    `json:"bytes"`
	Columns []Column `json:"columns"`
	FKs     []FK     `json:"fks,omitempty"`
	Indexes []Index  `json:"indexes,omitempty"`
	Checks  []string `json:"checks,omitempty"`
}

type Column struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	NotNull bool   `json:"not_null,omitempty"`
	Default string `json:"default,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// FK is a foreign key: Cols of this table point at RefCols of Ref (schema.table).
type FK struct {
	Name    string   `json:"name"`
	Cols    []string `json:"cols"`
	Ref     string   `json:"ref"`
	RefCols []string `json:"ref_cols"`
}

type Index struct {
	Name    string `json:"name"`
	Def     string `json:"def"`
	Primary bool   `json:"primary,omitempty"`
	Unique  bool   `json:"unique,omitempty"`
}

// FullName is schema.name, or name alone when the engine has no schemas.
func (t *Table) FullName() string {
	if t.Schema == "" {
		return t.Name
	}
	return t.Schema + "." + t.Name
}

// Column finds a column by name, case-insensitively.
func (t *Table) Column(name string) *Column {
	for i := range t.Columns {
		if strings.EqualFold(t.Columns[i].Name, name) {
			return &t.Columns[i]
		}
	}
	return nil
}

// FKOf is the single-column foreign key starting at col, if any.
func (t *Table) FKOf(col string) *FK {
	for i := range t.FKs {
		if len(t.FKs[i].Cols) == 1 && strings.EqualFold(t.FKs[i].Cols[0], col) {
			return &t.FKs[i]
		}
	}
	return nil
}

// Lookup resolves a name as written in SQL: schema.table exactly, or a bare table name when
// only one schema has it. It returns every match so callers can tell one from many.
func (c *Catalog) Lookup(name string) []*Table {
	name = strings.ToLower(strings.ReplaceAll(name, `"`, ""))
	schema, rel, qualified := strings.Cut(name, ".")
	if !qualified {
		rel, schema = schema, ""
	}
	var out []*Table
	for _, t := range c.Tables {
		if strings.ToLower(t.Name) == rel && (schema == "" || strings.ToLower(t.Schema) == schema) {
			out = append(out, t)
		}
	}
	return out
}

// NearTables lists the tables a small edit away from a misspelled name, in schema when one is
// given: the same rule Near applies to columns, never a name that only contains the other.
func (c *Catalog) NearTables(schema, name string) []*Table {
	schema, name = strings.ToLower(schema), strings.ToLower(name)
	var out []*Table
	for _, t := range c.Tables {
		if schema != "" && strings.ToLower(t.Schema) != schema {
			continue
		}
		if Distance(strings.ToLower(t.Name), name) <= max(1, len(name)/4) {
			out = append(out, t)
		}
	}
	return out
}

// Like lists tables whose name contains part (or part contains it), closest first.
func (c *Catalog) Like(part string, max int) []*Table {
	part = strings.ToLower(part)
	if i := strings.LastIndex(part, "."); i >= 0 {
		part = part[i+1:]
	}
	type scored struct {
		t *Table
		s int
	}
	var hits []scored
	for _, t := range c.Tables {
		n := strings.ToLower(t.Name)
		switch {
		case n == part:
			hits = append(hits, scored{t, 0})
		case strings.Contains(n, part):
			hits = append(hits, scored{t, 1})
		case len(n) >= 4 && strings.Contains(part, n):
			hits = append(hits, scored{t, 2})
		case Distance(n, part) <= 2:
			hits = append(hits, scored{t, 3})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].s != hits[j].s {
			return hits[i].s < hits[j].s
		}
		return hits[i].t.FullName() < hits[j].t.FullName()
	})
	out := make([]*Table, 0, len(hits))
	for _, h := range hits {
		if max > 0 && len(out) == max {
			break
		}
		out = append(out, h.t)
	}
	return out
}

// Near lists the column names of t close to name: one contains the other, or a small edit apart.
func Near(t *Table, name string) []string {
	name = strings.ToLower(name)
	var out []string
	for _, c := range t.Columns {
		n := strings.ToLower(c.Name)
		if n == name {
			return []string{c.Name}
		}
		if (len(name) >= 3 && strings.Contains(n, name)) || (len(n) >= 3 && strings.Contains(name, n)) || Distance(n, name) <= max(1, len(name)/4) {
			out = append(out, c.Name)
		}
	}
	return out
}

// Distance is the Levenshtein edit distance.
func Distance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

// Path is where the catalog of one target is cached.
func Path(cacheDir, project, target string) string {
	return filepath.Join(cacheDir, "catalog", safe(project), safe(target)+".json")
}

func safe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' {
			return '_'
		}
		return r
	}, s)
}

// Load reads a cached catalog; nil when there is none or it cannot be read.
func Load(path string) *Catalog {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var c Catalog
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	return &c
}

// Data is the catalog as stored; config.WriteAtomic puts it in place.
func (c *Catalog) Data() ([]byte, error) { return json.Marshal(c) }

// Age says how old the catalog is, for labels: "just now", "12m ago", "5h ago", "3d ago".
func (c *Catalog) Age() string {
	d := time.Since(c.Fetched)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}
