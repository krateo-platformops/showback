package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/alerttest"
	"github.com/krateo-platformops/showback/internal/store"
)

// The two Alerts' conditions, as the chart writes them, on the lines this package really logs: a console line of the marker fires,
// under a release name with a hash; a line that only mentions it somewhere else does not, nor a record with a telemetry source.
func TestAlertConditions(t *testing.T) {
	tb := alerttest.New(t)
	wheres := alerttest.Wheres(t, "../../helm/showback/templates/composition-alerts.yaml", "interval")
	if len(wheres) != 2 {
		t.Fatalf("want the two Alerts' conditions, got %q", wheres)
	}
	fires := func(where, line string) bool { t.Helper(); return tb.Fires(t, where, line, "") }

	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	last := func() string {
		t.Helper()
		line := strings.TrimSpace(out.String())
		out.Reset()
		if line == "" || strings.Contains(line, "\n") {
			t.Fatalf("want one line, got %q", line)
		}
		return line
	}
	cfg := Config{Log: log, Now: func() time.Time { return now }}
	s := &src{
		states: []store.FeedState{state("compute", "late", "ok", now.Add(-time.Hour), now.Add(-24*time.Hour))},
		rows:   []store.UnattributedRow{{Feed: "compute", Tenant: "t", Metric: "m", Observed: 2, Attributed: 1, Unattributed: 1}},
	}
	if _, err := CheckUnattributed(context.Background(), s, cfg); err != nil {
		t.Fatal(err)
	}
	unattributed := last()
	if _, err := CheckFreshness(context.Background(), s, cfg); err != nil {
		t.Fatal(err)
	}
	stale := last()

	for i, c := range []struct{ marker, line, other string }{
		{MarkerUnattributed, unattributed, stale},
		{MarkerStale, stale, unattributed},
	} {
		var got struct{ Msg string }
		if err := json.Unmarshal([]byte(c.line), &got); err != nil || got.Msg != c.marker {
			t.Fatalf("not written as msg: %s", c.line)
		}
		if !fires(wheres[i], c.line) {
			t.Errorf("does not fire: %s", c.line)
		}
		if tb.Fires(t, wheres[i], c.line, "k8s-events") {
			t.Errorf("fires on a record that is no console line: %s", c.line)
		}
		if fires(wheres[i], c.other) {
			t.Errorf("fires on the other marker: %s", c.other)
		}
		log.Warn("request refused", slog.String("err", c.marker), slog.String("path", "/"+c.marker))
		if l := last(); fires(wheres[i], l) {
			t.Errorf("fires on a line that only mentions the marker: %s", l)
		}
		log.Info(fmt.Sprintf("looking for %s", c.marker))
		if l := last(); fires(wheres[i], l) {
			t.Errorf("fires on a line that only mentions the marker: %s", l)
		}
	}
}
