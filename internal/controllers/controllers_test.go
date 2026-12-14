package controllers

import (
	"context"
	"io"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/krateo-platformops/showback/internal/crd"
	"github.com/krateo-platformops/showback/internal/store"
)

type fakeBackend struct {
	mu      sync.Mutex
	prices  map[periodKey]store.PriceEntry
	usage   map[string]store.UsageRecord
	comps   map[string]store.Composition // tenant/name
	inserts int
	upserts int
	closes  int
	failUse error
}

func newBackend() *fakeBackend {
	return &fakeBackend{prices: map[periodKey]store.PriceEntry{}, usage: map[string]store.UsageRecord{}, comps: map[string]store.Composition{}}
}

func (f *fakeBackend) ListPrices(context.Context) ([]store.PriceEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.PriceEntry
	for _, p := range f.prices {
		out = append(out, p)
	}
	return out, nil
}

// UpsertPrices mimics the store: the same key replaces; a period of the same (blueprint, metric, class) open at the new validFrom is closed there.
func (f *fakeBackend) UpsertPrices(_ context.Context, es []store.PriceEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts++
	for _, e := range es {
		for k, p := range f.prices {
			if k.blueprint == e.Blueprint && k.metric == e.Metric && k.class == e.Class && p.ValidFrom.Before(e.ValidFrom) && (p.ValidTo == nil || p.ValidTo.After(e.ValidFrom)) {
				to := e.ValidFrom
				p.ValidTo = &to
				f.prices[k] = p
			}
		}
		f.prices[keyOfEntry(e)] = e
	}
	return nil
}

func (f *fakeBackend) ClosePeriods(_ context.Context, ps []store.PriceEntry, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	for _, p := range ps {
		k := keyOfEntry(p)
		if cur, ok := f.prices[k]; ok && cur.ValidFrom.Before(at) {
			to := at
			cur.ValidTo = &to
			f.prices[k] = cur
		}
	}
	return nil
}

func (f *fakeBackend) InsertUsage(_ context.Context, rs []store.UsageRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failUse != nil {
		return f.failUse
	}
	f.inserts++
	for _, r := range rs {
		f.usage[r.RecordID] = r
	}
	return nil
}

func (f *fakeBackend) CompositionByName(_ context.Context, tenant, name string) (store.Composition, bool, error) {
	c, ok := f.comps[tenant+"/"+name]
	return c, ok, nil
}

func (f *fakeBackend) rows() []store.UsageRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.UsageRecord
	for _, r := range f.usage {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WindowStart.Before(out[j].WindowStart) })
	return out
}

var gvrKinds = map[schema.GroupVersionResource]string{
	crd.MeterDefinitions: "MeterDefinitionList", crd.PriceLists: "PriceListList", crd.Charges: "ChargeList", crd.Namespaces: "NamespaceList",
}

func obj(gvr schema.GroupVersionResource, kind, ns, name string, gen int64, spec map[string]any) *unstructured.Unstructured {
	m := map[string]any{"apiVersion": gvr.GroupVersion().String(), "kind": kind,
		"metadata": map[string]any{"name": name, "generation": gen, "uid": "uid-" + name}}
	if ns != "" {
		m["metadata"].(map[string]any)["namespace"] = ns
	}
	if spec != nil {
		m["spec"] = spec
	}
	return &unstructured.Unstructured{Object: m}
}

func tenantNS(name, tenant string) *unstructured.Unstructured {
	o := obj(crd.Namespaces, "Namespace", "", name, 1, nil)
	if tenant != "" {
		o.SetLabels(map[string]string{crd.TenantLabel: tenant})
	}
	return o
}

func priceList(name, from string, prices ...map[string]any) *unstructured.Unstructured {
	var ps []any
	for _, p := range prices {
		ps = append(ps, p)
	}
	return obj(crd.PriceLists, "PriceList", "", name, 1, map[string]any{"currency": "USD", "validFrom": from, "prices": ps})
}

func price(bp, metric, class, p string) map[string]any {
	m := map[string]any{"blueprint": bp, "metric": metric, "unitPrice": p, "per": "unit-hour"}
	if class != "" {
		m["class"] = class
	}
	return m
}

