package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The observed sum is exact over the deduplicated observed rows: [from, to) on the window start, a re-post of a row counts once as its
// newest version, the pieces of one window are summed, another tenant, metric or feed is not counted, and a range with no row is 0.
func TestObservedSum_Exact(t *testing.T) {
	st := testStore(t, "obssum")
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	d := func(h, m int) time.Time { return time.Date(2026, 3, 1, h, m, 0, 0, time.UTC) }
	row := func(feed, tenant, metric string, ws time.Time, q float64, unit string) Observed {
		return Observed{Feed: feed, Tenant: tenant, Metric: metric, WindowStart: ws, WindowEnd: ws.Add(5 * time.Minute), Quantity: q, Unit: unit}
	}
	const m = "llm_unpriced_requests"
	rows := []Observed{
		row(FeedLLM, "acme", m, d(1, 0), 1, "requests"),
		row(FeedLLM, "acme", m, d(1, 5), 2, "requests"),
		row(FeedLLM, "acme", m, d(2, 0), 4, "requests"),                   // at `to`: excluded
		row(FeedLLM, "acme", m, d(0, 0).Add(-time.Second), 8, "requests"), // before `from`: excluded
		row(FeedLLM, "globex", m, d(1, 0), 16, "requests"),                // another tenant
		row(FeedLLM, "acme", "llm_calls", d(1, 0), 32, "requests"),        // another metric
		row(FeedCompute, "acme", m, d(1, 10), 64, "requests"),             // another feed
	}
	if err := st.InsertObserved(ctx, rows, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	// The first window sent again with a new quantity (the newest wins), and a window of two pieces (summed).
	time.Sleep(10 * time.Millisecond)
	split := d(1, 20).Add(2 * time.Minute)
	more := []Observed{
		row(FeedLLM, "acme", m, d(1, 0), 1.5, "requests"),
		row(FeedLLM, "acme", m, d(1, 20), 0.25, "requests"),
	}
	piece := row(FeedLLM, "acme", m, d(1, 20), 0.5, "requests")
	piece.PieceStart = &split
	more = append(more, piece)
	if err := st.InsertObserved(ctx, more, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	from, to := d(0, 0), d(2, 0)
	got, err := st.ObservedSum(ctx, ObservedSumParams{Tenant: "acme", Metric: m, Feed: FeedLLM, From: from, To: to})
	if err != nil {
		t.Fatal(err)
	}
	// 1.5 (newest version) + 2 + 0.25 + 0.5 (two pieces of one window), over 4 rows
	if got.Quantity != 4.25 || got.Rows != 4 || got.Unit != "requests" || got.Feed != FeedLLM || got.Tenant != "acme" || got.Metric != m {
		t.Errorf("sum %+v", got)
	}
	// Without a feed every feed counts.
	all, err := st.ObservedSum(ctx, ObservedSumParams{Tenant: "acme", Metric: m, From: from, To: to})
	if err != nil || all.Quantity != 68.25 || all.Rows != 5 {
		t.Errorf("all feeds: %v %+v", err, all)
	}
	// Nothing in range: zero rows, no unit (the reader tells "0 seen" from "cannot read" by the status code).
	none, err := st.ObservedSum(ctx, ObservedSumParams{Tenant: "nobody", Metric: m, From: from, To: to})
	if err != nil || none.Quantity != 0 || none.Rows != 0 || none.Unit != "" {
		t.Errorf("empty: %v %+v", err, none)
	}
	// Bound values, never SQL.
	inj, err := st.ObservedSum(ctx, ObservedSumParams{Tenant: "acme' OR '1'='1", Metric: m, From: from, To: to})
	if err != nil || inj.Rows != 0 {
		t.Errorf("injection: %v %+v", err, inj)
	}
	// Different units in one range have no single total.
	if err := st.InsertObserved(ctx, []Observed{row(FeedLLM, "acme", m, d(1, 30), 1, "calls")}, SourceLedgerReader); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ObservedSum(ctx, ObservedSumParams{Tenant: "acme", Metric: m, Feed: FeedLLM, From: from, To: to}); !errors.Is(err, ErrMixedUnits) {
		t.Errorf("mixed units: %v", err)
	}
}
