// Package config reads a project's dbmap.toml and resolves it into targets: one database in one
// environment, with its secrets filled from env files. Nothing here touches the network.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// FileName is the project file dbmap looks for, walking up from the current folder.
const FileName = "dbmap.toml"

// Project is a folder with a dbmap.toml: its databases and the checks their routes need.
type Project struct {
	Name      string           `toml:"name"`
	Scope     []string         `toml:"scope"`
	EnvFile   []string         `toml:"env_file"`
	DefaultDB string           `toml:"default_db"`
	Meanings  string           `toml:"meanings"`
	Learned   string           `toml:"learned"`       // where dbmap learn records findings (learned.tsv)
	Alert     string           `toml:"alert"`         // dialog (default), notify or off
	AlertTime string           `toml:"alert_timeout"` // how long a dialog waits for the person (60s)
	Checks    map[string]Check `toml:"check"`
	DBs       map[string]*DB   `toml:"db"`

	Root string `toml:"-"` // the folder holding dbmap.toml
}

// Check is a precondition of a route, run when a connection fails: a VPN, a mount, anything a
// command can test. Its why and fix are written for the person, who is the one able to act.
type Check struct {
	Cmd string `toml:"cmd"`
	OK  string `toml:"ok"` // regex the output must match; empty means exit status 0 is enough
	Why string `toml:"why"`
	Fix string `toml:"fix"`
	Run string `toml:"run"` // a command that fixes it, offered as a button in the alert
}

// DB is one logical database and its environments.
type DB struct {
	Engine          string             `toml:"engine"`
	DefaultEnv      string             `toml:"default_env"`
	EnvFile         []string           `toml:"env_file"`
	Notes           string             `toml:"notes"`
	Migrations      string             `toml:"migrations"`
	Queries         string             `toml:"queries"` // a folder of saved queries: dbmap NAME k=v
	MigrationsTable string             `toml:"migrations_table"`
	MigrationsCol   string             `toml:"migrations_column"`
	NoDDL           bool               `toml:"no_ddl"`
	Envs            map[string]*Env    `toml:"env"`
	As              map[string]*Preset `toml:"as"`
}

// Preset is a named way to act on a database: a login, a role and session settings, so what a
// tenant or an app role sees is one word (--as tenant=ORG). A setting whose value is ":name"
// takes the call's value for that param, in the order of params; one left out is not set.
type Preset struct {
	About  string            `toml:"about"`
	User   string            `toml:"user"`
	Role   string            `toml:"role"`
	Params []string          `toml:"params"`
	Set    map[string]string `toml:"set"`
}

// Acting is a preset resolved with the call's values.
type Acting struct {
	Name, User, Role string
	Settings         map[string]string
}

// Resolve reads --as NAME[=V1,V2]: the preset of db NAME with its params filled in order.
func (d *DB) Resolve(spec string) (*Acting, error) {
	name, vals, _ := strings.Cut(spec, "=")
	p := d.As[name]
	if p == nil {
		names := make([]string, 0, len(d.As))
		for n := range d.As {
			names = append(names, n)
		}
		sort.Strings(names)
		if len(names) == 0 {
			return nil, fmt.Errorf("--as %s: this database has no presets ([db.NAME.as.%s] in dbmap.toml)", name, name)
		}
		return nil, fmt.Errorf("--as %s: no such preset (%s)", name, strings.Join(names, ", "))
	}
	given := map[string]string{}
	if vals != "" {
		parts := strings.Split(vals, ",")
		if len(parts) > len(p.Params) {
			return nil, fmt.Errorf("--as %s takes %d value(s): %s=%s", name, len(p.Params), name, strings.ToUpper(strings.Join(p.Params, ",")))
		}
		for i, v := range parts {
			given[p.Params[i]] = strings.TrimSpace(v)
		}
	}
	a := &Acting{Name: name, User: p.User, Role: p.Role, Settings: map[string]string{}}
	for k, v := range p.Set {
		if param, ok := strings.CutPrefix(v, ":"); ok {
			if given[param] == "" {
				continue
			}
			v = given[param]
		}
		a.Settings[k] = v
	}
	return a, nil
}

