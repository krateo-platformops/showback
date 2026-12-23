package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These tests need a real ClickHouse (>= 24.12: refreshable materialized views). They run when
// SHOWBACK_TEST_CLICKHOUSE is set to its native address (host:port) and are skipped otherwise;
// CI sets it.
func testStore(t *testing.T, name string) *Store {
	t.Helper()
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	db := fmt.Sprintf("mig_%s_%d", name, time.Now().UnixNano())
	st, err := Open(Config{Addr: addr, Database: db, Username: "default"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = st.conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" SYNC")
		_ = st.Close()
	})
	return st
}

// applyLegacy creates the schema as it was before the rename (the DDL of ddl/001-013 at that time).
func applyLegacy(t *testing.T, st *Store) { applyLegacyAs(t, st, "", "") }

// applyLegacyAs is applyLegacy with the old price dictionary reading its source as user/pass:
// on a ClickHouse without a `default` user the credential-less dictionary of a real old estate
// cannot read price_periods until the new start-up recreates it, but a test has to insert rows
// (rated through that dictionary) before it does.
func applyLegacyAs(t *testing.T, st *Store, user, pass string) {
	applySnapshotAs(t, st, "legacy", user, pass)
}

// applySnapshotAs creates the schema of a frozen snapshot, testdata/<dir>: "legacy" is the pre-rename DDL, "pre-composition" the DDL
// of before composition-level showback (migration 017).
func applySnapshotAs(t *testing.T, st *Store, dir, user, pass string) {
	t.Helper()
	ctx := context.Background()
	if err := st.conn.Exec(ctx, "CREATE DATABASE "+st.db); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("testdata/" + dir + "/*.sql")
	sort.Strings(files)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sql := strings.ReplaceAll(string(raw), "{{database}}", st.db)
		if user != "" {
			sql = strings.ReplaceAll(sql, "TABLE 'price_periods'", "TABLE 'price_periods' USER '"+chQuote(user)+"' PASSWORD '"+chQuote(pass)+"'")
		}
		if err := st.conn.Exec(ctx, sql); err != nil {
			t.Fatalf("legacy %s: %v", f, err)
		}
	}
}

// applyReleaseSnapshotAs creates the schema a released binary leaves on a fresh install: testdata/<dir> is that release's ddl/ directory as
// tagged (git show <tag>:ddl/...), rendered with the same tokens the binary renders them with (the raw retention in months, no zero-price
// tenants, the dictionary source credentials). The estate it makes is what an upgrade starts from.
func applyReleaseSnapshotAs(t *testing.T, st *Store, dir, user, pass string, rawMonths int) {
	t.Helper()
	applyReleaseSnapshotZero(t, st, dir, user, pass, rawMonths, nil)
}

// applyReleaseSnapshotZero is applyReleaseSnapshotAs for a release started with the given zero-price tenants.
func applyReleaseSnapshotZero(t *testing.T, st *Store, dir, user, pass string, rawMonths int, zeroTenants []string) {
	t.Helper()
	ctx := context.Background()
	if err := st.conn.Exec(ctx, "CREATE DATABASE "+st.db); err != nil {
		t.Fatal(err)
	}
	zero, err := zeroTenantsLiteral(zeroTenants)
	if err != nil {
		t.Fatal(err)
	}
	auth := ""
	if user != "" {
		auth = " USER '" + chQuote(user) + "' PASSWORD '" + chQuote(pass) + "'"
	}
	files, _ := filepath.Glob("testdata/" + dir + "/*.sql")
	sort.Strings(files)
	if len(files) == 0 {
		t.Fatalf("no snapshot in testdata/%s", dir)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sql := strings.ReplaceAll(string(raw), "{{database}}", st.db)
		sql = strings.ReplaceAll(sql, "{{raw_months}}", strconv.Itoa(rawMonths))
		sql = strings.ReplaceAll(sql, "{{zero_price_tenants}}", zero)
		sql = strings.ReplaceAll(sql, "{{source_auth}}", auth)
		if err := st.conn.Exec(ctx, sql); err != nil {
			t.Fatalf("release snapshot %s: %v", f, err)
		}
	}
}

