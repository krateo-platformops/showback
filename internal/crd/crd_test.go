package crd

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func u(spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
}

func TestMeterDefinitionValidate(t *testing.T) {
	good := map[string]any{
		"metric": "repo.count", "unit": "repo",
		"match":      map[string]any{"resource": map[string]any{"group": "github.kog.krateo.io", "kind": "Repository"}, "blueprints": []any{"web-app"}, "where": []any{map[string]any{"path": "spec.visibility", "equals": "private"}}},
		"class":      map[string]any{"from": []any{map[string]any{"path": "spec.tier", "map": map[string]any{"a": "small"}}}, "default": "standard"},
		"quantity":   map[string]any{"path": "spec.sizeMiB", "factor": 0.0009765625, "offset": 0.0, "mutate": "ceil"},
		"attributes": map[string]any{"name": map[string]any{"path": "metadata.name"}},
	}
	var m MeterDefinition
	if err := Decode(u(good), &m); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("a valid definition: %v", err)
	}
	cp := func(mut func(map[string]any)) map[string]any {
		c := map[string]any{}
		for k, v := range good {
			c[k] = v
		}
		mut(c)
		return c
	}
	cases := map[string]func(map[string]any){
		"metric":  func(c map[string]any) { c["metric"] = "Repo Count" },
		"unit":    func(c map[string]any) { c["unit"] = "" },
		"no kind": func(c map[string]any) { c["match"] = map[string]any{"resource": map[string]any{"group": "g"}} },
		"where path": func(c map[string]any) {
			c["match"] = map[string]any{"resource": map[string]any{"kind": "K"}, "where": []any{map[string]any{"path": "spec[0]", "equals": "x"}}}
		},
		"class without default": func(c map[string]any) { c["class"] = map[string]any{"from": []any{map[string]any{"path": "spec.t"}}} },
		"class from path": func(c map[string]any) {
			c["class"] = map[string]any{"default": "d", "from": []any{map[string]any{"path": "$.spec.t"}}}
		},
		"quantity both":     func(c map[string]any) { c["quantity"] = map[string]any{"value": 1.0, "path": "spec.x"} },
		"quantity neither":  func(c map[string]any) { c["quantity"] = map[string]any{} },
		"value with factor": func(c map[string]any) { c["quantity"] = map[string]any{"value": 1.0, "factor": 2.0} },
		"negative value":    func(c map[string]any) { c["quantity"] = map[string]any{"value": -1.0} },
		"mutate":            func(c map[string]any) { c["quantity"] = map[string]any{"path": "spec.x", "mutate": "round"} },
		"quantity path":     func(c map[string]any) { c["quantity"] = map[string]any{"path": "spec..x"} },
		"attribute path":    func(c map[string]any) { c["attributes"] = map[string]any{"a": map[string]any{"path": "spec.items[0]"}} },
	}
	for name, mut := range cases {
		var m MeterDefinition
		if err := Decode(u(cp(mut)), &m); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		if err := m.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A constant quantity is valid on its own.
	var c MeterDefinition
	_ = Decode(u(cp(func(c map[string]any) { c["quantity"] = map[string]any{"value": 1.0} })), &c)
	if err := c.Validate(); err != nil {
		t.Errorf("constant quantity: %v", err)
	}
}

