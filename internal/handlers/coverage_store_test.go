package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/checker"
	"github.com/krateo-platformops/showback/internal/store"
)

// The coverage read through the REAL store and the REAL handlers (a ClickHouse is needed: SHOWBACK_TEST_CLICKHOUSE), the way the feeds write
// their state: first_seen_at is the time of the first heartbeat (not of the first window) and last_window_end is never written. A fake that
// fills those fields in would not have shown what the real ones do.
//
// Tenants (the windows are relative to now, so the period is the last three hours):
//   - alive:  25 windows, two never measured, the heartbeat posted AFTER the rows; still on the roster; nothing since 30 minutes ago;
//   - early:  the same shape, but the heartbeat posted BEFORE the rows (the other order);
//   - gone:   11 windows, the heartbeat after the rows, then a roster without it (retired);
//   - wide:   six windows of five minutes and six of ten, the ten-minute ones off the ten-minute grid.
func TestCoverageThroughTheRealStore(t *testing.T) {
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	st, err := store.Open(store.Config{Addr: addr, Database: fmt.Sprintf("cov_%d", time.Now().UnixNano()), Username: "default"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	a, err := auth.New(auth.ModeEnforce, "showback", tokens, []auth.Writer{{User: "reader", Sources: []string{"ledger-reader"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	a.SetAdminJWT(newVerifier(t), []string{"platform-admins"})
	now := time.Now().UTC()
	mux := http.NewServeMux()
	Routes(mux, st, slog.New(slog.NewTextHandler(io.Discard, nil)), a, WithFreshness(checker.Config{}), func(h *handler) { h.now = func() time.Time { return now } })

	g := now.Truncate(5 * time.Minute)
	at := func(minutesBefore int) time.Time { return g.Add(-time.Duration(minutesBefore) * time.Minute) }
	obs := func(tenant string, start time.Time, length time.Duration) store.Observed {
		return store.Observed{Feed: store.FeedCompute, Tenant: tenant, Metric: "compute.cpu", WindowStart: start, WindowEnd: start.Add(length), Quantity: 1, Unit: "core"}
	}
	heartbeat := func(tenant string) {
		if err := st.RecordHeartbeat(ctx, store.Heartbeat{Feed: store.FeedCompute, Tenant: tenant, ObservedAt: now, Status: store.HeartbeatOK}); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(rows []store.Observed) {
		if err := st.InsertObserved(ctx, rows, store.SourceLedgerReader); err != nil {
			t.Fatal(err)
		}
	}
	shape := func(tenant string) []store.Observed {
		var rows []store.Observed
		for m := 150; m >= 30; m -= 5 { // 25 windows from 2h30 ago to 30 minutes ago
			if m == 100 || m == 95 { // never measured
				continue
			}
			rows = append(rows, obs(tenant, at(m), 5*time.Minute))
		}
		return rows
	}
	insert(shape("alive"))
	heartbeat("alive")
	heartbeat("early")
	insert(shape("early"))
	var gone []store.Observed
	for m := 150; m >= 100; m -= 5 {
		gone = append(gone, obs("gone", at(m), 5*time.Minute))
	}
	insert(gone)
	heartbeat("gone")
	var wide []store.Observed
	for m := 150; m >= 125; m -= 5 {
		wide = append(wide, obs("wide", at(m), 5*time.Minute))
	}
	s0 := at(115) // ten-minute windows from here, off the ten-minute grid when it can be (the grid of the longer length is not the tenant's)
	if s0.Unix()%600 == 0 {
		s0 = at(120)
	}
	for i := 0; i < 6; i++ {
		wide = append(wide, obs("wide", s0.Add(time.Duration(i)*10*time.Minute), 10*time.Minute))
	}
	insert(wide)
	heartbeat("wide")
	if err := st.RecordRoster(ctx, store.Roster{Tenants: []string{"alive", "early", "wide"}, At: now}); err != nil {
		t.Fatal(err)
	}

	// Use figures. alive: window at(50) has two records that say so (counted once) and one that does not; at(45) says "none"; at(40) was
	// posted as "some" and again as "max" (the later one holds); at(35) only says "max" and "requests"; a memory record alone does not count.
	// early has none; gone says "some" once, outside the period asked for.
	usage := func(tenant, id, metric, basis string, start time.Time) store.UsageRecord {
		return store.UsageRecord{RecordID: id, Org: "o", Tenant: tenant, Blueprint: "bp", ResourceID: id, Metric: metric, Quantity: 1, Unit: "core",
			WindowStart: start, WindowEnd: start.Add(5 * time.Minute), Tags: map[string]string{"basis": basis}, Source: "host-meter"}
	}
	post := func(r ...store.UsageRecord) {
		if err := st.InsertUsage(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	post(usage("alive", "a", "compute.cpu", "some", at(50)), usage("alive", "b", "compute.cpu", "none", at(50)), usage("alive", "c", "compute.cpu", "max", at(50)),
		usage("alive", "a", "compute.cpu", "none", at(45)), usage("alive", "a", "compute.cpu", "some", at(40)),
		usage("alive", "a", "compute.cpu", "max", at(35)), usage("alive", "b", "compute.cpu", "requests", at(35)),
		usage("alive", "d", "compute.memory", "some", at(30)), usage("gone", "a", "compute.cpu", "some", at(600)))
	time.Sleep(5 * time.Millisecond)
	post(usage("alive", "a", "compute.cpu", "max", at(40)))
	useWant := map[string]int64{"alive": 600, "early": 0, "gone": 0, "wide": 0}

	// What the arithmetic must give. The period is [g-3h, now); the slots run to now minus 15 minutes.
	tail := now.Add(-15 * time.Minute)
	slotsFrom := func(first time.Time) int64 { // grid points of five minutes in [first, tail)
		n := int64(tail.Sub(first) / (5 * time.Minute))
		if tail.Sub(first)%(5*time.Minute) > 0 {
			n++
		}
		return n
	}
	exp := map[string][3]int64{ // expected windows, measured windows, missing seconds
		"alive": {slotsFrom(at(150)), 23, (slotsFrom(at(150)) - 23) * 300},
		"early": {slotsFrom(at(150)), 23, (slotsFrom(at(150)) - 23) * 300},
		"gone":  {11, 11, 0},
		"wide":  {slotsFrom(at(150)), 18, slotsFrom(at(150))*300 - (6*300 + 6*600)},
	}
	period := fmt.Sprintf("from=%s&to=%s", g.Add(-3*time.Hour).Format(time.RFC3339), now.Format(time.RFC3339))

	w := get(t, mux, "/v1/coverage?"+period)
	if w.Code != 200 {
		t.Fatalf("across tenants: %d %s (one tenant that has left must not end the read of all of them)", w.Code, w.Body)
	}
	var all struct {
		Inconsistent int64
		Tenants      []tenantCoverage
	}
	if err := json.Unmarshal(w.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if all.Inconsistent != 0 || len(all.Tenants) != 4 {
		t.Fatalf("across tenants: %s", w.Body)
	}
	for _, c := range all.Tenants {
		want, ok := exp[c.Tenant]
		if !ok || c.Inconsistent || c.Expected != want[0] || c.Measured != want[1] || c.MissingSeconds != want[2] {
			t.Errorf("%s: expected %d measured %d missing %d s, want %v", c.Tenant, c.Expected, c.Measured, c.MissingSeconds, want)
		}
		if c.UseNotMeasuredSeconds != useWant[c.Tenant] {
			t.Errorf("%s: use not measured %d s, want %d", c.Tenant, c.UseNotMeasuredSeconds, useWant[c.Tenant])
		}
		// Named, the same figures.
		var one struct {
			MissingSeconds        int64
			UseNotMeasuredSeconds int64
		}
		w1 := get(t, mux, "/v1/coverage?tenant="+c.Tenant+"&"+period)
		if w1.Code != 200 || json.Unmarshal(w1.Body.Bytes(), &one) != nil || one.MissingSeconds != want[2] || one.UseNotMeasuredSeconds != useWant[c.Tenant] {
			t.Errorf("%s named: %d %s, want missing %d s", c.Tenant, w1.Code, w1.Body, want[2])
		}
	}

	var total struct{ UseNotMeasuredSeconds int64 }
	if err := json.Unmarshal(w.Body.Bytes(), &total); err != nil || total.UseNotMeasuredSeconds != 600 {
		t.Errorf("across tenants: use not measured %d s, want 600", total.UseNotMeasuredSeconds)
	}

	// PLANTED CONTROLS: the OLD arithmetic over what the real store holds (the feed state as written, the windows as counted) goes red on
	// exactly these two: the first heartbeat after the first window, and the retired tenant's last_window_end (the epoch). (The changed length
	// on the grid of the longer one needs measured seconds right up to the end of the period, which a clock-relative seed cannot promise: the
	// unit cases hold that one.)
	states, err := st.FeedStatesOf(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	state := map[string]store.FeedState{}
	for _, f := range states {
		if f.Feed == store.FeedCompute {
			state[f.Tenant] = f
		}
	}
	if gs := state["gone"]; !gs.Retired || gs.LastWindowEnd.Unix() > 0 {
		t.Fatalf("the feed state of a retired tenant: %+v, want retired with last_window_end at the epoch (it is never written)", gs)
	}
	if as := state["alive"]; !as.FirstSeenAt.After(at(150)) {
		t.Fatalf("first_seen_at of alive: %v, want the first heartbeat, after the first window", as.FirstSeenAt)
	}
	from := g.Add(-3 * time.Hour)
	counts, err := st.CoverageWindows(ctx, "", from, tail)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string][]store.CoverageCount{}
	for _, c := range counts {
		by[c.Tenant] = append(by[c.Tenant], c)
	}
	for tenant, fault := range map[string]string{"alive": "first heartbeat only", "gone": "last_window_end"} {
		in := coverageIn{From: from, To: now, Now: now, FirstSeen: state[tenant].FirstSeenAt, Retired: state[tenant].Retired, Counts: by[tenant]}
		if _, _, errored := naive(in, fault); !errored {
			t.Errorf("%s: the old behaviour %q did not fail on the real data: the test would not have found it", tenant, fault)
		}
		if _, _, errored := naive(in, ""); errored {
			t.Errorf("%s: the reference copy fails on the real data", tenant)
		}
	}
}
