package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubstitute(t *testing.T) {
	text := "-- :'skip' in a comment\nSELECT :'name', :\"col\", x::int, ':''name''', $$:name$$, :limit FROM t WHERE a = :'name' AND b = :unknown"
	out, refs, missing := substitute(text, map[string]string{"name": "Ana's", "col": "display name", "limit": "5"})
	want := "-- :'skip' in a comment\nSELECT 'Ana''s', \"display name\", x::int, ':''name''', $$:name$$, 5 FROM t WHERE a = 'Ana''s' AND b = :unknown"
	if out != want || len(missing) != 0 || strings.Join(refs, ",") != "name,col,limit" {
		t.Fatalf("got\n%s\nrefs %v missing %v", out, refs, missing)
	}
	if _, _, missing := substitute("SELECT :'day'", nil); len(missing) != 1 || missing[0] != "day" {
		t.Fatalf("missing: %v", missing)
	}
}

func TestHeader(t *testing.T) {
	h := readHeader("-- title: Open invoices\n-- default: status=open days=30\n-- timeout: 3m\n-- role: shop_api\n-- chart: bar label=x\n-- What is still open, by customer.\nSELECT 1")
	if h.title != "Open invoices" || h.defaults["status"] != "open" || h.defaults["days"] != "30" || h.timeout.Minutes() != 3 || h.role != "shop_api" || len(h.help) != 1 {
		t.Fatalf("%+v", h)
	}
}

func TestSavedQueriesAndOutputFile(t *testing.T) {
	dir := project(t)
	cfg, _ := os.ReadFile(filepath.Join(dir, "dbmap.toml"))
	_ = os.WriteFile(filepath.Join(dir, "dbmap.toml"), []byte(strings.Replace(string(cfg), "engine = \"sqlite\"\n", "engine = \"sqlite\"\nqueries = \"queries\"\n", 1)), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "queries", "crm"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "queries", "crm", "members.sql"), []byte("-- title: Members of an organization\n-- default: org=1\nSELECT email FROM member WHERE organization_id = :'org'\n"), 0o644)

	out, code := call("queries")
	if code != 0 || !strings.Contains(out, "crm/members org=1 - Members of an organization") {
		t.Fatalf("list: %d %s", code, out)
	}
	if out, code = call("crm/members"); code != 0 || !strings.Contains(out, "ana@example.com") || strings.Contains(out, "bruno") {
		t.Fatalf("default: %d %s", code, out)
	}
	if out, code = call("crm/members", "org=2", "c", "member"); code != 0 || !strings.Contains(out, "bruno@example.com") || !strings.Contains(out, "== c member") {
		t.Fatalf("param, then another item: %d %s", code, out)
	}
	if out, _ = call("crm/members", "table=x"); !strings.Contains(out, "no parameter table") {
		t.Fatalf("a param named like a keyword is still a param: %s", out)
	}
	if out, code = call("crm/members", "orgg=2"); code != 1 || !strings.Contains(out, "no parameter orgg") {
		t.Fatalf("unknown param: %d %s", code, out)
	}
	if out, code = call("SELECT * FROM member ORDER BY id", "-o", "out/members.csv"); code != 0 || !strings.Contains(out, "-- 2 rows, 3 columns (id, organization_id, email) → out/members.csv") {
		t.Fatalf("-o: %d %s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out", "members.csv")); !strings.Contains(string(b), "2,2,bruno@example.com") {
		t.Fatalf("csv file: %s", b)
	}
	if _, code = call("SELECT * FROM member ORDER BY id", "-o", "out/members.txt"); code != 0 {
		t.Fatal(code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out", "members.txt")); !strings.Contains(string(b), "bruno@example.com") {
		t.Fatalf("a table file has every row: %s", b)
	}
}

func TestLearnShowsWithNotes(t *testing.T) {
	dir := project(t)
	if out, code := call("learn", "member.email is lowercase everywhere (checked: SELECT count(*) WHERE email <> lower(email) = 0)"); code != 0 || !strings.Contains(out, "learned about app (1 findings") {
		t.Fatalf("learn: %d %s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "learned.tsv")); !strings.HasPrefix(string(b), "app\t") {
		t.Fatalf("file: %q", b)
	}
	if out, _ := call("notes"); !strings.Contains(out, "member.email is lowercase everywhere") {
		t.Fatalf("notes: %s", out)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s1")
	if out, _ := call("SELECT 1 AS one"); !strings.Contains(out, "learned about app") {
		t.Fatalf("first touch of the session: %s", out)
	}
	if out, _ := call("SELECT 1 AS one"); strings.Contains(out, "learned about app") {
		t.Fatalf("shown once per session: %s", out)
	}
}