// Env is where and how one environment of a database is reached.
type Env struct {
	Conn
	EnvFile        []string         `toml:"env_file"`
	SSH            []string         `toml:"ssh"`  // hops; the last one runs exec or forwards the port
	Exec           string           `toml:"exec"` // a psql/sqlcmd command line run on the last hop (or locally)
	Dir            string           `toml:"dir"`  // working folder of a local exec, relative to the project
	Needs          []string         `toml:"needs"`
	Prod           bool             `toml:"prod"`
	AllowProdWrite bool             `toml:"allow_prod_write"`
	Timeout        string           `toml:"timeout"`
	Alert          string           `toml:"alert"`
	Users          map[string]*Conn `toml:"users"`
	DefaultUser    string           `toml:"default_user"`
}

// Conn holds what a login needs; an Env carries one and may name more users.
type Conn struct {
	Host     string            `toml:"host"`
	Port     int               `toml:"-"`    // resolved from PortText once ${VAR} is filled
	PortText PortText          `toml:"port"` // a number, or "${PG_PORT}" from an env file
	User     string            `toml:"user"`
	Password string            `toml:"password"`
	Database string            `toml:"database"`
	Path     string            `toml:"path"` // SQLite file
	Access   string            `toml:"access"`
	Params   map[string]string `toml:"params"`
}

// PortText is a port as written: a TOML number or a string that may hold ${VAR}.
type PortText string

// UnmarshalTOML takes a number or a string.
func (p *PortText) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case int64:
		*p = PortText(strconv.FormatInt(x, 10))
	case string:
		*p = PortText(x)
	default:
		return fmt.Errorf("port must be a number or a string, not %T", v)
	}
	return nil
}

