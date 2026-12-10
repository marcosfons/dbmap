// Package engine is the contract between the CLI and each database module. Every engine
// implements Conn (query and catalog); extra abilities are optional interfaces the CLI asks for
// with a type assertion, so a Postgres-only feature needs nothing from SQLite.
package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
)

// Result is what one statement gave back, already sized for printing.
type Result struct {
	Columns []string
	Rows    [][]any // values: nil, string, json.Number, bool, or nested JSON
	More    bool    // rows exist past the limit
	Tag     string  // command tag of a write ("UPDATE 3")
	Took    time.Duration
	Sets    []*Result // further result sets of a batch (SQL Server runs a batch whole)
}

// Query says how to run a statement.
type Query struct {
	SQL      string
	Limit    int // rows fetched; one more is read to tell if there are more
	CellCap  int // characters of one value; longer values are cut in the database when it can
	Role     string
	Settings map[string]string // session settings for the transaction (RLS tenant and the like)
	Timeout  time.Duration
}

// Conn is an open connection (or pool) to one target. It must be safe for concurrent use.
type Conn interface {
	// Read runs one read-only statement in a transaction that is rolled back.
	Read(ctx context.Context, q Query) (*Result, error)
	// Write runs statements in one transaction, committed unless rollback is set.
	Write(ctx context.Context, q Query, rollback bool) ([]*Result, error)
	// Catalog reads every table, column, key and index.
	Catalog(ctx context.Context) (*catalog.Catalog, error)
	// Fingerprint is a cheap value that changes when the schema does.
	Fingerprint(ctx context.Context) (string, error)
	Close()
}

// Routines is an engine with functions and views whose source can be shown.
type Routines interface {
	Routine(ctx context.Context, name string) ([]string, error) // one definition per overload
}

// Serverer is an engine that describes its server in one call: version, settings, extensions and
// what the login may do.
type Serverer interface {
	Server(ctx context.Context, pattern string) (*Server, error)
}

// Server is what Serverer returns. Settings are the key ones and every one changed from its
// default, or those whose name matches the pattern.
type Server struct {
	Version    string      `json:"version"`
	Login      string      `json:"login"`  // the login and the attributes that decide what it sees
	Hidden     string      `json:"hidden"` // what the login cannot read, empty when it reads all
	Settings   []Setting   `json:"settings"`
	Extensions []Extension `json:"extensions"`
}

type Setting struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Source  string `json:"source"`  // default, configuration file, command line...
	Restart bool   `json:"restart"` // changed, waits for a restart
}

type Extension struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Latest  string `json:"latest"` // the version the server could update to
	Schema  string `json:"schema"`
}

// Mentioner is an engine that finds the functions, procedures, views, triggers and row-level
// policies whose source matches a pattern: where a column or a value is used, which a name lookup cannot tell.
type Mentioner interface {
	Mentions(ctx context.Context, pattern string) ([]Mention, error)
}

// Mention is one routine or view whose source matched, with its whole source.
type Mention struct {
	Name   string `json:"name"` // schema.name, with the arguments for a routine
	Kind   string `json:"kind"` // function, procedure, view, trigger, policy
	Source string `json:"source"`
}

// Surrounder is an engine that tells what acts on a relation besides its columns: what a write
// to it sets off (triggers, rules, keys that cascade), who sees which rows (row-level security,
// grants), and the views, routines and jobs that read or write it.
type Surrounder interface {
	Around(ctx context.Context, schema, name string) (*Around, error)
}

// Around is what acts on one relation; a kind the engine does not have stays empty.
type Around struct {
	Triggers []Trigger
	Rules    []string // rewrite rules as the engine writes them (Postgres)
	RLS      string   // "enabled", "enabled, forced"; "" when off
	Policies []Policy
	Owner    string
	Grants   []string // "role: SELECT, INSERT"
	Cascades []Cascade
	Reads    []string // a view's: the relations it reads
	Users    []User
	Notes    []string // what could not be read, and why
}

// Trigger is a trigger on the relation.
type Trigger struct {
	Name     string
	Event    string // "before update of status", "after insert or delete", "instead of insert"
	Row      bool   // for each row; else once per statement
	Filter   string // its WHEN condition
	Calls    string // the function it runs, when its body is not inline
	Disabled bool
	Shared   int      // tables whose triggers run the same function
	Sets     []string // when all it does is set columns of the new row (updated_at, id): those
	Def      string   // the engine's own definition
	Source   string   // the function it runs, when Def does not hold the body
}

// Policy is a row-level security policy (Postgres) or a security predicate (SQL Server).
type Policy struct {
	Name, Command, Roles, Using, Check string
	Restrictive, Disabled              bool
}

// Cascade is a foreign key of another table whose rows change when rows here are deleted or
// their key updated.
type Cascade struct {
	Table              string
	Cols               []string
	OnDelete, OnUpdate string // cascade, set null, set default; "" when it only refuses
}

// User is an object that uses the relation.
type User struct {
	Kind string // view, matview, function, procedure, trigger, job
	Name string
	How  string // writes, reads, or mentions: its source names it, but no statement the parser could read uses it (dynamic SQL)
	On   string // a trigger function's: the tables it fires on; a job's: its schedule
	Via  string // a job's: the routine it runs that uses the relation
	Text string // a job's command
}

// Planner is an engine that explains statements. Plans are engine-specific, so it returns
// lines already written for reading.
type Planner interface {
	Plan(ctx context.Context, q Query, o PlanOpts) ([]string, error)
}

