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

// What one look costs on a large table (run by hand: SHOWBACK_UNRATED_COST_ROWS=<rows>).
func TestMissingRatings_Cost(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("SHOWBACK_UNRATED_COST_ROWS"))
	if n == 0 {
		t.Skip("SHOWBACK_UNRATED_COST_ROWS not set")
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
	for _, c := range []struct {
		name  string
		since time.Time
	}{{"72h", time.Now().Add(-72 * time.Hour)}, {"all", time.Time{}}} {
		at := time.Now()
		_, found, err := st.MissingRatings(ctx, c.since, time.Now().Add(time.Minute), 1000)
		t.Logf("rows=%d look=%s took=%s found=%d err=%v", n, c.name, time.Since(at).Round(time.Millisecond), found, err)
		if err != nil {
			t.Error(err)
		}
	}
	// Under a memory limit: does a look fail with an error, and does the store answer afterwards?
	limited := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"max_memory_usage": uint64(2 << 30)}))
	for _, name := range []string{"first", "second"} {
		at := time.Now()
		_, _, err := st.MissingRatings(limited, time.Time{}, time.Now().Add(time.Minute), 1000)
		t.Logf("rows=%d limit=2GiB look=all try=%s took=%s err=%.200v", n, name, time.Since(at).Round(time.Millisecond), err)
	}
	at72 := time.Now()
	_, _, err72 := st.MissingRatings(limited, time.Now().Add(-72*time.Hour), time.Now().Add(time.Minute), 1000)
	t.Logf("rows=%d limit=2GiB look=72h took=%s err=%.200v", n, time.Since(at72).Round(time.Millisecond), err72)
	// Every row is unpriced (no price list): then a price covers them all.
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "bp", Metric: "cpu", Unit: "h", UnitPrice: 1, ValidFrom: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	batch, found, err := st.UnpricedNowPriced(ctx, 1000)
	t.Logf("rows=%d unpriced look took=%s found=%d err=%v", n, time.Since(at).Round(time.Millisecond), found, err)
	atU := time.Now()
	_, _, errU := st.UnpricedNowPriced(limited, 1000)
	t.Logf("rows=%d limit=2GiB unpriced look took=%s err=%.200v", n, time.Since(atU).Round(time.Millisecond), errU)
	at = time.Now()
	err = st.RateAgain(ctx, batch)
	t.Logf("rows=%d one batch of %d rated in %s err=%v", n, len(batch), time.Since(at).Round(time.Millisecond), err)
}
