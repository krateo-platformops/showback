package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// What the usage collector writes, next to a customer's own tags: one of them only looks like a mark.
const ownSimilarKey = "cmp.krateo.io/project-rows"

func seedCollectorMarks(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "web", Metric: "cpu", Unit: "u", UnitPrice: 0.5, ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	own := []map[string]string{{"environment": "prod", ownSimilarKey: "mine"}, {"cmp.krateo.io/openstack-project": "shop"}, {"environment": "dev"}}
	marks := []map[string]string{{"cmp.krateo.io/project-row": "true", "cmp.krateo.io/child": "c1"}, {"cmp.krateo.io/filled": "minimum"}, {"cmp.krateo.io/ended": "true", "cmp.krateo.io/filled": "complete"}}
	var recs []UsageRecord
	for i, o := range own {
		both := map[string]string{}
		for _, m := range []map[string]string{o, marks[i]} {
			for k, v := range m {
				both[k] = v
			}
		}
		// tenant "marked" has the marks, tenant "plain" the same usage without them
		recs = append(recs, tagUsage(t, "marked", "web", "cpu", fmt.Sprintf("m%d", i), 1, float64(10*(i+1)), both), tagUsage(t, "plain", "web", "cpu", fmt.Sprintf("p%d", i), 1, float64(10*(i+1)), o))
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatalf("usage that carries the marks was refused: %v", err)
	}
}

func catalog(t *testing.T, st *Store, tenant string) string {
	t.Helper()
	cat, err := st.TagCatalog(context.Background(), QueryParams{Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range cat {
		for _, v := range e.Values {
			out = append(out, fmt.Sprintf("%s=%s:%.2f", e.Key, v.Value, v.Cost))
		}
	}
	return strings.Join(out, " ")
}

func TestTheCollectorsMarksAreNotTagsOfTheCustomer(t *testing.T) {
	st := testStore(t, "cmarks")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	seedCollectorMarks(t, st)
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	// the customer's own catalogue, and the administrator's over everybody: the same keys as without the marks
	want := "cmp.krateo.io/openstack-project=shop:10.00 cmp.krateo.io/project-rows=mine:5.00 environment=dev:15.00 environment=prod:5.00"
	for _, tenant := range []string{"marked", "plain"} {
		if got := catalog(t, st, tenant); got != want {
			t.Errorf("catalogue of %s: %s, want %s", tenant, got, want)
		}
	}
	if got := catalog(t, st, ""); got != "cmp.krateo.io/openstack-project=shop:20.00 cmp.krateo.io/project-rows=mine:10.00 environment=dev:30.00 environment=prod:10.00" {
		t.Errorf("catalogue over everybody: %s", got)
	}
	// the sums with and without the marks are the same: in total and by a tag, the untagged share included
	split := func(tenant string, keys ...string) string {
		rows, err := st.QueryShowbackTags(ctx, QueryParams{Tenant: tenant, Granularity: "daily", TagKeys: keys})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, fmt.Sprintf("%v:%.2f/%.2f", r.Tags, r.Quantity, r.Cost))
		}
		return strings.Join(out, " ")
	}
	for _, keys := range [][]string{nil, {"environment"}, {"environment", ownSimilarKey}} {
		if m, p := split("marked", keys...), split("plain", keys...); m != p || m == "" {
			t.Errorf("by %v: %q with the marks, %q without", keys, m, p)
		}
	}
	for k := range CollectorTagKeys {
		if _, err := st.QueryShowbackTags(ctx, QueryParams{Granularity: "daily", TagKeys: []string{k}}); err == nil {
			t.Errorf("a query grouped by %s was accepted", k)
		}
		// never refused in what is sent: neither in a usage record (above) nor in a revision
		if err := ValidateTags(map[string]string{k: "true"}); err != nil {
			t.Errorf("a revision that carries %s would be refused: %v", k, err)
		}
	}
}

// The view of the release before lets the marks through (control); the next start recreates it and keeps the sums.
func TestTheCollectorsMarksGoAfterAStartOnAnOlderRollup(t *testing.T) {
	st := testStore(t, "cmarksmig")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	q, ok, err := st.createQuery(ctx, "mv_showback_daily_by_tags")
	if err != nil || !ok {
		t.Fatalf("reading the view: %v %v", ok, err)
	}
	old := q
	for k := range CollectorTagKeys {
		old = strings.Replace(old, ", '"+k+"'", "", 1)
	}
	if strings.Count(q, "'")-strings.Count(old, "'") != 2*len(CollectorTagKeys) {
		t.Fatal("the keys are not in the view definition")
	}
	exec(t, st, "DROP VIEW "+st.db+".mv_showback_daily_by_tags")
	exec(t, st, old)
	seedCollectorMarks(t, st)
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if c := catalog(t, st, "marked"); !strings.Contains(c, "cmp.krateo.io/project-row=true") || !strings.Contains(c, "cmp.krateo.io/filled=minimum") {
		t.Fatalf("control: the older view should let the marks into the catalogue: %s", c)
	}
	sum := func(table string) string {
		return scalar(t, st, "SELECT toString(round(sum(cost), 6)) || ' ' || toString(round(sum(quantity), 6)) FROM "+st.db+"."+table)
	}
	before := sum("showback_daily_by_tags")
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if m, p := catalog(t, st, "marked"), catalog(t, st, "plain"); m != p || m == "" {
		t.Errorf("after the start: %s, want %s", m, p)
	}
	if after := sum("showback_daily_by_tags"); after != before || after != sum("showback_daily") {
		t.Errorf("sums changed: %s, then %s", before, after)
	}
}
