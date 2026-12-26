package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A price added for a period prices the unpriced rows of that period, and nothing else.
func TestUnpricedNowPriced(t *testing.T) {
	st := testStore(t, "unpriced")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Hour).Add(-72 * time.Hour)
	price := func(metric string, unit float64, from time.Time) {
		t.Helper()
		if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "bp", Metric: metric, Unit: "h", UnitPrice: unit, ValidFrom: from}}); err != nil {
			t.Fatal(err)
		}
	}
	rec := func(id, metric string) UsageRecord {
		return UsageRecord{RecordID: id, Org: "o", Tenant: "t1", Blueprint: "bp", ResourceID: id, Metric: metric, Quantity: 4, Unit: "h", WindowStart: start, WindowEnd: start.Add(time.Hour), Source: "adapter"}
	}
	row := func(id string) string {
		t.Helper()
		return scalar(t, st, fmt.Sprintf("SELECT concat(rating_status, ' ', ifNull(toString(cost), 'none'), ' ', toString(rated_at)) FROM %s.showback_records FINAL WHERE record_id = '%s'", st.db, id))
	}
	mark := func() string {
		t.Helper()
		m, err := st.PriceMark(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// The planted row: rated 0 at a real price of 0.
	price("free", 0, start.Add(-24*time.Hour))
	if err := st.InsertUsage(ctx, []UsageRecord{rec("zero", "free"), rec("wait", "cpu"), rec("older", "gpu")}); err != nil {
		t.Fatal(err)
	}
	zero := row("zero")
	before := mark()
	// Its price is then changed: a stated amount, zero included, stays. A price that starts after the window does not count.
	price("free", 5, start.Add(-24*time.Hour))
	price("gpu", 7, start.Add(24*time.Hour))
	if mark() == before {
		t.Fatal("the price mark did not change with the price list")
	}
	if _, n, err := st.UnpricedNowPriced(ctx, 10); err != nil || n != 0 {
		t.Fatalf("nothing is covered yet: %d %v", n, err)
	}
	price("cpu", 0.5, start.Add(-24*time.Hour))
	rows, n, err := st.UnpricedNowPriced(ctx, 10)
	if err != nil || n != 1 || len(rows) != 1 || rows[0].RecordID != "wait" {
		t.Fatalf("covered: %d %v %v", n, rows, err)
	}
	if err := st.RateAgain(ctx, rows); err != nil {
		t.Fatal(err)
	}
	priced := row("wait")
	if got := scalar(t, st, fmt.Sprintf("SELECT concat(rating_status, ' ', toString(cost)) FROM %s.showback_records FINAL WHERE record_id = 'wait'", st.db)); got != "rated 2" {
		t.Fatalf("priced later: %s", got)
	}
	if got := row("zero"); got != zero {
		t.Fatalf("a stated 0 changed: %s, was %s", got, zero)
	}
	// A second pass changes nothing.
	if _, n, err := st.UnpricedNowPriced(ctx, 10); err != nil || n != 0 || row("wait") != priced {
		t.Fatalf("second pass: %d %v %s", n, err, row("wait"))
	}
}