// Load parses dir/dbmap.toml.
func Load(dir string) (*Project, error) {
	path := filepath.Join(dir, FileName)
	p := &Project{}
	md, err := toml.DecodeFile(path, p)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if un := md.Undecoded(); len(un) > 0 {
		keys := make([]string, len(un))
		for i, k := range un {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	p.Root = dir
	if p.Name == "" {
		p.Name = filepath.Base(dir)
	}
	if len(p.Scope) == 0 {
		p.Scope = []string{filepath.Dir(dir)}
	}
	for i, s := range p.Scope {
		p.Scope[i] = p.abs(s)
	}
	return p, p.validate()
}

func (p *Project) validate() error {
	if len(p.DBs) == 0 {
		return fmt.Errorf("%s: no [db.NAME] declared", p.file())
	}
	if !validAlert(p.Alert) {
		return fmt.Errorf("%s: alert must be dialog, notify or off", p.file())
	}
	if p.AlertTime != "" {
		if _, err := time.ParseDuration(p.AlertTime); err != nil {
			return fmt.Errorf("%s: alert_timeout: %w", p.file(), err)
		}
	}
	for name, db := range p.DBs {
		if db.Engine == "" {
			return fmt.Errorf("%s: db.%s has no engine (postgres, sqlserver, sqlite)", p.file(), name)
		}
		if len(db.Envs) == 0 {
			return fmt.Errorf("%s: db.%s has no [db.%s.env.NAME]", p.file(), name, name)
		}
		if db.DefaultEnv == "" {
			db.DefaultEnv = firstNonProd(db.Envs)
		}
		if _, ok := db.Envs[db.DefaultEnv]; !ok {
			return fmt.Errorf("%s: db.%s default_env %q is not one of its envs", p.file(), name, db.DefaultEnv)
		}
		for en, e := range db.Envs {
			if e.Access != "" && e.Access != "read" && e.Access != "write" {
				return fmt.Errorf("%s: db.%s.env.%s access must be read or write", p.file(), name, en)
			}
			if !validAlert(e.Alert) {
				return fmt.Errorf("%s: db.%s.env.%s alert must be dialog, notify or off", p.file(), name, en)
			}
			for _, n := range e.Needs {
				if _, ok := p.Checks[n]; !ok && !isBuiltinCheck(n) {
					return fmt.Errorf("%s: db.%s.env.%s needs %q: no [check.%s] and not built in (netbird)", p.file(), name, en, n, n)
				}
			}
		}
		for pn, pr := range db.As {
			for k, v := range pr.Set {
				if param, ok := strings.CutPrefix(v, ":"); ok && !contains(pr.Params, param) {
					return fmt.Errorf("%s: db.%s.as.%s sets %s from :%s, which is not one of its params %v", p.file(), name, pn, k, param, pr.Params)
				}
			}
		}
	}
	if p.DefaultDB == "" && len(p.DBs) == 1 {
		for name := range p.DBs {
			p.DefaultDB = name
		}
	}
	if p.DefaultDB != "" && p.DBs[p.DefaultDB] == nil {
		return fmt.Errorf("%s: default_db %q is not declared", p.file(), p.DefaultDB)
	}
	return nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func validAlert(a string) bool { return a == "" || a == "dialog" || a == "notify" || a == "off" }

func isBuiltinCheck(n string) bool { return n == "netbird" || strings.HasPrefix(n, "netbird:") }

// firstNonProd picks a default env that is never production: dev, then local, then any other.
func firstNonProd(envs map[string]*Env) string {
	for _, n := range []string{"dev", "local"} {
		if e, ok := envs[n]; ok && !e.Prod {
			return n
		}
	}
	names := make([]string, 0, len(envs))
	for n, e := range envs {
		if !e.Prod {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "" // only prod envs: the call must name one
	}
	sort.Strings(names)
	return names[0]
}

func (p *Project) file() string { return filepath.Join(p.Root, FileName) }

// abs makes a path from the config absolute: ~ is home, relative is from the project root.
func (p *Project) abs(path string) string {
	if path == "" {
		return ""
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, path[1:])
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(p.Root, path)
}

// DBNames lists the databases, sorted.
func (p *Project) DBNames() []string {
	out := make([]string, 0, len(p.DBs))
	for n := range p.DBs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// EnvNames lists a database's envs, sorted.
func (db *DB) EnvNames() []string {
	out := make([]string, 0, len(db.Envs))
	for n := range db.Envs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Target is one database in one env as a user, with every ${VAR} filled: what an engine opens.
type Target struct {
	Project, DB, Env, User string
	Engine                 string
	Conn                   Conn
	SSH                    []string
	Exec                   string
	Dir                    string
	Needs                  []string
	Checks                 map[string]Check
	ReadOnly               bool
	Prod                   bool
	AllowProdWrite         bool
	NoDDL                  bool
	Timeout                time.Duration
	Alert                  string        // how a blocked route reaches the person: dialog, notify, off
	AlertTimeout           time.Duration // how long a dialog waits for them
	Sub                    string        // the database picked for this call with -d, when not the env's
	Acting                 *Acting       // the preset this call acts as (--as), if any
}

// ID names a target in output and cache paths: db.env, the database picked with -d after a
// slash, and the user when not the default.
func (t *Target) ID() string {
	id := t.DB + "." + t.Env
	if t.Sub != "" {
		id += "/" + t.Sub
	}
	if t.User != "" {
		id += "@" + t.User
	}
	if t.Acting != nil {
		id += " as " + t.Acting.Name
	}
	return id
}

// InDatabase is t on another database of the same server (-d): SQL Server holds many in one
// instance, a Postgres server many too. A client run by a command names its own database.
func (t *Target) InDatabase(name string) (*Target, error) {
	if t.Exec != "" {
		return nil, fmt.Errorf("-d %s: %s runs a command that names its own database; add an env for it", name, t.ID())
	}
	if t.Conn.Path != "" {
		return nil, fmt.Errorf("-d %s: %s is a file, it holds one database", name, t.ID())
	}
	c := *t
	c.Conn.Database, c.Sub = name, name
	return &c, nil
}

// Target resolves db/env/user into a Target. Empty db or env mean the defaults.
func (p *Project) Target(db, env, user string) (*Target, error) {
	if db == "" {
		db = p.DefaultDB
	}
	if db == "" {
		return nil, fmt.Errorf("several databases (%s): name one, like @%s", strings.Join(p.DBNames(), ", "), p.DBNames()[0])
	}
	d := p.DBs[db]
	if d == nil {
		return nil, fmt.Errorf("no database %q in %s (%s)", db, p.Name, strings.Join(p.DBNames(), ", "))
	}
	if env == "" {
		env = d.DefaultEnv
	}
	if env == "" {
		return nil, fmt.Errorf("%s has only production envs (%s): name one", db, strings.Join(d.EnvNames(), ", "))
	}
	e := d.Envs[env]
	if e == nil {
		return nil, fmt.Errorf("no env %q for %s (%s)", env, db, strings.Join(d.EnvNames(), ", "))
	}
	vars, err := p.vars(d, e)
	if err != nil {
		return nil, err
	}
	conn := e.Conn
	if user == "" {
		user = e.DefaultUser
	}
	if user != "" {
		u := e.Users[user]
		if u == nil {
			return nil, fmt.Errorf("no user %q in %s.%s (%s)", user, db, env, strings.Join(userNames(e), ", "))
		}
		conn = merge(conn, *u)
	}
	if conn, err = expandConn(conn, vars); err != nil {
		return nil, fmt.Errorf("%s.%s: %w", db, env, err)
	}
	if conn.Path != "" {
		conn.Path = p.abs(conn.Path)
	}
	timeout := 120 * time.Second
	if e.Timeout != "" {
		if timeout, err = time.ParseDuration(e.Timeout); err != nil {
			return nil, fmt.Errorf("%s.%s timeout: %w", db, env, err)
		}
	}
	exec, err := expand(e.Exec, vars)
	if err != nil {
		return nil, fmt.Errorf("%s.%s exec: %w", db, env, err)
	}
	hops := make([]string, len(e.SSH))
	for i, h := range e.SSH {
		if hops[i], err = expand(h, vars); err != nil {
			return nil, fmt.Errorf("%s.%s ssh: %w", db, env, err)
		}
	}
	alert, alertTime := first(e.Alert, p.Alert, "dialog"), 60*time.Second
	if p.AlertTime != "" {
		alertTime, _ = time.ParseDuration(p.AlertTime) // checked by validate
	}
	dir := p.Root
	if e.Dir != "" {
		dir = p.abs(e.Dir)
	}
	return &Target{
		Project: p.Name, DB: db, Env: env, User: user, Engine: d.Engine,
		Conn: conn, SSH: hops, Exec: exec, Dir: dir, Needs: e.Needs, Checks: p.Checks,
		ReadOnly: conn.Access != "write", Prod: e.Prod, AllowProdWrite: e.AllowProdWrite,
		NoDDL: d.NoDDL, Timeout: timeout, Alert: alert, AlertTimeout: alertTime,
	}, nil
}

func first(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func userNames(e *Env) []string {
	out := make([]string, 0, len(e.Users))
	for n := range e.Users {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// merge lays a named user's non-empty fields over the env's own login.
func merge(base, over Conn) Conn {
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	set(&base.Host, over.Host)
	set(&base.User, over.User)
	set(&base.Password, over.Password)
	set(&base.Database, over.Database)
	set(&base.Path, over.Path)
	set(&base.Access, over.Access)
	if over.PortText != "" {
		base.PortText = over.PortText
	}
	for k, v := range over.Params {
		if base.Params == nil {
			base.Params = map[string]string{}
		}
		base.Params[k] = v
	}
	return base
}

func expandConn(c Conn, vars map[string]string) (Conn, error) {
	var err error
	for _, f := range []*string{&c.Host, &c.User, &c.Password, &c.Database, &c.Path} {
		if *f, err = expand(*f, vars); err != nil {
			return c, err
		}
	}
	if c.PortText != "" {
		p, err := expand(string(c.PortText), vars)
		if err != nil {
			return c, err
		}
		if c.Port, err = strconv.Atoi(p); err != nil || c.Port <= 0 || c.Port > 65535 {
			return c, fmt.Errorf("port %q is not a port number", p)
		}
	}
	params := make(map[string]string, len(c.Params))
	for k, v := range c.Params {
		if params[k], err = expand(v, vars); err != nil {
			return c, err
		}
	}
	c.Params = params
	return c, nil
}
