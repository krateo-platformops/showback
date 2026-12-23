package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/ClickHouse/clickhouse-go/v2"
	"strings"
	"testing"
	"time"
)

// Up to release 0.14 the rating view looked prices up in a dictionary; it now reads price_periods. These tests rate the same invented
// usage with the schema of release 0.14.0 (its ddl/ as tagged, testdata/release-0.14.0, with the dictionary reloaded after every price
// change as the release did) and with the current one, and require every rated row to be identical, field by field.

var lookupZero = []string{"zero-t"}

// openPair returns a store on the schema of release 0.14.0 and one migrated by the current code, both with the same zero-price tenants.
func openPair(t *testing.T, name string) (oldSt, newSt *Store) {
	t.Helper()
	oldSt = testStore(t, name+"old")
	oldSt.zeroTenants = lookupZero
	applyReleaseSnapshotZero(t, oldSt, "release-0.14.0", "", "", 13, lookupZero)
	// The frozen release has no tags on its ledger; the candidate SELECT reads them, so the table gets the column the current start adds.
	exec(t, oldSt, "ALTER TABLE "+oldSt.db+".resource_revisions ADD COLUMN IF NOT EXISTS tags Map(String, String)")
	newSt = testStore(t, name+"new")
	newSt.zeroTenants = lookupZero
	newSt.rawMonths = 13
	if err := newSt.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return oldSt, newSt
}

// reloadOld is what release 0.14 did after every price change, and what it needed for the next usage row to see the price.
func reloadOld(t *testing.T, old *Store) {
	t.Helper()
	exec(t, old, "SYSTEM RELOAD DICTIONARY "+old.db+".price_dict")
}

func ptr[T any](v T) *T { return &v }

func day(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }

// lookupPrices writes the invented price list to a store through UpsertPrices (which closes periods as production does) plus raw periods
// that UpsertPrices cannot produce (an overlap).
func lookupPrices(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertPrices(ctx, []PriceEntry{
		{PriceListID: "web-cpu-1", Blueprint: "web", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, Currency: "EUR", ValidFrom: day(1, 1)},
		{PriceListID: "web-cpu-large-1", Blueprint: "web", Metric: "cpu", Class: "large", Unit: "core-hour", UnitPrice: 0.2, Currency: "EUR", ValidFrom: day(1, 1)},
		{PriceListID: "any-cpu-1", Blueprint: "*", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.03, Currency: "USD", ValidFrom: day(1, 1)},
		{PriceListID: "any-ram-gold-1", Blueprint: "*", Metric: "ram", Class: "gold", Unit: "gib-hour", UnitPrice: 0.5, Currency: "EUR", ValidFrom: day(1, 1)},
		// a gap: [1 Jan, 20 Jan), nothing, then [5 Feb, open)
		{PriceListID: "web-ram-1", Blueprint: "web", Metric: "ram", Unit: "gib-hour", UnitPrice: 0.01, Currency: "EUR", ValidFrom: day(1, 1), ValidTo: ptr(day(1, 20))},
		{PriceListID: "web-ram-2", Blueprint: "web", Metric: "ram", Unit: "gib-hour", UnitPrice: 0.02, Currency: "EUR", ValidFrom: day(2, 5)},
		// the lifecycle metrics: priced for the blueprint with a gap, and for every blueprint from 10 January
		{PriceListID: "web-active-1", Blueprint: "web", Metric: "composition.active", Unit: "composition", UnitPrice: 0.01, Currency: "EUR", ValidFrom: day(1, 1), ValidTo: ptr(day(1, 3))},
		{PriceListID: "web-active-2", Blueprint: "web", Metric: "composition.active", Unit: "composition", UnitPrice: 0.02, Currency: "EUR", ValidFrom: day(1, 5)},
		{PriceListID: "any-created-1", Blueprint: "*", Metric: "composition.created", Unit: "composition", UnitPrice: 1, Currency: "EUR", ValidFrom: day(1, 10)},
	}); err != nil {
		t.Fatal(err)
	}
	// The change of web cpu on 1 February at 00:00:00: UpsertPrices closes the open period at that instant.
	if err := st.UpsertPrices(ctx, []PriceEntry{
		{PriceListID: "web-cpu-2", Blueprint: "web", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.07, Currency: "EUR", ValidFrom: day(2, 1)},
	}); err != nil {
		t.Fatal(err)
	}
	// Overlapping periods of one key (a state UpsertPrices prevents, but which can be written): the latest valid_from wins.
	exec(t, st, fmt.Sprintf(`INSERT INTO %s.price_list (price_list_id, blueprint, metric, class, unit, unit_price, currency, valid_from, valid_to) VALUES
		('db-disk-1','db','disk','','gib-hour',0.1,'EUR','2026-01-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC')),
		('db-disk-2','db','disk','','gib-hour',0.2,'EUR','2026-01-15 00:00:00', toDateTime('2106-02-07 06:28:15','UTC'))`, st.db))
}

