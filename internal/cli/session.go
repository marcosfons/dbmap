package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
	"github.com/marcosfons/dbmap/internal/route"
)

// session is one dbmap call: the project, the connections it opened (one per target, shared by
// its items) and the catalogs it loaded.
type session struct {
	p        *config.Project
	agent    string
	terminal bool // a person reads stdout, so a blocked route needs no alert

	mu       sync.Mutex
	conns    map[string]*lazyConn
	catalogs map[string]*catalog.Catalog
	touched  map[string]bool // databases this call used, for their notes
	outs     map[string]int  // -o files written in this call, so each item gets its own
}

type lazyConn struct {
	once sync.Once
	c    engine.Conn
	err  error
}

func newSession(p *config.Project) *session {
	agent := os.Getenv("DBMAP_SESSION")
	if agent == "" {
		agent = os.Getenv("CLAUDE_CODE_SESSION_ID")
	}
	return &session{p: p, agent: agent, conns: map[string]*lazyConn{}, catalogs: map[string]*catalog.Catalog{}, touched: map[string]bool{}}
}

func (s *session) close() {
	for _, lc := range s.conns {
		if lc.c != nil {
			lc.c.Close()
		}
	}
}

// target resolves an item's database, env and login; --as may pick the login, and -d another
// database on the same server.
func (s *session) target(it item) (*config.Target, error) {
	t, err := s.p.Target(it.db, it.env, it.user)
	if err != nil {
		return nil, err
	}
	if it.o.as != "" {
		a, err := s.p.DBs[t.DB].Resolve(it.o.as)
		if err != nil {
			return nil, err
		}
		if a.User != "" && it.user == "" {
			if t, err = s.p.Target(t.DB, t.Env, a.User); err != nil {
				return nil, fmt.Errorf("--as %s: %w", a.Name, err)
			}
		}
		t.Acting = a
	}
	if it.o.database == "" {
		return t, nil
	}
	return t.InDatabase(it.o.database)
}

// conn opens the target's connection once per call; items of the same target share it. A
// route failure is retried once, then diagnosed into a Blocked for the person, who is alerted
// when an agent reads the output.
func (s *session) conn(ctx context.Context, t *config.Target) (engine.Conn, error) {
	return s.lazy(ctx, t, route.AlertMode(t, s.terminal))
}

// probe is conn without the alert: ping reports a dead route, it does not ask for a fix.
func (s *session) probe(ctx context.Context, t *config.Target) (engine.Conn, error) {
	return s.lazy(ctx, t, route.AlertOff)
}

func (s *session) lazy(ctx context.Context, t *config.Target, alert string) (engine.Conn, error) {
	s.mu.Lock()
	lc := s.conns[t.ID()]
	if lc == nil {
		lc = &lazyConn{}
		s.conns[t.ID()] = lc
	}
	s.touched[t.DB] = true
	s.mu.Unlock()
	lc.once.Do(func() { lc.c, lc.err = connect(ctx, t, alert) })
	return lc.c, lc.err
}

// connect opens t; while the route is blocked and the person answers Retry (or runs the fix)
// it tries again, so the agent's call succeeds without a new turn.
func connect(ctx context.Context, t *config.Target, alert string) (engine.Conn, error) {
	c, err := open(ctx, t)
	var b *route.Blocked
	if !errors.As(err, &b) || alert == route.AlertOff {
		return c, err
	}
	if alert == route.AlertNotify {
		route.Notify(b)
		return nil, b
	}
	deadline := time.Now().Add(t.AlertTimeout)
	for route.Ask(ctx, b, deadline) {
		if c, err = open(ctx, t); !errors.As(err, &b) {
			return c, err
		}
	}
	return nil, b
}

// open connects to t. A dead route must reach the person fast (R4), so the preconditions (VPN
// checks, cached for a minute when they pass) run beside the first attempt: one that is down
// while the attempt is still going after 1.5 s is the answer. After a failure the path is
// diagnosed first, and only a failure nothing explains is tried once more.
func open(ctx context.Context, t *config.Target) (engine.Conn, error) {
	pre := make(chan preResult, 1)
	go func() {
		b, cached := route.Preconditions(ctx, t, true)
		pre <- preResult{b, cached}
	}()
	got := make(chan attemptResult, 1)
	go func() {
		c, err := attempt(ctx, t)
		got <- attemptResult{c, err}
	}()
	var r attemptResult
	var p *preResult
	select {
	case r = <-got:
	case first := <-pre:
		p = &first
		if p.down == nil {
			r = <-got
			break
		}
		select {
		case r = <-got:
		case <-time.After(1500 * time.Millisecond):
			go func() { // the attempt is left to finish on its own; close what it opens
				if late := <-got; late.c != nil {
					late.c.Close()
				}
			}()
			return nil, p.down
		}
	}
	if r.err == nil {
		return r.c, nil
	}
	var b *route.Blocked
	if !errors.As(r.err, &b) && engine.KindOf(r.err) != engine.KindRoute {
		return nil, loginProblem(t, r.err)
	}
	if p == nil {
		first := <-pre
		p = &first
	}
	if p.down == nil && p.cached {
		p.down, _ = route.Preconditions(ctx, t, false)
	}
	switch {
	case p.down != nil:
		return nil, p.down
	case b != nil:
		b.Target = t.ID()
		return nil, b
	}
	if b := route.Diagnose(ctx, t, r.err); b != nil {
		return nil, b
	}
	time.Sleep(time.Second) // nothing explains it: a transient failure gets one more try
	c, err := attempt(ctx, t)
	if err == nil {
		return c, nil
	}
	if engine.KindOf(err) == engine.KindRoute {
		return nil, fmt.Errorf("%s: cannot connect: %w", t.ID(), err)
	}
	return nil, loginProblem(t, err)
}