// PlanOpts: Analyze runs the statement; Summary keeps only time, rows, hot nodes, warnings;
// Full is the engine's own complete text.
type PlanOpts struct{ Analyze, Summary, Full bool }

// Driver is an engine module: how to open it and, when it has one, its own SQL parser.
type Driver struct {
	Open  func(ctx context.Context, t *config.Target, addr Addr) (Conn, error)
	Parse func(sql string) ([]Statement, error) // nil: the engine has no parser in dbmap
	// Checks are the engine's health checks; Stats gives the queries that describe one table
	// or routine (its name already quoted for the engine's SQL by the driver).
	Checks []Check
	Stats  func(name string) []Section
}

// Check is one deterministic health check: a read-only query that applies its own rule and
// returns one row per finding, with the columns severity (high, warn, info), object, value and
// detail. No row means nothing found.
type Check struct {
	ID, Area string
	SQL      string
	Next     string // the command that looks closer; {object} is the finding's object
	Cannot   string // what the check cannot know, said once when it finds something
	Needs    string // what must exist for it to run (an extension, a permission), for its skip line
	PerDB    bool   // reads the connected database only, on a server that holds many (-d for another)
}

// Section is one titled query of a stats report.
type Section struct{ Title, SQL string }

// Health is the checks and stats of an engine, or nil when it has none.
func Health(engineName string) (checks []Check, stats func(string) []Section) {
	if d, err := Get(engineName); err == nil {
		return d.Checks, d.Stats
	}
	return nil, nil
}

// Measurer is an engine that measures one run of a statement as the server counts it.
type Measurer interface {
	Measure(ctx context.Context, q Query) (Measure, error)
}

// Measure is what one run cost the server: time, CPU when the engine knows it, pages read
// (buffers or logical reads) and the rows the statement gave.
type Measure struct {
	Server, CPU time.Duration
	Reads       float64
	Rows        float64
}

// Addr is where to connect after routing: a TCP host and port, a file, or a command to run.
type Addr struct {
	Host string
	Port int
	Path string
	Exec []string // argv of a remote or local client (psql); set instead of Host
}

var drivers = map[string]Driver{}

// Register adds an engine; drivers call it from init.
func Register(name string, d Driver) { drivers[name] = d }

// Get finds an engine by name.
func Get(name string) (Driver, error) {
	d, ok := drivers[name]
	if !ok {
		names := make([]string, 0, len(drivers))
		for n := range drivers {
			names = append(names, n)
		}
		sort.Strings(names)
		return Driver{}, fmt.Errorf("engine %q is not supported (have: %s)", name, strings.Join(names, ", "))
	}
	return d, nil
}

// Open finds the engine of t and opens it.
func Open(ctx context.Context, t *config.Target, addr Addr) (Conn, error) {
	d, err := Get(t.Engine)
	if err != nil {
		return nil, err
	}
	return d.Open(ctx, t, addr)
}

// Parse splits and classifies SQL with the engine's own parser, or, for an engine without one,
// splits on ";" and classifies by the first keyword. The fallback only shapes messages: what a
// statement may do is enforced by the database (read-only transaction or read-only open).
func Parse(engineName, sql string) ([]Statement, error) {
	if d, err := Get(engineName); err == nil && d.Parse != nil {
		return d.Parse(sql)
	}
	var out []Statement
	for _, s := range Split(sql) {
		w := FirstWord(s)
		out = append(out, Statement{SQL: s, Kind: kindOfWord(w), NoWhere: (w == "update" || w == "delete") && !hasWhere(s)})
	}
	return out, nil
}

// StmtKind says what a statement does.
type StmtKind int

const (
	Read    StmtKind = iota // returns rows, changes nothing
	Utility                 // SHOW, EXPLAIN, PRAGMA: reads, but cannot be wrapped as a subquery
	Write                   // changes rows
	DDL                     // changes the schema or grants
	Tx                      // BEGIN, COMMIT, SET: transaction or session control
)

// Statement is one statement as the engine's parser sees it.
type Statement struct {
	SQL     string
	Kind    StmtKind
	NoWhere bool   // an UPDATE or DELETE without WHERE
	Tables  []Name // relations it names (CTE names excluded), where they are written
	Columns []Name // column references as written: Qual is the alias or table, if any
}

// Name is a reference in the statement text: Start is its byte offset in Statement.SQL and Len
// the length of what is written there, so a fix replaces exactly that span.
type Name struct {
	Qual, Name, Alias string
	Start, Len        int
}

// Kind classifies a failure so the CLI can say who must act on it.
type Kind int

const (
	KindQuery   Kind = iota // the statement is wrong: the agent fixes it
	KindRoute               // the network path is down: the person fixes it
	KindAuth                // login refused
	KindNoDB                // the database does not exist
	KindTimeout             // statement or lock timeout
	KindDenied              // permission denied on an object
	KindSetup               // the connection settings do not fit the server (TLS, driver options); Hint says the fix
)

// Error is a failure with its kind and, for statement errors, the engine's code and position.
type Error struct {
	Kind     Kind
	Code     string // SQLSTATE or engine code
	Msg      string
	Detail   string
	Hint     string
	Position int // 1-based character in the statement, 0 when unknown
}

func (e *Error) Error() string { return e.Msg }

// KindOf returns the kind of err, KindQuery when it is not an *Error.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindQuery
}

// Unsupported is the error of a command an engine does not offer.
func Unsupported(cmd, engine string) error {
	return fmt.Errorf("%s: not supported on %s", cmd, engine)
}
