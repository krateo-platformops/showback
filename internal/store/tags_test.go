package store

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/ddl"
)

func TestValidateTags(t *testing.T) {
	long := strings.Repeat("a", 64)
	many := map[string]string{}
	for i := 0; i < 17; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	ok16 := map[string]string{}
	for i := 0; i < 16; i++ {
		ok16[fmt.Sprintf("k%d", i)] = "v"
	}
	for name, tc := range map[string]struct {
		tags map[string]string
		bad  bool
	}{
		"none":              {nil, false},
		"one":               {map[string]string{"environment": "prod"}, false},
		"label key":         {map[string]string{"app.kubernetes.io/name": "x-1"}, false},
		"utf8 value":        {map[string]string{"team": "città"}, false},
		"sixteen":           {ok16, false},
		"seventeen":         {many, true},
		"empty key":         {map[string]string{"": "v"}, true},
		"long key":          {map[string]string{long: "v"}, true},
		"key with space":    {map[string]string{"a b": "v"}, true},
		"empty value":       {map[string]string{"k": ""}, true},
		"long value":        {map[string]string{"k": long}, true},
		"control in value":  {map[string]string{"k": "a\nb"}, true},
		"invalid utf8":      {map[string]string{"k": "a\xffb"}, true},
		"reserved class":    {map[string]string{"class": "ssd"}, true},
		"reserved basis":    {map[string]string{"basis": "x"}, true},
		"reserved comp id":  {map[string]string{"composition_id": "x"}, true},
		"reserved sandbox":  {map[string]string{"sandbox_run_id": "x"}, true},
		"reserved charge":   {map[string]string{"charge_type": "x"}, true},
		"reserved registry": {map[string]string{"registry": "x", "storage_class": "y"}, true},
	} {
		if err := ValidateTags(tc.tags); (err != nil) != tc.bad {
			t.Errorf("%s: %v (want error: %v)", name, err, tc.bad)
		}
	}
	// A revision with bad tags is refused by Validate, one without is as before.
	r := ResourceRevision{Tenant: "t", ResourceID: "r", Type: TypeComposition, Blueprint: "b", StartedAt: d0, RevisionStart: d0, Tags: map[string]string{"class": "x"}}
	if err := r.Validate(); err == nil {
		t.Error("a revision with a reserved tag was accepted")
	}
}

// The names the rollup leaves out (ddl/026) are exactly store.ReservedTagNames and store.CollectorTagKeys: a name in one list and not the other would let a
// tag pose as a platform key, or hide a real tag.
func TestReservedTagNamesMatchTheRollup(t *testing.T) {
	raw, err := ddl.FS.ReadFile("026_mv_showback_daily_by_tags.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, k := range platformKeys() {
		if !strings.Contains(s, "'"+k+"'") {
			t.Errorf("ddl/026 does not leave out the reserved name %q", k)
		}
	}
	i := strings.Index(s, "has([")
	j := strings.Index(s[i:], "]")
	if n := strings.Count(s[i:i+j], "'") / 2; n != len(platformKeys()) {
		t.Errorf("ddl/026 lists %d names, the platform has %d", n, len(platformKeys()))
	}
}

