package repair

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/krateo-platformops/showback/internal/alerttest"
)

// The Alert's condition, as the chart writes it, on the lines this package really logs: a console line of its two markers fires,
// under a release name with a hash; a line that only mentions one somewhere else does not, nor a record with a telemetry source.
func TestAlertCondition(t *testing.T) {
	tb := alerttest.New(t)
	wheres := alerttest.Wheres(t, "../../helm/showback/templates/rating-alert.yaml", "value")
	if len(wheres) != 1 {
		t.Fatalf("want one condition, got %q", wheres)
	}
	fires := func(line string) bool { t.Helper(); return tb.Fires(t, wheres[0], line, "") }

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
		if tb.Fires(t, wheres[0], lines[i], "k8s-events") {
			t.Errorf("fires on a record that is no console line: %s", lines[i])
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
