package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

const sample = `
env_file = [".env"]
default_db = "erp"
[check.corp]
cmd = "true"
[db.erp]
engine = "postgres"
[db.erp.env.dev]
host = "${PG_HOST}"
user = "${PG_USER:-reader}"
password = "${PG_PASSWORD}"
needs = ["corp", "netbird:acme"]
[db.erp.env.dev.users.admin]
user = "admin"
access = "write"
[db.erp.env.prod]
host = "prod.example"
port = "${PROD_PORT:-6432}"
prod = true
[db.lite]
engine = "sqlite"
[db.lite.env.local]
path = "data/app.db"
`

func TestTargetFillsSecretsAndUsers(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, FileName), sample)
	write(t, filepath.Join(dir, ".env"), "PG_HOST=db.internal\nexport PG_PASSWORD='s;ecret $x'\n# comment\n")
	p, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	tg, err := p.Target("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tg.ID() != "erp.dev" || tg.Conn.Host != "db.internal" || tg.Conn.User != "reader" || tg.Conn.Password != "s;ecret $x" || !tg.ReadOnly {
		t.Fatalf("got %+v", tg)
	}
	admin, err := p.Target("erp", "dev", "admin")
	if err != nil || admin.Conn.User != "admin" || admin.ReadOnly || admin.ID() != "erp.dev@admin" {
		t.Fatalf("admin: %+v %v", admin, err)
	}
	lite, _ := p.Target("lite", "", "")
	if lite.Conn.Path != filepath.Join(dir, "data/app.db") {
		t.Fatalf("sqlite path not made absolute: %s", lite.Conn.Path)
	}
	if prod, err := p.Target("erp", "prod", ""); err != nil || prod.Conn.Port != 6432 {
		t.Fatalf("port from a variable's default: %+v %v", prod, err)
	}
	if d := p.DBs["erp"].DefaultEnv; d != "dev" {
		t.Fatalf("default env should never be prod, got %s", d)
	}
}

func TestMissingVariableIsNamed(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, FileName), sample)
	write(t, filepath.Join(dir, ".env"), "PG_HOST=x\n")
	p, _ := Load(dir)
	_, err := p.Target("", "", "")
	if err == nil || !strings.Contains(err.Error(), "PG_PASSWORD") {
		t.Fatalf("want an error naming PG_PASSWORD, got %v", err)
	}
}

func TestUnknownKeysAndNeedsAreRefused(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, FileName), "[db.a]\nengine = \"sqlite\"\nhots = 1\n[db.a.env.x]\npath = \"a\"\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "hots") {
		t.Fatalf("want unknown key error, got %v", err)
	}
	write(t, filepath.Join(dir, FileName), "[db.a]\nengine = \"sqlite\"\n[db.a.env.x]\npath = \"a\"\nneeds = [\"vpn\"]\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "vpn") {
		t.Fatalf("want undeclared check error, got %v", err)
	}
}

// TestFindByScope covers the folders a call comes from: inside, a parent the scope claims, a
// cousin, and two projects claiming the same folder.
func TestFindByScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DBMAP_HOME", filepath.Join(home, "dbmap"))
	apps := filepath.Join(home, "apps")
	dba := filepath.Join(apps, "acme", "dba")
	write(t, filepath.Join(dba, FileName), "name = \"acme\"\n[db.a]\nengine = \"sqlite\"\n[db.a.env.x]\npath = \"a\"\n")
	deep := filepath.Join(apps, "globex", "database", "dba")
	write(t, filepath.Join(deep, FileName), "name = \"globex\"\nscope = [\"../..\"]\n[db.a]\nengine = \"sqlite\"\n[db.a.env.x]\npath = \"a\"\n")
	for _, d := range []string{dba, deep} {
		if _, err := Find(d, ""); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]string{
		filepath.Join(dba, "sub"):                    "acme",
		filepath.Join(apps, "acme", "api-server"):    "acme",
		filepath.Join(apps, "globex"):                "globex",
		filepath.Join(apps, "globex", "apps", "web"): "globex",
	}
	for cwd, want := range cases {
		_ = os.MkdirAll(cwd, 0o755)
		p, err := Find(cwd, "")
		if err != nil || p.Name != want {
			t.Errorf("from %s: want %s, got %v %v", cwd, want, p, err)
		}
	}
	if _, err := Find(home, ""); err == nil {
		t.Error("a folder no scope covers must not resolve")
	}
	if p, err := Find(home, "acme"); err != nil || p.Name != "acme" {
		t.Errorf("explicit name: %v %v", p, err)
	}
	other := filepath.Join(apps, "acme", "other")
	write(t, filepath.Join(other, FileName), "name = \"other\"\n[db.a]\nengine = \"sqlite\"\n[db.a.env.x]\npath = \"a\"\n")
	if _, err := Find(other, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(filepath.Join(apps, "acme", "api-server"), ""); err == nil || !strings.Contains(err.Error(), "several") {
		t.Errorf("two projects with the same scope must be ambiguous, got %v", err)
	}
}

