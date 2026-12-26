package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// The repair names rows by the whole key, and never states another amount for a row that has one: two rows with one record_id, and
// the same row sent again while rating fails, with a price entered for the past in between.
func TestRepair_TouchesOnlyTheRowItFound(t *testing.T) {
	st := testStore(t, "unratedkey")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	price := func(blueprint string, unit float64) {
		t.Helper()
		if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: blueprint, Metric: "cpu", Unit: "h", UnitPrice: unit, ValidFrom: start.Add(-24 * time.Hour)}}); err != nil {
			t.Fatal(err)
		}
	}
	price("one", 1)
	price("two", 1)
	rec := func(blueprint string) UsageRecord {
		return UsageRecord{RecordID: "same", Org: "o", Tenant: "t1", Blueprint: blueprint, ResourceID: "r", Metric: "cpu", Quantity: 4, Unit: "h", WindowStart: start, WindowEnd: start.Add(time.Hour), Source: "adapter"}
	}
	row := func(blueprint string) string {
		t.Helper()
		return scalar(t, st, fmt.Sprintf("SELECT concat(toString(count()), ' ', toString(sum(cost))) FROM %s.showback_records FINAL WHERE blueprint = '%s'", st.db, blueprint))
	}
	if err := st.InsertUsage(ctx, []UsageRecord{rec("one")}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // past ratedSlack
	var create string
	if err := st.conn.QueryRow(ctx, fmt.Sprintf("SELECT create_table_query FROM system.tables WHERE database='%s' AND name='price_periods'", st.db)).Scan(&create); err != nil {
		t.Fatal(err)
	}
	if err := st.conn.Exec(ctx, fmt.Sprintf("DROP VIEW %s.price_periods SETTINGS check_table_dependencies = 0", st.db)); err != nil {
		t.Fatal(err)
	}
	// "one" is sent again as it was, "two" is new under the same record_id; both fail to rate.
	if err := st.InsertUsage(ctx, []UsageRecord{rec("one"), rec("two")}); err == nil {
		t.Fatal("the insert should fail while the view is missing")
	}
	if err := st.conn.Exec(ctx, create); err != nil {
		t.Fatal(err)
	}
	price("one", 9) // entered for the past, after "one" was stated at 4
	rows, n, err := st.MissingRatings(ctx, time.Time{}, time.Now().Add(time.Minute), 10)
	if err != nil || n != 1 {
		t.Fatalf("missing: %d %v %v", n, rows, err)
	}
	if err := st.RateAgain(ctx, rows); err != nil {
		t.Fatal(err)
	}
	if a, b := row("one"), row("two"); a != "1 4" || b != "1 4" {
		t.Fatalf("one %s (want 1 4: unchanged), two %s (want 1 4: rated)", a, b)
	}
}
