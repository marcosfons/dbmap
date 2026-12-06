package postgres

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/engine"
)

// psqlTransport runs psql through a command (locally or over ssh), one process per call, the
// script on stdin. The ssh master connection makes each process cheap after the first.
type psqlTransport struct{ argv []string }

func newPsql(argv []string) *psqlTransport { return &psqlTransport{argv: argv} }

func (p *psqlTransport) close() {}

// run appends psql's flags to the command line (its last argument is a shell command) and feeds
// it the script.
func (p *psqlTransport) run(ctx context.Context, flags, script string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	argv := append([]string(nil), p.argv...)
	argv[len(argv)-1] += " " + flags
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = strings.NewReader(script)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, psqlErr(errb.String(), err)
	}
	return out.Bytes(), nil
}

func header(s session) string {
	var b strings.Builder
	if s.readOnly {
		b.WriteString("BEGIN READ ONLY;\n")
	} else {
		b.WriteString("BEGIN;\n")
	}
	for _, q := range s.setup {
		b.WriteString(q + ";\n")
	}
	return b.String()
}

var timing = regexp.MustCompile(`(?m)^Time: ([\d.]+) ms.*$`)

func (p *psqlTransport) query(ctx context.Context, s session, sql string, fetch int) (*table, error) {
	script := header(s)
	if fetch > 0 {
		script += sql + ";\n\\timing on\nFETCH " + strconv.Itoa(fetch) + " FROM dbmap_c;\n\\timing off\n"
	} else {
		script += sql + ";\n"
	}
	script += "ROLLBACK;\n"
	out, err := p.run(ctx, "-X -q --csv -v ON_ERROR_STOP=1 -v VERBOSITY=verbose", script, s.timeout)
	if err != nil {
		return nil, err
	}
	tb := &table{}
	if m := timing.FindSubmatch(out); m != nil {
		ms, _ := strconv.ParseFloat(string(m[1]), 64)
		tb.took = time.Duration(ms * float64(time.Millisecond))
		out = timing.ReplaceAll(out, nil)
	}
	r := csv.NewReader(bytes.NewReader(out))
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("reading psql output: %w", err)
	}
	if len(recs) == 0 {
		return tb, nil
	}
	tb.cols = recs[0]
	for _, rec := range recs[1:] {
		row := make([]*string, len(rec))
		for i := range rec {
			v := rec[i]
			row[i] = &v // psql's CSV cannot tell NULL from ''; values that matter come as JSON
		}
		tb.rows = append(tb.rows, row)
	}
	return tb, nil
}

func (p *psqlTransport) exec(ctx context.Context, s session, stmts []string, commit bool) ([]*engine.Result, error) {
	script := header(s) + strings.Join(stmts, ";\n") + ";\n"
	if commit {
		script += "COMMIT;\n"
	} else {
		script += "ROLLBACK;\n"
	}
	out, err := p.run(ctx, "-X -v ON_ERROR_STOP=1 -v VERBOSITY=verbose", script, s.timeout)
	if err != nil {
		return nil, err
	}
	return []*engine.Result{{Tag: trimTags(out)}}, nil
}

var (
	psqlPrefix = regexp.MustCompile(`(?m)^psql:<stdin>:\d+: `)
	errLine    = regexp.MustCompile(`(?m)^(?:ERROR|FATAL):\s+(?:([0-9A-Z]{5}): )?(.*)$`)
	field      = func(name string) *regexp.Regexp { return regexp.MustCompile(`(?m)^` + name + `:\s+(.*)$`) }
	detailRe   = field("DETAIL")
	hintRe     = field("HINT")
)

// psqlErr reads psql's stderr into an engine error. What comes before psql (ssh, docker) is a
// route failure; a server error keeps its SQLSTATE.
func psqlErr(stderr string, runErr error) error {
	s := psqlPrefix.ReplaceAllString(stderr, "")
	if m := errLine.FindStringSubmatch(s); m != nil {
		e := &engine.Error{Kind: kindOf(m[1]), Code: m[1], Msg: m[2]}
		if d := detailRe.FindStringSubmatch(s); d != nil {
			e.Detail = d[1]
		}
		if h := hintRe.FindStringSubmatch(s); h != nil {
			e.Hint = h[1]
		}
		if strings.Contains(s, "connection to server") {
			if e.Kind == engine.KindQuery {
				e.Kind = engine.KindRoute
			}
		}
		return e
	}
	msg := strings.TrimSpace(s)
	if msg == "" {
		msg = runErr.Error()
	}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "password authentication failed"):
		return &engine.Error{Kind: engine.KindAuth, Msg: firstLine(msg)}
	case strings.Contains(low, "does not exist") && strings.Contains(low, "database"):
		return &engine.Error{Kind: engine.KindNoDB, Msg: firstLine(msg)}
	}
	// ssh, docker or psql failing to connect: nothing reached the database.
	return &engine.Error{Kind: engine.KindRoute, Msg: firstLine(msg)}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
