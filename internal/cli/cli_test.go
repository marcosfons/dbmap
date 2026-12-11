package cli

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcosfons/dbmap/internal/catalog"
	"github.com/marcosfons/dbmap/internal/config"
	"github.com/marcosfons/dbmap/internal/engine"
	_ "github.com/marcosfons/dbmap/internal/engine/postgres"
	_ "github.com/marcosfons/dbmap/internal/engine/sqlite"
)

// project makes a scratch project with a SQLite database and runs from inside it.
func project(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DBMAP_HOME", filepath.Join(dir, "home"))
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("DBMAP_SESSION", "")
	t.Setenv("DBMAP_ALERT", "off") // a blocked route in a test must never open a dialog
	db, err := sql.Open("sqlite", filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TABLE organization (id INTEGER PRIMARY KEY, display_name TEXT NOT NULL)",
		"CREATE TABLE member (id INTEGER PRIMARY KEY, organization_id INTEGER REFERENCES organization(id), email TEXT)",
		"INSERT INTO organization VALUES (1, 'Ana Co'), (2, 'Bruno Ltd')",
		"INSERT INTO member VALUES (1, 1, 'ana@example.com'), (2, 2, 'bruno@example.com')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	cfg := "default_db = \"app\"\n[db.app]\nengine = \"sqlite\"\n[db.app.env.local]\npath = \"app.db\"\n[db.app.env.rw]\npath = \"app.db\"\naccess = \"write\"\n"
	if err := os.WriteFile(filepath.Join(dir, "dbmap.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return dir
}

func call(args ...string) (string, int) {
	var out bytes.Buffer
	code := Main(args, strings.NewReader(""), &out, &out)
	return out.String(), code
}

func TestQueryAndLookup(t *testing.T) {
	project(t)
	out, code := call("SELECT display_name FROM organization ORDER BY id; SELECT count(*) AS n FROM member", "c", "member", "email")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{"== SELECT display_name", "Ana Co", "(2 rows)", "== c member email", "email TEXT", "read it whole"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "organization_id") {
		t.Errorf("c with a column filter printed other columns:\n%s", out)
	}
	out, _ = call("c", "member")
	if !strings.Contains(out, "organization_id INTEGER → organization") {
		t.Errorf("foreign key not marked:\n%s", out)
	}
}

func TestErrorsCarryHints(t *testing.T) {
	project(t)
	out, code := call("SELECT o.display_nam FROM organization o")
	if code != 1 || !strings.Contains(out, "did you mean: organization.display_name") || !strings.Contains(out, "columns of organization") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestWritesNeedConsent(t *testing.T) {
	project(t)
	if out, code := call("UPDATE member SET email = 'x' WHERE id = 1"); code != 1 || !strings.Contains(out, "--write") {
		t.Fatalf("a write without --write: %d %s", code, out)
	}
	if out, code := call("UPDATE member SET email = 'x' WHERE id = 1", "--write"); code != 1 || !strings.Contains(out, "read only") {
		t.Fatalf("a write on a read env: %d %s", code, out)
	}
	if out, code := call("rw", "UPDATE member SET email = 'x'", "--write"); code != 1 || !strings.Contains(out, "no WHERE") {
		t.Fatalf("no WHERE: %d %s", code, out)
	}
	if out, code := call("rw", "try", "DELETE FROM member WHERE id = 1", "SELECT count(*) AS n FROM member"); code != 0 || !strings.Contains(out, "rolled back") {
		t.Fatalf("try: %d %s", code, out)
	}
	if out, _ := call("SELECT count(*) AS n FROM member"); !strings.Contains(out, "2") {
		t.Fatalf("try did not roll back: %s", out)
	}
}

func TestScript(t *testing.T) {
	project(t)
	var out bytes.Buffer
	script := "c organization\nrw SELECT id\n  FROM member\n  WHERE id = 2;\n-x SELECT * FROM organization WHERE id = 1;\n"
	code := Main(nil, strings.NewReader(script), &out, &out)
	s := out.String()
	if code != 0 || !strings.Contains(s, "== app.rw: SELECT id FROM member WHERE id = 2") || !strings.Contains(s, "display_name | Ana Co") {
		t.Fatalf("exit %d:\n%s", code, s)
	}
}

// TestScriptAfterEnv checks that envs given on the command line hold for a script on stdin, and
// that a line naming its own env still wins.
func TestScriptAfterEnv(t *testing.T) {
	project(t)
	for _, args := range [][]string{{"rw"}, {"@app", "rw"}, {"-n", "5", "app.rw"}} {
		var out bytes.Buffer
		script := "SELECT count(*) AS n FROM member;\nc organization\nlocal SELECT display_name FROM organization WHERE id = 1;\n"
		code := Main(args, strings.NewReader(script), &out, &out)
		s := out.String()
		for _, want := range []string{"== app.rw: SELECT count(*)", "== app.rw: c organization", "== app.local: SELECT display_name", "Ana Co"} {
			if code != 0 || !strings.Contains(s, want) {
				t.Fatalf("%v: exit %d, missing %q:\n%s", args, code, want, s)
			}
		}
	}
	if out, code := call("rw"); code != 2 || !strings.Contains(out, "nothing to run") {
		t.Fatalf("an env alone with no script: %d %s", code, out)
	}
}

// TestScriptCommandLines checks a script line written like a command line: a quoted statement
// after plan or wait, and flags after the command's words.
func TestScriptCommandLines(t *testing.T) {
	project(t)
	var out bytes.Buffer
	script := "wait \"SELECT count(*) AS n FROM member\" --until \">= 2\" --timeout 5s\nc organization\nfind display -x\n"
	code := Main(nil, strings.NewReader(script), &out, &out)
	s := out.String()
	if code != 0 || !strings.Contains(s, "met after") || !strings.Contains(s, "== c organization") || !strings.Contains(s, "== find display") || strings.Contains(s, "find -x") {
		t.Fatalf("exit %d:\n%s", code, s)
	}
}

func TestUnknownWordSuggests(t *testing.T) {
	project(t)
	if out, code := call("fnd", "x"); code != 2 || !strings.Contains(out, "did you mean find") {
		t.Fatalf("%d %s", code, out)
	}
}

// TestHeal checks the rewrite logic offline: Postgres's parser finds the span, a catalog gives
// the one candidate.
func TestHeal(t *testing.T) {
	p := &config.Project{Name: "x", DefaultDB: "pg", DBs: map[string]*config.DB{"pg": {Engine: "postgres"}}}
	s := newSession(p)
	tg := &config.Target{Engine: "postgres", DB: "pg", Env: "dev"}
	cat := &catalog.Catalog{Tables: []*catalog.Table{
		{Schema: "crm", Name: "customer", Columns: []catalog.Column{{Name: "id"}, {Name: "name"}, {Name: "email"}}},
		{Schema: "sales", Name: "invoice", Columns: []catalog.Column{{Name: "memo"}, {Name: "customer_id"}}},
	}}
	ctx := context.Background()
	fixed, note := s.fix(ctx, tg, cat, "SELECT c.email FROM public.customer c", &engine.Error{Msg: `relation "public.customer" does not exist`})
	if fixed != "SELECT c.email FROM crm.customer c" || !strings.Contains(note, "→ crm.customer") {
		t.Fatalf("table: %q %q", fixed, note)
	}
	fixed, _ = s.fix(ctx, tg, cat, "SELECT c.emal FROM crm.customer c WHERE c.emal <> 'c.emal'", &engine.Error{Msg: `column c.emal does not exist`})
	if fixed != "SELECT c.email FROM crm.customer c WHERE c.email <> 'c.emal'" {
		t.Fatalf("column: %q", fixed)
	}
	if fixed, _ = s.fix(ctx, tg, cat, "SELECT nam FROM crm.customer c JOIN sales.invoice i ON true", &engine.Error{Msg: `column "nam" does not exist`}); fixed != "SELECT name FROM crm.customer c JOIN sales.invoice i ON true" {
		t.Fatalf("unqualified: %q", fixed)
	}
	if fixed, _ = s.fix(ctx, tg, cat, "SELECT count(*) FROM sales.invoce i", &engine.Error{Msg: `relation "sales.invoce" does not exist`}); fixed != "SELECT count(*) FROM sales.invoice i" {
		t.Fatalf("misspelled table: %q", fixed)
	}
	if fixed, _ = s.fix(ctx, tg, cat, "SELECT count(*) FROM crm.invoce", &engine.Error{Msg: `relation "crm.invoce" does not exist`}); fixed != "" {
		t.Fatalf("a near table in another schema than the one written must not rewrite: %q", fixed)
	}
	if fixed, _ = s.fix(ctx, tg, cat, "SELECT c.zzz FROM crm.customer c", &engine.Error{Msg: `column c.zzz does not exist`}); fixed != "" {
		t.Fatalf("no candidate must not rewrite: %q", fixed)
	}
}

// TestAround checks what t and around tell about what acts on a table, on SQLite: triggers
// (bookkeeping folded), keys that cascade, and the views and triggers elsewhere that use it.
func TestAround(t *testing.T) {
	dir := project(t)
	db, err := sql.Open("sqlite", filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"ALTER TABLE organization ADD COLUMN updated_at TEXT",
		"ALTER TABLE organization ADD COLUMN members INTEGER NOT NULL DEFAULT 0",
		"CREATE TABLE badge (member_id INTEGER REFERENCES member(id) ON DELETE CASCADE, name TEXT)",
		"CREATE TRIGGER organization_touch AFTER UPDATE ON organization BEGIN UPDATE organization SET updated_at = CURRENT_TIMESTAMP WHERE id = NEW.id; END",
		"CREATE TRIGGER member_count AFTER INSERT ON member BEGIN UPDATE organization SET members = members + 1 WHERE id = NEW.organization_id; END",
		"CREATE VIEW member_email AS SELECT m.email, o.display_name FROM member m JOIN organization o ON o.id = m.organization_id",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()

	out, code := call("t", "organization", "member")
	for _, want := range []string{
		"trigger bookkeeping: organization_touch (sets updated_at)",
		"written by trigger member_count on member",
		"read by view member_email",
		"trigger member_count: after insert, each row",
		"cascade → badge (member_id) on delete cascade",
		"(dbmap around organization: each one whole)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("t: missing %q in:\n%s", want, out)
		}
	}
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	out, code = call("around", "organization", "member_email")
	for _, want := range []string{
		"-- triggers (1)", "organization_touch [bookkeeping: sets updated_at]", "CREATE TRIGGER organization_touch",
		"-- used by (2)", "written by trigger member_count on member", "sources in one call: dbmap fn member_count member_email",
		"reads member, organization", "CREATE VIEW member_email",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("around: missing %q in:\n%s", want, out)
		}
	}
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if out, code = call("fn", "member_count", "member_email"); code != 0 || !strings.Contains(out, "== fn member_email") || !strings.Contains(out, "CREATE TRIGGER member_count") {
		t.Fatalf("fn of a trigger and a view in one call: %d\n%s", code, out)
	}
}