func TestPriceListParse(t *testing.T) {
	spec := PriceList{Currency: "USD", ValidFrom: "2026-12-01T00:00:00Z", Prices: []PriceRow{
		{Blueprint: "*", Metric: "compute.cpu", UnitPrice: "0.0123", Per: "core-hour"},
		{Blueprint: "db", Metric: "db.instance", Class: "large", UnitPrice: "1", Per: "instance-hour"},
	}}
	p, err := spec.Parse("list-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 2 || p.Entries[0].PriceListID != "pricelist/list-a" || p.Entries[0].UnitPrice != 0.0123 || p.Entries[1].Class != "large" || p.Entries[0].Currency != "USD" {
		t.Errorf("%+v", p.Entries)
	}
	bad := map[string]func(*PriceList){
		"time":      func(l *PriceList) { l.ValidFrom = "2026-12-01" },
		"currency":  func(l *PriceList) { l.Currency = "usd" },
		"empty":     func(l *PriceList) { l.Prices = nil },
		"price":     func(l *PriceList) { l.Prices[0].UnitPrice = "-1" },
		"exponent":  func(l *PriceList) { l.Prices[0].UnitPrice = "1e3" },
		"leading 0": func(l *PriceList) { l.Prices[0].UnitPrice = "01" },
		"metric":    func(l *PriceList) { l.Prices[0].Metric = "Bad" },
		"blueprint": func(l *PriceList) { l.Prices[0].Blueprint = "" },
		"per":       func(l *PriceList) { l.Prices[0].Per = "" },
		"dup":       func(l *PriceList) { l.Prices = append(l.Prices, l.Prices[0]) },
	}
	for name, mut := range bad {
		l := spec
		l.Prices = append([]PriceRow(nil), spec.Prices...)
		mut(&l)
		if _, err := l.Parse("x"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestChargeParse(t *testing.T) {
	ok := Charge{Type: Recurring, Amount: "100.50", Currency: "USD", Per: "month", ValidFrom: "2026-12-01", ValidTo: "2027-02-01", Description: "d", Reason: "r"}
	p, err := ok.Parse()
	if err != nil || p.Amount != 100.5 || p.ValidTo == nil || !p.ValidTo.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%v %+v", err, p)
	}
	bad := map[string]Charge{
		"recurring without per": {Type: Recurring, Amount: "1", Currency: "USD", ValidFrom: "2026-12-01"},
		"type":                  {Type: "Monthly", Amount: "1", Currency: "USD", ValidFrom: "2026-12-01"},
		"amount":                {Type: OneOff, Amount: "ten", Currency: "USD", ValidFrom: "2026-12-01"},
		"currency":              {Type: OneOff, Amount: "1", Currency: "dollars", ValidFrom: "2026-12-01"},
		"date":                  {Type: OneOff, Amount: "1", Currency: "USD", ValidFrom: "2026-12-01T00:00:00Z"},
		"validTo before":        {Type: Recurring, Amount: "1", Currency: "USD", Per: "month", ValidFrom: "2026-12-05", ValidTo: "2026-12-01"},
	}
	for name, c := range bad {
		if _, err := c.Parse(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A one-off charge is billed on validFrom: per and validTo do not apply and are ignored.
	one := Charge{Type: OneOff, Amount: "1", Currency: "USD", Per: "month", ValidFrom: "2026-12-01", ValidTo: "2026-12-02"}
	if p, err := one.Parse(); err != nil || p.ValidTo != nil {
		t.Errorf("one-off: %v %+v", err, p)
	}
}

func day(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }

// A recurring charge is its amount per calendar month, prorated by the hour: a whole month sums to the amount, whatever its length.
func TestRecurringChargeProratesByTheHourOfTheMonth(t *testing.T) {
	c := Charge{Type: Recurring, Amount: "744", Currency: "USD", Per: "month", ValidFrom: "2026-12-01", ValidTo: "2027-01-01"}
	p, _ := c.Parse()
	ws := p.Windows(day(2027, 3, 1, 0), time.Time{})
	if len(ws) != 744 {
		t.Fatalf("December has 744 hours, got %d windows", len(ws))
	}
	var sum float64
	for _, w := range ws {
		sum += w.Amount
	}
	if d := sum - 744; d > 1e-9 || d < -1e-9 {
		t.Errorf("a whole month sums to %v", sum)
	}
	if ws[0].Amount != 1 {
		t.Errorf("744 per month of 744 hours is 1 an hour, got %v", ws[0].Amount)
	}
	// A 28-day month: 672 hours; a charge spanning two months uses each month's own length.
	c = Charge{Type: Recurring, Amount: "672", Currency: "USD", Per: "month", ValidFrom: "2027-02-01", ValidTo: "2027-03-01"}
	p, _ = c.Parse()
	ws = p.Windows(day(2027, 4, 1, 0), time.Time{})
	if len(ws) != 672 || ws[0].Amount != 1 {
		t.Errorf("February: %d windows, first %v", len(ws), ws[0].Amount)
	}
	c = Charge{Type: Recurring, Amount: "100", Currency: "USD", Per: "month", ValidFrom: "2026-12-31", ValidTo: "2027-01-02"}
	p, _ = c.Parse()
	ws = p.Windows(day(2027, 2, 1, 0), time.Time{})
	if len(ws) != 48 || ws[0].Amount != 100.0/744 || ws[47].Amount != 100.0/744 {
		t.Errorf("across a month end: %d windows, %v %v", len(ws), ws[0].Amount, ws[47].Amount)
	}
}

func TestChargeWindowsAreClosedHoursOnly(t *testing.T) {
	c := Charge{Type: Recurring, Amount: "744", Currency: "USD", Per: "month", ValidFrom: "2026-12-01"}
	p, _ := c.Parse()
	now := time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC)
	ws := p.Windows(now, time.Time{})
	if len(ws) != 3 || !ws[2].End.Equal(day(2026, 12, 1, 3)) {
		t.Errorf("open-ended, three closed hours: %+v", ws)
	}
	// From a given instant on.
	if ws := p.Windows(now, day(2026, 12, 1, 2)); len(ws) != 1 || !ws[0].Start.Equal(day(2026, 12, 1, 2)) {
		t.Errorf("notBefore: %+v", ws)
	}
	// Not started.
	if ws := p.Windows(day(2026, 11, 30, 12), time.Time{}); len(ws) != 0 {
		t.Errorf("before validFrom: %+v", ws)
	}
	// One-off: the first hour of validFrom, once it has closed.
	o := Charge{Type: OneOff, Amount: "25", Currency: "USD", ValidFrom: "2026-12-01"}
	op, _ := o.Parse()
	if ws := op.Windows(day(2026, 12, 1, 0), time.Time{}); len(ws) != 0 {
		t.Errorf("the hour has not closed: %+v", ws)
	}
	ws = op.Windows(day(2026, 12, 9, 0), time.Time{})
	if len(ws) != 1 || ws[0].Amount != 25 || !ws[0].Start.Equal(day(2026, 12, 1, 0)) {
		t.Errorf("one-off: %+v", ws)
	}
}

func TestChargeRecords(t *testing.T) {
	c := Charge{Type: OneOff, Amount: "25", Currency: "USD", ValidFrom: "2026-12-01"}
	p, _ := c.Parse()
	ws := p.Windows(day(2026, 12, 9, 0), time.Time{})
	tenant := ChargeTarget{Org: "default", Tenant: "acme", Namespace: "tenant-acme", Name: "setup"}
	recs, err := tenant.Records(p, ws)
	if err != nil || len(recs) != 1 {
		t.Fatal(err)
	}
	r := recs[0]
	if r.Source != "charge" || r.Metric != "charge" || r.Blueprint != "_tenant" || r.ResourceID != "tenant-acme/setup" || r.Unit != "USD" || r.Quantity != 25 || r.Tags["charge"] != "setup" {
		t.Errorf("%+v", r)
	}
	// Deterministic ids: the same window again is the same record.
	again, _ := tenant.Records(p, ws)
	if again[0].RecordID != r.RecordID || r.RecordID == "" {
		t.Error("the id is not deterministic")
	}
	// A composition charge is billed to the composition's blueprint and stamped with its ids.
	comp := ChargeTarget{Org: "default", Tenant: "acme", Namespace: "tenant-acme", Name: "setup", CompositionID: "c1", Blueprint: "web-app", BlueprintVersion: "0.1.0"}
	crecs, _ := comp.Records(p, ws)
	if crecs[0].Blueprint != "web-app" || crecs[0].Tags["composition_id"] != "c1" || crecs[0].RecordID == r.RecordID {
		t.Errorf("%+v", crecs[0])
	}
	if !strings.HasPrefix(PriceListPrefix, "pricelist") {
		t.Error("prefix")
	}
}
