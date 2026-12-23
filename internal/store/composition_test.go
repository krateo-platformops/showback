package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

var w0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// A record that names neither composition nor class has the id it always had; naming either changes the id (both values are
// appended, in that order), so two compositions never share a window row. Golden vectors for the clients that compute ids themselves.
func TestRecordIDWithComposition(t *testing.T) {
	mk := func(source, resource, metric, comp, class string) string {
		r := UsageRecord{Source: source, Org: "default", Tenant: "acme", Blueprint: "web-app", ResourceID: resource, Metric: metric,
			CompositionID: comp, Class: class, WindowStart: w0, WindowEnd: w0.Add(time.Hour)}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		return r.RecordID
	}
	cases := []struct{ got, want string }{
		{mk("host-meter", "c1", "compute.cpu", "c1", ""), "a656783dd42b7444a393c6d4292dfe70"},
		{mk("host-meter", "c1", "compute.cpu", "", "large"), "b4e857f8a691b3b5188a765c262b643b"},
		{mk("ledger", "r1", "repo.count", "", "large"), "a0517e8c449d4d648bbb5f75d6a2805a"},
	}
	for i, c := range cases {
		if c.got != c.want {
			t.Errorf("case %d: record id %s, want %s", i, c.got, c.want)
		}
	}
	plain := mk("host-meter", "c1", "compute.cpu", "", "")
	if plain == cases[0].got || plain == cases[1].got {
		t.Error("the composition and the class must be part of the id")
	}
}

// The three fields stamp the tags the per-tag rollups serve "cost by composition" from, and never over a tag the writer set.
func TestUsageRecordStampsCompositionTags(t *testing.T) {
	r := UsageRecord{Org: "o", Tenant: "t", Blueprint: "b", Metric: "m", CompositionID: "c1", BlueprintVersion: "0.1.0", Class: "large",
		Tags: map[string]string{"class": "mine"}, WindowStart: w0, WindowEnd: w0.Add(time.Hour)}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if r.Tags["composition_id"] != "c1" || r.Tags["blueprint_version"] != "0.1.0" || r.Tags["class"] != "mine" {
		t.Errorf("tags %v", r.Tags)
	}
	// A record without the fields keeps its tags exactly (nil stays nil).
	plain := UsageRecord{Org: "o", Tenant: "t", Blueprint: "b", Metric: "m", WindowStart: w0, WindowEnd: w0.Add(time.Hour)}
	if err := plain.Validate(); err != nil || plain.Tags != nil {
		t.Errorf("plain record changed: %v %v", err, plain.Tags)
	}
}

// The usage record keeps its JSON shape: the new fields are omitted when empty, so the gateway's rows marshal exactly as before.
func TestLLMRowShapeAndIDAreUnchanged(t *testing.T) {
	r := UsageRecord{Source: "gateway", Org: "default", Tenant: "acme", Blueprint: "_gateway", ResourceID: "key-1", Metric: "llm_cost_usd", Quantity: 0.25, Unit: "usd",
		WindowStart: w0, WindowEnd: w0.Add(time.Hour)}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if r.RecordID != "c71070a7120dfd4aab12cd404ed5dce2" {
		t.Errorf("llm_cost_usd record id changed: %s", r.RecordID)
	}
	b, _ := json.Marshal(r)
	var keys map[string]any
	_ = json.Unmarshal(b, &keys)
	for _, k := range []string{"composition_id", "blueprint_version", "class", "tags"} {
		if _, ok := keys[k]; ok {
			t.Errorf("an llm row now carries %q: %s", k, b)
		}
	}
	if len(keys) != 11 {
		t.Errorf("llm row shape: %s", b)
	}
	var back UsageRecord
	if err := json.Unmarshal(b, &back); err != nil || back.RecordID != r.RecordID || back.Source != "gateway" {
		t.Errorf("round trip: %v %+v", err, back)
	}
}

