package store

import (
	"context"
	"fmt"
	"strings"
)

// Migration 019: pieces of a window.
//
// A window sampled by two processes in turn (a rollout hands the sampling over) is posted as two disjoint pieces. usage_records
// already keeps both (record_id is in its sorting key, and every reader sums), but usage_observed was keyed by the window alone, so
// the second piece would have replaced the first. The table gains piece_start (appended last, no default expression: ClickHouse refuses one on a column that joins the sorting key, so a row reads the epoch) and the sorting key
// gains it: the epoch means "the piece that starts with its window": a row from before reads as that, which is exactly the key it had, and a full-window row posted after the migration has the same key, so a replay still replaces it.
//
// Usage records carry the span of their piece as two optional fields (usage_records and showback_records gain piece_start and
// piece_end, appended last, not in a key; the epoch means "starts/ends with its window"). The rating view copies them and has its
// query replaced in place (ALTER ... MODIFY QUERY, never DROP: a row inserted meanwhile by a pod that still serves would go unrated).
//
// The unattributed view (ddl/017) sums the pieces of a window; a view still on the older definition is dropped here and the DDL pass
// recreates it (it has no data of its own). Re-running is a no-op.

const piecesViewMarker = "obs_q"

func (s *Store) migratePieces(ctx context.Context) error {
	ex, err := s.tableExists(ctx, "usage_observed")
	if err != nil {
		return fmt.Errorf("019: %w", err)
	}
	if ex {
		has, err := s.hasColumn(ctx, "usage_observed", "piece_start")
		if err != nil {
			return fmt.Errorf("019: %w", err)
		}
		if !has {
			// One statement: ClickHouse accepts a sorting key that is extended by a column added in the same ALTER only.
			if err := s.conn.Exec(ctx, fmt.Sprintf(
				"ALTER TABLE %[1]s.usage_observed ADD COLUMN piece_start DateTime64(3, 'UTC'), "+
					"MODIFY ORDER BY (feed, tenant, metric, window_start, piece_start)", s.db)); err != nil {
				return fmt.Errorf("019: usage_observed.piece_start: %w", err)
			}
			s.log.Info("migration 019: usage_observed.piece_start added, and appended to its sorting key")
		}
	}
	for _, t := range rawTables {
		ex, err := s.tableExists(ctx, t)
		if err != nil {
			return fmt.Errorf("019: %w", err)
		}
		if !ex {
			continue // a new estate: the DDL pass creates it with the columns
		}
		for _, c := range []string{"piece_start", "piece_end"} {
			if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS %s DateTime64(3, 'UTC')", s.db, t, c)); err != nil {
				return fmt.Errorf("019: %s.%s: %w", t, c, err)
			}
		}
	}
	q, ok, err := s.createQuery(ctx, "unattributed")
	if err != nil {
		return fmt.Errorf("019: reading unattributed: %w", err)
	}
	if ok && !strings.Contains(q, piecesViewMarker) {
		if err := s.conn.Exec(ctx, fmt.Sprintf("DROP VIEW IF EXISTS %s.unattributed", s.db)); err != nil {
			return fmt.Errorf("019: dropping unattributed: %w", err)
		}
		s.log.Info("migration 019: unattributed view recreated (sums the pieces of a window)")
	}
	return nil
}
