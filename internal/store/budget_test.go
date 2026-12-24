package store

import (
	"context"
	"math"
	"testing"
	"time"
)

// What a budget reads, over a real ClickHouse: the spend of a scope from the daily rollups, a tag counted once per record, the days of the
// period only, and the unpriced usage that the rollups leave out.
func TestBudgetSpendAndUnrated(t *testing.T) {
	st := testStore(t, "budget")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "pl", Blueprint: "web", Metric: "cpu", Unit: "core-hour", UnitPrice: 2, Currency: "EUR", ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	day := func(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }
	mk := func(id, org, tenant, bp, metric string, q float64, ws time.Time, tags map[string]string) UsageRecord {
		return UsageRecord{RecordID: id, Org: org, Tenant: tenant, Blueprint: bp, ResourceID: "r", Metric: metric, Quantity: q, Unit: "core", WindowStart: ws, WindowEnd: ws.Add(time.Hour), Tags: tags, Source: "test"}
	}
	both := map[string]string{"team": "blue", "env": "prod"}
	recs := []UsageRecord{
		mk("a", "org1", "acme", "web", "cpu", 1, day(10, 0), both),                                      // 2 EUR, carries two tags
		mk("b", "org1", "acme", "web", "cpu", 2, day(11, 0), map[string]string{"team": "blue"}),         // 4 EUR
		mk("c", "org1", "globex", "web", "cpu", 3, day(12, 0), nil),                                     // 6 EUR, another tenant
		mk("d", "org2", "other", "web", "cpu", 5, day(12, 0), nil),                                      // 10 EUR, another organization
		mk("e", "org1", "acme", "web", "cpu", 100, time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC), nil), // November: outside December
		mk("f", "org1", "acme", "web", "gpu", 1, day(13, 0), both),                                      // no price for gpu: unrated
		mk("g", "org1", "globex", "web", "gpu", 1, day(13, 0), nil),                                     // unrated, another tenant
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	dec, jan := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	spend := func(q BudgetScopeQuery) float64 {
		t.Helper()
		rows, err := st.BudgetSpend(ctx, q, dec, jan)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return 0
		}
		if len(rows) != 1 || rows[0].Currency != "EUR" {
			t.Fatalf("one currency expected: %+v", rows)
		}
		return rows[0].Cost
	}
	near := func(what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: got %g want %g", what, got, want)
		}
	}
	near("tenant acme in December (November excluded)", spend(BudgetScopeQuery{Kind: "tenant", Name: "acme"}), 6)
	near("tenant globex", spend(BudgetScopeQuery{Kind: "tenant", Name: "globex"}), 6)
	near("org org1", spend(BudgetScopeQuery{Kind: "org", Name: "org1"}), 12)
	near("org org2", spend(BudgetScopeQuery{Kind: "org", Name: "org2"}), 10)
	near("blueprint web", spend(BudgetScopeQuery{Kind: "blueprint", Name: "web"}), 22)
	near("nothing", spend(BudgetScopeQuery{Kind: "tenant", Name: "nobody"}), 0)
	// A record with two tags counts once under each of them, never twice under one (the rollup's contract).
	near("tag team=blue", spend(BudgetScopeQuery{Kind: "tag", TagKey: "team", TagValue: "blue"}), 6)
	near("tag env=prod", spend(BudgetScopeQuery{Kind: "tag", TagKey: "env", TagValue: "prod"}), 2)
	near("tag team=red", spend(BudgetScopeQuery{Kind: "tag", TagKey: "team", TagValue: "red"}), 0)
	// Control: summing across two tag keys WOULD double count record "a"; a budget never does it.
	if both := spend(BudgetScopeQuery{Kind: "tag", TagKey: "team", TagValue: "blue"}) + spend(BudgetScopeQuery{Kind: "tag", TagKey: "env", TagValue: "prod"}); both <= 6 {
		t.Errorf("control: the two tags overlap on record a, the sum %g must exceed the true total 6", both)
	}

	un := func(q BudgetScopeQuery) int64 {
		t.Helper()
		n, err := st.BudgetUnrated(ctx, q, dec, jan)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := un(BudgetScopeQuery{Kind: "tenant", Name: "acme"}); n != 1 {
		t.Errorf("acme has one unrated row: %d", n)
	}
	if n := un(BudgetScopeQuery{Kind: "blueprint", Name: "web"}); n != 2 {
		t.Errorf("web has two unrated rows: %d", n)
	}
	if n := un(BudgetScopeQuery{Kind: "tag", TagKey: "team", TagValue: "blue"}); n != 1 {
		t.Errorf("the tag team=blue has one unrated row: %d", n)
	}
	if n := un(BudgetScopeQuery{Kind: "tenant", Name: "nobody"}); n != 0 {
		t.Errorf("control: a tenant with no gap: %d", n)
	}
	if _, err := st.BudgetSpend(ctx, BudgetScopeQuery{Kind: "bogus"}, dec, jan); err == nil {
		t.Error("an unknown scope kind was accepted")
	}
}