// lateChange is a price written after the first usage: web large cpu from 10 February. Usage for older windows that arrives after it
// (late windows) is still rated at the price valid in its own window.
func lateChange(t *testing.T, st *Store) {
	t.Helper()
	if err := st.UpsertPrices(context.Background(), []PriceEntry{
		{PriceListID: "web-cpu-large-2", Blueprint: "web", Metric: "cpu", Class: "large", Unit: "core-hour", UnitPrice: 0.25, Currency: "EUR", ValidFrom: day(2, 10)},
	}); err != nil {
		t.Fatal(err)
	}
}

// lookupUsage is the invented usage: every blueprint, metric, class, source and tenant combination, at window starts that sit on, just
// before and just after each boundary of the price list, and windows no price covers. The same rows go to both stores.
func lookupUsage(batch string) []UsageRecord {
	at := func(y int, m time.Month, d, h, mi, s, ms int) time.Time {
		return time.Date(y, m, d, h, mi, s, ms*1_000_000, time.UTC)
	}
	starts := []time.Time{
		at(2025, 12, 31, 23, 0, 0, 0),    // before every period
		at(2026, 1, 1, 0, 0, 0, 0),       // the first period starts exactly here
		at(2026, 1, 10, 12, 0, 0, 0),     // inside
		at(2026, 1, 15, 0, 0, 0, 0),      // the second of two overlapping periods starts exactly here
		at(2026, 1, 19, 23, 59, 59, 0),   // the last second before a gap
		at(2026, 1, 20, 0, 0, 0, 0),      // the gap starts (half-open end)
		at(2026, 1, 31, 23, 59, 59, 999), // a millisecond before the change, fractional
		at(2026, 2, 1, 0, 0, 0, 0),       // exactly at the change
		at(2026, 2, 1, 0, 0, 1, 0),       // a second after
		at(2026, 2, 4, 23, 59, 59, 0),    // still in the gap
		at(2026, 2, 5, 0, 0, 0, 0),       // the gap ends
		at(2026, 2, 12, 9, 0, 0, 0),      // after the late change
		at(2026, 3, 15, 10, 0, 0, 0),     // inside an open period
		at(2030, 1, 1, 0, 0, 0, 0),       // far later
	}
	var out []UsageRecord
	n := 0
	for _, ws := range starts {
		for _, bp := range []string{"web", "db", "other"} {
			for _, metric := range []string{"cpu", "ram", "disk", "gpu"} {
				for _, class := range []string{"", "large", "gold", "odd"} {
					for _, src := range []string{"adapter", "otel", "charge"} {
						for _, tenant := range []string{"acme", "zero-t"} {
							n++
							unit := "u"
							if src == "charge" {
								unit = "EUR"
							}
							out = append(out, UsageRecord{
								RecordID: fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s", batch, tenant, bp, metric, class, src, ws.Format("20060102T150405.000"), "x"),
								Org:      "default", Tenant: tenant, Blueprint: bp, ResourceID: fmt.Sprintf("r%d", n%5), Metric: metric,
								Quantity: 1 + float64(n%7)*0.25, Unit: unit, WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: src, Class: class,
							})
						}
					}
				}
			}
		}
	}
	return out
}

