package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// One usage row per record id and hour: a resource whose level changes inside an hour, or a composition whose blueprint_version changes
// inside an hour, yields several ledger intervals for that hour, and the hour must still be ONE row holding their sum.

func ledgerCount(t *testing.T, st *Store) string {
	t.Helper()
	// No FINAL: counts every stored row, so a pass that writes an unchanged hour again shows.
	return scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records WHERE source = 'ledger'", st.db))
}

func versionOf(t *testing.T, st *Store, resource, metric, hour string) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(groupArray(blueprint_version), ',') FROM %s.usage_records FINAL
		WHERE source = 'ledger' AND resource_id = '%s' AND metric = '%s' AND formatDateTime(window_start, '%%H:%%i') = '%s'`, st.db, resource, metric, hour))
}

func priced(t *testing.T, st *Store) {
	t.Helper()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(context.Background(), []PriceEntry{
		{PriceListID: "pl", Blueprint: "*", Metric: MetricCompositionAct, Unit: "composition-hour", UnitPrice: 2, Currency: "USD", ValidFrom: from},
		{PriceListID: "pl", Blueprint: "*", Metric: MetricCompositionNew, Unit: "composition", UnitPrice: 5, Currency: "USD", ValidFrom: from},
	}); err != nil {
		t.Fatal(err)
	}
}

var hp = DeriveParams{From: d0, To: d0.Add(3 * time.Hour), Grace: time.Minute}

// (a) A disk grows from 10 to 20 GiB at 10:30: the hour holds 10 x 0.5 + 20 x 0.5 = 15, not 5 or 10.
func TestDerive_LevelChangeInsideTheHourIsOneRowWithTheSum(t *testing.T) {
	st := deriveStore(t, "hourlevel")
	ctx := context.Background()
	insertRev(t, st,
		managed("disk", "c1", "storage.gib", 10, "ssd", d0, d0, nil),
		managed("disk", "c1", "storage.gib", 20, "ssd", d0, d0.Add(30*time.Minute), nil),
	)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	if _, err := st.Derive(ctx, hp); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "disk"); got != "storage.gib@10:00=15[ssd] storage.gib@11:00=20[ssd] storage.gib@12:00=20[ssd]" {
		t.Errorf("level 10 -> 20 at 10:30: %s", got)
	}
	if n := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = 'disk' AND formatDateTime(window_start, '%%H') = '10'", st.db)); n != "1" {
		t.Errorf("rows for the 10:00 hour: %s", n)
	}
}

// (b) A composition moves to another blueprint version at 10:30: active is 1.0 for the hour (not 0.5), created stays 1, and the row carries
// the version of the latest interval.
func TestDerive_VersionChangeInsideTheHour(t *testing.T) {
	st := deriveStore(t, "hourversion")
	ctx := context.Background()
	priced(t, st)
	c1 := ResourceRevision{Tenant: "acme", ResourceID: "c1", Type: TypeComposition, Blueprint: "web-app", BlueprintVersion: "0.1.0", Attributes: map[string]string{"name": "shop"}, StartedAt: d0, RevisionStart: d0}
	c2 := c1
	c2.BlueprintVersion, c2.RevisionStart = "0.2.0", d0.Add(30*time.Minute)
	insertRev(t, st, c1, c2)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	if _, err := st.Derive(ctx, hp); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "c1"); got != "composition.active@10:00=1 composition.active@11:00=1 composition.active@12:00=1 composition.created@10:00=1" {
		t.Errorf("version change at 10:30: %s", got)
	}
	if got := versionOf(t, st, "c1", "composition.active", "10:00"); got != "0.2.0" {
		t.Errorf("the 10:00 row carries the version of the latest interval: %q", got)
	}
	if got := versionOf(t, st, "c1", "composition.created", "10:00"); got != "0.1.0" {
		t.Errorf("created stays with the version the composition started with: %q", got)
	}
}

// (c) Three revisions in one hour, the first and the third identical: 4 x 20 min x level 1 + 20 min x level 3 + 20 min x level 1 ... = 5/3.
func TestDerive_ThreeRevisionsInOneHour(t *testing.T) {
	st := deriveStore(t, "hourthree")
	ctx := context.Background()
	insertRev(t, st,
		managed("r", "c1", "storage.gib", 3, "ssd", d0, d0, nil),
		managed("r", "c1", "storage.gib", 9, "ssd", d0, d0.Add(20*time.Minute), nil),
		managed("r", "c1", "storage.gib", 3, "ssd", d0, d0.Add(40*time.Minute), nil),
	)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	if _, err := st.Derive(ctx, hp); err != nil {
		t.Fatal(err)
	}
	// 3 x 1/3 + 9 x 1/3 + 3 x 1/3 = 5
	if got := derived(t, st, "r"); got != "storage.gib@10:00=5[ssd] storage.gib@11:00=3[ssd] storage.gib@12:00=3[ssd]" {
		t.Errorf("three revisions in the 10:00 hour: %s", got)
	}
}

// (d) A second pass with no news writes nothing: the stored value matches the one candidate of the hour.
func TestDerive_SecondPassWritesNothingWhenAnHourHasSeveralIntervals(t *testing.T) {
	st := deriveStore(t, "hourstable")
	ctx := context.Background()
	priced(t, st)
	c1 := ResourceRevision{Tenant: "acme", ResourceID: "c1", Type: TypeComposition, Blueprint: "web-app", BlueprintVersion: "0.1.0", Attributes: map[string]string{"name": "shop"}, StartedAt: d0, RevisionStart: d0}
	c2 := c1
	c2.BlueprintVersion, c2.RevisionStart = "0.2.0", d0.Add(30*time.Minute)
	insertRev(t, st, c1, c2,
		managed("disk", "c1", "storage.gib", 10, "ssd", d0, d0, nil),
		managed("disk", "c1", "storage.gib", 20, "ssd", d0, d0.Add(30*time.Minute), nil),
	)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	if _, err := st.Derive(ctx, hp); err != nil {
		t.Fatal(err)
	}
	before := ledgerCount(t, st)
	for i := 0; i < 3; i++ {
		if _, err := st.Derive(ctx, hp); err != nil {
			t.Fatal(err)
		}
	}
	if after := ledgerCount(t, st); after != before {
		t.Errorf("unchanged passes wrote rows (count without FINAL): %s -> %s", before, after)
	}
}

// Rows written wrongly by the earlier derivation (one interval of the hour instead of the sum) are corrected by the next pass that covers
// their window, and by a remeter for older ones.
func TestDerive_WrongHourFromEarlierVersionIsCorrected(t *testing.T) {
	for _, mode := range []string{"derive", "remeter"} {
		t.Run(mode, func(t *testing.T) {
			st := deriveStore(t, "hourfix"+mode)
			ctx := context.Background()
			insertRev(t, st,
				managed("disk", "c1", "storage.gib", 10, "ssd", d0, d0, nil),
				managed("disk", "c1", "storage.gib", 20, "ssd", d0, d0.Add(30*time.Minute), nil),
			)
			okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
			// What the earlier version left: the 10:00 row with only one interval's share (5).
			wrong := UsageRecord{Source: "ledger", Org: DefaultOrg, Tenant: "acme", Blueprint: "web-app", ResourceID: "disk", Metric: "storage.gib", Unit: "gib",
				CompositionID: "c1", Class: "ssd", Quantity: 5, WindowStart: d0, WindowEnd: d0.Add(time.Hour)}
			if err := wrong.Validate(); err != nil {
				t.Fatal(err)
			}
			if err := st.InsertUsage(ctx, []UsageRecord{wrong}); err != nil {
				t.Fatal(err)
			}
			if got := derived(t, st, "disk"); got != "storage.gib@10:00=5[ssd]" {
				t.Fatalf("setup: %s", got)
			}
			if mode == "derive" {
				if _, err := st.Derive(ctx, hp); err != nil {
					t.Fatal(err)
				}
			} else if _, err := st.Remeter(ctx, d0, d0.Add(3*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if got := derived(t, st, "disk"); got != "storage.gib@10:00=15[ssd] storage.gib@11:00=20[ssd] storage.gib@12:00=20[ssd]" {
				t.Errorf("after %s: %s", mode, got)
			}
		})
	}
}

// A remeter over a range with an hour of several intervals keeps that hour (its one candidate id is known, so it is not zeroed as stale).
func TestRemeter_KeepsAnHourOfSeveralIntervals(t *testing.T) {
	st := deriveStore(t, "hourremeter")
	ctx := context.Background()
	insertRev(t, st,
		managed("disk", "c1", "storage.gib", 10, "ssd", d0, d0, nil),
		managed("disk", "c1", "storage.gib", 20, "ssd", d0, d0.Add(30*time.Minute), nil),
	)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	if _, err := st.Derive(ctx, hp); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Remeter(ctx, d0, d0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "disk"); got != "storage.gib@10:00=15[ssd] storage.gib@11:00=20[ssd] storage.gib@12:00=20[ssd]" {
		t.Errorf("after a remeter: %s", got)
	}
}

// Remeter cuts the range to whole hours and derives AND rates exactly those hours: a range that starts or ends inside an hour with a change
// must leave that hour right in quantity and in amount. (The lifecycle price is irrelevant here; storage is priced at 2 per gib-hour.)
func TestRemeter_RangeEdgesInsideTheChangedHour(t *testing.T) {
	for _, c := range []struct {
		name     string
		from, to time.Time
	}{
		{"from inside the hour", d0.Add(30 * time.Minute), d0.Add(3 * time.Hour)},
		{"to exactly at the change plus an hour", d0, d0.Add(time.Hour + 30*time.Minute)},
		{"to at the hour", d0, d0.Add(2 * time.Hour)},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := deriveStore(t, "edge")
			ctx := context.Background()
			if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "web-app", Metric: "storage.gib", Class: "ssd", Unit: "gib-hour", UnitPrice: 2, Currency: "USD", ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
				t.Fatal(err)
			}
			insertRev(t, st,
				managed("disk", "c1", "storage.gib", 10, "ssd", d0, d0, nil),
				managed("disk", "c1", "storage.gib", 20, "ssd", d0, d0.Add(30*time.Minute), nil),
			)
			okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
			// What the earlier version left for the changed hour: one interval's share, rated.
			wrong := UsageRecord{Source: "ledger", Org: DefaultOrg, Tenant: "acme", Blueprint: "web-app", ResourceID: "disk", Metric: "storage.gib", Unit: "gib-hour",
				CompositionID: "c1", Class: "ssd", Quantity: 5, WindowStart: d0, WindowEnd: d0.Add(time.Hour)}
			if err := wrong.Validate(); err != nil {
				t.Fatal(err)
			}
			if err := st.InsertUsage(ctx, []UsageRecord{wrong}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Remeter(ctx, c.from, c.to); err != nil {
				t.Fatal(err)
			}
			q := scalar(t, st, fmt.Sprintf("SELECT toString(quantity) FROM %s.usage_records FINAL WHERE resource_id = 'disk' AND window_start = toDateTime64('%s', 3, 'UTC')", st.db, d0.Format(chTime)))
			cost := scalar(t, st, fmt.Sprintf("SELECT toString(cost) FROM %s.showback_records FINAL WHERE resource_id = 'disk' AND window_start = toDateTime64('%s', 3, 'UTC') AND rated = 1", st.db, d0.Format(chTime)))
			if q != "15" || cost != "30" {
				t.Errorf("changed hour after %s: quantity %s (want 15), amount %s (want 30)", c.name, q, cost)
			}
		})
	}
}

// A managed resource cannot take the name of a lifecycle metric: its rows would be added to the composition's hour.
func TestValidate_ManagedResourceCannotUseALifecycleMetric(t *testing.T) {
	for _, m := range []string{MetricCompositionAct, MetricCompositionNew} {
		r := managed("disk", "c1", m, 1, "ssd", d0, d0, nil)
		if err := r.Validate(); err == nil {
			t.Errorf("metric %s was accepted for a managed resource", m)
		}
	}
	ok := managed("disk", "c1", "storage.gib", 1, "ssd", d0, d0, nil)
	if err := ok.Validate(); err != nil {
		t.Errorf("an ordinary metric is refused: %v", err)
	}
	c := ResourceRevision{Tenant: "acme", ResourceID: "c1", Type: TypeComposition, Blueprint: "web-app", StartedAt: d0, RevisionStart: d0}
	if err := c.Validate(); err != nil {
		t.Errorf("a composition is refused: %v", err)
	}
}

// A price of a past period is corrected, then a remeter starts INSIDE the changed hour: the hour at the start edge must get the new price.
// Remeter rates the whole hours it re-derived, so the 10:00 hour is rated although the range starts at 10:30.
func TestRemeter_PriceCorrectionReachesTheStartEdgeHour(t *testing.T) {
	st := deriveStore(t, "edgeprice")
	ctx := context.Background()
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	price := func(p float64, from time.Time) {
		if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "web-app", Metric: "storage.gib", Class: "ssd", Unit: "gib-hour", UnitPrice: p, Currency: "USD", ValidFrom: from}}); err != nil {
			t.Fatal(err)
		}
	}
	price(2, first)
	insertRev(t, st,
		managed("disk", "c1", "storage.gib", 10, "ssd", d0, d0, nil),
		managed("disk", "c1", "storage.gib", 20, "ssd", d0, d0.Add(30*time.Minute), nil),
	)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	if _, err := st.Derive(ctx, hp); err != nil {
		t.Fatal(err)
	}
	cost := func() string {
		return scalar(t, st, fmt.Sprintf("SELECT toString(cost) FROM %s.showback_records FINAL WHERE resource_id = 'disk' AND window_start = toDateTime64('%s', 3, 'UTC') AND rated = 1", st.db, d0.Format(chTime)))
	}
	if got := cost(); got != "30" {
		t.Fatalf("setup: 15 gib-hours at 2: %s", got)
	}
	price(3, first.AddDate(0, 11, 0)) // the corrected price covers 1 December, the day of the usage
	if _, err := st.Remeter(ctx, d0.Add(30*time.Minute), d0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := cost(); got != "45" {
		t.Errorf("the 10:00 hour after the price correction and a remeter from 10:30: %s (want 45 = 15 x 3)", got)
	}
}
