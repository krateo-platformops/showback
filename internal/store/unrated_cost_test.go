package store

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// The looks on a large table find exactly what there is, within a memory limit of 2 GiB a query. 100,000 rows by default;
// SHOWBACK_UNRATED_COST_ROWS=<rows> makes it larger for a measuring run.
func TestMissingRatings_Cost(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("SHOWBACK_UNRATED_COST_ROWS"))
	if n <= 0 {
		n = 100_000
	}
	st := testStore(t, "cost")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// 12 months of windows, rated by the view on insert, stored "now".
	for i := 0; i < n; i += 1_000_000 {
		q := fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, ingested_at)
			SELECT concat('c', hex(sipHash128(number))), 'o', concat('t', toString(number %% 50)), 'bp', concat('r', toString(number %% 500)), 'cpu', 1, 'h',
			       now() - toIntervalSecond(intHash64(number) %% 31536000), now(), now64(3) - toIntervalSecond(intHash64(number) %% 31536000) FROM numbers(%d, %d)`, st.db, i, min(1_000_000, n-i))
		if err := st.conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// 100 rows stored while the rating view is absent: they, and only they, are without a rating.
	var create string
	if err := st.conn.QueryRow(ctx, fmt.Sprintf("SELECT create_table_query FROM system.tables WHERE database='%s' AND name='price_periods'", st.db)).Scan(&create); err != nil {
		t.Fatal(err)
	}
	if err := st.conn.Exec(ctx, fmt.Sprintf("DROP VIEW %s.price_periods SETTINGS check_table_dependencies = 0", st.db)); err != nil {
		t.Fatal(err)
	}
	if err := st.conn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, ingested_at)
		SELECT concat('p', toString(number)), 'o', 't0', 'bp', 'r', 'cpu', 1, 'h', now() - INTERVAL 1 HOUR, now(), now64(3) FROM numbers(100)`, st.db)); err == nil {
		t.Fatal("the insert should fail while the view is missing")
	}
	if err := st.conn.Exec(ctx, create); err != nil {
		t.Fatal(err)
	}
	limited := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"max_memory_usage": uint64(2 << 30)}))
	for _, c := range []struct {
		name  string
		since time.Time
	}{{"72h", time.Now().Add(-72 * time.Hour)}, {"all", time.Time{}}} {
		at := time.Now()
		_, found, err := st.MissingRatings(limited, c.since, time.Now().Add(time.Minute), 1000)
		t.Logf("rows=%d look=%s took=%s found=%d", n, c.name, time.Since(at).Round(time.Millisecond), found)
		if err != nil || found != 100 {
			t.Fatalf("look %s: found %d, want 100, %v", c.name, found, err)
		}
	}
	// The other rows are unpriced (no price list yet): then a price covers them all.
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "bp", Metric: "cpu", Unit: "h", UnitPrice: 1, ValidFrom: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	batch, found, err := st.UnpricedNowPriced(limited, 1000)
	t.Logf("rows=%d unpriced look took=%s found=%d", n, time.Since(at).Round(time.Millisecond), found)
	if err != nil || found != uint64(n) || len(batch) != min(n, 1000) {
		t.Fatalf("unpriced: found %d, want %d, batch %d, %v", found, n, len(batch), err)
	}
	at = time.Now()
	if err := st.RateAgain(limited, batch); err != nil {
		t.Fatal(err)
	}
	t.Logf("rows=%d one batch of %d rated in %s", n, len(batch), time.Since(at).Round(time.Millisecond))
	if _, left, err := st.UnpricedNowPriced(limited, 1); err != nil || left != uint64(n-len(batch)) {
		t.Fatalf("after one batch: %d left, want %d, %v", left, n-len(batch), err)
	}
}