// insertInChunks writes usage in a few inserts, as a feed does.
func insertInChunks(t *testing.T, st *Store, recs []UsageRecord) {
	t.Helper()
	for i := 0; i < len(recs); i += 1500 {
		j := i + 1500
		if j > len(recs) {
			j = len(recs)
		}
		if err := st.InsertUsage(context.Background(), recs[i:j]); err != nil {
			t.Fatal(err)
		}
	}
}

// ratedDump lists every rated row as one text line, in record id order: everything the rating view decides.
func ratedDump(t *testing.T, st *Store) []string {
	t.Helper()
	rows, err := st.conn.Query(context.Background(), fmt.Sprintf(`SELECT concat(record_id, ' => ', price_list_id, ' rated=', toString(rated), ' price=', toString(unit_price),
		' cost=', ifNull(toString(cost), 'NULL'), ' cur=', currency, ' status=', rating_status, ' qty=', toString(quantity))
		FROM %s.showback_records FINAL ORDER BY record_id`, st.db))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func sameDump(t *testing.T, what string, a, b []string) {
	t.Helper()
	if len(a) != len(b) {
		t.Fatalf("%s: %d rows before, %d after", what, len(a), len(b))
	}
	bad := 0
	for i := range a {
		if a[i] != b[i] {
			if bad < 10 {
				t.Errorf("%s: row %d differs\n  before: %s\n  after:  %s", what, i, a[i], b[i])
			}
			bad++
		}
	}
	if bad > 0 {
		t.Fatalf("%s: %d of %d rows differ", what, bad, len(a))
	}
	h := sha256.Sum256([]byte(strings.Join(a, "\n")))
	t.Logf("%s: %d rows identical, sha256 %x", what, len(a), h[:8])
}

// The same usage, rated with the dictionary of release 0.14.0 and with the price_periods lookup, comes out row for row the same: price
// period, rated flag, unit price, cost, currency and status, across the four fallback levels, a price change in the middle, windows
// exactly at the change and at both ends of a gap, overlapping periods, nothing matching, late windows and charges.
func TestRating_SameAmountsAsTheDictionary(t *testing.T) {
	old, nw := openPair(t, "eq")
	for _, st := range []*Store{old, nw} {
		lookupPrices(t, st)
	}
	reloadOld(t, old)
	for _, st := range []*Store{old, nw} {
		insertInChunks(t, st, lookupUsage("a"))
	}
	// A price written after the first usage, then windows of January that arrive late.
	for _, st := range []*Store{old, nw} {
		lateChange(t, st)
	}
	reloadOld(t, old)
	for _, st := range []*Store{old, nw} {
		insertInChunks(t, st, lookupUsage("b"))
	}

	a, b := ratedDump(t, old), ratedDump(t, nw)
	if len(a) != 2*len(lookupUsage("a")) {
		t.Fatalf("%d rated rows for %d usage rows", len(a), 2*len(lookupUsage("a")))
	}
	sameDump(t, "rated rows", a, b)

	// The comparison is only worth something if every period was hit and every outcome occurred. Count them on the new side (equal to the old).
	hits := map[string]int{}
	for _, line := range b {
		f := strings.Fields(strings.SplitN(line, " => ", 2)[1])
		hits[f[0]]++
		hits[f[len(f)-2]]++ // status=...
	}
	for _, want := range []string{"web-cpu-1", "web-cpu-2", "web-cpu-large-1", "web-cpu-large-2", "any-cpu-1", "any-ram-gold-1", "web-ram-1", "web-ram-2",
		"db-disk-1", "db-disk-2", "charge", "status=rated", "status=unpriced", "status=showback_only"} {
		if hits[want] == 0 {
			t.Errorf("no usage row was rated by %q: the dataset does not exercise it", want)
		}
	}

	// Absolute expectations on the new side, so that two equal wrong answers could not pass.
	for key, want := range map[string]string{
		"b|acme|web|cpu||adapter|20260201T000000.000|x":       "web-cpu-2 rated=1 price=0.07 cost=",      // exactly at the change: the new price
		"b|acme|web|cpu||adapter|20260131T235959.999|x":       "web-cpu-1 rated=1 price=0.05 cost=",      // a millisecond before: the old one
		"b|acme|web|cpu|large|adapter|20260115T000000.000|x":  "web-cpu-large-1 rated=1 price=0.2 cost=", // late window of January after the 10 Feb change
		"b|acme|web|cpu|large|adapter|20260212T090000.000|x":  "web-cpu-large-2 rated=1 price=0.25 cost=",
		"b|acme|web|ram||adapter|20260120T000000.000|x":       " rated=0 price=0 cost=NULL cur= status=unpriced", // the gap starts: half-open end
		"b|acme|web|ram||adapter|20260119T235959.000|x":       "web-ram-1 rated=1 price=0.01 cost=",
		"b|acme|web|ram||adapter|20260205T000000.000|x":       "web-ram-2 rated=1 price=0.02 cost=",
		"b|acme|db|disk||adapter|20260115T000000.000|x":       "db-disk-2 rated=1 price=0.2 cost=", // two overlapping periods: the latest valid_from
		"b|acme|db|disk||adapter|20260110T120000.000|x":       "db-disk-1 rated=1 price=0.1 cost=",
		"b|acme|other|cpu|odd|adapter|20260315T100000.000|x":  "any-cpu-1 rated=1 price=0.03 cost=",     // level 4, another currency
		"b|acme|other|ram|gold|adapter|20260315T100000.000|x": "any-ram-gold-1 rated=1 price=0.5 cost=", // level 3
		"b|acme|other|gpu||adapter|20260315T100000.000|x":     " rated=0 price=0 cost=NULL cur= status=unpriced",
		"b|acme|web|cpu||otel|20260201T000000.000|x":          " rated=0 price=0 cost=0 cur= status=showback_only",
		"b|zero-t|web|cpu||adapter|20260201T000000.000|x":     " rated=0 price=0 cost=0 cur= status=showback_only",
		"b|acme|web|cpu||charge|20260201T000000.000|x":        "charge rated=1 price=1 cost=",
	} {
		found := false
		for _, line := range b {
			if strings.HasPrefix(line, key+" => ") {
				found = true
				if !strings.Contains(line, " => "+want) {
					t.Errorf("%s\n  got  %s\n  want %s...", key, line, want)
				}
			}
		}
		if !found {
			t.Errorf("no rated row %q", key)
		}
	}
}

// A price written just before a usage row applies to it at once: with the dictionary the row stayed unpriced until the next reload
// (a lifetime of 30 to 90 seconds), now there is nothing to wait for.
func TestRating_NewPriceAppliesAtOnce(t *testing.T) {
	_, nw := openPair(t, "fresh")
	ctx := context.Background()
	if err := nw.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "web", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.5, Currency: "EUR", ValidFrom: day(1, 1)}}); err != nil {
		t.Fatal(err)
	}
	r := UsageRecord{RecordID: "fresh-1", Org: "default", Tenant: "acme", Blueprint: "web", ResourceID: "r", Metric: "cpu", Quantity: 4, Unit: "core-hour",
		WindowStart: day(1, 5), WindowEnd: day(1, 5).Add(time.Hour), Source: "adapter"}
	if err := nw.InsertUsage(ctx, []UsageRecord{r}); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, nw, "SELECT concat(price_list_id, ' ', toString(cost)) FROM "+nw.db+".showback_records FINAL WHERE record_id = 'fresh-1'"); got != "p1 2" {
		t.Errorf("a row inserted right after the price: %q, want \"p1 2\"", got)
	}
}