type preResult struct {
	down   *route.Blocked
	cached bool
}

type attemptResult struct {
	c   engine.Conn
	err error
}

// attempt routes to t and opens its engine once.
func attempt(ctx context.Context, t *config.Target) (engine.Conn, error) {
	addr, err := route.Prepare(ctx, t)
	if err != nil {
		return nil, err
	}
	return engine.Open(ctx, t, addr)
}

// loginProblem turns a refused login or a missing database into a block for the person; other
// errors pass as they are.
func loginProblem(t *config.Target, err error) error {
	switch engine.KindOf(err) {
	case engine.KindAuth:
		return &route.Blocked{Target: t.ID(), What: "the database refused the login", Why: err.Error(), Fix: "check the user and password in the env file the config names for " + t.ID(), Code: "auth"}
	case engine.KindNoDB:
		return &route.Blocked{Target: t.ID(), What: "the database does not exist there", Why: err.Error(), Fix: "check database/path for " + t.ID() + " in dbmap.toml", Code: "nodb"}
	case engine.KindSetup:
		var e *engine.Error
		errors.As(err, &e)
		return &route.Blocked{Target: t.ID(), What: "the connection settings do not fit the server", Why: e.Msg, Fix: e.Hint, Code: "setup"}
	}
	return err
}

// catalog returns the target's names. verify makes sure the cache matches the database now:
// a cheap fingerprint decides whether to read the catalog again. Introspection runs under a
// lock, so concurrent sessions wait for one reader and share its result.
func (s *session) catalog(ctx context.Context, t *config.Target, verify bool) (*catalog.Catalog, error) {
	key := t.DB + "." + t.Env
	if t.Sub != "" {
		key += "." + t.Sub
	}
	s.mu.Lock()
	if c := s.catalogs[key]; c != nil && (!verify || time.Since(c.Fetched) < time.Minute) {
		s.mu.Unlock()
		return c, nil
	}
	s.mu.Unlock()
	path := catalog.Path(config.CacheDir(), s.p.Name, key)
	cached := catalog.Load(path)
	if cached != nil && (!verify || time.Since(cached.Fetched) < time.Minute) {
		return s.keep(key, cached), nil
	}
	c, err := s.conn(ctx, t)
	if err != nil {
		if cached != nil {
			return s.keep(key, cached), nil // labeled by its age where shown
		}
		return nil, err
	}
	asked := time.Now()
	unlock, err := config.Lock(path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if fresh := catalog.Load(path); fresh != nil && fresh.Fetched.After(asked.Add(-time.Minute)) {
		return s.keep(key, fresh), nil // another session refreshed it while we waited
	} else if fresh != nil {
		cached = fresh
	}
	if cached != nil {
		if fp, err := c.Fingerprint(ctx); err == nil && fp == cached.Fingerprint {
			cached.Fetched = time.Now()
			s.save(path, cached)
			return s.keep(key, cached), nil
		}
	}
	cat, err := c.Catalog(ctx)
	if err != nil {
		return nil, err
	}
	s.save(path, cat)
	return s.keep(key, cat), nil
}

func (s *session) keep(key string, c *catalog.Catalog) *catalog.Catalog {
	s.mu.Lock()
	s.catalogs[key] = c
	s.mu.Unlock()
	return c
}

func (s *session) save(path string, c *catalog.Catalog) {
	if b, err := c.Data(); err == nil {
		_ = config.WriteAtomic(path, b) // a cache that cannot be written is only slower next time
	}
}

// pendingNotes is the "read first" part of the notes of each database this call touched for
// the first time in this agent session. Without a session id nothing is shown automatically.
func (s *session) pendingNotes() string {
	if s.agent == "" {
		return ""
	}
	var out strings.Builder
	for db := range s.touched {
		d := s.p.DBs[db]
		if d == nil {
			continue
		}
		learned := s.findingsText(db, 8)
		if d.Notes == "" && learned == "" {
			continue
		}
		mark := filepath.Join(config.StateDir(), "seen", safeName(s.agent))
		key := s.p.Root + "|" + db
		if seen(mark, key) {
			continue
		}
		if d.Notes != "" {
			if text, err := os.ReadFile(abs(s.p, d.Notes)); err == nil {
				fmt.Fprintf(&out, "\n-- notes on %s (first use this session; dbmap notes %s for all of it):\n%s\n", db, db, readFirst(string(text)))
			}
		}
		if learned != "" {
			out.WriteString("\n" + learned)
		}
		_ = config.AppendLine(mark, []byte(key))
	}
	return out.String()
}

func seen(path, key string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if l == key {
			return true
		}
	}
	return false
}

// readFirst is the part of a notes file before its second heading (the title and the text
// under it), cut to ~1500 characters.
func readFirst(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	var keep []string
	headings := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "#") {
			headings++
			if headings > 1 {
				break
			}
		}
		keep = append(keep, l)
	}
	s := strings.TrimSpace(strings.Join(keep, "\n"))
	if len(s) > 1500 {
		s = s[:1500] + "…"
	}
	return s
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '.' {
			return '_'
		}
		return r
	}, s)
}

// abs resolves a path from the config against the project root.
func abs(p *config.Project, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	if strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, path[2:])
	}
	return filepath.Join(p.Root, path)
}
