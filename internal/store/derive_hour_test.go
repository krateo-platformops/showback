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
