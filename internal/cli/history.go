package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/render"
)

// entry is one line of history.jsonl. It records what a future benchmark of dbmap needs (calls,
// errors, output size, time) and never a secret: SQL as written, targets by name.
type entry struct {
	At      time.Time `json:"at"`
	Agent   string    `json:"agent,omitempty"`
	Project string    `json:"project"`
	Target  string    `json:"target,omitempty"`
	Cmd     string    `json:"cmd"`
	Args    string    `json:"args"`
	OK      bool      `json:"ok"`
	Err     string    `json:"err,omitempty"`
	Rows    int       `json:"rows,omitempty"`
	Chars   int       `json:"chars"`
	Ms      int64     `json:"ms"`
	Items   int       `json:"items"` // items in the same call
	TTY     bool      `json:"tty,omitempty"`
}

func historyPath() string { return filepath.Join(config.StateDir(), "history.jsonl") }

func (s *session) saveHistory(items []item, results []*result) {
	for k, it := range items {
		if it.cmd == "h" {
			continue
		}
		r := results[k]
		target := ""
		if t, err := s.target(it); err == nil && dbCommands[it.cmd] {
			target = t.ID()
		}
		e := entry{At: time.Now(), Agent: s.agent, Project: s.p.Name, Target: target, Cmd: it.cmd,
			Args: render.Cut(strings.Join(it.args, " "), 2000), OK: r.ok, Err: r.meta.errKind, Rows: r.meta.rows,
			Chars: r.out.Len(), Ms: r.meta.took.Milliseconds(), Items: len(items), TTY: s.terminal}
		if b, err := json.Marshal(e); err == nil {
			_ = config.AppendLine(historyPath(), b) // history never fails a call
		}
	}
}

// history lists this agent's recent calls in this project: h, h failed, h slow, h TEXT.
func (s *session) history(it item, w io.Writer) error {
	f, err := os.Open(historyPath())
	if err != nil {
		fmt.Fprintln(w, "(no history yet)")
		return nil
	}
	defer f.Close()
	filter := strings.Join(it.args, " ")
	var list []entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e entry
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Project != s.p.Name || (s.agent != "" && e.Agent != s.agent) {
			continue
		}
		switch filter {
		case "", "slow":
		case "failed":
			if e.OK {
				continue
			}
		default:
			if !strings.Contains(strings.ToLower(e.Args), strings.ToLower(filter)) {
				continue
			}
		}
		list = append(list, e)
	}
	if filter == "slow" {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Ms > list[j].Ms })
		list = first(list, 15)
	} else {
		list = lastN(list, 15)
	}
	for _, e := range list {
		status := "ok"
		if !e.OK {
			status = "FAILED " + e.Err
		}
		fmt.Fprintf(w, "%s %s %s %dms %s: %s\n", e.At.Local().Format("15:04:05"), firstNonEmpty(e.Target, "-"), status, e.Ms, e.Cmd, render.Cut(oneLine(e.Args), 120))
	}
	if len(list) == 0 {
		fmt.Fprintln(w, "(nothing matches)")
	}
	return nil
}
