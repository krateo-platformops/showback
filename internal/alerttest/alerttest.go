// Package alerttest runs the conditions of the chart's Alerts, as the templates write them, in ClickHouse on log lines.
// It is imported by tests only.
package alerttest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Release is a ServiceName as the platform's log pipeline writes it: the release's name, here with a hash.
const Release = "showback-1a2b3c4d"

// Table is a throwaway log table with the columns the conditions use and the platform's text index on the line.
type Table struct {
	conn driver.Conn
	name string
}

// New creates the table. It skips the test without SHOWBACK_TEST_CLICKHOUSE.
func New(t *testing.T) *Table {
	t.Helper()
	addr := os.Getenv("SHOWBACK_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SHOWBACK_TEST_CLICKHOUSE not set")
	}
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	tb := &Table{conn: conn, name: fmt.Sprintf("default.alert_lines_%d", time.Now().UnixNano())}
	t.Cleanup(func() {
		_ = conn.Exec(context.Background(), "DROP TABLE IF EXISTS "+tb.name+" SYNC")
		_ = conn.Close()
	})
	if err := conn.Exec(context.Background(), "CREATE TABLE "+tb.name+` (ServiceName LowCardinality(String), Body String,
		ResourceAttributes Map(LowCardinality(String), String), INDEX idx_lower_body lower(Body) TYPE text(tokenizer = 'splitByNonAlpha'))
		ENGINE = MergeTree ORDER BY ServiceName`); err != nil {
		t.Fatal(err)
	}
	return tb
}

// Fires stores one line, with telemetry.source set to source unless it is empty, and says whether the condition selects it.
func (tb *Table) Fires(t *testing.T, where, line, source string) bool {
	t.Helper()
	ctx := context.Background()
	if err := tb.conn.Exec(ctx, "TRUNCATE TABLE "+tb.name); err != nil {
		t.Fatal(err)
	}
	attrs := map[string]string{}
	if source != "" {
		attrs["telemetry.source"] = source
	}
	b, err := tb.conn.PrepareBatch(ctx, "INSERT INTO "+tb.name)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Append(Release, line, attrs); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(); err != nil {
		t.Fatal(err)
	}
	var n uint64
	if err := tb.conn.QueryRow(ctx, "SELECT count() FROM "+tb.name+" WHERE "+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

// Wheres returns the conditions of the Alerts in a template, in its order; next is the key that follows `where` in each.
func Wheres(t *testing.T, template, next string) []string {
	t.Helper()
	tpl, err := os.ReadFile(filepath.Clean(template))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, part := range strings.Split(string(tpl), "where: >-\n")[1:] {
		where, _, ok := strings.Cut(part, "\n  "+next+":")
		if !ok || strings.Contains(where, "{{") {
			t.Fatalf("a condition that cannot be run as written: %q", where)
		}
		out = append(out, where)
	}
	return out
}
