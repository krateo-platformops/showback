package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Usage stored while the rating view is absent is rated by the repair. Planted control: before it the figure differs, so the
// comparison can fail.
func TestMissingRatings_RowsWithoutRatingAreRated(t *testing.T) {
	st := testStore(t, "unrated")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if err := st.conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(fmt.Sprintf("INSERT INTO %s.price_list (price_list_id, blueprint, metric, class, unit, unit_price, currency, valid_from) VALUES ('p','*','cpu','','h',0.5,'EUR','2020-01-01 00:00:00')", st.db))
	start := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	rec := func(id, metric, source string) UsageRecord {
		return UsageRecord{RecordID: id, Org: "o", Tenant: "t1", Blueprint: "bp", ResourceID: id, Metric: metric, Quantity: 4, Unit: "h", WindowStart: start, WindowEnd: start.Add(time.Hour), Source: source}
	}
	// Meant to have no price: showback only, and a metric without a price. These are rated rows (rated = 0), not missing ones.
	if err := st.InsertUsage(ctx, []UsageRecord{rec("ok", "cpu", "adapter"), rec("shown", "cpu", "otel"), rec("nolist", "gpu", "adapter")}); err != nil {
		t.Fatal(err)
	}
	var create string
	if err := st.conn.QueryRow(ctx, fmt.Sprintf("SELECT create_table_query FROM system.tables WHERE database='%s' AND name='price_periods'", st.db)).Scan(&create); err != nil {
		t.Fatal(err)
	}
	exec(fmt.Sprintf("DROP VIEW %s.price_periods SETTINGS check_table_dependencies = 0", st.db))
	if err := st.InsertUsage(ctx, []UsageRecord{rec("w1", "cpu", "adapter"), rec("w2", "cpu", "adapter"), rec("w3", "cpu", "adapter")}); err == nil {
		t.Fatal("the insert should fail while the view is missing")
	}
	exec(create)
	cost := func() float64 {
		t.Helper()
		var c float64
		if err := st.conn.QueryRow(ctx, fmt.Sprintf("SELECT toFloat64(ifNull(sum(cost), 0)) FROM %s.showback_rated", st.db)).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	if got := cost(); got != 2 {
		t.Fatalf("planted control: before the repair the figure must be 2, got %v", got)
	}
	// Stored just now: not yet missing for a pass that waits.
	if _, n, err := st.MissingRatings(ctx, time.Time{}, time.Now().Add(-time.Hour), 10); err != nil || n != 0 {
		t.Fatalf("rows newer than the wait: %d %v", n, err)
	}
	rows, n, err := st.MissingRatings(ctx, time.Time{}, time.Now().Add(time.Minute), 10)
	if err != nil || n != 3 || len(rows) != 3 {
		t.Fatalf("missing: %d %v %v", n, rows, err)
	}
	if err := st.RateAgain(ctx, rows); err != nil {
		t.Fatal(err)
	}
	if got := cost(); got != 8 {
		t.Fatalf("after the repair: cost %v, want 8", got)
	}
	if _, n, err := st.MissingRatings(ctx, time.Time{}, time.Now().Add(time.Minute), 10); err != nil || n != 0 {
		t.Fatalf("a second look must find nothing: %d %v", n, err)
	}
}

// The budgets count a row without a rating, once the minute of grace is over.
func TestBudgetUnrated_CountsRowsWithoutRating(t *testing.T) {
	st := testStore(t, "unratedbudget")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.conn.Exec(ctx, fmt.Sprintf("DROP VIEW %s.price_periods SETTINGS check_table_dependencies = 0", st.db)); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	ins := fmt.Sprintf("INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, ingested_at) VALUES ('%%s','o','t1','bp','r','cpu',1,'h', toDateTime64(%d,3,'UTC'), toDateTime64(%d,3,'UTC'), now64(3) - INTERVAL %%d SECOND)", st.db, start.Unix(), start.Unix()+3600)
	for id, age := range map[string]int{"old": 300, "new": 0} {
		if err := st.conn.Exec(ctx, fmt.Sprintf(ins, id, age)); err == nil {
			t.Fatal("the insert should fail while the view is missing")
		}
	}
	n, err := st.BudgetUnrated(ctx, BudgetScopeQuery{Kind: "tenant", Name: "t1"}, start.Add(-time.Hour), start.Add(2*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("rows without a rating counted: %d %v, want 1", n, err)
	}
}
