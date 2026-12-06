package postgres

import (
	"slices"
	"testing"

	"github.com/marcosfons/dbmap/internal/engine"
)

func TestStamps(t *testing.T) {
	touch := `CREATE FUNCTION public.touch() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  NEW.updated_at := now();
  IF NEW.id IS NULL THEN NEW.id = gen_random_uuid(); END IF;
  RETURN NEW;
END $f$`
	if got := stamps(touch); !slices.Equal(got, []string{"id", "updated_at"}) {
		t.Errorf("touch: %v", got)
	}
	total := `CREATE FUNCTION sales.total() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  NEW.total := (SELECT sum(amount) FROM sales.invoice_line l WHERE l.invoice_id = NEW.id);
  RETURN NEW;
END $f$`
	if got := stamps(total); got != nil {
		t.Errorf("a subquery is logic, not a stamp: %v", got)
	}
	notify := `CREATE FUNCTION sales.notify() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  NEW.updated_at := now();
  PERFORM pg_notify('invoice', NEW.id::text);
  RETURN NEW;
END $f$`
	if got := stamps(notify); got != nil {
		t.Errorf("a notify is more than a stamp: %v", got)
	}
}

func TestUses(t *testing.T) {
	recalc := `CREATE FUNCTION sales.recalc() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE n int;
BEGIN
  UPDATE sales.invoice SET total = (SELECT sum(amount) FROM sales.invoice_line l WHERE l.invoice_id = NEW.invoice_id) WHERE id = NEW.invoice_id;
  SELECT count(*) INTO n FROM crm.customer;
  EXECUTE 'DELETE FROM sales.payment WHERE paid_at < now()';
  RETURN NULL;
END $$`
	for _, c := range []struct{ schema, name, want string }{
		{"sales", "invoice", "writes"},
		{"sales", "invoice_line", "reads"},
		{"crm", "customer", "reads"},
		{"sales", "payment", "mentions"}, // dynamic SQL: only the text names it
		{"crm", "invoice", ""},           // sales.invoice is written, not crm.invoice
		{"public", "invoice", ""},
		{"sales", "inv", ""},
	} {
		if got := uses("plpgsql", "", recalc, c.schema, c.name); got != c.want {
			t.Errorf("%s.%s: %q, want %q", c.schema, c.name, got, c.want)
		}
	}
	cond := `CREATE FUNCTION crm.check() RETURNS void LANGUAGE plpgsql AS $$
DECLARE n int;
BEGIN
  IF EXISTS (SELECT 1 FROM crm.customer WHERE name = 'invoice') THEN RAISE 'x'; END IF;
  n := (SELECT count(*) FROM sales.payment);
END $$`
	for _, c := range []struct{ schema, name, want string }{{"crm", "customer", "reads"}, {"sales", "payment", "reads"}, {"sales", "invoice", ""}} {
		if got := uses("plpgsql", "", cond, c.schema, c.name); got != c.want {
			t.Errorf("expressions: %s.%s %q, want %q", c.schema, c.name, got, c.want)
		}
	}
	if got := uses("sql", "INSERT INTO sales.payment SELECT id, now() FROM sales.invoice", "", "sales", "payment"); got != "writes" {
		t.Errorf("sql function: %q", got)
	}
	if got := uses("sql", "INSERT INTO sales.payment SELECT id, now() FROM sales.invoice", "", "sales", "invoice"); got != "reads" {
		t.Errorf("sql function read: %q", got)
	}
}

func TestJobUses(t *testing.T) {
	var u engine.User
	cmd := "DELETE FROM sales.payment p WHERE NOT EXISTS (SELECT 1 FROM sales.invoice i WHERE i.id = p.invoice_id)"
	if jobUses(&u, cmd, "sales", "invoice", nil); u.How != "reads" {
		t.Errorf("a job reading in a subquery: %q", u.How)
	}
	u = engine.User{}
	users := []engine.User{{Kind: "procedure", Name: "sales.close_month(date)", How: "writes"}}
	if jobUses(&u, "CALL sales.close_month(current_date)", "sales", "invoice", users); u.How != "writes" || u.Via != "sales.close_month(date)" {
		t.Errorf("a job through a procedure: %+v", u)
	}
}

func TestTriggerEvent(t *testing.T) {
	// ROW | BEFORE | UPDATE | INSERT
	if got := triggerEvent(1|2|16|4, []string{"status"}); got != "before insert or update of status" {
		t.Errorf("%q", got)
	}
	if got := triggerFilter("CREATE TRIGGER x AFTER UPDATE ON sales.invoice FOR EACH ROW WHEN (old.status IS DISTINCT FROM new.status) EXECUTE FUNCTION sales.f()"); got != "old.status IS DISTINCT FROM new.status" {
		t.Errorf("%q", got)
	}
}
