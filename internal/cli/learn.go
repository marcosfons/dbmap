package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
)

// Findings are what an agent learned about a database while working (a trap, a convention, a
// duplicate), recorded with the date and how it was confirmed, so the next session starts
// from it instead of rediscovering it. They point the way; anything that matters is still read
// live. File columns: db, date, finding.

func (s *session) learnedPath() string {
	return abs(s.p, firstNonEmpty(s.p.Learned, "learned.tsv"))
}

type finding struct{ date, text string }

// findings of db, oldest first.
func (s *session) findings(db string) []finding {
	f, err := os.Open(s.learnedPath())
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []finding
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		cols := strings.SplitN(sc.Text(), "\t", 3)
		if len(cols) == 3 && cols[0] == db {
			out = append(out, finding{cols[1], cols[2]})
		}
	}
	return out
}

// learn records a finding about the item's database.
func (s *session) learn(it item, w io.Writer) error {
	t, err := s.target(it)
	if err != nil {
		return err
	}
	text := oneLine(strings.Join(it.args, " "))
	if strings.Contains(text, "\t") {
		return usagef("a finding cannot hold a tab")
	}
	line := strings.Join([]string{t.DB, time.Now().Format("2006-01-02"), text}, "\t")
	if err := config.AppendLine(s.learnedPath(), []byte(line)); err != nil {
		return err
	}
	fmt.Fprintf(w, "learned about %s (%d findings; shown with its notes): %s\n", t.DB, len(s.findings(t.DB)), text)
	return nil
}

// findingsText is the findings of db for printing, the newest n when n > 0.
func (s *session) findingsText(db string, n int) string {
	all := s.findings(db)
	if len(all) == 0 {
		return ""
	}
	shown := all
	if n > 0 && len(all) > n {
		shown = all[len(all)-n:]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "learned about %s (dbmap learn; confirm live before relying on it):\n", db)
	for _, f := range shown {
		fmt.Fprintf(&b, "- %s %s\n", f.date, f.text)
	}
	if len(shown) < len(all) {
		fmt.Fprintf(&b, "(%d older: dbmap notes %s)\n", len(all)-len(shown), db)
	}
	return b.String()
}
