package crd

import (
	"strings"
	"testing"
	"time"
)

func goodBudget() Budget {
	return Budget{Scope: BudgetScope{Kind: ScopeTenant, Name: "acme"}, Limit: "100.50", Currency: "EUR", Thresholds: []int64{50, 80, 100}}
}

func TestBudgetParse(t *testing.T) {
	b := goodBudget()
	p, err := b.Parse()
	if err != nil {
		t.Fatal(err)
	}
	if p.Limit.FloatString(2) != "100.50" || len(p.Thresholds) != 3 || p.Currency != "EUR" {
		t.Errorf("parsed: %+v", p)
	}
	tag := Budget{Scope: BudgetScope{Kind: ScopeTag, TagKey: "team", TagValue: "blue"}, Limit: "1", Currency: "USD", Thresholds: []int64{1000}}
	if _, err := tag.Parse(); err != nil {
		t.Errorf("a tag scope with key and value: %v", err)
	}
}

func TestBudgetParseRefusals(t *testing.T) {
	cases := map[string]func(b *Budget){
		"org without a name":    func(b *Budget) { b.Scope = BudgetScope{Kind: ScopeOrg} },
		"tenant with a tag":     func(b *Budget) { b.Scope.TagKey, b.Scope.TagValue = "k", "v" },
		"tag without a value":   func(b *Budget) { b.Scope = BudgetScope{Kind: ScopeTag, TagKey: "k"} },
		"tag without a key":     func(b *Budget) { b.Scope = BudgetScope{Kind: ScopeTag, TagValue: "v"} },
		"tag with a name":       func(b *Budget) { b.Scope = BudgetScope{Kind: ScopeTag, Name: "n", TagKey: "k", TagValue: "v"} },
		"unknown kind":          func(b *Budget) { b.Scope.Kind = "customer" },
		"period week":           func(b *Budget) { b.Period = "week" },
		"limit zero":            func(b *Budget) { b.Limit = "0" },
		"limit zero decimal":    func(b *Budget) { b.Limit = "0.000" },
		"limit negative":        func(b *Budget) { b.Limit = "-1" },
		"limit text":            func(b *Budget) { b.Limit = "ten" },
		"currency lower":        func(b *Budget) { b.Currency = "eur" },
		"no thresholds":         func(b *Budget) { b.Thresholds = nil },
		"six thresholds":        func(b *Budget) { b.Thresholds = []int64{10, 20, 30, 40, 50, 60} },
		"threshold zero":        func(b *Budget) { b.Thresholds = []int64{0, 50} },
		"threshold over 1000":   func(b *Budget) { b.Thresholds = []int64{50, 1001} },
		"thresholds descending": func(b *Budget) { b.Thresholds = []int64{80, 50} },
		"thresholds repeated":   func(b *Budget) { b.Thresholds = []int64{50, 50} },
	}
	for name, mut := range cases {
		b := goodBudget()
		mut(&b)
		if _, err := b.Parse(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// What a person typed never comes back in a refusal.
func TestBudgetRefusalsDoNotEchoValues(t *testing.T) {
	const s = "SENTINEL-7f3a"
	bad := []Budget{
		{Scope: BudgetScope{Kind: s, Name: s}, Limit: s, Currency: s, Thresholds: []int64{1}},
		{Scope: BudgetScope{Kind: ScopeTenant, Name: s + " !!"}, Limit: "1", Currency: "EUR", Thresholds: []int64{1}},
		{Scope: BudgetScope{Kind: ScopeTenant, Name: "ok"}, Limit: s, Currency: "EUR", Thresholds: []int64{1}},
		{Scope: BudgetScope{Kind: ScopeTenant, Name: "ok"}, Limit: "1", Currency: s, Thresholds: []int64{1}},
		{Scope: BudgetScope{Kind: ScopeTag, TagKey: s, TagValue: s, Name: s}, Limit: "1", Currency: "EUR", Thresholds: []int64{1}},
		{Scope: BudgetScope{Kind: ScopeTenant, Name: "ok"}, Period: s, Limit: "1", Currency: "EUR", Thresholds: []int64{1}},
	}
	for i, b := range bad {
		_, err := b.Parse()
		if err == nil {
			t.Errorf("case %d accepted", i)
			continue
		}
		if strings.Contains(err.Error(), s) {
			t.Errorf("case %d: the refusal repeats the typed value: %v", i, err)
		}
	}
}

func TestMonthOf(t *testing.T) {
	p := MonthOf(time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC))
	if p.Key() != "2026-12" || !p.End.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("december: %+v", p)
	}
	// The last hour of the month is in that month, the first instant of the next is not.
	if MonthOf(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)).Key() != "2027-01" {
		t.Error("midnight starts the new month")
	}
	// A non-UTC time is read in UTC.
	loc := time.FixedZone("x", 2*3600)
	if MonthOf(time.Date(2027, 1, 1, 1, 0, 0, 0, loc)).Key() != "2026-12" {
		t.Error("01:00 +02:00 on 1 Jan is still December in UTC")
	}
}
