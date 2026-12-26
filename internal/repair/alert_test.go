package repair

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// The Alert's condition, as the chart writes it, on the lines this package really logs: a line of its two markers fires, a line
// that only mentions one somewhere else does not.
func TestAlertCondition(t *testing.T) {
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	tpl, err := os.ReadFile("../../helm/showback/templates/rating-alert.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, where, ok := strings.Cut(string(tpl), "where: >-\n")
	where, _, ok2 := strings.Cut(where, "\n  value:")
	if !ok || !ok2 {
		t.Fatal("no where in the template")
	}
	where = strings.ReplaceAll(where, "{{ .Values.compositionShowback.alert.serviceName }}", "showback")
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fires := func(line string) bool {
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
	_, _, _ = New(&fake{left: 3, broken: true}, Config{Log: log}).Pass(context.Background())
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want the missing and the failed line, got %q", lines)
	}
	for i, marker := range []string{MarkerMissing, MarkerFailed} {
		var got struct{ Msg string }
		if err := json.Unmarshal([]byte(lines[i]), &got); err != nil || got.Msg != marker {
			t.Fatalf("line %d: %s", i, lines[i])
		}
		if !fires(lines[i]) {
			t.Errorf("does not fire: %s", lines[i])
		}
		out.Reset()
		log.Error("request refused", slog.String("err", marker), slog.String("path", "/"+marker))
		log.Info(fmt.Sprintf("looking for %s", marker))
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			if fires(l) {
				t.Errorf("fires on a line that only mentions the marker: %s", l)
			}
		}
	}
	out.Reset()
	log.Info(MarkerPricedLater)
	if fires(strings.TrimSpace(out.String())) {
		t.Error("fires on priced_later")
	}
}
