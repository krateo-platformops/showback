package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

const requestDefaultsKey = "krateo.io/request-defaults"

func catalogKeys(t *testing.T, st *Store) map[string]bool {
	t.Helper()
	cat, err := st.TagCatalog(context.Background(), QueryParams{})
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, e := range cat {
		keys[e.Key] = true
	}
	return keys
}

func seedPlatformTag(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p", Blueprint: "web", Metric: "cpu", Unit: "u", UnitPrice: 0.5, ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertUsage(ctx, []UsageRecord{
		tagUsage(t, "acme", "web", "cpu", "r1", 1, 10, map[string]string{"environment": "prod", requestDefaultsKey: "limitrange"}),
		tagUsage(t, "acme", "web", "cpu", "r2", 1, 20, map[string]string{requestDefaultsKey: "limitrange"}),
		tagUsage(t, "acme", "web", "cpu", "r3", 1, 30, map[string]string{"environment": "dev"}),
	}); err != nil {
		t.Fatal(err)
	}
}

// The tag the collector writes on a row that counted a default request is one of the platform's own keys: it is not a customer's tag, in the
// catalogue, in a tag query, in the share that carries no tag, or in the totals.
func TestPlatformTagRequestDefaultsIsNotACustomersTag(t *testing.T) {
	st := testStore(t, "ptag")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	seedPlatformTag(t, st)
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if keys := catalogKeys(t, st); keys[requestDefaultsKey] || !keys["environment"] {
		t.Errorf("tag catalogue keys %v: want environment and not %s", keys, requestDefaultsKey)
	}
	if _, err := st.QueryShowbackTags(ctx, QueryParams{Granularity: "daily", TagKeys: []string{requestDefaultsKey}}); err == nil {
		t.Error("a query grouped by the platform tag was accepted")
	}
	if _, err := st.QueryShowbackTags(ctx, QueryParams{Granularity: "daily", TagFilters: []TagFilter{{requestDefaultsKey, "limitrange"}}}); err == nil {
		t.Error("a query filtered by the platform tag was accepted")
	}
	// By environment: prod 5, dev 15, and the rest (r2, 10) is the untagged share; the platform tag changes none of it.
	rows, err := st.QueryShowback(ctx, QueryParams{Tenant: "acme", Granularity: "daily", TagKey: "environment"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, r := range rows {
		k := *r.TagValue
		if r.Untagged {
			k = "(untagged)"
		}
		got[k] += r.Cost
	}
	if !near(got["prod"], 5) || !near(got["dev"], 15) || !near(got["(untagged)"], 10) || len(got) != 3 {
		t.Errorf("by environment: %v, want prod 5, dev 15, untagged 10", got)
	}
	// A customer's own tag named "defaults" is still theirs and is accepted.
	if err := ValidateTags(map[string]string{"defaults": "x"}); err != nil {
		t.Errorf("a tag named defaults was refused: %v", err)
	}
	if err := ValidateTags(map[string]string{requestDefaultsKey: "x"}); err == nil {
		t.Error("a customer's tag with the platform key was accepted")
	}
}

// A database whose per-tag-set rollup was made before the key joined the list lets it through (control); the next start recreates the view
// and the key is out, with every rolled-up day kept and the totals unchanged.
func TestPlatformTagIsLeftOutAfterAStartOnAnOlderRollup(t *testing.T) {
	st := testStore(t, "ptagmig")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// The view as the previous release made it: the same statement without the key in its list.
	q, ok, err := st.createQuery(ctx, "mv_showback_daily_by_tags")
	if err != nil || !ok {
		t.Fatalf("reading the view: %v %v", ok, err)
	}
	old := strings.Replace(q, ", '"+requestDefaultsKey+"'", "", 1)
	if old == q {
		t.Fatal("the key is not in the view definition")
	}
	exec(t, st, "DROP VIEW "+st.db+".mv_showback_daily_by_tags")
	exec(t, st, old)
	seedPlatformTag(t, st)
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if !catalogKeys(t, st)[requestDefaultsKey] {
		t.Fatal("control: the older view should let the platform tag into the catalogue")
	}
	total := func() string {
		return scalar(t, st, "SELECT toString(sum(cost)) || ' ' || toString(sum(quantity)) FROM "+st.db+".showback_daily")
	}
	before := total()

	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := st.createQuery(ctx, "mv_showback_daily_by_tags"); !strings.Contains(v, "'"+requestDefaultsKey+"'") {
		t.Fatal("the view was not recreated with the key in its list")
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if catalogKeys(t, st)[requestDefaultsKey] {
		t.Error("the platform tag is still in the catalogue after the view was recreated")
	}
	if after := total(); after != before {
		t.Errorf("totals changed: %s, then %s", before, after)
	}
	// A second start leaves the view as it is.
	v1, _, _ := st.createQuery(ctx, "mv_showback_daily_by_tags")
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v2, _, _ := st.createQuery(ctx, "mv_showback_daily_by_tags"); v1 != v2 {
		t.Error("a second start changed the view")
	}
}