func exec(t *testing.T, st *Store, q string, args ...any) {
	t.Helper()
	if err := st.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func scalar(t *testing.T, st *Store, q string) string {
	t.Helper()
	rows, err := st.conn.Query(context.Background(), q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("%s: no row", q)
	}
	dest := reflect.New(rows.ColumnTypes()[0].ScanType())
	if err := rows.Scan(dest.Interface()); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	v := dest.Elem()
	for v.Kind() == reflect.Ptr && !v.IsNil() {
		v = v.Elem()
	}
	return fmt.Sprint(v.Interface())
}

// table facts that must be identical before and after (engine, partitioning), plus the sorting key.
func facts(t *testing.T, st *Store, table string) (engine, partition, sorting string) {
	t.Helper()
	q := fmt.Sprintf("SELECT concat(engine, '|', partition_key, '|', sorting_key) FROM system.tables WHERE database='%s' AND name='%s'", st.db, table)
	parts := strings.Split(scalar(t, st, q), "|")
	return parts[0], parts[1], parts[2]
}

var migratedTables = []string{"usage_records", "price_list", "showback_records", "showback_daily", "showback_daily_by_tag"}

// seedLegacy loads a legacy estate: two blueprints priced the same for cpu, one metric priced
// by one blueprint only, usage rated by the legacy materialized view.
func seedLegacy(t *testing.T, st *Store) {
	t.Helper()
	d := st.db
	exec(t, st, fmt.Sprintf(`INSERT INTO %s.price_list (price_list_id, service, metric, unit, unit_price, currency, valid_from, valid_to) VALUES
		('p-a-1','compute','cpu','core-hour',0.05,'EUR','2026-01-01 00:00:00','2026-02-01 00:00:00'),
		('p-a-2','compute','cpu','core-hour',0.06,'EUR','2026-02-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC')),
		('p-b-1','openstack','cpu','core-hour',0.05,'EUR','2026-01-01 00:00:00','2026-02-01 00:00:00'),
		('p-b-2','openstack','cpu','core-hour',0.06,'EUR','2026-02-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC')),
		('p-b-3','openstack','ram','gb-hour',0.01,'EUR','2026-01-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC'))`, d))
	exec(t, st, fmt.Sprintf("SYSTEM RELOAD DICTIONARY %s.price_dict", d))
	var rows []string
	for i := 0; i < 40; i++ {
		bp := []string{"compute", "openstack"}[i%2]
		metric := []string{"cpu", "ram", "gpu"}[i%3] // gpu has no price: stays unrated
		month := 1 + i%3
		rows = append(rows, fmt.Sprintf("('rec-%03d','org','t%d','%s','r%d','%s',%d,'u','2026-%02d-10 10:00:00','2026-%02d-10 11:00:00',{'env':'prod'},'adapter')",
			i, i%4, bp, i, metric, i+1, month, month))
	}
	// A re-delivered record: same record_id twice (ReplacingMergeTree collapses it only at merge).
	const ins = "INSERT INTO %s.usage_records (record_id, org, tenant, service, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES %s"
	exec(t, st, fmt.Sprintf(ins, d, strings.Join(rows, ",")))
	exec(t, st, fmt.Sprintf(ins, d, rows[0]))
	exec(t, st, fmt.Sprintf("SYSTEM REFRESH VIEW %s.mv_showback_daily", d))
	exec(t, st, fmt.Sprintf("SYSTEM WAIT VIEW %s.mv_showback_daily", d))
	exec(t, st, fmt.Sprintf("SYSTEM REFRESH VIEW %s.mv_showback_daily_by_tag", d))
	exec(t, st, fmt.Sprintf("SYSTEM WAIT VIEW %s.mv_showback_daily_by_tag", d))
}

// logical rows: FINAL on the ReplacingMergeTree tables (a re-delivered record_id is one record,
// and is collapsed when the copy writes both versions into one block).
func fin(table string) string {
	if strings.HasPrefix(table, "showback_daily") {
		return ""
	}
	return " FINAL"
}

func ids(t *testing.T, st *Store, table string) string {
	return scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupArray(record_id)), ',') FROM %s.%s%s", st.db, table, fin(table)))
}

