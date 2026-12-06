package catalog

import "testing"

func sample() *Catalog {
	return &Catalog{Tables: []*Table{
		{Schema: "crm", Name: "customer", Columns: []Column{{Name: "uuid"}, {Name: "name"}, {Name: "display_name"}}},
		{Schema: "sales", Name: "invoice", Columns: []Column{{Name: "memo"}, {Name: "size_bytes"}}},
		{Schema: "audit", Name: "invoice", Columns: []Column{{Name: "id"}}},
	}}
}

func TestLookup(t *testing.T) {
	c := sample()
	if got := c.Lookup("customer"); len(got) != 1 || got[0].FullName() != "crm.customer" {
		t.Fatalf("bare name: %v", got)
	}
	if got := c.Lookup("invoice"); len(got) != 2 {
		t.Fatalf("two schemas: %v", got)
	}
	if got := c.Lookup(`"sales"."invoice"`); len(got) != 1 {
		t.Fatalf("quoted: %v", got)
	}
	if got := c.Lookup("public.customer"); len(got) != 0 {
		t.Fatalf("wrong schema must not match: %v", got)
	}
}

func TestLikeAndNear(t *testing.T) {
	c := sample()
	if got := c.Like("public.customers", 5); len(got) != 1 || got[0].Name != "customer" {
		t.Fatalf("like: %v", got)
	}
	cust := c.Tables[0]
	if got := Near(cust, "nam"); len(got) != 2 { // name, display_name
		t.Fatalf("near nam: %v", got)
	}
	if got := Near(cust, "uuuid"); len(got) != 1 || got[0] != "uuid" {
		t.Fatalf("near uuuid: %v", got)
	}
	if got := Near(c.Tables[1], "bytes"); len(got) != 1 || got[0] != "size_bytes" {
		t.Fatalf("near bytes: %v", got)
	}
}
