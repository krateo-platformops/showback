package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// The service itself, against a real ClickHouse, with a stored usage row that has no rating and one that had no price until a price
// period was loaded. With the default settings both stay exactly as they are; switched on, both are rated (the control: the same
// wait, the same rows, so "unchanged" can fail). Runs when SHOWBACK_TEST_CLICKHOUSE is set; CI sets it.
func TestRepairSwitch_DefaultLeavesStoredRowsAsTheyWere(t *testing.T) {
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	bin := filepath.Join(t.TempDir(), "showback")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	ch, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	ctx := context.Background()
	db := fmt.Sprintf("repairswitch_%d", time.Now().UnixNano())
	defer func() { _ = ch.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" SYNC") }()

	// start runs the service against db and returns once it is ready; stop ends it.
	start := func(extra ...string) (stop func()) {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		cmd := exec.Command(bin)
		cmd.Env = append([]string{"CLICKHOUSE_ADDR=" + addr, "CLICKHOUSE_DATABASE=" + db, "AUTH_MODE=off", fmt.Sprintf("PORT=%d", port)}, extra...)
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop = func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
		for i := 0; i < 240; i++ {
			res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/readyz", port))
			if err == nil {
				_ = res.Body.Close()
				if res.StatusCode == http.StatusOK {
					return stop
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		stop()
		t.Fatal("the service did not become ready")
		return nil
	}
	run := func(q string) {
		t.Helper()
		if err := ch.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	state := func() string {
		t.Helper()
		var s string
		q := fmt.Sprintf(`SELECT concat(
			(SELECT toString((count(), sum(cityHash64(*)))) FROM %[1]s.usage_records), ' ',
			(SELECT toString((count(), sum(cityHash64(*)), toFloat64(ifNull(sum(cost), 0)))) FROM %[1]s.showback_records))`, db)
		if err := ch.QueryRow(ctx, q).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	start()() // the schema
	win := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	ins := func(id, metric string) string {
		return fmt.Sprintf("INSERT INTO %s.usage_records (record_id, org, tenant, blueprint, resource_id, metric, quantity, unit, window_start, window_end, ingested_at) VALUES ('%s','o','t1','bp','%s','%s',4,'h', toDateTime64(%d,3,'UTC'), toDateTime64(%d,3,'UTC'), now64(3) - INTERVAL 1 HOUR)",
			db, id, id, metric, win.Unix(), win.Unix()+3600)
	}
	// Stored while no price covered its metric: a rated row that says unpriced.
	run(ins("unpriced", "gpu"))
	// Stored while the rating view could not work: no rated row at all.
	var create string
	if err := ch.QueryRow(ctx, fmt.Sprintf("SELECT create_table_query FROM system.tables WHERE database='%s' AND name='price_periods'", db)).Scan(&create); err != nil {
		t.Fatal(err)
	}
	run(fmt.Sprintf("DROP VIEW %s.price_periods SETTINGS check_table_dependencies = 0", db))
	if err := ch.Exec(ctx, ins("missing", "cpu")); err == nil {
		t.Fatal("the insert should fail while the view is missing")
	}
	run(create)
	run(fmt.Sprintf("INSERT INTO %s.price_list (price_list_id, blueprint, metric, class, unit, unit_price, currency, valid_from) VALUES ('p','*','cpu','','h',0.5,'EUR','2020-01-01 00:00:00'), ('p','*','gpu','','h',1,'EUR','2020-01-01 00:00:00')", db))
	before := state()

	// Default settings: the first repair pass would run at start; give it far longer than it takes when switched on.
	stop := start()
	time.Sleep(20 * time.Second)
	stop()
	if after := state(); after != before {
		t.Fatalf("with the default settings the stored rows changed:\nbefore %s\nafter  %s", before, after)
	}

	stop = start("REPAIR_UNRATED_ENABLED=true")
	defer stop()
	var rated uint64
	for i := 0; i < 40; i++ {
		if err := ch.QueryRow(ctx, fmt.Sprintf("SELECT countDistinct(record_id) FROM %s.showback_records WHERE rating_status != 'unpriced' AND record_id IN ('missing','unpriced')", db)).Scan(&rated); err != nil {
			t.Fatal(err)
		}
		if rated == 2 {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("control: switched on, both rows must be rated within 20 s, rated %d (state %s, before %s)", rated, state(), before)
}
