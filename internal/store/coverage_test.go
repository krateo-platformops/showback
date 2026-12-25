package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// covLine renders the counts as "tenant:length=windows ...", for exact comparison.
func covLine(cs []CoverageCount) string {
	var s []string
	for _, c := range cs {
		s = append(s, fmt.Sprintf("%s:%d=%d", c.Tenant, c.Seconds, c.Windows))
	}
	return strings.Join(s, " ")
}

// The count of the compute feed's windows: distinct window starts of compute.cpu per tenant and per window length, in [from, to). A window of
// two pieces is one, a re-posted row is not counted twice, another metric, feed or tenant never enters, the gateway's "*" is not a tenant, the
// range is [from, to), and a window length that changed is counted per length.
func TestCoverageWindows_CountsDistinctWindows(t *testing.T) {
	st := deriveStore(t, "cov")
	ctx := context.Background()
	at := func(i int) time.Time { return u0.Add(time.Duration(i) * 5 * time.Minute) }
	var rows []Observed
	// acme: windows 0..11, but 3, 4 and 9 were never measured (nothing to post), and window 6 is posted twice and window 7 in two pieces.
	for i := 0; i < 12; i++ {
		if i == 3 || i == 4 || i == 9 {
			continue
		}
		rows = append(rows, obs("compute", "acme", "compute.cpu", "core", 1, at(i)))
	}
	rows = append(rows, obs("compute", "acme", "compute.cpu", "core", 1, at(6))) // a re-post of window 6
	split := at(7).Add(2 * time.Minute)
	piece := obs("compute", "acme", "compute.cpu", "core", 0.5, at(7))
	piece.PieceStart = &split
	rows = append(rows, piece) // the second piece of window 7
	rows = append(rows,
		obs("compute", "acme", "compute.memory", "gib", 4, at(3)), // another metric of the same window: never makes a missing window measured
		obs("llm", "acme", "compute.cpu", "core", 1, at(4)),       // another feed
		obs("compute", "globex", "compute.cpu", "core", 1, at(0)), // another tenant
		obs("compute", "*", "compute.cpu", "core", 1, at(0)),      // the gateway total is not a tenant
		obs("compute", "acme", "compute.cpu", "core", 1, at(-1)),  // before from
		obs("compute", "acme", "compute.cpu", "core", 1, at(12)),  // at to: outside [from, to)
	)
	// A tenant whose window length changed: three windows of five minutes, then two of ten.
	for i := 0; i < 3; i++ {
		rows = append(rows, obs("compute", "wide", "compute.cpu", "core", 1, at(i)))
	}
	for i := 0; i < 2; i++ {
		r := obs("compute", "wide", "compute.cpu", "core", 1, at(3+2*i))
		r.WindowEnd = r.WindowStart.Add(10 * time.Minute)
		rows = append(rows, r)
	}
	seedObserved(t, st, rows...)

	from, to := at(0), at(12)
	got, err := st.CoverageWindows(ctx, "", from, to)
	if err != nil {
		t.Fatal(err)
	}
	// acme: 12 slots - 3 never measured = 9 distinct windows (the re-post and the second piece add nothing).
	if want := "acme:300=9 globex:300=1 wide:300=3 wide:600=2"; covLine(got) != want {
		t.Errorf("all tenants: %s, want %s", covLine(got), want)
	}
	// Where each tenant's windows begin and end, from the rows themselves (the feed state's first_seen_at is the first heartbeat and its
	// last_window_end is never written).
	for _, c := range got {
		switch {
		case c.Tenant == "acme" && (!c.FirstStart.Equal(at(0)) || !c.LastEnd.Equal(at(11).Add(5*time.Minute))):
			t.Errorf("acme first start %v last end %v, want %v and %v", c.FirstStart, c.LastEnd, at(0), at(11).Add(5*time.Minute))
		case c.Tenant == "wide" && c.Seconds == 600 && (!c.FirstStart.Equal(at(3)) || !c.LastEnd.Equal(at(5).Add(10*time.Minute))):
			t.Errorf("wide (600 s) first start %v last end %v, want %v and %v", c.FirstStart, c.LastEnd, at(3), at(5).Add(10*time.Minute))
		}
	}
	one, err := st.CoverageWindows(ctx, "acme", from, to)
	if err != nil || covLine(one) != "acme:300=9" {
		t.Errorf("one tenant: %s %v, want acme:300=9", covLine(one), err)
	}
	// [from, to) is exact: a shorter range ends before window 6.
	short, _ := st.CoverageWindows(ctx, "acme", from, at(6))
	if covLine(short) != "acme:300=4" { // windows 0, 1, 2, 5
		t.Errorf("short range: %s, want acme:300=4", covLine(short))
	}
	none, err := st.CoverageWindows(ctx, "nobody", from, to)
	if err != nil || len(none) != 0 {
		t.Errorf("an unknown tenant: %v %v, want no rows", none, err)
	}

	// PLANTED CONTROL: the same seed counted by rows instead of distinct starts (the fault the query exists to avoid) gives another number, so
	// the exact figure above would catch it.
	var n uint64
	if err := st.conn.QueryRow(ctx, fmt.Sprintf(`SELECT count() FROM %s.usage_observed WHERE feed = 'compute' AND metric = 'compute.cpu' AND tenant = 'acme'
		AND window_start >= toDateTime64(?, 3, 'UTC') AND window_start < toDateTime64(?, 3, 'UTC')`, st.db), from.Format(sumTime), to.Format(sumTime)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 9 {
		t.Errorf("planted control: counting rows gave %d, the same as distinct windows: the seed does not tell them apart", n)
	}
}
