package store

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Migration 015: raw retention.
//
// The raw tables (usage_records, showback_records) expire a row Config.RawMonths months after its
// window start (not its ingestion time); the daily rollups never expire. The two halves:
//
//   - dropStaleRollupViews runs before the DDL pass. The rollup views embed the retention (see
//     ddl/009), so a view of an older definition, or built for another retention, is dropped and
//     the DDL pass recreates it. The rollup tables themselves are never touched.
//   - applyRawTTL runs after it (on a new estate the tables only exist by then) and sets the TTL
//     with ALTER TABLE ... MODIFY TTL, only when the table does not already carry it, so a restart
//     does not re-materialize the TTL (a mutation that rewrites every part).
//
// A retention of 0 removes the TTL. Lowering the value makes the next merges delete rows that are
// now past it; raising it keeps what is still there, rows already deleted do not come back.

// rawTables are the tables that carry the TTL. showback_unrated is a view over showback_records and
// the rollups (showback_daily, showback_daily_by_tag, showback_monthly*) are aggregated history:
// none of them expire. The price tables are configuration, not usage.
var rawTables = []string{"usage_records", "showback_records"}

var rollupViews = []string{"mv_showback_daily", "mv_showback_daily_by_tag", "mv_showback_daily_by_tags"}

var (
	ttlMonths     = regexp.MustCompile(`(?s)\bTTL\b[^\n]*?toIntervalMonth\((\d+)\)`)
	viewRetention = regexp.MustCompile(`toIntervalMonth\((\d+)\)`)
)

func (s *Store) createQuery(ctx context.Context, name string) (string, bool, error) {
	var q string
	rows, err := s.conn.Query(ctx, "SELECT create_table_query FROM system.tables WHERE database = ? AND name = ?", s.db, name)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", false, rows.Err()
	}
	if err := rows.Scan(&q); err != nil {
		return "", false, err
	}
	return q, true, nil
}

func (s *Store) dropStaleRollupViews(ctx context.Context) error {
	for _, v := range rollupViews {
		q, ok, err := s.createQuery(ctx, v)
		if err != nil {
			return fmt.Errorf("015: reading %s: %w", v, err)
		}
		if !ok {
			continue
		}
		// A rollup that still reads showback_records directly (before the lease-epoch fence, migration 023) is recreated too, to read showback_rated,
		// and so is one that does not fill the units and the hours (migration 026).
		if m := viewRetention.FindStringSubmatch(q); m != nil && m[1] == strconv.Itoa(s.rawMonths) && strings.Contains(q, "showback_rated") && strings.Contains(q, levelHoursColumn) && leavesOutEveryReservedName(v, q) {
			continue
		}
		if err := s.conn.Exec(ctx, fmt.Sprintf("DROP VIEW IF EXISTS %s.%s", s.db, v)); err != nil {
			return fmt.Errorf("015: dropping %s: %w", v, err)
		}
		s.log.Info("migration 015: rollup view recreated for the raw retention", "view", v, "rawMonths", s.rawMonths)
	}
	return nil
}

func (s *Store) applyRawTTL(ctx context.Context) error {
	for _, t := range ttlTables() {
		q, ok, err := s.createQuery(ctx, t)
		if err != nil {
			return fmt.Errorf("015: reading %s: %w", t, err)
		}
		if !ok {
			return fmt.Errorf("015: table %s.%s does not exist", s.db, t)
		}
		cur := -1 // no TTL
		if m := ttlMonths.FindStringSubmatch(q); m != nil {
			cur, _ = strconv.Atoi(m[1])
		}
		var stmt string
		switch {
		case s.rawMonths == 0 && cur == -1, s.rawMonths > 0 && cur == s.rawMonths:
			continue
		case s.rawMonths == 0:
			stmt = fmt.Sprintf("ALTER TABLE %s.%s REMOVE TTL", s.db, t)
		default:
			stmt = fmt.Sprintf("ALTER TABLE %s.%s MODIFY TTL toDateTime(window_start) + toIntervalMonth(%d)", s.db, t, s.rawMonths)
		}
		if err := s.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("015: %s: %w", t, err)
		}
		s.log.Info("raw retention applied", "table", t, "rawMonths", s.rawMonths)
	}
	return nil
}

// leavesOutEveryReservedName is true when the per-tag-set rollup names every key of the platform's own (platformKeys) in its filter (ddl/026), or when the view is
// another one. A view created before a key joined the list is dropped and recreated, so that key stays out of the tag catalogue and the
// tag-set rollup; the rollup table, and so every rolled-up day, is kept.
func leavesOutEveryReservedName(view, query string) bool {
	if view != "mv_showback_daily_by_tags" {
		return true
	}
	for _, k := range platformKeys() {
		if !strings.Contains(query, "'"+k+"'") {
			return false
		}
	}
	return true
}
