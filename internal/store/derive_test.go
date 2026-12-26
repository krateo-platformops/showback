package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

var d0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func deriveStore(t *testing.T, name string) *Store {
	t.Helper()
	st := testStore(t, name)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

func okHeartbeat(t *testing.T, st *Store, feed, tenant string, at time.Time) {
	t.Helper()
	if err := st.RecordHeartbeat(context.Background(), Heartbeat{Feed: feed, Tenant: tenant, ObservedAt: at, Status: HeartbeatOK}); err != nil {
		t.Fatal(err)
	}
}

// derived lists the derived rows as "metric@hour=quantity[class]" sorted, for a resource.
func derived(t *testing.T, st *Store, resource string) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(metric, '@', formatDateTime(window_start, '%%H:%%i'), '=', toString(round(quantity, 4)), if(class != '', concat('[', class, ']'), '')))), ' ')
		FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = '%s'`, st.db, resource))
}

func managed(res, comp, metric string, q float64, class string, start, rev time.Time, end *time.Time) ResourceRevision {
	return ResourceRevision{Tenant: "acme", CompositionID: comp, ResourceID: res, Type: TypeManagedResource, Blueprint: "web-app", BlueprintVersion: "0.1.0", Metric: metric,
		Attributes: map[string]string{"class": class}, Quantity: q, Unit: "gib", StartedAt: start, RevisionStart: rev, EndedAt: end}
}

// A resource created at 10:20 and deleted at 10:50 yields 0.5 in the 10:00 window; one created at 10:20 and still alive yields 0.667 in
// 10:00 and 1.0 after; a class change at 10:30 yields two rows for the hour at their own classes; and the id is the one Go computes.
func TestDerive_TimeWeightedLevels(t *testing.T) {
	st := deriveStore(t, "derive")
	ctx := context.Background()
	end := d0.Add(50 * time.Minute)
	insertRev(t, st,
		managed("gone", "c1", "storage.gib", 1, "ssd", d0.Add(20*time.Minute), d0.Add(20*time.Minute), &end),
		managed("alive", "c1", "storage.gib", 1, "ssd", d0.Add(20*time.Minute), d0.Add(20*time.Minute), nil),
		managed("resized", "c1", "storage.gib", 1, "ssd", d0, d0, nil),
		managed("resized", "c1", "storage.gib", 1, "hdd", d0, d0.Add(30*time.Minute), nil),
		managed("big", "c1", "storage.gib", 10, "ssd", d0, d0, nil),
	)
	// The watermark reaches 13:10: windows ending by 13:05 (grace 5m) are derivable, the 13:00 window (ends 14:00) is not.
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(3*time.Hour+10*time.Minute))
	res, err := st.Derive(ctx, DeriveParams{From: d0, To: d0.Add(5 * time.Hour), Grace: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "gone"); got != "storage.gib@10:00=0.5[ssd]" {
		t.Errorf("created 10:20, deleted 10:50: %s", got)
	}
	if got := derived(t, st, "alive"); got != "storage.gib@10:00=0.6667[ssd] storage.gib@11:00=1[ssd] storage.gib@12:00=1[ssd]" {
		t.Errorf("alive: %s (the 13:00 window ends after the watermark)", got)
	}
	if got := derived(t, st, "resized"); got != "storage.gib@10:00=0.5[hdd] storage.gib@10:00=0.5[ssd] storage.gib@11:00=1[hdd] storage.gib@12:00=1[hdd]" {
		t.Errorf("a class change at 10:30: %s", got)
	}
	if got := derived(t, st, "big"); got != "storage.gib@10:00=10[ssd] storage.gib@11:00=10[ssd] storage.gib@12:00=10[ssd]" {
		t.Errorf("quantity is the level: %s", got)
	}
	if res.Written == 0 {
		t.Error("the pass reported no rows written")
	}
	// The row is what the Go side would compute, id included, and stamped with the composition tags.
	r := UsageRecord{Source: "ledger", Org: DefaultOrg, Tenant: "acme", Blueprint: "web-app", ResourceID: "alive", Metric: "storage.gib", CompositionID: "c1", Class: "ssd",
		WindowStart: d0.Add(time.Hour), WindowEnd: d0.Add(2 * time.Hour)}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records FINAL WHERE record_id = '%s' AND tags['composition_id'] = 'c1' AND tags['class'] = 'ssd' AND tags['blueprint_version'] = '0.1.0' AND blueprint = 'web-app'", st.db, r.RecordID)); got != "1" {
		t.Errorf("the derived row does not carry the id/tags the Go side computes (%s): %s", r.RecordID, got)
	}
	// A second pass writes nothing; a heartbeat that moves the watermark derives the next window and only that one.
	before := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records", st.db))
	if _, err := st.Derive(ctx, DeriveParams{From: d0, To: d0.Add(5 * time.Hour), Grace: 5 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if after := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records", st.db)); after != before {
		t.Errorf("an unchanged pass wrote rows: %s -> %s", before, after)
	}
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(4*time.Hour+10*time.Minute))
	if _, err := st.Derive(ctx, DeriveParams{From: d0, To: d0.Add(5 * time.Hour), Grace: 5 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "alive"); got != "storage.gib@10:00=0.6667[ssd] storage.gib@11:00=1[ssd] storage.gib@12:00=1[ssd] storage.gib@13:00=1[ssd]" {
		t.Errorf("after the watermark moved: %s", got)
	}
}

// A stalled feed is never read as zero: with no heartbeat, or one that is not ok, nothing is derived for the tenant, and the windows are
// back-filled when it resumes.
func TestDerive_StalledFeedDerivesNothing(t *testing.T) {
	st := deriveStore(t, "stalled")
	ctx := context.Background()
	insertRev(t, st, managed("r", "c1", "storage.gib", 1, "ssd", d0, d0, nil))
	p := DeriveParams{From: d0, To: d0.Add(4 * time.Hour), Grace: time.Minute}
	count := func() string {
		return scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records WHERE source = 'ledger'", st.db))
	}
	if _, err := st.Derive(ctx, p); err != nil || count() != "0" {
		t.Fatalf("no heartbeat at all: %v %s", err, count())
	}
	// never_observed and an unauthorized reader do not advance it.
	for _, status := range []string{"never_observed", "unauthorized", "unreachable"} {
		if err := st.RecordHeartbeat(ctx, Heartbeat{Feed: FeedExternal, Tenant: "acme", ObservedAt: d0.Add(10 * time.Hour), Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Derive(ctx, p); err != nil || count() != "0" {
		t.Fatalf("heartbeats that are not ok: %v %s", err, count())
	}
	// The compute feed's watermark does not stand for the external one.
	okHeartbeat(t, st, FeedCompute, "acme", d0.Add(10*time.Hour))
	if _, err := st.Derive(ctx, p); err != nil || count() != "0" {
		t.Fatalf("another feed's heartbeat: %v %s", err, count())
	}
	// Another tenant's watermark neither.
	okHeartbeat(t, st, FeedExternal, "globex", d0.Add(10*time.Hour))
	if _, err := st.Derive(ctx, p); err != nil || count() != "0" {
		t.Fatalf("another tenant's heartbeat: %v %s", err, count())
	}
	// It resumes: every window up to the watermark is back-filled.
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(2*time.Hour+30*time.Minute))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "r"); got != "storage.gib@10:00=1[ssd] storage.gib@11:00=1[ssd]" {
		t.Errorf("back-filled: %s", got)
	}
}

// No price row = no fee: the lifecycle metrics are derived only where a price covers them, for the blueprint or for any.
func TestDerive_LifecycleFeesNeedAPrice(t *testing.T) {
	st := deriveStore(t, "lifecycle")
	ctx := context.Background()
	start := d0.Add(20 * time.Minute)
	comp := ResourceRevision{Tenant: "acme", CompositionID: "", ResourceID: "c1", Type: TypeComposition, Blueprint: "web-app", BlueprintVersion: "0.1.0", Attributes: map[string]string{"name": "shop"}, StartedAt: start, RevisionStart: start}
	other := comp
	other.ResourceID, other.Blueprint = "c2", "db"
	insertRev(t, st, comp, other)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	p := DeriveParams{From: d0, To: d0.Add(3 * time.Hour), Grace: time.Minute}
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records WHERE source = 'ledger'", st.db)); n != "0" {
		t.Fatalf("no price, no fee: %s rows", n)
	}
	if n := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.showback_unrated", st.db)); n != "0" {
		t.Errorf("and no tariff gap: %s", n)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{
		{PriceListID: "pl", Blueprint: "web-app", Metric: MetricCompositionAct, Unit: "composition-hour", UnitPrice: 2, Currency: "USD", ValidFrom: from},
		{PriceListID: "pl", Blueprint: "*", Metric: MetricCompositionNew, Unit: "composition", UnitPrice: 5, Currency: "USD", ValidFrom: from},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "c1"); got != "composition.active@10:00=0.6667 composition.active@11:00=1 composition.active@12:00=1 composition.created@10:00=1" {
		t.Errorf("web-app (active priced for it, created priced for any): %s", got)
	}
	if got := derived(t, st, "c2"); got != "composition.created@10:00=1" {
		t.Errorf("db (only the any-blueprint created price): %s", got)
	}
	// Rated at the list: web-app's two priced metrics cost 2 per active hour and 5 once.
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(round(sumIf(cost, resource_id = 'c1'), 4)) FROM %s.showback_records FINAL WHERE rated = 1", st.db)); got != "10.3333" {
		t.Errorf("rated cost of c1: %s (0.6667 x 2 + 1 x 2 + 1 x 2 + 5 = 10.3333)", got)
	}
}

// A change of the ledger is picked up (a changed quantity replaces the row), and a remeter sets the stale windows of a resource whose
// end was corrected to an earlier time to zero, rates the range, and leaves other tenants and the lifecycle metrics alone.
func TestRemeter_CorrectionsAndStaleWindows(t *testing.T) {
	st := deriveStore(t, "remeter")
	st.zeroTenants = nil
	ctx := context.Background()
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "web-app", Metric: "storage.gib", Class: "ssd", Unit: "gib-hour", UnitPrice: 1, Currency: "USD", ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	insertRev(t, st, managed("r", "c1", "storage.gib", 4, "ssd", d0, d0, nil))
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	grace := time.Minute
	st.deriveGrace = grace
	from, to := d0, d0.Add(4*time.Hour)
	if _, err := st.Derive(ctx, DeriveParams{From: from, To: to, Grace: grace}); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "r"); got != "storage.gib@10:00=4[ssd] storage.gib@11:00=4[ssd] storage.gib@12:00=4[ssd] storage.gib@13:00=4[ssd]" {
		t.Fatalf("first derivation: %s", got)
	}
	// The resource turns out to have ended at 11:30, and its size was 6, not 4: re-post the corrected revision (same key) and remeter.
	end := d0.Add(90 * time.Minute)
	fixed := managed("r", "c1", "storage.gib", 6, "ssd", d0, d0, &end)
	time.Sleep(10 * time.Millisecond)
	insertRev(t, st, fixed)
	if _, err := st.Remeter(ctx, from, to); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "r"); got != "storage.gib@10:00=6[ssd] storage.gib@11:00=3[ssd] storage.gib@12:00=0[ssd] storage.gib@13:00=0[ssd]" {
		t.Errorf("after the correction: %s", got)
	}
	// Rated at the price, the stale windows cost nothing.
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(sum(cost)) FROM %s.showback_records FINAL WHERE resource_id = 'r' AND rated = 1", st.db)); got != "9" {
		t.Errorf("rated cost %s, want 9 (6 + 3)", got)
	}
	// A remeter reaches only tenants whose feed has: another tenant's rows are untouched, and one that never reported has nothing derived.
	insertRev(t, st, ResourceRevision{Tenant: "lag", ResourceID: "x", Type: TypeManagedResource, Blueprint: "web-app", Metric: "storage.gib", Attributes: map[string]string{"class": "ssd"}, Quantity: 1, Unit: "gib", StartedAt: d0, RevisionStart: d0})
	okHeartbeat(t, st, FeedExternal, "lag", d0.Add(6*time.Hour))
	if _, err := st.Derive(ctx, DeriveParams{From: from, To: to, Grace: grace}); err != nil {
		t.Fatal(err)
	}
	insertRev(t, st, ResourceRevision{Tenant: "silent", ResourceID: "y", Type: TypeManagedResource, Blueprint: "web-app", Metric: "storage.gib", Attributes: map[string]string{"class": "ssd"}, Quantity: 1, Unit: "gib", StartedAt: d0, RevisionStart: d0})
	if _, err := st.Remeter(ctx, from, to); err != nil {
		t.Fatal(err)
	}
	if got := derived(t, st, "x"); got != "storage.gib@10:00=1[ssd] storage.gib@11:00=1[ssd] storage.gib@12:00=1[ssd] storage.gib@13:00=1[ssd]" {
		t.Errorf("another tenant: %s", got)
	}
	if got := derived(t, st, "y"); got != "" {
		t.Errorf("a tenant with no heartbeat has nothing derived: %q", got)
	}
}

// A derived window whose rating is missing is derived again (the comparison is with the rated rows), and only that one.
func TestDerive_ComparesWithTheRatedRows(t *testing.T) {
	st := deriveStore(t, "rederive")
	ctx := context.Background()
	insertRev(t, st, managed("alive", "c1", "storage.gib", 1, "ssd", d0, d0, nil))
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(2*time.Hour+10*time.Minute))
	p := DeriveParams{From: d0, To: d0.Add(2 * time.Hour), Grace: 5 * time.Minute}
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	rated := fmt.Sprintf("SELECT count() FROM %s.showback_records FINAL", st.db)
	want := scalar(t, st, rated)
	if err := st.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.showback_records DELETE WHERE window_start = toDateTime64(%d, 3, 'UTC') SETTINGS mutations_sync = 2", st.db, d0.Unix())); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, rated); got == want {
		t.Fatalf("planted control: the rated row is still there (%s)", got)
	}
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, rated); got != want {
		t.Errorf("rated rows after the next pass: %s, want %s", got, want)
	}
}
