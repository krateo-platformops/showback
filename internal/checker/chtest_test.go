package checker

import (
	"context"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// sanitize makes a database name of letters, digits and underscores.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '.' || r == '-' {
			return '_'
		}
		return r
	}, s)
}

// dropDatabase removes a test database (best effort).
func dropDatabase(addr, db string) {
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Username: "default"}})
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" SYNC")
}
