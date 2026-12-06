package cli

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// postgresServer gives a libpq keyword DSN for a server the test may create a database on:
// DBMAP_TEST_POSTGRES when set (a disposable server; the test makes and drops its own
// database), otherwise a throwaway cluster started from the postgres binaries on PATH. Without
// either the test is skipped.
func postgresServer(t *testing.T) map[string]string {
	t.Helper()
	if dsn := os.Getenv("DBMAP_TEST_POSTGRES"); dsn != "" {
		kv := map[string]string{}
		for _, f := range strings.Fields(dsn) {
			k, v, _ := strings.Cut(f, "=")
			kv[k] = v
		}
		return kv
	}
	for _, bin := range []string{"initdb", "pg_ctl", "postgres"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("no Postgres server: put its binaries on PATH or set DBMAP_TEST_POSTGRES")
		}
	}
	dir := t.TempDir()
	data, sock := filepath.Join(dir, "data"), filepath.Join(dir, "s")
	_ = os.Mkdir(sock, 0o700)
	if out, err := exec.Command("initdb", "-D", data, "-U", "postgres", "--auth=trust", "-E", "UTF8").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}
	port := fmt.Sprint(20000 + rand.IntN(20000))
	opts := fmt.Sprintf("-k %s -p %s -c listen_addresses=''", sock, port)
	if out, err := exec.Command("pg_ctl", "-D", data, "-o", opts, "-w", "-l", filepath.Join(dir, "log"), "start").CombinedOutput(); err != nil {
		t.Fatalf("pg_ctl start: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("pg_ctl", "-D", data, "-m", "immediate", "stop").Run() })
	return map[string]string{"host": sock, "port": port, "user": "postgres", "dbname": "postgres"}
}

func dsn(kv map[string]string, db string) string {
	var b strings.Builder
	for k, v := range kv {
		if k != "dbname" {
			fmt.Fprintf(&b, "%s=%s ", k, v)
		}
	}
	return b.String() + "dbname=" + db
}

// TestPostgres runs the whole stack on a scratch database: the fixed shop schema of the docs,
// an app role under row level security, and every command that reaches the server.
func TestPostgres(t *testing.T) {
	srv := postgresServer(t)
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn(srv, srv["dbname"]))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	db := fmt.Sprintf("dbmap_it_%d", rand.IntN(1e9))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP DATABASE "+db+" WITH (FORCE)") })
	shop, err := pgx.Connect(ctx, dsn(srv, db))
	if err != nil {
		t.Fatal(err)
	}
	defer shop.Close(ctx)
	role := db + "_api"
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+role) })
	for _, q := range []string{
		"CREATE SCHEMA crm", "CREATE SCHEMA sales",
		"CREATE TABLE crm.customer (id int PRIMARY KEY, name text NOT NULL, created_at timestamptz NOT NULL DEFAULT now())",
		"CREATE TABLE sales.invoice (id int PRIMARY KEY, customer_id int NOT NULL REFERENCES crm.customer, status text NOT NULL)",
		"CREATE TABLE sales.payment (invoice_id int NOT NULL REFERENCES sales.invoice, paid_at timestamptz NOT NULL)",
		"INSERT INTO crm.customer (id, name) VALUES (1, 'Ana Co'), (2, 'Bruno Ltd')",
		"INSERT INTO sales.invoice VALUES (10, 1, 'open'), (11, 1, 'paid'), (12, 2, 'open')",
		"CREATE ROLE " + role,
		"GRANT USAGE ON SCHEMA crm, sales TO " + role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA crm, sales TO " + role,
		"ALTER TABLE sales.invoice ENABLE ROW LEVEL SECURITY",
		"CREATE POLICY by_customer ON sales.invoice TO " + role + " USING (customer_id = current_setting('app.customer')::int)",
		// What acts on sales.invoice: a bookkeeping trigger, a trigger elsewhere that writes it,
		// a view and a function that read it, a key that cascades from it.
		"ALTER TABLE sales.invoice ADD COLUMN updated_at timestamptz, ADD COLUMN total numeric NOT NULL DEFAULT 0",
		"CREATE TABLE sales.invoice_line (invoice_id int NOT NULL REFERENCES sales.invoice ON DELETE CASCADE, amount numeric NOT NULL)",
		"CREATE FUNCTION public.set_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN NEW.updated_at := now(); RETURN NEW; END$$",
		"CREATE TRIGGER invoice_touch BEFORE UPDATE ON sales.invoice FOR EACH ROW EXECUTE FUNCTION public.set_updated_at()",
		"CREATE FUNCTION sales.recalc_total() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN UPDATE sales.invoice SET total = (SELECT coalesce(sum(amount), 0) FROM sales.invoice_line WHERE invoice_id = NEW.invoice_id) WHERE id = NEW.invoice_id; RETURN NULL; END$$",
		"CREATE TRIGGER line_total AFTER INSERT OR UPDATE ON sales.invoice_line FOR EACH ROW EXECUTE FUNCTION sales.recalc_total()",
		"CREATE VIEW sales.open_invoice AS SELECT i.id, c.name FROM sales.invoice i JOIN crm.customer c ON c.id = i.customer_id WHERE i.status = 'open'",
		"CREATE FUNCTION sales.invoices_of(cid int) RETURNS SETOF sales.invoice LANGUAGE sql STABLE AS 'SELECT * FROM sales.invoice WHERE customer_id = cid'",
	} {
		if _, err := shop.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	dir := t.TempDir()
	t.Setenv("DBMAP_HOME", filepath.Join(dir, "home"))
	t.Setenv("DBMAP_ALERT", "off")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("DBMAP_SESSION", "")
	login := fmt.Sprintf("host = %q\nport = %s\nuser = %q\ndatabase = %q\n", srv["host"], srv["port"], srv["user"], db)
	if pw := srv["password"]; pw != "" {
		login += fmt.Sprintf("password = %q\n", pw)
	}
	cfg := "[db.shop]\nengine = \"postgres\"\n[db.shop.env.dev]\n" + login +
		psqlEnv(db) +
		"[db.shop.env.rw]\naccess = \"write\"\n" + login +
		"[db.shop.as.tenant]\nrole = \"" + role + "\"\nparams = [\"customer\"]\nset = { \"app.customer\" = \":customer\" }\n"
	if err := os.WriteFile(filepath.Join(dir, "dbmap.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	expect := func(code int, want []string, args ...string) string {
		t.Helper()
		out, got := call(args...)
		if got != code {
			t.Errorf("%v: exit %d, want %d:\n%s", args, got, code, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("%v: missing %q in:\n%s", args, w, out)
			}
		}
		return out
	}

	expect(0, []string{"-- ran with public.customer → crm.customer", "Ana Co", "(2 rows)"}, "SELECT name FROM public.customer ORDER BY id")
	expect(1, []string{"paid_at is a column of: sales.payment (joins by invoice_id)"}, "SELECT i.paid_at FROM sales.invoice i")
	expect(0, []string{"customer_id integer NOT NULL → crm.customer"}, "c", "sales.invoice")
	expect(0, []string{"crm.customer"}, "find", "custom")
	expect(0, []string{"trigger bookkeeping: invoice_touch (sets updated_at)", "rls enabled, not forced: the owner bypasses it",
		"policy by_customer (all, to " + role + ") using (customer_id = (current_setting('app.customer'", "cascade → sales.invoice_line (invoice_id) on delete cascade",
		"written by trigger sales.recalc_total() on sales.invoice_line", "read by view sales.open_invoice", "function sales.invoices_of"}, "t", "sales.invoice")
	expect(0, []string{"CREATE TRIGGER line_total AFTER INSERT OR UPDATE ON sales.invoice_line FOR EACH ROW EXECUTE FUNCTION sales.recalc_total()", "BEGIN UPDATE sales.invoice SET total",
		"-- grants", role + ": SELECT", "sources in one call: dbmap fn sales.recalc_total sales.open_invoice sales.invoices_of"}, "around", "sales.invoice", "sales.invoice_line")
	expect(0, []string{"reads crm.customer, sales.invoice", "WHERE i.status = 'open'::text"}, "around", "sales.open_invoice")
	expect(0, []string{"CREATE TRIGGER invoice_touch", "NEW.updated_at := now()", "== fn sales.open_invoice"}, "fn", "invoice_touch", "sales.open_invoice")
	expect(1, []string{"--write"}, "UPDATE sales.invoice SET status = 'void' WHERE id = 10")
	expect(1, []string{"read only"}, "UPDATE sales.invoice SET status = 'void' WHERE id = 10", "--write")
	expect(0, []string{"UPDATE 1"}, "rw", "UPDATE sales.invoice SET status = 'void' WHERE id = 10", "--write")
	expect(0, []string{"void"}, "SELECT status FROM sales.invoice WHERE id = 10")

	mig := filepath.Join(dir, "mig.sql")
	_ = os.WriteFile(mig, []byte("CREATE TABLE sales.note (id int);\nINSERT INTO sales.note VALUES (1);\nINSERT INTO sales.nope VALUES (2);\n"), 0o644)
	expect(1, []string{"mig.sql:3:", "sales.nope"}, "rw", "try", mig)
	expect(1, []string{"sales.note"}, "SELECT * FROM sales.note") // try rolled back: no table

	expect(0, []string{"rows"}, "plan", "-a", "-s", "SELECT * FROM sales.invoice WHERE status = 'open'")
	expect(0, []string{"open"}, "wait", "SELECT status FROM sales.invoice WHERE id = 12", "--until", "= open", "--every", "1s", "--timeout", "10s")
	expect(0, []string{srv["dbname"]}, "-d", srv["dbname"], "SELECT current_database()")
	expect(0, []string{"_api sees 2"}, "--as", "tenant=1", "SELECT current_user || ' sees ' || count(*) AS r FROM sales.invoice GROUP BY current_user")
	expect(0, []string{"_api sees 1"}, "--as", "tenant=2", "SELECT current_user || ' sees ' || count(*) AS r FROM sales.invoice GROUP BY current_user")

	expect(0, []string{"health of shop.dev:", "nothing found:"}, "health")
	expect(0, []string{"-- table", "rows_est", "-- indexes"}, "stats", "sales.invoice")
	expect(0, []string{"same rows (2, order ignored)", "variant | median"}, "bench", "SELECT id FROM sales.invoice WHERE customer_id = 1", "SELECT id FROM sales.invoice WHERE customer_id IN (1)", "-r", "2")
	expect(0, []string{"DIFFERENT rows (A 2, B 1)"}, "bench", "SELECT id FROM sales.invoice WHERE customer_id = 1", "SELECT id FROM sales.invoice WHERE customer_id = 2", "-r", "1")

	// The same reads through psql run by a command, the route of a server with no port open.
	if os.Getenv("DBMAP_TEST_PSQL") == "" {
		return
	}
	expect(0, []string{"-- ran with public.customer → crm.customer", "Bruno Ltd"}, "psql", "SELECT name FROM public.customer ORDER BY id")
	expect(1, []string{"paid_at is a column of: sales.payment"}, "psql", "SELECT i.paid_at FROM sales.invoice i")
	expect(1, []string{"read only"}, "psql", "UPDATE sales.invoice SET status = 'x' WHERE id = 12", "--write")
	expect(0, []string{"_api sees 2"}, "psql", "--as", "tenant=1", "SELECT current_user || ' sees ' || count(*) AS r FROM sales.invoice GROUP BY current_user")
	expect(0, []string{"rows"}, "psql", "plan", "-a", "-s", "SELECT * FROM sales.invoice")
	expect(0, []string{"same rows (3"}, "psql", "bench", "SELECT * FROM sales.invoice", "TABLE sales.invoice", "-r", "1")
	expect(0, []string{"health of shop.psql:"}, "psql", "health", "indexes")
	expect(0, []string{"written by trigger sales.recalc_total() on sales.invoice_line"}, "psql", "t", "sales.invoice")
}

// psqlEnv is an env reaching the scratch database through a psql command line, when the
// caller gives one in DBMAP_TEST_PSQL (make itest: psql inside the container).
func psqlEnv(db string) string {
	cmd := os.Getenv("DBMAP_TEST_PSQL")
	if cmd == "" {
		return ""
	}
	return fmt.Sprintf("[db.shop.env.psql]\nexec = %q\n", cmd+" -d "+db)
}
