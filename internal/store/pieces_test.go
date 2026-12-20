package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A window sampled by two processes in turn is two disjoint pieces. They are summed everywhere a window is read; a re-post of a
// piece replaces it (never doubles); a single piece that covers the window is the row it always was.
func TestPiecesOfAWindowAreSummed(t *testing.T) {
	st := testStore(t, "pieces")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := w0, w0.Add(5*time.Minute)
	split := ws.Add(2 * time.Minute)
	// Usage: 1 core over the whole window = 0.4 over [0,2m) + 0.6 over [2m,5m) after the handover.
	usage := func(id string, q float64, piece time.Time) UsageRecord {
		r := UsageRecord{RecordID: id, Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: "c1", Metric: "compute.cpu", Quantity: q, Unit: "core",
			CompositionID: "c1", WindowStart: ws, WindowEnd: we, Source: "host-meter"}
		if piece.After(ws) {
			r.PieceStart = &piece
		} else {
			r.PieceEnd = &split
		}
		return r
	}
	for i := 0; i < 2; i++ { // the second round is a re-post of both pieces
		for _, r := range []UsageRecord{usage("piece-a", 0.4, ws), usage("piece-b", 0.6, split)} {
			if err := r.Validate(); err != nil {
				t.Fatal(err)
			}
			if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
				t.Fatal(err)
			}
		}
	}
	obs := func(q float64, piece *time.Time) Observed {
		return Observed{Feed: FeedCompute, Tenant: "acme", Metric: "compute.cpu", WindowStart: ws, WindowEnd: we, Quantity: q, Unit: "core", PieceStart: piece}
	}
	for i := 0; i < 2; i++ {
		if err := st.InsertObserved(ctx, []Observed{obs(0.4, nil), obs(0.6, &split)}, SourceLedgerReader); err != nil {
			t.Fatal(err)
		}
	}
	// Attributed (the usage rows) and observed (the pieces) are each the sum: nothing is unattributed, nothing doubles.
	got := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(groupArray(concat(toString(round(observed, 6)), ':', toString(round(attributed, 6)), ':', toString(round(unattributed, 6)))), ' ') FROM %s.unattributed`, st.db))
	if got != "1:1:0" {
		t.Errorf("unattributed of a window in two pieces: %s, want 1:1:0", got)
	}
	items, err := st.Utilization(ctx, UtilParams{Tenant: "acme", From: ws, To: we, Bucket: time.Hour})
	if err != nil || len(items) != 1 || items[0].Windows != 1 || items[0].Latest < 0.999999 || items[0].Latest > 1.000001 {
		t.Errorf("utilization of the observed feed: %+v %v (one window whose value is the sum of its pieces)", items, err)
	}
	items, err = st.Utilization(ctx, UtilParams{Tenant: "acme", ByComposition: true, From: ws, To: we, Bucket: time.Hour})
	if err != nil || len(items) != 1 || items[0].Windows != 1 || items[0].Latest < 0.999999 || items[0].Latest > 1.000001 {
		t.Errorf("utilization of the composition: %+v %v", items, err)
	}
	if n := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) FROM %s.usage_records FINAL WHERE tenant = 'acme'`, st.db)); n != "1" {
		t.Errorf("usage sum %s, want 1", n)
	}

	// A single piece that covers the window (no piece_start, or piece_start = window_start) is one row: the same row.
	ws2, we2 := ws.Add(5*time.Minute), ws.Add(10*time.Minute)
	full := Observed{Feed: FeedCompute, Tenant: "acme", Metric: "compute.cpu", WindowStart: ws2, WindowEnd: we2, Quantity: 2, Unit: "core"}
	start := ws2
	same := full
	same.PieceStart = &start
	if err := st.InsertObserved(ctx, []Observed{full}, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertObserved(ctx, []Observed{same}, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM %s.usage_observed FINAL WHERE window_start = toDateTime64('%s', 3, 'UTC')`, st.db, ws2.Format("2006-01-02 15:04:05"))); n != "1" {
		t.Errorf("a full-window piece with and without piece_start is %s rows, want 1", n)
	}
}

func TestObservedPieceStartMustBeInsideTheWindow(t *testing.T) {
	ws, we := w0, w0.Add(5*time.Minute)
	for name, p := range map[string]time.Time{"before": ws.Add(-time.Second), "at the end": we, "after": we.Add(time.Second)} {
		o := Observed{Feed: FeedCompute, Tenant: "t", Metric: "m", WindowStart: ws, WindowEnd: we, PieceStart: &p}
		if o.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	in := ws.Add(time.Minute)
	o := Observed{Feed: FeedCompute, Tenant: "t", Metric: "m", WindowStart: ws, WindowEnd: we, PieceStart: &in}
	if err := o.Validate(); err != nil {
		t.Error(err)
	}
}

// An estate from before migration 019 keeps its observed rows, now read as the piece that starts with their window, and its
// unattributed view is recreated to sum pieces.
func TestMigrate019_ObservedTableAndView(t *testing.T) {
	st := testStore(t, "pieces019")
	ctx := context.Background()
	exec(t, st, "CREATE DATABASE "+st.db)
	exec(t, st, fmt.Sprintf(`CREATE TABLE %s.usage_observed (feed LowCardinality(String), tenant LowCardinality(String), metric LowCardinality(String),
	  window_start DateTime64(3, 'UTC'), window_end DateTime64(3, 'UTC'), quantity Float64, unit LowCardinality(String), source LowCardinality(String),
	  ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)) ENGINE = ReplacingMergeTree(ingested_at) PARTITION BY toYYYYMM(window_start)
	  ORDER BY (feed, tenant, metric, window_start)`, st.db))
	exec(t, st, fmt.Sprintf(`INSERT INTO %s.usage_observed (feed, tenant, metric, window_start, window_end, quantity, unit, source) VALUES ('compute','acme','compute.cpu', '2026-12-01 10:00:00', '2026-12-01 10:05:00', 3, 'core', 'ledger-reader')`, st.db))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil { // idempotent
		t.Fatal(err)
	}
	if n := scalar(t, st, fmt.Sprintf(`SELECT toString(countIf(piece_start = toDateTime64(0, 3, 'UTC'))) || '/' || toString(count()) || '/' || toString(sum(quantity)) FROM %s.usage_observed FINAL`, st.db)); n != "1/1/3" {
		t.Errorf("old row after the migration (the epoch: the piece that starts with its window): %s", n)
	}
	if q := scalar(t, st, fmt.Sprintf(`SELECT toString(position(create_table_query, 'obs_q') > 0) FROM system.tables WHERE database = '%s' AND name = 'unattributed'`, st.db)); q != "true" && q != "1" {
		t.Errorf("unattributed view not on the piece-summing definition: %s", q)
	}
	// A full window posted after the migration is the row the old one was: replaying the window replaces it.
	if err := st.InsertObserved(ctx, []Observed{{Feed: FeedCompute, Tenant: "acme", Metric: "compute.cpu", WindowStart: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		WindowEnd: time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC), Quantity: 4, Unit: "core"}}, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) || '/' || toString(sum(quantity)) FROM %s.usage_observed FINAL`, st.db)); n != "1/4" {
		t.Errorf("a replay of an old window after the migration: %s, want one row of 4", n)
	}
	if key := scalar(t, st, fmt.Sprintf(`SELECT sorting_key FROM system.tables WHERE database = '%s' AND name = 'usage_observed'`, st.db)); key != "feed, tenant, metric, window_start, piece_start" {
		t.Errorf("sorting key: %s", key)
	}
}