func newManager(t *testing.T, be Backend, now time.Time, objs ...runtime.Object) (*Manager, *dynfake.FakeDynamicClient) {
	t.Helper()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrKinds, objs...)
	return New(dyn, be, Config{Org: "default", Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now }}), dyn
}

func status(t *testing.T, m *Manager, gvr schema.GroupVersionResource, ns, name string) map[string]any {
	t.Helper()
	var o *unstructured.Unstructured
	var err error
	if ns != "" {
		o, err = m.dyn.Resource(gvr).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	} else {
		o, err = m.dyn.Resource(gvr).Get(context.Background(), name, metav1.GetOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := unstructured.NestedMap(o.Object, "status")
	return s
}

func ready(s map[string]any) (string, string) {
	cs, _ := s["conditions"].([]any)
	if len(cs) == 0 {
		return "", ""
	}
	c := cs[0].(map[string]any)
	return c["status"].(string), c["reason"].(string)
}

var t0 = time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC)

func TestPriceListsLoadAndCloseByTheNextList(t *testing.T) {
	be := newBackend()
	a := priceList("jan", "2026-01-01T00:00:00Z", price("*", "compute.cpu", "", "1"), price("db", "db.instance", "large", "4"))
	b := priceList("jun", "2026-06-01T00:00:00Z", price("*", "compute.cpu", "", "2"))
	m, _ := newManager(t, be, t0, a, b)
	if err := m.syncPriceLists(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	cpu := func(from string) store.PriceEntry {
		ts, _ := time.Parse(time.RFC3339, from)
		return be.prices[periodKey{"*", "compute.cpu", "", ts.Unix()}]
	}
	jan, jun := cpu("2026-01-01T00:00:00Z"), cpu("2026-06-01T00:00:00Z")
	if jan.PriceListID != "pricelist/jan" || jan.ValidTo == nil || !jan.ValidTo.Equal(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)) || jan.UnitPrice != 1 {
		t.Errorf("the older list ends where the newer begins: %+v", jan)
	}
	if jun.PriceListID != "pricelist/jun" || jun.ValidTo != nil || jun.UnitPrice != 2 {
		t.Errorf("the newer list is open-ended: %+v", jun)
	}
	// The class row of the older list has no successor: it stays open.
	large := be.prices[periodKey{"db", "db.instance", "large", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()}]
	if large.ValidTo != nil || large.Class != "large" || large.UnitPrice != 4 {
		t.Errorf("class row: %+v", large)
	}
	for name, rows := range map[string]int64{"jan": 2, "jun": 1} {
		s := status(t, m, crd.PriceLists, "", name)
		if st, reason := ready(s); st != "True" || reason != "Loaded" || s["loaded"] != true || s["rows"] != rows {
			t.Errorf("status of %s: %+v", name, s)
		}
	}
	// Idempotent: a second sync writes nothing.
	up := be.upserts
	if err := m.syncPriceLists(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if be.upserts != up {
		t.Error("an unchanged sync wrote prices")
	}
}

func TestPriceListInvalidAndConflict(t *testing.T) {
	be := newBackend()
	bad := priceList("bad", "2026-01-01T00:00:00Z", price("*", "compute.cpu", "", "-3"))
	dupA := priceList("a", "2026-03-01T00:00:00Z", price("*", "compute.mem", "", "1"))
	dupB := priceList("b", "2026-03-01T00:00:00Z", price("*", "compute.mem", "", "2"))
	m, _ := newManager(t, be, t0, bad, dupA, dupB)
	if err := m.syncPriceLists(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if st, reason := ready(status(t, m, crd.PriceLists, "", "bad")); st != "False" || reason != "Invalid" {
		t.Errorf("bad: %s %s", st, reason)
	}
	if st, _ := ready(status(t, m, crd.PriceLists, "", "a")); st != "True" {
		t.Errorf("the first by name loads: %s", st)
	}
	if st, reason := ready(status(t, m, crd.PriceLists, "", "b")); st != "False" || reason != "Invalid" {
		t.Errorf("the conflicting list is invalid: %s %s", st, reason)
	}
	if len(be.prices) != 1 {
		t.Errorf("only the valid list loaded: %+v", be.prices)
	}
	for _, p := range be.prices {
		if p.PriceListID != "pricelist/a" {
			t.Errorf("%+v", p)
		}
	}
}

func TestPriceListDeletedClosesItsPeriods(t *testing.T) {
	be := newBackend()
	a := priceList("a", "2026-01-01T00:00:00Z", price("*", "compute.cpu", "", "1"), price("*", "compute.mem", "", "1"))
	m, dyn := newManager(t, be, t0, a)
	if err := m.syncPriceLists(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	// A period loaded through the API is not the controller's to close.
	legacy := store.PriceEntry{PriceListID: "loader-1", Blueprint: "x", Metric: "m", Unit: "u", UnitPrice: 1, Currency: "EUR", ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	_ = be.UpsertPrices(context.Background(), []store.PriceEntry{legacy})
	// Remove one row from the list: that period is closed now, the other stays.
	cur, _ := dyn.Resource(crd.PriceLists).Get(context.Background(), "a", metav1.GetOptions{})
	_ = unstructured.SetNestedSlice(cur.Object, []any{price("*", "compute.cpu", "", "1")}, "spec", "prices")
	cur.SetGeneration(2)
	if _, err := dyn.Resource(crd.PriceLists).Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.syncPriceLists(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	if p := be.prices[periodKey{"*", "compute.mem", "", from}]; p.ValidTo == nil || !p.ValidTo.Equal(t0) {
		t.Errorf("a removed row is closed now: %+v", p)
	}
	if p := be.prices[periodKey{"*", "compute.cpu", "", from}]; p.ValidTo != nil {
		t.Errorf("the other row stays open: %+v", p)
	}
	// Delete the list: its remaining period is closed; the API-loaded one is untouched.
	if err := dyn.Resource(crd.PriceLists).Delete(context.Background(), "a", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.syncPriceLists(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if p := be.prices[periodKey{"*", "compute.cpu", "", from}]; p.ValidTo == nil || !p.ValidTo.Equal(t0) {
		t.Errorf("a deleted list's period is closed: %+v", p)
	}
	if p := be.prices[periodKey{"x", "m", "", from}]; p.ValidTo != nil {
		t.Errorf("an API-loaded period was touched: %+v", p)
	}
}

func TestInvalidEditKeepsWhatWasLoaded(t *testing.T) {
	be := newBackend()
	a := priceList("a", "2026-01-01T00:00:00Z", price("*", "compute.cpu", "", "1"))
	m, dyn := newManager(t, be, t0, a)
	_ = m.syncPriceLists(context.Background(), "")
	cur, _ := dyn.Resource(crd.PriceLists).Get(context.Background(), "a", metav1.GetOptions{})
	_ = unstructured.SetNestedSlice(cur.Object, []any{price("*", "compute.cpu", "", "oops")}, "spec", "prices")
	if _, err := dyn.Resource(crd.PriceLists).Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = m.syncPriceLists(context.Background(), "")
	if st, reason := ready(status(t, m, crd.PriceLists, "", "a")); st != "False" || reason != "Invalid" {
		t.Errorf("%s %s", st, reason)
	}
	for _, p := range be.prices {
		if p.ValidTo != nil || p.UnitPrice != 1 {
			t.Errorf("a broken edit changed the price table: %+v", p)
		}
	}
}

func TestMeterDefinitionStatusKeepsTheCollectorsFields(t *testing.T) {
	m, dyn := newManager(t, newBackend(), t0)
	good := obj(crd.MeterDefinitions, "MeterDefinition", "", "repo", 1, map[string]any{
		"metric": "repo.count", "unit": "repo", "match": map[string]any{"resource": map[string]any{"group": "g", "kind": "Repository"}},
		"quantity": map[string]any{"value": 1.0}})
	_ = unstructured.SetNestedField(good.Object, int64(3), "status", "childrenWatched")
	badObj := obj(crd.MeterDefinitions, "MeterDefinition", "", "broken", 1, map[string]any{"metric": "Bad", "unit": "x", "match": map[string]any{"resource": map[string]any{"kind": "K"}}, "quantity": map[string]any{"value": 1.0}})
	for _, o := range []*unstructured.Unstructured{good, badObj} {
		if _, err := dyn.Resource(crd.MeterDefinitions).Create(context.Background(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"repo", "broken"} {
		if err := m.reconcileMeter(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	s := status(t, m, crd.MeterDefinitions, "", "repo")
	if st, reason := ready(s); st != "True" || reason != "Valid" {
		t.Errorf("valid: %+v", s)
	}
	if s["childrenWatched"] != int64(3) {
		t.Errorf("the collector's field was overwritten: %+v", s)
	}
	if st, reason := ready(status(t, m, crd.MeterDefinitions, "", "broken")); st != "False" || reason != "Invalid" {
		t.Errorf("invalid: %s %s", st, reason)
	}
	// Absent: nothing to do.
	if err := m.reconcileMeter(context.Background(), "gone"); err != nil {
		t.Error(err)
	}
}

func charge(ns, name string, gen int64, spec map[string]any) *unstructured.Unstructured {
	base := map[string]any{"description": "d", "reason": "r", "currency": "USD", "validFrom": "2026-12-14", "type": "Recurring", "per": "month", "amount": "744", "composition": ""}
	for k, v := range spec {
		base[k] = v
	}
	if base["composition"] == "" {
		delete(base, "composition")
	}
	return obj(crd.Charges, "Charge", ns, name, gen, base)
}

func TestChargeRecurringIsBilledHourByHour(t *testing.T) {
	be := newBackend()
	now := time.Date(2026, 12, 14, 3, 30, 0, 0, time.UTC)
	m, dyn := newManager(t, be, now, tenantNS("tenant-acme", "acme"), charge("tenant-acme", "support", 1, nil))
	if err := m.reconcileCharge(context.Background(), "tenant-acme/support"); err != nil {
		t.Fatal(err)
	}
	rows := be.rows()
	if len(rows) != 3 || rows[0].Quantity != 1 || rows[0].Tenant != "acme" || rows[0].Blueprint != "_tenant" || rows[0].Source != "charge" || rows[0].Unit != "USD" || rows[0].Org != "default" {
		t.Fatalf("%d rows: %+v", len(rows), rows)
	}
	s := status(t, m, crd.Charges, "tenant-acme", "support")
	if st, reason := ready(s); st != "True" || reason != "Billed" || s["billedThrough"] != "2026-12-14" {
		t.Errorf("status %+v", s)
	}
	// Two hours later: only the new hours are inserted, from the day last billed (the cache makes it exact).
	m.now = func() time.Time { return now.Add(2 * time.Hour) }
	before := be.inserts
	if err := m.reconcileCharge(context.Background(), "tenant-acme/support"); err != nil {
		t.Fatal(err)
	}
	if got := len(be.rows()); got != 5 || be.inserts != before+1 {
		t.Errorf("rows %d inserts %d->%d", got, before, be.inserts)
	}
	// Nothing new: nothing inserted.
	before = be.inserts
	if err := m.reconcileCharge(context.Background(), "tenant-acme/support"); err != nil {
		t.Fatal(err)
	}
	if be.inserts != before {
		t.Error("an unchanged reconcile inserted rows")
	}
	// A restart loses the cache: the last day is sent again under the same ids.
	m.billed = map[string]billedAt{}
	if err := m.reconcileCharge(context.Background(), "tenant-acme/support"); err != nil {
		t.Fatal(err)
	}
	if got := len(be.rows()); got != 5 {
		t.Errorf("a re-sent window is the same record: %d rows", got)
	}
	// An edit (new generation, a new amount) re-bills the whole charge under the same ids; the newest wins.
	cur, _ := dyn.Resource(crd.Charges).Namespace("tenant-acme").Get(context.Background(), "support", metav1.GetOptions{})
	_ = unstructured.SetNestedField(cur.Object, "1488", "spec", "amount")
	cur.SetGeneration(2)
	if _, err := dyn.Resource(crd.Charges).Namespace("tenant-acme").Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.reconcileCharge(context.Background(), "tenant-acme/support"); err != nil {
		t.Fatal(err)
	}
	rows = be.rows()
	if len(rows) != 5 || rows[0].Quantity != 2 || rows[4].Quantity != 2 {
		t.Errorf("an edit re-bills every window at the new amount: %+v", rows)
	}
}

func TestChargeOneOffIsBilledOnce(t *testing.T) {
	be := newBackend()
	m, _ := newManager(t, be, t0, tenantNS("tenant-acme", "acme"), charge("tenant-acme", "setup", 1, map[string]any{"type": "OneOff", "amount": "25.5", "validFrom": "2026-12-01"}))
	for i := 0; i < 3; i++ {
		if err := m.reconcileCharge(context.Background(), "tenant-acme/setup"); err != nil {
			t.Fatal(err)
		}
	}
	rows := be.rows()
	if len(rows) != 1 || rows[0].Quantity != 25.5 || !rows[0].WindowStart.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v", rows)
	}
	if be.inserts != 1 {
		t.Errorf("a one-off charge is inserted once, not on every resync: %d inserts", be.inserts)
	}
	if s := status(t, m, crd.Charges, "tenant-acme", "setup"); s["billedThrough"] != "2026-12-01" {
		t.Errorf("%+v", s)
	}
}

func TestChargeForAComposition(t *testing.T) {
	be := newBackend()
	be.comps["acme/shop"] = store.Composition{ID: "c-1", Blueprint: "web-app", BlueprintVersion: "0.1.0"}
	m, _ := newManager(t, be, t0, tenantNS("tenant-acme", "acme"),
		charge("tenant-acme", "ok", 1, map[string]any{"composition": "shop"}),
		charge("tenant-acme", "missing", 1, map[string]any{"composition": "nope"}))
	for _, n := range []string{"ok", "missing"} {
		if err := m.reconcileCharge(context.Background(), "tenant-acme/"+n); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range be.rows() {
		if r.ResourceID != "tenant-acme/ok" || r.Blueprint != "web-app" || r.CompositionID != "c-1" || r.BlueprintVersion != "0.1.0" || r.Tags["composition_id"] != "c-1" {
			t.Errorf("%+v", r)
		}
	}
	if len(be.rows()) == 0 {
		t.Error("the composition charge was not billed")
	}
	if st, reason := ready(status(t, m, crd.Charges, "tenant-acme", "missing")); st != "False" || reason != "CompositionNotFound" {
		t.Errorf("%s %s", st, reason)
	}
}

func TestChargeNotBilledWhenInvalidOrNotInATenant(t *testing.T) {
	be := newBackend()
	m, _ := newManager(t, be, t0, tenantNS("tenant-acme", "acme"), tenantNS("plain", ""),
		charge("tenant-acme", "bad", 1, map[string]any{"amount": "-5"}),
		charge("plain", "stray", 1, nil))
	for _, k := range []string{"tenant-acme/bad", "plain/stray", "nowhere/x"} {
		if err := m.reconcileCharge(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	if len(be.rows()) != 0 {
		t.Errorf("billed: %+v", be.rows())
	}
	if st, reason := ready(status(t, m, crd.Charges, "tenant-acme", "bad")); st != "False" || reason != "Invalid" {
		t.Errorf("bad: %s %s", st, reason)
	}
	if st, reason := ready(status(t, m, crd.Charges, "plain", "stray")); st != "False" || reason != "NoTenant" {
		t.Errorf("stray: %s %s", st, reason)
	}
}

// The informers and queues, end to end over the fake API: a PriceList created after start is loaded.
func TestRunReconcilesWhatIsCreated(t *testing.T) {
	be := newBackend()
	m, dyn := newManager(t, be, t0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)
	if _, err := dyn.Resource(crd.PriceLists).Create(ctx, priceList("live", "2026-01-01T00:00:00Z", price("*", "compute.cpu", "", "1")), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if p, _ := be.ListPrices(ctx); len(p) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the price list was not loaded")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for {
		if st, _ := ready(status(t, m, crd.PriceLists, "", "live")); st == "True" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the status was not written")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Run did not stop")
	}
}