// uuids lists the tables that hold data; the price dictionary is excluded because it is
// CREATE OR REPLACEd at every start by design (it holds no data, only the source credentials).
func uuids(t *testing.T, st *Store) string {
	return scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupArray(concat(name, ':', toString(uuid)))), ',') FROM system.tables WHERE database='%s' AND engine != 'Dictionary'", st.db))
}

func TestMigrate_EstateWithRows(t *testing.T) {
	st := testStore(t, "rows")
	ctx := context.Background()
	applyLegacy(t, st)
	seedLegacy(t, st)

	// A partial staging copy left by an interrupted earlier run must not matter.
	exec(t, st, fmt.Sprintf("CREATE TABLE %s.usage_records%s (record_id String) ENGINE = MergeTree ORDER BY record_id", st.db, stageSuffix))

	before := map[string]string{}
	for _, tb := range []string{"usage_records", "showback_records", "showback_daily", "showback_daily_by_tag"} {
		before[tb] = scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.%s%s", st.db, tb, fin(tb)))
	}
	idsUsage, idsShow := ids(t, st, "usage_records"), ids(t, st, "showback_records")
	if before["usage_records"] != "40" || before["showback_records"] == "0" || before["showback_daily"] == "0" {
		t.Fatalf("seed did not land: %v", before)
	}
	prices := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.price_list FINAL", st.db))
	if prices != "5" {
		t.Fatalf("seed prices: %s", prices)
	}
	type fact struct{ e, p string }
	oldFacts := map[string]fact{}
	for _, tb := range migratedTables {
		e, p, _ := facts(t, st, tb)
		oldFacts[tb] = fact{e, p}
	}
	costBefore := scalar(t, st, fmt.Sprintf("SELECT toString(round(sum(cost),6)) FROM %s.showback_daily", st.db))
	unratedBefore := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.showback_unrated", st.db))

	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	for _, tb := range migratedTables {
		if scalar(t, st, fmt.Sprintf("SELECT count() FROM system.columns WHERE database='%s' AND table='%s' AND name='service'", st.db, tb)) != "0" {
			t.Errorf("%s still has service", tb)
		}
		e, p, sk := facts(t, st, tb)
		if e != oldFacts[tb].e || p != oldFacts[tb].p {
			t.Errorf("%s engine/partition changed: %s|%s -> %s|%s", tb, oldFacts[tb].e, oldFacts[tb].p, e, p)
		}
		if !strings.Contains(sk, "blueprint") {
			t.Errorf("%s sorting key %q lacks blueprint", tb, sk)
		}
		if tb == "price_list" && sk != "blueprint, metric, class, valid_from" {
			t.Errorf("price_list sorting key %q", sk)
		}
		if scalar(t, st, fmt.Sprintf("SELECT count() FROM system.tables WHERE database='%s' AND name='%s%s'", st.db, tb, stageSuffix)) != "0" {
			t.Errorf("%s: staging table left behind", tb)
		}
	}
	for tb, n := range before {
		if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.%s%s", st.db, tb, fin(tb))); got != n {
			t.Errorf("%s: %s rows before, %s after", tb, n, got)
		}
	}
	if got := ids(t, st, "usage_records"); got != idsUsage {
		t.Error("usage_records record_ids changed")
	}
	if got := ids(t, st, "showback_records"); got != idsShow {
		t.Error("showback_records record_ids changed")
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.price_list FINAL", st.db)); got != "5" {
		t.Errorf("price_list rows: %s", got)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupArray(price_list_id)), ',') FROM %s.price_list FINAL", st.db)); got != "p-a-1,p-a-2,p-b-1,p-b-2,p-b-3" {
		t.Errorf("price rows: %s", got)
	}
	// The blueprint dimension is intact, and the rollups recompute to the same totals.
	if got := scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupUniqArray(blueprint)), ',') FROM %s.usage_records", st.db)); got != "compute,openstack" {
		t.Errorf("blueprints: %s", got)
	}
	exec(t, st, fmt.Sprintf("SYSTEM REFRESH VIEW %s.mv_showback_daily", st.db))
	exec(t, st, fmt.Sprintf("SYSTEM WAIT VIEW %s.mv_showback_daily", st.db))
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(round(sum(cost),6)) FROM %s.showback_daily", st.db)); got != costBefore {
		t.Errorf("rollup cost %s, before %s", got, costBefore)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.showback_unrated", st.db)); got != unratedBefore {
		t.Errorf("unrated %s, before %s", got, unratedBefore)
	}
	// Rows rated before the migration get their status from `rated`.
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(countIf(rating_status = 'rated' AND rated = 1)) || ' ' || toString(countIf(rating_status = 'unpriced' AND rated = 0)) || ' ' || toString(count()) FROM %s.showback_records FINAL", st.db)); !strings.HasSuffix(got, " 40") || strings.HasPrefix(got, "0 ") {
		t.Errorf("rating_status of migrated rows: %s", got)
	}
	// New usage rates through the recreated materialized view.
	if err := st.InsertUsage(ctx, []UsageRecord{{RecordID: "new-1", Org: "org", Tenant: "t0", Blueprint: "openstack", ResourceID: "x", Metric: "ram", Quantity: 10, Unit: "u",
		WindowStart: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), WindowEnd: time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(cost) FROM %s.showback_records WHERE record_id='new-1'", st.db)); got != "0.1" {
		t.Errorf("new usage cost %s", got)
	}

	// Second run: a no-op (no table is rebuilt: every table keeps its UUID).
	// A refreshable view that has just been created is still on its first refresh, which swaps its target table: wait for it.
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	u1, idsNow := uuids(t, st), ids(t, st, "usage_records")
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if u2 := uuids(t, st); u2 != u1 {
		t.Errorf("second run changed tables:\n%s\n%s", u1, u2)
	}
	if got := ids(t, st, "usage_records"); got != idsNow {
		t.Error("record_ids changed on the second run")
	}
}