func TestResourceRevisionAndHeartbeatValidation(t *testing.T) {
	rev := ResourceRevision{Tenant: "t", ResourceID: "r", Type: TypeManagedResource, Blueprint: "b", Metric: "repo.count", StartedAt: w0, RevisionStart: w0}
	if err := rev.Validate(); err != nil || rev.Org != DefaultOrg {
		t.Fatalf("valid revision: %v %+v", err, rev)
	}
	bad := rev
	bad.Metric = "Repo Count"
	if bad.Validate() == nil {
		t.Error("a metric must be a name")
	}
	comp := rev
	comp.Type, comp.Metric = TypeComposition, ""
	if err := comp.Validate(); err != nil {
		t.Errorf("composition: %v", err)
	}
	hb := Heartbeat{Feed: "external", Tenant: "t", ObservedAt: w0, Status: "ok", Detail: strings.Repeat("x", maxDetail+1)}
	if hb.Validate() == nil {
		t.Error("a long detail is refused")
	}
}

func insertRev(t *testing.T, st *Store, revs ...ResourceRevision) {
	t.Helper()
	for i := range revs {
		if err := revs[i].Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertRevisions(context.Background(), revs, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
}

// The ledger keeps one row per revision, a close is the same key again with ended_at, and the open read returns the newest
// revision of every resource that has not ended.
func TestLedger_RevisionsClosingAndOpenRead(t *testing.T) {
	st := testStore(t, "ledger")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mk := func(res, metric string, q float64, class string, rs time.Time) ResourceRevision {
		return ResourceRevision{Tenant: "acme", CompositionID: "c1", ResourceID: res, Type: TypeManagedResource, Blueprint: "web-app", BlueprintVersion: "0.1.0",
			Metric: metric, Attributes: map[string]string{"class": class}, Quantity: q, Unit: "gib", StartedAt: w0, RevisionStart: rs}
	}
	r1 := mk("r1", "storage.gib", 10, "ssd", w0)
	r1b := mk("r1", "storage.gib", 20, "ssd", w0.Add(30*time.Minute)) // a size change: a new revision
	r2 := mk("r2", "storage.gib", 5, "hdd", w0)
	other := mk("x", "storage.gib", 1, "ssd", w0)
	other.Tenant = "globex"
	insertRev(t, st, r1, r1b, r2, other)
	open, err := st.OpenRevisions(ctx, "acme")
	if err != nil || len(open) != 2 {
		t.Fatalf("open: %v %+v", err, open)
	}
	byRes := map[string]ResourceRevision{}
	for _, o := range open {
		byRes[o.ResourceID] = o
	}
	if byRes["r1"].Quantity != 20 || byRes["r1"].Attributes["class"] != "ssd" || byRes["r2"].Quantity != 5 {
		t.Errorf("open rows %+v", open)
	}
	// Close r2 (the same key with ended_at), estimated.
	end := w0.Add(40 * time.Minute)
	r2.EndedAt, r2.EndedEstimated = &end, true
	time.Sleep(10 * time.Millisecond)
	insertRev(t, st, r2)
	open, _ = st.OpenRevisions(ctx, "acme")
	if len(open) != 1 || open[0].ResourceID != "r1" {
		t.Errorf("after closing r2: %+v", open)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(ended_estimated) FROM %s.resource_revisions FINAL WHERE resource_id = 'r2'", st.db)); got != "1" {
		t.Errorf("ended_estimated %s", got)
	}
	// A resource first seen unowned and later on a composition: the newer revision supersedes the older, whatever composition each names.
	un := mk("r3", "storage.gib", 1, "ssd", w0)
	un.CompositionID = ""
	owned := mk("r3", "storage.gib", 1, "ssd", w0.Add(time.Hour))
	insertRev(t, st, un, owned)
	open, _ = st.OpenRevisions(ctx, "acme")
	n3 := 0
	for _, o := range open {
		if o.ResourceID == "r3" {
			n3++
			if o.CompositionID != "c1" {
				t.Errorf("the open row of r3 is the newest revision: %+v", o)
			}
		}
	}
	if n3 != 1 {
		t.Errorf("r3 is open once, got %d", n3)
	}
	// Another tenant's rows are never returned.
	if o, _ := st.OpenRevisions(ctx, "nobody"); len(o) != 0 {
		t.Errorf("nobody: %+v", o)
	}
}

// Only status ok advances the watermark, and never backwards; any other status keeps it and records why.
func TestFeedState_OnlyOKAdvancesTheWatermark(t *testing.T) {
	st := testStore(t, "feed")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	hb := func(status string, at time.Time) {
		t.Helper()
		if err := st.RecordHeartbeat(ctx, Heartbeat{Feed: FeedExternal, Tenant: "acme", ObservedAt: at, Status: status, Detail: status + " detail"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	state := func() FeedState {
		t.Helper()
		f, ok, err := st.feedState(ctx, FeedExternal, "acme")
		if err != nil || !ok {
			t.Fatalf("feed state: %v %v", err, ok)
		}
		return f
	}
	hb("never_observed", w0)
	if f := state(); !f.Never() || f.Status != "never_observed" || f.FirstSeenAt.IsZero() {
		t.Errorf("never observed: %+v", f)
	}
	hb("ok", w0.Add(5*time.Minute))
	if f := state(); !f.LastObservedAt.Equal(w0.Add(5*time.Minute)) || f.Status != "ok" || f.Never() {
		t.Errorf("after ok: %+v", f)
	}
	first := state().FirstSeenAt
	hb("unauthorized", w0.Add(10*time.Minute))
	f := state()
	if !f.LastObservedAt.Equal(w0.Add(5*time.Minute)) || f.Status != "unauthorized" || f.Detail != "unauthorized detail" || !f.FirstSeenAt.Equal(first) {
		t.Errorf("a failure must not advance the watermark: %+v", f)
	}
	hb("ok", w0.Add(2*time.Minute)) // an older ok does not move it back
	if f := state(); !f.LastObservedAt.Equal(w0.Add(5 * time.Minute)) {
		t.Errorf("the watermark went backwards: %+v", f)
	}
	hb("ok", w0.Add(15*time.Minute))
	if f := state(); !f.LastObservedAt.Equal(w0.Add(15 * time.Minute)) {
		t.Errorf("%+v", f)
	}
	if all, err := st.FeedStates(ctx); err != nil || len(all) != 1 {
		t.Errorf("FeedStates: %v %+v", err, all)
	}
}

// The roster retires feeds on read: none before a roster exists, only tenants absent from the latest one after, the newest listing wins
// whatever the order of arrival, and history (the feed rows) is never deleted.
func TestRoster_RetiresFeedsOnRead(t *testing.T) {
	st := testStore(t, "roster")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tn := range []string{"alpha", "beta"} {
		if err := st.RecordHeartbeat(ctx, Heartbeat{Feed: FeedCompute, Tenant: tn, ObservedAt: w0, Status: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	retired := func() map[string]bool {
		t.Helper()
		all, err := st.FeedStates(ctx)
		if err != nil || len(all) != 2 {
			t.Fatalf("FeedStates: %v %+v", err, all)
		}
		out := map[string]bool{}
		for _, f := range all {
			out[f.Tenant] = f.Retired
		}
		return out
	}
	if r := retired(); r["alpha"] || r["beta"] {
		t.Errorf("no roster yet, nothing is retired: %v", r)
	}
	post := func(at time.Time, tenants ...string) {
		t.Helper()
		if err := st.RecordRoster(ctx, Roster{Tenants: tenants, At: at}); err != nil {
			t.Fatal(err)
		}
	}
	post(w0.Add(time.Minute), "alpha")
	if r := retired(); r["alpha"] || !r["beta"] {
		t.Errorf("beta is absent: %v", r)
	}
	post(w0.Add(30*time.Second), "alpha", "beta") // older listing delivered late
	if r := retired(); !r["beta"] {
		t.Errorf("an older roster replaced a newer one: %v", r)
	}
	post(w0.Add(2*time.Minute), "alpha", "beta")
	if r := retired(); r["alpha"] || r["beta"] {
		t.Errorf("beta reappeared: %v", r)
	}
	post(w0.Add(3 * time.Minute))
	if r := retired(); !r["alpha"] || !r["beta"] {
		t.Errorf("an empty roster retires everyone: %v", r)
	}
	if fs, err := st.FeedStatesOf(ctx, "beta"); err != nil || len(fs) != 1 || !fs[0].Retired {
		t.Errorf("FeedStatesOf: %v %+v", err, fs)
	}
}

func rated(t *testing.T, st *Store, id string) string {
	t.Helper()
	return scalar(t, st, fmt.Sprintf(`SELECT concat(rating_status, '|', price_list_id, '|', toString(unit_price), '|', ifNull(toString(cost), 'NULL'), '|', currency) FROM %s.showback_records FINAL WHERE record_id = '%s'`, st.db, id))
}

// Rating picks the most specific covering price: (blueprint, metric, class), then (blueprint, metric, ”), then ('*', metric, class),
// then ('*', metric, ”); nothing covering is unpriced; a validity closes at the next list's start; and a row without a class
// rates exactly as before.
func TestRating_ClassAwareMostSpecificWins(t *testing.T) {
	st := testStore(t, "classes")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := func(id, bp, class string, price float64) PriceEntry {
		return PriceEntry{PriceListID: id, Blueprint: bp, Metric: "db.instance", Class: class, Unit: "instance-hour", UnitPrice: price, Currency: "USD", ValidFrom: from}
	}
	if err := st.UpsertPrices(ctx, []PriceEntry{
		p("bp-large", "db", "large", 4), p("bp-any", "db", "", 2), p("star-small", "*", "small", 1), p("star-any", "*", "", 0.5),
	}); err != nil {
		t.Fatal(err)
	}
	use := func(id, bp, class string) {
		t.Helper()
		r := UsageRecord{RecordID: id, Org: "o", Tenant: "acme", Blueprint: bp, ResourceID: id, Metric: "db.instance", Quantity: 3, Unit: "instance-hour",
			Class: class, CompositionID: "c1", BlueprintVersion: "0.2.0", WindowStart: from.AddDate(0, 1, 0), WindowEnd: from.AddDate(0, 1, 0).Add(time.Hour), Source: "ledger"}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	use("u1", "db", "large")    // blueprint + class
	use("u2", "db", "medium")   // blueprint, class unpriced: the blueprint default
	use("u3", "other", "small") // any blueprint + class
	use("u4", "other", "huge")  // any blueprint, class unpriced: the any-blueprint default
	use("u5", "db", "")         // no class: the blueprint default
	want := map[string]string{
		"u1": "rated|bp-large|4|12|USD", "u2": "rated|bp-any|2|6|USD", "u3": "rated|star-small|1|3|USD", "u4": "rated|star-any|0.5|1.5|USD", "u5": "rated|bp-any|2|6|USD",
	}
	for id, w := range want {
		if got := rated(t, st, id); got != w {
			t.Errorf("%s: %s, want %s", id, got, w)
		}
	}
	// The three composition columns are copied to the rated row.
	if got := scalar(t, st, fmt.Sprintf("SELECT concat(composition_id, '|', blueprint_version, '|', class) FROM %s.showback_records FINAL WHERE record_id = 'u1'", st.db)); got != "c1|0.2.0|large" {
		t.Errorf("rated row columns: %s", got)
	}
	// The per-tag rollup serves cost by composition.
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(round(sum(cost), 3)) FROM %s.showback_daily_by_tag WHERE tag_key = 'composition_id' AND tag_value = 'c1'", st.db)); got != "28.5" {
		t.Errorf("cost by composition %s", got)
	}

	// A newer list closes the earlier one per (blueprint, metric, class): the large class changes, the others do not.
	later := from.AddDate(0, 2, 0)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "bp-large-2", Blueprint: "db", Metric: "db.instance", Class: "large", Unit: "instance-hour", UnitPrice: 9, Currency: "USD", ValidFrom: later}}); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListPrices(ctx)
	if err != nil || len(list) != 5 {
		t.Fatalf("prices %v %+v", err, list)
	}
	for _, e := range list {
		closed := e.ValidTo != nil
		if (e.PriceListID == "bp-large") != closed || (closed && !e.ValidTo.Equal(later)) {
			t.Errorf("%s: closed=%v validTo=%v", e.PriceListID, closed, e.ValidTo)
		}
		if e.PriceListID == "bp-any" && e.Class != "" || e.PriceListID == "bp-large-2" && e.Class != "large" {
			t.Errorf("class not listed: %+v", e)
		}
	}
	r := UsageRecord{RecordID: "u6", Org: "o", Tenant: "acme", Blueprint: "db", ResourceID: "u6", Metric: "db.instance", Quantity: 1, Unit: "instance-hour", Class: "large",
		WindowStart: later, WindowEnd: later.Add(time.Hour), Source: "ledger"}
	_ = r.Validate()
	if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
		t.Fatal(err)
	}
	if got := rated(t, st, "u6"); got != "rated|bp-large-2|9|9|USD" {
		t.Errorf("after the new list: %s", got)
	}
	// Nothing covering: a class nobody priced under a metric nobody priced is a tariff gap.
	r = UsageRecord{RecordID: "u7", Org: "o", Tenant: "acme", Blueprint: "db", ResourceID: "u7", Metric: "db.storage", Quantity: 1, Unit: "gib-hour", Class: "ssd",
		WindowStart: from.AddDate(0, 1, 0), WindowEnd: from.AddDate(0, 1, 0).Add(time.Hour), Source: "ledger"}
	_ = r.Validate()
	if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
		t.Fatal(err)
	}
	if got := rated(t, st, "u7"); got != "unpriced||0|NULL|" {
		t.Errorf("unpriced: %s", got)
	}
}

// A charge is its own price: the quantity is the amount in the currency of the unit, at unit price 1, with no price list row.
// A zero-price tenant is still showback only.
func TestRating_ChargeSourceIsPassThrough(t *testing.T) {
	st := testStore(t, "charge")
	st.zeroTenants = DefaultZeroPriceTenants
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mk := func(id, tenant string) {
		r := UsageRecord{RecordID: id, Org: "o", Tenant: tenant, Blueprint: "_tenant", ResourceID: "ns/fee", Metric: "charge", Quantity: 12.5, Unit: "USD",
			WindowStart: w0, WindowEnd: w0.Add(time.Hour), Source: SourceCharge}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	mk("ch1", "acme")
	mk("ch2", "sandbox-test")
	if got := rated(t, st, "ch1"); got != "rated|charge|1|12.5|USD" {
		t.Errorf("charge: %s", got)
	}
	if got := rated(t, st, "ch2"); got != "showback_only||0|0|" {
		t.Errorf("zero-price tenant: %s", got)
	}
}

// The unattributed view: what a feed observed minus what was attributed, per feed.
func TestUnattributedView(t *testing.T) {
	st := testStore(t, "unattr")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	win := func(i int) (time.Time, time.Time) {
		s := w0.Add(time.Duration(i) * 5 * time.Minute)
		return s, s.Add(5 * time.Minute)
	}
	obs := func(feed, tenant, metric string, i int, q float64) Observed {
		s, e := win(i)
		return Observed{Feed: feed, Tenant: tenant, Metric: metric, WindowStart: s, WindowEnd: e, Quantity: q, Unit: "u"}
	}
	// compute: two pods observed (2 + 3 cores), only the attributed one (2) is on a composition.
	s0, e0 := win(0)
	for _, r := range []UsageRecord{
		{RecordID: "cp1", Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: "pod/a", Metric: "compute.cpu", Quantity: 2, Unit: "core", CompositionID: "c1", WindowStart: s0, WindowEnd: e0, Source: "host-meter"},
		{RecordID: "cp2", Org: "o", Tenant: "acme", Blueprint: "_unattributed", ResourceID: "pod/b", Metric: "compute.cpu", Quantity: 3, Unit: "core", WindowStart: s0, WindowEnd: e0, Source: "host-meter"},
	} {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	// external: three repo objects observed in the window; one is on a known composition, one on a composition that is not a
	// resource, one on none; an object that ended before the window does not count.
	comp := ResourceRevision{Tenant: "acme", CompositionID: "c1", ResourceID: "c1", Type: TypeComposition, Blueprint: "web-app", StartedAt: w0.Add(-time.Hour), RevisionStart: w0.Add(-time.Hour)}
	res := func(id, comp string, start time.Time, end *time.Time) ResourceRevision {
		return ResourceRevision{Tenant: "acme", CompositionID: comp, ResourceID: id, Type: TypeManagedResource, Blueprint: "web-app", Metric: "repo.count", Quantity: 1, Unit: "repo", StartedAt: start, RevisionStart: start, EndedAt: end}
	}
	gone := w0.Add(-10 * time.Minute)
	insertRev(t, st, comp,
		res("o1", "c1", w0.Add(-time.Hour), nil),
		res("o2", "ghost", w0.Add(-time.Hour), nil),
		res("o3", "", w0.Add(-time.Hour), nil),
		res("o4", "c1", w0.Add(-2*time.Hour), &gone))
	// llm: per tenant, and the gateway total.
	for _, r := range []UsageRecord{
		{RecordID: "l1", Org: "o", Tenant: "acme", Blueprint: "_gateway", ResourceID: "k", Metric: "llm_cost_usd", Quantity: 0.5, Unit: "usd", WindowStart: s0, WindowEnd: e0, Source: "gateway"},
		{RecordID: "l2", Org: "o", Tenant: "globex", Blueprint: "_gateway", ResourceID: "k", Metric: "llm_cost_usd", Quantity: 0.25, Unit: "usd", WindowStart: s0, WindowEnd: e0, Source: "gateway"},
	} {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertObserved(ctx, []Observed{
		obs(FeedCompute, "acme", "compute.cpu", 0, 5),
		obs(FeedExternal, "acme", "repo.count", 0, 3),
		obs(FeedLLM, "acme", "llm_cost_usd", 0, 0.5),    // matches
		obs(FeedLLM, "globex", "llm_cost_usd", 0, 0.75), // 0.5 unaccounted
		obs(FeedLLM, "*", "llm_cost_usd", 0, 1.0),       // the total: 0.25 unaccounted across tenants
	}, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	got := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(feed, ':', tenant, ':', toString(round(observed, 3)), ':', toString(round(attributed, 3)), ':', toString(round(unattributed, 3))))), ' ') FROM %s.unattributed`, st.db))
	want := "compute:acme:5:2:3 external:acme:3:1:2 llm:*:1:0.75:0.25 llm:acme:0.5:0.5:0 llm:globex:0.75:0.25:0.5"
	if got != want {
		t.Errorf("unattributed\n got %s\nwant %s", got, want)
	}
	// The checker's read: the closed windows in range with a difference above noise (the matching llm row of acme is not one).
	rows, err := st.Unattributed(ctx, w0.Add(-time.Hour), w0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s:%s:%.2f", r.Feed, r.Tenant, r.Unattributed))
	}
	if got := strings.Join(lines, " "); got != "compute:acme:3.00 external:acme:2.00 llm:*:0.25 llm:globex:0.50" {
		t.Errorf("non-zero lines: %s", got)
	}
	if rows, _ := st.Unattributed(ctx, w0.Add(2*time.Hour), w0.Add(3*time.Hour)); len(rows) != 0 {
		t.Errorf("a range with no window: %+v", rows)
	}
}

// The llm_cost_usd rows of an estate from before composition-level showback keep their record ids, their shape and their sum through
// migration 017, and so does every price: the credits contract (GET /v1/usage/sum) is untouched.
func TestMigrate017_PreCompositionEstate(t *testing.T) {
	st := testStore(t, "pre017")
	ctx := context.Background()
	applySnapshotAs(t, st, "pre-composition", "", "")
	d := st.db
	exec(t, st, fmt.Sprintf(`INSERT INTO %s.price_list (price_list_id, blueprint, metric, unit, unit_price, currency, valid_from, valid_to) VALUES
		('p-old','compute','cpu','core-hour',0.05,'EUR','2026-01-01 00:00:00','2026-02-01 00:00:00'),
		('p-cur','compute','cpu','core-hour',0.06,'EUR','2026-02-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC'))`, d))
	exec(t, st, "SYSTEM RELOAD DICTIONARY "+d+".price_dict")
	exec(t, st, fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES
		('llm-1','default','acme','_gateway','key-1','llm_cost_usd',0.25,'usd','2026-03-01 10:00:00','2026-03-01 11:00:00',{},'gateway'),
		('llm-2','default','acme','_gateway','key-1','llm_cost_usd',0.5,'usd','2026-03-01 11:00:00','2026-03-01 12:00:00',{},'gateway'),
		('cpu-1','default','acme','compute','vm-1','cpu',10,'core-hour','2026-02-10 10:00:00','2026-02-10 11:00:00',{'env':'prod'},'adapter')`, d))
	sum := func() SumResult {
		t.Helper()
		s, err := st.UsageSum(ctx, SumParams{Tenant: "acme", Metric: "llm_cost_usd", Source: "gateway", From: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	idsOf := func(table string) string {
		return scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupArray(record_id)), ',') FROM %s.%s FINAL", d, table))
	}
	beforeSum, beforeIDs, beforeShowback := sum(), idsOf("usage_records"), idsOf("showback_records")
	beforeCost := scalar(t, st, fmt.Sprintf("SELECT toString(cost) FROM %s.showback_records FINAL WHERE record_id = 'cpu-1'", d))

	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if after := sum(); after != beforeSum || after.Quantity != 0.75 || after.Records != 2 || after.Unit != "usd" {
		t.Errorf("usage sum changed: %+v -> %+v", beforeSum, after)
	}
	if got := idsOf("usage_records"); got != beforeIDs {
		t.Errorf("usage record ids changed: %s -> %s", beforeIDs, got)
	}
	if got := idsOf("showback_records"); got != beforeShowback {
		t.Errorf("rated record ids changed: %s -> %s", beforeShowback, got)
	}
	for _, tb := range []string{"usage_records", "showback_records"} {
		for _, c := range []string{"composition_id", "blueprint_version", "class"} {
			if scalar(t, st, fmt.Sprintf("SELECT count() FROM system.columns WHERE database='%s' AND table='%s' AND name='%s'", d, tb, c)) != "1" {
				t.Errorf("%s lacks %s", tb, c)
			}
		}
	}
	if _, _, sk := facts(t, st, "price_list"); sk != "blueprint, metric, class, valid_from" {
		t.Errorf("price_list sorting key %q", sk)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupArray(concat(price_list_id, ':', class, ':', toString(unit_price)))), ',') FROM %s.price_list FINAL", d)); got != "p-cur::0.06,p-old::0.05" {
		t.Errorf("price rows: %s", got)
	}
	if scalar(t, st, fmt.Sprintf("SELECT count() FROM system.tables WHERE database='%s' AND name LIKE '%%__class_mig'", d)) != "0" {
		t.Error("staging table left behind")
	}
	// Rows from before read '' in the new columns and the old rating is kept.
	if got := scalar(t, st, fmt.Sprintf("SELECT concat(composition_id, '|', blueprint_version, '|', class) FROM %s.usage_records FINAL WHERE record_id = 'cpu-1'", d)); got != "||" {
		t.Errorf("old row columns: %q", got)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(cost) FROM %s.showback_records FINAL WHERE record_id = 'cpu-1'", d)); got != beforeCost {
		t.Errorf("old rating changed: %s -> %s", beforeCost, got)
	}
	// New usage rates through the recreated view, with the old price (class '') and a new class price.
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p-big", Blueprint: "compute", Metric: "cpu", Class: "big", Unit: "core-hour", UnitPrice: 1, Currency: "EUR", ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	ws := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	for id, class := range map[string]string{"n1": "", "n2": "big"} {
		r := UsageRecord{RecordID: id, Org: "o", Tenant: "t", Blueprint: "compute", ResourceID: id, Metric: "cpu", Quantity: 10, Unit: "core-hour", Class: class, WindowStart: ws, WindowEnd: ws.Add(time.Hour)}
		_ = r.Validate()
		if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	if rated(t, st, "n1") != "rated|p-cur|0.06|0.6|EUR" || rated(t, st, "n2") != "rated|p-big|1|10|EUR" {
		t.Errorf("new rating: %s / %s", rated(t, st, "n1"), rated(t, st, "n2"))
	}
	// Second run: a no-op, no table is rebuilt (after the views' first refresh, which swaps their target).
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	u1 := uuids(t, st)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if u2 := uuids(t, st); u2 != u1 {
		t.Errorf("second run changed tables:\n%s\n%s", u1, u2)
	}
}

