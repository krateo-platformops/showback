package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

// The page reads over a real ClickHouse: a composition's resources (current and ended) never mix with another tenant's or another
// composition's, the items come from the deduplicated rated records with a unit price, a tariff gap is a null cost, and the feed and
// unattributed reads filter by tenant.
func TestPageReads_ResourcesItemsFeedsUnattributed(t *testing.T) {
	st := deriveStore(t, "pagereads")
	st.zeroTenants = nil
	ctx := context.Background()

	// Ledger: composition c1 (web-app, "shop") of acme with a live volume and a deleted bucket; composition c2 of acme; one of globex.
	end := d0.Add(2 * time.Hour)
	comp := func(tenant, id, name string) ResourceRevision {
		return ResourceRevision{Tenant: tenant, ResourceID: id, Type: TypeComposition, Blueprint: "web-app", BlueprintVersion: "0.1.0", Attributes: map[string]string{"name": name}, Quantity: 1, Unit: "composition", StartedAt: d0, RevisionStart: d0}
	}
	vol := managed("vol-1", "c1", "storage.gib", 20, "ssd", d0, d0, nil)
	bucket := managed("bkt-1", "c1", "bucket.count", 1, "std", d0, d0, &end)
	other := managed("vol-2", "c2", "storage.gib", 5, "ssd", d0, d0, nil)
	foreign := managed("vol-9", "c1", "storage.gib", 99, "ssd", d0, d0, nil)
	foreign.Tenant = "globex"
	insertRev(t, st, comp("acme", "c1", "shop"), comp("acme", "c2", "blog"), comp("globex", "c1", "theirs"), vol, bucket, other, foreign)
	// A resize of vol-1 is a new revision: only the newest is shown.
	resized := managed("vol-1", "c1", "storage.gib", 40, "ssd", d0, d0.Add(time.Hour), nil)
	insertRev(t, st, resized)

	got, err := st.CompositionResources(ctx, "acme", "c1")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, r := range got {
		lines = append(lines, fmt.Sprintf("%s/%s/%s q=%g ended=%t", r.Tenant, r.Type, r.ResourceID, r.Quantity, r.EndedAt != nil))
	}
	sort.Strings(lines)
	if want := "acme/composition/c1 q=1 ended=false acme/managed-resource/bkt-1 q=1 ended=true acme/managed-resource/vol-1 q=40 ended=false"; strings.Join(lines, " ") != want {
		t.Errorf("composition resources:\n got %s\nwant %s", strings.Join(lines, " "), want)
	}
	if rows, err := st.CompositionResources(ctx, "acme", "no-such"); err != nil || len(rows) != 0 {
		t.Errorf("an unknown composition has no rows: %v %v", rows, err)
	}
	if rows, err := st.CompositionResources(ctx, "nobody", "c1"); err != nil || len(rows) != 0 {
		t.Errorf("another tenant's name has no rows: %v %v", rows, err)
	}
	comps, err := st.Compositions(ctx, "acme")
	if err != nil || len(comps) != 2 || comps[0].Attributes["name"] != "shop" || comps[1].Attributes["name"] != "blog" {
		t.Errorf("compositions of acme: %+v %v", comps, err)
	}
	for _, c := range comps {
		if c.Tenant != "acme" {
			t.Errorf("a foreign composition: %+v", c)
		}
	}

	// Items: priced storage per class, a priced and an unpriced metric, and a re-delivered record that counts once.
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "pl", Blueprint: "web-app", Metric: "storage.gib", Class: "ssd", Unit: "gib-hour", UnitPrice: 0.5, Currency: "USD", ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	ws := d0
	mk := func(id, tenant, comp, metric, class string, q float64, hour int) UsageRecord {
		s := ws.Add(time.Duration(hour) * time.Hour)
		return UsageRecord{RecordID: id, Org: "default", Tenant: tenant, Blueprint: "web-app", ResourceID: "r", Metric: metric, Quantity: q, Unit: "gib", CompositionID: comp, Class: class, WindowStart: s, WindowEnd: s.Add(time.Hour), Source: "ledger"}
	}
	recs := []UsageRecord{
		mk("a", "acme", "c1", "storage.gib", "ssd", 20, 0),
		mk("b", "acme", "c1", "storage.gib", "ssd", 20, 1),
		mk("c", "acme", "c1", "bucket.count", "std", 1, 0), // no price: a tariff gap
		mk("d", "acme", "c2", "storage.gib", "ssd", 5, 0),  // another composition
		mk("e", "globex", "c1", "storage.gib", "ssd", 7, 0),
		mk("a", "acme", "c1", "storage.gib", "ssd", 20, 0), // the same record delivered twice
	}
	for i := range recs {
		if err := recs[i].Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	items, err := st.CompositionItems(ctx, "acme", "c1", from, from.AddDate(0, 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("items: %+v", items)
	}
	b, s := items[0], items[1] // ordered by metric: bucket.count, storage.gib
	if b.Metric != "bucket.count" || b.Status != ItemUnpriced || b.Cost != nil || b.UnitPrice != nil || b.Quantity != 1 {
		t.Errorf("the unpriced item must be a tariff gap with a null cost, never a zero: %+v", b)
	}
	if s.Metric != "storage.gib" || s.Class != "ssd" || s.Status != ItemPriced || s.Quantity != 40 || s.Cost == nil || *s.Cost != 20 || s.UnitPrice == nil || *s.UnitPrice != 0.5 || s.Currency != "USD" {
		t.Errorf("priced item (two hours of 20 gib, the duplicate counted once): %+v", s)
	}
	if none, err := st.CompositionItems(ctx, "acme", "c1", from.AddDate(0, 2, 0), from.AddDate(0, 3, 0)); err != nil || len(none) != 0 {
		t.Errorf("another month: %v %v", none, err)
	}
	if glob, err := st.CompositionItems(ctx, "globex", "c1", from, from.AddDate(0, 1, 0)); err != nil || len(glob) != 1 || glob[0].Quantity != 7 {
		t.Errorf("globex sees its own c1 only: %+v %v", glob, err)
	}

	// Feeds: filtered by tenant, "" is every tenant.
	okHeartbeat(t, st, FeedExternal, "acme", d0)
	okHeartbeat(t, st, FeedExternal, "globex", d0)
	if err := st.RecordHeartbeat(ctx, Heartbeat{Feed: FeedCompute, Tenant: "acme", ObservedAt: d0, Status: "unreachable", Detail: "dial tcp"}); err != nil {
		t.Fatal(err)
	}
	if fs, err := st.FeedStatesOf(ctx, "acme"); err != nil || len(fs) != 2 || fs[0].Tenant != "acme" || fs[1].Tenant != "acme" {
		t.Errorf("acme feeds: %+v %v", fs, err)
	}
	if fs, err := st.FeedStatesOf(ctx, ""); err != nil || len(fs) != 3 {
		t.Errorf("all feeds: %+v %v", fs, err)
	}

	// Unattributed: acme observed 5 cores, only 2 attributed.
	s0 := w0
	e0 := s0.Add(5 * time.Minute)
	for _, o := range []Observed{
		{Feed: FeedCompute, Tenant: "acme", Metric: "compute.cpu", WindowStart: s0, WindowEnd: e0, Quantity: 5, Unit: "core"},
		{Feed: FeedCompute, Tenant: "globex", Metric: "compute.cpu", WindowStart: s0, WindowEnd: e0, Quantity: 1, Unit: "core"},
	} {
		if err := st.InsertObserved(ctx, []Observed{o}, SourceLedgerReader); err != nil {
			t.Fatal(err)
		}
	}
	cp := UsageRecord{RecordID: "cp1", Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: "pod/a", Metric: "compute.cpu", Quantity: 2, Unit: "core", CompositionID: "c1", WindowStart: s0, WindowEnd: e0, Source: "host-meter"}
	if err := cp.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertUsage(ctx, []UsageRecord{cp}); err != nil {
		t.Fatal(err)
	}
	u, err := st.UnattributedOf(ctx, "acme", s0, e0)
	if err != nil || len(u) != 1 || u[0].Tenant != "acme" || u[0].Unattributed != 3 {
		t.Errorf("acme unattributed: %+v %v", u, err)
	}
	if all, err := st.UnattributedOf(ctx, "", s0, e0); err != nil || len(all) != 2 {
		t.Errorf("every tenant: %+v %v", all, err)
	}
}