func TestPresetResolves(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, FileName), `[db.shop]
engine = "postgres"
[db.shop.env.dev]
host = "dev-vm"
[db.shop.env.dev.users.app]
user = "shop_app"
[db.shop.as.tenant]
user = "app"
role = "shop_api"
params = ["org", "person"]
set = { "app.org" = ":org", "app.person" = ":person", "app.channel" = "web" }
`)
	p, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := p.DBs["shop"].Resolve("tenant=11,22")
	if err != nil || a.Role != "shop_api" || a.User != "app" || a.Settings["app.org"] != "11" || a.Settings["app.person"] != "22" || a.Settings["app.channel"] != "web" {
		t.Fatalf("%+v %v", a, err)
	}
	if a, _ := p.DBs["shop"].Resolve("tenant=11"); a.Settings["app.person"] != "" || len(a.Settings) != 2 {
		t.Fatalf("a param left out is not set: %+v", a.Settings)
	}
	if _, err := p.DBs["shop"].Resolve("tenant=1,2,3"); err == nil || !strings.Contains(err.Error(), "TENANT") && !strings.Contains(err.Error(), "ORG,PERSON") {
		t.Fatalf("too many values: %v", err)
	}
	if _, err := p.DBs["shop"].Resolve("admin"); err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Fatalf("unknown preset names the known ones: %v", err)
	}
	write(t, filepath.Join(dir, FileName), "[db.a]\nengine = \"sqlite\"\n[db.a.env.x]\npath = \"a\"\n[db.a.as.t]\nset = { \"x.y\" = \":org\" }\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), ":org") {
		t.Fatalf("a setting from an undeclared param: %v", err)
	}
}

// TestMovedProject: a dbmap.toml moved to another folder of the same project must not leave its
// old registry entry claiming the scope (every call there failed to open the missing file).
func TestMovedProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DBMAP_HOME", filepath.Join(home, "dbmap"))
	root := filepath.Join(home, "work", "acme")
	cfg := "name = \"acme\"\nscope = [%q]\n[db.a]\nengine = \"sqlite\"\n[db.a.env.x]\npath = \"a\"\n"
	write(t, filepath.Join(root, FileName), fmt.Sprintf(cfg, "."))
	if _, err := Find(root, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, FileName)); err != nil {
		t.Fatal(err)
	}
	dba := filepath.Join(root, "database", "dba")
	write(t, filepath.Join(dba, FileName), fmt.Sprintf(cfg, "../.."))
	if _, err := Find(dba, ""); err != nil {
		t.Fatal(err)
	}
	api := filepath.Join(root, "api")
	_ = os.MkdirAll(api, 0o755)
	p, err := Find(api, "")
	if err != nil || p.Root != dba {
		t.Fatalf("want the moved project at %s, got %v %v", dba, p, err)
	}
	for _, e := range readRegistry().Project {
		if e.Root == root {
			t.Error("the entry whose dbmap.toml is gone must leave the registry")
		}
	}
}
