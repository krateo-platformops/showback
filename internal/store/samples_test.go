package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

// s0 is 10:00 UTC two days ago: the samples table deletes what is older than its 30 days, so a fixed date fails once it is that old.
var s0 = time.Now().UTC().Truncate(24 * time.Hour).AddDate(0, 0, -2).Add(10 * time.Hour)

func sampleStore(t *testing.T, name string, days int) *Store {
	t.Helper()
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	db := fmt.Sprintf("smp_%s_%d", name, time.Now().UnixNano())
	st, err := Open(Config{Addr: addr, Database: db, Username: "default", SamplesDays: days}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = st.conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" SYNC")
		_ = st.Close()
	})
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

func smp(feed, tenant, comp, metric, unit string, q float64, at time.Time) Sample {
	return Sample{Feed: feed, Tenant: tenant, CompositionID: comp, Metric: metric, Unit: unit, Minute: at, Quantity: q, Source: "host-meter"}
}

func TestSampleValidate(t *testing.T) {
	ok := smp("compute", "acme", "", "compute.cpu", "core", 1, s0)
	if err := ok.Validate(); err != nil {
		t.Fatalf("a valid sample is refused: %v", err)
	}
	for name, mut := range map[string]func(*Sample){
		"feed":     func(m *Sample) { m.Feed = "x" },
		"tenant":   func(m *Sample) { m.Tenant = "" },
		"metric":   func(m *Sample) { m.Metric = "" },
		"source":   func(m *Sample) { m.Source = "" },
		"minute":   func(m *Sample) { m.Minute = time.Time{} },
		"aligned":  func(m *Sample) { m.Minute = s0.Add(30 * time.Second) },
		"negative": func(m *Sample) { m.Quantity = -1 },
	} {
		m := ok
		mut(&m)
		if err := m.Validate(); err == nil {
			t.Errorf("%s: an invalid sample is accepted", name)
		}
	}
}