func TestMigrate_EmptyEstates(t *testing.T) {
	ctx := context.Background()
	t.Run("new", func(t *testing.T) {
		st := testStore(t, "new")
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, tb := range migratedTables {
			if scalar(t, st, fmt.Sprintf("SELECT count() FROM system.columns WHERE database='%s' AND table='%s' AND name='service'", st.db, tb)) != "0" {
				t.Errorf("%s has service on a new estate", tb)
			}
		}
		if err := st.RefreshRollups(ctx); err != nil {
			t.Fatal(err)
		}
		u1 := uuids(t, st)
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if uuids(t, st) != u1 {
			t.Error("second run changed tables")
		}
	})
	t.Run("legacy-empty", func(t *testing.T) {
		st := testStore(t, "legacyempty")
		applyLegacy(t, st)
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		_, _, sk := facts(t, st, "usage_records")
		if !strings.Contains(sk, "blueprint") {
			t.Errorf("sorting key %q", sk)
		}
		if scalar(t, st, fmt.Sprintf("SELECT count() FROM %s.usage_records", st.db)) != "0" {
			t.Error("rows appeared")
		}
	})
}

// A new estate rates usage by (blueprint, metric): the same metric under a blueprint that has
// no price is unrated.
func TestRating_ByBlueprintAndMetric(t *testing.T) {
	st := testStore(t, "rating")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "openstack", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	ws := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	var recs []UsageRecord
	for i, bp := range []string{"openstack", "compute"} {
		r := UsageRecord{Org: "o", Tenant: "t", Blueprint: bp, ResourceID: fmt.Sprintf("r%d", i), Metric: "cpu", Quantity: 100, Unit: "core-hour", WindowStart: ws, WindowEnd: ws.Add(time.Hour)}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshRollups(ctx); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, st, fmt.Sprintf("SELECT toString(countIf(rated = 1)) || ' ' || toString(round(sumIf(cost, rated = 1), 6)) FROM %s.showback_records FINAL", st.db)); got != "1 5" {
		t.Errorf("only the priced blueprint rates: %s", got)
	}
	rows, err := st.QueryShowback(ctx, QueryParams{Blueprint: "openstack", Granularity: "daily"})
	if err != nil || len(rows) != 1 || rows[0].Blueprint != "openstack" || rows[0].Cost != 5 {
		t.Errorf("blueprint filter: %v %+v", err, rows)
	}
	prices, err := st.ListPrices(ctx)
	if err != nil || len(prices) != 1 || prices[0].Blueprint != "openstack" {
		t.Errorf("prices: %v %+v", err, prices)
	}
}