func tagUsage(t *testing.T, tenant, bp, metric, res string, hour int, q float64, tags map[string]string) UsageRecord {
	t.Helper()
	ws := time.Date(2026, 1, 5, hour, 0, 0, 0, time.UTC)
	r := UsageRecord{Org: "o", Tenant: tenant, Blueprint: bp, ResourceID: res, Metric: metric, Quantity: q, Unit: "u",
		WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: "adapter", Tags: tags}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	return r
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// The main property: for one key, the sum over its values plus the untagged remainder is the total, for every tenant, blueprint, metric and
// grain, with records that carry other tags (environment, owner, composition_id, basis) and records that carry none; and the same
// holds over several tags.
func TestTagBreakdown_ValuesAndRemainderAddUpToTheTotal(t *testing.T) {
	st := testStore(t, "tagrem")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{
		{PriceListID: "p1", Blueprint: "web", Metric: "cpu", Unit: "u", UnitPrice: 0.5, ValidFrom: from},
		{PriceListID: "p2", Blueprint: "db", Metric: "cpu", Unit: "u", UnitPrice: 2, ValidFrom: from},
	}); err != nil {
		t.Fatal(err)
	}
	recs := []UsageRecord{
		tagUsage(t, "acme", "web", "cpu", "r1", 1, 10, map[string]string{"environment": "prod", "owner": "x", "composition_id": "c1"}),
		tagUsage(t, "acme", "web", "cpu", "r2", 1, 20, map[string]string{"environment": "prod", "owner": "y"}),
		tagUsage(t, "acme", "web", "cpu", "r3", 1, 30, map[string]string{"environment": "dev"}),
		tagUsage(t, "acme", "web", "cpu", "r4", 1, 40, map[string]string{"owner": "x", "basis": "committed"}), // other tags, no environment
		tagUsage(t, "acme", "web", "cpu", "r5", 1, 50, nil),                                                   // no tags at all
		tagUsage(t, "acme", "db", "cpu", "r6", 2, 5, map[string]string{"environment": "prod"}),
		tagUsage(t, "globex", "web", "cpu", "r7", 1, 7, map[string]string{"environment": "prod", "owner": "x"}),
		tagUsage(t, "globex", "web", "cpu", "r8", 3, 9, map[string]string{"composition_id": "c9"}), // only a platform key
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	qs := []QueryParams{
		{Granularity: "daily"}, {Granularity: "monthly"},
		{Granularity: "daily", Tenant: "acme"}, {Granularity: "monthly", Blueprint: "web"}, {Granularity: "daily", Metric: "cpu", Tenant: "globex"},
	}
	for _, key := range []string{"environment", "owner", "composition_id", "basis", "nokey"} {
		for _, q := range qs {
			q.TagKey = key
			rows, err := st.QueryShowback(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			tot := q
			tot.TagKey = ""
			want, err := st.QueryShowback(ctx, tot)
			if err != nil {
				t.Fatal(err)
			}
			type grp struct {
				p                 time.Time
				org, ten, bp, met string
				cur               string
			}
			sumQ, sumC := map[grp]float64{}, map[grp]float64{}
			for _, r := range rows {
				g := grp{r.Period, r.Org, r.Tenant, r.Blueprint, r.Metric, r.Currency}
				sumQ[g] += r.Quantity
				sumC[g] += r.Cost
				if r.Untagged && (r.TagValue == nil || *r.TagValue != "" || r.TagKey == nil || *r.TagKey != key) {
					t.Errorf("%s %+v: a remainder row must be the key with an empty value: %+v", key, q, r)
				}
			}
			for _, w := range want {
				g := grp{w.Period, w.Org, w.Tenant, w.Blueprint, w.Metric, w.Currency}
				if !near(sumQ[g], w.Quantity) || !near(sumC[g], w.Cost) {
					t.Errorf("tagKey=%s %+v group %+v: values + untagged = %v / %v, total %v / %v", key, q, g, sumQ[g], sumC[g], w.Quantity, w.Cost)
				}
				delete(sumQ, g)
			}
			if len(sumQ) != 0 {
				t.Errorf("tagKey=%s %+v: rows for groups the total does not have: %v", key, q, sumQ)
			}
		}
	}
	// The concrete numbers of one group (acme, web, day 5, USD): environment prod 30 qty, dev 30, untagged = r4 + r5 = 90.
	rows, err := st.QueryShowback(ctx, QueryParams{Tenant: "acme", Blueprint: "web", Granularity: "daily", TagKey: "environment"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, r := range rows {
		k := *r.TagValue
		if r.Untagged {
			k = "(untagged)"
		}
		got[k] += r.Quantity
	}
	if !near(got["prod"], 30) || !near(got["dev"], 30) || !near(got["(untagged)"], 90) || len(got) != 3 {
		t.Errorf("acme/web by environment: %v, want prod 30, dev 30, untagged 90", got)
	}
	// A value pin and the legacy forms do not add a remainder.
	rows, _ = st.QueryShowback(ctx, QueryParams{Tenant: "acme", Granularity: "daily", TagKey: "environment", TagValue: "prod"})
	for _, r := range rows {
		if r.Untagged {
			t.Errorf("a query pinned to a value must not carry a remainder: %+v", r)
		}
	}

	// Several tags: environment=prod AND owner=x is r1 and r7 only (the platform key composition_id is not a tag and is ignored).
	multi := func(q QueryParams) []ShowbackRow {
		t.Helper()
		rows, err := st.QueryShowbackTags(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rows = multi(QueryParams{Granularity: "daily", TagFilters: []TagFilter{{"environment", "prod"}, {"owner", "x"}}})
	var qsum float64
	for _, r := range rows {
		qsum += r.Quantity
	}
	if !near(qsum, 17) {
		t.Errorf("environment=prod AND owner=x: %v, want 17 (r1 + r7)", qsum)
	}
	// Grouping by two keys partitions the whole spend: no record twice, none lost, "" for a missing key.
	all := multi(QueryParams{Granularity: "daily", TagKeys: []string{"environment", "owner"}})
	var allQ, allC float64
	byPair := map[string]float64{}
	for _, r := range all {
		allQ += r.Quantity
		allC += r.Cost
		byPair[r.Tags["environment"]+"/"+r.Tags["owner"]] += r.Quantity
		if (r.Tags["environment"] == "") != contains(r.UntaggedKeys, "environment") {
			t.Errorf("UntaggedKeys wrong: %+v", r)
		}
	}
	var totQ, totC float64
	tot, _ := st.QueryShowback(ctx, QueryParams{Granularity: "daily"})
	for _, r := range tot {
		totQ += r.Quantity
		totC += r.Cost
	}
	if !near(allQ, totQ) || !near(allC, totC) {
		t.Errorf("grouped by two keys: %v / %v, the total is %v / %v", allQ, allC, totQ, totC)
	}
	want := map[string]float64{"prod/x": 17, "prod/y": 20, "dev/": 30, "/x": 40, "/": 59, "prod/": 5}
	for k, v := range want {
		if !near(byPair[k], v) {
			t.Errorf("environment/owner %q: %v, want %v (all: %v)", k, byPair[k], v, byPair)
		}
	}
	// Too many rows is an error, never a cut-short list.
	old := MaxTagRows
	MaxTagRows = 2
	_, err = st.QueryShowbackTags(ctx, QueryParams{Granularity: "daily", TagKeys: []string{"environment", "owner"}})
	MaxTagRows = old
	if err != ErrTooManyRows {
		t.Errorf("a query over the row bound: %v, want ErrTooManyRows", err)
	}
	// Bad input is refused, not guessed.
	for name, q := range map[string]QueryParams{
		"reserved key":   {TagKeys: []string{"class", "owner"}},
		"empty value":    {TagFilters: []TagFilter{{"owner", ""}}},
		"twice":          {TagFilters: []TagFilter{{"owner", "x"}, {"owner", "y"}}},
		"key twice":      {TagKeys: []string{"owner", "owner"}},
		"quote in a key": {TagKeys: []string{"o'wner"}},
	} {
		if _, err := st.QueryShowbackTags(ctx, q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// A tags-only revision at 10:30: the hour yields ONE row (the id never contains tags), the whole hour, with the tags of the half that
// held more of it (the later on a tie), what the untagged case yields, the price is the same, earlier hours keep their old tags, and a second pass writes nothing. An untagged resource keeps
// the id it always had.
func TestDerive_TagsOnlyChange(t *testing.T) {
	st := deriveStore(t, "dtags")
	ctx := context.Background()
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "web-app", Metric: "storage.gib", Unit: "gib-hour", UnitPrice: 2, ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	mk := func(res string, rev time.Time, tags map[string]string) ResourceRevision {
		r := managed(res, "c1", "storage.gib", 1, "ssd", d0.Add(-2*time.Hour), rev, nil)
		r.Tags = tags
		return r
	}
	insertRev(t, st,
		mk("tagged", d0.Add(-2*time.Hour), map[string]string{"environment": "dev"}),
		mk("tagged", d0.Add(30*time.Minute), map[string]string{"environment": "prod"}),
		mk("plain", d0.Add(-2*time.Hour), nil),
		mk("steady", d0.Add(-2*time.Hour), map[string]string{"environment": "dev"}),
	)
	okHeartbeat(t, st, FeedExternal, "acme", d0.Add(3*time.Hour+10*time.Minute))
	p := DeriveParams{From: d0.Add(-2 * time.Hour), To: d0.Add(3 * time.Hour), Grace: 5 * time.Minute}
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	rowsOf := func(res string) string {
		return scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(formatDateTime(window_start, '%%H:%%i'), '=', toString(round(quantity, 4)), '[', tags['environment'], ']'))), ' ')
			FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = '%s'`, st.db, res))
	}
	if got := rowsOf("tagged"); got != "08:00=1[dev] 09:00=1[dev] 10:00=1[prod] 11:00=1[prod] 12:00=1[prod]" {
		t.Errorf("tags change at 10:30: %s", got)
	}
	// one row for the hour (the id has no tags, so a tags change never makes a second one), carrying the tags that held the later half on a tie, the quantity of the whole hour, the same rating
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(count()) || ' ' || toString(uniqExact(record_id)) || ' ' || toString(sum(quantity)) FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = 'tagged' AND window_start = '2026-12-01 10:00:00'", st.db)); got != "1 1 1" {
		t.Errorf("10:00 hour of the tagged resource (rows ids quantity): %s", got)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(round(sumIf(cost, resource_id = 'tagged'), 6)) || ' ' || toString(round(sumIf(cost, resource_id = 'plain'), 6)) FROM %s.showback_records FINAL WHERE window_start = '2026-12-01 10:00:00' AND rated = 1", st.db)); got != "2 2" {
		t.Errorf("the hour costs the same tagged or not (tagged plain): %s", got)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(countIf(unit_price != 2)) FROM %s.showback_records FINAL WHERE resource_id IN ('tagged', 'plain', 'steady')", st.db)); got != "0" {
		t.Errorf("a tags change must not change the price: %s rows at another price", got)
	}
	// untagged ids are the ids of the release without tags: the Go side computes them (no tags in the material)
	r := UsageRecord{Source: "ledger", Org: DefaultOrg, Tenant: "acme", Blueprint: "web-app", ResourceID: "plain", Metric: "storage.gib", CompositionID: "c1", Class: "ssd",
		WindowStart: d0, WindowEnd: d0.Add(time.Hour)}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records FINAL WHERE record_id = '%s' AND resource_id = 'plain'", st.db, r.RecordID)); got != "1" {
		t.Errorf("an untagged derived row must keep the id the Go side computes: %s", got)
	}
	// A second pass writes nothing.
	before := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records", st.db))
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if after := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records", st.db)); after != before {
		t.Errorf("an unchanged pass wrote rows: %s -> %s", before, after)
	}
	// A late correction: the change is posted again at 10:15. The old 10:00 rows are replaced or superseded, not doubled: the hour sums to 1.
	insertRev(t, st, mk("tagged", d0.Add(15*time.Minute), map[string]string{"environment": "prod"}))
	insertRev(t, st, mk("tagged", d0.Add(30*time.Minute), map[string]string{"environment": "qa"}))
	if _, err := st.Remeter(ctx, d0, d0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(round(sum(quantity), 4)) FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = 'tagged' AND window_start = '2026-12-01 10:00:00'", st.db)); got != "1" {
		t.Errorf("after a late correction the hour must still sum to 1: %s", got)
	}
	// composition.created takes the tags of the composition's first revision.
	comp := ResourceRevision{Tenant: "acme", ResourceID: "c1", CompositionID: "c1", Type: TypeComposition, Blueprint: "web-app", BlueprintVersion: "0.1.0", Quantity: 1,
		StartedAt: d0.Add(-2 * time.Hour), RevisionStart: d0.Add(-2 * time.Hour), Tags: map[string]string{"owner": "x"}}
	insertRev(t, st, comp)
	comp.RevisionStart, comp.Tags = d0.Add(time.Hour), map[string]string{"owner": "y"}
	insertRev(t, st, comp)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p2", Blueprint: "web-app", Metric: "composition.created", Unit: "composition", UnitPrice: 1, ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{PriceListID: "p3", Blueprint: "web-app", Metric: "composition.active", Unit: "composition", UnitPrice: 1, ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Derive(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupArray(concat(metric, '@', formatDateTime(window_start, '%%H'), '=', tags['owner']))), ' ') FROM %s.usage_records FINAL WHERE source = 'ledger' AND resource_id = 'c1'", st.db)); got != "composition.active@08=x composition.active@09=x composition.active@10=x composition.active@11=y composition.active@12=y composition.created@08=x" {
		t.Errorf("composition rows carry the tags of their revision (created: the first): %s", got)
	}
}

// An estate that predates the column gets it, with every revision kept and an empty tag map, and a second start changes nothing.
func TestMigrate_RevisionTagsColumn(t *testing.T) {
	st := testStore(t, "revtags")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	insertRev(t, st, managed("r1", "c1", "storage.gib", 1, "ssd", d0, d0, nil))
	// take the column away: the table as an older release made it
	if err := st.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.resource_revisions DROP COLUMN tags", st.db)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(count()) || ' ' || toString(countIf(length(tags) = 0)) FROM %s.resource_revisions FINAL", st.db)); got != "1 1" {
		t.Errorf("revisions kept with an empty tag map: %s", got)
	}
	// the older release's INSERT and SELECT name the columns: they keep working on the table with the column
	if err := st.conn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.resource_revisions (tenant, org, composition_id, resource_id, type, blueprint, blueprint_version, metric, attributes, quantity, unit, started_at, ended_estimated, revision_start, source) VALUES ('acme', 'default', 'c1', 'r2', 'managed-resource', 'web-app', '0.1.0', 'storage.gib', map('class','ssd'), 1, 'gib', now64(3), 0, now64(3), 'ledger-reader')`, st.db)); err != nil {
		t.Errorf("an insert without the column: %v", err)
	}
}

// The catalogue lists the keys and values of a tenant's range with their spend, leaves the platform's own keys out, and is per tenant.
func TestTagCatalog(t *testing.T) {
	st := testStore(t, "tagcat")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "web", Metric: "cpu", Unit: "u", UnitPrice: 1, ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertUsage(ctx, []UsageRecord{
		tagUsage(t, "acme", "web", "cpu", "a1", 1, 10, map[string]string{"environment": "prod", "owner": "x", "composition_id": "c1"}),
		tagUsage(t, "acme", "web", "cpu", "a2", 1, 5, map[string]string{"environment": "dev"}),
		tagUsage(t, "acme", "web", "cpu", "a3", 1, 1, nil),
		tagUsage(t, "globex", "web", "cpu", "g1", 1, 99, map[string]string{"secret": "y"}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := st.TagCatalog(ctx, QueryParams{Tenant: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, e := range got {
		for _, v := range e.Values {
			fmt.Fprintf(&sb, "%s=%s:%g ", e.Key, v.Value, v.Cost)
		}
	}
	if sb.String() != "environment=prod:10 environment=dev:5 owner=x:10 " {
		t.Errorf("acme catalogue: %q (no composition_id, no globex key)", sb.String())
	}
	if got, _ := st.TagCatalog(ctx, QueryParams{Tenant: "acme", From: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}); len(got) != 0 {
		t.Errorf("a range with no spend lists tags: %+v", got)
	}
}

// The same tags stored in a different key order are ONE rollup row (a GROUP BY over a Map compares it in stored order, so the view sorts it).
func TestTagRollup_KeyOrderDoesNotSplitARow(t *testing.T) {
	st := testStore(t, "maporder")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "web", Metric: "cpu", Unit: "u", UnitPrice: 1, ValidFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	for i, m := range []string{"map('a','1','b','2')", "map('b','2','a','1')"} {
		q := fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source)
			SELECT 'r%d', 'o', 'acme', 'web', 'res%d', 'cpu', 1, 'u', toDateTime64('2026-01-05 01:00:00', 3, 'UTC'), toDateTime64('2026-01-05 02:00:00', 3, 'UTC'), %s, 'adapter'`, st.db, i, i, m)
		if err := st.conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(count()) || ' ' || toString(sum(quantity)) FROM %s.showback_daily_by_tags", st.db)); got != "1 2" {
		t.Errorf("rows and quantity of the same tags in two key orders (want 1 row, 2): %s", got)
	}
}