// oldDeriveFilter is the lifecycle filter of release 0.14.0's deriveCandidates (the dictionary lookups), kept here as the reference.
const oldDeriveFilter = `    AND (metric NOT IN ('composition.active', 'composition.created')
         OR dictGet('%[1]s.price_dict', 'price_list_id', (blueprint, metric, ''), toDateTime(wsu)) != ''
         OR dictGet('%[1]s.price_dict', 'price_list_id', ('*', metric, ''), toDateTime(wsu)) != '')`

// referenceCandidates is deriveCandidates with the price lookup of release 0.14.0 in place of the current one.
func referenceCandidates(t *testing.T, s *Store, lo, hi time.Time, grace time.Duration) string {
	t.Helper()
	q := s.deriveCandidates(lo, hi, grace)
	a := strings.Index(q, "  LEFT JOIN\n  (\n    SELECT blueprint AS pb")
	b := strings.Index(q, "  WHERE wsu >=")
	c := strings.Index(q, "    AND (metric NOT IN ('composition.active'")
	if a < 0 || b < a || c < b {
		t.Fatalf("deriveCandidates changed shape: update the reference in pricelookup_test.go\n%s", q)
	}
	// what follows the filter in deriveCandidates: the close of the per-interval select and the per-hour grouping
	d := strings.Index(q, "\n  )\n  GROUP BY")
	if d < c {
		t.Fatalf("deriveCandidates changed shape (the grouping): update the reference in pricelookup_test.go\n%s", q)
	}
	return q[:a] + q[b:c] + fmt.Sprintf(oldDeriveFilter, s.db) + q[d:]
}

