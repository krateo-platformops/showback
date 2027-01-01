package store

import (
	"context"
	"fmt"
	"strings"
)

// Migration 026: the unit and the hours of the usage in the daily and monthly figures.
//
// The three daily rollups gain `units Array(String)` and `level_hours Nullable(Float64)`, appended last and in no key, and the monthly views
// pass them on. quantity and cost are not touched. The rollup views compute both from the raw rows, so every day within the raw retention has
// them after the next refresh; a day older than that keeps [] and NULL, which a reader shows as "not available". A release that does not know
// the columns names its own in every INSERT and SELECT, so it keeps working on the tables and the views.
//
// Runs after dropStaleRollupViews: a refresh replaces the whole target table by one with the structure it had when the refresh began, so no
// refresh may be running while the columns are added. Re-running is a no-op.

const levelHoursColumn = "level_hours"

// rollupTables are the targets of rollupViews, monthlyViews the plain views over them.
var (
	rollupTables = []string{"showback_daily", "showback_daily_by_tag", "showback_daily_by_tags"}
	monthlyViews = []string{"showback_monthly", "showback_monthly_by_tag", "showback_monthly_by_tags"}
)

func (s *Store) migrateUsageUnits(ctx context.Context) error {
	for _, t := range rollupTables {
		ex, err := s.tableExists(ctx, t)
		if err != nil {
			return fmt.Errorf("026: %w", err)
		}
		if !ex {
			continue // a new estate: the DDL pass creates it with the columns
		}
		has, err := s.hasColumn(ctx, t, levelHoursColumn)
		if err != nil {
			return fmt.Errorf("026: %w", err)
		}
		if has {
			continue
		}
		for _, c := range []string{"units Array(String)", levelHoursColumn + " Nullable(Float64)"} {
			if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS %s", s.db, t, c)); err != nil {
				return fmt.Errorf("026: %s.%s: %w", t, c, err)
			}
		}
		s.log.Info("migration 026: columns added", "table", t, "columns", "units, "+levelHoursColumn)
	}
	for _, v := range monthlyViews {
		q, ok, err := s.createQuery(ctx, v)
		if err != nil {
			return fmt.Errorf("026: reading %s: %w", v, err)
		}
		if !ok || strings.Contains(q, levelHoursColumn) {
			continue
		}
		if err := s.conn.Exec(ctx, fmt.Sprintf("DROP VIEW IF EXISTS %s.%s", s.db, v)); err != nil {
			return fmt.Errorf("026: dropping %s: %w", v, err)
		}
	}
	return nil
}

// LedgerMetrics lists the metrics of the resource ledger: what a MeterDefinition measures. Their usage is derived as level x time
// (deriveCandidates), so each of them is a level whoever defined it.
func (s *Store) LedgerMetrics(ctx context.Context) (map[string]bool, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf("SELECT DISTINCT toString(metric) FROM %s.resource_revisions WHERE type = 'managed-resource'", s.db))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out[m] = true
	}
	return out, rows.Err()
}