// Minutes are read exactly: per-minute points, a gap is absent (never zero), a re-posted minute counts once with its newest value, a
// composition reads the sum of its rows, and another tenant's rows never enter the answer.
func TestSamples_UtilizationOneMinute(t *testing.T) {
	st := sampleStore(t, "util", 30)
	ctx := context.Background()
	var rows []Sample
	for i := 0; i < 10; i++ {
		if i == 4 {
			continue // minute 4 was not observed
		}
		rows = append(rows, smp("compute", "acme", "", "compute.cpu", "core", float64(i+1), s0.Add(time.Duration(i)*time.Minute)))
	}
	rows = append(rows,
		smp("compute", "globex", "", "compute.cpu", "core", 1000, s0),
		smp("compute", "acme", "comp-1", "compute.cpu", "core", 2, s0),
		smp("compute", "acme", "comp-1", "compute.memory", "GiB", 4, s0),
		smp("compute", "acme", "comp-2", "compute.cpu", "core", 7, s0),
	)
	if err := st.InsertSamples(ctx, rows); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertSamples(ctx, []Sample{smp("compute", "acme", "", "compute.cpu", "core", 100, s0.Add(9*time.Minute))}); err != nil { // newer post of minute 9
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := st.InsertSamples(ctx, []Sample{smp("compute", "acme", "", "compute.cpu", "core", 10, s0.Add(9*time.Minute))}); err != nil {
		t.Fatal(err)
	}

	p := UtilParams{Tenant: "acme", From: s0, To: s0.Add(10 * time.Minute), Bucket: time.Minute, Series: true, Samples: true}
	got, err := st.Utilization(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want one tenant-level metric, got %d: %+v", len(got), got)
	}
	it := got[0]
	// minutes 1,2,3,4,(5 absent),6,7,8,9,10 -> n=9, avg=(55-5)/9, peak 10, latest 10 at minute 9
	if it.Windows != 9 || it.Peak != 10 || it.Latest != 10 || it.Feed != "compute" || it.Unit != "core" {
		t.Fatalf("summary: %+v", it)
	}
	if want := 50.0 / 9; it.Avg < want-1e-9 || it.Avg > want+1e-9 {
		t.Fatalf("avg %g, want %g", it.Avg, want)
	}
	if len(it.Series) != 9 {
		t.Fatalf("a gap is absent: want 9 points, got %d: %s", len(it.Series), points(it))
	}
	for _, pt := range it.Series {
		if pt.Start.Minute() == 4 { // minute index 4 is the unobserved one
			t.Fatalf("the unobserved minute is a point: %s", points(it))
		}
		if pt.Windows != 1 {
			t.Fatalf("a bucket of one minute holds one sample: %+v", pt)
		}
	}

	// Per composition: comp-1 has two metrics, comp-2 one; globex's row is never seen.
	byc, err := st.Utilization(ctx, UtilParams{Tenant: "acme", ByComposition: true, From: s0, To: s0.Add(10 * time.Minute), Bucket: time.Minute, Samples: true})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, it := range byc {
		lines = append(lines, fmt.Sprintf("%s/%s=%g", it.Composition, it.Metric, it.Peak))
	}
	if strings.Join(lines, " ") != "comp-1/compute.cpu=2 comp-1/compute.memory=4 comp-2/compute.cpu=7" {
		t.Fatalf("by composition: %v", lines)
	}
	one, err := st.Utilization(ctx, UtilParams{Tenant: "acme", CompositionID: "comp-2", From: s0, To: s0.Add(10 * time.Minute), Bucket: time.Minute, Samples: true})
	if err != nil || len(one) != 1 || one[0].Composition != "comp-2" {
		t.Fatalf("one composition: %+v %v", one, err)
	}

	has, err := st.HasSamples(ctx, "acme", s0, s0.Add(time.Hour))
	if err != nil || !has {
		t.Fatalf("HasSamples acme: %v %v", has, err)
	}
	if has, _ := st.HasSamples(ctx, "nobody", s0, s0.Add(time.Hour)); has {
		t.Fatal("HasSamples for a tenant with none")
	}
	if has, _ := st.HasSamples(ctx, "acme", s0.Add(time.Hour), s0.Add(2*time.Hour)); has {
		t.Fatal("HasSamples outside the range")
	}
}

// The hourly rollup keeps what the minutes said (mean, peak, latest, minute count), is idempotent, and re-rolling replaces an hour.
func TestSamples_HourlyRollup(t *testing.T) {
	st := sampleStore(t, "roll", 30)
	ctx := context.Background()
	var rows []Sample
	for i := 0; i < 60; i++ { // hour 10: 1..60
		rows = append(rows, smp("compute", "acme", "", "compute.cpu", "core", float64(i+1), s0.Add(time.Duration(i)*time.Minute)))
	}
	for i := 0; i < 30; i++ { // hour 11: only half observed, all 2
		rows = append(rows, smp("compute", "acme", "", "compute.cpu", "core", 2, s0.Add(time.Hour+time.Duration(i)*time.Minute)))
	}
	rows = append(rows, smp("compute", "acme", "", "compute.cpu", "core", 99, s0.Add(2*time.Hour))) // hour 12 is still open
	if err := st.InsertSamples(ctx, rows); err != nil {
		t.Fatal(err)
	}
	now := s0.Add(2*time.Hour + 5*time.Minute)
	n, err := st.RollupSamples(ctx, now)
	if err != nil || n != 2 {
		t.Fatalf("rolled %d hours, err %v (want 2: hours 10 and 11; 12 is open)", n, err)
	}
	for i := 0; i < 2; i++ { // idempotent
		if _, err := st.RollupSamples(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.UtilizationRollup(ctx, UtilParams{Tenant: "acme", From: s0, To: s0.Add(3 * time.Hour), Bucket: time.Hour, Series: true, Samples: true})
	if err != nil || len(got) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	it := got[0]
	// 60 + 30 minutes; the mean over the minutes seen: (1830 + 60) / 90 = 21; peak 60; latest = 2 at 11:29
	if it.Windows != 90 || it.Peak != 60 || it.Latest != 2 || it.LatestAt.Format("15:04") != "11:29" {
		t.Fatalf("summary %+v", it)
	}
	if it.Avg < 21-1e-9 || it.Avg > 21+1e-9 {
		t.Fatalf("avg %g", it.Avg)
	}
	if len(it.Series) != 2 || it.Series[0].Windows != 60 || it.Series[0].Avg != 30.5 || it.Series[1].Windows != 30 || it.Series[1].Avg != 2 {
		t.Fatalf("series %s", points(it))
	}
	// A late minute of hour 11 is folded in by the next roll (the roll re-covers the last two hours).
	if err := st.InsertSamples(ctx, []Sample{smp("compute", "acme", "", "compute.cpu", "core", 8, s0.Add(time.Hour+30*time.Minute))}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RollupSamples(ctx, now); err != nil {
		t.Fatal(err)
	}
	got, _ = st.UtilizationRollup(ctx, UtilParams{Tenant: "acme", From: s0.Add(time.Hour), To: s0.Add(2 * time.Hour), Bucket: time.Hour, Samples: true})
	if len(got) != 1 || got[0].Windows != 31 || got[0].Peak != 8 {
		t.Fatalf("late minute: %+v", got)
	}
}

// A sample is never a usage record: nothing is rated, and the billing tables are untouched.
func TestSamples_NeverRated(t *testing.T) {
	st := sampleStore(t, "norate", 30)
	ctx := context.Background()
	if err := st.InsertSamples(ctx, []Sample{smp("compute", "acme", "c1", "compute.cpu", "core", 3, s0)}); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"usage_records", "showback_records", "showback_unrated", "usage_observed"} {
		rows, err := st.conn.Query(ctx, fmt.Sprintf("SELECT count() FROM %s.%s", st.db, tbl))
		if err != nil {
			t.Fatal(err)
		}
		var n uint64
		rows.Next()
		_ = rows.Scan(&n)
		rows.Close()
		if n != 0 {
			t.Fatalf("%s holds %d rows after a sample was posted", tbl, n)
		}
	}
}

// The retention TTL follows the setting, is idempotent, and is removed (not applied as 0 days) when samples are off.
func TestSamples_RetentionTTL(t *testing.T) {
	st := sampleStore(t, "ttl", 30)
	ctx := context.Background()
	q, _, _ := st.createQuery(ctx, "usage_samples_1m")
	if m := ttlDays.FindStringSubmatch(q); m == nil || m[1] != "30" {
		t.Fatalf("ttl after migrate: %s", q)
	}
	st.samplesDays = 7
	if err := st.applySamplesTTL(ctx); err != nil {
		t.Fatal(err)
	}
	q, _, _ = st.createQuery(ctx, "usage_samples_1m")
	if m := ttlDays.FindStringSubmatch(q); m == nil || m[1] != "7" {
		t.Fatalf("ttl after change: %s", q)
	}
	st.samplesDays = 0
	if err := st.applySamplesTTL(ctx); err != nil {
		t.Fatal(err)
	}
	q, _, _ = st.createQuery(ctx, "usage_samples_1m")
	if strings.Contains(q, "TTL") {
		t.Fatalf("ttl kept with samples off: %s", q)
	}
	if st.SamplesEnabled() {
		t.Fatal("enabled with 0 days")
	}
}

// Units are never added together: with two units for one metric in an hour, only the minutes in the latest unit are rolled (total, peak and
// minutes from those alone), so the missing minutes stay visible and the number is not a mix.
func TestSamples_HourlyRollupNeverMixesUnits(t *testing.T) {
	st := sampleStore(t, "rollunits", 30)
	ctx := context.Background()
	if err := st.InsertSamples(ctx, []Sample{
		smp("compute", "acme", "", "compute.mem", "gib", 4, s0),
		smp("compute", "acme", "", "compute.mem", "gib", 4, s0.Add(time.Minute)),
		smp("compute", "acme", "", "compute.mem", "mib", 4096, s0.Add(2*time.Minute)),
		// the next hour keeps one unit: unchanged behaviour
		smp("compute", "acme", "", "compute.mem", "gib", 2, s0.Add(time.Hour)),
		smp("compute", "acme", "", "compute.mem", "gib", 6, s0.Add(time.Hour+time.Minute)),
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := st.RollupSamples(ctx, s0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	q := func(h int) string {
		return scalar(t, st, fmt.Sprintf("SELECT concat(toString(count()), ' rows ', toString(sum(minutes)), ' min total ', toString(sum(total)), ' peak ', toString(max(peak)), ' ', any(unit)) FROM %s.usage_samples_1h FINAL WHERE hour = toDateTime('%s', 'UTC')",
			st.db, s0.Add(time.Duration(h)*time.Hour).Format(sumTime)))
	}
	if got := q(0); got != "1 rows 1 min total 4096 peak 4096 mib" {
		t.Errorf("hour with a unit change: %s", got)
	}
	if got := q(1); got != "1 rows 2 min total 8 peak 6 gib" {
		t.Errorf("hour with one unit: %s", got)
	}
}
