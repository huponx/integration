package kinds

import (
	"errors"
	"testing"
)

func TestInvoice(t *testing.T) {
	k, _ := Get("invoice")
	n, err := k.Normalize(map[string]any{"externalKey": "C1-2026-03", "name": "03/2026", "period": "2026-03", "amountMinor": "1.234.500", "currency": "vnd", "paid": "true"})
	if err != nil {
		t.Fatal(err)
	}
	p := n.Payload
	if p["amountMinor"] != int64(1234500) || p["currency"] != "VND" || p["issuedOn"] != "2026-03-01" || p["dueOn"] != "2026-03-01" || p["paid"] != true {
		t.Fatalf("%v", p)
	}
	if n.OccurredAt.Format("2006-01-02") != "2026-03-01" {
		t.Fatal(n.OccurredAt)
	}
}

func TestInvoicePaidOn(t *testing.T) {
	k, _ := Get("invoice")
	base := func() map[string]any {
		return map[string]any{"externalKey": "k", "name": "n", "amountMinor": 5, "currency": "VND", "issuedOn": "2026-01-02", "paid": true}
	}
	m := base()
	m["paidOn"] = "2026-01-20"
	n, err := k.Normalize(m)
	if err != nil || n.Payload["paidOn"] != "2026-01-20" {
		t.Fatalf("%v %v", n.Payload, err)
	}
	m = base()
	m["paidOn"] = nil // the provider sends null while nothing was paid
	if n, err := k.Normalize(m); err != nil || n.Payload["paidOn"] != nil {
		t.Fatalf("%v %v", n.Payload, err)
	}
	m = base()
	m["paidOn"] = "20/01/2026"
	if _, err := k.Normalize(m); err == nil {
		t.Fatal("a bad date must be refused")
	}
}

func TestInvoiceRejects(t *testing.T) {
	k, _ := Get("invoice")
	good := func() map[string]any {
		return map[string]any{"externalKey": "k", "name": "n", "amountMinor": 5, "currency": "VND", "issuedOn": "2026-01-02"}
	}
	for field, mut := range map[string]func(m map[string]any){
		"externalKey": func(m map[string]any) { delete(m, "externalKey") },
		"amountMinor": func(m map[string]any) { m["amountMinor"] = -1 },
		"currency":    func(m map[string]any) { m["currency"] = "dong" },
		"issuedOn":    func(m map[string]any) { m["issuedOn"] = "02/01/2026" },
		"url":         func(m map[string]any) { m["url"] = "javascript:alert(1)" },
	} {
		m := good()
		mut(m)
		_, err := k.Normalize(m)
		var fe *FieldError
		if !errors.As(err, &fe) || fe.Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	if _, err := k.Normalize(good()); err != nil {
		t.Fatal(err)
	}
	// neither a date nor a month: nothing to date the invoice by
	m := good()
	delete(m, "issuedOn")
	if _, err := k.Normalize(m); err == nil {
		t.Fatal("an undated invoice must be refused")
	}
}

func TestUsage(t *testing.T) {
	k, _ := Get("usage")
	n, err := k.Normalize(map[string]any{"meterId": "C1", "granularity": "day", "periodStart": "2026-03-18T00:00:00", "quantity": 12.5, "unit": "kWh", "average": "10.2"})
	if err != nil {
		t.Fatal(err)
	}
	if n.ExternalKey != "C1|day|2026-03-18" || n.Payload["periodStart"] != "2026-03-18" || n.Payload["quantity"] != 12.5 {
		t.Fatalf("%+v", n)
	}
	m, _ := k.Normalize(map[string]any{"meterId": "C1", "granularity": "month", "periodStart": "2026-03-18", "quantity": 1, "unit": "kWh"})
	if m.Payload["periodStart"] != "2026-03-01" {
		t.Fatal(m.Payload)
	}
	if _, err := k.Normalize(map[string]any{"meterId": "C1", "granularity": "week", "periodStart": "2026-03-18", "quantity": 1, "unit": "kWh"}); err == nil {
		t.Fatal("bad granularity")
	}
	if _, err := k.Normalize(map[string]any{"meterId": "C1", "granularity": "day", "periodStart": "2026-03-18", "quantity": -1, "unit": "kWh"}); err == nil {
		t.Fatal("negative quantity")
	}
}

func TestRegistry(t *testing.T) {
	if got := Names(); len(got) != 2 || got[0] != "invoice" || got[1] != "usage" {
		t.Fatal(got)
	}
	if _, ok := Get("nope"); ok {
		t.Fatal("unknown kind")
	}
}
