package store

import (
	"context"
	"fmt"
)

// Migration 023: the lease epoch of a piece.
//
// usage_records and showback_records gain piece_epoch Nullable(UInt32), piece_lease String and piece_lease_at UInt32, appended last and in
// no key. NULL / ” / 0 (what every row from before reads) means the writer sent no epoch: such a row is rated as it always was. An epoch
// is comparable only within one Lease, and a Lease deleted and recreated restarts at 0, so a piece names its Lease and the Lease's creation
// time. The rating view copies the columns (its query is replaced in place by refreshStaleRatingView, which runs after this). Re-running is
// a no-op.
func (s *Store) migratePieceEpoch(ctx context.Context) error {
	for _, t := range rawTables {
		ex, err := s.tableExists(ctx, t)
		if err != nil {
			return fmt.Errorf("023: %w", err)
		}
		if !ex {
			continue // a new estate: the DDL pass creates it with the columns
		}
		for _, c := range []string{"piece_epoch Nullable(UInt32)", "piece_lease String DEFAULT ''", "piece_lease_at UInt32 DEFAULT 0"} {
			if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS %s", s.db, t, c)); err != nil {
				return fmt.Errorf("023: %s.%s: %w", t, c, err)
			}
		}
	}
	return nil
}
