package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
)

func TestNewer(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{{"0.3.0", "0.2.0", true}, {"0.2.0", "0.2.0", false}, {"0.10.0", "0.9.1", true}, {"1", "0.9.9", true}, {"", "0.2.0", false}, {"0.2.1", "0.3.0", false}}
	for _, c := range cases {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestEmptyish(t *testing.T) {
	cases := []struct {
		rows [][]any
		want bool
	}{
		{nil, true},
		{[][]any{{json.Number("0")}}, true},
		{[][]any{{nil, false, json.Number("0")}}, true},
		{[][]any{{json.Number("3")}}, false},
		{[][]any{{"Ana Co"}}, false},
		{[][]any{{json.Number("0")}, {json.Number("0")}}, false},
	}
	for _, c := range cases {
		if got := emptyish(&engine.Result{Rows: c.rows}); got != c.want {
			t.Errorf("emptyish(%v) = %v", c.rows, got)
		}
	}
}

func TestPromptNote(t *testing.T) {
	t.Setenv("DBMAP_HOME", t.TempDir())
	t.Setenv("DBMAP_UPDATE_CHECK", "")
	root := t.TempDir()
	repo := filepath.Join(root, "api-server")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "CLAUDE.md"), []byte("## Databases: dbmap\n\n<!-- dbmap prompt 1: ... -->\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(prompt), 0o644); err != nil {
		t.Fatal(err)
	}
	note := promptNote(&config.Project{Root: root})
	if !strings.Contains(note, filepath.Join(repo, "CLAUDE.md")) || strings.Contains(note, "AGENTS.md") {
		t.Errorf("want only the older copy named, got %q", note)
	}
	if again := promptNote(&config.Project{Root: root}); again != "" {
		t.Errorf("once a day, got %q", again)
	}
}