// Usage measured inside the child (source 'otel') is showback only: never priced, still listed.
func TestRating_OtelIsShowbackOnly(t *testing.T) {
	st := testStore(t, "otel")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "openstack", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, ValidFrom: from}}); err != nil {
		t.Fatal(err)
	}
	ws := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	mk := func(src, res, metric string) UsageRecord {
		r := UsageRecord{Org: "o", Tenant: "t", Blueprint: "openstack", ResourceID: res, Metric: metric, Quantity: 100, Unit: "core-hour",
			WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: src}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Same blueprint and metric: one adapter row, one otel row; plus an adapter row with no price.
	recs := []UsageRecord{mk("adapter", "a", "cpu"), mk("otel", "b", "cpu"), mk("adapter", "c", "gpu")}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		row := func(res string) string {
			return scalar(t, st, fmt.Sprintf("SELECT concat(toString(rated), '|', rating_status, '|', ifNull(toString(cost), 'NULL'), '|', price_list_id, '|', toString(unit_price), '|', toString(quantity)) FROM %s.showback_records FINAL WHERE resource_id = '%s'", st.db, res))
		}
		if got := row("a"); got != "1|rated|5|p1|0.05|100" {
			t.Errorf("%s: adapter row: %s", when, got)
		}
		if got := row("b"); got != "0|showback_only|0||0|100" {
			t.Errorf("%s: otel row must not be priced and keeps its quantity: %s", when, got)
		}
		if got := row("c"); got != "0|unpriced|NULL||0|100" {
			t.Errorf("%s: an unpriced adapter row is a tariff gap with NULL cost: %s", when, got)
		}
		// The dead-letter view lists the tariff gap, not the showback-only row.
		if got := scalar(t, st, fmt.Sprintf("SELECT arrayStringConcat(arraySort(groupArray(resource_id)), ',') FROM %s.showback_unrated", st.db)); got != "c" {
			t.Errorf("%s: showback_unrated lists %q, want only the tariff gap c", when, got)
		}
		if err := st.RefreshRollups(ctx); err != nil {
			t.Fatal(err)
		}
		// The rollup keeps the otel quantity (cost 0) next to the priced adapter row.
		if got := scalar(t, st, fmt.Sprintf("SELECT toString(sum(quantity)) || ' ' || toString(sum(cost)) FROM %s.showback_daily", st.db)); got != "200 5" {
			t.Errorf("%s: rollup quantity/cost %s, want 200 5 (otel quantity listed, never priced)", when, got)
		}
	}
	check("first rating")
	// Re-rating the window (price history unchanged) keeps the behaviour.
	if err := st.Rerate(ctx, ws.Add(-time.Hour), ws.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	check("after rerate")
	// A retroactive price correction re-prices the adapter row, never the otel one.
	if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p2", Blueprint: "openstack", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.5, ValidFrom: ws.Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Rerate(ctx, ws.Add(-time.Hour), ws.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	q := func(res string) string {
		return scalar(t, st, fmt.Sprintf("SELECT concat(rating_status, '|', toString(cost), '|', price_list_id) FROM %s.showback_records FINAL WHERE resource_id = '%s'", st.db, res))
	}
	if got := q("a"); got != "rated|50|p2" {
		t.Errorf("adapter row after the price correction: %s", got)
	}
	if got := q("b"); got != "showback_only|0|" {
		t.Errorf("otel row after the price correction: %s", got)
	}
}
