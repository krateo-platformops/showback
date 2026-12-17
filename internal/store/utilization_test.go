package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

var u0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func obs(feed, tenant, metric, unit string, q float64, at time.Time) Observed {
	return Observed{Feed: feed, Tenant: tenant, Metric: metric, WindowStart: at, WindowEnd: at.Add(5 * time.Minute), Quantity: q, Unit: unit}
}

func seedObserved(t *testing.T, st *Store, rows ...Observed) {
	t.Helper()
	if err := st.InsertObserved(context.Background(), rows, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
}

// line renders an item as "tenant/feed/metric n=.. avg=.. peak=.. latest=.. at=HH:MM", for exact comparison.
func line(it UtilItem) string {
	return fmt.Sprintf("%s/%s%s/%s n=%d avg=%g peak=%g latest=%g at=%s", it.Tenant, it.Composition, it.Feed, it.Metric, it.Windows, it.Avg, it.Peak, it.Latest, it.LatestAt.Format("15:04"))
}

func points(it UtilItem) string {
	var s []string
	for _, p := range it.Series {
		s = append(s, fmt.Sprintf("%s n=%d avg=%g peak=%g latest=%g", p.Start.Format("01-02T15:04"), p.Windows, p.Avg, p.Peak, p.Latest))
	}
	return strings.Join(s, " | ")
}

// Aggregation over seeded windows, with exact expected values: the average is the mean of the stored windows (a gap is absent, never zero),
// the peak their maximum, the latest the newest window's value, a bucket holds the windows that start in it and a bucket's values are those
// windows' own, never smoothed. The range is [from, to), a re-posted window counts once with its newest value, and another tenant's rows
// never enter a tenant's answer.
func TestUtilization_ExactAggregates(t *testing.T) {
	st := deriveStore(t, "util")
	ctx := context.Background()

	// Hour 10: twelve windows 1..12. Hour 11: three windows 2, 4, 9 (the rest of the hour was not observed).
	var rows []Observed
	for i := 0; i < 12; i++ {
		rows = append(rows, obs("compute", "acme", "compute.cpu", "core", float64(i+1), u0.Add(time.Duration(i)*5*time.Minute)))
	}
	for i, q := range []float64{2, 4, 9} {
		rows = append(rows, obs("compute", "acme", "compute.cpu", "core", q, u0.Add(time.Hour+time.Duration(i)*5*time.Minute)))
	}
	rows = append(rows,
		obs("compute", "acme", "compute.cpu", "core", 999, u0.Add(2*time.Hour)),    // starts at `to`: outside [from, to)
		obs("compute", "acme", "compute.cpu", "core", 777, u0.Add(-5*time.Minute)), // before from
		obs("llm", "acme", "llm_cost_usd", "usd", 0.5, u0),                         // another feed and metric of the tenant
		obs("llm", "acme", "llm_cost_usd", "usd", 1.5, u0.Add(5*time.Minute)),
		obs("compute", "globex", "compute.cpu", "core", 1000, u0), // another tenant
		obs("llm", "*", "llm_cost_usd", "usd", 4242, u0),          // the gateway total: not a tenant
	)
	seedObserved(t, st, rows...)
	// A window posted twice: the newest post wins and the window counts once.
	seedObserved(t, st, obs("compute", "acme", "storage.gib", "gib", 100, u0))
	time.Sleep(20 * time.Millisecond)
	seedObserved(t, st, obs("compute", "acme", "storage.gib", "gib", 40, u0))

	from, to := u0, u0.Add(2*time.Hour)
	got, err := st.Utilization(ctx, UtilParams{Tenant: "acme", From: from, To: to, Bucket: time.Hour, Series: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"acme/compute/compute.cpu n=15 avg=6.2 peak=12 latest=9 at=11:10",
		"acme/compute/storage.gib n=1 avg=40 peak=40 latest=40 at=10:00",
		"acme/llm/llm_cost_usd n=2 avg=1 peak=1.5 latest=1.5 at=10:05",
	}
	if len(got) != len(want) {
		t.Fatalf("items: %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if line(got[i]) != want[i] {
			t.Errorf("item %d:\n got %s\nwant %s", i, line(got[i]), want[i])
		}
	}
	if g, w := points(got[0]), "12-01T10:00 n=12 avg=6.5 peak=12 latest=12 | 12-01T11:00 n=3 avg=5 peak=9 latest=9"; g != w {
		t.Errorf("hourly series:\n got %s\nwant %s", g, w)
	}
	if g, w := points(got[2]), "12-01T10:00 n=2 avg=1 peak=1.5 latest=1.5"; g != w {
		t.Errorf("llm hourly series: %s", g)
	}

	// 5-minute buckets: every bucket is exactly one stored window's value.
	got, err = st.Utilization(ctx, UtilParams{Tenant: "acme", From: from, To: to, Bucket: 5 * time.Minute, Series: true})
	if err != nil {
		t.Fatal(err)
	}
	var exp []string
	for i := 0; i < 12; i++ {
		exp = append(exp, fmt.Sprintf("12-01T10:%02d n=1 avg=%d peak=%d latest=%d", i*5, i+1, i+1, i+1))
	}
	exp = append(exp, "12-01T11:00 n=1 avg=2 peak=2 latest=2", "12-01T11:05 n=1 avg=4 peak=4 latest=4", "12-01T11:10 n=1 avg=9 peak=9 latest=9")
	if g, w := points(got[0]), strings.Join(exp, " | "); g != w {
		t.Errorf("5-minute series:\n got %s\nwant %s", g, w)
	}
	// One day bucket holds all of them; the summary equals the whole range's.
	got, _ = st.Utilization(ctx, UtilParams{Tenant: "acme", From: from, To: to, Bucket: 24 * time.Hour, Series: true})
	if g, w := points(got[0]), "12-01T00:00 n=15 avg=6.2 peak=12 latest=9"; g != w {
		t.Errorf("daily series: %s", g)
	}
	// Without Series: the summary only.
	got, _ = st.Utilization(ctx, UtilParams{Tenant: "acme", From: from, To: to, Bucket: time.Hour})
	if len(got) != 3 || got[0].Series != nil {
		t.Errorf("no series asked: %+v", got)
	}

	// Tenant isolation, and the cross-tenant read: every tenant, the gateway's "*" total is not one.
	got, _ = st.Utilization(ctx, UtilParams{Tenant: "globex", From: from, To: to, Bucket: time.Hour})
	if len(got) != 1 || line(got[0]) != "globex/compute/compute.cpu n=1 avg=1000 peak=1000 latest=1000 at=10:00" {
		t.Errorf("globex: %+v", got)
	}
	got, _ = st.Utilization(ctx, UtilParams{From: from, To: to, Bucket: time.Hour})
	var tenants []string
	for _, it := range got {
		tenants = append(tenants, it.Tenant)
	}
	if g := strings.Join(tenants, ","); g != "acme,acme,acme,globex" {
		t.Errorf("all tenants: %s", g)
	}
	if got, _ := st.Utilization(ctx, UtilParams{Tenant: "nobody", From: from, To: to, Bucket: time.Hour, Series: true}); len(got) != 0 {
		t.Errorf("an unknown tenant has no rows: %+v", got)
	}
}

// Per composition, from the usage records that name one: the resources of a composition in the same window add up to the composition's value
// of that window, and avg/peak/latest are over those values. Another composition and another tenant never mix in.
func TestUtilization_Compositions(t *testing.T) {
	st := deriveStore(t, "utilc")
	st.zeroTenants = nil
	ctx := context.Background()
	mk := func(id, tenant, comp, res string, q float64, min int) UsageRecord {
		s := u0.Add(time.Duration(min) * time.Minute)
		return UsageRecord{RecordID: id, Org: "default", Tenant: tenant, Blueprint: "web-app", ResourceID: res, Metric: "compute.cpu", Quantity: q, Unit: "core", CompositionID: comp, WindowStart: s, WindowEnd: s.Add(5 * time.Minute), Source: "host-meter"}
	}
	recs := []UsageRecord{
		mk("a", "acme", "c1", "r1", 2, 0), mk("b", "acme", "c1", "r2", 3, 0), // window 10:00 of c1 = 5
		mk("c", "acme", "c1", "r1", 4, 5), mk("d", "acme", "c1", "r2", 2, 5), // window 10:05 of c1 = 6
		mk("e", "acme", "c2", "r3", 7, 0),
		mk("f", "globex", "c1", "r1", 100, 0),
		mk("g", "acme", "", "r9", 50, 0),  // no composition: not part of a composition's utilization
		mk("a", "acme", "c1", "r1", 2, 0), // re-delivered: counts once
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	from, to := u0, u0.Add(time.Hour)
	got, err := st.Utilization(ctx, UtilParams{Tenant: "acme", CompositionID: "c1", From: from, To: to, Bucket: 5 * time.Minute, Series: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || line(got[0]) != "acme/c1/compute.cpu n=2 avg=5.5 peak=6 latest=6 at=10:05" {
		t.Fatalf("c1: %+v", got)
	}
	if g, w := points(got[0]), "12-01T10:00 n=1 avg=5 peak=5 latest=5 | 12-01T10:05 n=1 avg=6 peak=6 latest=6"; g != w {
		t.Errorf("c1 series: %s", g)
	}
	got, _ = st.Utilization(ctx, UtilParams{Tenant: "acme", ByComposition: true, From: from, To: to, Bucket: time.Hour})
	if len(got) != 2 || line(got[0]) != "acme/c1/compute.cpu n=2 avg=5.5 peak=6 latest=6 at=10:05" || line(got[1]) != "acme/c2/compute.cpu n=1 avg=7 peak=7 latest=7 at=10:00" {
		t.Errorf("by composition: %+v", got)
	}
}
