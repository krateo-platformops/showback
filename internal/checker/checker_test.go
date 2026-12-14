package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

type src struct {
	states []store.FeedState
	rows   []store.UnattributedRow
	from   time.Time
	to     time.Time
}

func (s *src) FeedStates(context.Context) ([]store.FeedState, error) { return s.states, nil }
func (s *src) Unattributed(_ context.Context, from, to time.Time) ([]store.UnattributedRow, error) {
	s.from, s.to = from, to
	return s.rows, nil
}

var now = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func logs(t *testing.T) (*slog.Logger, func() []map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	l := slog.New(slog.NewJSONHandler(&buf, nil))
	return l, func() []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			m := map[string]any{}
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatal(err)
			}
			out = append(out, m)
		}
		return out
	}
}

func state(feed, tenant, status string, last, first time.Time) store.FeedState {
	return store.FeedState{Feed: feed, Tenant: tenant, Status: status, LastObservedAt: last, FirstSeenAt: first, Detail: "d"}
}

var epoch = time.Unix(0, 0).UTC()

func TestFreshnessMarksStaleFeedsWithTheirClass(t *testing.T) {
	l, out := logs(t)
	s := &src{states: []store.FeedState{
		state("compute", "fresh", "ok", now.Add(-14*time.Minute), now.Add(-24*time.Hour)),         // 15m limit: fresh
		state("compute", "late", "ok", now.Add(-16*time.Minute), now.Add(-24*time.Hour)),          // stale, silent
		state("external", "edge", "ok", now.Add(-11*time.Minute), now.Add(-24*time.Hour)),         // external limit is 10m: stale
		state("external", "revoked", "unauthorized", now.Add(-time.Hour), now.Add(-24*time.Hour)), // stale, class unauthorized
		state("external", "new", "never_observed", epoch, now.Add(-5*time.Minute)),                // never, 5m old: not yet
		state("external", "forgot", "no_credential", epoch, now.Add(-20*time.Minute)),             // never, 20m old: stale
		state("llm", "ok", "ok", now.Add(-time.Minute), now.Add(-time.Hour)),
	}}
	n, err := CheckFreshness(context.Background(), s, Config{Log: l, Now: func() time.Time { return now }})
	if err != nil || n != 4 {
		t.Fatalf("%d stale (%v)", n, err)
	}
	got := map[string]string{}
	for _, m := range out() {
		if m["msg"] != MarkerStale || m["level"] != "WARN" {
			t.Errorf("not the marker line: %v", m)
		}
		got[m["tenant"].(string)] = m["class"].(string)
	}
	want := map[string]string{"late": "silent", "edge": "silent", "revoked": "unauthorized", "forgot": "no_credential"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: class %q, want %q", k, got[k], v)
		}
	}
	if len(got) != 4 {
		t.Errorf("%v", got)
	}
}

// A stale feed logs at every check (a marker per minute: "once at the transition and every minute after"); a recovered one stops.
func TestStaleFeedLogsEveryCheckUntilItRecovers(t *testing.T) {
	l, out := logs(t)
	s := &src{states: []store.FeedState{state("compute", "t", "unreachable", now.Add(-time.Hour), now.Add(-2*time.Hour))}}
	for i := 0; i < 3; i++ {
		if n, _ := CheckFreshness(context.Background(), s, Config{Log: l, Now: func() time.Time { return now.Add(time.Duration(i) * time.Minute) }}); n != 1 {
			t.Fatal(n)
		}
	}
	if len(out()) != 3 {
		t.Errorf("%d lines", len(out()))
	}
	s.states[0].LastObservedAt, s.states[0].Status = now, "ok"
	if n, _ := CheckFreshness(context.Background(), s, Config{Log: l, Now: func() time.Time { return now }}); n != 0 {
		t.Errorf("a recovered feed is stale: %d", n)
	}
}

func TestUnattributedLogsEveryNonZeroLine(t *testing.T) {
	l, out := logs(t)
	s := &src{rows: []store.UnattributedRow{
		{Feed: "compute", Tenant: "acme", Metric: "compute.cpu", WindowStart: now.Add(-time.Hour), WindowEnd: now.Add(-55 * time.Minute), Unit: "core", Observed: 5, Attributed: 2, Unattributed: 3},
		{Feed: "external", Tenant: "acme", Metric: "repo.count", WindowStart: now.Add(-time.Hour), WindowEnd: now, Observed: 3, Attributed: 1, Unattributed: 2},
	}}
	n, err := CheckUnattributed(context.Background(), s, Config{Log: l, Now: func() time.Time { return now }})
	if err != nil || n != 2 {
		t.Fatalf("%d (%v)", n, err)
	}
	if !s.to.Equal(now) || !s.from.Equal(now.Add(-2*time.Hour)) {
		t.Errorf("window %v..%v: closed windows of the last 2h", s.from, s.to)
	}
	lines := out()
	if len(lines) != 2 || lines[0]["msg"] != MarkerUnattributed || lines[0]["unattributed"] != 3.0 || lines[0]["tenant"] != "acme" || lines[1]["feed"] != "external" {
		t.Errorf("%v", lines)
	}
	// Nothing non-zero: no line.
	l2, out2 := logs(t)
	if n, _ := CheckUnattributed(context.Background(), &src{}, Config{Log: l2, Now: func() time.Time { return now }}); n != 0 || len(out2()) != 0 {
		t.Error("a clean window logged")
	}
}

func TestRunChecksUntilCancelled(t *testing.T) {
	l, out := logs(t)
	s := &src{states: []store.FeedState{state("compute", "t", "ok", now.Add(-time.Hour), now.Add(-2*time.Hour))}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, s, Config{FreshnessEvery: 10 * time.Millisecond, UnattributedEvery: time.Hour, Log: l, Now: func() time.Time { return now }})
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
	if len(out()) < 2 {
		t.Errorf("%d lines", len(out()))
	}
}
