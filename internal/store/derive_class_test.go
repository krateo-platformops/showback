package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// The class is part of a usage row's record_id. When the ledger holds one revision under another class than the one already derived
// (a revision sent again after its class was corrected, or a feed that rewrote it), the rows of the earlier class must not stay beside the
// new one's. These cases matter only for such a re-send; a real class change starts a new revision with its own start.

var cp = DeriveParams{From: d0, To: d0.Add(3 * time.Hour), Grace: time.Minute}

func classStore(t *testing.T, name string) *Store {
	t.Helper()
	st := deriveStore(t, name)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	return st
}

func sumsOf(t *testing.T, st *Store, res string) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(groupArray(concat(formatDateTime(h, '%%H'), '=', toString(round(q, 4)))), ' ') FROM
		(SELECT window_start AS h, sum(quantity) AS q FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = '%s' GROUP BY h ORDER BY h)`, st.db, res))
}

// (a) The same revision sent again with another class: 1 per hour, not 2.
func TestDerive_RevisionResentWithAnotherClass(t *testing.T) {
	st := classStore(t, "resent")
	ctx := context.Background()
	insertRev(t, st, managed("mr", "c1", "storage.gib", 1, "ssd", d0, d0, nil))
	if _, err := st.Derive(ctx, cp); err != nil {
		t.Fatal(err)
	}
	insertRev(t, st, managed("mr", "c1", "storage.gib", 1, "hdd", d0, d0, nil))
	if _, err := st.Derive(ctx, cp); err != nil {
		t.Fatal(err)
	}
	if got := sumsOf(t, st, "mr"); got != "10=1 11=1 12=1" {
		t.Errorf("after the re-send with another class: %s", got)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records FINAL WHERE resource_id = 'mr' AND class = 'hdd' AND quantity > 0", st.db)); got != "3" {
		t.Errorf("rows of the new class: %s", got)
	}
	// (e) a second pass writes nothing
	before := ledgerCount(t, st)
	if _, err := st.Derive(ctx, cp); err != nil {
		t.Fatal(err)
	}
	if after := ledgerCount(t, st); after != before {
		t.Errorf("a pass with no news wrote rows: %s -> %s", before, after)
	}
}

// (b) A real class change at 10:30 (a new revision): two ids for the 10:00 hour, both stay, and the sum is right.
func TestDerive_RealClassChangeKeepsBothIDs(t *testing.T) {
	st := classStore(t, "realchange")
	ctx := context.Background()
	insertRev(t, st,
		managed("mr", "c1", "storage.gib", 1, "ssd", d0, d0, nil),
		managed("mr", "c1", "storage.gib", 1, "hdd", d0, d0.Add(30*time.Minute), nil),
	)
	for i := 0; i < 2; i++ {
		if _, err := st.Derive(ctx, cp); err != nil {
			t.Fatal(err)
		}
	}
	if got := derived(t, st, "mr"); got != "storage.gib@10:00=0.5[hdd] storage.gib@10:00=0.5[ssd] storage.gib@11:00=1[hdd] storage.gib@12:00=1[hdd]" {
		t.Errorf("a class change at 10:30: %s", got)
	}
}

// (c) The price period of a lifecycle metric ended: the lifecycle rows of the earlier hours stay (they have no candidate any more).
func TestDerive_LifecycleRowsOfAnEndedPriceStay(t *testing.T) {
	st := classStore(t, "lifeended")
	ctx := context.Background()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "pl", Blueprint: "web-app", Metric: MetricCompositionAct, Unit: "composition-hour", UnitPrice: 2, Currency: "USD", ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	comp := ResourceRevision{Tenant: "acme", ResourceID: "c1", Type: TypeComposition, Blueprint: "web-app", BlueprintVersion: "0.1.0", Attributes: map[string]string{"name": "shop"}, StartedAt: d0, RevisionStart: d0}
	insertRev(t, st, comp)
	if _, err := st.Derive(ctx, cp); err != nil {
		t.Fatal(err)
	}
	want := sumsOf(t, st, "c1")
	if want != "10=1 11=1 12=1" {
		t.Fatalf("setup: %s", want)
	}
	// The price period is closed at 10:30 (no new one): no hour of the range has a candidate any more; the rows already stored stay.
	end := d0.Add(30 * time.Minute)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "pl", Blueprint: "web-app", Metric: MetricCompositionAct, Unit: "composition-hour", UnitPrice: 2, Currency: "USD", ValidFrom: from, ValidTo: &end}}); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.price_periods WHERE metric = '%s' AND valid_to_incl >= toDateTime('%s', 'UTC')", st.db, MetricCompositionAct, d0.Add(time.Hour).Format(chTime))); got != "0" {
		t.Fatalf("setup: the price still covers the later hours (%s period rows)", got)
	}
	if _, err := st.Derive(ctx, cp); err != nil {
		t.Fatal(err)
	}
	if got := sumsOf(t, st, "c1"); got != want {
		t.Errorf("lifecycle rows after a price change: %s, want %s", got, want)
	}
}

// (d) A tenant whose feed has not reached the hours: nothing is set to zero.
func TestDerive_StalledTenantKeepsItsRows(t *testing.T) {
	st := deriveStore(t, "stalledclass")
	ctx := context.Background()
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(6*time.Hour))
	insertRev(t, st, managed("mr", "c1", "storage.gib", 1, "ssd", d0, d0, nil))
	if _, err := st.Derive(ctx, cp); err != nil {
		t.Fatal(err)
	}
	// The feed's watermark goes back before the hours (a newer heartbeat row), and the revision comes again with another class.
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(30*time.Minute))
	insertRev(t, st, managed("mr", "c1", "storage.gib", 1, "hdd", d0, d0, nil))
	if _, err := st.Derive(ctx, cp); err != nil {
		t.Fatal(err)
	}
	if got := sumsOf(t, st, "mr"); got != "10=1 11=1 12=1" {
		t.Errorf("a stalled tenant's rows: %s (nothing is set to zero when no hour has a candidate)", got)
	}
}