// Closing keeps history: the period ends at the given instant, windows before it keep their price, windows after it are unpriced, and a
// period that starts later than the instant is not touched.
func TestClosePeriodsAndPriceList(t *testing.T) {
	st := testStore(t, "close")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(id, metric string, vf time.Time) PriceEntry {
		return PriceEntry{PriceListID: id, Blueprint: "b", Metric: metric, Unit: "u", UnitPrice: 2, Currency: "USD", ValidFrom: vf}
	}
	if err := st.UpsertPrices(ctx, []PriceEntry{mk("l1", "m.a", from), mk("l1", "m.b", from), mk("l1", "m.c", future), mk("l2", "m.d", from)}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	// One named period, then the rest of a list by id.
	if err := st.ClosePeriods(ctx, []PriceEntry{mk("l1", "m.a", from)}, at); err != nil {
		t.Fatal(err)
	}
	if err := st.ClosePriceList(ctx, "l1", at); err != nil {
		t.Fatal(err)
	}
	if err := st.ClosePriceList(ctx, "nobody", at); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListPrices(ctx)
	if err != nil || len(list) != 4 {
		t.Fatalf("%v %+v", err, list)
	}
	for _, p := range list {
		closed := p.ValidTo != nil
		switch p.Metric {
		case "m.a", "m.b":
			if !closed || !p.ValidTo.Equal(at) || p.UnitPrice != 2 {
				t.Errorf("%s should end at %v: %+v", p.Metric, at, p)
			}
		case "m.c":
			if closed {
				t.Errorf("a period that starts later is not touched: %+v", p)
			}
		case "m.d":
			if closed {
				t.Errorf("another list is not touched: %+v", p)
			}
		}
	}
	rate := func(id, metric string, ws time.Time) string {
		r := UsageRecord{RecordID: id, Org: "o", Tenant: "t", Blueprint: "b", ResourceID: id, Metric: metric, Quantity: 1, Unit: "u", WindowStart: ws, WindowEnd: ws.Add(time.Hour)}
		_ = r.Validate()
		if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
		return rated(t, st, id)
	}
	if got := rate("x1", "m.a", at.Add(-time.Hour)); got != "rated|l1|2|2|USD" {
		t.Errorf("before the close: %s", got)
	}
	if got := rate("x2", "m.a", at.Add(time.Hour)); got != "unpriced||0|NULL|" {
		t.Errorf("after the close: %s", got)
	}
}