// The two lifecycle metrics (composition.active, composition.created) are derived only where a price period covers them. The windows
// the current filter lets through are the ones the dictionary filter did, over compositions that start before, inside and after a price,
// at a gap, at its edges and at a price that starts mid-window.
func TestDerive_LifecycleFilterSameAsTheDictionary(t *testing.T) {
	old, nw := openPair(t, "dfilt")
	ctx := context.Background()
	lookupPrices(t, old)
	lookupPrices(t, nw)
	reloadOld(t, old)
	mk := func(id, bp string, start time.Time, end *time.Time) ResourceRevision {
		return ResourceRevision{Tenant: "acme", CompositionID: "", ResourceID: id, Type: TypeComposition, Blueprint: bp, BlueprintVersion: "0.1.0", Quantity: 1, Unit: "composition",
			StartedAt: start, RevisionStart: start, EndedAt: end}
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 9, 6, 30, 0, 0, time.UTC)
	revs := []ResourceRevision{
		mk("c-web-early", "web", t0.Add(-5*time.Hour), nil),                       // starts before the first price
		mk("c-web-gap", "web", time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), &end), // alive across the gap [3 Jan, 5 Jan) of composition.active
		mk("c-web-edge", "web", time.Date(2026, 1, 4, 23, 59, 59, 0, time.UTC), nil),
		mk("c-db", "db", time.Date(2026, 1, 9, 23, 30, 0, 0, time.UTC), nil),     // only the created fee of '*' (from 10 Jan) can apply
		mk("c-db-late", "db", time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC), nil), // created exactly when the fee starts
		mk("c-other", "other", time.Date(2026, 1, 12, 8, 15, 0, 0, time.UTC), nil),
	}
	for _, st := range []*Store{old, nw} {
		insertRev(t, st, revs...)
		okHeartbeat(t, st, FeedExternal, "acme", time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC))
	}
	lo, hi := t0.Add(-6*time.Hour), time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC)
	dump := func(s *Store, q string) []string {
		rows, err := s.conn.Query(ctx, fmt.Sprintf(`SELECT concat(record_id, ' ', tenant, ' ', blueprint, ' ', resource_id, ' ', metric, ' ', toString(window_start), ' ', toString(round(quantity, 6))) FROM (%s) ORDER BY 1`, q))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var x string
			if err := rows.Scan(&x); err != nil {
				t.Fatal(err)
			}
			out = append(out, x)
		}
		return out
	}
	want := dump(old, referenceCandidates(t, old, lo, hi, time.Minute))
	got := dump(nw, nw.deriveCandidates(lo, hi, time.Minute))
	if len(want) < 100 {
		t.Fatalf("the reference derived only %d windows: the dataset is too small to prove anything", len(want))
	}
	sameDump(t, "lifecycle candidates", want, got)
	// And the filter really filters: some of the compositions' windows are dropped (the gap and the time before a price).
	all := dump(nw, strings.Replace(nw.deriveCandidates(lo, hi, time.Minute), "OR arrayExists(p -> p.1 <= toDateTime(wsu) AND toDateTime(wsu) <= p.2, own)\n         OR arrayExists(p -> p.1 <= toDateTime(wsu) AND toDateTime(wsu) <= p.2, any_bp)", "OR 1", 1))
	if len(all) <= len(got) {
		t.Errorf("the lifecycle filter removed nothing (%d of %d windows): the dataset has no uncovered window", len(got), len(all))
	}
	for _, kind := range []string{"composition.active", "composition.created"} {
		n := 0
		for _, l := range got {
			if strings.Contains(l, " "+kind+" ") {
				n++
			}
		}
		if n == 0 {
			t.Errorf("no %s window passed the filter", kind)
		}
	}
}

