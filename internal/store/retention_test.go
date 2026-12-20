package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func createQ(t *testing.T, st *Store, table string) string {
	t.Helper()
	return scalar(t, st, "SELECT create_table_query FROM system.tables WHERE database = '"+st.db+"' AND name = '"+table+"'")
}

func hasTTL(t *testing.T, st *Store, table string) bool {
	t.Helper()
	return ttlMonths.MatchString(createQ(t, st, table))
}

// Raw rows expire by window start, the rollups never do, and the rollups keep what raw has lost.
func TestRetention_RawExpiresRollupsKeep(t *testing.T) {
	ctx := context.Background()
	st := testStore(t, "ret")

	// An estate that has no retention yet (the previous release): old and recent usage, rated and
	// rolled up.
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tb := range append([]string{"showback_daily", "showback_daily_by_tag"}, ttlTables()...) {
		if hasTTL(t, st, tb) {
			t.Fatalf("%s has a TTL with retention 0", tb)
		}
	}
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "b", Metric: "cpu", Unit: "core-hour", UnitPrice: 2, ValidFrom: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := time.Date(now.Year(), now.Month(), 10, 10, 0, 0, 0, time.UTC).AddDate(0, -20, 0)
	recent := time.Date(now.Year(), now.Month(), 10, 10, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	var recs []UsageRecord
	for _, r := range []UsageRecord{
		usage("o1", "acme", "cpu", "adapter", "core-hour", 3, old),
		usage("r1", "acme", "cpu", "adapter", "core-hour", 5, recent),
	} {
		r.Tags = map[string]string{"team": "x"}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertObserved(ctx, []Observed{
		{Feed: FeedCompute, Tenant: "acme", Metric: "cpu", WindowStart: old, WindowEnd: old.Add(5 * time.Minute), Quantity: 3, Unit: "core-hour"},
		{Feed: FeedCompute, Tenant: "acme", Metric: "cpu", WindowStart: recent, WindowEnd: recent.Add(5 * time.Minute), Quantity: 5, Unit: "core-hour"},
	}, "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	day := func(ts time.Time) string { return ts.Format("2006-01-02") }
	rollup := func() map[string]string {
		out := map[string]string{}
		for _, tb := range []string{"showback_daily", "showback_daily_by_tag"} {
			for _, d := range []time.Time{old, recent} {
				out[tb+" "+day(d)] = scalar(t, st, "SELECT concat(toString(count()), '/', toString(sum(quantity)), '/', toString(sum(cost))) FROM "+st.db+"."+tb+" WHERE day = '"+day(d)+"'")
			}
		}
		return out
	}
	want := map[string]string{}
	for _, tb := range []string{"showback_daily", "showback_daily_by_tag"} {
		want[tb+" "+day(old)] = "1/3/6" // one row per day (the by-tag table has one tag key)
		want[tb+" "+day(recent)] = "1/5/10"
	}
	assertRollup := func(when string) {
		t.Helper()
		got := rollup()
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: %s = %q, want %q", when, k, got[k], v)
			}
		}
	}
	assertRollup("before the retention")

	// Upgrade to a 13 month retention: views recreated, TTL set, second start does nothing more.
	st.rawMonths = 13
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tb := range ttlTables() {
		if !hasTTL(t, st, tb) || !strings.Contains(createQ(t, st, tb), "toIntervalMonth(13)") {
			t.Errorf("%s has no 13 month TTL: %s", tb, createQ(t, st, tb))
		}
	}
	for _, tb := range []string{"showback_daily", "showback_daily_by_tag"} {
		if hasTTL(t, st, tb) {
			t.Errorf("rollup %s must have no TTL", tb)
		}
	}
	if !strings.Contains(createQ(t, st, "mv_showback_daily"), "toIntervalMonth(13)") {
		t.Error("the rollup view was not recreated for 13 months")
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// Force the TTL: the old raw rows go (the TTL is materialized by a mutation, so wait for it).
	rawCount := func(tb string) string {
		return scalar(t, st, "SELECT count() FROM "+st.db+"."+tb+" WHERE tenant = 'acme'")
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		for _, tb := range ttlTables() {
			exec(t, st, "OPTIMIZE TABLE "+st.db+"."+tb+" FINAL")
		}
		obsCount := scalar(t, st, "SELECT count() FROM "+st.db+".usage_observed WHERE tenant = 'acme'")
		if rawCount("usage_records") == "1" && rawCount("showback_records") == "1" && obsCount == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("raw rows not expired: usage_records %s, showback_records %s", rawCount("usage_records"), rawCount("showback_records"))
		}
		time.Sleep(time.Second)
	}
	if n := scalar(t, st, "SELECT count() FROM "+st.db+".usage_records WHERE window_start < now() - INTERVAL 13 MONTH"); n != "0" {
		t.Errorf("%s expired rows left", n)
	}

	// The surviving observed row is the recent one, and the unattributed view still answers for it (the expired window is just absent).
	if got := scalar(t, st, "SELECT concat(toString(count()), '/', toString(sum(observed))) FROM "+st.db+".unattributed WHERE tenant = 'acme'"); got != "1/5" {
		t.Errorf("unattributed after observed expiry = %q, want 1/5", got)
	}

	// The rollups, refreshed from the now partial raw tables (twice: a refresh is repeatable and the
	// view's own refresh already ran), still have the expired day, and the live day is exact.
	for i := 0; i < 2; i++ {
		if err := st.RefreshRollups(ctx); err != nil {
			t.Fatal(err)
		}
		assertRollup("after the raw rows expired")
	}
	// A re-rate of a live window leaves the history alone.
	if err := st.Rerate(ctx, recent.Add(-time.Hour), recent.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	assertRollup("after a rerate")

	// Back to forever: the TTL is removed and the views follow.
	st.rawMonths = 0
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tb := range ttlTables() {
		if hasTTL(t, st, tb) {
			t.Errorf("%s still has a TTL after retention 0", tb)
		}
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	assertRollup("after retention 0")
}

// A new estate gets the same result as an upgraded one.
func TestRetention_NewEstate(t *testing.T) {
	st := testStore(t, "retnew")
	st.rawMonths = 6
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tb := range ttlTables() {
		if !strings.Contains(createQ(t, st, tb), "toDateTime(window_start) + toIntervalMonth(6)") {
			t.Errorf("%s: %s", tb, createQ(t, st, tb))
		}
	}
	if _, err := Open(Config{Addr: "x:1", Database: "d", RawMonths: -1}, nil); err == nil {
		t.Error("a negative retention must be refused")
	}
}
