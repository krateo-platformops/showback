package checker

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// staleTenants runs one freshness check and returns the tenants it logged showback.feed.stale for.
func staleTenants(t *testing.T, s Source, at time.Time) map[string]bool {
	t.Helper()
	l, out := logs(t)
	if _, err := CheckFreshness(context.Background(), s, Config{Log: l, Now: func() time.Time { return at }}); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range out() {
		if m["msg"] == MarkerStale {
			got[m["tenant"].(string)] = true
		}
	}
	return got
}

func retired(f store.FeedState) store.FeedState { f.Retired = true; return f }

// (a) a tenant of the roster that goes stale still logs stale.
func TestRosterTenantThatGoesStaleStillLogsStale(t *testing.T) {
	s := &src{states: []store.FeedState{state("compute", "alive", "ok", now.Add(-time.Hour), now.Add(-24*time.Hour))}}
	if got := staleTenants(t, s, now); !got["alive"] || len(got) != 1 {
		t.Errorf("%v", got)
	}
}

// (b) a tenant absent from the latest roster logs no stale line, however old its last heartbeat and whatever its failure class.
func TestRetiredTenantLogsNoStaleLine(t *testing.T) {
	s := &src{states: []store.FeedState{
		retired(state("compute", "gone", "ok", now.Add(-72*time.Hour), now.Add(-96*time.Hour))),
		retired(state("external", "gone", "no_credential", epoch, now.Add(-96*time.Hour))),
		state("llm", "alive", "ok", now.Add(-time.Hour), now.Add(-24*time.Hour)),
	}}
	got := staleTenants(t, s, now)
	if got["gone"] || !got["alive"] || len(got) != 1 {
		t.Errorf("retired tenant logged stale: %v", got)
	}
	if v := Evaluate(s.states[0], now, Config{}.WithDefaults()); v.Stale || !v.Retired || v.Class != "" {
		t.Errorf("%+v", v)
	}
}

// (c) with no roster ever received nothing is retired: the same feeds log exactly as before.
func TestNoRosterRetiresNothing(t *testing.T) {
	s := &src{states: []store.FeedState{
		state("compute", "a", "ok", now.Add(-72*time.Hour), now.Add(-96*time.Hour)),
		state("external", "b", "no_credential", epoch, now.Add(-96*time.Hour)),
	}}
	if got := staleTenants(t, s, now); !got["a"] || !got["b"] || len(got) != 2 {
		t.Errorf("%v", got)
	}
}

// (d) a tenant that leaves the roster and comes back is expected again.
func TestReappearingTenantIsExpectedAgain(t *testing.T) {
	s := &src{states: []store.FeedState{state("compute", "t", "ok", now.Add(-72*time.Hour), now.Add(-96*time.Hour))}}
	if got := staleTenants(t, s, now); !got["t"] {
		t.Fatalf("before retirement: %v", got)
	}
	s.states[0].Retired = true
	if got := staleTenants(t, s, now); len(got) != 0 {
		t.Fatalf("retired: %v", got)
	}
	s.states[0].Retired = false
	if got := staleTenants(t, s, now); !got["t"] {
		t.Errorf("reappeared: %v", got)
	}
}

// The same four situations through the real store: heartbeats and rosters posted, FeedStates read back, the check run over them. Needs
// ClickHouse (SHOWBACK_TEST_CLICKHOUSE; CI sets it).
func TestRosterThroughTheStore(t *testing.T) {
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	db := "roster_chk_" + time.Now().UTC().Format("20060102150405.000000000")
	db = sanitize(db)
	st, err := store.Open(store.Config{Addr: addr, Database: db, Username: "default"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dropDatabase(addr, db) })

	at := time.Now().UTC()
	beat := func(tenant, status string, observed time.Time) {
		t.Helper()
		if err := st.RecordHeartbeat(ctx, store.Heartbeat{Feed: store.FeedCompute, Tenant: tenant, ObservedAt: observed, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	roster := func(taken time.Time, tenants ...string) {
		t.Helper()
		if tenants == nil {
			tenants = []string{}
		}
		if err := st.RecordRoster(ctx, store.Roster{Tenants: tenants, At: taken}); err != nil {
			t.Fatal(err)
		}
	}
	check := func() map[string]bool { return staleTenants(t, st, at.Add(2*time.Hour)) }

	beat("alpha", "ok", at)
	beat("beta", "no_credential", at)
	// (c) no roster ever: both are stale two hours on, exactly as before the roster existed.
	if got := check(); !got["alpha"] || !got["beta"] || len(got) != 2 {
		t.Fatalf("no roster: %v", got)
	}
	// (a) both in the roster: both still log stale.
	roster(at.Add(time.Minute), "alpha", "beta")
	if got := check(); !got["alpha"] || !got["beta"] || len(got) != 2 {
		t.Fatalf("both listed: %v", got)
	}
	// (b) beta leaves the roster: only alpha logs.
	roster(at.Add(2*time.Minute), "alpha")
	if got := check(); !got["alpha"] || got["beta"] || len(got) != 1 {
		t.Fatalf("beta retired: %v", got)
	}
	// A roster delivered late (older listing time) does not bring beta back.
	roster(at.Add(90*time.Second), "alpha", "beta")
	if got := check(); got["beta"] {
		t.Fatalf("an older roster overwrote a newer one: %v", got)
	}
	// (d) beta reappears in a later roster: expected again.
	roster(at.Add(3*time.Minute), "alpha", "beta")
	if got := check(); !got["beta"] {
		t.Fatalf("beta back: %v", got)
	}
	// An empty complete roster retires everyone; the feed rows (history) are still there.
	roster(at.Add(4 * time.Minute))
	if got := check(); len(got) != 0 {
		t.Fatalf("empty roster: %v", got)
	}
	if all, err := st.FeedStates(ctx); err != nil || len(all) != 2 || !all[0].Retired || !all[1].Retired {
		t.Fatalf("feed rows must stay, marked retired: %v %+v", err, all)
	}
}