// nullJoins is a context whose queries run with join_use_nulls = 1, a setting someone can put in a user's or the server's profile. The
// rating view runs with the settings of whoever inserts, so a miss of one of its LEFT JOINs must not turn into NULL there.
func nullJoins(ctx context.Context) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"join_use_nulls": 1}))
}

// With join_use_nulls = 1 the rated rows are the same: every level, nothing matching, charges, otel, zero-price tenant.
func TestRating_SameAmountsWithJoinUseNulls(t *testing.T) {
	old, nw := openPair(t, "jun")
	for _, st := range []*Store{old, nw} {
		lookupPrices(t, st)
	}
	reloadOld(t, old)
	insertInChunks(t, old, lookupUsage("a"))
	recs := lookupUsage("a")
	for i := 0; i < len(recs); i += 1500 {
		j := min(i+1500, len(recs))
		if err := nw.InsertUsage(nullJoins(context.Background()), recs[i:j]); err != nil {
			t.Fatal(err)
		}
	}
	sameDump(t, "rated rows with join_use_nulls=1", ratedDump(t, old), ratedDump(t, nw))
}

// The same for the lifecycle filter of the derivation.
func TestDerive_LifecycleFilterWithJoinUseNulls(t *testing.T) {
	_, nw := openPair(t, "jund")
	ctx := context.Background()
	lookupPrices(t, nw)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 9, 6, 30, 0, 0, time.UTC)
	mk := func(id, bp string, start time.Time, e *time.Time) ResourceRevision {
		return ResourceRevision{Tenant: "acme", ResourceID: id, Type: TypeComposition, Blueprint: bp, BlueprintVersion: "0.1.0", Quantity: 1, Unit: "composition", StartedAt: start, RevisionStart: start, EndedAt: e}
	}
	insertRev(t, nw, mk("c-web", "web", t0.Add(-5*time.Hour), &end), mk("c-db", "db", time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC), nil), mk("c-other", "other", time.Date(2026, 1, 12, 8, 0, 0, 0, time.UTC), nil))
	okHeartbeat(t, nw, FeedExternal, "acme", time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC))
	lo, hi := t0.Add(-6*time.Hour), time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC)
	rows := func(c context.Context) []string {
		r, err := nw.conn.Query(c, fmt.Sprintf("SELECT concat(record_id, ' ', metric, ' ', toString(window_start)) FROM (%s) ORDER BY 1", nw.deriveCandidates(lo, hi, time.Minute)))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		var out []string
		for r.Next() {
			var x string
			if err := r.Scan(&x); err != nil {
				t.Fatal(err)
			}
			out = append(out, x)
		}
		return out
	}
	plain, nulls := rows(ctx), rows(nullJoins(ctx))
	if len(plain) < 50 {
		t.Fatalf("only %d windows: too small to prove anything", len(plain))
	}
	sameDump(t, "lifecycle candidates with join_use_nulls=1", plain, nulls)
}