// The span of a piece is a field of the record, never a tag: per-tag rollups (the customer's tags) show no piece key, and the span is
// stored (and survives a re-rate) on the usage and the rated row.
func TestPieceSpanIsAFieldNotATag(t *testing.T) {
	st := testStore(t, "piecefield")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := w0, w0.Add(5*time.Minute)
	split := ws.Add(2 * time.Minute)
	// otel usage is showback only: it is kept, unpriced, in the rollups, so the per-tag rollup has rows to inspect.
	a := UsageRecord{RecordID: "pa", Org: "o", Tenant: "acme", Blueprint: "web-app", ResourceID: "c1", Metric: "compute.cpu", Quantity: 0.4, Unit: "core",
		CompositionID: "c1", WindowStart: ws, WindowEnd: we, Source: "otel", Tags: map[string]string{"team": "x"}, PieceEnd: &split}
	b := a
	b.RecordID, b.Quantity, b.PieceStart, b.PieceEnd = "pb", 0.6, &split, nil
	for _, r := range []UsageRecord{a, b} {
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertUsage(ctx, []UsageRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Rerate(ctx, ws.Add(-time.Hour), we.Add(time.Hour)); err != nil { // also refreshes the rollups
		t.Fatal(err)
	}
	keys := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupUniqArray(tag_key)), ',') FROM %s.showback_daily_by_tag`, st.db))
	if keys != "blueprint_version,composition_id,team" && keys != "composition_id,team" {
		t.Errorf("per-tag rollup keys %q: only the customer's tags and the composition stamps, never a piece key", keys)
	}
	if n := scalar(t, st, fmt.Sprintf(`SELECT toString(round(sum(quantity), 6)) FROM %s.showback_daily`, st.db)); n != "1" {
		t.Errorf("the daily rollup sums the pieces: %s, want 1", n)
	}
	for _, tbl := range []string{"usage_records", "showback_records"} {
		got := scalar(t, st, fmt.Sprintf(`SELECT arrayStringConcat(arraySort(groupArray(concat(record_id, ':', toString(toUnixTimestamp(piece_start)), ':', toString(toUnixTimestamp(piece_end))))), ' ') FROM %s.%s FINAL`, st.db, tbl))
		want := fmt.Sprintf("pa:0:%d pb:%d:0", split.Unix(), split.Unix())
		if got != want {
			t.Errorf("%s: piece bounds %q, want %q (epoch = starts or ends with its window; kept through a re-rate)", tbl, got, want)
		}
	}
}

// A rolling update: the previous instance keeps ingesting while the new one migrates. Every row inserted around and during the swap of
// the rating view's query is rated exactly once, whichever definition saw it. (A DROP VIEW followed by CREATE leaves a window in which
// rows are never rated; the query is replaced in place instead.)
//
// The swap is one server-side statement, so a client cannot pause inside it; the test interleaves a writer with it as tightly as the
// API allows instead. Each round: rows before the swap, then a hook that starts a writer and waits until it is inside its first INSERT,
// the ALTER, a hook that stops the writer, rows after. Over ten rounds the test asserts rows were inserted before, during (an INSERT whose
// interval overlaps the ALTER's) and after, and that each is rated once.
func TestRatingViewIsReplacedWithoutLosingConcurrentInserts(t *testing.T) {
	st := testStore(t, "ratinginplace")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	d := st.db
	// An estate that is past the price-list rebuild of migration 017 (the one step that has to drop the view, documented) but whose rating
	// view predates pieces: put the previous definition back, in place, each round.
	sel, err := st.ratingSelect()
	if err != nil {
		t.Fatal(err)
	}
	prev := strings.Replace(sel, ",\n    piece_start,\n    piece_end", "", 1)
	if prev == sel {
		t.Fatal("the rating select has no piece columns to take out")
	}
	type span struct{ start, end time.Time }
	var ids []string
	var inserts []span
	insert := func(id string) {
		start := time.Now()
		err := st.conn.Exec(context.Background(), fmt.Sprintf(`INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, tags, source) VALUES
		  ('%s','o','acme','compute','vm-1','cpu',1,'core-hour','2026-02-10 10:00:00','2026-02-10 11:00:00',{},'adapter')`, d, id))
		if err != nil {
			t.Errorf("insert %s: %v", id, err)
		}
		inserts = append(inserts, span{start, time.Now()}) // only ever appended from the one goroutine that is running
		ids = append(ids, id)
	}
	var swap span
	var before, during, after int
	for round := 0; round < 10; round++ {
		exec(t, st, fmt.Sprintf("ALTER TABLE %s.mv_usage_to_showback MODIFY QUERY %s", d, prev))
		for i := 0; i < 5; i++ {
			insert(fmt.Sprintf("before-%02d-%02d", round, i))
			before++
		}
		stop, done, inside := make(chan struct{}), make(chan struct{}), make(chan struct{})
		st.swapHooks.before = func() {
			go func() {
				defer close(done)
				first := true
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					if first {
						first = false
						close(inside)
					}
					insert(fmt.Sprintf("during-%02d-%03d", round, i))
				}
			}()
			<-inside // the writer is about to be inside an INSERT
			swap.start = time.Now()
		}
		st.swapHooks.after = func() {
			swap.end = time.Now()
			close(stop)
			<-done
		}
		n0 := len(inserts)
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, in := range inserts[n0:] {
			if in.start.Before(swap.end) && in.end.After(swap.start) {
				during++
			}
		}
		st.swapHooks.before, st.swapHooks.after = nil, nil
		for i := 0; i < 5; i++ {
			insert(fmt.Sprintf("after-%02d-%02d", round, i))
			after++
		}
	}
	if q := scalar(t, st, fmt.Sprintf(`SELECT toString(position(create_table_query, 'piece_start') > 0) FROM system.tables WHERE database = '%s' AND name = 'mv_usage_to_showback'`, d)); q != "1" && q != "true" {
		t.Errorf("the rating view was not brought to the current definition: %s", q)
	}
	if before == 0 || during == 0 || after == 0 {
		t.Fatalf("not interleaved: %d inserts before, %d overlapping the swap, %d after", before, during, after)
	}
	n := len(ids)
	got := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) || '/' || toString(uniqExact(record_id)) FROM %s.showback_records FINAL WHERE match(record_id, '^(before|during|after)-')`, d))
	if want := fmt.Sprintf("%d/%d", n, n); got != want {
		t.Errorf("rated rows %s, want %s: every row inserted around the swap is rated exactly once", got, want)
	}
	if u := scalar(t, st, fmt.Sprintf(`SELECT toString(count()) FROM %s.usage_records FINAL WHERE match(record_id, '^(before|during|after)-')`, d)); u != fmt.Sprint(n) {
		t.Errorf("usage rows %s, want %d", u, n)
	}
	t.Logf("%d rows: %d before, %d overlapping the swap, %d after", n, before, during, after)
}
