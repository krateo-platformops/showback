package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/krateo-platformops/showback/internal/store"
)

// The two Alerts' conditions, as the chart writes them, on the lines this package really logs: a line of the marker fires, a line
// that only mentions it somewhere else does not.
func TestAlertConditions(t *testing.T) {
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	tpl, err := os.ReadFile("../../helm/showback/templates/composition-alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var wheres []string
	for _, part := range strings.Split(string(tpl), "where: >-\n")[1:] {
		where, _, ok := strings.Cut(part, "\n  interval:")
		if !ok {
			t.Fatal("no end of a where in the template")
		}
		wheres = append(wheres, strings.ReplaceAll(where, "{{ $a.serviceName }}", "showback"))
	}
	if len(wheres) != 2 {
		t.Fatalf("want the two Alerts' conditions, got %q", wheres)
	}
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fires := func(where, line string) bool {
		t.Helper()
		var n uint64
		q := "SELECT count() FROM (SELECT 'showback' AS ServiceName, {line:String} AS Body) WHERE " + where
		if err := conn.QueryRow(clickhouse.Context(context.Background(), clickhouse.WithParameters(clickhouse.Parameters{
			"line": strings.ReplaceAll(line, `\`, `\\`)})), q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}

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
