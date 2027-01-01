package store

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"
)

// hoursOf is "units level_hours" of a query's only row for a metric.
func hoursOf(t *testing.T, rows []ShowbackRow, metric string) (units []string, hours *float64) {
	t.Helper()
	n := 0
	for _, r := range rows {
		if r.Metric == metric {
			units, hours = r.Units, r.LevelHours
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d rows for %s, want 1: %+v", n, metric, rows)
	}
	slices.Sort(units)
	return units, hours
}

func wantHours(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil || math.Abs(*got-want) > 1e-9 {
		v := "none"
		if got != nil {
			v = fmt.Sprint(*got)
		}
		t.Errorf("%s: %s hours, want %v", what, v, want)
	}
}

// Hours worked out by hand, from records of five minutes, of an hour, of pieces of a window, of a level that changes, in every rollup and on
// the page of one composition; the quantity and the cost next to them are the sums they always were.
func TestUsageHours_AKnownLoad(t *testing.T) {
	st := deriveStore(t, "hours")
	ctx := context.Background()
	d := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "*", Metric: "compute.cpu", Unit: "core", UnitPrice: 0.25, Currency: "USD", ValidFrom: d.AddDate(0, -3, 0)},
		{PriceListID: "p", Blueprint: "*", Metric: "compute.memory", Unit: "GiB", UnitPrice: 1, Currency: "USD", ValidFrom: d.AddDate(0, -3, 0)},
		{PriceListID: "p", Blueprint: "*", Metric: "vcpu.used", Unit: "core", UnitPrice: 1, Currency: "USD", ValidFrom: d.AddDate(0, -3, 0)}}); err != nil {
		t.Fatal(err)
	}
	var recs []UsageRecord
	add := func(id, metric, unit, team string, q float64, ws time.Time, length time.Duration, ps, pe *time.Time) {
		r := UsageRecord{RecordID: id, Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: id, Metric: metric, Quantity: q, Unit: unit, WindowStart: ws, WindowEnd: ws.Add(length),
			Source: "host-meter", CompositionID: "c1", PieceStart: ps, PieceEnd: pe}
		if team != "" {
			r.Tags = map[string]string{"team": team}
		}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	at := func(m int) *time.Time { x := d.Add(time.Duration(m) * time.Minute); return &x }
	// 2 cores for 3 hours in 36 windows of five minutes: 6 core-hours, 72 summed
	for i := 0; i < 36; i++ {
		add(fmt.Sprintf("cpu%d", i), "compute.cpu", "core", "red", 2, d.Add(time.Duration(i)*5*time.Minute), 5*time.Minute, nil, nil)
	}
	// 4 cores for one window of an hour: 4 core-hours
	add("hour", "compute.cpu", "core", "", 4, d.Add(5*time.Hour), time.Hour, nil, nil)
	// 6 cores, sampled by two processes: [360m, 362m) and [362m, 365m) of one window: 6 x 2/5 + 6 x 3/5, so 6 x 5 min = 0.5 core-hours
	add("pa", "compute.cpu", "core", "blue", 6*2./5, d.Add(6*time.Hour), 5*time.Minute, nil, at(362))
	add("pb", "compute.cpu", "core", "blue", 6*3./5, d.Add(6*time.Hour), 5*time.Minute, at(362), nil)
	// two units under one metric
	add("g", "compute.memory", "GiB", "", 1, d, time.Hour, nil, nil)
	add("m", "compute.memory", "MiB", "", 1024, d.Add(time.Hour), time.Hour, nil, nil)
	// windows of fifteen minutes on the next day: 3 cores for 45 minutes = 2.25
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf("q%d", i), "vcpu.used", "cores", "", 3, d.AddDate(0, 0, 1).Add(time.Duration(i)*15*time.Minute), 15*time.Minute, nil, nil)
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	// a disk a MeterDefinition measures: 10 GiB for half an hour, 20 GiB for the other half and the next hour: 5 + 10 + 20 = 35 GiB-hours
	d1 := d.Add(10 * time.Hour)
	end := d1.Add(2 * time.Hour)
	insertRev(t, st, managed("disk", "c1", "storage.gib", 10, "ssd", d1, d1, nil), managed("disk", "c1", "storage.gib", 20, "ssd", d1, d1.Add(30*time.Minute), &end))
	okHeartbeat(t, st, FeedExternal, "acme", d1.Add(6*time.Hour))
	if _, err := st.Derive(ctx, DeriveParams{From: d1, To: d1.Add(3 * time.Hour), Grace: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "*", Metric: "storage.gib", Unit: "GiB-hour", UnitPrice: 1, Currency: "USD", ValidFrom: d.AddDate(0, -3, 0)}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Rerate(ctx, d, d.AddDate(0, 0, 2)); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}

	for _, g := range []struct{ name, granularity string }{{"daily", "daily"}, {"monthly", "monthly"}} {
		q := QueryParams{Tenant: "acme", Granularity: g.granularity, From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
		rows, err := st.QueryShowback(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range []struct {
			metric string
			units  []string
			hours  float64
		}{{"compute.cpu", []string{"core"}, 6 + 4 + 0.5}, {"vcpu.used", []string{"cores"}, 2.25}, {"storage.gib", []string{"gib"}, 35}, {"compute.memory", []string{"GiB", "MiB"}, 1025}} {
			u, h := hoursOf(t, rows, w.metric)
			wantHours(t, g.name+" "+w.metric, h, w.hours)
			if !slices.Equal(u, w.units) {
				t.Errorf("%s %s: units %v, want %v", g.name, w.metric, u, w.units)
			}
		}
		for _, r := range rows {
			if r.Metric == "compute.cpu" && (math.Abs(r.Quantity-(72+4+6)) > 1e-9 || math.Abs(r.Cost-82*0.25) > 1e-9) {
				t.Errorf("%s: quantity %v cost %v, want the sums 82 and 20.5", g.name, r.Quantity, r.Cost)
			}
		}
		// by one tag, with the remainder, and by tag sets: the parts are the whole
		q.Metric = "compute.cpu"
		for what, read := range map[string]func() ([]ShowbackRow, error){
			"one tag": func() ([]ShowbackRow, error) { p := q; p.TagKey = "team"; return st.QueryShowback(ctx, p) },
			"tag sets": func() ([]ShowbackRow, error) {
				p := q
				p.TagKeys = []string{"team"}
				return st.QueryShowbackTags(ctx, p)
			},
		} {
			rows, err := read()
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]*float64{}
			for _, r := range rows {
				v := r.Tags["team"]
				if r.TagValue != nil {
					v = *r.TagValue
				}
				got[v] = r.LevelHours
				if !slices.Equal(r.Units, []string{"core"}) {
					t.Errorf("%s, %s, %q: units %v", g.name, what, v, r.Units)
				}
			}
			wantHours(t, g.name+" "+what+" red", got["red"], 6)
			wantHours(t, g.name+" "+what+" blue", got["blue"], 0.5)
			wantHours(t, g.name+" "+what+" no team", got[""], 4)
		}
	}

	items, err := st.CompositionItems(ctx, "acme", "c1", d, d.AddDate(0, 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, it := range items {
		got[it.Metric+"/"+it.Unit] = it.LevelHours
	}
	for k, want := range map[string]float64{"compute.cpu/core": 10.5, "storage.gib/gib": 35, "compute.memory/GiB": 1, "compute.memory/MiB": 1024, "vcpu.used/cores": 2.25} {
		v := got[k]
		wantHours(t, "composition "+k, &v, want)
	}

	m, err := st.LedgerMetrics(ctx)
	if err != nil || len(m) != 1 || !m["storage.gib"] {
		t.Errorf("the ledger's metrics: %v %v", m, err)
	}
}

// Of two overlapping pieces the older is trimmed when it is read, and so are its hours.
func TestUsageHours_FollowTheFence(t *testing.T) {
	st, _, _ := fenceStore(t, "hoursfence")
	piece(t, st, "old", 1, 0, 3*time.Minute, ep(4))
	piece(t, st, "new", 1, 2*time.Minute, 5*time.Minute, ep(5))
	if err := st.RefreshRollups(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := st.QueryShowback(context.Background(), QueryParams{Tenant: "acme", Metric: "compute.cpu"})
	if err != nil {
		t.Fatal(err)
	}
	_, h := hoursOf(t, rows, "compute.cpu")
	wantHours(t, "one core over a window of five minutes", h, 5./60)
}

// An estate of an earlier release: the tables gain the columns, the views are replaced, a day that still has its raw rows gets its hours, a day
// that has none keeps its quantity and cost and has no hours, and neither has the month it is in. A second start changes nothing.
func TestMigrate_UsageUnits(t *testing.T) {
	st := testStore(t, "units")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	d := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "b", Metric: "compute.cpu", Unit: "core", UnitPrice: 2, ValidFrom: d.AddDate(-1, 0, 0)}}); err != nil {
		t.Fatal(err)
	}
	r := usage("r1", "acme", "compute.cpu", "adapter", "core", 5, d)
	r.Tags = map[string]string{"team": "red"}
	if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
		t.Fatal(err)
	}
	// what the earlier release had: no such column, its own views, and a day whose raw rows are gone
	// (its tag set has one tag more, so a month by team adds a row without hours to one that has them)
	for _, v := range append(slices.Clone(rollupViews), monthlyViews...) {
		exec(t, st, "DROP VIEW "+st.db+"."+v)
	}
	for _, tb := range rollupTables {
		exec(t, st, "ALTER TABLE "+st.db+"."+tb+" DROP COLUMN units, DROP COLUMN level_hours")
	}
	exec(t, st, "CREATE VIEW "+st.db+".showback_monthly AS SELECT toStartOfMonth(day) AS month, org, tenant, blueprint, metric, currency, sum(quantity) AS quantity, sum(cost) AS cost FROM "+st.db+".showback_daily GROUP BY month, org, tenant, blueprint, metric, currency")
	exec(t, st, "INSERT INTO "+st.db+".showback_daily (day, org, tenant, blueprint, metric, currency, quantity, cost) VALUES ('2026-12-01', 'o', 'acme', 'b', 'compute.cpu', '', 7, 14)")
	exec(t, st, "INSERT INTO "+st.db+".showback_daily_by_tag (day, org, tenant, blueprint, metric, currency, tag_key, tag_value, quantity, cost) VALUES ('2026-12-01', 'o', 'acme', 'b', 'compute.cpu', '', 'team', 'red', 7, 14)")
	exec(t, st, "INSERT INTO "+st.db+".showback_daily_by_tags (day, org, tenant, blueprint, metric, currency, tags, quantity, cost) VALUES ('2026-12-01', 'o', 'acme', 'b', 'compute.cpu', '', map('team', 'red', 'env', 'prod'), 7, 14)")

	for i := 0; i < 2; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
		if err := st.RefreshRollups(ctx); err != nil {
			t.Fatal(err)
		}
		for what, p := range map[string]QueryParams{"plain": {}, "one tag": {TagKey: "team", TagValue: "red"}, "tag sets": {TagKeys: []string{"team"}}} {
			read := st.QueryShowback
			if p.TagKeys != nil {
				read = st.QueryShowbackTags
			}
			p.Tenant, p.Granularity = "acme", "daily"
			rows, err := read(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 || rows[0].Quantity != 7 || rows[0].Cost != 14 || rows[0].LevelHours != nil || len(rows[0].Units) != 0 {
				t.Errorf("start %d, %s: the day without raw rows: %+v", i+1, what, rows)
				continue
			}
			wantHours(t, what+": the day with raw rows", rows[1].LevelHours, 5)
			p.Granularity = "monthly"
			if rows, err = read(ctx, p); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Quantity != 12 || rows[0].Cost != 24 || rows[0].LevelHours != nil {
				t.Errorf("start %d, %s: a month with such a day has its sums and no hours: %+v", i+1, what, rows)
			}
		}
	}
}
