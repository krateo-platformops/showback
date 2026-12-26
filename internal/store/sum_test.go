package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"
)

func usage(id, tenant, metric, source, unit string, q float64, ws time.Time) UsageRecord {
	r := UsageRecord{RecordID: id, Org: "o", Tenant: tenant, Blueprint: "b", ResourceID: id, Metric: metric, Quantity: q, Unit: unit,
		WindowStart: ws, WindowEnd: ws.Add(time.Hour), Source: source}
	return r
}

// The sum is exact over the deduplicated records, whatever the price list says: unpriced usage
// counts, a re-delivered window counts once, the range is [from, to) on the window start.
func TestUsageSum_Exact(t *testing.T) {
	st := testStore(t, "sum")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	d := func(day, hour int) time.Time { return time.Date(2026, 3, day, hour, 0, 0, 0, time.UTC) }
	// No price list at all: every record is unpriced.
	recs := []UsageRecord{
		usage("a1", "acme", "llm_cost_usd", "gateway", "usd", 0.25, d(1, 0)),
		usage("a2", "acme", "llm_cost_usd", "gateway", "usd", 0.5, d(1, 1)),
		usage("a3", "acme", "llm_cost_usd", "gateway", "usd", 1.25, d(1, 23)),
		usage("a4", "acme", "llm_cost_usd", "gateway", "usd", 4, d(2, 0)),                   // at `to`: excluded
		usage("a0", "acme", "llm_cost_usd", "gateway", "usd", 8, d(1, 0).Add(-time.Second)), // before `from`: excluded
		usage("o1", "acme", "llm_cost_usd", "other", "usd", 16, d(1, 5)),                    // another source
		usage("m1", "acme", "tokens", "gateway", "tokens", 32, d(1, 5)),                     // another metric
		usage("t1", "globex", "llm_cost_usd", "gateway", "usd", 64, d(1, 5)),                // another tenant
	}
	for i := range recs {
		if err := recs[i].Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	// The same window delivered again, in a later insert: it must count once. A changed quantity
	// replaces the first version (the newest wins), as the table dedups.
	again := []UsageRecord{recs[1], usage("a3", "acme", "llm_cost_usd", "gateway", "usd", 1.5, d(1, 23))}
	again[0].RecordID = "a2"
	time.Sleep(10 * time.Millisecond)
	if err := st.InsertUsage(ctx, again); err != nil {
		t.Fatal(err)
	}
	from, to := d(1, 0), d(2, 0)
	got, err := st.UsageSum(ctx, SumParams{Tenant: "acme", Metric: "llm_cost_usd", Source: "gateway", From: from, To: to})
	if err != nil {
		t.Fatal(err)
	}
	// 0.25 + 0.5 (once) + 1.5 (newest version of a3)
	if got.Quantity != 2.25 || got.Records != 3 || got.Unit != "usd" {
		t.Errorf("sum %+v", got)
	}
	if got.Tenant != "acme" || got.Metric != "llm_cost_usd" || got.Source != "gateway" || !got.From.Equal(from) || !got.To.Equal(to) {
		t.Errorf("echo %+v", got)
	}
	// Without a source filter every source counts.
	all, err := st.UsageSum(ctx, SumParams{Tenant: "acme", Metric: "llm_cost_usd", From: from, To: to})
	if err != nil || all.Quantity != 18.25 || all.Records != 4 {
		t.Errorf("all sources: %v %+v", err, all)
	}
	// Nothing in range: zero, no unit.
	none, err := st.UsageSum(ctx, SumParams{Tenant: "nobody", Metric: "llm_cost_usd", From: from, To: to})
	if err != nil || none.Quantity != 0 || none.Records != 0 || none.Unit != "" {
		t.Errorf("empty: %v %+v", err, none)
	}
	// Bound values, never SQL: a quote is just a tenant that matches nothing.
	inj, err := st.UsageSum(ctx, SumParams{Tenant: "acme' OR '1'='1", Metric: "llm_cost_usd", From: from, To: to})
	if err != nil || inj.Records != 0 {
		t.Errorf("injection: %v %+v", err, inj)
	}
	// Different units in one range have no single total.
	mixed := usage("u2", "acme", "llm_cost_usd", "gateway", "eur", 1, d(1, 7))
	_ = mixed.Validate()
	if err := st.InsertUsage(ctx, []UsageRecord{mixed}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UsageSum(ctx, SumParams{Tenant: "acme", Metric: "llm_cost_usd", Source: "gateway", From: from, To: to}); !errors.Is(err, ErrMixedUnits) {
		t.Errorf("mixed units: %v", err)
	}
	// Millisecond precision of the range is honoured.
	ms := usage("ms1", "ms", "llm_cost_usd", "gateway", "usd", 1, time.Date(2026, 3, 1, 0, 0, 0, 500_000_000, time.UTC))
	_ = ms.Validate()
	if err := st.InsertUsage(ctx, []UsageRecord{ms}); err != nil {
		t.Fatal(err)
	}
	in, _ := st.UsageSum(ctx, SumParams{Tenant: "ms", Metric: "llm_cost_usd", From: time.Date(2026, 3, 1, 0, 0, 0, 500_000_000, time.UTC), To: time.Date(2026, 3, 1, 0, 0, 1, 0, time.UTC)})
	out, _ := st.UsageSum(ctx, SumParams{Tenant: "ms", Metric: "llm_cost_usd", From: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 3, 1, 0, 0, 0, 500_000_000, time.UTC)})
	if in.Records != 1 || out.Records != 0 {
		t.Errorf("ms precision: in=%d out=%d", in.Records, out.Records)
	}
}

// openAs opens a Store on the shared test ClickHouse as the given user.
func openAs(t *testing.T, db, user, pass string) *Store {
	t.Helper()
	st, err := Open(Config{Addr: os.Getenv("SHOWBACK_TEST_CLICKHOUSE"), Database: db, Username: user, Password: pass, RawMonths: 13}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// openAsSamples is openAs with the one-minute usage samples on (SAMPLES_RETENTION_DAYS = days).
func openAsSamples(t *testing.T, db, user, pass string, days int) *Store {
	t.Helper()
	st, err := Open(Config{Addr: os.Getenv("SHOWBACK_TEST_CLICKHOUSE"), Database: db, Username: user, Password: pass, RawMonths: 13, SamplesDays: days}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// exerciseSamples is everything showback does with the usage samples ON, as the application user: the sample tables and their retention
// TTL (the start-up migration, already run by the caller with SamplesDays > 0), POST /v1/samples (InsertSamples, HasSamples), the reads
// of GET /v1/utilization over the minutes and over the hourly rollup, the rollup loop (INSERT ... SELECT over usage_samples_1m FINAL), the
// retention setting changed and switched off (MODIFY TTL, REMOVE TTL), and the proof that a sample is never rated (the rating views and
// the billing tables are what they were). A missing privilege fails here with ClickHouse's own "Not enough privileges" text, which names it.
func exerciseSamples(t *testing.T, app *Store, db string) {
	t.Helper()
	ctx := context.Background()
	if !app.SamplesEnabled() {
		t.Fatal("samples are not on")
	}
	ttl := func(want string) {
		t.Helper()
		q, ok, err := app.createQuery(ctx, "usage_samples_1m")
		if err != nil || !ok {
			t.Fatalf("read the sample table: %v %v", ok, err)
		}
		m := ttlDays.FindStringSubmatch(q)
		switch {
		case want == "" && m != nil, want != "" && (m == nil || m[1] != want):
			t.Fatalf("retention TTL of usage_samples_1m is %v, want %q days: %s", m, want, q)
		}
	}
	ttl("30") // set by the start-up migration (ALTER MODIFY TTL)
	// Recent, so the 30-day retention TTL keeps the rows: three whole hours ago, the last closed hours.
	m0 := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	var rows []Sample
	for i := 0; i < 90; i++ {
		rows = append(rows, smp("compute", "sampler", "", "compute.cpu", "core", float64(i%10+1), m0.Add(time.Duration(i)*time.Minute)))
	}
	rows = append(rows, smp("compute", "sampler", "c1", "compute.cpu", "core", 2, m0), smp("compute", "sampler", "c1", "compute.memory", "GiB", 4, m0))
	if err := app.InsertSamples(ctx, rows); err != nil {
		t.Fatalf("insert samples (POST /v1/samples): %v", err)
	}
	if err := app.InsertSamples(ctx, rows[:1]); err != nil { // a re-post of a minute
		t.Fatalf("re-post a sample: %v", err)
	}
	if has, err := app.HasSamples(ctx, "sampler", m0, m0.Add(time.Hour)); err != nil || !has {
		t.Fatalf("has samples: %v %v", has, err)
	}
	win := UtilParams{Tenant: "sampler", From: m0, To: m0.Add(90 * time.Minute), Bucket: time.Minute, Series: true, Samples: true}
	got, err := app.Utilization(ctx, win)
	if err != nil || len(got) != 1 || got[0].Windows != 90 || len(got[0].Series) != 90 {
		t.Fatalf("utilization over the minutes: %v %+v", err, got)
	}
	win.ByComposition = true
	if byc, err := app.Utilization(ctx, win); err != nil || len(byc) != 2 {
		t.Fatalf("utilization by composition over the minutes: %v %+v", err, byc)
	}
	n, err := app.RollupSamples(ctx, m0.Add(3*time.Hour)) // hours 10 and 11 are closed
	if err != nil || n != 3 {
		t.Fatalf("rollup of the closed hours (INSERT ... SELECT FINAL): rolled %d, %v", n, err)
	}
	if _, err := app.RollupSamples(ctx, m0.Add(3*time.Hour)); err != nil { // idempotent
		t.Fatalf("rollup again: %v", err)
	}
	hourly, err := app.UtilizationRollup(ctx, UtilParams{Tenant: "sampler", From: m0, To: m0.Add(3 * time.Hour), Bucket: time.Hour, Series: true, Samples: true})
	if err != nil || len(hourly) != 1 || hourly[0].Windows != 90 || hourly[0].Peak != 10 {
		t.Fatalf("utilization over the hourly rollup: %v %+v", err, hourly)
	}
	if n := scalar(t, app, "SELECT count() FROM "+db+".usage_samples_1h FINAL WHERE tenant = 'sampler' AND composition_id = ''"); n != "2" {
		t.Errorf("hourly rows: %s, want 2", n)
	}
	// The retention setting: changed, then off. Off removes the TTL (nothing is dropped); it must not fail for want of a privilege.
	app.samplesDays = 7
	if err := app.applySamplesTTL(ctx); err != nil {
		t.Fatalf("retention changed to 7 days (MODIFY TTL): %v", err)
	}
	ttl("7")
	app.samplesDays = 0
	if err := app.applySamplesTTL(ctx); err != nil {
		t.Fatalf("retention switched off (REMOVE TTL): %v", err)
	}
	ttl("")
	app.samplesDays = 30
	if err := app.applySamplesTTL(ctx); err != nil {
		t.Fatalf("retention back on (MODIFY TTL): %v", err)
	}
	ttl("30")
	// A start with the same setting changes nothing, and a start with samples on again migrates cleanly over the sample tables.
	if err := app.Migrate(ctx); err != nil {
		t.Fatalf("migrate again with samples on: %v", err)
	}
	ttl("30")
	// A sample is never rated: no billing row came from the samples, and the rating views over the billing tables answer as before.
	for _, tbl := range []string{"showback_unrated"} {
		if n := scalar(t, app, "SELECT count() FROM "+db+"."+tbl+" WHERE tenant = 'sampler'"); n != "0" {
			t.Errorf("%s holds %s rows made from samples", tbl, n)
		}
	}
	if n := scalar(t, app, "SELECT count() FROM "+db+".showback_rated WHERE tenant = 'sampler'"); n != "0" {
		t.Errorf("showback_rated holds %s rows made from samples", n)
	}
}

// TestGrants_Lifecycle runs everything showback does against a ClickHouse that has no `default`
// user, as the one application user whose only privileges are hack/clickhouse/grants.sql: a first
// start (create database, tables, views), a start on a pre-rename estate (014), usage
// ingest through the rating chain (the price_periods lookup), price upsert, every read, the
// raw sum, rerate (OPTIMIZE) and the rollup refresh. hack/clickhouse/prove-grants.sh runs it once
// with the full grants (must pass) and once per privilege with that one removed (must fail).
//
// Environment: SHOWBACK_TEST_CLICKHOUSE, SHOWBACK_TEST_APP_USER / _PASSWORD, and
// SHOWBACK_TEST_ADMIN_USER / _PASSWORD (to seed a legacy estate and drop the database).
func TestGrants_Lifecycle(t *testing.T) {
	addr, appU := os.Getenv("SHOWBACK_TEST_CLICKHOUSE"), os.Getenv("SHOWBACK_TEST_APP_USER")
	if addr == "" || appU == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE / SHOWBACK_TEST_APP_USER not set")
	}
	appP := os.Getenv("SHOWBACK_TEST_APP_PASSWORD")
	adminU, adminP := os.Getenv("SHOWBACK_TEST_ADMIN_USER"), os.Getenv("SHOWBACK_TEST_ADMIN_PASSWORD")
	const db = "showback" // the grants are scoped to this database
	ctx := context.Background()
	admin := openAs(t, db, adminU, adminP)
	dropDB := func() {
		if err := admin.conn.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" SYNC"); err != nil {
			t.Fatal(err)
		}
	}
	dropDB()
	t.Cleanup(func() { _ = admin.conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" SYNC") })

	exercise := func(t *testing.T, st *Store) {
		t.Helper()
		from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := st.UpsertPrices(ctx, []PriceEntry{{PriceListID: "p1", Blueprint: "b", Metric: "cpu", Unit: "core-hour", UnitPrice: 0.05, ValidFrom: from}}); err != nil {
			t.Fatalf("upsert prices: %v", err)
		}
		ws := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
		priced := usage("g1", "acme", "cpu", "adapter", "core-hour", 100, ws)
		unpriced := usage("g2", "acme", "llm_cost_usd", "gateway", "usd", 0.75, ws)
		for _, r := range []*UsageRecord{&priced, &unpriced} {
			if err := r.Validate(); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.InsertUsage(ctx, []UsageRecord{priced, unpriced}); err != nil {
			t.Fatalf("insert usage (rating chain): %v", err)
		}
		if err := st.Rerate(ctx, from, from.AddDate(0, 6, 0)); err != nil {
			t.Fatalf("rerate (optimize, rollup refresh): %v", err)
		}
		rows, err := st.QueryShowback(ctx, QueryParams{Tenant: "acme", Granularity: "daily"})
		if err != nil {
			t.Fatal(err)
		}
		var cost float64
		for _, r := range rows {
			cost += r.Cost
		}
		if cost != 5 {
			t.Errorf("the usage was not priced as the application user: cost %v rows %+v", cost, rows)
		}
		if _, err := st.ListPrices(ctx); err != nil {
			t.Fatal(err)
		}
		// The repair's two statements, as the application user. A row without a rating is made by the administrator: only the rating is removed.
		of := " WHERE record_id = '" + priced.RecordID + "'"
		if err := admin.conn.Exec(ctx, "DELETE FROM "+db+".showback_records"+of+" SETTINGS mutations_sync = 1"); err != nil {
			t.Fatalf("remove the rating: %v", err)
		}
		missing, n, err := st.MissingRatings(ctx, time.Time{}, time.Now().UTC().Add(time.Second), 100)
		if err != nil || n < 1 {
			t.Fatalf("missing ratings: %d %v %v", n, missing, err)
		}
		if _, err := st.PriceMark(ctx); err != nil {
			t.Fatalf("price mark: %v", err)
		}
		if _, _, err := st.UnpricedNowPriced(ctx, 10); err != nil {
			t.Fatalf("unpriced now priced: %v", err)
		}
		if err := st.RateAgain(ctx, missing); err != nil {
			t.Fatalf("rate again: %v", err)
		}
		if got := scalar(t, st, "SELECT toString(sum(cost)) FROM "+db+".showback_records FINAL"+of); got != "5" {
			t.Errorf("the repaired row: cost %s", got)
		}
		sum, err := st.UsageSum(ctx, SumParams{Tenant: "acme", Metric: "llm_cost_usd", From: from, To: from.AddDate(0, 1, 0)})
		if err != nil || sum.Quantity != 0.75 || sum.Records != 1 {
			t.Errorf("sum: %v %+v", err, sum)
		}
		// The composition ledger: revisions, observed rows, heartbeats, the open read and the unattributed view.
		rev := ResourceRevision{Tenant: "acme", CompositionID: "c1", ResourceID: "r1", Type: TypeManagedResource, Blueprint: "b", Metric: "repo.count", Quantity: 1, Unit: "repo", StartedAt: ws, RevisionStart: ws}
		if err := rev.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertRevisions(ctx, []ResourceRevision{rev}, SourceLedgerReader); err != nil {
			t.Fatalf("insert revisions: %v", err)
		}
		if open, err := st.OpenRevisions(ctx, "acme"); err != nil || len(open) != 1 {
			t.Fatalf("open revisions: %v %v", err, open)
		}
		if err := st.InsertObserved(ctx, []Observed{{Feed: FeedExternal, Tenant: "acme", Metric: "repo.count", WindowStart: ws, WindowEnd: ws.Add(time.Hour), Quantity: 1, Unit: "repo"}}, SourceLedgerReader); err != nil {
			t.Fatalf("insert observed: %v", err)
		}
		if err := st.RecordHeartbeat(ctx, Heartbeat{Feed: FeedExternal, Tenant: "acme", ObservedAt: ws.Add(2 * time.Hour), Status: HeartbeatOK}); err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
		if n := scalar(t, st, "SELECT count() FROM "+db+".unattributed"); n != "1" {
			t.Errorf("unattributed view rows: %s", n)
		}
		// The derivation and the remeter (INSERT ... SELECT over the ledger, the price lookup, rerate) and the checker's read.
		if _, err := st.Derive(ctx, DeriveParams{From: ws, To: ws.Add(2 * time.Hour), Grace: time.Minute}); err != nil {
			t.Fatalf("derive: %v", err)
		}
		if _, err := st.Remeter(ctx, ws, ws.Add(2*time.Hour)); err != nil {
			t.Fatalf("remeter: %v", err)
		}
		if _, err := st.Unattributed(ctx, ws.Add(-time.Hour), ws.Add(time.Hour)); err != nil {
			t.Fatalf("unattributed: %v", err)
		}
		if n := scalar(t, st, "SELECT count() FROM "+db+".usage_records FINAL WHERE source = 'ledger'"); n != "1" {
			t.Errorf("the hour the resource was alive was not derived: %s", n)
		}
	}

	t.Run("first start", func(t *testing.T) {
		app := openAs(t, db, appU, appP)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate again (idempotent): %v", err)
		}
		exercise(t, app)
	})

	t.Run("pre-rename estate", func(t *testing.T) {
		dropDB()
		applyLegacyAs(t, admin, adminU, adminP)
		exec(t, admin, fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, service, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES
			('old1','o','legacy','compute','r1','cpu',1,'u','2026-01-10 10:00:00','2026-01-10 11:00:00',{},'adapter')`, db))
		exec(t, admin, fmt.Sprintf(`INSERT INTO %s.price_list (price_list_id, service, metric, unit, unit_price, currency, valid_from, valid_to) VALUES
			('p0','compute','cpu','u',1,'EUR','2026-01-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC'))`, db))
		app := openAs(t, db, appU, appP)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate a pre-rename estate (014: copy, EXCHANGE, drop): %v", err)
		}
		if n := scalar(t, admin, "SELECT count() FROM "+db+".usage_records FINAL WHERE blueprint = 'compute'"); n != "1" {
			t.Errorf("the legacy row did not survive: %s", n)
		}
		exercise(t, app)
	})

	t.Run("pre-composition estate", func(t *testing.T) {
		dropDB()
		applySnapshotAs(t, admin, "pre-composition", adminU, adminP)
		exec(t, admin, fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES
			('old2','o','legacy','compute','r1','cpu',1,'u','2026-01-10 10:00:00','2026-01-10 11:00:00',{},'adapter')`, db))
		exec(t, admin, fmt.Sprintf(`INSERT INTO %s.price_list (price_list_id, blueprint, metric, unit, unit_price, currency, valid_from, valid_to) VALUES
			('p0','compute','cpu','u',1,'EUR','2026-01-01 00:00:00', toDateTime('2106-02-07 06:28:15','UTC'))`, db))
		app := openAs(t, db, appU, appP)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate a pre-composition estate (017: ALTER ADD COLUMN, price_list rebuild, rating view): %v", err)
		}
		if n := scalar(t, admin, "SELECT count() FROM "+db+".usage_records FINAL WHERE blueprint = 'compute'"); n != "1" {
			t.Errorf("the old row did not survive: %s", n)
		}
		exercise(t, app)
	})

	// The estate the PREVIOUS RELEASE left, in place, upgraded by the new binary as the one application user: every migration since then
	// (the observed-pieces rebuild with MODIFY ORDER BY, the in-place swap of the rating view, new columns, the sample tables, raw TTL)
	// runs with only the privileges of grants.sql. A fresh install and the older snapshots above do not reach them.
	t.Run("estate of release 0.12.9", func(t *testing.T) {
		dropDB()
		applyReleaseSnapshotAs(t, admin, "release-0.12.9", adminU, adminP, 13)
		exec(t, admin, fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES
			('rel1','o','legacy','compute','r1','cpu',1,'u','2026-01-10 10:00:00','2026-01-10 11:00:00',{},'adapter')`, db))
		exec(t, admin, fmt.Sprintf(`INSERT INTO %s.usage_observed (feed, tenant, metric, window_start, window_end, quantity, unit, source) VALUES
			('external','legacy','repo.count','2026-01-10 10:00:00','2026-01-10 11:00:00',1,'repo','ledger-reader')`, db))
		app := openAs(t, db, appU, appP)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate the estate of 0.12.9 as the application user: %v", err)
		}
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate it again: %v", err)
		}
		if n := scalar(t, admin, "SELECT count() FROM "+db+".usage_records FINAL WHERE tenant = 'legacy'"); n != "1" {
			t.Errorf("the old usage row did not survive: %s", n)
		}
		if n := scalar(t, admin, "SELECT count() FROM "+db+".usage_observed WHERE tenant = 'legacy'"); n != "1" {
			t.Errorf("the old observed row did not survive: %s", n)
		}
		exec(t, admin, "TRUNCATE TABLE "+db+".usage_observed") // exercise counts the unattributed rows it creates itself
		exercise(t, app)
		// The lease-epoch fence (023) as the application user too: pieces of two tenures in one window go through the insert-time candidates
		// feed and are read through showback_rated, with no privilege beyond grants.sql.
		pieceIn(t, app, "ns/meter", 1780000000, "c1", "fo", 1, 0, 3*time.Minute, ep(4))
		pieceIn(t, app, "ns/meter", 1780000000, "c1", "fn", 1, 2*time.Minute, 5*time.Minute, ep(5))
		if got := scalar(t, app, "SELECT toString(round(sum(quantity), 6)) FROM "+db+".showback_rated WHERE tenant = 'acme' AND metric = 'compute.cpu'"); got != "1" {
			t.Errorf("the fenced window sums to %s, want 1 (0.4 + 0.6)", got)
		}
	})

	// The estate of the previous release, 0.14.0, which still has the price dictionary: the start swaps the rating view to the price_periods
	// lookup and drops the dictionary, as the application user, with no privilege on dictionaries beyond DROP DICTIONARY.
	t.Run("estate of release 0.14.0", func(t *testing.T) {
		dropDB()
		applyReleaseSnapshotAs(t, admin, "release-0.14.0", adminU, adminP, 13)
		exec(t, admin, fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES
			('rel2','o','legacy','compute','r1','cpu',1,'u','2026-01-10 10:00:00','2026-01-10 11:00:00',{},'adapter')`, db))
		app := openAs(t, db, appU, appP)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate the estate of 0.14.0 as the application user: %v", err)
		}
		if n := scalar(t, admin, "SELECT count() FROM system.tables WHERE database = '"+db+"' AND engine = 'Dictionary'"); n != "0" {
			t.Errorf("the price dictionary of 0.14.0 is still there: %s", n)
		}
		if n := scalar(t, admin, "SELECT count() FROM "+db+".usage_records FINAL WHERE tenant = 'legacy'"); n != "1" {
			t.Errorf("the old usage row did not survive: %s", n)
		}
		exercise(t, app)
	})

	t.Run("estate of release 0.14.0 with samples on", func(t *testing.T) {
		dropDB()
		applyReleaseSnapshotAs(t, admin, "release-0.14.0", adminU, adminP, 13)
		app := openAsSamples(t, db, appU, appP, 30)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate the estate of 0.14.0 with samples on: %v", err)
		}
		exercise(t, app)
		exerciseSamples(t, app, db)
	})

	// The same two starts with the one-minute usage samples ON (SAMPLES_RETENTION_DAYS=30): the sample tables and their TTL, writing and reading
	// samples, the hourly rollup and the retention setting, as the application user with exactly grants.sql.
	t.Run("first start with samples on", func(t *testing.T) {
		dropDB()
		app := openAsSamples(t, db, appU, appP, 30)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate with samples on: %v", err)
		}
		exercise(t, app)
		exerciseSamples(t, app, db)
	})

	t.Run("estate of release 0.12.9 with samples on", func(t *testing.T) {
		dropDB()
		applyReleaseSnapshotAs(t, admin, "release-0.12.9", adminU, adminP, 13)
		app := openAsSamples(t, db, appU, appP, 30)
		if err := app.Migrate(ctx); err != nil {
			t.Fatalf("migrate the estate of 0.12.9 with samples on: %v", err)
		}
		exercise(t, app)
		exerciseSamples(t, app, db)
	})
}
