package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func zeroPriceRecs(t *testing.T) []UsageRecord {
	t.Helper()
	ws := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	mk := func(tenant, res, run string) UsageRecord {
		r := UsageRecord{Org: "o", Tenant: tenant, Blueprint: "openstack", ResourceID: res, Metric: "cpu", Quantity: 100, Unit: "core-hour",
			WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: "adapter"}
		if run != "" {
			r.Tags = map[string]string{"sandbox_run_id": run}
		}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		return r
	}
	return []UsageRecord{
		mk("sandbox-test", "vm-1", "run-1"), // two runs of the same blueprint
		mk("sandbox-test", "vm-2", "run-2"),
		mk("acme", "vm-3", ""), // planted control: the identical row of a real tenant
	}
}

// A zero-price tenant (sandbox-test) is rated 0 whatever its source, its rows stay listed per
// blueprint, runs of one blueprint sum into one line, and a real tenant's identical row is priced.
func TestRating_ZeroPriceTenant(t *testing.T) {
	st := testStore(t, "zero")
	st.zeroTenants = DefaultZeroPriceTenants
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "openstack", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertUsage(ctx, zeroPriceRecs(t)); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		row := func(res string) string {
			return scalar(t, st, fmt.Sprintf("SELECT concat(toString(rated), '|', rating_status, '|', ifNull(toString(cost), 'NULL'), '|', price_list_id, '|', toString(unit_price), '|', toString(quantity)) FROM %s.showback_records FINAL WHERE resource_id = '%s'", st.db, res))
		}
		for _, res := range []string{"vm-1", "vm-2"} {
			if got := row(res); got != "0|showback_only|0||0|100" {
				t.Errorf("%s: sandbox-test %s must be rated 0 and kept: %s", when, res, got)
			}
		}
		// Planted control: same blueprint, metric, quantity and window, real tenant.
		if got := row("vm-3"); got != "1|rated|5|p1|0.05|100" {
			t.Errorf("%s: a real tenant's identical row must price at the normal rate: %s", when, got)
		}
		if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.showback_unrated", st.db)); got != "0" {
			t.Errorf("%s: a zero-priced row is not a tariff gap: %s unrated", when, got)
		}
		if err := st.RefreshRollups(ctx); err != nil {
			t.Fatal(err)
		}
		// Per-blueprint line of sandbox-test: both runs summed into ONE row, at cost 0 (visible, not dropped).
		rows, err := st.QueryShowback(ctx, QueryParams{Tenant: "sandbox-test", Granularity: "monthly"})
		if err != nil || len(rows) != 1 || rows[0].Blueprint != "openstack" || rows[0].Quantity != 200 || rows[0].Cost != 0 {
			t.Errorf("%s: sandbox-test per-blueprint rows: %v %+v, want one line openstack 200 at cost 0", when, err, rows)
		}
		// Tag view: the run id is just another key, each key a complete partitioning (200 in total).
		rows, err = st.QueryShowback(ctx, QueryParams{Tenant: "sandbox-test", Granularity: "monthly", TagKey: "sandbox_run_id"})
		if err != nil || len(rows) != 2 {
			t.Fatalf("%s: tag rows: %v %+v", when, err, rows)
		}
		if rows[0].Quantity+rows[1].Quantity != 200 || rows[0].Cost+rows[1].Cost != 0 {
			t.Errorf("%s: per-run rows %+v do not partition 200 at cost 0", when, rows)
		}
		// The real tenant is billed; only its own spend counts, sandbox-test adds nothing.
		if got := scalar(t, st, fmt.Sprintf("SELECT toString(sumIf(cost, tenant = 'acme')) || ' ' || toString(sum(cost)) FROM %s.showback_monthly", st.db)); got != "5 5" {
			t.Errorf("%s: acme spend / total billable spend %s, want 5 5", when, got)
		}
		// A tenant-scoped read (what the tenant page does) never returns sandbox-test.
		rows, err = st.QueryShowback(ctx, QueryParams{Tenant: "acme", Granularity: "monthly"})
		if err != nil || len(rows) != 1 || rows[0].Tenant != "acme" || rows[0].Cost != 5 {
			t.Errorf("%s: acme rows: %v %+v", when, err, rows)
		}
	}
	check("first rating")
	// Re-rating, even after a price correction, keeps sandbox-test at 0 and moves acme.
	if err := st.Rerate(ctx, from, from.AddDate(0, 1, 0)); err != nil {
		t.Fatal(err)
	}
	check("after rerate")
}

// The rating view embeds the list: a start with another list replaces its query in place (the view itself is never dropped, so nothing
// ingested meanwhile goes unrated; rows kept), the same list leaves it alone, and rows rated before the change are re-rated only by an explicit rerate.
func TestMigrate_ZeroPriceListChange(t *testing.T) {
	st := testStore(t, "zerochg")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil { // no zero-price tenants
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "openstack", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	recs := zeroPriceRecs(t)
	if err := st.InsertUsage(ctx, recs[:1]); err != nil {
		t.Fatal(err)
	}
	cost := func(res string) string {
		return scalar(t, st, fmt.Sprintf("SELECT toString(cost) FROM %s.showback_records FINAL WHERE resource_id = '%s'", st.db, res))
	}
	if got := cost("vm-1"); got != "5" {
		t.Fatalf("with no list sandbox-test is priced like anyone: %s", got)
	}
	uuid := func() string {
		return scalar(t, st, fmt.Sprintf("SELECT toString(uuid) FROM system.tables WHERE database = '%s' AND name = 'mv_usage_to_showback'", st.db))
	}
	before := uuid()
	if err := st.Migrate(ctx); err != nil || uuid() != before {
		t.Fatalf("the same list must leave the view alone: %v", err)
	}
	st.zeroTenants = []string{"sandbox-test", "other-test"}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if uuid() != before {
		t.Fatal("another list must replace the rating view's query in place, not drop and recreate it")
	}
	if !strings.Contains(scalar(t, st, fmt.Sprintf("SELECT create_table_query FROM system.tables WHERE database = '%s' AND name = 'mv_usage_to_showback'", st.db)), "other-test") {
		t.Error("the view does not carry the new list")
	}
	if err := st.InsertUsage(ctx, recs[1:2]); err != nil {
		t.Fatal(err)
	}
	if got := cost("vm-2"); got != "0" {
		t.Errorf("new rows rate under the new list: %s", got)
	}
	if got := cost("vm-1"); got != "5" {
		t.Errorf("an old row keeps its rating until rerated: %s", got)
	}
	if err := st.Rerate(ctx, from, from.AddDate(0, 1, 0)); err != nil {
		t.Fatal(err)
	}
	if got := cost("vm-1"); got != "0" {
		t.Errorf("rerate applies the list: %s", got)
	}
	if _, err := zeroTenantsLiteral([]string{"x'; DROP"}); err == nil {
		t.Error("an invalid tenant name must be refused")
	}
}
